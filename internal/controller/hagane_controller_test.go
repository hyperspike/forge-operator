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
	"strings"
	"sync"

	certv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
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
	It("waits for the Valkey operator, which envtest doesn't have, with spec.valkey", func() {
		h := haganeSample("hagane-deps")
		h.Spec.Valkey = &hyperv1.HaganeValkeySpec{}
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
	It("doesn't need the Valkey operator without spec.valkey", func() {
		h := haganeSample("hagane-deps-novalkey")
		Expect(k8sClient.Create(ctx, h)).To(Succeed())
		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, h))).To(Succeed())
		})
		r := &HaganeReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Recorder: events.NewFakeRecorder(100)}
		r.missingDependency(h)
		Expect(meta.FindStatusCondition(h.Status.Conditions, conditionCacheReady)).To(BeNil())
		if ready := meta.FindStatusCondition(h.Status.Conditions, conditionReady); ready != nil {
			Expect(ready.Reason).NotTo(Equal(reasonValkeyOperatorMissing))
		}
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

// fakeGitdbAdmin answers the admin API calls the bootstrap makes.
type fakeGitdbAdmin struct {
	mu     sync.Mutex
	calls  []string
	auth   []string
	bodies map[string]map[string]any // the last JSON body sent to each path
}

func (f *fakeGitdbAdmin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.mu.Lock()
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	f.auth = append(f.auth, r.Header.Get("Authorization"))
	if f.bodies == nil {
		f.bodies = map[string]map[string]any{}
	}
	f.bodies[r.URL.Path] = body
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/api/v1/orgs":
		// A retry after a partial bootstrap finds the org there.
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "already exists"})
	case "/api/v1/tokens":
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 9, fieldToken: "gdbs_forge"})
	case "/api/v1/whoami":
		_ = json.NewEncoder(w).Encode(map[string]any{"principal": 42, "kind": "service"})
	default:
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 1})
	}
}

var _ = Describe("Hagane install", func() {
	ctx := context.Background()
	var (
		c     client.Client
		r     *HaganeReconciler
		h     *hyperv1.Hagane
		admin *fakeGitdbAdmin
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
	finishJob := func(name string) {
		GinkgoHelper()
		job := &batchv1.Job{}
		get(job, name)
		job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
		Expect(c.Status().Update(ctx, job)).To(Succeed())
	}
	// finishBootstrap finishes gitdb's bootstrap Job, whose pod printed
	// the root principal's id.
	finishBootstrap := func() {
		GinkgoHelper()
		finishJob("hg-gitdb-bootstrap")
		Expect(c.Create(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "hg-gitdb-bootstrap-x", Namespace: DEFAULT,
			Labels: map[string]string{"job-name": "hg-gitdb-bootstrap"}},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "gitdb-admin", Image: "x"}}}})).To(Succeed())
		pod := &corev1.Pod{}
		get(pod, "hg-gitdb-bootstrap-x")
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "gitdb-admin",
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: "gdb_root\n"}}}}
		Expect(c.Status().Update(ctx, pod)).To(Succeed())
	}
	envOf := func(cn corev1.Container) map[string]string {
		out := map[string]string{}
		for _, e := range cn.Env {
			out[e.Name] = e.Value
		}
		return out
	}

	BeforeEach(func() {
		mapper := meta.NewDefaultRESTMapper(nil)
		for _, gvk := range []schema.GroupVersionKind{cnpgClusterGVK, cnpgDatabaseGVK, valkeyGVK, certificateGVK,
			issuerGVK, nodeSetGVK, gatewayV1.WithKind("HTTPRoute")} {
			mapper.Add(gvk, meta.RESTScopeNamespace)
		}
		s := haganeScheme()
		h = haganeSample("hg")
		// The split shape; one pod has its own tests.
		h.Status.Topology = topologyCell
		fc := fake.NewClientBuilder().WithScheme(s).WithRESTMapper(mapper).WithObjects(h).
			WithStatusSubresource(&hyperv1.Hagane{}, &cnpgv1.Cluster{}, &cnpgv1.Database{}, &valkeyv1.Valkey{},
				&appsv1.Deployment{}, &appsv1.StatefulSet{}, &batchv1.Job{}, &corev1.Pod{}).Build()
		c = fc
		admin = &fakeGitdbAdmin{}
		srv := httptest.NewTLSServer(admin)
		DeferCleanup(srv.Close)
		r = &HaganeReconciler{Client: c, Scheme: s, Recorder: events.NewFakeRecorder(1000),
			HTTP:     func([]byte) *http.Client { return srv.Client() },
			GitdbURL: func(*hyperv1.Hagane) string { return srv.URL }}
	})

	It("installs Postgres, Valkey, gitdb and Hagane, in order", func() {
		h.Spec.Valkey = &hyperv1.HaganeValkeySpec{}
		Expect(c.Update(ctx, h)).To(Succeed())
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
		Expect(cl.Spec.PostgresConfiguration.AdditionalLibraries).To(Equal([]string{"graph", "pg_stat_statements", "pg_stat_kcache", "pg_qualstats"}))
		Expect(cl.Spec.PostgresConfiguration.Parameters).To(HaveKeyWithValue("auto_explain.log_min_duration", "250ms"))
		Expect(cl.Spec.PostgresConfiguration.PgHBA).To(ConsistOf(
			"hostssl gitdb gitdb_migrator,gitdb_router,gitdb_reconciler,gitdb_operator,+gitdb_node all cert"))
		Expect(cl.Spec.Bootstrap.InitDB.Owner).To(Equal(haganeOwnerRole))
		Expect(cl.Spec.Bootstrap.InitDB.PostInitSQL).To(ContainElement("GRANT pg_read_all_stats TO gitdb_reconciler"))
		Expect(cl.Spec.Bootstrap.InitDB.PostInitSQL).To(ContainElement("CREATE ROLE gitdb_owner NOLOGIN"))
		Expect(cl.Spec.Bootstrap.InitDB.PostInitTemplateSQL).To(ConsistOf(
			"GRANT EXECUTE ON FUNCTION pg_create_restore_point(text) TO hagane_owner, gitdb_owner"),
			"gitdb's restore points are cut by gitdb_owner's function, in a database copied from template1")

		gitdbDB := &cnpgv1.Database{}
		get(gitdbDB, "hg-gitdb")
		Expect(gitdbDB.Spec.Owner).To(Equal(gitdbMigratorRole))
		signals := &cnpgv1.Database{}
		get(signals, "hg-hagane-signals")
		Expect(signals.Spec.Name).To(Equal(haganeSignalsDatabase))
		haganeDB := &cnpgv1.Database{}
		get(haganeDB, "hg-hagane")
		Expect(haganeDB.Spec.Name).To(Equal(haganeDatabase))
		Expect(haganeDB.Spec.Owner).To(Equal(haganeOwnerRole))
		for _, db := range []*cnpgv1.Database{gitdbDB, signals, haganeDB} {
			Expect(db.Spec.Permissions.Connect).To(ConsistOf(HaveField("Name", "public")),
				"CloudNativePG takes CONNECT from PUBLIC")
		}
		Expect(cl.Spec.PostgresConfiguration.Parameters).NotTo(HaveKey(HavePrefix("pg_stat_statements.")),
			"or CloudNativePG creates the extension in every database")

		vk := &valkeyv1.Valkey{}
		get(vk, "hg-valkey")
		Expect(vk.Spec.Persistence.Mode).To(Equal(valkeyv1.PersistenceAOF))

		keySecret := &corev1.Secret{}
		get(keySecret, "hg-secrets-key")
		Expect(keySecret.Data["secrets.key"]).To(HaveLen(45), "base64 of 32 bytes and a newline")

		ing := &netv1.Ingress{}
		get(ing, "hg")
		Expect(ing.Spec.Rules[0].Host).To(Equal(anubisTestHost))
		Expect(ing.Spec.TLS[0].SecretName).To(Equal("hg-tls"))
		pub := &certv1.Certificate{}
		get(pub, "hg-tls")
		Expect(pub.Spec.IssuerRef.Name).To(Equal("letsencrypt"))

		By("migrating gitdb and Hagane once Postgres is up")
		cl.Status.ReadyInstances = 1
		Expect(c.Status().Update(ctx, cl)).To(Succeed())
		for _, db := range []*cnpgv1.Database{gitdbDB, signals, haganeDB} {
			db.Status.Applied = new(true)
			Expect(c.Status().Update(ctx, db)).To(Succeed())
		}
		Expect(c.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "hg-db-app", Namespace: DEFAULT},
			Data: map[string][]byte{USERNAME: []byte(haganeOwnerRole), PASSWORD: []byte("owner-pw")}})).To(Succeed())
		reconcileOnce()
		Expect(condition(conditionDatabaseReady).Status).To(Equal(metav1.ConditionTrue))
		Expect(condition(conditionGitdbReady).Message).To(ContainSubstring("migrating gitdb"))

		db := &corev1.Secret{}
		get(db, "hg-db")
		Expect(string(db.Data["migrate-url"])).To(HavePrefix("postgres://hagane_owner:owner-pw@hg-db-rw.default.svc:5432/hagane?"))
		Expect(string(db.Data["app-url"])).To(HavePrefix("postgres://hagane_app:"))
		Expect(string(db.Data["app-url"])).To(ContainSubstring("sslmode=verify-full"))

		kek := &corev1.Secret{}
		get(kek, "hg-gitdb-router")
		Expect(string(kek.Data["platform.kek"])).To(HavePrefix("v1 "))
		Expect(string(kek.Data["ssh_host_ed25519_key"])).To(HavePrefix("-----BEGIN PRIVATE KEY-----"))
		rec := &corev1.Secret{}
		get(rec, "hg-gitdb-reconciler")
		Expect(rec.Data["platform.kek"]).To(Equal(kek.Data["platform.kek"]))

		mtls := &certv1.Certificate{}
		get(mtls, "hg-gitdb-router-mtls")
		Expect(mtls.Spec.URIs).To(ConsistOf("spiffe://gitdb/router/hg-gitdb-router"))
		pgCert := &certv1.Certificate{}
		get(pgCert, "hg-gitdb-operator-pg")
		Expect(pgCert.Spec.CommonName).To(Equal("gitdb_operator"))
		Expect(pgCert.Spec.IssuerRef.Name).To(Equal("hg-pg-client"))

		jobs := &batchv1.JobList{}
		Expect(c.List(ctx, jobs)).To(Succeed())
		var gitdbMigrate, haganeMigrate string
		for _, j := range jobs.Items {
			switch {
			case strings.HasPrefix(j.Name, "hg-gitdb-migrate-"):
				gitdbMigrate = j.Name
				Expect(j.Spec.Template.Spec.Containers[0].Args).To(Equal([]string{"migrate", "up"}))
				Expect(envOf(j.Spec.Template.Spec.Containers[0])["GITDB_ADMIN_DSN"]).
					To(HavePrefix("postgres://gitdb_migrator@hg-db-rw.default.svc:5432/gitdb?sslmode=verify-full"))
			case strings.HasPrefix(j.Name, "hg-migrate-"):
				haganeMigrate = j.Name
				Expect(j.Spec.Template.Spec.InitContainers[0].Args).To(Equal([]string{"migrate"}))
				Expect(j.Spec.Template.Spec.Containers[0].Args).To(Equal(
					[]string{"setup-roles", "--app-password-file", "/etc/hagane/db/app-password"}))
			}
		}
		Expect(gitdbMigrate).NotTo(BeEmpty())
		Expect(haganeMigrate).NotTo(BeEmpty())

		By("deploying gitdb, with the routers paused for gitdb-operator")
		finishJob(gitdbMigrate)
		Expect(c.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "hg-valkey", Namespace: DEFAULT},
			Data: map[string][]byte{PASSWORD: []byte("vk")}})).To(Succeed())
		reconcileOnce()
		ns := &unstructured.Unstructured{}
		ns.SetGroupVersionKind(nodeSetGVK)
		get(ns, "hg-gitdb-node")
		replicas, _, _ := unstructured.NestedInt64(ns.Object, "spec", "replicas")
		Expect(replicas).To(Equal(int64(3)))
		issuer, _, _ := unstructured.NestedString(ns.Object, "spec", "certificates", schemePostgres, fieldName)
		Expect(issuer).To(Equal("hg-pg-client"))
		after, _, _ := unstructured.NestedStringSlice(ns.Object, "spec", "gates", "after")
		Expect(after).To(ConsistOf("hg-gitdb-router"))

		router := &appsv1.Deployment{}
		get(router, "hg-gitdb-router")
		Expect(router.Spec.Paused).To(BeTrue())
		Expect(envOf(router.Spec.Template.Spec.Containers[0])).NotTo(HaveKey("GITDB_AUTHZ_PROVIDER_ADDR"),
			"Hagane can't answer before it has its gitdb account")
		get(&appsv1.Deployment{}, "hg-gitdb-reconciler")
		op := &appsv1.Deployment{}
		get(op, "hg-gitdb-operator")
		Expect(op.Spec.Template.Spec.ServiceAccountName).To(Equal("hg-gitdb-operator"))
		get(&rbacv1.Role{}, "hg-gitdb-operator")
		Expect(c.Get(ctx, client.ObjectKey{Name: "default-hg-gitdb-operator"}, &rbacv1.ClusterRole{})).To(Succeed())
		Expect(condition(conditionGitdbReady).Message).To(ContainSubstring("waiting for gitdb's nodes"))

		By("bootstrapping gitdb once a router is up")
		router.Status.AvailableReplicas = 1
		Expect(c.Status().Update(ctx, router)).To(Succeed())
		reconcileOnce()
		boot := &batchv1.Job{}
		get(boot, "hg-gitdb-bootstrap")
		Expect(boot.Spec.Template.Spec.Containers[0].Args[1]).To(ContainSubstring("gitdb-admin bootstrap --name forge-operator"))

		finishBootstrap()
		reconcileOnce()
		root := &corev1.Secret{}
		get(root, "hg-gitdb-root")
		Expect(string(root.Data[fieldToken])).To(Equal("gdb_root"))
		Expect(apierrors.IsNotFound(c.Get(ctx, nn("hg-gitdb-bootstrap"), &batchv1.Job{}))).To(BeTrue(),
			"the Job goes, so its pod's token does")

		Expect(c.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "hg-ca", Namespace: DEFAULT},
			Data: map[string][]byte{caCertKey: []byte("ca")}})).To(Succeed())
		reconcileOnce()
		Expect(admin.calls).To(Equal([]string{
			"POST /api/v1/orgs",
			"POST /api/v1/orgs/forge/service-accounts",
			"PUT /api/v1/orgs/forge/service-accounts/hagane/act-as",
			"PUT /api/v1/orgs/forge/service-accounts/hagane/site-admin",
			"POST /api/v1/issuers",
			"POST /api/v1/tokens",
			"GET /api/v1/whoami",
		}))
		Expect(admin.bodies["/api/v1/issuers"]).To(And(
			HaveKeyWithValue("issuer", "https://git.example.com"), HaveKeyWithValue("user_tokens", true),
			HaveKeyWithValue("jwks_url", "https://hg-authz.default.svc:9444/.well-known/jwks.json"),
			HaveKeyWithValue("ca_pem", "ca")), "the routers fetch Hagane's keys in the cluster, trusting the internal CA")
		Expect(admin.auth[0]).To(Equal("Bearer gdb_root"))
		Expect(admin.auth[6]).To(Equal("Bearer gdbs_forge"))
		forge := &corev1.Secret{}
		get(forge, "hg-gitdb-forge")
		Expect(string(forge.Data[fieldToken])).To(Equal("gdbs_forge"))
		Expect(string(forge.Data["principal"])).To(Equal("42"))
		Expect(apierrors.IsNotFound(c.Get(ctx, nn("hg-gitdb-root"), &corev1.Secret{}))).To(BeTrue())

		By("pointing the routers at Hagane and starting Hagane once it has migrated")
		reconcileOnce()
		get(router, "hg-gitdb-router")
		Expect(envOf(router.Spec.Template.Spec.Containers[0])).To(HaveKeyWithValue("GITDB_AUTHZ_PROVIDER_ADDR", "hg-authz.default.svc:9443"))
		Expect(condition(conditionGitdbReady).Status).To(Equal(metav1.ConditionTrue))
		Expect(condition(conditionReady).Reason).To(Equal("CacheNotReady"))
		Expect(envOf(router.Spec.Template.Spec.Containers[0])).To(HaveKeyWithValue("GITDB_SIGNING_KEYS", "file:/etc/gitdb/signing"))
		Expect(condition(conditionSigningReady).Reason).To(Equal(reasonProgressing), "the routers haven't rolled")

		vk.Status.Ready = true
		Expect(c.Status().Update(ctx, vk)).To(Succeed())
		finishJob(haganeMigrate)
		reconcileOnce()
		Expect(condition(conditionMigrated).Status).To(Equal(metav1.ConditionTrue))
		Expect(condition(conditionCacheReady).Status).To(Equal(metav1.ConditionTrue))
		Expect(condition(conditionReady).Status).To(Equal(metav1.ConditionFalse))

		dep := &appsv1.Deployment{}
		get(dep, "hg")
		Expect(dep.Spec.Strategy.Type).To(Equal(appsv1.RecreateDeploymentStrategyType), "the blob volume takes one pod")
		pod0 := dep.Spec.Template.Spec
		Expect(pod0.Containers[0].Image).To(Equal("ghcr.io/hyperspike/hagane:0.42.0"))
		Expect(pod0.Containers[0].Args).To(Equal([]string{"serve"}))
		env := envOf(pod0.Containers[0])
		Expect(env).To(HaveKeyWithValue("HAGANE_BASE_URL", "https://git.example.com"))
		Expect(env).To(HaveKeyWithValue("HAGANE_GITDB_ADDR", "hg-gitdb-router.default.svc:9443"))
		Expect(env).To(HaveKeyWithValue("HAGANE_SECRETS_KEY_FILE", "/etc/hagane/key/secrets.key"))
		Expect(env).To(HaveKeyWithValue("HAGANE_BLOB_URL", "file:///var/lib/hagane/blobs"))
		Expect(env).To(HaveKey("HAGANE_GITDB_TOKEN"))
		Expect(env).To(HaveKeyWithValue("HAGANE_ISSUER_LISTEN", ":9444"))
		Expect(env).NotTo(HaveKey("SSL_CERT_DIR"), "no spec.trustCA")
		Expect(env).NotTo(HaveKey("SSL_CERT_FILE"))
		Expect(pod0.Containers[0].Ports).To(ContainElement(corev1.ContainerPort{Name: "issuer", ContainerPort: 9444}))
		Expect(pod0.InitContainers).To(BeEmpty(), "the key file mounts as it is")
		for _, v := range pod0.Volumes {
			if v.Name == fieldKey {
				Expect(*v.Secret.DefaultMode).To(Equal(int32(0o400)), "0440 with the pod's fsGroup")
			}
		}
		Expect(*pod0.SecurityContext.FSGroup).To(Equal(int64(haganeUID)))
		Expect(dep.Spec.Template.Annotations).To(HaveKey(haganeConfigHash))
		get(&corev1.Service{}, "hg")
		authzSvc := &corev1.Service{}
		get(authzSvc, "hg-authz")
		Expect(authzSvc.Spec.Ports).To(ContainElement(HaveField("Name", "issuer")))
		np := &netv1.NetworkPolicy{}
		get(np, "hg")
		Expect(np.Spec.Ingress).To(ContainElement(HaveField("Ports", ContainElement(HaveField("Port.IntVal", int32(9444))))),
			"the routers reach the issuer port")
		get(&corev1.PersistentVolumeClaim{}, "hg-blobs")
		get(&netv1.NetworkPolicy{}, "hg-gitdb-node")
		get(&netv1.NetworkPolicy{}, "hg-db")
		Expect(condition(conditionReady).Reason).To(Equal(reasonProgressing))

		By("being Ready once Hagane is available")
		dep.Status.AvailableReplicas = 1
		Expect(c.Status().Update(ctx, dep)).To(Succeed())
		reconcileOnce()
		Expect(condition(conditionReady).Status).To(Equal(metav1.ConditionTrue))
		Expect(h.Status.Version).To(Equal("0.42.0"))

		By("deleting the cluster-scoped roles with the Hagane")
		Expect(c.Delete(ctx, h)).To(Succeed())
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKey{Name: "default-hg-gitdb-operator"}, &rbacv1.ClusterRole{}))).To(BeTrue())
		Expect(apierrors.IsNotFound(c.Get(ctx, key, &hyperv1.Hagane{}))).To(BeTrue())
	})

	It("runs no Valkey without spec.valkey, and Hagane without its settings", func() {
		reconcileOnce()
		Expect(apierrors.IsNotFound(c.Get(ctx, nn("hg-valkey"), &valkeyv1.Valkey{}))).To(BeTrue())
		Expect(condition(conditionCacheReady).Reason).To(Equal(reasonCacheNotConfigured))
		Expect(condition(conditionCacheReady).Message).NotTo(ContainSubstring("replicas"))
		Expect(h.Annotations).To(HaveKeyWithValue(annotationValkeyDecided, "true"))
		Expect(h.Spec.Valkey).To(BeNil(), "a new install has no Valkey to keep")

		pod := haganeServerPod(h, "x").Spec
		Expect(envOf(pod.Containers[0])).NotTo(HaveKey("HAGANE_VALKEY_URL"))
		Expect(envOf(pod.Containers[0])).NotTo(HaveKey("HAGANE_VALKEY_PASSWORD_FILE"))
		Expect(pod.Volumes).NotTo(ContainElement(HaveField("Name", "valkey")))
		Expect(haganeInputSecrets(h)).NotTo(ContainElement("hg-valkey"))
		for _, np := range haganeNetworkPolicies(h) {
			Expect(np.Name).NotTo(Equal("hg-valkey"))
		}

		By("saying what more than one replica costs")
		h.Spec.Replicas = new(int32(3))
		Expect(r.upsertHaganeValkey(ctx, h)).To(BeFalse())
		Expect(meta.FindStatusCondition(h.Status.Conditions, conditionCacheReady).Message).To(
			ContainSubstring("each of the 3 replicas keeps its own rate-limit buckets"))
	})

	It("keeps the Valkey of an install from before spec.valkey, and deletes it once spec.valkey goes", func() {
		h.Spec.Valkey = &hyperv1.HaganeValkeySpec{}
		Expect(c.Update(ctx, h)).To(Succeed())
		reconcileOnce()
		get(&valkeyv1.Valkey{}, "hg-valkey")
		// Policies come with the Deployment, which this install doesn't reach.
		Expect(r.upsertHaganeNetworkPolicies(ctx, h)).To(Succeed())
		get(&netv1.NetworkPolicy{}, "hg-valkey")

		By("forgetting the decision and spec.valkey, as an install from before them")
		h.Spec.Valkey = nil
		delete(h.Annotations, annotationValkeyDecided)
		Expect(c.Update(ctx, h)).To(Succeed())
		reconcileOnce()
		Expect(h.Spec.Valkey).NotTo(BeNil(), "the operator's Valkey is kept")
		Expect(h.Annotations).To(HaveKeyWithValue(annotationValkeyDecided, "true"))
		get(&valkeyv1.Valkey{}, "hg-valkey")
		Expect(envOf(haganeServerPod(h, "x").Spec.Containers[0])).To(HaveKey("HAGANE_VALKEY_URL"))

		By("deleting it once spec.valkey is removed")
		h.Spec.Valkey = nil
		Expect(c.Update(ctx, h)).To(Succeed())
		reconcileOnce()
		Expect(h.Spec.Valkey).To(BeNil(), "decided once: not set back")
		Expect(apierrors.IsNotFound(c.Get(ctx, nn("hg-valkey"), &valkeyv1.Valkey{}))).To(BeTrue())
		Expect(r.upsertHaganeNetworkPolicies(ctx, h)).To(Succeed())
		Expect(apierrors.IsNotFound(c.Get(ctx, nn("hg-valkey"), &netv1.NetworkPolicy{}))).To(BeTrue())
		Expect(condition(conditionCacheReady).Reason).To(Equal(reasonCacheNotConfigured))
	})

	It("waits for one synchronous standby with a replica, as gitdb's pushes need", func() {
		Expect(haganeCluster(h).PostgresConfiguration.Synchronous).To(BeNil(), "one instance has no standby")
		h.Spec.Postgres.Instances = 2
		sync := haganeCluster(h).PostgresConfiguration.Synchronous
		Expect(sync).NotTo(BeNil())
		Expect(sync.Method).To(Equal(cnpgv1.SynchronousReplicaConfigurationMethodAny))
		Expect(sync.Number).To(Equal(1))
		Expect(sync.FailoverQuorum).To(BeTrue())
		Expect(sync.DataDurability).To(Equal(cnpgv1.DataDurabilityLevelPreferred),
			"with one standby, losing it mustn't stop every write")
		h.Spec.Postgres.Instances = 3
		Expect(haganeCluster(h).PostgresConfiguration.Synchronous.DataDurability).To(Equal(cnpgv1.DataDurabilityLevelRequired))

		By("setting it on a Cluster that exists")
		h.Spec.Postgres.Instances = 1
		Expect(c.Update(ctx, h)).To(Succeed())
		reconcileOnce()
		cl := &cnpgv1.Cluster{}
		get(cl, "hg-db")
		Expect(cl.Spec.PostgresConfiguration.Synchronous).To(BeNil())
		h.Spec.Postgres.Instances = 3
		Expect(c.Update(ctx, h)).To(Succeed())
		reconcileOnce()
		get(cl, "hg-db")
		Expect(cl.Spec.Instances).To(Equal(3))
		Expect(cl.Spec.PostgresConfiguration.Synchronous).NotTo(BeNil())
		Expect(cl.Spec.PostgresConfiguration.Synchronous.DataDurability).To(Equal(cnpgv1.DataDurabilityLevelRequired))
	})

	It("runs one pod, gitdb's containers beside Hagane's, and upgrades it in one restart", func() {
		h.Status.Topology = ""
		Expect(c.Status().Update(ctx, h)).To(Succeed())
		checks := &fakeCheckReader{results: map[string]fakeCheck{}}
		r.UpgradeCheck = checks
		sts := &appsv1.StatefulSet{}
		jobNamed := func(prefix string) string {
			GinkgoHelper()
			jobs := &batchv1.JobList{}
			Expect(c.List(ctx, jobs)).To(Succeed())
			var names []string
			for _, j := range jobs.Items {
				if strings.HasPrefix(j.Name, prefix) {
					if done, failed := jobDone(&j); !done && !failed {
						names = append(names, j.Name)
					}
				}
			}
			Expect(names).To(HaveLen(1), prefix)
			return names[0]
		}
		containers := func() map[string]corev1.Container {
			GinkgoHelper()
			get(sts, "hg")
			out := map[string]corev1.Container{}
			for _, cn := range sts.Spec.Template.Spec.Containers {
				out[cn.Name] = cn
			}
			return out
		}
		// staleRoll is the StatefulSet's status just after a template
		// change, which the fake client doesn't mark by a new generation.
		staleRoll := func() {
			GinkgoHelper()
			get(sts, "hg")
			sts.Status.UpdatedReplicas, sts.Status.UpdateRevision = 0, "next"
			Expect(c.Status().Update(ctx, sts)).To(Succeed())
		}
		rollPod := func() {
			GinkgoHelper()
			get(sts, "hg")
			sts.Status = appsv1.StatefulSetStatus{ObservedGeneration: sts.Generation, Replicas: 1, UpdatedReplicas: 1,
				ReadyReplicas: 1, CurrentRevision: "r", UpdateRevision: "r"}
			Expect(c.Status().Update(ctx, sts)).To(Succeed())
		}

		By("deciding the shape once, from a spec that sets no counts")
		reconcileOnce()
		Expect(h.Status.Topology).To(Equal(topologyPod))
		Expect(condition(conditionGrowing).Reason).To(Equal("NotAsked"))
		Expect(gitdbNodes(h)).To(Equal(int32(1)))

		cl := &cnpgv1.Cluster{}
		get(cl, "hg-db")
		cl.Status.ReadyInstances = 1
		Expect(c.Status().Update(ctx, cl)).To(Succeed())
		for _, name := range []string{"hg-gitdb", "hg-hagane-signals", "hg-hagane"} {
			db := &cnpgv1.Database{}
			get(db, name)
			db.Status.Applied = new(true)
			Expect(c.Status().Update(ctx, db)).To(Succeed())
		}
		Expect(c.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "hg-db-app", Namespace: DEFAULT},
			Data: map[string][]byte{USERNAME: []byte(haganeOwnerRole), PASSWORD: []byte("owner-pw")}})).To(Succeed())
		reconcileOnce()
		finishJob(jobNamed("hg-gitdb-migrate-"))
		haganeMigrate := jobNamed("hg-migrate-")

		By("making the node's login as gitdb_operator, and no gitdb-operator, NodeSet or Deployments")
		reconcileOnce()
		login := &batchv1.Job{}
		get(login, "hg-gitdb-node-login")
		Expect(login.Spec.Template.Spec.Containers[0].Args).To(Equal([]string{"node", "login", "hg-pod-0"}))
		Expect(envOf(login.Spec.Template.Spec.Containers[0])["GITDB_ADMIN_DSN"]).To(HavePrefix("postgres://gitdb_operator@"))
		Expect(apierrors.IsNotFound(c.Get(ctx, nn("hg"), sts))).To(BeTrue(), "the node can't start before its login")
		finishJob("hg-gitdb-node-login")
		reconcileOnce()
		ns := &unstructured.Unstructured{}
		ns.SetGroupVersionKind(nodeSetGVK)
		Expect(apierrors.IsNotFound(c.Get(ctx, nn("hg-gitdb-node"), ns))).To(BeTrue())
		for _, name := range []string{"hg-gitdb-operator", "hg-gitdb-router", "hg-gitdb-reconciler", "hg"} {
			Expect(apierrors.IsNotFound(c.Get(ctx, nn(name), &appsv1.Deployment{}))).To(BeTrue(), name)
		}

		By("starting the pod with gitdb alone, for the bootstrap")
		cs := containers()
		Expect(cs).To(HaveLen(3))
		Expect(cs).To(HaveKey("node"))
		Expect(cs).NotTo(HaveKey(haganeApp))
		Expect(envOf(cs["router"])).NotTo(HaveKey("GITDB_AUTHZ_PROVIDER_ADDR"))
		Expect(envOf(cs["node"])).To(And(
			HaveKeyWithValue("GITDB_NODE_ID", "hg-pod-0"),
			HaveKeyWithValue("GITDB_CONTROL_ADVERTISE", "hg-0.hg-pod.default.svc:7001"),
			HaveKeyWithValue("GITDB_PROFILE", "single-node"),
			HaveKeyWithValue("GITDB_DATA_DIR", gitdbDataDir)))
		Expect(envOf(cs["node"])["GITDB_PG_DSN"]).To(HavePrefix("postgres://node_hg-pod-0@"))
		Expect(envOf(cs["router"])).To(HaveKeyWithValue("GITDB_PROFILE", "single-node"))
		Expect(sts.Spec.ServiceName).To(Equal("hg-pod"))
		Expect(sts.Spec.VolumeClaimTemplates).To(ConsistOf(HaveField("Name", "data")))
		Expect(sts.Spec.Template.Labels).NotTo(HaveKey(haganeServeLabel))
		mtls := &certv1.Certificate{}
		get(mtls, "hg-pod-0-mtls")
		Expect(mtls.Spec.URIs).To(ConsistOf("spiffe://gitdb/node/hg-pod-0"))
		Expect(mtls.Spec.DNSNames).To(ContainElement("hg-0.hg-pod.default.svc"))
		pgCert := &certv1.Certificate{}
		get(pgCert, "hg-pod-0-pg")
		Expect(pgCert.Spec.CommonName).To(Equal("node_hg-pod-0"))
		headless := &corev1.Service{}
		get(headless, "hg-pod")
		Expect(headless.Spec.ClusterIP).To(Equal(corev1.ClusterIPNone))
		routerSvc := &corev1.Service{}
		get(routerSvc, "hg-gitdb-router")
		Expect(routerSvc.Spec.Selector).To(Equal(haganeSelector(h, podComponent)))
		Expect(condition(conditionGitdbReady).Message).To(ContainSubstring("in the pod hg-0"))

		By("bootstrapping gitdb once the pod's router is up")
		get(sts, "hg")
		sts.Status.ReadyReplicas = 1
		Expect(c.Status().Update(ctx, sts)).To(Succeed())
		reconcileOnce()
		finishBootstrap()
		reconcileOnce()
		Expect(c.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "hg-ca", Namespace: DEFAULT},
			Data: map[string][]byte{caCertKey: []byte("ca")}})).To(Succeed())
		reconcileOnce()
		get(&corev1.Secret{}, "hg-gitdb-forge")

		By("adding Hagane to the pod once it has migrated")
		reconcileOnce()
		Expect(containers()).To(HaveLen(3), "not before Hagane's migration")
		finishJob(haganeMigrate)
		reconcileOnce()
		cs = containers()
		Expect(cs).To(HaveLen(4))
		Expect(cs[haganeApp].Image).To(Equal("ghcr.io/hyperspike/hagane:0.42.0"))
		Expect(envOf(cs["router"])).To(HaveKeyWithValue("GITDB_AUTHZ_PROVIDER_ADDR", "hg-authz.default.svc:9443"))
		Expect(envOf(cs["router"])).To(HaveKeyWithValue("GITDB_API_LISTEN", ":9446"), "Hagane's authz has 9443")
		Expect(envOf(cs[haganeApp])).NotTo(HaveKey("HAGANE_VALKEY_URL"))
		Expect(*cs[haganeApp].SecurityContext.RunAsUser).To(Equal(int64(haganeUID)))
		Expect(*cs["node"].SecurityContext.RunAsUser).To(Equal(int64(gitdbUID)))
		Expect(*sts.Spec.Template.Spec.SecurityContext.FSGroup).To(Equal(int64(gitdbUID)))
		Expect(sts.Spec.Template.Labels).To(HaveKeyWithValue(haganeServeLabel, labelTrue))
		ports, portNames, vols := map[int32]string{}, map[string]string{}, map[string]bool{}
		for _, cn := range sts.Spec.Template.Spec.Containers {
			for _, p := range cn.Ports {
				Expect(ports).NotTo(HaveKey(p.ContainerPort), fmt.Sprintf("%s and %s both listen on %d", ports[p.ContainerPort], cn.Name, p.ContainerPort))
				ports[p.ContainerPort] = cn.Name
				Expect(portNames).NotTo(HaveKey(p.Name), p.Name)
				portNames[p.Name] = cn.Name
			}
			for _, m := range cn.VolumeMounts {
				vols[m.Name] = true
			}
		}
		declared := map[string]bool{"data": true}
		for _, v := range sts.Spec.Template.Spec.Volumes {
			Expect(declared).NotTo(HaveKey(v.Name), v.Name)
			declared[v.Name] = true
		}
		for m := range vols {
			Expect(declared).To(HaveKey(m), "a mount with no volume")
		}
		get(&netv1.NetworkPolicy{}, "hg-pod")
		Expect(condition(conditionReady).Status).To(Equal(metav1.ConditionFalse))

		Expect(envOf(cs["node"])).To(HaveKeyWithValue("GITDB_SIGNING_KEYS", "file:/etc/gitdb/signing"))
		Expect(sts.Spec.Template.Spec.InitContainers).To(BeEmpty(), "gitdb 0.2.4 and later read the key's .created file")
		Expect(condition(conditionSigningReady).Reason).To(Equal(reasonProgressing))

		By("being Ready, and signing, once the pod runs it")
		rollPod()
		reconcileOnce()
		Expect(condition(conditionReady).Status).To(Equal(metav1.ConditionTrue))
		Expect(condition(conditionSigningReady).Status).To(Equal(metav1.ConditionTrue))
		get(&corev1.ConfigMap{}, "hg-signing-key-public")
		Expect(h.Status.GitdbVersion).To(Equal("0.46.0"))
		Expect(h.Status.Image).To(Equal("ghcr.io/hyperspike/hagane:0.42.0"))

		By("upgrading Hagane and gitdb: migrations first, with the old pod serving")
		h.Spec.Version, h.Spec.Gitdb.Version = "0.43.0", "0.47.0"
		Expect(c.Update(ctx, h)).To(Succeed())
		reconcileOnce()
		check := jobNamed("hg-upgrade-check-")
		checks.results[check] = fakeCheck{exit: 0, out: checkLog(planOnline)}
		finishJob(check)
		reconcileOnce()
		Expect(h.Status.Upgrade.Step).To(Equal(stepGitdb))
		reconcileOnce()
		gitdbMigrate := jobNamed("hg-gitdb-migrate-")
		Expect(containers()[haganeApp].Image).To(Equal("ghcr.io/hyperspike/hagane:0.42.0"))
		Expect(sts.Spec.Template.Annotations).To(HaveKeyWithValue(gitdbVersionAnnotation, "0.46.0"),
			"gitdb's containers wait for Hagane's")
		finishJob(gitdbMigrate)
		reconcileOnce()
		reconcileOnce()
		Expect(h.Status.Upgrade.Step).To(Equal(stepMigrating))
		Expect(containers()[haganeApp].Image).To(Equal("ghcr.io/hyperspike/hagane:0.42.0"))
		Expect(sts.Spec.Template.Annotations).To(HaveKeyWithValue(gitdbVersionAnnotation, "0.46.0"))

		By("restarting the pod once, with both new images")
		finishJob(jobNamed("hg-migrate-"))
		staleRoll()
		reconcileOnce()
		cs = containers()
		Expect(cs[haganeApp].Image).To(Equal("ghcr.io/hyperspike/hagane:0.43.0"))
		for _, name := range []string{"node", "router", "reconciler"} {
			Expect(cs[name].Image).To(HaveSuffix(":0.47.0"), name)
		}
		Expect(h.Status.Upgrade.Step).To(Equal(stepRolling))
		rollPod()
		reconcileOnce()
		Expect(h.Status.Upgrade).To(BeNil())
		Expect(h.Status.Image).To(Equal("ghcr.io/hyperspike/hagane:0.43.0"))
		Expect(h.Status.GitdbVersion).To(Equal("0.47.0"))
		Expect(condition(conditionUpgrading).Reason).To(Equal("Upgraded"))
	})

	It("runs the registry in the one pod: serve is its door, distribution a container beside it", func() {
		h.Status.Topology = ""
		Expect(c.Status().Update(ctx, h)).To(Succeed())
		h.Spec.Registry = &hyperv1.HaganeRegistrySpec{Host: "cr.example.com"}
		Expect(c.Update(ctx, h)).To(Succeed())
		r.RegistryJWKS = fakeJWKS(`{"keys":[{"kty":"EC","kid":"k1"}]}`)
		sts := &appsv1.StatefulSet{}
		jobNamed := func(prefix string) string {
			GinkgoHelper()
			jobs := &batchv1.JobList{}
			Expect(c.List(ctx, jobs)).To(Succeed())
			var names []string
			for _, j := range jobs.Items {
				if strings.HasPrefix(j.Name, prefix) {
					if done, failed := jobDone(&j); !done && !failed {
						names = append(names, j.Name)
					}
				}
			}
			Expect(names).To(HaveLen(1), prefix)
			return names[0]
		}
		containers := func() map[string]corev1.Container {
			GinkgoHelper()
			get(sts, "hg")
			out := map[string]corev1.Container{}
			for _, cn := range sts.Spec.Template.Spec.Containers {
				out[cn.Name] = cn
			}
			return out
		}

		By("staying one pod with a registry of one door")
		reconcileOnce()
		Expect(h.Status.Topology).To(Equal(topologyPod))
		Expect(condition(conditionGrowing).Reason).To(Equal("NotAsked"))

		cl := &cnpgv1.Cluster{}
		get(cl, "hg-db")
		cl.Status.ReadyInstances = 1
		Expect(c.Status().Update(ctx, cl)).To(Succeed())
		for _, name := range []string{"hg-gitdb", "hg-hagane-signals", "hg-hagane"} {
			db := &cnpgv1.Database{}
			get(db, name)
			db.Status.Applied = new(true)
			Expect(c.Status().Update(ctx, db)).To(Succeed())
		}
		Expect(c.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "hg-db-app", Namespace: DEFAULT},
			Data: map[string][]byte{USERNAME: []byte(haganeOwnerRole), PASSWORD: []byte("owner-pw")}})).To(Succeed())
		reconcileOnce()
		finishJob(jobNamed("hg-gitdb-migrate-"))
		haganeMigrate := jobNamed("hg-migrate-")
		reconcileOnce()
		finishJob("hg-gitdb-node-login")
		reconcileOnce()
		get(sts, "hg")
		sts.Status.ReadyReplicas = 1
		Expect(c.Status().Update(ctx, sts)).To(Succeed())
		reconcileOnce()
		finishBootstrap()
		reconcileOnce()
		Expect(c.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "hg-ca", Namespace: DEFAULT},
			Data: map[string][]byte{caCertKey: []byte("ca")}})).To(Succeed())
		reconcileOnce()
		finishJob(haganeMigrate)

		By("printing the keys before Hagane joins the pod, so it starts once")
		reconcileOnce()
		Expect(containers()).To(HaveLen(3), "distribution reads the keys only at start")
		Expect(condition(conditionRegistryReady).Message).To(ContainSubstring("registry-jwks"))
		finishJob(jobNamed("hg-registry-jwks-"))
		reconcileOnce()
		cs := containers()
		Expect(cs).To(HaveLen(5))
		Expect(cs).To(HaveKey(haganeApp))
		Expect(cs).To(HaveKey(distributionComponent))
		Expect(envOf(cs[haganeApp])).To(HaveKeyWithValue("HAGANE_REGISTRY_STORAGE_URL", "http://127.0.0.1:5000"))
		Expect(envOf(cs[haganeApp])).To(HaveKeyWithValue("HAGANE_REGISTRY_URL", "https://cr.example.com"))
		Expect(*cs[distributionComponent].SecurityContext.RunAsUser).To(Equal(int64(haganeUID)))
		Expect(sts.Spec.Template.Annotations).To(HaveKey(podDistributionHash))
		ports, portNames := map[int32]string{}, map[string]string{}
		mounts := map[string]bool{}
		for _, cn := range sts.Spec.Template.Spec.Containers {
			for _, p := range cn.Ports {
				Expect(ports).NotTo(HaveKey(p.ContainerPort), fmt.Sprintf("%s and %s both listen on %d", ports[p.ContainerPort], cn.Name, p.ContainerPort))
				ports[p.ContainerPort] = cn.Name
				Expect(portNames).NotTo(HaveKey(p.Name), p.Name)
				portNames[p.Name] = cn.Name
			}
			for _, m := range cn.VolumeMounts {
				mounts[m.Name] = true
			}
		}
		declared := map[string]bool{"data": true}
		for _, v := range sts.Spec.Template.Spec.Volumes {
			Expect(declared).NotTo(HaveKey(v.Name), v.Name)
			declared[v.Name] = true
		}
		for m := range mounts {
			Expect(declared).To(HaveKey(m), "a mount with no volume")
		}
		claim := false
		for _, v := range sts.Spec.Template.Spec.Volumes {
			if v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName == "hg-distribution" {
				claim = true
			}
		}
		Expect(claim).To(BeTrue(), "distribution keeps its bytes on its own claim")
		get(&corev1.PersistentVolumeClaim{}, "hg-distribution")
		for _, name := range []string{"hg-registry", "hg-distribution"} {
			Expect(apierrors.IsNotFound(c.Get(ctx, nn(name), &appsv1.Deployment{}))).To(BeTrue(), name)
			Expect(apierrors.IsNotFound(c.Get(ctx, nn(name), &corev1.Service{}))).To(BeTrue(), name)
		}

		By("sending the registry's paths to serve, on both hosts")
		ing := &netv1.Ingress{}
		get(ing, "hg")
		for _, rule := range ing.Spec.Rules {
			for _, path := range rule.HTTP.Paths {
				Expect(path.Backend.Service.Name).To(Equal("hg"), rule.Host+path.Path)
			}
		}
		Expect(ing.Spec.Rules).To(HaveLen(2))

		By("being Ready once the pod runs distribution")
		get(sts, "hg")
		sts.Status = appsv1.StatefulSetStatus{ObservedGeneration: sts.Generation, Replicas: 1, UpdatedReplicas: 1,
			ReadyReplicas: 1, CurrentRevision: "r", UpdateRevision: "r"}
		Expect(c.Status().Update(ctx, sts)).To(Succeed())
		res := reconcileOnce()
		Expect(condition(conditionRegistryReady).Status).To(Equal(metav1.ConditionTrue))
		Expect(condition(conditionReady).Status).To(Equal(metav1.ConditionTrue))
		Expect(res.RequeueAfter).To(BeNumerically(">", 0), "the keys are printed again within the hour")
		Expect(res.RequeueAfter).To(BeNumerically("<=", jwksRefresh))

		By("taking distribution out of the pod with the registry")
		h.Spec.Registry = nil
		Expect(c.Update(ctx, h)).To(Succeed())
		reconcileOnce()
		Expect(containers()).NotTo(HaveKey(distributionComponent))
		Expect(envOf(containers()[haganeApp])).NotTo(HaveKey("HAGANE_REGISTRY_STORAGE_URL"))
		Expect(meta.FindStatusCondition(h.Status.Conditions, conditionRegistryReady)).To(BeNil())
	})

	It("keeps one pod when asked for more, and says growing isn't built", func() {
		h.Status.Topology = ""
		Expect(c.Status().Update(ctx, h)).To(Succeed())
		reconcileOnce()
		Expect(h.Status.Topology).To(Equal(topologyPod))
		h.Spec.Gitdb.Replicas = 3
		h.Spec.Search = &hyperv1.HaganeSearchSpec{}
		Expect(c.Update(ctx, h)).To(Succeed())
		reconcileOnce()
		Expect(h.Status.Topology).To(Equal(topologyPod))
		Expect(condition(conditionGrowing).Reason).To(Equal("NotSupported"))
		Expect(gitdbNodes(h)).To(Equal(int32(1)))
		Expect(haganeSearchOn(h)).To(BeFalse())
	})

	It("makes a new install that asks for more a cell, and an install from before topology one", func() {
		h.Status.Topology = ""
		h.Spec.Replicas = new(int32(2))
		Expect(r.decideTopology).NotTo(BeNil())
		r.decideTopology(h)
		Expect(h.Status.Topology).To(Equal(topologyCell))
		old := haganeSample("old")
		old.Status.ObservedGeneration = 4
		r.decideTopology(old)
		Expect(old.Status.Topology).To(Equal(topologyCell))
		Expect(gitdbNodes(old)).To(Equal(int32(3)), "an unset count keeps its old default")
	})

	It("seals with OpenBao when spec.secrets.bao is set, and makes no key", func() {
		h.Spec.Secrets.Bao = &hyperv1.HaganeBaoSpec{Address: "https://bao.vault.svc:8200",
			TokenSecret: corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "bao"}, Key: fieldToken}}
		pod := haganeServerPod(h, "x")
		env := envOf(pod.Spec.Containers[0])
		Expect(env).To(HaveKeyWithValue("HAGANE_BAO_ADDR", "https://bao.vault.svc:8200"))
		Expect(env).To(HaveKeyWithValue("HAGANE_BAO_TOKEN_FILE", "/etc/hagane/bao/token"))
		Expect(env).NotTo(HaveKey("HAGANE_SECRETS_KEY_FILE"))
		Expect(env).NotTo(HaveKey("HAGANE_BAO_CA_FILE"))
		Expect(pod.Spec.InitContainers).To(BeEmpty())

		By("trusting a private CA for OpenBao")
		h.Spec.Secrets.Bao.CASecret = &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "bao-ca"}, Key: "ca.pem"}
		pod = haganeServerPod(h, "x")
		Expect(envOf(pod.Spec.Containers[0])).To(HaveKeyWithValue("HAGANE_BAO_CA_FILE", "/etc/hagane/bao-ca/ca.crt"))
		Expect(haganeInputSecrets(h)).To(ContainElement("bao-ca"), "a new CA rolls Hagane")
		found := false
		for _, v := range pod.Spec.Volumes {
			if v.Name == "bao-ca" {
				found = v.Secret.SecretName == "bao-ca" && v.Secret.Items[0].Key == "ca.pem"
			}
		}
		Expect(found).To(BeTrue())
	})

	It("trusts spec.trustCA beside the public roots on Hagane's pods and Jobs", func() {
		h.Spec.TrustCA = &corev1.LocalObjectReference{Name: "idp-ca"}
		// A user's SSL_CERT_DIR, which would drop the public roots or the CA, loses.
		h.Spec.Env = []corev1.EnvVar{{Name: "SSL_CERT_DIR", Value: "/nowhere"}}
		Expect(haganeInputSecrets(h)).To(ContainElement("idp-ca"), "a new CA rolls Hagane")
		check := func(what string, pod corev1.PodSpec) {
			var vol *corev1.Volume
			for i := range pod.Volumes {
				if pod.Volumes[i].Name == "trust-ca" {
					vol = &pod.Volumes[i]
				}
			}
			Expect(vol).NotTo(BeNil(), what)
			Expect(vol.Secret.SecretName).To(Equal("idp-ca"), what)
			Expect(vol.Secret.Items).To(Equal([]corev1.KeyToPath{{Key: caCertKey, Path: caCertKey}}), what+": only ca.crt")
			cs := append(append([]corev1.Container{}, pod.InitContainers...), pod.Containers...)
			for _, c := range cs {
				Expect(envOf(c)).To(HaveKeyWithValue("SSL_CERT_DIR", "/etc/ssl/certs:/etc/hagane/trust-ca"), what+" "+c.Name)
				Expect(envOf(c)).NotTo(HaveKey("SSL_CERT_FILE"), what+" "+c.Name)
				Expect(c.VolumeMounts).To(ContainElement(corev1.VolumeMount{Name: "trust-ca", MountPath: "/etc/hagane/trust-ca",
					ReadOnly: true}), what+" "+c.Name)
			}
		}
		check("serve", haganeServerPod(h, "x").Spec)
		h.Spec.Search = &hyperv1.HaganeSearchSpec{}
		check("search", haganeSearchPod(h, "x").Spec)
		check("migrate", haganeMigrateJob(h).Template.Spec)
		check("a command Job", haganeCommandJob(h, haganeImage(h), "idp", "idp", "set").Template.Spec)
	})

	It("keeps the operator's settings over spec.env", func() {
		h.Spec.Env = []corev1.EnvVar{{Name: "HAGANE_BASE_URL", Value: "https://evil"}, {Name: "HAGANE_TRUSTED_PROXIES", Value: "10.0.0.0/8"}}
		env := envOf(haganeServerPod(h, "x").Spec.Containers[0])
		Expect(env).To(HaveKeyWithValue("HAGANE_BASE_URL", "https://git.example.com"))
		Expect(env).To(HaveKeyWithValue("HAGANE_TRUSTED_PROXIES", "10.0.0.0/8"))
	})

	It("admits spec.webhookHosts' private hosts to Hagane's webhooks, and no others", func() {
		Expect(envOf(haganeServerPod(h, "x").Spec.Containers[0])).NotTo(HaveKey("HAGANE_WEBHOOK_ALLOWED_HOSTS"))
		h.Spec.WebhookHosts = []string{"argocd-server.argocd.svc", "hooks.internal:8443"}
		h.Spec.Env = []corev1.EnvVar{{Name: "HAGANE_WEBHOOK_ALLOWED_HOSTS", Value: "*"}}
		h.Spec.Search = &hyperv1.HaganeSearchSpec{}
		for what, pod := range map[string]corev1.PodTemplateSpec{"serve": haganeServerPod(h, "x"), "search": haganeSearchPod(h, "x")} {
			env := envOf(pod.Spec.Containers[0])
			Expect(env).To(HaveKeyWithValue("HAGANE_WEBHOOK_ALLOWED_HOSTS", "argocd-server.argocd.svc,hooks.internal:8443"), what)
			Expect(env).NotTo(HaveKey("HAGANE_WEBHOOK_ALLOW_PRIVATE"), what)
		}
	})

	It("mounts only the CA's certificate from CloudNativePG's CA Secret", func() {
		for _, v := range haganeServerPod(h, "x").Spec.Volumes {
			if v.Secret != nil && v.Secret.SecretName == "hg-db-ca" {
				Expect(v.Secret.Items).To(Equal([]corev1.KeyToPath{{Key: caCertKey, Path: caCertKey}}))
			}
		}
		for _, v := range (gitdbService{part: "router", login: "gitdb_router"}).volumes(h) {
			if v.Secret != nil && v.Secret.SecretName == "hg-db-ca" {
				Expect(v.Secret.Items).To(HaveLen(1))
			}
		}
	})
})
