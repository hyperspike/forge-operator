/*
Copyright 2026 Dan Molik.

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
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"time"

	certv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	netv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
	valkeyv1 "hyperspike.io/valkey-operator/api/v1"
)

// fakeCheckReader answers each check Job by name.
type fakeCheckReader struct {
	mu      sync.Mutex
	results map[string]fakeCheck
}

// fakeJWKS prints the same key set for every registry-jwks Job.
type fakeJWKS string

func (f fakeJWKS) JWKS(context.Context, *batchv1.Job) ([]byte, bool, error) {
	return []byte("starting\n" + string(f) + "\n"), true, nil
}

type fakeCheck struct {
	exit int32
	out  string
}

func (f *fakeCheckReader) CheckResult(_ context.Context, job *batchv1.Job) (int32, []byte, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.results[job.Name]
	if !ok {
		return 0, nil, false, nil
	}
	return r.exit, []byte(r.out), true, nil
}

// checkLog is a check's termination message, as Hagane's --summary-file
// writes it: the plan and the results that didn't pass, blocks first.
func checkLog(plan string, results ...string) string {
	rs := make([]string, 0, len(results))
	for _, r := range results {
		check, status, _ := strings.Cut(r, "=")
		if status == "pass" {
			continue
		}
		rs = append(rs, fmt.Sprintf(`{"check":%q,"status":%q,"detail":"because"}`, check, status))
	}
	return `{"release":"0.43.0","plan":"` + plan + `","results":[` + strings.Join(rs, ",") + `]}`
}

var _ = Describe("Hagane upgrade check summary", func() {
	It("reads the summary Hagane writes", func() {
		out, err := os.ReadFile("testdata/hagane/upgrade-check-maintenance.json")
		Expect(err).NotTo(HaveOccurred())
		r, err := parseCheck(10, out)
		Expect(err).NotTo(HaveOccurred())
		Expect(r.Plan).To(Equal(planMaintenance))
		Expect(r.Release).To(Equal("0.43.0"))
		res := statusResults(r)
		Expect(res).To(HaveLen(3))
		Expect(res[0].Detail).To(Equal("2 pending migrations; 00281 is offline"))
		Expect(res[2].Detail).To(ContainSubstring("1 more results"), "what was cut is counted")
	})
	It("refuses a summary whose plan isn't its exit code, and a message that isn't one", func() {
		out, err := os.ReadFile("testdata/hagane/upgrade-check-maintenance.json")
		Expect(err).NotTo(HaveOccurred())
		_, err = parseCheck(0, out)
		Expect(err).To(MatchError(ContainSubstring("exited 0")))
		// FallbackToLogsOnError: the log's tail, when nothing was written.
		_, err = parseCheck(1, []byte("2026/12/28 ERROR hagane err=\"HAGANE_DATABASE_URL is not set\"\n"))
		Expect(err).To(MatchError(ContainSubstring("no summary")))
	})
	It("bounds the results it keeps", func() {
		rs := make([]string, 0, 40)
		for i := range 40 {
			rs = append(rs, fmt.Sprintf("c%d=block", i))
		}
		r, err := parseCheck(1, []byte(checkLog(planBlocked, rs...)))
		Expect(err).NotTo(HaveOccurred())
		Expect(statusResults(r)).To(HaveLen(maxCheckResults))
		Expect(truncate(strings.Repeat("x", 600), maxCheckDetail)).To(HaveLen(maxCheckDetail))
	})
	It("reads the exit code and summary from the check pod's status", func() {
		c := fake.NewClientBuilder().WithScheme(haganeScheme()).WithObjects(&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: DEFAULT, Labels: map[string]string{batchv1.JobNameLabel: "j"}},
			Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: checkContainer,
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 10, Message: "{}"}}}}},
		}).Build()
		exit, out, done, err := PodStatusCheckReader{Client: c}.CheckResult(context.Background(),
			&batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "j", Namespace: DEFAULT}})
		Expect(err).NotTo(HaveOccurred())
		Expect(done).To(BeTrue())
		Expect(exit).To(Equal(int32(10)))
		Expect(string(out)).To(Equal("{}"))
	})
})

var _ = Describe("Hagane upgrades", func() {
	ctx := context.Background()
	var (
		c      client.Client
		r      *HaganeReconciler
		h      *hyperv1.Hagane
		checks *fakeCheckReader
	)
	key := client.ObjectKey{Name: "hu", Namespace: DEFAULT}
	nn := func(name string) client.ObjectKey { return client.ObjectKey{Name: name, Namespace: DEFAULT} }
	reconcileOnce := func() ctrl.Result {
		GinkgoHelper()
		res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		h = &hyperv1.Hagane{}
		Expect(c.Get(ctx, key, h)).To(Succeed())
		return res
	}
	condition := func(t string) *metav1.Condition {
		GinkgoHelper()
		cond := meta.FindStatusCondition(h.Status.Conditions, t)
		Expect(cond).NotTo(BeNil(), t)
		return cond
	}
	get := func(obj client.Object, name string) {
		GinkgoHelper()
		Expect(c.Get(ctx, nn(name), obj)).To(Succeed(), name)
	}
	finishJob := func(name string, ok bool) {
		GinkgoHelper()
		job := &batchv1.Job{}
		get(job, name)
		t := batchv1.JobComplete
		if !ok {
			t = batchv1.JobFailed
		}
		job.Status.Conditions = []batchv1.JobCondition{{Type: t, Status: corev1.ConditionTrue}}
		Expect(c.Status().Update(ctx, job)).To(Succeed())
	}
	jobsLike := func(prefix string) []string {
		GinkgoHelper()
		jobs := &batchv1.JobList{}
		Expect(c.List(ctx, jobs)).To(Succeed())
		var out []string
		for _, j := range jobs.Items {
			if strings.HasPrefix(j.Name, prefix) {
				out = append(out, j.Name)
			}
		}
		return out
	}
	oneJob := func(prefix string) *batchv1.Job {
		GinkgoHelper()
		names := jobsLike(prefix)
		Expect(names).To(HaveLen(1), prefix)
		job := &batchv1.Job{}
		get(job, names[0])
		return job
	}
	// rollOut says the Deployment runs its template on every replica.
	rollOut := func() {
		GinkgoHelper()
		dep := &appsv1.Deployment{}
		get(dep, "hu")
		dep.Status.ObservedGeneration = dep.Generation
		dep.Status.Replicas, dep.Status.UpdatedReplicas, dep.Status.AvailableReplicas = 1, 1, 1
		Expect(c.Status().Update(ctx, dep)).To(Succeed())
	}
	setNodeSetVersion := func(v string) {
		GinkgoHelper()
		ns := &unstructured.Unstructured{}
		ns.SetGroupVersionKind(nodeSetGVK)
		get(ns, "hu-gitdb-node")
		Expect(unstructured.SetNestedField(ns.Object, v, "status", "currentVersion")).To(Succeed())
		Expect(c.Update(ctx, ns)).To(Succeed())
	}
	serverImage := func() string {
		GinkgoHelper()
		dep := &appsv1.Deployment{}
		get(dep, "hu")
		return dep.Spec.Template.Spec.Containers[0].Image
	}
	serverEnv := func() map[string]string {
		GinkgoHelper()
		dep := &appsv1.Deployment{}
		get(dep, "hu")
		env := map[string]string{}
		for _, e := range dep.Spec.Template.Spec.Containers[0].Env {
			env[e.Name] = e.Value
		}
		return env
	}
	// setSpec changes the spec, with the generation the API server would
	// give it (the fake client doesn't).
	setSpec := func(f func(*hyperv1.Hagane)) {
		GinkgoHelper()
		f(h)
		h.Generation++
		Expect(c.Update(ctx, h)).To(Succeed())
	}
	// finishMigration finishes the migrate Job, and makes the Deployment's
	// rollout start: the API server bumps a Deployment's generation when its
	// template changes, which the fake client doesn't.
	finishMigration := func(name string, ok bool) {
		GinkgoHelper()
		finishJob(name, ok)
		dep := &appsv1.Deployment{}
		get(dep, "hu")
		dep.Status.ObservedGeneration = dep.Generation - 1
		Expect(c.Status().Update(ctx, dep)).To(Succeed())
	}

	// install takes the sample to Ready, as the install spec does.
	install := func() {
		GinkgoHelper()
		reconcileOnce()
		cl := &cnpgv1.Cluster{}
		get(cl, "hu-db")
		cl.Status.ReadyInstances = 1
		Expect(c.Status().Update(ctx, cl)).To(Succeed())
		for _, name := range []string{"hu-hagane", "hu-gitdb", "hu-hagane-signals"} {
			db := &cnpgv1.Database{}
			get(db, name)
			db.Status.Applied = new(true)
			Expect(c.Status().Update(ctx, db)).To(Succeed())
		}
		for name, data := range map[string]map[string][]byte{
			"hu-db-app": {USERNAME: []byte(haganeOwnerRole), PASSWORD: []byte("pw")},
			"hu-valkey": {PASSWORD: []byte("vk")},
			"hu-ca":     {caCertKey: []byte("ca")},
			// As if bootstrapped: the bootstrap is the install spec's.
			"hu-gitdb-forge": {fieldToken: []byte("gdbs_forge"), "principal": []byte("42")},
		} {
			Expect(c.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: DEFAULT}, Data: data})).To(Succeed())
		}
		reconcileOnce()
		finishJob(oneJob("hu-gitdb-migrate-").Name, true)
		reconcileOnce()
		router := &appsv1.Deployment{}
		get(router, "hu-gitdb-router")
		router.Status.AvailableReplicas = 1
		Expect(c.Status().Update(ctx, router)).To(Succeed())
		setNodeSetVersion("0.46.0")
		vk := &valkeyv1.Valkey{}
		get(vk, "hu-valkey")
		vk.Status.Ready = true
		Expect(c.Status().Update(ctx, vk)).To(Succeed())
		finishJob(oneJob("hu-migrate-").Name, true)
		reconcileOnce()
		rollOut()
		reconcileOnce()
		Expect(condition(conditionReady).Status).To(Equal(metav1.ConditionTrue))
		Expect(h.Status.Image).To(Equal("ghcr.io/hyperspike/hagane:0.42.0"))
		Expect(h.Status.GitdbVersion).To(Equal("0.46.0"))
		Expect(h.Status.Upgrade).To(BeNil())
	}
	const (
		oldImage = "ghcr.io/hyperspike/hagane:0.42.0"
		newImage = "ghcr.io/hyperspike/hagane:0.43.0"
	)
	// upgradeTo asks for 0.43.0, and has its first check answer as given.
	upgradeTo := func(exit int32, log string) string {
		GinkgoHelper()
		setSpec(func(h *hyperv1.Hagane) { h.Spec.Version = "0.43.0" })
		reconcileOnce()
		Expect(h.Status.Upgrade).NotTo(BeNil())
		Expect(h.Status.Upgrade.Step).To(Equal(stepChecking))
		Expect(condition(conditionUpgrading).Reason).To(Equal(stepChecking))
		check := oneJob("hu-upgrade-check-")
		Expect(check.Spec.Template.Spec.Containers[0].Image).To(Equal(newImage))
		Expect(check.Spec.Template.Spec.Containers[0].Args).To(Equal([]string{"upgrade", "check", "--json", "--summary-file", "/dev/termination-log"}))
		Expect(check.Spec.Template.Spec.Containers[0].TerminationMessagePolicy).To(Equal(corev1.TerminationMessageFallbackToLogsOnError))
		Expect(serverImage()).To(Equal(oldImage), "held while it checks")
		checks.mu.Lock()
		checks.results[check.Name] = fakeCheck{exit: exit, out: log}
		checks.mu.Unlock()
		finishJob(check.Name, exit == 0)
		reconcileOnce()
		return check.Name
	}

	BeforeEach(func() {
		mapper := meta.NewDefaultRESTMapper(nil)
		for _, gvk := range []schema.GroupVersionKind{cnpgClusterGVK, cnpgDatabaseGVK, valkeyGVK, certificateGVK,
			issuerGVK, nodeSetGVK, gatewayV1.WithKind("HTTPRoute")} {
			mapper.Add(gvk, meta.RESTScopeNamespace)
		}
		s := haganeScheme()
		h = haganeSample("hu")
		// The split shape; one pod has its own tests.
		h.Status.Topology = topologyCell
		h.Spec.Valkey = &hyperv1.HaganeValkeySpec{}
		c = fake.NewClientBuilder().WithScheme(s).WithRESTMapper(mapper).WithObjects(h).
			WithStatusSubresource(&hyperv1.Hagane{}, &cnpgv1.Cluster{}, &cnpgv1.Database{}, &valkeyv1.Valkey{},
				&appsv1.Deployment{}, &appsv1.StatefulSet{}, &batchv1.Job{}, &corev1.Pod{}).Build()
		checks = &fakeCheckReader{results: map[string]fakeCheck{}}
		srv := httptest.NewTLSServer(http.NotFoundHandler())
		DeferCleanup(srv.Close)
		r = &HaganeReconciler{Client: c, Scheme: s, Recorder: events.NewFakeRecorder(1000),
			HTTP:         func([]byte) *http.Client { return srv.Client() },
			GitdbURL:     func(*hyperv1.Hagane) string { return srv.URL },
			UpgradeCheck: checks, RegistryJWKS: fakeJWKS(`{"keys":[{"kty":"EC","kid":"k1"}]}`)}
		install()
	})

	It("isn't an upgrade on the first install", func() {
		Expect(jobsLike("hu-upgrade-")).To(BeEmpty())
		Expect(meta.FindStatusCondition(h.Status.Conditions, conditionUpgrading)).To(BeNil())
	})

	It("migrates, then rolls, on an online plan", func() {
		upgradeTo(0, checkLog(planOnline, "version path=pass"))
		Expect(h.Status.Upgrade.Plan).To(Equal(planOnline))
		Expect(condition(conditionUpgradeBlocked).Status).To(Equal(metav1.ConditionFalse))
		Expect(jobsLike("hu-upgrade-maintenance-")).To(BeEmpty(), "no window online")
		reconcileOnce()
		Expect(h.Status.Upgrade.Step).To(Equal(stepMigrating))
		mig := oneJob("hu-migrate-" + haganeVersionSuffix(newImage))
		Expect(mig.Spec.Template.Spec.InitContainers[0].Image).To(Equal(newImage))
		Expect(serverImage()).To(Equal(oldImage), "serve never runs before its migration")

		finishMigration(mig.Name, true)
		reconcileOnce()
		Expect(serverImage()).To(Equal(newImage))
		Expect(h.Status.Upgrade.Step).To(Equal(stepRolling))
		Expect(h.Status.Image).To(Equal(oldImage), "not done until every pod runs it")
		rollOut()
		reconcileOnce()
		Expect(h.Status.Upgrade).To(BeNil())
		Expect(h.Status.Image).To(Equal(newImage))
		Expect(h.Status.Version).To(Equal("0.43.0"))
		Expect(condition(conditionUpgrading).Reason).To(Equal("Upgraded"))
		Expect(condition(conditionUpgrading).Message).To(ContainSubstring("plan online"))
		Expect(jobsLike("hu-upgrade-")).To(BeEmpty())
	})

	It("holds the running release while blocked, and checks again", func() {
		upgradeTo(1, checkLog(planBlocked, "backups=block", "config=warn"))
		Expect(h.Status.Upgrade.Step).To(Equal(stepBlocked))
		Expect(condition(conditionUpgradeBlocked).Reason).To(Equal(stepBlocked))
		Expect(condition(conditionUpgradeBlocked).Message).To(ContainSubstring("backups: because"))
		Expect(condition(conditionUpgrading).Status).To(Equal(metav1.ConditionFalse))
		Expect(h.Status.Upgrade.Results[0].Check).To(Equal("backups"))
		res := reconcileOnce()
		Expect(res.RequeueAfter).To(BeNumerically(">", 0))
		Expect(serverImage()).To(Equal(oldImage))
		Expect(jobsLike("hu-migrate-"+haganeVersionSuffix(newImage))).To(BeEmpty(), "no migration while blocked")

		By("checking again once the spec changes")
		setSpec(func(h *hyperv1.Hagane) { h.Spec.Upgrade.AllowNoBackup = true })
		reconcileOnce()
		Expect(h.Status.Upgrade.Attempt).To(Equal(int32(2)))
		check := oneJob("hu-upgrade-check-")
		Expect(check.Name).To(HaveSuffix("-2"), "the first attempt's Job is gone")
		Expect(check.Spec.Template.Spec.Containers[0].Args).To(ContainElement("--allow-no-backup"))
	})

	It("says a check that didn't report blocks, with its log", func() {
		upgradeTo(1, "2026/12/28 ERROR hagane err=\"HAGANE_DATABASE_URL is not set\"\n")
		Expect(condition(conditionUpgradeBlocked).Reason).To(Equal(reasonCheckFailed))
		Expect(condition(conditionUpgradeBlocked).Message).To(ContainSubstring("HAGANE_DATABASE_URL is not set"))
		Expect(serverImage()).To(Equal(oldImage))
	})

	It("blocks when the check's pod can't start, and fails a migration whose pod can't", func() {
		// stuck makes the Job name older than its start deadline, with a
		// pod that can't pull its image.
		created := func(name string, at time.Time) {
			GinkgoHelper()
			job := &batchv1.Job{}
			get(job, name)
			Expect(c.Delete(ctx, job)).To(Succeed())
			job.ResourceVersion = ""
			job.CreationTimestamp = metav1.NewTime(at)
			Expect(c.Create(ctx, job)).To(Succeed())
		}
		stuck := func(name string) {
			GinkgoHelper()
			created(name, time.Now().Add(-jobStartDeadline-time.Minute))
			Expect(c.Create(ctx, &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: name + "-x", Namespace: DEFAULT, Labels: map[string]string{batchv1.JobNameLabel: name}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "nope"}}},
				Status: corev1.PodStatus{Phase: corev1.PodPending, ContainerStatuses: []corev1.ContainerStatus{{Name: "c",
					State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff", Message: "manifest unknown"}}}}},
			})).To(Succeed())
		}
		setSpec(func(h *hyperv1.Hagane) { h.Spec.Version = "0.43.0" })
		reconcileOnce()
		check := oneJob("hu-upgrade-check-")
		created(check.Name, time.Now().Add(-time.Minute))
		wake, err := r.jobStartWake(ctx, h, time.Now())
		Expect(err).NotTo(HaveOccurred())
		Expect(wake).To(BeNumerically("~", jobStartDeadline-time.Minute, 5*time.Second), "woken at the start deadline")
		stuck(check.Name)
		reconcileOnce()
		get(check, check.Name)
		Expect(check.Annotations[jobStuckAnnotation]).To(ContainSubstring("ImagePullBackOff"))
		Expect(check.Spec.ActiveDeadlineSeconds).NotTo(BeNil(), "Kubernetes ends its pod")
		Expect(h.Status.Upgrade.Step).To(Equal(stepBlocked))
		Expect(condition(conditionUpgradeBlocked).Reason).To(Equal(reasonCheckFailed))
		Expect(condition(conditionUpgradeBlocked).Message).To(ContainSubstring("didn't run: its pod's container c can't start: ImagePullBackOff"))
		Expect(serverImage()).To(Equal(oldImage))

		By("failing a migration whose pod never starts")
		setSpec(func(h *hyperv1.Hagane) { h.Spec.Upgrade.AllowNoBackup = true })
		reconcileOnce()
		again := oneJob("hu-upgrade-check-").Name
		checks.mu.Lock()
		checks.results[again] = fakeCheck{exit: 0, out: checkLog(planOnline, "x=pass")}
		checks.mu.Unlock()
		finishJob(again, true)
		reconcileOnce()
		reconcileOnce()
		Expect(h.Status.Upgrade.Step).To(Equal(stepMigrating))
		stuck(oneJob("hu-migrate-" + haganeVersionSuffix(newImage)).Name)
		reconcileOnce()
		reconcileOnce()
		Expect(condition(conditionUpgrading).Reason).To(Equal(reasonUpgradeFailed))
		Expect(condition(conditionUpgrading).Message).To(ContainSubstring("because its pod's container c can't start"))
	})

	It("runs the API as search nodes, and rolls them after the Deployment", func() {
		nodesReady := func(n int32) {
			GinkgoHelper()
			sts := &appsv1.StatefulSet{}
			get(sts, "hu-search")
			sts.Status.ObservedGeneration = sts.Generation
			sts.Status.Replicas, sts.Status.UpdatedReplicas, sts.Status.ReadyReplicas = 3, n, n
			Expect(c.Status().Update(ctx, sts)).To(Succeed())
		}
		setSpec(func(h *hyperv1.Hagane) {
			h.Spec.Search = &hyperv1.HaganeSearchSpec{}
			h.Spec.Blobs = &hyperv1.HaganeBlobsSpec{URL: "s3://hagane/blobs"}
		})
		reconcileOnce()
		dep := &appsv1.Deployment{}
		get(dep, "hu")
		Expect(*dep.Spec.Replicas).To(BeZero(), "the nodes are the API")
		sts := &appsv1.StatefulSet{}
		get(sts, "hu-search")
		Expect(*sts.Spec.Replicas).To(Equal(int32(3)))
		Expect(sts.Spec.ServiceName).To(Equal("hu-search"))
		Expect(sts.Spec.VolumeClaimTemplates[0].Spec.Resources.Requests.Storage().String()).To(Equal("10Gi"))
		pod := sts.Spec.Template
		Expect(pod.Labels).To(HaveKeyWithValue(haganeServeLabel, "true"))
		Expect(pod.Labels["app.kubernetes.io/component"]).To(Equal(searchComponent), "not the Deployment's selector")
		env := pod.Spec.Containers[0].Env
		Expect(env[0].Name).To(Equal("HAGANE_SEARCH_NODE"), "before the advertise address names it")
		Expect(env[0].ValueFrom.FieldRef.FieldPath).To(Equal("metadata.name"))
		vals := map[string]string{}
		for _, e := range env {
			vals[e.Name] = e.Value
		}
		Expect(vals).To(HaveKeyWithValue("HAGANE_SEARCH_ADVERTISE", "$(HAGANE_SEARCH_NODE).hu-search.default.svc:9500"))
		Expect(vals).To(HaveKeyWithValue("HAGANE_SEARCH_DIR", searchDir))
		Expect(vals).To(HaveKeyWithValue("HAGANE_SEARCH_TLS_CA", searchTLSDir+"/ca.crt"))
		cert := &certv1.Certificate{}
		get(cert, "hu-search-tls")
		Expect(cert.Spec.IssuerRef.Name).To(Equal("hu-search-ca"), "a CA that signs nothing else")
		Expect(cert.Spec.DNSNames).To(ContainElement("*.hu-search.default.svc"))
		svc := &corev1.Service{}
		get(svc, "hu")
		Expect(svc.Spec.Selector).To(Equal(haganeServeSelector(h)))
		head := &corev1.Service{}
		get(head, "hu-search")
		Expect(head.Spec.ClusterIP).To(Equal(corev1.ClusterIPNone))
		pdb := &policyv1.PodDisruptionBudget{}
		get(pdb, "hu")
		Expect(pdb.Spec.Selector.MatchLabels).To(HaveKeyWithValue("app.kubernetes.io/component", searchComponent))
		np := &netv1.NetworkPolicy{}
		get(np, "hu")
		Expect(np.Spec.PodSelector.MatchLabels).To(Equal(haganeServeSelector(h)))
		Expect(np.Spec.Ingress[2].Ports[0].Port.IntVal).To(Equal(int32(searchPort)))
		Expect(condition(conditionSearchReady).Status).To(Equal(metav1.ConditionFalse))
		Expect(condition(conditionReady).Status).To(Equal(metav1.ConditionFalse))

		nodesReady(3)
		reconcileOnce()
		Expect(condition(conditionSearchReady).Status).To(Equal(metav1.ConditionTrue))
		Expect(condition(conditionReady).Status).To(Equal(metav1.ConditionTrue))

		By("rolling the nodes after the Deployment")
		upgradeTo(0, checkLog(planOnline))
		reconcileOnce()
		finishMigration(oneJob("hu-migrate-"+haganeVersionSuffix(newImage)).Name, true)
		reconcileOnce()
		get(dep, "hu")
		dep.Status = appsv1.DeploymentStatus{ObservedGeneration: dep.Generation}
		Expect(c.Status().Update(ctx, dep)).To(Succeed(), "no replicas, so rolled out at once")
		get(sts, "hu-search")
		Expect(sts.Spec.Template.Spec.Containers[0].Image).To(Equal(newImage), "the nodes' template moved with the Deployment's")
		nodesReady(0) // as the StatefulSet controller says of a new template
		reconcileOnce()
		Expect(condition(conditionUpgrading).Message).To(ContainSubstring("search nodes"))
		Expect(h.Status.Upgrade).NotTo(BeNil())
		nodesReady(3)
		reconcileOnce()
		Expect(h.Status.Upgrade).To(BeNil())
		Expect(h.Status.Image).To(Equal(newImage))

		By("going back to the Deployment without search")
		setSpec(func(h *hyperv1.Hagane) { h.Spec.Search = nil })
		reconcileOnce()
		Expect(apierrors.IsNotFound(c.Get(ctx, nn("hu-search"), &appsv1.StatefulSet{}))).To(BeTrue())
		get(dep, "hu")
		Expect(*dep.Spec.Replicas).To(Equal(int32(1)))
		Expect(meta.FindStatusCondition(h.Status.Conditions, conditionSearchReady)).To(BeNil())
	})

	It("serves the registry: the door, distribution with the keys it trusts, and their routes", func() {
		setSpec(func(h *hyperv1.Hagane) {
			h.Spec.Registry = &hyperv1.HaganeRegistrySpec{Host: "cr.example.com"}
		})
		reconcileOnce()
		Expect(condition(conditionRegistryReady).Status).To(Equal(metav1.ConditionFalse))
		Expect(condition(conditionReady).Reason).To(Equal("RegistryNotReady"))
		jwksJob := oneJob("hu-registry-jwks-")
		Expect(jwksJob.Spec.Template.Spec.Containers[0].Args).To(Equal([]string{"registry-jwks", "--out", "/dev/termination-log"}))
		Expect(apierrors.IsNotFound(c.Get(ctx, nn("hu-distribution"), &appsv1.Deployment{}))).To(BeTrue(),
			"distribution reads the keys only at start, so it waits for them")

		finishJob(jwksJob.Name, true)
		reconcileOnce()
		jwks := &corev1.Secret{}
		get(jwks, "hu-registry-jwks")
		Expect(string(jwks.Data[jwksKey])).To(Equal(`{"keys":[{"kty":"EC","kid":"k1"}]}` + "\n"))
		Expect(jwks.Annotations).To(HaveKeyWithValue(jwksPrintedImage, oldImage))
		Expect(apierrors.IsNotFound(c.Get(ctx, nn(jwksJob.Name), &batchv1.Job{}))).To(BeTrue(), "the Job is deleted once read")

		dist := &appsv1.Deployment{}
		get(dist, "hu-distribution")
		Expect(dist.Spec.Strategy.Type).To(Equal(appsv1.RecreateDeploymentStrategyType), "one volume")
		Expect(dist.Spec.Template.Spec.Containers[0].Image).To(Equal(distributionImage))
		firstHash := dist.Spec.Template.Annotations[haganeConfigHash]
		cfg := &corev1.Secret{}
		get(cfg, "hu-distribution")
		Expect(string(cfg.Data[distributionConfigKey])).To(ContainSubstring(`"rootdirectory": "/var/lib/registry"`))
		Expect(string(cfg.Data[distributionConfigKey])).To(ContainSubstring(`"issuer": "hagane-registry"`))
		Expect(cfg.Data["http-secret"]).To(HaveLen(32))
		Expect(c.Get(ctx, nn("hu-distribution"), &corev1.PersistentVolumeClaim{})).To(Succeed())

		door := &appsv1.Deployment{}
		get(door, "hu-registry")
		pod := door.Spec.Template.Spec
		Expect(pod.Containers[0].Args).To(Equal([]string{"registry"}))
		Expect(pod.Volumes).NotTo(ContainElement(HaveField("Name", "blobs")), "the API's volume is serve's alone")
		env := map[string]string{}
		for _, e := range pod.Containers[0].Env {
			env[e.Name] = e.Value
		}
		Expect(env).To(HaveKeyWithValue("HAGANE_REGISTRY_STORAGE_URL", "http://hu-distribution.default.svc:5000"))
		Expect(env).To(HaveKeyWithValue("HAGANE_REGISTRY_URL", "https://cr.example.com"))
		Expect(env).NotTo(HaveKey("HAGANE_REGISTRY_BUCKET_URL"), "Hagane can't reach distribution's volume")
		Expect(serverEnv()).To(HaveKeyWithValue("HAGANE_REGISTRY_STORAGE_URL", "http://hu-distribution.default.svc:5000"))

		ing := &netv1.Ingress{}
		get(ing, "hu")
		Expect(ing.Spec.TLS[0].Hosts).To(ContainElement("cr.example.com"))
		Expect(ing.Spec.Rules).To(HaveLen(2))
		Expect(ing.Spec.Rules[0].HTTP.Paths[0].Path).To(Equal(registryPath))
		Expect(ing.Spec.Rules[0].HTTP.Paths[0].Backend.Service.Name).To(Equal("hu-registry"))
		Expect(ing.Spec.Rules[1].Host).To(Equal("cr.example.com"))
		cert := &certv1.Certificate{}
		get(cert, "hu-tls")
		Expect(cert.Spec.DNSNames).To(ContainElement("cr.example.com"))
		np := &netv1.NetworkPolicy{}
		get(np, "hu-distribution")
		Expect(np.Spec.Ingress[0].From).To(HaveLen(2), "the door and serve only")

		for _, name := range []string{"hu-registry", "hu-distribution"} {
			d := &appsv1.Deployment{}
			get(d, name)
			d.Status.ObservedGeneration = d.Generation
			d.Status.Replicas, d.Status.UpdatedReplicas, d.Status.AvailableReplicas = 1, 1, 1
			Expect(c.Status().Update(ctx, d)).To(Succeed())
		}
		res := reconcileOnce()
		Expect(condition(conditionRegistryReady).Status).To(Equal(metav1.ConditionTrue))
		Expect(condition(conditionReady).Status).To(Equal(metav1.ConditionTrue))
		Expect(res.RequeueAfter).To(BeNumerically("<=", jwksRefresh), "to print the keys again")

		By("printing the keys again an hour on, and rolling distribution when they change")
		get(jwks, "hu-registry-jwks")
		jwks.Annotations[jwksPrintedAt] = time.Now().Add(-2 * jwksRefresh).UTC().Format(time.RFC3339)
		Expect(c.Update(ctx, jwks)).To(Succeed())
		r.RegistryJWKS = fakeJWKS(`{"keys":[{"kty":"EC","kid":"k1"},{"kty":"EC","kid":"k2"}]}`)
		reconcileOnce()
		finishJob(oneJob("hu-registry-jwks-").Name, true)
		reconcileOnce()
		get(dist, "hu-distribution")
		Expect(dist.Spec.Template.Annotations[haganeConfigHash]).NotTo(Equal(firstHash))

		By("rolling the door last in an upgrade")
		upgradeTo(0, checkLog(planOnline))
		reconcileOnce()
		finishMigration(oneJob("hu-migrate-"+haganeVersionSuffix(newImage)).Name, true)
		reconcileOnce()
		rollOut()
		get(door, "hu-registry")
		door.Status.UpdatedReplicas = 0
		Expect(c.Status().Update(ctx, door)).To(Succeed())
		reconcileOnce()
		Expect(condition(conditionUpgrading).Message).To(ContainSubstring("registry door"))
		get(door, "hu-registry")
		Expect(door.Spec.Template.Spec.Containers[0].Image).To(Equal(newImage))
		door.Status.UpdatedReplicas = 1
		Expect(c.Status().Update(ctx, door)).To(Succeed())
		reconcileOnce()
		Expect(h.Status.Upgrade).To(BeNil())
		Expect(oneJob("hu-registry-jwks-").Spec.Template.Spec.Containers[0].Image).To(Equal(newImage),
			"a new image prints the keys again")
	})

	It("reads registry-jwks' keys from its pod's termination message", func() {
		job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "hu-registry-jwks-x", Namespace: DEFAULT}}
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "hu-registry-jwks-x-1", Namespace: DEFAULT,
			Labels: map[string]string{batchv1.JobNameLabel: job.Name}}}
		Expect(c.Create(ctx, pod)).To(Succeed())
		reader := PodStatusJWKSReader{Client: c}
		_, ok, err := reader.JWKS(ctx, job)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeFalse(), "not finished")
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: jwksContainer, State: corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{Message: `{"keys":[{"kty":"EC"}]}`}}}}
		Expect(c.Status().Update(ctx, pod)).To(Succeed())
		out, ok, err := reader.JWKS(ctx, job)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())
		jwks, err := parseJWKS(out)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(jwks)).To(Equal(`{"keys":[{"kty":"EC"}]}` + "\n"))
	})

	It("keeps the registry's bytes in spec.blobs' bucket when asked", func() {
		setSpec(func(h *hyperv1.Hagane) {
			h.Spec.Blobs = &hyperv1.HaganeBlobsSpec{URL: "s3://forge-data/blobs", Endpoint: "http://minio:9000", PathStyle: true,
				CredentialsSecret: &corev1.LocalObjectReference{Name: "s3"}}
			h.Spec.Registry = &hyperv1.HaganeRegistrySpec{Replicas: new(int32(2)), Bucket: &hyperv1.HaganeRegistryBucketSpec{}}
		})
		reconcileOnce()
		finishJob(oneJob("hu-registry-jwks-").Name, true)
		reconcileOnce()
		cfg := &corev1.Secret{}
		get(cfg, "hu-distribution")
		var parsed struct {
			Storage map[string]map[string]any `json:"storage"`
		}
		Expect(json.Unmarshal(cfg.Data[distributionConfigKey], &parsed)).To(Succeed())
		Expect(parsed.Storage["s3"]).To(Equal(map[string]any{"region": "us-east-1", "bucket": "forge-data",
			"rootdirectory": "/blobs/registry", "regionendpoint": "http://minio:9000", "forcepathstyle": true}))
		Expect(parsed.Storage["redirect"]).To(HaveKeyWithValue("disable", true), "a custom endpoint may be the cluster's only")
		dist := &appsv1.Deployment{}
		get(dist, "hu-distribution")
		Expect(*dist.Spec.Replicas).To(Equal(int32(2)))
		Expect(dist.Spec.Template.Spec.Containers[0].EnvFrom[0].SecretRef.Name).To(Equal("s3"))
		Expect(serverEnv()).To(HaveKeyWithValue("HAGANE_REGISTRY_BUCKET_URL", "s3://forge-data/blobs/registry"))
		Expect(serverEnv()).To(HaveKeyWithValue("HAGANE_REGISTRY_BUCKET_S3_PATH_STYLE", "1"))
		Expect(apierrors.IsNotFound(c.Get(ctx, nn("hu-distribution"), &corev1.PersistentVolumeClaim{}))).To(BeTrue())

		By("deleting the door and distribution, and keeping the bytes, without spec.registry")
		setSpec(func(h *hyperv1.Hagane) { h.Spec.Registry = nil })
		reconcileOnce()
		Expect(apierrors.IsNotFound(c.Get(ctx, nn("hu-registry"), &appsv1.Deployment{}))).To(BeTrue())
		Expect(apierrors.IsNotFound(c.Get(ctx, nn("hu-distribution"), &appsv1.Deployment{}))).To(BeTrue())
		Expect(c.Get(ctx, nn("hu-distribution"), &corev1.Secret{})).To(Succeed())
		Expect(meta.FindStatusCondition(h.Status.Conditions, conditionRegistryReady)).To(BeNil())
		Expect(serverEnv()).NotTo(HaveKey("HAGANE_REGISTRY_STORAGE_URL"))
	})

	It("turns the code graph on: its database, roles and logins, migrated, and serve's DSNs", func() {
		setSpec(func(h *hyperv1.Hagane) {
			h.Spec.Graph = &hyperv1.HaganeGraphSpec{Builders: new(int32(2)), Analysis: new(false)}
		})
		reconcileOnce()
		owner := &corev1.Secret{}
		get(owner, "hu-graph-owner")
		Expect(owner.Type).To(Equal(corev1.SecretTypeBasicAuth))
		Expect(string(owner.Data[corev1.BasicAuthUsernameKey])).To(Equal(graphOwnerRole))
		cl := &cnpgv1.Cluster{}
		get(cl, "hu-db")
		Expect(cl.Spec.Managed).NotTo(BeNil(), "set on the existing Cluster too")
		Expect(cl.Spec.Managed.Roles).To(ContainElement(SatisfyAll(
			HaveField("Name", graphReaderRole), HaveField("BypassRLS", true), HaveField("Login", false))))
		Expect(cl.Spec.Managed.Roles).To(ContainElement(SatisfyAll(
			HaveField("Name", graphOwnerRole), HaveField("CreateRole", true),
			HaveField("InRoles", []string{graphReaderRole}), HaveField("PasswordSecret.Name", "hu-graph-owner"))))
		db := &cnpgv1.Database{}
		get(db, "hu-codeboard")
		Expect(db.Spec.Name).To(Equal(graphDatabase))
		Expect(db.Spec.Owner).To(Equal(graphOwnerRole))
		Expect(db.Spec.Extensions).To(HaveLen(3))
		Expect(condition(conditionDatabaseReady).Status).To(Equal(metav1.ConditionFalse), "until codeboard is made")
		dbSecret := &corev1.Secret{}
		get(dbSecret, "hu-db")
		Expect(string(dbSecret.Data["graph-migrate-url"])).To(HavePrefix("postgres://hagane_graph_owner:"))
		Expect(string(dbSecret.Data["graph-app-url"])).To(ContainSubstring("hagane_graph_app:"))
		Expect(string(dbSecret.Data["graph-app-url"])).To(ContainSubstring("/codeboard?sslmode=verify-full"))

		db.Status.Applied = new(true)
		Expect(c.Status().Update(ctx, db)).To(Succeed())
		reconcileOnce()
		migrate := oneJob(haganeMigrateJobName(h, oldImage))
		Expect(migrate.Name).NotTo(Equal("hu-migrate-"+haganeVersionSuffix(oldImage)), "a migration of its own, for the graph")
		pod := migrate.Spec.Template.Spec
		Expect(pod.InitContainers[0].Env).To(ContainElement(HaveField("Name", "HAGANE_GRAPH_MIGRATE_DATABASE_URL")))
		Expect(pod.Containers[0].Args).To(Equal([]string{"setup-roles", "--app-password-file", "/etc/hagane/db/app-password",
			"--graph-login", "app=hagane_graph_app:/etc/hagane/db/graph-app-password",
			"--graph-login", "graph=hagane_graph_analytics:/etc/hagane/db/graph-analytics-password",
			"--graph-login", "reference=hagane_graph_reference:/etc/hagane/db/graph-reference-password"}))
		Expect(pod.Volumes).To(ContainElement(SatisfyAll(HaveField("Name", "db"), HaveField("Secret.Items", HaveLen(4)))))
		finishJob(migrate.Name, true)
		reconcileOnce()
		dep := &appsv1.Deployment{}
		get(dep, "hu")
		env := map[string]string{}
		refs := map[string]string{}
		for _, e := range dep.Spec.Template.Spec.Containers[0].Env {
			env[e.Name] = e.Value
			if e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil {
				refs[e.Name] = e.ValueFrom.SecretKeyRef.Key
			}
		}
		Expect(refs).To(HaveKeyWithValue("HAGANE_GRAPH_DATABASE_URL", "graph-app-url"))
		Expect(refs).To(HaveKeyWithValue("HAGANE_GRAPH_ANALYTICS_DATABASE_URL", "graph-analytics-url"))
		Expect(refs).To(HaveKeyWithValue("HAGANE_GRAPH_REFERENCE_DATABASE_URL", "graph-reference-url"))
		Expect(refs).NotTo(HaveKey("HAGANE_GRAPH_MIGRATE_DATABASE_URL"), "serve doesn't migrate the graph")
		Expect(env).To(HaveKeyWithValue("HAGANE_GRAPH_BUILDERS", "2"))
		Expect(env).To(HaveKeyWithValue("HAGANE_GRAPH_ANALYSIS", "off"))

		By("leaving the roles alone when it is turned off")
		setSpec(func(h *hyperv1.Hagane) { h.Spec.Graph = nil })
		reconcileOnce()
		get(cl, "hu-db")
		Expect(cl.Spec.Managed).To(BeNil())
	})

	It("mails through spec.smtp, its login from the spec's Secrets", func() {
		setSpec(func(h *hyperv1.Hagane) {
			h.Spec.SMTP = &hyperv1.SMTPSpec{Host: "mail.example.com", Protocol: "smtps", From: "Hagane <hagane@example.com>",
				User:     &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "mail"}, Key: USERNAME},
				Password: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "mail"}, Key: PASSWORD}}
		})
		reconcileOnce()
		Expect(condition(conditionMailReady).Reason).To(Equal("SecretMissing"))
		Expect(apierrors.IsNotFound(c.Get(ctx, nn("hu-smtp"), &corev1.Secret{}))).To(BeTrue())
		dep := &appsv1.Deployment{}
		get(dep, "hu")
		Expect(dep.Spec.Template.Spec.Containers[0].Env).To(ContainElement(SatisfyAll(
			HaveField("Name", "HAGANE_SMTP_URL"), HaveField("ValueFrom.SecretKeyRef.Optional", HaveValue(BeTrue())))),
			"Hagane starts without mail until then")
		Expect(serverEnv()).To(HaveKeyWithValue("HAGANE_EMAIL_FROM", "Hagane <hagane@example.com>"))
		before := dep.Spec.Template.Annotations[haganeConfigHash]

		Expect(c.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "mail", Namespace: DEFAULT},
			Data: map[string][]byte{USERNAME: []byte("hagane"), PASSWORD: []byte("p@ss/word")}})).To(Succeed())
		reconcileOnce()
		smtp := &corev1.Secret{}
		get(smtp, "hu-smtp")
		Expect(string(smtp.Data[smtpURLKey])).To(Equal("smtps://hagane:p%40ss%2Fword@mail.example.com:465"))
		Expect(condition(conditionMailReady).Status).To(Equal(metav1.ConditionTrue))
		get(dep, "hu")
		Expect(dep.Spec.Template.Annotations[haganeConfigHash]).NotTo(Equal(before), "a new URL rolls the pods")
		Expect(haganeSMTPURL(&hyperv1.SMTPSpec{Host: "relay.local", Protocol: "smtp"}, "", "")).To(Equal("smtp://relay.local:25?tls=off"))
		Expect(haganeSMTPURL(&hyperv1.SMTPSpec{Host: "mx", Port: 2525}, "u", "")).To(Equal("smtp://u@mx:2525"))
	})

	It("mounts the licence where serve installs it from", func() {
		setSpec(func(h *hyperv1.Hagane) { h.Spec.Licence = &corev1.LocalObjectReference{Name: "hagane-licence"} })
		reconcileOnce()
		Expect(serverEnv()).To(HaveKeyWithValue("HAGANE_LICENCE_FILE", "/etc/hagane/licence/licence"))
		dep := &appsv1.Deployment{}
		get(dep, "hu")
		Expect(dep.Spec.Template.Spec.Volumes).To(ContainElement(SatisfyAll(HaveField("Name", "licence"),
			HaveField("Secret.SecretName", "hagane-licence"), HaveField("Secret.Items", HaveLen(1)))))
		Expect(haganeInputSecrets(h)).To(ContainElement("hagane-licence"), "a new licence rolls the pods")
	})

	It("makes the enterprise without identity providers", func() {
		setSpec(func(h *hyperv1.Hagane) { h.Spec.Enterprise = &hyperv1.HaganeEnterpriseSpec{Slug: testOrgName} })
		reconcileOnce()
		ent := oneJob("hu-enterprise-")
		Expect(ent.Spec.Template.Spec.Containers[0].Args).To(Equal([]string{"enterprise", "create", testOrgName}))
		finishJob(ent.Name, true)
		reconcileOnce()
		Expect(h.Status.Enterprise).To(Equal(testOrgName))
		Expect(meta.FindStatusCondition(h.Status.Conditions, conditionIdentityProvidersReady)).To(BeNil())
	})

	It("makes the enterprise, adds its identity providers once, sets them as the spec changes, and disables the gone", func() {
		const kcSlug, entraSlug = "keycloak", "entra"
		Expect(c.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "kc", Namespace: DEFAULT},
			Data: map[string][]byte{"value": []byte("s1\n")}})).To(Succeed())
		idp := hyperv1.HaganeIdentityProviderSpec{Slug: kcSlug, Name: "Keycloak",
			Issuer: "https://kc.example.com/realms/hagane", ClientID: "hagane-kc",
			ClientSecret: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "kc"}, Key: "value"}}
		entra := hyperv1.HaganeIdentityProviderSpec{Slug: entraSlug, ClientID: "hagane-entra",
			EntraTenant: "0b5d3f5e-1111-4222-8333-444455556666", AutoProvision: true}
		providers := func(ps ...hyperv1.HaganeIdentityProviderSpec) {
			GinkgoHelper()
			setSpec(func(h *hyperv1.Hagane) {
				h.Spec.Enterprise = &hyperv1.HaganeEnterpriseSpec{Slug: testOrgName, Name: "Acme"}
				h.Spec.IdentityProviders = ps
			})
		}
		// done finishes the one Job named like prefix, and says its args.
		done := func(prefix string) []string {
			GinkgoHelper()
			reconcileOnce()
			job := oneJob(prefix)
			finishJob(job.Name, true)
			reconcileOnce()
			return job.Spec.Template.Spec.Containers[0].Args
		}
		providers(idp, entra)
		reconcileOnce()
		Expect(jobsLike("hu-idp-")).To(BeEmpty(), "the enterprise first")
		ent := oneJob("hu-enterprise-")
		Expect(ent.Spec.Template.Spec.Containers[0].Args).To(Equal([]string{"enterprise", "create", testOrgName, "--name", "Acme"}))
		finishJob(ent.Name, true)
		reconcileOnce()
		Expect(h.Status.Enterprise).To(Equal(testOrgName))
		jobs := jobsLike("hu-idp-add-")
		Expect(jobs).To(HaveLen(2))
		args := map[string][]string{}
		var kcJob, entraJob string
		for _, name := range jobs {
			job := &batchv1.Job{}
			get(job, name)
			a := job.Spec.Template.Spec.Containers[0].Args
			args[a[2]] = a
			if a[2] == kcSlug {
				kcJob = name
				Expect(job.Spec.Template.Spec.Volumes).To(ContainElement(SatisfyAll(
					HaveField("Name", "idp-secret"), HaveField("Secret.SecretName", "kc"))))
			} else {
				entraJob = name
			}
		}
		Expect(args[kcSlug]).To(Equal([]string{idpContainer, "add", kcSlug, "--enterprise", testOrgName, "--client-id", "hagane-kc",
			"--issuer", "https://kc.example.com/realms/hagane", "--name", "Keycloak",
			"--client-secret-file", "/etc/hagane/idp/client-secret"}))
		Expect(args[entraSlug]).To(Equal([]string{idpContainer, "add", entraSlug, "--enterprise", testOrgName, "--client-id", "hagane-entra",
			"--entra-tenant", "0b5d3f5e-1111-4222-8333-444455556666", "--auto-provision"}))
		Expect(condition(conditionIdentityProvidersReady).Status).To(Equal(metav1.ConditionFalse))

		By("taking a provider that is already there, and setting it from the spec")
		finishJob(kcJob, true)
		finishJob(entraJob, false)
		Expect(c.Create(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: entraJob + "-x", Namespace: DEFAULT,
			Labels: map[string]string{batchv1.JobNameLabel: entraJob}}})).To(Succeed())
		pod := &corev1.Pod{}
		get(pod, entraJob+"-x")
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: idpContainer, State: corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{ExitCode: 1,
				Message: `level=ERROR msg=hagane err="ERROR: duplicate key value violates unique constraint (SQLSTATE 23505)"`}}}}
		Expect(c.Status().Update(ctx, pod)).To(Succeed())
		reconcileOnce() // keycloak added, entra taken over
		Expect(done("hu-idp-set-")).To(Equal([]string{idpContainer, "set", entraSlug, "--client-id", "hagane-entra", "--name", entraSlug,
			"--auto-provision=true", "--disabled=false"}))
		Expect(jobsLike("hu-idp-")).To(BeEmpty())
		Expect(condition(conditionIdentityProvidersReady).Status).To(Equal(metav1.ConditionTrue))

		By("setting a changed secret with idp secret")
		kc := &corev1.Secret{}
		get(kc, "kc")
		kc.Data["value"] = []byte("s2")
		Expect(c.Update(ctx, kc)).To(Succeed())
		Expect(done("hu-idp-secret-")).To(Equal([]string{idpContainer, objectSecretKey, kcSlug,
			"--client-secret-file", "/etc/hagane/idp/client-secret"}))
		Expect(condition(conditionIdentityProvidersReady).Status).To(Equal(metav1.ConditionTrue))

		By("setting a changed name with idp set")
		idp.Name = "Keycloak SSO"
		providers(idp, entra)
		Expect(done("hu-idp-set-")).To(ContainElements("--name", "Keycloak SSO"))
		Expect(condition(conditionIdentityProvidersReady).Status).To(Equal(metav1.ConditionTrue))

		By("disabling one that left the spec, and enabling it when it comes back")
		providers(idp)
		Expect(done("hu-idp-disable-")).To(Equal([]string{idpContainer, "set", entraSlug, "--disabled=true"}))
		Expect(h.Status.IdentityProviders).To(ContainElement(SatisfyAll(HaveField("Slug", entraSlug), HaveField("Disabled", true))))
		reconcileOnce()
		Expect(jobsLike("hu-idp-")).To(BeEmpty(), "once")
		providers(idp, entra)
		Expect(done("hu-idp-set-")).To(ContainElement("--disabled=false"))
		Expect(h.Status.IdentityProviders).To(ContainElement(SatisfyAll(HaveField("Slug", entraSlug), HaveField("Disabled", false))))

		By("reporting a change Hagane keeps")
		idp.Issuer = "https://kc2.example.com/realms/hagane"
		providers(idp, entra)
		reconcileOnce()
		Expect(jobsLike("hu-idp-")).To(BeEmpty())
		Expect(condition(conditionIdentityProvidersReady).Reason).To(Equal("ChangedInSpec"))
	})

	It("drains, migrates, rolls and ends the window, in that order, on a maintenance plan", func() {
		upgradeTo(10, checkLog(planMaintenance, "schema: hagane=warn"))
		reconcileOnce()
		Expect(h.Status.Upgrade.Step).To(Equal(stepDraining))
		on := oneJob("hu-upgrade-maintenance-on-")
		Expect(on.Spec.Template.Spec.Containers[0].Image).To(Equal(oldImage), "the running release turns it on")
		Expect(on.Spec.Template.Spec.Containers[0].Args).To(Equal([]string{"maintenance", "on", "--drain", "10m0s",
			"--reason", "upgrade to " + newImage, "--wait"}))
		Expect(jobsLike("hu-migrate-"+haganeVersionSuffix(newImage))).To(BeEmpty(), "no migration before read-only")
		Expect(condition(conditionUpgrading).Reason).To(Equal(stepDraining))

		finishJob(on.Name, true)
		reconcileOnce()
		Expect(h.Status.Upgrade.MaintenanceOn).To(BeTrue())
		reconcileOnce()
		mig := oneJob("hu-migrate-" + haganeVersionSuffix(newImage))
		finishMigration(mig.Name, true)
		reconcileOnce()
		Expect(serverImage()).To(Equal(newImage))
		Expect(jobsLike("hu-upgrade-maintenance-off-")).To(BeEmpty(), "the window stays on until the roll is done")
		rollOut()
		reconcileOnce()
		Expect(h.Status.Upgrade.Step).To(Equal(stepEnding))
		off := oneJob("hu-upgrade-maintenance-off-")
		Expect(off.Spec.Template.Spec.Containers[0].Image).To(Equal(newImage))
		Expect(off.Spec.Template.Spec.Containers[0].Args).To(Equal([]string{"maintenance", "off"}))
		finishJob(off.Name, true)
		reconcileOnce()
		Expect(h.Status.Upgrade).To(BeNil())
		Expect(h.Status.Image).To(Equal(newImage))
		Expect(condition(conditionUpgrading).Message).To(ContainSubstring("plan maintenance"))
	})

	It("waits for the annotation when maintenance is denied", func() {
		setSpec(func(h *hyperv1.Hagane) { h.Spec.Upgrade.Maintenance = "Deny" })
		upgradeTo(10, checkLog(planMaintenance))
		Expect(h.Status.Upgrade.Step).To(Equal(stepMaintenanceNeeded))
		Expect(condition(conditionUpgradeBlocked).Reason).To(Equal(stepMaintenanceNeeded))
		reconcileOnce()
		Expect(jobsLike("hu-upgrade-maintenance-on-")).To(BeEmpty())
		Expect(h.Status.Upgrade.Attempt).To(Equal(int32(1)), "waiting isn't checking again")

		// An annotation isn't the spec: its generation stays.
		h.Annotations = map[string]string{allowMaintenanceAnnotation: newImage}
		Expect(c.Update(ctx, h)).To(Succeed())
		reconcileOnce()
		reconcileOnce()
		Expect(h.Status.Upgrade.Step).To(Equal(stepDraining))
		Expect(jobsLike("hu-upgrade-maintenance-on-")).To(HaveLen(1))
	})

	It("upgrades gitdb first", func() {
		setSpec(func(h *hyperv1.Hagane) { h.Spec.Gitdb.Version = "0.47.0" })
		upgradeTo(0, checkLog(planOnline))
		reconcileOnce()
		Expect(h.Status.Upgrade.Step).To(Equal(stepGitdb))
		Expect(h.Status.Upgrade.GitdbTo).To(Equal("0.47.0"))
		Expect(jobsLike("hu-gitdb-migrate-" + haganeVersionSuffix("ghcr.io/hyperspike/gitdb-admin:0.47.0"))).To(HaveLen(1))
		Expect(serverImage()).To(Equal(oldImage))
		Expect(jobsLike("hu-migrate-"+haganeVersionSuffix(newImage))).To(BeEmpty(), "Hagane waits for gitdb")

		finishJob(oneJob("hu-gitdb-migrate-"+haganeVersionSuffix("ghcr.io/hyperspike/gitdb-admin:0.47.0")).Name, true)
		reconcileOnce()
		ns := &unstructured.Unstructured{}
		ns.SetGroupVersionKind(nodeSetGVK)
		get(ns, "hu-gitdb-node")
		v, _, _ := unstructured.NestedString(ns.Object, "spec", "version")
		Expect(v).To(Equal("0.47.0"))
		Expect(h.Status.Upgrade.Step).To(Equal(stepGitdb), "until the nodes run it")

		setNodeSetVersion("0.47.0")
		reconcileOnce()
		reconcileOnce()
		Expect(h.Status.Upgrade.Step).To(Equal(stepMigrating))
		Expect(jobsLike("hu-migrate-" + haganeVersionSuffix(newImage))).To(HaveLen(1))
	})

	It("stops on a failed Job, and goes on once it is deleted", func() {
		upgradeTo(10, checkLog(planMaintenance))
		reconcileOnce()
		on := oneJob("hu-upgrade-maintenance-on-")
		finishJob(on.Name, false)
		reconcileOnce()
		Expect(condition(conditionUpgrading).Reason).To(Equal(reasonUpgradeFailed))
		Expect(condition(conditionUpgrading).Message).To(ContainSubstring(on.Name))
		Expect(h.Status.Upgrade.Step).To(Equal(stepDraining))
		reconcileOnce()
		Expect(condition(conditionUpgrading).Reason).To(Equal(reasonUpgradeFailed), "stays stopped")

		Expect(c.Delete(ctx, on)).To(Succeed())
		reconcileOnce()
		Expect(condition(conditionUpgrading).Reason).To(Equal(stepDraining))
		Expect(jobsLike("hu-upgrade-maintenance-on-")).To(HaveLen(1))
	})

	It("stays in maintenance when a migration fails inside the window", func() {
		upgradeTo(10, checkLog(planMaintenance))
		reconcileOnce()
		finishJob(oneJob("hu-upgrade-maintenance-on-").Name, true)
		reconcileOnce()
		reconcileOnce()
		finishMigration(oneJob("hu-migrate-"+haganeVersionSuffix(newImage)).Name, false)
		reconcileOnce()
		Expect(condition(conditionUpgrading).Reason).To(Equal(reasonUpgradeFailed))
		Expect(condition(conditionUpgrading).Message).To(ContainSubstring("stays in maintenance"))
		Expect(serverImage()).To(Equal(oldImage))
		Expect(jobsLike("hu-upgrade-maintenance-off-")).To(BeEmpty())
	})

	It("resumes from its Jobs after a restart", func() {
		upgradeTo(10, checkLog(planMaintenance))
		reconcileOnce()
		on := oneJob("hu-upgrade-maintenance-on-")
		By("a new reconciler, as after the operator restarts")
		r = &HaganeReconciler{Client: c, Scheme: r.Scheme, Recorder: events.NewFakeRecorder(1000),
			HTTP: r.HTTP, GitdbURL: r.GitdbURL, UpgradeCheck: &fakeCheckReader{results: map[string]fakeCheck{}}}
		reconcileOnce()
		Expect(jobsLike("hu-upgrade-maintenance-on-")).To(Equal([]string{on.Name}), "the same Job, not a second")
		finishJob(on.Name, true)
		reconcileOnce()
		Expect(h.Status.Upgrade.MaintenanceOn).To(BeTrue())
	})

	It("ends a window it turned on when the upgrade is called off", func() {
		upgradeTo(10, checkLog(planMaintenance))
		reconcileOnce()
		finishJob(oneJob("hu-upgrade-maintenance-on-").Name, true)
		reconcileOnce()
		setSpec(func(h *hyperv1.Hagane) { h.Spec.Version = "0.42.0" })
		reconcileOnce()
		off := oneJob("hu-upgrade-maintenance-off-")
		Expect(off.Spec.Template.Spec.Containers[0].Image).To(Equal(oldImage))
		finishJob(off.Name, true)
		reconcileOnce()
		Expect(h.Status.Upgrade).To(BeNil())
		Expect(condition(conditionUpgrading).Reason).To(Equal("CalledOff"))
		Expect(apierrors.IsNotFound(c.Get(ctx, nn(off.Name), &batchv1.Job{}))).To(BeTrue())
	})
})
