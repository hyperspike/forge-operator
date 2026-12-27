package controller

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"time"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	zalandov1 "github.com/zalando/postgres-operator/v2/pkg/apis/acid.zalan.do/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// Forgejo has no audit log of its own. anvil derives one from the
// database's logical replication change feed: Postgres keeps a logical slot
// for it, a replication role reads the slot, and anvil reports how the feed
// is doing in a ConfigMap the operator owns. See
// docs/design/anvil-forgejo-audit.md.
const (
	// auditSlot is the logical replication slot anvil reads; anvil's
	// audit.SlotName.
	auditSlot = "anvil_audit"
	// auditCredentialsDir is where anvil reads the replication role's
	// username and password.
	auditCredentialsDir = "/etc/anvil/audit" // #nosec G101 -- a mount path, not a credential
	// auditCredentialsVolume holds the replication role's Secret.
	auditCredentialsVolume = "audit-credentials" // #nosec G101 -- a volume name, not a credential
	// auditStatusKey is the key of the status ConfigMap anvil writes.
	auditStatusKey = "status"
	// auditStateAnnotation repeats anvil's state on the status ConfigMap,
	// whose data the cache doesn't keep; anvil's audit.StateAnnotation.
	auditStateAnnotation = "hyperspike.io/audit-state"
)

// auditStatusChanged passes events of owned ConfigMaps, except anvil's
// minutely progress reports: an update to the audit status ConfigMap
// reconciles only when the state anvil reports changes.
var auditStatusChanged = predicate.Funcs{
	UpdateFunc: func(e event.UpdateEvent) bool {
		if !strings.HasSuffix(e.ObjectNew.GetName(), "-audit-status") {
			return true
		}
		return e.ObjectOld.GetAnnotations()[auditStateAnnotation] != e.ObjectNew.GetAnnotations()[auditStateAnnotation]
	},
}

// defaultAuditWALKeep bounds the WAL the slot holds while anvil is behind.
var defaultAuditWALKeep = resource.MustParse("2Gi")

// changeFeedAudit is whether the forge's audit log is anvil's change feed:
// spec.audit is on and the forge is Forgejo.
func changeFeedAudit(gitea *hyperv1.Forge) bool {
	return auditEnabled(gitea) && isForgejo(forgeImage(gitea))
}

// auditRole is the Postgres role that reads the slot.
func auditRole(gitea *hyperv1.Forge) string { return gitea.Name + "_audit" }

// auditStatusName is the ConfigMap anvil reports the change feed's state
// in.
func auditStatusName(gitea *hyperv1.Forge) string { return gitea.Name + "-audit-status" }

// auditCredentialsSecret is the replication role's credentials: the Secret
// the Zalando operator writes for a user, or the one the operator creates
// for CloudNativePG's managed role. Both carry username and password.
func auditCredentialsSecret(gitea *hyperv1.Forge) string {
	if gitea.Spec.Postgres.Provider == Cnpg {
		return gitea.Name + "-db-audit"
	}
	// The Zalando operator spells the user's name with dashes.
	return strings.ReplaceAll(auditRole(gitea), "_", "-") + "." + gitea.Name + "-" + gitea.Name +
		".credentials.postgresql.acid.zalan.do"
}

// auditWALKeep is spec.audit.walKeepSize, or its default.
func auditWALKeep(gitea *hyperv1.Forge) resource.Quantity {
	if gitea.Spec.Audit != nil && gitea.Spec.Audit.WalKeepSize != nil && !gitea.Spec.Audit.WalKeepSize.IsZero() {
		return *gitea.Spec.Audit.WalKeepSize
	}
	return defaultAuditWALKeep
}

// auditWALKeepSetting is max_slot_wal_keep_size, in whole megabytes
// rounded up: Postgres reads a bare number as megabytes and accepts no
// binary suffixes.
func auditWALKeepSetting(gitea *hyperv1.Forge) string {
	q := auditWALKeep(gitea)
	const mb = 1 << 20
	return strconv.FormatInt((q.Value()+mb-1)/mb, 10) + "MB"
}

// applyZalandoAudit sets the change feed's settings on a Zalando cluster's
// spec, or takes them away, and reports whether it changed anything.
// wal_level=logical needs a Postgres restart, which Patroni does when the
// setting changes; turning audit off keeps it, and keeps
// max_slot_wal_keep_size, so a slot left behind can't hold WAL without
// bound, rather than restart Postgres again.
func applyZalandoAudit(gitea *hyperv1.Forge, spec *zalandov1.PostgresSpec) bool {
	changed := false
	set := func(m map[string]string, k, v string) map[string]string {
		if m == nil {
			m = map[string]string{}
		}
		if m[k] != v {
			m[k] = v
			changed = true
		}
		return m
	}
	role := auditRole(gitea)
	if !changeFeedAudit(gitea) {
		if _, ok := spec.Users[role]; ok {
			delete(spec.Users, role)
			changed = true
		}
		if _, ok := spec.Slots[auditSlot]; ok {
			delete(spec.Slots, auditSlot)
			changed = true
		}
		return changed
	}
	spec.Parameters = set(spec.Parameters, "wal_level", "logical")
	spec.Parameters = set(spec.Parameters, "max_slot_wal_keep_size", auditWALKeepSetting(gitea))
	if flags := (zalandov1.UserFlags{"login", "replication"}); !slices.Equal(spec.Users[role], flags) {
		if spec.Users == nil {
			spec.Users = map[string]zalandov1.UserFlags{}
		}
		spec.Users[role] = flags
		changed = true
	}
	// A permanent slot: Patroni creates it on the leader and keeps it on
	// the replicas, so a failover doesn't lose the feed's position.
	slot := map[string]string{"type": "logical", "database": gitea.Name, "plugin": "pgoutput"}
	if !mapsEqual(spec.Slots[auditSlot], slot) {
		if spec.Slots == nil {
			spec.Slots = map[string]map[string]string{}
		}
		spec.Slots[auditSlot] = slot
		changed = true
	}
	return changed
}

// applyCNPGAudit sets the change feed's settings on a CloudNativePG
// cluster's spec, or takes the replication role away, and reports whether
// it changed anything. CloudNativePG runs wal_level=logical already.
// anvil creates the slot with failover=true, and
// synchronizeLogicalDecoding keeps it on the replicas.
func applyCNPGAudit(gitea *hyperv1.Forge, spec *cnpgv1.ClusterSpec) bool {
	changed := false
	role := auditRole(gitea)
	var roles []cnpgv1.RoleConfiguration
	if spec.Managed != nil {
		roles = spec.Managed.Roles
	}
	i := slices.IndexFunc(roles, func(r cnpgv1.RoleConfiguration) bool { return r.Name == role })
	if !changeFeedAudit(gitea) {
		if i >= 0 {
			spec.Managed.Roles = slices.Delete(roles, i, i+1)
			changed = true
		}
		return changed
	}
	// CloudNativePG refuses synchronizeLogicalDecoding unless the
	// standbys send feedback and PG17's slot sync is on: without them a
	// synchronised slot could be ahead of what the standby kept.
	for k, v := range map[string]string{
		"max_slot_wal_keep_size": auditWALKeepSetting(gitea),
		"hot_standby_feedback":   "on",
		"sync_replication_slots": "on",
	} {
		if spec.PostgresConfiguration.Parameters[k] == v {
			continue
		}
		if spec.PostgresConfiguration.Parameters == nil {
			spec.PostgresConfiguration.Parameters = map[string]string{}
		}
		spec.PostgresConfiguration.Parameters[k] = v
		changed = true
	}
	want := cnpgv1.RoleConfiguration{
		Name:           role,
		Comment:        "anvil's audit change feed",
		Ensure:         cnpgv1.EnsurePresent,
		Login:          true,
		Replication:    true,
		PasswordSecret: &cnpgv1.LocalObjectReference{Name: auditCredentialsSecret(gitea)},
	}
	switch {
	case i < 0:
		if spec.Managed == nil {
			spec.Managed = &cnpgv1.ManagedConfiguration{}
		}
		spec.Managed.Roles = append(spec.Managed.Roles, want)
		changed = true
	case roles[i].Ensure != want.Ensure || !roles[i].Login || !roles[i].Replication ||
		roles[i].PasswordSecret == nil || roles[i].PasswordSecret.Name != want.PasswordSecret.Name:
		roles[i] = want
		changed = true
	}
	if spec.ReplicationSlots == nil {
		spec.ReplicationSlots = &cnpgv1.ReplicationSlotsConfiguration{}
	}
	if spec.ReplicationSlots.HighAvailability == nil {
		spec.ReplicationSlots.HighAvailability = &cnpgv1.ReplicationSlotsHAConfiguration{Enabled: new(true)}
	}
	if !spec.ReplicationSlots.HighAvailability.SynchronizeLogicalDecoding {
		spec.ReplicationSlots.HighAvailability.SynchronizeLogicalDecoding = true
		changed = true
	}
	return changed
}

func mapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}

// upsertAuditCredentials creates the CloudNativePG replication role's
// password once, as the basic-auth Secret CloudNativePG reads. The Zalando
// operator writes its users' Secrets itself.
func (r *ForgeReconciler) upsertAuditCredentials(ctx context.Context, gitea *hyperv1.Forge) error {
	if !changeFeedAudit(gitea) || gitea.Spec.Postgres.Provider != Cnpg {
		return nil
	}
	key := types.NamespacedName{Name: auditCredentialsSecret(gitea), Namespace: gitea.Namespace}
	if err := r.Get(ctx, key, &corev1.Secret{}); !errors.IsNotFound(err) {
		return err
	}
	pass, err := randString(32)
	if err != nil {
		return err
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace, Labels: labels(gitea.Name)},
		Type:       corev1.SecretTypeBasicAuth,
		StringData: map[string]string{USERNAME: auditRole(gitea), PASSWORD: pass},
	}
	if err := controllerutil.SetControllerReference(gitea, secret, r.Scheme); err != nil {
		return err
	}
	return client.IgnoreAlreadyExists(r.Create(ctx, secret))
}

// upsertAuditStatus keeps the ConfigMap anvil reports the change feed in,
// with the forge's bot users for anvil to tell bots from people, and
// deletes it once audit is off. anvil only patches its status, so the last
// confirmed position survives the pod.
func (r *ForgeReconciler) upsertAuditStatus(ctx context.Context, gitea *hyperv1.Forge) error {
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: auditStatusName(gitea), Namespace: gitea.Namespace}}
	if !changeFeedAudit(gitea) {
		return client.IgnoreNotFound(r.Delete(ctx, cm))
	}
	bots, err := r.auditBots(ctx, gitea)
	if err != nil {
		return err
	}
	// The cache keeps ConfigMaps without their data.
	var reader client.Reader = r.Client
	if r.APIReader != nil {
		reader = r.APIReader
	}
	existing := &corev1.ConfigMap{}
	err = reader.Get(ctx, client.ObjectKeyFromObject(cm), existing)
	switch {
	case errors.IsNotFound(err):
		cm.Labels = labels(gitea.Name)
		cm.Data = map[string]string{auditBotsKey: bots}
		if err := controllerutil.SetControllerReference(gitea, cm, r.Scheme); err != nil {
			return err
		}
		return client.IgnoreAlreadyExists(r.Create(ctx, cm))
	case err != nil:
		return err
	case existing.Data[auditBotsKey] == bots:
		return nil
	}
	patch := client.MergeFrom(existing.DeepCopy())
	if existing.Data == nil {
		existing.Data = map[string]string{}
	}
	existing.Data[auditBotsKey] = bots
	return r.Patch(ctx, existing, patch)
}

// auditAnvil gives anvil the change feed's settings and the replication
// role's credentials. The Secret's volume is optional: the forge starts
// before the Postgres operator has written it, and anvil waits for it.
func auditAnvil(gitea *hyperv1.Forge, sts *appsv1.StatefulSet) {
	if !changeFeedAudit(gitea) {
		return
	}
	keep := auditWALKeep(gitea)
	env := []corev1.EnvVar{
		{Name: "ANVIL_AUDIT", Value: "changefeed"},
		{Name: "ANVIL_AUDIT_CREDENTIALS", Value: auditCredentialsDir},
		{Name: "ANVIL_AUDIT_WAL_KEEP_BYTES", Value: strconv.FormatInt(keep.Value(), 10)},
		{Name: "ANVIL_AUDIT_STATUS", Value: auditStatusName(gitea)},
	}
	if gitea.Spec.Postgres.Provider == Cnpg {
		env = append(env, corev1.EnvVar{Name: "ANVIL_AUDIT_SLOT_FAILOVER", Value: labelTrue})
	}
	spec := &sts.Spec.Template.Spec
	anvil := &spec.Containers[1]
	anvil.Env = append(anvil.Env, env...)
	anvil.VolumeMounts = append(anvil.VolumeMounts, corev1.VolumeMount{
		Name: auditCredentialsVolume, MountPath: auditCredentialsDir, ReadOnly: true,
	})
	spec.Volumes = append(spec.Volumes, corev1.Volume{
		Name: auditCredentialsVolume,
		VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName: auditCredentialsSecret(gitea),
			Items: []corev1.KeyToPath{
				{Key: USERNAME, Path: USERNAME},
				{Key: PASSWORD, Path: PASSWORD},
			},
			Optional:    new(true),
			DefaultMode: new(int32(0o440)),
		}},
	})
}

// auditFeedState is the status anvil writes; anvil's audit.Status.
type auditFeedState struct {
	State         string     `json:"state"`
	Message       string     `json:"message,omitempty"`
	Missing       []string   `json:"missing,omitempty"`
	LastConfirmed *time.Time `json:"lastConfirmed,omitempty"`
	LagBytes      int64      `json:"lagBytes,omitempty"`
}

// auditFeed reads anvil's report of the change feed, nil until it has
// written one. It reads through the API server: the cache keeps
// ConfigMaps without their data.
func (r *ForgeReconciler) auditFeed(ctx context.Context, gitea *hyperv1.Forge) (*auditFeedState, error) {
	if !changeFeedAudit(gitea) || r.APIReader == nil {
		return nil, nil
	}
	cm := &corev1.ConfigMap{}
	err := r.APIReader.Get(ctx, types.NamespacedName{Name: auditStatusName(gitea), Namespace: gitea.Namespace}, cm)
	if err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	raw, ok := cm.Data[auditStatusKey]
	if !ok {
		return nil, nil
	}
	s := &auditFeedState{}
	if err := json.Unmarshal([]byte(raw), s); err != nil {
		return &auditFeedState{State: "Error", Message: "anvil's audit status is unreadable: " + err.Error()}, nil
	}
	return s, nil
}
