package controller

import (
	"context"
	"testing"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	zalandov1 "github.com/zalando/postgres-operator/v2/pkg/apis/acid.zalan.do/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"

	hyperspikeiov1 "hyperspike.io/forge-operator/api/v1"
)

func TestSyncPGAuditParameters(t *testing.T) {
	audited := &hyperspikeiov1.Forge{Spec: hyperspikeiov1.ForgeSpec{Audit: &hyperspikeiov1.AuditSpec{Enabled: true}}}
	params := map[string]string{"work_mem": "8MB"}
	if !syncPGAuditParameters(&params, pgauditParameters(audited)) {
		t.Fatal("adding the pgaudit keys should change the parameters")
	}
	if params["pgaudit.log"] != "ddl, role" || params["pgaudit.log_parameter"] != "off" ||
		params["pgaudit.log_relation"] != "on" || params["work_mem"] != "8MB" {
		t.Fatalf("parameters = %v", params)
	}
	if syncPGAuditParameters(&params, pgauditParameters(audited)) {
		t.Fatal("a second sync should change nothing")
	}
	if !syncPGAuditParameters(&params, pgauditParameters(&hyperspikeiov1.Forge{})) {
		t.Fatal("turning audit off should remove the keys")
	}
	if len(params) != 1 || params["work_mem"] != "8MB" {
		t.Fatalf("only the pgaudit keys should go: %v", params)
	}
	var none map[string]string
	if syncPGAuditParameters(&none, nil) || none != nil {
		t.Fatal("nothing to set on nil parameters")
	}
}

func TestPGAuditSQL(t *testing.T) {
	g := &hyperspikeiov1.Forge{ObjectMeta: metav1.ObjectMeta{Name: "pga"}}
	want := "BEGIN;\nCREATE EXTENSION IF NOT EXISTS pgaudit;\n" +
		"ALTER DATABASE \"pga\" SET pgaudit.log = 'write, ddl, role';\n" +
		"ALTER ROLE \"pga\" IN DATABASE \"pga\" SET pgaudit.log = 'ddl, role';\nCOMMIT;\n"
	if got := pgauditSQL(g, pgauditWrites); got != want {
		t.Fatalf("zalando writes:\n%s", got)
	}
	g.Spec.Postgres.Provider = Cnpg
	if got := pgauditSQL(g, pgauditWrites); got != want[:len("BEGIN;\n")]+want[len("BEGIN;\nCREATE EXTENSION IF NOT EXISTS pgaudit;\n"):] {
		t.Fatalf("cnpg manages the extension itself:\n%s", got)
	}
	if got := pgauditSQL(g, pgauditReset); got != "BEGIN;\nALTER DATABASE \"pga\" RESET pgaudit.log;\n"+
		"ALTER ROLE \"pga\" IN DATABASE \"pga\" RESET pgaudit.log;\nCOMMIT;\n" {
		t.Fatalf("reset:\n%s", got)
	}
	if quoteIdent(`a"b`) != `"a""b"` {
		t.Fatal("quoteIdent")
	}
}

var _ = Describe("pgaudit", func() {
	ctx := context.Background()
	const name = "pgaudit-test"
	key := types.NamespacedName{Name: name, Namespace: DEFAULT}
	jobKey := types.NamespacedName{Name: name + "-pgaudit", Namespace: DEFAULT}
	pgKey := types.NamespacedName{Name: name + "-" + name, Namespace: DEFAULT}
	var (
		r     *ForgeReconciler
		gitea *hyperspikeiov1.Forge
	)
	reason := func() string {
		c := meta.FindStatusCondition(gitea.Status.Conditions, conditionPGAuditReady)
		if c == nil {
			return ""
		}
		return c.Reason
	}
	complete := func() {
		job := &batchv1.Job{}
		Expect(k8sClient.Get(ctx, jobKey, job)).To(Succeed())
		now := metav1.Now()
		job.Status.StartTime = &now
		job.Status.CompletionTime = &now
		job.Status.Succeeded = 1
		job.Status.Conditions = []batchv1.JobCondition{
			{Type: batchv1.JobSuccessCriteriaMet, Status: corev1.ConditionTrue, LastTransitionTime: now},
			{Type: batchv1.JobComplete, Status: corev1.ConditionTrue, LastTransitionTime: now},
		}
		Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())
	}
	// gone deletes the Job's leftovers: envtest has no garbage collector.
	gone := func() {
		job := &batchv1.Job{}
		err := k8sClient.Get(ctx, jobKey, job)
		if err == nil {
			Expect(job.DeletionTimestamp).NotTo(BeNil(), "the Job should be being deleted")
			job.Finalizers = nil
			_ = k8sClient.Update(ctx, job)
		}
		Eventually(func() bool { return k8sClient.Get(ctx, jobKey, &batchv1.Job{}) != nil }).Should(BeTrue())
	}

	BeforeEach(func() {
		r = &ForgeReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Recorder: events.NewFakeRecorder(20)}
		newGitea(ctx, name)
		gitea = &hyperspikeiov1.Forge{}
		Expect(k8sClient.Get(ctx, key, gitea)).To(Succeed())
		gitea.Spec.Audit = &hyperspikeiov1.AuditSpec{Enabled: true}
	})
	AfterEach(func() {
		job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: jobKey.Name, Namespace: DEFAULT}}
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, job,
			client.PropagationPolicy(metav1.DeletePropagationBackground)))).To(Succeed())
		Eventually(func() bool { return k8sClient.Get(ctx, jobKey, &batchv1.Job{}) != nil }).Should(BeTrue())
		cleanup(ctx, &zalandov1.Postgresql{ObjectMeta: metav1.ObjectMeta{Name: pgKey.Name, Namespace: DEFAULT}})
		cleanup(ctx, &cnpgv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: name + "-db", Namespace: DEFAULT}})
		cleanup(ctx, &hyperspikeiov1.Forge{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: DEFAULT}})
	})

	It("sets the cluster-wide level on Zalando and keeps the cluster's other parameters", func() {
		Expect(r.upsertPG(ctx, gitea)).To(Succeed())
		pg := &zalandov1.Postgresql{}
		Expect(k8sClient.Get(ctx, pgKey, pg)).To(Succeed())
		Expect(pg.Spec.Parameters).To(HaveKeyWithValue("pgaudit.log", "ddl, role"))
		Expect(pg.Spec.Parameters).To(HaveKeyWithValue("shared_preload_libraries", ContainSubstring("pgaudit")))

		pg.Spec.Parameters["work_mem"] = "8MB"
		Expect(k8sClient.Update(ctx, pg)).To(Succeed())
		gitea.Spec.Audit = nil
		Expect(r.upsertPG(ctx, gitea)).To(Succeed())
		Expect(k8sClient.Get(ctx, pgKey, pg)).To(Succeed())
		Expect(pg.Spec.Parameters).NotTo(HaveKey("pgaudit.log"))
		Expect(pg.Spec.Parameters).NotTo(HaveKey("pgaudit.log_relation"))
		Expect(pg.Spec.Parameters).To(HaveKeyWithValue("work_mem", "8MB"))
	})

	It("sets the cluster-wide level on CloudNativePG", func() {
		gitea.Spec.Postgres.Provider = Cnpg
		Expect(r.upsertCNPG(ctx, gitea)).To(Succeed())
		cluster := &cnpgv1.Cluster{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name + "-db", Namespace: DEFAULT}, cluster)).To(Succeed())
		Expect(cluster.Spec.PostgresConfiguration.Parameters).To(HaveKeyWithValue("pgaudit.log", "ddl, role"))
		Expect(cluster.Spec.PostgresConfiguration.Parameters).To(HaveKeyWithValue("pgaudit.log_parameter", "off"))
	})

	It("reports the cluster-wide level without pgaudit, and starts no Job", func() {
		Expect(r.upsertPG(ctx, gitea)).To(Succeed())
		Expect(r.reconcilePGAudit(ctx, gitea)).To(Succeed())
		Expect(reason()).To(Equal(reasonPGAuditDDL))
		Expect(k8sClient.Get(ctx, jobKey, &batchv1.Job{})).NotTo(Succeed())

		gitea.Spec.Audit = nil
		Expect(r.reconcilePGAudit(ctx, gitea)).To(Succeed())
		Expect(reason()).To(BeEmpty())
	})

	It("sets the write level through a Job as Zalando's superuser, and resets it when turned off", func() {
		gitea.Spec.Audit.PGAudit = true
		Expect(r.upsertPG(ctx, gitea)).To(Succeed())
		Expect(r.reconcilePGAudit(ctx, gitea)).To(Succeed())
		Expect(reason()).To(Equal(reasonPGAuditApplying))
		job := &batchv1.Job{}
		Expect(k8sClient.Get(ctx, jobKey, job)).To(Succeed())
		Expect(metav1.IsControlledBy(job, gitea)).To(BeTrue())
		Expect(job.Annotations).To(HaveKeyWithValue(pgauditModeKey, pgauditWrites))
		c := job.Spec.Template.Spec.Containers[0]
		Expect(c.Command).To(ContainElement(ContainSubstring("SET pgaudit.log = 'write, ddl, role'")))
		Expect(c.Env).To(ContainElement(HaveField("Value", pgKey.Name)))
		Expect(c.Env).To(ContainElement(HaveField("ValueFrom.SecretKeyRef.Name",
			"postgres."+pgKey.Name+".credentials.postgresql.acid.zalan.do")))
		Expect(job.Spec.Template.Spec.SecurityContext.RunAsNonRoot).To(HaveValue(BeTrue()))

		By("recording the level on the cluster and removing the Job once it has run")
		complete()
		Expect(r.reconcilePGAudit(ctx, gitea)).To(Succeed())
		Expect(reason()).To(Equal(reasonPGAuditWrites))
		gone()
		pg := &zalandov1.Postgresql{}
		Expect(k8sClient.Get(ctx, pgKey, pg)).To(Succeed())
		Expect(pg.Annotations).To(HaveKeyWithValue(pgauditAppliedKey, pgauditHash(pgauditSQL(gitea, pgauditWrites))))
		Expect(r.reconcilePGAudit(ctx, gitea)).To(Succeed())
		Expect(reason()).To(Equal(reasonPGAuditWrites))
		Expect(k8sClient.Get(ctx, jobKey, &batchv1.Job{})).NotTo(Succeed(), "a level already set needs no Job")

		By("turning pgaudit off, which runs a reset Job")
		gitea.Spec.Audit.PGAudit = false
		Expect(r.reconcilePGAudit(ctx, gitea)).To(Succeed())
		Expect(reason()).To(Equal(reasonPGAuditDDL))
		Expect(k8sClient.Get(ctx, jobKey, job)).To(Succeed())
		Expect(job.Annotations).To(HaveKeyWithValue(pgauditModeKey, pgauditReset))
		Expect(job.Spec.Template.Spec.Containers[0].Command).To(ContainElement(ContainSubstring("RESET pgaudit.log")))

		By("forgetting the level once the reset has run")
		complete()
		Expect(r.reconcilePGAudit(ctx, gitea)).To(Succeed())
		gone()
		Expect(k8sClient.Get(ctx, pgKey, pg)).To(Succeed())
		Expect(pg.Annotations).NotTo(HaveKey(pgauditAppliedKey))
		Expect(r.reconcilePGAudit(ctx, gitea)).To(Succeed())
		Expect(k8sClient.Get(ctx, jobKey, job)).NotTo(Succeed())
		Expect(reason()).To(Equal(reasonPGAuditDDL))
	})

	It("keeps a failed Job for its log and reports it", func() {
		gitea.Spec.Audit.PGAudit = true
		Expect(r.upsertPG(ctx, gitea)).To(Succeed())
		Expect(r.reconcilePGAudit(ctx, gitea)).To(Succeed())
		job := &batchv1.Job{}
		Expect(k8sClient.Get(ctx, jobKey, job)).To(Succeed())
		now := metav1.Now()
		job.Status.StartTime = &now
		job.Status.Failed = 7
		job.Status.Conditions = []batchv1.JobCondition{
			{Type: batchv1.JobFailureTarget, Status: corev1.ConditionTrue, LastTransitionTime: now},
			{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, LastTransitionTime: now},
		}
		Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())
		Expect(r.reconcilePGAudit(ctx, gitea)).To(Succeed())
		Expect(reason()).To(Equal(reasonPGAuditFailed))
		Expect(k8sClient.Get(ctx, jobKey, job)).To(Succeed())
		Expect(job.DeletionTimestamp).To(BeNil())
	})

	It("needs the CloudNativePG Cluster's superuser access for the write level", func() {
		gitea.Spec.Postgres.Provider = Cnpg
		gitea.Spec.Audit.PGAudit = true
		Expect(r.upsertCNPG(ctx, gitea)).To(Succeed())
		Expect(r.reconcilePGAudit(ctx, gitea)).To(Succeed())
		Expect(reason()).To(Equal(reasonPGAuditNoSuperuser))
		Expect(k8sClient.Get(ctx, jobKey, &batchv1.Job{})).NotTo(Succeed())

		cluster := &cnpgv1.Cluster{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name + "-db", Namespace: DEFAULT}, cluster)).To(Succeed())
		cluster.Spec.EnableSuperuserAccess = new(true)
		Expect(k8sClient.Update(ctx, cluster)).To(Succeed())
		Expect(r.reconcilePGAudit(ctx, gitea)).To(Succeed())
		Expect(reason()).To(Equal(reasonPGAuditApplying))
		job := &batchv1.Job{}
		Expect(k8sClient.Get(ctx, jobKey, job)).To(Succeed())
		c := job.Spec.Template.Spec.Containers[0]
		Expect(c.Env).To(ContainElement(HaveField("Value", name+"-db-rw")))
		Expect(c.Env).To(ContainElement(HaveField("ValueFrom.SecretKeyRef.Name", name+"-db-superuser")))
		Expect(c.Command).NotTo(ContainElement(ContainSubstring("CREATE EXTENSION")))
	})

	It("admits the Job's pod to the database", func() {
		gitea.Spec.NetworkPolicy = &hyperspikeiov1.NetworkPolicySpec{Enabled: true}
		p := desiredNetworkPolicies(gitea, "forge-operator-system", forgeClients{})[name+"-db"]
		Expect(p).NotTo(BeNil())
		Expect(p.Spec.Ingress[0].From).To(ContainElement(pgauditPeer(gitea)))
	})
})
