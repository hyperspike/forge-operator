package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	zalandov1 "github.com/zalando/postgres-operator/v2/pkg/apis/acid.zalan.do/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// pgaudit in the forge's Postgres, for spec.audit. Two levels:
//
//   - With audit enabled, cluster-wide pgaudit.log 'ddl, role': schema and
//     role changes from every role, the forge's included. These are server
//     parameters, set through the provider (Patroni reloads them; CNPG also
//     adds pgaudit to shared_preload_libraries, which restarts Postgres
//     once, and creates the extension).
//   - With spec.audit.pgaudit, every write by roles other than the forge's:
//     ALTER DATABASE ... SET and ALTER ROLE ... IN DATABASE ... SET, which
//     only a superuser may run. A <name>-pgaudit Job runs them with the
//     provider's superuser credentials, once per desired state.
//
// The forge's role isn't a superuser (zalandoForgeRoleFlags), so it can't
// switch pgaudit off for its own session.

// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;delete

const (
	// conditionPGAuditReady reports pgaudit in the forge's Postgres.
	conditionPGAuditReady = "PGAuditReady"

	// pgauditHashKey annotates the Job with the hash of what it applies, so
	// a change replaces it.
	pgauditHashKey = "hyperspike.io/pgaudit-hash"
	// pgauditAppliedKey annotates the database cluster with the hash of the
	// write level once it is set. A recreated cluster has none, and gets it
	// again.
	pgauditAppliedKey = "hyperspike.io/pgaudit-writes"
	// pgauditModeKey annotates the Job with the level it applies.
	pgauditModeKey = "hyperspike.io/pgaudit-mode"

	pgauditWrites = "writes"
	pgauditReset  = "reset"

	reasonPGAuditDDL          = "DDLAndRoles"
	reasonPGAuditWrites       = "Writes"
	reasonPGAuditApplying     = "Applying"
	reasonPGAuditFailed       = "Failed"
	reasonPGAuditNoSuperuser  = "SuperuserAccessOff"
	pgauditRoleWriteLevel     = "ddl, role"
	pgauditDatabaseWriteLevel = "write, ddl, role"
)

// pgauditParameterKeys are the server parameters spec.audit owns.
var pgauditParameterKeys = []string{"pgaudit.log", "pgaudit.log_parameter", "pgaudit.log_relation"}

// pgauditParameters are the cluster-wide pgaudit settings with audit on:
// schema and role changes, with the relation named, and no statement
// parameters, which could carry hashes or secrets.
func pgauditParameters(gitea *hyperv1.Forge) map[string]string {
	if !auditEnabled(gitea) {
		return nil
	}
	return map[string]string{
		"pgaudit.log":           pgauditRoleWriteLevel,
		"pgaudit.log_parameter": "off",
		"pgaudit.log_relation":  "on",
	}
}

// syncPGAuditParameters sets the pgaudit keys of params to want, removing
// them when want is empty, and leaves every other key alone. It reports
// whether params changed.
func syncPGAuditParameters(params *map[string]string, want map[string]string) bool {
	changed := false
	for _, k := range pgauditParameterKeys {
		v, ok := want[k]
		cur, has := (*params)[k]
		switch {
		case ok && (!has || cur != v):
			if *params == nil {
				*params = map[string]string{}
			}
			(*params)[k] = v
			changed = true
		case !ok && has:
			delete(*params, k)
			changed = true
		}
	}
	return changed
}

// pgauditWritesWanted is spec.audit.pgaudit with audit enabled.
func pgauditWritesWanted(gitea *hyperv1.Forge) bool {
	return auditEnabled(gitea) && gitea.Spec.Audit.PGAudit
}

// quoteIdent quotes a Postgres identifier.
func quoteIdent(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

// pgauditSQL is what the Job runs for mode, in one transaction. The forge's
// database and role are both named after the Forge. On Zalando it also
// creates the pgaudit extension, so DDL lines name the object;
// CloudNativePG manages the extension itself.
func pgauditSQL(gitea *hyperv1.Forge, mode string) string {
	db, role := quoteIdent(gitea.Name), quoteIdent(gitea.Name)
	var b strings.Builder
	b.WriteString("BEGIN;\n")
	if mode == pgauditWrites {
		if gitea.Spec.Postgres.Provider != Cnpg {
			b.WriteString("CREATE EXTENSION IF NOT EXISTS pgaudit;\n")
		}
		fmt.Fprintf(&b, "ALTER DATABASE %s SET pgaudit.log = '%s';\n", db, pgauditDatabaseWriteLevel)
		fmt.Fprintf(&b, "ALTER ROLE %s IN DATABASE %s SET pgaudit.log = '%s';\n", role, db, pgauditRoleWriteLevel)
	} else {
		fmt.Fprintf(&b, "ALTER DATABASE %s RESET pgaudit.log;\n", db)
		fmt.Fprintf(&b, "ALTER ROLE %s IN DATABASE %s RESET pgaudit.log;\n", role, db)
	}
	b.WriteString("COMMIT;\n")
	return b.String()
}

// pgauditTarget is where the Job connects: the primary's Service and the
// superuser's credentials Secret.
type pgauditTarget struct {
	host, secret, userKey, passwordKey string
	// db is the database cluster, which records the applied level.
	db client.Object
}

// pgauditTargetFor returns the Job's target, or a reason it can't connect.
func (r *ForgeReconciler) pgauditTargetFor(ctx context.Context, gitea *hyperv1.Forge) (pgauditTarget, string, error) {
	if gitea.Spec.Postgres.Provider == Cnpg {
		cluster := &cnpgv1.Cluster{}
		if err := r.Get(ctx, types.NamespacedName{Name: gitea.Name + "-db", Namespace: gitea.Namespace}, cluster); err != nil {
			return pgauditTarget{}, "", err
		}
		if cluster.Spec.EnableSuperuserAccess == nil || !*cluster.Spec.EnableSuperuserAccess {
			return pgauditTarget{db: cluster}, fmt.Sprintf(
				"spec.audit.pgaudit needs a superuser connection once: set enableSuperuserAccess: true on the CloudNativePG Cluster %s",
				cluster.Name), nil
		}
		return pgauditTarget{
			host: cluster.Name + "-rw", secret: cluster.Name + "-superuser",
			userKey: USERNAME, passwordKey: PASSWORD, db: cluster,
		}, "", nil
	}
	pg := &zalandov1.Postgresql{}
	if err := r.Get(ctx, types.NamespacedName{Name: postgresName(gitea), Namespace: gitea.Namespace}, pg); err != nil {
		return pgauditTarget{}, "", err
	}
	return pgauditTarget{
		host: pg.Name, secret: "postgres." + pg.Name + ".credentials.postgresql.acid.zalan.do",
		userKey: USERNAME, passwordKey: PASSWORD, db: pg,
	}, "", nil
}

func pgauditJobName(gitea *hyperv1.Forge) string { return gitea.Name + "-pgaudit" }

// pgauditJobLabels select the Job's pod, which the database's
// NetworkPolicy admits.
func pgauditJobLabels(gitea *hyperv1.Forge) map[string]string {
	l := labels(gitea.Name)
	l["app.kubernetes.io/component"] = "pgaudit"
	return l
}

// pgauditJob runs sql as the superuser in target.
func pgauditJob(gitea *hyperv1.Forge, target pgauditTarget, mode, sql string, openShift bool) *batchv1.Job {
	secretEnv := func(name, key string) corev1.EnvVar {
		return corev1.EnvVar{Name: name, ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: target.secret}, Key: key,
		}}}
	}
	pod := corev1.PodSpec{
		RestartPolicy:                corev1.RestartPolicyOnFailure,
		AutomountServiceAccountToken: new(false),
		Containers: []corev1.Container{{
			Name:    "psql",
			Image:   defaultImage(cnpgImage),
			Command: []string{"psql", "--no-psqlrc", "-v", "ON_ERROR_STOP=1", "-c", sql},
			Env: []corev1.EnvVar{
				{Name: "PGHOST", Value: target.host},
				{Name: "PGDATABASE", Value: gitea.Name},
				// Zalando's Spilo and CloudNativePG both serve TLS in the
				// cluster; prefer keeps a cluster without it working.
				{Name: "PGSSLMODE", Value: "prefer"},
				secretEnv("PGUSER", target.userKey),
				secretEnv("PGPASSWORD", target.passwordKey),
			},
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10m"), corev1.ResourceMemory: resource.MustParse("32Mi")},
				Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("64Mi")},
			},
		}},
	}
	applyRestricted(&pod, openShift)
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      pgauditJobName(gitea),
			Namespace: gitea.Namespace,
			Labels:    pgauditJobLabels(gitea),
			Annotations: map[string]string{
				pgauditHashKey: pgauditHash(sql),
				pgauditModeKey: mode,
			},
		},
		Spec: batchv1.JobSpec{
			BackoffLimit: new(int32(6)),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: pgauditJobLabels(gitea)},
				Spec:       pod,
			},
		},
	}
}

func jobDone(job *batchv1.Job) (succeeded, failed bool) {
	for _, c := range job.Status.Conditions {
		if c.Status != corev1.ConditionTrue {
			continue
		}
		switch c.Type {
		case batchv1.JobComplete:
			succeeded = true
		case batchv1.JobFailed:
			failed = true
		}
	}
	return succeeded, failed
}

// reconcilePGAudit applies spec.audit.pgaudit's write level through a Job,
// and takes it off again, and sets PGAuditReady. The database cluster's
// pgauditAppliedKey annotation records that the level is set; the Job is
// deleted once it has run, and kept for its log when it fails. Runs once
// the database is up.
func (r *ForgeReconciler) reconcilePGAudit(ctx context.Context, gitea *hyperv1.Forge) error {
	job := &batchv1.Job{}
	err := r.Get(ctx, types.NamespacedName{Name: pgauditJobName(gitea), Namespace: gitea.Namespace}, job)
	if err != nil && !errors.IsNotFound(err) {
		return err
	}
	have := err == nil
	target, why, err := r.pgauditTargetFor(ctx, gitea)
	if err != nil {
		return client.IgnoreNotFound(err)
	}
	applied := target.db.GetAnnotations()[pgauditAppliedKey]
	writes := pgauditWritesWanted(gitea)
	mode := ""
	switch {
	case writes && applied != pgauditHash(pgauditSQL(gitea, pgauditWrites)):
		mode = pgauditWrites
	case !writes && applied != "":
		mode = pgauditReset
	}
	if mode == "" {
		if have {
			if err := r.deletePGAuditJob(ctx, job); err != nil {
				return err
			}
		}
		markPGAudit(gitea, writes, nil)
		return nil
	}
	if why != "" {
		if writes {
			markGitea(gitea, conditionPGAuditReady, metav1.ConditionFalse, reasonPGAuditNoSuperuser, why)
		} else {
			markPGAudit(gitea, false, nil)
		}
		return nil
	}
	sql := pgauditSQL(gitea, mode)
	want := pgauditJob(gitea, target, mode, sql, r.OpenShift)
	switch {
	case have && job.Annotations[pgauditHashKey] != want.Annotations[pgauditHashKey]:
		// A Job's template can't change: replace it. Its deletion starts
		// the reconcile that creates the new one.
		if err := r.deletePGAuditJob(ctx, job); err != nil {
			return err
		}
		job = want
	case have:
		if done, _ := jobDone(job); done {
			value := pgauditHash(sql)
			if mode == pgauditReset {
				value = ""
			}
			if err := r.annotatePGAudit(ctx, target.db, value); err != nil {
				return err
			}
			if err := r.deletePGAuditJob(ctx, job); err != nil {
				return err
			}
			markPGAudit(gitea, writes, nil)
			return nil
		}
	default:
		if err := controllerutil.SetControllerReference(gitea, want, r.Scheme); err != nil {
			return err
		}
		if err := r.Create(ctx, want); err != nil && !errors.IsAlreadyExists(err) {
			return err
		}
		job = want
	}
	if mode == pgauditReset {
		markPGAudit(gitea, false, nil)
		return nil
	}
	markPGAudit(gitea, true, job)
	return nil
}

func pgauditHash(sql string) string {
	sum := sha256.Sum256([]byte(sql))
	return hex.EncodeToString(sum[:8])
}

func (r *ForgeReconciler) deletePGAuditJob(ctx context.Context, job *batchv1.Job) error {
	return client.IgnoreNotFound(r.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationBackground)))
}

// annotatePGAudit sets, or with an empty value removes, the database
// cluster's record of the applied write level.
func (r *ForgeReconciler) annotatePGAudit(ctx context.Context, db client.Object, value string) error {
	patch := client.MergeFrom(db.DeepCopyObject().(client.Object))
	a := db.GetAnnotations()
	if a == nil {
		a = map[string]string{}
	}
	if value == "" {
		delete(a, pgauditAppliedKey)
	} else {
		a[pgauditAppliedKey] = value
	}
	db.SetAnnotations(a)
	return r.Patch(ctx, db, patch)
}

// markPGAudit sets PGAuditReady: the cluster-wide level with audit on, and
// with writes, how the Job is doing; no Job means the level is set.
// Without audit it is removed.
func markPGAudit(gitea *hyperv1.Forge, writes bool, job *batchv1.Job) {
	if !auditEnabled(gitea) {
		meta.RemoveStatusCondition(&gitea.Status.Conditions, conditionPGAuditReady)
		return
	}
	if !writes {
		markGitea(gitea, conditionPGAuditReady, metav1.ConditionTrue, reasonPGAuditDDL,
			"Postgres logs schema and role changes from every role (pgaudit.log 'ddl, role')")
		return
	}
	done, failed := true, false
	if job != nil {
		done, failed = jobDone(job)
	}
	switch {
	case done:
		markGitea(gitea, conditionPGAuditReady, metav1.ConditionTrue, reasonPGAuditWrites,
			"Postgres also logs writes to the forge's database by roles other than the forge's")
	case failed:
		markGitea(gitea, conditionPGAuditReady, metav1.ConditionFalse, reasonPGAuditFailed,
			fmt.Sprintf("Job %s couldn't set pgaudit for other roles' writes; see its pod's log", pgauditJobName(gitea)))
	default:
		markGitea(gitea, conditionPGAuditReady, metav1.ConditionUnknown, reasonPGAuditApplying,
			fmt.Sprintf("Job %s is setting pgaudit for other roles' writes", pgauditJobName(gitea)))
	}
}

// pgauditPeer admits the Job's pod to the database. The pod only exists
// while spec.audit.pgaudit is applied or reset.
func pgauditPeer(gitea *hyperv1.Forge) netv1.NetworkPolicyPeer {
	return netv1.NetworkPolicyPeer{PodSelector: &metav1.LabelSelector{MatchLabels: pgauditJobLabels(gitea)}}
}
