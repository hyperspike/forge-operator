/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// Labels of the operator's series, naming the resource they're about, and
// of everything scraped for a Forge, naming the Forge.
const (
	labelNamespace = "namespace"
	labelName      = "name"
	labelForge     = "forge"
)

// The operator's own series. The ones set while reconciling, like
// runnerQueuedJobs, exist only on the leader; StatusCollector reports the
// rest from the cache, also only on the leader, so two replicas don't report
// each resource twice.
var (
	objectKeyCreated = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "forge_operator_object_key_created_timestamp_seconds",
		Help: "When the object storage access key a Forge uses was made. Keys rotate weekly.",
	}, []string{labelNamespace, labelName})

	objectKeyRotationFailures = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "forge_operator_object_key_rotation_failures_total",
		Help: "Failed rotations, or deletions of a replaced key, of a Forge's object storage access key.",
	}, []string{labelNamespace, labelName})
)

// A HaganeRunnerScaleSet's token, which the operator rotates daily.
var (
	haganeCredentialExpiry = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "forge_operator_hagane_credential_expiry_timestamp_seconds",
		Help: "When the Hagane token a HaganeRunnerScaleSet uses expires. Tokens rotate daily and live 7 days.",
	}, []string{labelNamespace, labelName})

	haganeCredentialRotationFailures = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "forge_operator_hagane_credential_rotation_failures_total",
		Help: "Failed rotations of the Hagane token a HaganeRunnerScaleSet uses.",
	}, []string{labelNamespace, labelName})
)

func init() {
	ctrlmetrics.Registry.MustRegister(objectKeyCreated, objectKeyRotationFailures, haganeCredentialExpiry,
		haganeCredentialRotationFailures)
}

// forgetHaganeScaleSetMetrics drops the series of a deleted scale set.
func forgetHaganeScaleSetMetrics(namespace, name string) {
	haganeCredentialExpiry.DeleteLabelValues(namespace, name)
	haganeCredentialRotationFailures.DeleteLabelValues(namespace, name)
}

// observeObjectKey records when the Forge's access key was made, or forgets
// it and its rotation failures when the Forge has none that rotates.
func observeObjectKey(forge *hyperv1.Forge, created time.Time) {
	if created.IsZero() {
		objectKeyCreated.DeleteLabelValues(forge.Namespace, forge.Name)
		objectKeyRotationFailures.DeleteLabelValues(forge.Namespace, forge.Name)
		return
	}
	objectKeyCreated.WithLabelValues(forge.Namespace, forge.Name).Set(float64(created.Unix()))
}

// forgetForgeMetrics drops the series of a deleted Forge.
func forgetForgeMetrics(namespace, name string) {
	objectKeyCreated.DeleteLabelValues(namespace, name)
	objectKeyRotationFailures.DeleteLabelValues(namespace, name)
}

var (
	resourceReadyDesc = prometheus.NewDesc("forge_operator_resource_ready",
		"1 when the resource's Ready condition is True, 0 otherwise.",
		[]string{"kind", labelNamespace, labelName}, nil)
	forgeInfoDesc = prometheus.NewDesc("forge_operator_forge_info",
		"A Forge's flavor (gitea or forgejo), running version and image.",
		[]string{labelNamespace, labelName, "flavor", "version", "image"}, nil)
	backupLastScheduleDesc = prometheus.NewDesc("forge_operator_backup_last_schedule_timestamp_seconds",
		"When a Forge's backup schedule last created a Backup. Absent without a schedule or while suspended.",
		[]string{labelNamespace, labelName}, nil)
	backupLastSuccessDesc = prometheus.NewDesc("forge_operator_backup_last_success_timestamp_seconds",
		"When a Forge's latest completed Backup finished; 0 while none has, with backups configured.",
		[]string{labelNamespace, labelName}, nil)
	backupsDesc = prometheus.NewDesc("forge_operator_backups",
		"Backups of a Forge, by phase.",
		[]string{labelNamespace, labelName, "phase"}, nil)
)

// collectTimeout bounds the cache reads of one scrape.
const collectTimeout = 10 * time.Second

// StatusCollector reports the state of the operator's resources as the
// cache holds it at scrape time, so a deleted resource's series go with it.
// It reports nothing until Elected is closed: the replicas waiting for the
// lease would otherwise report the same resources as the leader.
type StatusCollector struct {
	Reader  client.Reader
	Elected <-chan struct{}
}

// Describe sends nothing: the collector is unchecked, as its series come and
// go with the resources.
func (c *StatusCollector) Describe(chan<- *prometheus.Desc) {}

// Collect reports each resource's Ready condition and each Forge's version
// and backups.
func (c *StatusCollector) Collect(ch chan<- prometheus.Metric) {
	select {
	case <-c.Elected:
	default:
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), collectTimeout)
	defer cancel()
	logger := log.FromContext(ctx).WithName("metrics")

	forges := &hyperv1.ForgeList{}
	if err := c.Reader.List(ctx, forges); err != nil {
		logger.Error(err, "failed to list Forges")
	}
	backups := &hyperv1.BackupList{}
	if err := c.Reader.List(ctx, backups); err != nil {
		logger.Error(err, "failed to list Backups")
	}
	phases := backupPhases(backups.Items)
	for i := range forges.Items {
		f := &forges.Items[i]
		ready(ch, "Forge", f.Namespace, f.Name, f.Status.Conditions)
		forge := Gitea
		if isForgejo(forgeImage(f)) {
			forge = "forgejo"
		}
		ch <- prometheus.MustNewConstMetric(forgeInfoDesc, prometheus.GaugeValue, 1,
			f.Namespace, f.Name, forge, f.Status.Version, f.Status.Image)
		collectBackups(ch, f, phases[f.Namespace+"/"+f.Name])
	}

	// Gitea is the deprecated name of Forge, migrated onto one, so it isn't
	// reported separately.
	collectReady(ctx, c.Reader, ch, "User", &hyperv1.UserList{},
		func(l *hyperv1.UserList) []hyperv1.User { return l.Items },
		func(o *hyperv1.User) []metav1.Condition { return o.Status.Conditions })
	collectReady(ctx, c.Reader, ch, "Org", &hyperv1.OrgList{},
		func(l *hyperv1.OrgList) []hyperv1.Org { return l.Items },
		func(o *hyperv1.Org) []metav1.Condition { return o.Status.Conditions })
	collectReady(ctx, c.Reader, ch, "Repo", &hyperv1.RepoList{},
		func(l *hyperv1.RepoList) []hyperv1.Repo { return l.Items },
		func(o *hyperv1.Repo) []metav1.Condition { return o.Status.Conditions })
	collectReady(ctx, c.Reader, ch, "MigrateRepo", &hyperv1.MigrateRepoList{},
		func(l *hyperv1.MigrateRepoList) []hyperv1.MigrateRepo { return l.Items },
		func(o *hyperv1.MigrateRepo) []metav1.Condition { return o.Status.Conditions })
	collectReady(ctx, c.Reader, ch, "Runner", &hyperv1.RunnerList{},
		func(l *hyperv1.RunnerList) []hyperv1.Runner { return l.Items },
		func(o *hyperv1.Runner) []metav1.Condition { return o.Status.Conditions })
	collectReady(ctx, c.Reader, ch, "Auth", &hyperv1.AuthList{},
		func(l *hyperv1.AuthList) []hyperv1.Auth { return l.Items },
		func(o *hyperv1.Auth) []metav1.Condition { return o.Status.Conditions })
	collectReady(ctx, c.Reader, ch, "OAuthApp", &hyperv1.OAuthAppList{},
		func(l *hyperv1.OAuthAppList) []hyperv1.OAuthApp { return l.Items },
		func(o *hyperv1.OAuthApp) []metav1.Condition { return o.Status.Conditions })
	collectReady(ctx, c.Reader, ch, "Woodpecker", &hyperv1.WoodpeckerList{},
		func(l *hyperv1.WoodpeckerList) []hyperv1.Woodpecker { return l.Items },
		func(o *hyperv1.Woodpecker) []metav1.Condition { return o.Status.Conditions })
	collectReady(ctx, c.Reader, ch, "WoodpeckerAgent", &hyperv1.WoodpeckerAgentList{},
		func(l *hyperv1.WoodpeckerAgentList) []hyperv1.WoodpeckerAgent { return l.Items },
		func(o *hyperv1.WoodpeckerAgent) []metav1.Condition { return o.Status.Conditions })
	collectReady(ctx, c.Reader, ch, "HaganeRunnerScaleSet", &hyperv1.HaganeRunnerScaleSetList{},
		func(l *hyperv1.HaganeRunnerScaleSetList) []hyperv1.HaganeRunnerScaleSet { return l.Items },
		func(o *hyperv1.HaganeRunnerScaleSet) []metav1.Condition { return o.Status.Conditions })
}

// collectReady reports the Ready condition of every resource of one kind.
func collectReady[L client.ObjectList, T any, P interface {
	*T
	client.Object
}](ctx context.Context, r client.Reader, ch chan<- prometheus.Metric, kind string, list L,
	items func(L) []T, conditions func(P) []metav1.Condition) {
	if err := r.List(ctx, list); err != nil {
		log.FromContext(ctx).WithName("metrics").Error(err, "failed to list resources", "kind", kind)
		return
	}
	all := items(list)
	for i := range all {
		o := P(&all[i])
		ready(ch, kind, o.GetNamespace(), o.GetName(), conditions(o))
	}
}

func ready(ch chan<- prometheus.Metric, kind, namespace, name string, conds []metav1.Condition) {
	v := 0.0
	if meta.IsStatusConditionTrue(conds, conditionReady) {
		v = 1
	}
	ch <- prometheus.MustNewConstMetric(resourceReadyDesc, prometheus.GaugeValue, v, kind, namespace, name)
}

// backupPhases counts Backups by instance ("namespace/name") and phase. A
// Backup without a phase hasn't been taken up yet, and counts as Pending.
func backupPhases(backups []hyperv1.Backup) map[string]map[hyperv1.BackupPhase]int {
	phases := map[string]map[hyperv1.BackupPhase]int{}
	for _, b := range backups {
		ns := b.Spec.Instance.Namespace
		if ns == "" {
			ns = b.Namespace
		}
		key := ns + "/" + b.Spec.Instance.Name
		if phases[key] == nil {
			phases[key] = map[hyperv1.BackupPhase]int{}
		}
		phase := b.Status.Phase
		if phase == "" {
			phase = hyperv1.BackupPending
		}
		phases[key][phase]++
	}
	return phases
}

// collectBackups reports a Forge's backups. With spec.backup set, every
// phase is reported, at zero when no Backup is in it, and the last success
// is reported as 0 until one completes, so an alert sees a Forge whose
// backups never worked.
func collectBackups(ch chan<- prometheus.Metric, f *hyperv1.Forge, phases map[hyperv1.BackupPhase]int) {
	if f.Spec.Backup == nil {
		for phase, n := range phases {
			ch <- prometheus.MustNewConstMetric(backupsDesc, prometheus.GaugeValue, float64(n), f.Namespace, f.Name, string(phase))
		}
		return
	}
	for _, phase := range []hyperv1.BackupPhase{hyperv1.BackupPending, hyperv1.BackupRunning, hyperv1.BackupCompleted, hyperv1.BackupFailed} {
		ch <- prometheus.MustNewConstMetric(backupsDesc, prometheus.GaugeValue, float64(phases[phase]), f.Namespace, f.Name, string(phase))
	}
	status := f.Status.Backup
	var success float64
	if status != nil && status.LastSuccessfulTime != nil {
		success = float64(status.LastSuccessfulTime.Unix())
	}
	ch <- prometheus.MustNewConstMetric(backupLastSuccessDesc, prometheus.GaugeValue, success, f.Namespace, f.Name)
	if f.Spec.Backup.Schedule != "" && !f.Spec.Backup.Suspend && status != nil && status.LastScheduleTime != nil {
		ch <- prometheus.MustNewConstMetric(backupLastScheduleDesc, prometheus.GaugeValue,
			float64(status.LastScheduleTime.Unix()), f.Namespace, f.Name)
	}
}
