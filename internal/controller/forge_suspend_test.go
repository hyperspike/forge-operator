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

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	zalandov1 "github.com/zalando/postgres-operator/v2/pkg/apis/acid.zalan.do/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	hyperspikeiov1 "hyperspike.io/forge-operator/api/v1"
	valkeyv1 "hyperspike.io/valkey-operator/api/v1"
)

var _ = Describe("Forge suspend", func() {
	ctx := context.Background()
	key := types.NamespacedName{Name: "suspend-test", Namespace: DEFAULT}
	pgKey := types.NamespacedName{Name: key.Name + "-" + key.Name, Namespace: DEFAULT}
	var (
		r        *ForgeReconciler
		recorder *events.FakeRecorder
	)

	BeforeEach(func() {
		recorder = events.NewFakeRecorder(100)
		r = &ForgeReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Recorder: recorder,
			watched: map[string]bool{kindZalando: true, kindCNPG: true, kindValkey: true}}
	})

	AfterEach(func() {
		cleanup(ctx, &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: DEFAULT}})
		cleanup(ctx, &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: pgKey.Name, Namespace: DEFAULT}})
		cleanup(ctx, &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: key.Name + "-mcp", Namespace: DEFAULT}})
		cleanup(ctx, &zalandov1.Postgresql{ObjectMeta: metav1.ObjectMeta{Name: pgKey.Name, Namespace: DEFAULT}})
		cleanup(ctx, &cnpgv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: key.Name + "-db", Namespace: DEFAULT}})
		cleanup(ctx, &hyperspikeiov1.Backup{ObjectMeta: metav1.ObjectMeta{Name: key.Name + "-backup", Namespace: DEFAULT}})
		cleanup(ctx, &hyperspikeiov1.Forge{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: DEFAULT}})
	})

	reconcileOnce := func() reconcile.Result {
		GinkgoHelper()
		res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		return res
	}

	pod := func(name string) corev1.PodTemplateSpec {
		return corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{Labels: labels(name)},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "registry.k8s.io/pause"}}},
		}
	}

	// statefulSet creates a StatefulSet with one running pod, controlled by
	// owner when it is set.
	statefulSet := func(name string, owner *hyperspikeiov1.Forge) *appsv1.StatefulSet {
		GinkgoHelper()
		sts := &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: DEFAULT},
			Spec: appsv1.StatefulSetSpec{
				Replicas: new(int32(1)),
				Selector: &metav1.LabelSelector{MatchLabels: labels(name)},
				Template: pod(name),
			},
		}
		if owner != nil {
			Expect(controllerutil.SetControllerReference(owner, sts, k8sClient.Scheme())).To(Succeed())
		}
		Expect(k8sClient.Create(ctx, sts)).To(Succeed())
		sts.Status.Replicas, sts.Status.ReadyReplicas, sts.Status.UpdatedReplicas = 1, 1, 1
		sts.Status.ObservedGeneration = sts.Generation
		Expect(k8sClient.Status().Update(ctx, sts)).To(Succeed())
		return sts
	}

	// podsStopped reports a StatefulSet's pods as gone, as its controller
	// would once it scaled to none.
	podsStopped := func(name string) {
		GinkgoHelper()
		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: DEFAULT}, sts)).To(Succeed())
		sts.Status.Replicas, sts.Status.ReadyReplicas, sts.Status.UpdatedReplicas = 0, 0, 0
		Expect(k8sClient.Status().Update(ctx, sts)).To(Succeed())
	}

	// provisioned creates a Forge whose forge pod and Zalando Postgres run.
	provisioned := func(spec hyperspikeiov1.ForgeSpec) *hyperspikeiov1.Forge {
		GinkgoHelper()
		g := &hyperspikeiov1.Forge{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: DEFAULT}, Spec: spec}
		Expect(k8sClient.Create(ctx, g)).To(Succeed())
		statefulSet(key.Name, g)
		return g
	}

	zalando := func(g *hyperspikeiov1.Forge) {
		GinkgoHelper()
		pg := &zalandov1.Postgresql{
			ObjectMeta: metav1.ObjectMeta{Name: pgKey.Name, Namespace: DEFAULT},
			Spec: zalandov1.PostgresSpec{
				TeamID:            key.Name,
				NumberOfInstances: 2,
				Volume:            zalandov1.Volume{Size: "1Gi"},
				PostgresqlParam:   zalandov1.PostgresqlParam{PgVersion: postgresMajorVersion},
			},
		}
		Expect(controllerutil.SetControllerReference(g, pg, k8sClient.Scheme())).To(Succeed())
		Expect(k8sClient.Create(ctx, pg)).To(Succeed())
		pg.Status.PostgresClusterStatus = "Running"
		Expect(k8sClient.Status().Update(ctx, pg)).To(Succeed())
		statefulSet(pgKey.Name, nil)
	}

	// zalandoScaledDown does what the Zalando operator does for no
	// instances: it scales its StatefulSet to none.
	zalandoScaledDown := func() {
		GinkgoHelper()
		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, pgKey, sts)).To(Succeed())
		sts.Spec.Replicas = new(int32(0))
		Expect(k8sClient.Update(ctx, sts)).To(Succeed())
		podsStopped(pgKey.Name)
	}

	setSuspend := func(on bool) {
		GinkgoHelper()
		g := mustGetGitea(ctx, key)
		g.Spec.Suspend = on
		Expect(k8sClient.Update(ctx, g)).To(Succeed())
	}

	suspendedCondition := func() *metav1.Condition {
		return meta.FindStatusCondition(mustGetGitea(ctx, key).Status.Conditions, conditionSuspended)
	}

	expectSuspending := func(message string) {
		GinkgoHelper()
		g := mustGetGitea(ctx, key)
		Expect(g.Status.Ready).To(BeFalse())
		c := meta.FindStatusCondition(g.Status.Conditions, conditionSuspended)
		Expect(c).NotTo(BeNil())
		Expect(c.Status).To(Equal(metav1.ConditionFalse))
		Expect(c.Reason).To(Equal(reasonSuspending))
		Expect(c.Message).To(ContainSubstring(message))
		Expect(meta.FindStatusCondition(g.Status.Conditions, conditionReady).Reason).To(Equal(reasonSuspending))
	}

	expectSuspended := func() {
		GinkgoHelper()
		g := mustGetGitea(ctx, key)
		Expect(g.Status.Ready).To(BeFalse())
		Expect(meta.IsStatusConditionTrue(g.Status.Conditions, conditionSuspended)).To(BeTrue())
		ready := meta.FindStatusCondition(g.Status.Conditions, conditionReady)
		Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		Expect(ready.Reason).To(Equal(reasonSuspended))
	}

	stsReplicas := func(name string) int32 {
		GinkgoHelper()
		o := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: DEFAULT}, o)).To(Succeed())
		return ptr.Deref(o.Spec.Replicas, 1)
	}
	depReplicas := func(name string) int32 {
		GinkgoHelper()
		o := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: DEFAULT}, o)).To(Succeed())
		return ptr.Deref(o.Spec.Replicas, 1)
	}

	It("stops the forge, then Postgres, and keeps the volumes' owners", func() {
		g := provisioned(hyperspikeiov1.ForgeSpec{Suspend: true})
		zalando(g)
		mcp := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name + "-mcp", Namespace: DEFAULT},
			Spec: appsv1.DeploymentSpec{
				Replicas: new(int32(2)),
				Selector: &metav1.LabelSelector{MatchLabels: labels("mcp")},
				Template: pod("mcp"),
			},
		}
		Expect(controllerutil.SetControllerReference(g, mcp, k8sClient.Scheme())).To(Succeed())
		Expect(k8sClient.Create(ctx, mcp)).To(Succeed())

		Expect(reconcileOnce().RequeueAfter).To(BeZero(), "the owned StatefulSet requeues the Forge")
		Expect(stsReplicas(key.Name)).To(BeZero())
		Expect(depReplicas(mcp.Name)).To(BeZero())
		expectSuspending("forge's pod to stop")
		pg := &zalandov1.Postgresql{}
		Expect(k8sClient.Get(ctx, pgKey, pg)).To(Succeed())
		Expect(pg.Spec.NumberOfInstances).To(Equal(int32(2)), "the database waits for the forge to stop")
		Expect(recorder.Events).To(Receive(ContainSubstring(reasonSuspending)))

		podsStopped(key.Name)
		Expect(reconcileOnce().RequeueAfter).To(Equal(suspendPollInterval), "Zalando's StatefulSet isn't watched")
		Expect(k8sClient.Get(ctx, pgKey, pg)).To(Succeed())
		Expect(pg.Spec.NumberOfInstances).To(BeZero())
		expectSuspending("Postgres")

		zalandoScaledDown()
		Expect(reconcileOnce().RequeueAfter).To(BeZero())
		expectSuspended()
		Expect(recorder.Events).To(Receive(ContainSubstring("Suspend")))

		reconcileOnce()
		Expect(recorder.Events).NotTo(Receive(), "a suspension that holds isn't announced again")
		// Nothing a suspension stops is deleted.
		Expect(k8sClient.Get(ctx, key, &appsv1.StatefulSet{})).To(Succeed())
		Expect(k8sClient.Get(ctx, pgKey, &zalandov1.Postgresql{})).To(Succeed())
	})

	It("waits for a running backup before stopping the forge", func() {
		provisioned(hyperspikeiov1.ForgeSpec{Suspend: true})
		b := &hyperspikeiov1.Backup{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name + "-backup", Namespace: DEFAULT},
			Spec:       hyperspikeiov1.BackupSpec{Instance: hyperspikeiov1.InstanceType{Name: key.Name}},
		}
		Expect(k8sClient.Create(ctx, b)).To(Succeed())
		b.Status.Phase = hyperspikeiov1.BackupRunning
		Expect(k8sClient.Status().Update(ctx, b)).To(Succeed())

		reconcileOnce()
		Expect(stsReplicas(key.Name)).To(Equal(int32(1)))
		expectSuspending("backup " + b.Name)

		b.Status.Phase = hyperspikeiov1.BackupCompleted
		Expect(k8sClient.Status().Update(ctx, b)).To(Succeed())
		reconcileOnce()
		Expect(stsReplicas(key.Name)).To(BeZero())
	})

	It("doesn't wait for a pending backup no forge pod can take", func() {
		g := provisioned(hyperspikeiov1.ForgeSpec{Suspend: true})
		podsStopped(g.Name)
		b := &hyperspikeiov1.Backup{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name + "-backup", Namespace: DEFAULT},
			Spec:       hyperspikeiov1.BackupSpec{Instance: hyperspikeiov1.InstanceType{Name: key.Name}},
		}
		Expect(k8sClient.Create(ctx, b)).To(Succeed())
		b.Status.Phase = hyperspikeiov1.BackupPending
		Expect(k8sClient.Status().Update(ctx, b)).To(Succeed())

		reconcileOnce()
		Expect(stsReplicas(key.Name)).To(BeZero())
	})

	It("suspends a Forge with nothing provisioned yet without creating anything", func() {
		g := &hyperspikeiov1.Forge{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: DEFAULT},
			Spec: hyperspikeiov1.ForgeSpec{Suspend: true}}
		Expect(k8sClient.Create(ctx, g)).To(Succeed())
		reconcileOnce()
		expectSuspended()
		Expect(k8sClient.Get(ctx, pgKey, &zalandov1.Postgresql{})).NotTo(Succeed())
	})

	It("resumes by starting Postgres before the forge", func() {
		g := provisioned(hyperspikeiov1.ForgeSpec{Suspend: true})
		zalando(g)
		reconcileOnce()
		podsStopped(key.Name)
		reconcileOnce()
		zalandoScaledDown()
		reconcileOnce()
		expectSuspended()

		setSuspend(false)
		reconcileOnce()
		Expect(suspendedCondition()).To(BeNil())
		var got []string
		for len(recorder.Events) > 0 {
			got = append(got, <-recorder.Events)
		}
		Expect(got).To(ContainElement(ContainSubstring("Resuming")))
		pg := &zalandov1.Postgresql{}
		Expect(k8sClient.Get(ctx, pgKey, pg)).To(Succeed())
		Expect(pg.Spec.NumberOfInstances).To(Equal(postgresInstances(g)))
		// Postgres reports Running while scaled to none: the forge waits
		// for its pod instead.
		ready := meta.FindStatusCondition(mustGetGitea(ctx, key).Status.Conditions, conditionReady)
		Expect(ready.Reason).To(Equal(reasonDatabaseNotReady))
		Expect(stsReplicas(key.Name)).To(BeZero(), "the forge waits for the database")
	})

	It("hibernates and wakes a CloudNativePG cluster", func() {
		g := provisioned(hyperspikeiov1.ForgeSpec{Suspend: true,
			Postgres: hyperspikeiov1.PostgresSpec{Provider: Cnpg}})
		podsStopped(g.Name)
		cluster := &cnpgv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name + "-db", Namespace: DEFAULT},
			Spec:       cnpgv1.ClusterSpec{Instances: 2, StorageConfiguration: cnpgv1.StorageConfiguration{Size: "1Gi"}},
		}
		Expect(controllerutil.SetControllerReference(g, cluster, k8sClient.Scheme())).To(Succeed())
		Expect(k8sClient.Create(ctx, cluster)).To(Succeed())

		Expect(reconcileOnce().RequeueAfter).To(BeZero(), "the owned Cluster requeues the Forge")
		cKey := types.NamespacedName{Name: cluster.Name, Namespace: DEFAULT}
		Expect(k8sClient.Get(ctx, cKey, cluster)).To(Succeed())
		Expect(cluster.Annotations).To(HaveKeyWithValue(cnpgHibernation, hibernationOn))
		expectSuspending("Postgres")

		meta.SetStatusCondition(&cluster.Status.Conditions, metav1.Condition{
			Type: cnpgHibernation, Status: metav1.ConditionTrue, Reason: "Hibernated", Message: "hibernated"})
		cluster.Status.Phase = cnpgv1.PhaseHealthy
		Expect(k8sClient.Status().Update(ctx, cluster)).To(Succeed())
		reconcileOnce()
		expectSuspended()

		setSuspend(false)
		reconcileOnce()
		Expect(k8sClient.Get(ctx, cKey, cluster)).To(Succeed())
		Expect(cluster.Annotations).NotTo(HaveKey(cnpgHibernation))
		ready := meta.FindStatusCondition(mustGetGitea(ctx, key).Status.Conditions, conditionReady)
		Expect(ready.Reason).To(Equal(reasonDatabaseNotReady), "a hibernation condition left behind isn't healthy")
	})
})

// envtest doesn't install the Valkey CRD, so the Valkey steps run against a
// fake client.
var _ = Describe("Forge suspend with Valkey", func() {
	ctx := context.Background()

	var (
		r     *ForgeReconciler
		gitea *hyperspikeiov1.Forge
		vkKey types.NamespacedName
	)

	BeforeEach(func() {
		gitea = &hyperspikeiov1.Forge{
			ObjectMeta: metav1.ObjectMeta{Name: "vk", Namespace: DEFAULT, UID: "vk-uid"},
			Spec:       hyperspikeiov1.ForgeSpec{Suspend: true, Valkey: true},
		}
		vk := &valkeyv1.Valkey{ObjectMeta: metav1.ObjectMeta{Name: "vk-valkey", Namespace: DEFAULT}}
		Expect(controllerutil.SetControllerReference(gitea, vk, k8sClient.Scheme())).To(Succeed())
		vkKey = client.ObjectKeyFromObject(vk)
		c := fake.NewClientBuilder().WithScheme(k8sClient.Scheme()).
			WithObjects(gitea, vk).WithStatusSubresource(gitea, vk).Build()
		r = &ForgeReconciler{Client: c, Scheme: k8sClient.Scheme(), Recorder: events.NewFakeRecorder(100),
			watched: map[string]bool{kindValkey: true}}
	})

	getValkey := func() *valkeyv1.Valkey {
		GinkgoHelper()
		vk := &valkeyv1.Valkey{}
		Expect(r.Get(ctx, vkKey, vk)).To(Succeed())
		return vk
	}
	hibernated := func(status metav1.ConditionStatus, reason string) {
		GinkgoHelper()
		vk := getValkey()
		meta.SetStatusCondition(&vk.Status.Conditions, metav1.Condition{
			Type: valkeyConditionHibernated, Status: status, Reason: reason, Message: "persistence is none"})
		Expect(r.Status().Update(ctx, vk)).To(Succeed())
	}

	It("hibernates Valkey before Postgres and wakes it on resume", func() {
		res, err := r.suspend(ctx, gitea)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(BeZero(), "the owned Valkey requeues the Forge")
		Expect(getValkey().Annotations).To(HaveKeyWithValue(valkeyHibernation, hibernationOn))
		Expect(meta.FindStatusCondition(gitea.Status.Conditions, conditionSuspended).Message).To(ContainSubstring("Valkey"))

		hibernated(metav1.ConditionTrue, "Hibernated")
		_, err = r.suspend(ctx, gitea)
		Expect(err).NotTo(HaveOccurred())
		Expect(meta.IsStatusConditionTrue(gitea.Status.Conditions, conditionSuspended)).To(BeTrue())

		up, _, err := r.valkeyRunning(ctx, gitea)
		Expect(err).NotTo(HaveOccurred())
		Expect(up).To(BeFalse())

		Expect(r.upsertValkey(ctx, gitea)).To(Succeed())
		Expect(getValkey().Annotations).NotTo(HaveKey(valkeyHibernation))
	})

	It("finishes suspending when the Valkey operator refuses, and says so", func() {
		_, err := r.suspend(ctx, gitea)
		Expect(err).NotTo(HaveOccurred())
		hibernated(metav1.ConditionFalse, valkeyHibernationRefused)

		_, err = r.suspend(ctx, gitea)
		Expect(err).NotTo(HaveOccurred())
		c := meta.FindStatusCondition(gitea.Status.Conditions, conditionSuspended)
		Expect(c.Status).To(Equal(metav1.ConditionTrue))
		Expect(c.Message).To(ContainSubstring("refused to hibernate"))
		Expect(c.Message).To(ContainSubstring("persistence is none"))
	})
})
