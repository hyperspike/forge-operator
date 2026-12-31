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
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// The public key is what gpg imports: go-crypto checks its
// self-certification as it reads it, and computes the fingerprint itself.
func TestPGPPublicKey(t *testing.T) {
	t.Parallel()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	k := gitdbKey{version: 1, public: pub, created: time.Unix(1700000000, 0)}
	armored, err := pgpPublicKey(k, gitdbSigningUID, func(d []byte) ([]byte, error) { return ed25519.Sign(priv, d), nil })
	if err != nil {
		t.Fatal(err)
	}
	keys, err := openpgp.ReadArmoredKeyRing(strings.NewReader(string(armored)))
	if err != nil {
		t.Fatalf("gpg can't read it: %v\n%s", err, armored)
	}
	if len(keys) != 1 {
		t.Fatalf("%d keys", len(keys))
	}
	e := keys[0]
	if got := fmt.Sprintf("%X", e.PrimaryKey.Fingerprint); got != pgpFingerprintHex(k) {
		t.Errorf("fingerprint %s, want %s", got, pgpFingerprintHex(k))
	}
	if !e.PrimaryKey.CreationTime.Equal(k.created) {
		t.Errorf("created %v, want %v", e.PrimaryKey.CreationTime, k.created)
	}
	if id := e.PrimaryIdentity(); id == nil || id.Name != gitdbSigningUID {
		t.Errorf("user ID %+v, want %s", id, gitdbSigningUID)
	}
	if _, err := pgpPublicKey(k, gitdbSigningUID, func(d []byte) ([]byte, error) {
		return make([]byte, ed25519.SignatureSize), nil
	}); err == nil {
		t.Error("a certification that doesn't verify is taken")
	}
}

// Names the Transit tests share.
const (
	transitData  = "data"
	testBaoCA    = "bao-ca"
	testBaoCAKey = "ca.pem"
)

// fakeTransit is OpenBao's Transit for gitdb-signing.
type fakeTransit struct {
	mu      sync.Mutex
	priv    ed25519.PrivateKey
	created time.Time
	// mayCreate lets the token create the key; deny refuses everything.
	mayCreate, deny bool
	calls           []string
	tokens          []string
}

func (f *fakeTransit) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	f.tokens = append(f.tokens, r.Header.Get("X-Vault-Token"))
	if f.deny {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	switch {
	case r.URL.Path == "/v1/transit/keys/gitdb-signing" && r.Method == http.MethodGet:
		if f.priv == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		type version struct {
			PublicKey    string    `json:"public_key"`
			CreationTime time.Time `json:"creation_time"`
		}
		var out struct {
			Data struct {
				Type string             `json:"type"`
				Keys map[string]version `json:"keys"`
			} `json:"data"`
		}
		out.Data.Type = "ed25519"
		out.Data.Keys = map[string]version{"1": {base64.StdEncoding.EncodeToString(f.priv.Public().(ed25519.PublicKey)), f.created}}
		_ = json.NewEncoder(w).Encode(out)
	case r.URL.Path == "/v1/transit/keys/gitdb-signing" && r.Method == http.MethodPost:
		if !f.mayCreate {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, f.priv, _ = ed25519.GenerateKey(rand.Reader)
		f.created = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	case r.URL.Path == "/v1/transit/sign/gitdb-signing":
		var in struct {
			Input string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		msg, _ := base64.StdEncoding.DecodeString(in.Input)
		_ = json.NewEncoder(w).Encode(map[string]any{transitData: map[string]any{
			"signature": "vault:v1:" + base64.StdEncoding.EncodeToString(ed25519.Sign(f.priv, msg))}})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

var _ = Describe("Hagane signing", func() {
	ctx := context.Background()
	var (
		c  client.Client
		r  *HaganeReconciler
		h  *hyperv1.Hagane
		bt *fakeTransit
		bs *httptest.Server
	)
	nn := func(name string) client.ObjectKey { return client.ObjectKey{Name: name, Namespace: DEFAULT} }
	get := func(obj client.Object, name string) {
		GinkgoHelper()
		Expect(c.Get(ctx, nn(name), obj)).To(Succeed(), name)
	}
	condition := func() *metav1.Condition {
		GinkgoHelper()
		cond := meta.FindStatusCondition(h.Status.Conditions, conditionSigningReady)
		Expect(cond).NotTo(BeNil())
		return cond
	}
	envOf := func(cs []corev1.Container, name string) map[string]string {
		GinkgoHelper()
		cn := containerNamed(cs, name)
		Expect(cn).NotTo(BeNil(), name)
		out := map[string]string{}
		for _, e := range cn.Env {
			out[e.Name] = e.Value
		}
		return out
	}
	nodeSetEnv := func() map[string]string {
		GinkgoHelper()
		ns := &unstructured.Unstructured{}
		ns.SetGroupVersionKind(nodeSetGVK)
		get(ns, "hg-gitdb-node")
		list, _, _ := unstructured.NestedSlice(ns.Object, "spec", "env")
		out := map[string]string{}
		for _, e := range list {
			m := e.(map[string]any)
			out[m[fieldName].(string)], _ = m["value"].(string)
		}
		return out
	}
	withBao := func() {
		h.Spec.Secrets.Bao = &hyperv1.HaganeBaoSpec{Address: bs.URL,
			TokenSecret: corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "bao"}, Key: fieldToken}}
		Expect(c.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "bao", Namespace: DEFAULT},
			Data: map[string][]byte{fieldToken: []byte("hvs.gitdb\n")}})).To(Succeed())
	}

	BeforeEach(func() {
		s := haganeScheme()
		h = haganeSample("hg")
		h.Status.Topology = topologyPod
		c = fake.NewClientBuilder().WithScheme(s).WithObjects(h).
			WithStatusSubresource(&hyperv1.Hagane{}, &appsv1.Deployment{}, &appsv1.StatefulSet{}).Build()
		bt = &fakeTransit{}
		bs = httptest.NewTLSServer(bt)
		DeferCleanup(bs.Close)
		r = &HaganeReconciler{Client: c, Scheme: s, Recorder: events.NewFakeRecorder(1000),
			HTTP: func([]byte) *http.Client { return bs.Client() }}
		Expect(r.upsertGitdbKeys(ctx, h)).To(Succeed())
	})

	It("signs in OpenPGP by default in one pod, with a key it makes once", func() {
		signer, err := r.reconcileSigning(ctx, h)
		Expect(err).NotTo(HaveOccurred())
		Expect(signer).NotTo(BeNil())
		key := &corev1.Secret{}
		get(key, "hg-signing-key")
		seed := key.Data["gitdb-signing.1.key"]
		Expect(seed).To(HaveLen(ed25519.SeedSize), "the raw seed gitdb's file keys are")
		Expect(string(key.Data["gitdb-signing.1.created"])).To(MatchRegexp(`^[0-9]+$`))
		cm := &corev1.ConfigMap{}
		get(cm, "hg-signing-key-public")
		keys, err := openpgp.ReadArmoredKeyRing(strings.NewReader(cm.Data[haganeSigningGPG]))
		Expect(err).NotTo(HaveOccurred())
		Expect(keys).To(HaveLen(1))
		Expect(cm.Data[haganeSigningSSH]).To(HavePrefix("ssh-ed25519 "))
		Expect(cm.Data[haganeSigningFingerprint]).To(ContainSubstring(fmt.Sprintf("%X", keys[0].PrimaryKey.Fingerprint)))

		By("giving the pod's node and router the key, with its creation time")
		pod := haganePodTemplate(h, true, "x", "0.46.0", signer)
		Expect(envOf(pod.Spec.Containers, "node")).To(And(
			HaveKeyWithValue("GITDB_SIGNING_KEYS", "file:/etc/gitdb/signing"),
			HaveKeyWithValue("GITDB_SIGNING_FORMAT", "openpgp")))
		Expect(envOf(pod.Spec.Containers, "router")).To(HaveKeyWithValue("GITDB_SIGNING_KEYS", "file:/etc/gitdb/signing"))
		Expect(envOf(pod.Spec.Containers, "router")).NotTo(HaveKey("GITDB_SIGNING_FORMAT"), "a node's setting")
		Expect(envOf(pod.Spec.Containers, haganeApp)).NotTo(HaveKey("GITDB_SIGNING_KEYS"))
		Expect(envOf(pod.Spec.Containers, "reconciler")).NotTo(HaveKey("GITDB_SIGNING_KEYS"))
		Expect(pod.Spec.InitContainers).To(BeEmpty(), "gitdb 0.2.4 reads the .created files from the Secret as it is")
		Expect(pod.Spec.Volumes).To(ContainElement(secretVolume(signingVolKey, "hg-signing-key")))
		for _, name := range []string{"node", "router"} {
			Expect(containerNamed(pod.Spec.Containers, name).VolumeMounts).To(ContainElement(
				corev1.VolumeMount{Name: signingVolKey, MountPath: gitdbSigningDir, ReadOnly: true}), name)
		}

		By("copying the key with its creation time as its mtime for gitdb before 0.2.4")
		old := haganePodTemplate(h, true, "x", "0.2.3", signer)
		init := containerNamed(old.Spec.InitContainers, signingInit)
		Expect(init).NotTo(BeNil())
		Expect(init.Image).To(HaveSuffix("gitdb-node:0.2.3"))
		Expect(init.Command[2]).To(ContainSubstring(`touch -d "@$(cat "${f%.key}.created")"`))
		Expect(*init.SecurityContext.RunAsUser).To(Equal(int64(gitdbUID)))
		Expect(containerNamed(old.Spec.Containers, "node").VolumeMounts).To(ContainElement(
			corev1.VolumeMount{Name: signingVolDir, MountPath: gitdbSigningDir, ReadOnly: true}))

		By("keeping the key")
		_, err = r.reconcileSigning(ctx, h)
		Expect(err).NotTo(HaveOccurred())
		get(key, "hg-signing-key")
		Expect(key.Data["gitdb-signing.1.key"]).To(Equal(seed))

		By("being SigningReady once the pod runs it")
		r.markSigning(ctx, h, signer)
		Expect(condition().Reason).To(Equal(reasonProgressing))
		sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "hg", Namespace: DEFAULT},
			Spec: appsv1.StatefulSetSpec{Template: pod}}
		Expect(c.Create(ctx, sts)).To(Succeed())
		sts.Status = appsv1.StatefulSetStatus{ObservedGeneration: sts.Generation, Replicas: 1, UpdatedReplicas: 1,
			ReadyReplicas: 1, CurrentRevision: "r", UpdateRevision: "r"}
		Expect(c.Status().Update(ctx, sts)).To(Succeed())
		r.markSigning(ctx, h, signer)
		Expect(condition().Status).To(Equal(metav1.ConditionTrue))
		Expect(condition().Message).To(ContainSubstring(fmt.Sprintf("%X", keys[0].PrimaryKey.Fingerprint)))
	})

	It("writes unsigned when disabled, and keeps the key for later", func() {
		_, err := r.reconcileSigning(ctx, h)
		Expect(err).NotTo(HaveOccurred())
		h.Spec.Signing = &hyperv1.HaganeSigning{Disabled: true}
		signer, err := r.reconcileSigning(ctx, h)
		Expect(err).NotTo(HaveOccurred())
		Expect(signer).To(BeNil())
		Expect(condition().Reason).To(Equal(reasonSigningDisabled))
		get(&corev1.Secret{}, "hg-signing-key")
		pod := haganePodTemplate(h, true, "x", "0.46.0", signer)
		Expect(envOf(pod.Spec.Containers, "node")).NotTo(HaveKey("GITDB_SIGNING_KEYS"))
		Expect(pod.Spec.InitContainers).To(BeEmpty())
	})

	It("signs in a cell without OpenBao from the nodes' shared Secret, in SSH only before gitdb 0.2.4", func() {
		h.Status.Topology = topologyCell
		h.Spec.Gitdb.Version = "0.2.3"
		signer, err := r.reconcileSigning(ctx, h)
		Expect(err).NotTo(HaveOccurred())
		Expect(signer).To(BeNil(), "each node's file would give the key its own OpenPGP creation time")
		Expect(condition().Reason).To(Equal(reasonNeedsOpenBao))
		Expect(condition().Message).To(ContainSubstring("gitdb 0.2.4"))
		Expect(r.upsertNodeSet(ctx, h, signer)).To(Succeed())
		Expect(nodeSetEnv()).NotTo(HaveKey("GITDB_SIGNING_KEYS"))

		h.Spec.Signing = &hyperv1.HaganeSigning{Format: signingFormatSSH}
		signer, err = r.reconcileSigning(ctx, h)
		Expect(err).NotTo(HaveOccurred())
		Expect(signer).NotTo(BeNil())
		Expect(r.upsertNodeSet(ctx, h, signer)).To(Succeed())
		Expect(nodeSetEnv()).To(And(HaveKeyWithValue("GITDB_SIGNING_KEYS", "file:/etc/gitdb/shared"),
			HaveKeyWithValue("GITDB_SIGNING_FORMAT", "ssh")))
		key, shared := &corev1.Secret{}, &corev1.Secret{}
		get(key, "hg-signing-key")
		get(shared, "hg-gitdb-node")
		Expect(shared.Data["gitdb-signing.1.key"]).To(Equal(key.Data["gitdb-signing.1.key"]))
		Expect(shared.Data).To(HaveKey("secret-finding.key"))
		_, err = r.upsertGitdbRouter(ctx, h, true, signer)
		Expect(err).NotTo(HaveOccurred())
		dep := &appsv1.Deployment{}
		get(dep, "hg-gitdb-router")
		Expect(envOf(dep.Spec.Template.Spec.Containers, "router")).To(HaveKeyWithValue("GITDB_SIGNING_KEYS", "file:/etc/gitdb/signing"))
		Expect(containerNamed(dep.Spec.Template.Spec.InitContainers, signingInit).Image).To(Equal(gitdbImage(h, "router")))

		By("signing in OpenPGP from gitdb 0.2.4, which reads the .created file")
		h.Spec.Gitdb.Version = "0.2.4"
		h.Spec.Signing = nil
		signer, err = r.reconcileSigning(ctx, h)
		Expect(err).NotTo(HaveOccurred())
		Expect(signer).NotTo(BeNil())
		Expect(r.upsertNodeSet(ctx, h, signer)).To(Succeed())
		Expect(nodeSetEnv()).To(And(HaveKeyWithValue("GITDB_SIGNING_KEYS", "file:/etc/gitdb/shared"),
			HaveKeyWithValue("GITDB_SIGNING_FORMAT", "openpgp")))
		get(shared, "hg-gitdb-node")
		Expect(shared.Data["gitdb-signing.1.created"]).To(Equal(key.Data["gitdb-signing.1.created"]))
		_, err = r.upsertGitdbRouter(ctx, h, true, signer)
		Expect(err).NotTo(HaveOccurred())
		get(dep, "hg-gitdb-router")
		Expect(dep.Spec.Template.Spec.InitContainers).To(BeEmpty())
		Expect(envOf(dep.Spec.Template.Spec.Containers, "router")).To(HaveKeyWithValue("GITDB_SIGNING_KEYS", "file:/etc/gitdb/signing"))
		Expect(gitdbReadsCreated("v0.3.0")).To(BeTrue())
		Expect(gitdbReadsCreated("main")).To(BeTrue(), "a build that isn't a release is taken to be new")
		Expect(gitdbReadsCreated("0.2.3")).To(BeFalse())

		By("taking the key out of the shared Secret when signing goes off")
		h.Spec.Signing = &hyperv1.HaganeSigning{}
		h.Spec.Signing.Disabled = true
		_, err = r.reconcileSigning(ctx, h)
		Expect(err).NotTo(HaveOccurred())
		get(shared, "hg-gitdb-node")
		Expect(shared.Data).NotTo(HaveKey("gitdb-signing.1.key"))
		Expect(shared.Data).NotTo(HaveKey("gitdb-signing.1.created"))
		Expect(shared.Data).To(HaveKey("secret-finding.key"))
	})

	It("signs with Transit, making the key when the token may", func() {
		h.Status.Topology = topologyCell
		withBao()
		bt.mayCreate = true
		signer, err := r.reconcileSigning(ctx, h)
		Expect(err).NotTo(HaveOccurred())
		Expect(signer).NotTo(BeNil())
		Expect(bt.calls).To(ContainElements("GET /v1/transit/keys/gitdb-signing", "POST /v1/transit/keys/gitdb-signing",
			"POST /v1/transit/sign/gitdb-signing"))
		Expect(bt.tokens).To(HaveEach("hvs.gitdb"))
		cm := &corev1.ConfigMap{}
		get(cm, "hg-signing-key-public")
		keys, err := openpgp.ReadArmoredKeyRing(strings.NewReader(cm.Data[haganeSigningGPG]))
		Expect(err).NotTo(HaveOccurred())
		Expect(keys[0].PrimaryKey.CreationTime.Equal(bt.created)).To(BeTrue(), "the version's creation time, as gitdb's")
		Expect(r.upsertNodeSet(ctx, h, signer)).To(Succeed())
		Expect(nodeSetEnv()).To(And(HaveKeyWithValue("GITDB_SIGNING_KEYS", "transit:"+bs.URL),
			HaveKeyWithValue("GITDB_SIGNING_TOKEN_FILE", "/etc/gitdb/shared/signing-bao-token"),
			HaveKeyWithValue("GITDB_SIGNING_FORMAT", "openpgp")))
		shared := &corev1.Secret{}
		get(shared, "hg-gitdb-node")
		Expect(string(shared.Data[sharedBaoToken])).To(Equal("hvs.gitdb\n"))
		_, err = r.upsertGitdbRouter(ctx, h, true, signer)
		Expect(err).NotTo(HaveOccurred())
		dep := &appsv1.Deployment{}
		get(dep, "hg-gitdb-router")
		Expect(envOf(dep.Spec.Template.Spec.Containers, "router")).To(HaveKeyWithValue("GITDB_SIGNING_TOKEN_FILE", "/etc/gitdb/signing-bao/token"))
		Expect(dep.Spec.Template.Spec.InitContainers).To(BeEmpty())
		Expect(dep.Spec.Template.Annotations).To(HaveKeyWithValue(signingHashAnnotation, signer.hash))

		By("not certifying again while the keys are the same")
		n := len(bt.calls)
		_, err = r.reconcileSigning(ctx, h)
		Expect(err).NotTo(HaveOccurred())
		Expect(bt.calls[n:]).To(Equal([]string{"GET /v1/transit/keys/gitdb-signing"}))

		By("going on with Transit while OpenBao refuses, once it has answered")
		bt.deny = true
		signer, err = r.reconcileSigning(ctx, h)
		Expect(err).NotTo(HaveOccurred())
		Expect(signer).NotTo(BeNil())
		Expect(condition().Reason).To(Equal(reasonTransitUnusable))
		Expect(condition().Message).To(ContainSubstring("goes on signing"))
	})

	It("says the Transit key is missing when the token may not make it, and writes unsigned", func() {
		withBao()
		signer, err := r.reconcileSigning(ctx, h)
		Expect(err).NotTo(HaveOccurred())
		Expect(signer).To(BeNil())
		Expect(condition().Reason).To(Equal(reasonTransitMissing))
		Expect(condition().Message).To(ContainSubstring("of type ed25519"))
		pod := haganePodTemplate(h, true, "x", "0.46.0", signer)
		Expect(envOf(pod.Spec.Containers, "node")).NotTo(HaveKey("GITDB_SIGNING_KEYS"))

		By("trusting OpenBao's CA, and taking gitdb's own token")
		Expect(c.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: testBaoCA, Namespace: DEFAULT},
			Data: map[string][]byte{testBaoCAKey: []byte("pem")}})).To(Succeed())
		Expect(c.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "gitdb-bao", Namespace: DEFAULT},
			Data: map[string][]byte{"t": []byte("hvs.own")}})).To(Succeed())
		h.Spec.Secrets.Bao.CASecret = &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: testBaoCA}, Key: testBaoCAKey}
		h.Spec.Signing = &hyperv1.HaganeSigning{TokenSecret: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: "gitdb-bao"}, Key: "t"}}
		var gotCA []byte
		r.HTTP = func(ca []byte) *http.Client { gotCA = ca; return bs.Client() }
		bt.mayCreate = true
		signer, err = r.reconcileSigning(ctx, h)
		Expect(err).NotTo(HaveOccurred())
		Expect(signer).NotTo(BeNil())
		Expect(string(gotCA)).To(Equal("pem"))
		Expect(bt.tokens[len(bt.tokens)-1]).To(Equal("hvs.own"))
		pod = haganePodTemplate(h, true, "x", "0.46.0", signer)
		for _, name := range []string{"node", "router"} {
			Expect(envOf(pod.Spec.Containers, name)).To(And(
				HaveKeyWithValue("SSL_CERT_FILE", "/etc/gitdb/signing-bao-ca/ca.crt"),
				HaveKeyWithValue("GITDB_SIGNING_TOKEN_FILE", "/etc/gitdb/signing-bao/token")), name)
		}
		Expect(pod.Spec.Volumes).To(ContainElement(secretKeyVolume(signingVolBao, "gitdb-bao", "t", fieldToken)))
	})
})
