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

	certv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
	valkeyv1 "hyperspike.io/valkey-operator/api/v1"
)

var _ = Describe("Hagane dependencies", func() {
	ctx := context.Background()
	It("waits for the Valkey operator, which envtest doesn't have", func() {
		h := haganeSample("hagane-deps")
		Expect(k8sClient.Create(ctx, h)).To(Succeed())
		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, h))).To(Succeed())
		})
		r := &HaganeReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Recorder: events.NewFakeRecorder(100)}
		Expect(r.missingDependency(h)).To(BeTrue())
		ready := meta.FindStatusCondition(h.Status.Conditions, conditionReady)
		Expect(ready).NotTo(BeNil())
		Expect(ready.Reason).To(Equal(reasonValkeyOperatorMissing))
		Expect(meta.FindStatusCondition(h.Status.Conditions, conditionCacheReady).Reason).To(Equal(reasonValkeyOperatorMissing))
		Expect(meta.FindStatusCondition(h.Status.Conditions, conditionGitdbReady)).To(BeNil(),
			"the NodeSet CRD is applied with the operator's own")
	})
})

// haganeScheme is the suite's scheme with gitdb's NodeSet, which the
// operator handles as unstructured.
func haganeScheme() *runtime.Scheme {
	s := runtime.NewScheme()
	Expect(clientgoscheme.AddToScheme(s)).To(Succeed())
	Expect(hyperv1.AddToScheme(s)).To(Succeed())
	Expect(certv1.AddToScheme(s)).To(Succeed())
	Expect(cnpgv1.AddToScheme(s)).To(Succeed())
	Expect(valkeyv1.AddToScheme(s)).To(Succeed())
	Expect(gwv1.Install(s)).To(Succeed())
	s.AddKnownTypeWithName(nodeSetGVK, &unstructured.Unstructured{})
	s.AddKnownTypeWithName(nodeSetGVK.GroupVersion().WithKind("NodeSetList"), &unstructured.UnstructuredList{})
	return s
}

var _ = Describe("Hagane install", func() {
	ctx := context.Background()
	var (
		c client.Client
		r *HaganeReconciler
		h *hyperv1.Hagane
	)
	key := client.ObjectKey{Name: "hg", Namespace: DEFAULT}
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

	BeforeEach(func() {
		mapper := meta.NewDefaultRESTMapper(nil)
		for _, gvk := range []schema.GroupVersionKind{cnpgClusterGVK, cnpgDatabaseGVK, valkeyGVK, certificateGVK,
			issuerGVK, nodeSetGVK, gatewayV1.WithKind("HTTPRoute")} {
			mapper.Add(gvk, meta.RESTScopeNamespace)
		}
		s := haganeScheme()
		h = haganeSample("hg")
		fc := fake.NewClientBuilder().WithScheme(s).WithRESTMapper(mapper).WithObjects(h).
			WithStatusSubresource(&hyperv1.Hagane{}, &cnpgv1.Cluster{}, &cnpgv1.Database{}, &valkeyv1.Valkey{},
				&appsv1.Deployment{}, &batchv1.Job{}, &corev1.Pod{}).Build()
		c = fc
		r = &HaganeReconciler{Client: c, Scheme: s, Recorder: events.NewFakeRecorder(1000)}
	})

	It("makes the CAs, Postgres and Valkey", func() {
		By("making the CAs, the database and the cache first")
		reconcileOnce()
		Expect(h.Finalizers).To(ContainElement(haganeFinalizer))
		Expect(condition(conditionReady).Reason).To(Equal("DatabaseNotReady"))
		Expect(condition(conditionSecretsReady).Reason).To(Equal(reasonDevelopmentKey))
		Expect(h.Status.URL).To(Equal("https://git.example.com"))

		for _, name := range []string{"hg-selfsigned", "hg-ca", "hg-pg-client"} {
			get(&certv1.Issuer{}, name)
		}
		ca := &certv1.Issuer{}
		get(ca, "hg-pg-client")
		Expect(ca.Spec.CA.SecretName).To(Equal("hg-pg-client-ca"))
		repl := &certv1.Certificate{}
		get(repl, "hg-db-replication")
		Expect(repl.Spec.CommonName).To(Equal("streaming_replica"))
		Expect(repl.Spec.IssuerRef.Name).To(Equal("hg-pg-client"))

		cl := &cnpgv1.Cluster{}
		get(cl, "hg-db")
		Expect(cl.Spec.ImageName).To(Equal(haganePostgresImage))
		Expect(cl.Spec.Certificates.ClientCASecret).To(Equal("hg-pg-client-ca"))
		Expect(cl.Spec.Certificates.ReplicationTLSSecret).To(Equal("hg-db-replication"))
		Expect(cl.Spec.PostgresConfiguration.AdditionalLibraries).To(ConsistOf("graph", "pg_stat_kcache", "pg_qualstats"))
		Expect(cl.Spec.PostgresConfiguration.Parameters).To(HaveKeyWithValue("auto_explain.log_min_duration", "250ms"))
		Expect(cl.Spec.PostgresConfiguration.PgHBA).To(ConsistOf(
			"hostssl gitdb gitdb_migrator,gitdb_router,gitdb_reconciler,gitdb_operator,+gitdb_node all cert"))
		Expect(cl.Spec.Bootstrap.InitDB.Owner).To(Equal(haganeOwnerRole))
		Expect(cl.Spec.Bootstrap.InitDB.PostInitSQL).To(ContainElement("GRANT pg_read_all_stats TO gitdb_reconciler"))

		gitdbDB := &cnpgv1.Database{}
		get(gitdbDB, "hg-gitdb")
		Expect(gitdbDB.Spec.Owner).To(Equal(gitdbMigratorRole))
		signals := &cnpgv1.Database{}
		get(signals, "hg-hagane-signals")
		Expect(signals.Spec.Name).To(Equal(haganeSignalsDatabase))

		vk := &valkeyv1.Valkey{}
		get(vk, "hg-valkey")
		Expect(vk.Spec.Persistence.Mode).To(Equal(valkeyv1.PersistenceAOF))

		keySecret := &corev1.Secret{}
		get(keySecret, "hg-secrets-key")
		Expect(keySecret.Data["secrets.key"]).To(HaveLen(45), "base64 of 32 bytes and a newline")

		ing := &netv1.Ingress{}
		get(ing, "hg")
		Expect(ing.Spec.Rules[0].Host).To(Equal("git.example.com"))
		Expect(ing.Spec.TLS[0].SecretName).To(Equal("hg-tls"))
		pub := &certv1.Certificate{}
		get(pub, "hg-tls")
		Expect(pub.Spec.IssuerRef.Name).To(Equal("letsencrypt"))

	})
})
