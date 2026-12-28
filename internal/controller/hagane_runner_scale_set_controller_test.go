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
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus/testutil"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	hyperspikeiov1 "hyperspike.io/forge-operator/api/v1"
	"hyperspike.io/forge-operator/internal/hagane"
)

// fakeHagane is the part of Hagane's API a scale set uses: the demand for
// the org's runners, its runners, just-in-time runners and removing them.
type fakeHagane struct {
	*httptest.Server
	mu sync.Mutex
	// queued is the demand's queued jobs; status a runner's state (absent
	// once removed); busy runners refuse an if_idle removal.
	queued  int64
	status  map[int64]string
	nextID  int64
	refuse  int // an HTTP status every call gets, when not 0
	created []map[string]any
	deleted []string
	demands []string
	// tokens are the live scaler tokens, and previous what each was
	// rotated from; rotateRefuse and revokeRefuse are statuses rotating
	// and revoking get, when not 0.
	tokens       map[string]bool
	previous     map[string]string
	rotations    int
	revoked      []string
	rotateRefuse int
	revokeRefuse int
	ceded        int64
}

func newFakeHagane() *fakeHagane {
	h := &fakeHagane{status: map[int64]string{}, nextID: 100, tokens: map[string]bool{"hgt_scaler": true},
		previous: map[string]string{}}
	h.Server = httptest.NewServer(http.HandlerFunc(h.serve))
	return h
}

func (h *fakeHagane) set(f func(*fakeHagane)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	f(h)
}

func (h *fakeHagane) serve(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	bearer := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !h.tokens[bearer] {
		http.Error(w, `{"code":"unauthorized"}`, http.StatusUnauthorized)
		return
	}
	if h.refuse != 0 {
		w.WriteHeader(h.refuse)
		return
	}
	const base = "/api/v1/orgs/acme/actions/runners"
	path := r.URL.Path
	reply := func(code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	switch {
	case r.Method == http.MethodPost && path == base+"/scaler-token/rotate":
		if h.rotateRefuse != 0 {
			w.WriteHeader(h.rotateRefuse)
			return
		}
		var body struct {
			ExpiresIn int `json:"expires_in"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		h.rotations++
		next := "hgt_scaler-" + strconv.Itoa(h.rotations)
		h.tokens[next], h.previous[next] = true, bearer
		reply(http.StatusCreated, hagane.RotatedToken{ID: "t" + strconv.Itoa(h.rotations), Token: next,
			ExpiresAt:  time.Now().Add(time.Duration(body.ExpiresIn) * time.Second).UTC().Truncate(time.Second),
			PreviousID: "p", PreviousExpiresAt: time.Now().Add(time.Hour).UTC().Truncate(time.Second)})
	case r.Method == http.MethodDelete && path == base+"/scaler-token/previous":
		if h.revokeRefuse != 0 {
			w.WriteHeader(h.revokeRefuse)
			return
		}
		p := h.previous[bearer]
		if !h.tokens[p] {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		delete(h.tokens, p)
		h.revoked = append(h.revoked, p)
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodGet && path == base+"/demand":
		h.demands = append(h.demands, r.URL.RawQuery)
		reply(http.StatusOK, map[string]any{"queued": h.queued, "held": 1, "running": 0, "ceded": h.ceded,
			"runners": map[string]any{}})
	case r.Method == http.MethodGet && path == base:
		page := struct {
			Items []hagane.Runner `json:"items"`
		}{Items: []hagane.Runner{}}
		for id, st := range h.status {
			page.Items = append(page.Items, hagane.Runner{ID: id, Name: "r" + strconv.FormatInt(id, 10), Status: st, Jit: true})
		}
		reply(http.StatusOK, page)
	case r.Method == http.MethodPost && path == base+"/generate-jitconfig":
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		h.created = append(h.created, body)
		h.nextID++
		h.status[h.nextID] = "offline"
		id := strconv.FormatInt(h.nextID, 10)
		reply(http.StatusCreated, hagane.JitRunner{Runner: hagane.Runner{ID: h.nextID, Jit: true},
			UUID: "00000000-0000-4000-8000-" + strconv.FormatInt(100000000000+h.nextID, 10), Token: "runner-token-" + id,
			URL: "https://hagane.test", EncodedJitConfig: "e30="})
	case r.Method == http.MethodDelete && strings.HasPrefix(path, base+"/"):
		id, _ := strconv.ParseInt(strings.TrimPrefix(path, base+"/"), 10, 64)
		st, ok := h.status[id]
		switch {
		case !ok:
			w.WriteHeader(http.StatusNotFound)
		case r.URL.Query().Has("if_idle") && st == hagane.RunnerActive:
			w.WriteHeader(http.StatusConflict)
		default:
			delete(h.status, id)
			h.deleted = append(h.deleted, path[len(base)+1:]+"?"+r.URL.RawQuery)
			w.WriteHeader(http.StatusNoContent)
		}
	default:
		http.NotFound(w, r)
	}
}

var _ = Describe("HaganeRunnerScaleSet", func() {
	ctx := context.Background()
	key := types.NamespacedName{Name: "hrss", Namespace: DEFAULT}
	const tokenSecret = "hrss-hagane-token"
	var (
		hg    *fakeHagane
		clock time.Time
		rec   *events.FakeRecorder
	)

	reconciler := func() *HaganeRunnerScaleSetReconciler {
		return &HaganeRunnerScaleSetReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(),
			Recorder: rec, Now: func() time.Time { return clock }, RotationImage: testOperatorImage}
	}
	newScaleSet := func(mutate func(*hyperspikeiov1.HaganeRunnerScaleSetSpec)) *hyperspikeiov1.HaganeRunnerScaleSet {
		spec := hyperspikeiov1.HaganeRunnerScaleSetSpec{
			URL: hg.URL,
			CredentialsSecretRef: corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: tokenSecret}, Key: runnerTokenKey},
			Org:        testOrgName,
			Labels:     []string{"ubuntu-latest:docker://node:24", "linux"},
			MaxRunners: new(int32(3)),
		}
		if mutate != nil {
			mutate(&spec)
		}
		return &hyperspikeiov1.HaganeRunnerScaleSet{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}, Spec: spec}
	}
	pods := func() []corev1.Pod {
		GinkgoHelper()
		list := &corev1.PodList{}
		Expect(k8sClient.List(ctx, list, client.InNamespace(DEFAULT), client.MatchingLabels{haganeScaleSetLabel: key.Name})).To(Succeed())
		var live []corev1.Pod
		for _, p := range list.Items {
			if p.DeletionTimestamp.IsZero() {
				live = append(live, p)
			}
		}
		return live
	}
	reconcileOnce := func() (reconcile.Result, *hyperspikeiov1.HaganeRunnerScaleSet) {
		GinkgoHelper()
		res, err := reconciler().Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		s := &hyperspikeiov1.HaganeRunnerScaleSet{}
		Expect(k8sClient.Get(ctx, key, s)).To(Succeed())
		return res, s
	}
	setPhase := func(p corev1.Pod, phase corev1.PodPhase) {
		GinkgoHelper()
		p.Status.Phase = phase
		Expect(k8sClient.Status().Update(ctx, &p)).To(Succeed())
	}
	runnerID := func(p corev1.Pod) int64 {
		id, err := strconv.ParseInt(p.Annotations[runnerIDAnnotation], 10, 64)
		Expect(err).NotTo(HaveOccurred())
		return id
	}

	BeforeEach(func() {
		clock = time.Now()
		rec = events.NewFakeRecorder(1000)
		hg = newFakeHagane()
		Expect(k8sClient.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: tokenSecret, Namespace: DEFAULT},
			Data:       map[string][]byte{runnerTokenKey: []byte("hgt_scaler\n")},
		})).To(Succeed())
	})
	AfterEach(func() {
		s := &hyperspikeiov1.HaganeRunnerScaleSet{}
		if k8sClient.Get(ctx, key, s) == nil {
			s.Finalizers = nil
			Expect(client.IgnoreNotFound(k8sClient.Update(ctx, s))).To(Succeed())
		}
		cleanup(ctx, &hyperspikeiov1.HaganeRunnerScaleSet{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}})
		cleanup(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: tokenSecret, Namespace: DEFAULT}})
		Expect(k8sClient.DeleteAllOf(ctx, &corev1.Pod{}, client.InNamespace(DEFAULT),
			client.MatchingLabels{haganeScaleSetLabel: key.Name}, client.GracePeriodSeconds(0))).To(Succeed())
		Expect(k8sClient.DeleteAllOf(ctx, &corev1.Secret{}, client.InNamespace(DEFAULT),
			client.MatchingLabels{haganeScaleSetLabel: key.Name})).To(Succeed())
		cleanup(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: key.Name + "-hagane-runner-config", Namespace: DEFAULT}})
		rotation := metav1.ObjectMeta{Name: key.Name + "-hagane-token-rotation", Namespace: DEFAULT}
		cleanup(ctx, &batchv1.CronJob{ObjectMeta: rotation})
		cleanup(ctx, &rbacv1.RoleBinding{ObjectMeta: rotation})
		cleanup(ctx, &rbacv1.Role{ObjectMeta: rotation})
		cleanup(ctx, &corev1.ServiceAccount{ObjectMeta: rotation})
		hg.Close()
	})

	It("rejects a scale set without labels or with a URL that isn't one", func() {
		Expect(k8sClient.Create(ctx, newScaleSet(func(s *hyperspikeiov1.HaganeRunnerScaleSetSpec) { s.Labels = nil }))).
			To(MatchError(ContainSubstring("labels")))
		Expect(k8sClient.Create(ctx, newScaleSet(func(s *hyperspikeiov1.HaganeRunnerScaleSetSpec) { s.URL = "hagane.test" }))).
			To(MatchError(ContainSubstring("url")))
	})

	It("starts a just-in-time runner pod for each queued job, up to maxRunners", func() {
		hg.set(func(h *fakeHagane) { h.queued = 5 })
		Expect(k8sClient.Create(ctx, newScaleSet(nil))).To(Succeed())
		reconcileOnce() // adds the finalizer
		res, s := reconcileOnce()
		Expect(res.RequeueAfter).To(Equal(15 * time.Second))
		Expect(meta.IsStatusConditionTrue(s.Status.Conditions, conditionReady)).To(BeTrue(), "%+v", s.Status.Conditions)
		Expect(s.Status.QueuedJobs).To(Equal(int64(5)))
		Expect(s.Status.HeldJobs).To(Equal(int64(1)))
		Expect(s.Status.IdleRunners).To(Equal(int32(3)))

		// Demand is asked by the labels' names, for standard runners.
		hg.mu.Lock()
		Expect(hg.demands[len(hg.demands)-1]).To(Equal("class=standard&label=ubuntu-latest&label=linux"))
		Expect(hg.created).To(HaveLen(3))
		Expect(hg.created[0]["labels"]).To(Equal([]any{"ubuntu-latest:docker://node:24", "linux"}))
		Expect(hg.created[0]["class"]).To(Equal("standard"))
		hg.mu.Unlock()

		ps := pods()
		Expect(ps).To(HaveLen(3))
		p := ps[0]
		Expect(p.Labels).To(HaveKeyWithValue(runnerModeLabel, runnerModeValue))
		Expect(p.Spec.RestartPolicy).To(Equal(corev1.RestartPolicyNever))
		c := p.Spec.Containers[0]
		Expect(c.Name).To(Equal(runnerContainer))
		Expect(c.Image).To(Equal(forgejoRunnerImage))
		Expect(strings.Join(c.Command, " ")).To(ContainSubstring("one-job --wait --url https://hagane.test --uuid 00000000-0000-4000-8000-"))
		Expect(strings.Join(c.Command, " ")).To(HaveSuffix("--label ubuntu-latest:docker://node:24 --label linux"))
		Expect(p.Spec.InitContainers).To(ContainElement(HaveField("Name", "daemon")))
		Expect(c.Env).To(ContainElement(corev1.EnvVar{Name: "DOCKER_HOST", Value: "tcp://localhost:2376"}))

		// Its token is in a Secret the pod owns, never the scaler's.
		tok := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: runnerTokenSecretName(p.Name), Namespace: DEFAULT}, tok)).To(Succeed())
		Expect(string(tok.Data[runnerTokenKey])).To(Equal("runner-token-" + strconv.FormatInt(runnerID(p), 10)))
		Expect(tok.OwnerReferences).To(ContainElement(HaveField("Name", p.Name)))

		// The runners use Hagane's cache.
		cm := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: key.Name + "-hagane-runner-config", Namespace: DEFAULT}, cm)).To(Succeed())
		Expect(cm.Data[runnerConfigKey]).To(ContainSubstring("ACTIONS_CACHE_URL: " + hg.URL + "/api/actions/"))
		Expect(cm.Data[runnerConfigKey]).To(ContainSubstring("enabled: false"))

		// A second poll with the same demand starts no more.
		reconcileOnce()
		Expect(pods()).To(HaveLen(3))
	})

	It("removes ended pods with their runners, and idle ones the demand doesn't need unless busy", func() {
		hg.set(func(h *fakeHagane) { h.queued = 3 })
		Expect(k8sClient.Create(ctx, newScaleSet(func(s *hyperspikeiov1.HaganeRunnerScaleSetSpec) {
			s.MinRunners = new(int32(1))
		}))).To(Succeed())
		reconcileOnce()
		reconcileOnce()
		ps := pods()
		Expect(ps).To(HaveLen(3))
		ended, busy, idle := ps[0], ps[1], ps[2]
		setPhase(ended, corev1.PodFailed)
		setPhase(busy, corev1.PodRunning)
		setPhase(idle, corev1.PodRunning)
		hg.set(func(h *fakeHagane) {
			h.queued = 0
			h.status[runnerID(busy)] = hagane.RunnerActive
			h.status[runnerID(idle)] = hagane.RunnerIdle
		})

		// Too young to reap: only the ended pod goes, with its runner. One
		// idle runner is kept for minRunners anyway.
		_, s := reconcileOnce()
		Expect(pods()).To(ConsistOf(HaveField("Name", busy.Name), HaveField("Name", idle.Name)))
		hg.mu.Lock()
		Expect(hg.deleted).To(ConsistOf(strconv.FormatInt(runnerID(ended), 10) + "?"))
		hg.mu.Unlock()
		Expect(s.Status.ActiveRunners).To(Equal(int32(1)))
		Expect(s.Status.IdleRunners).To(Equal(int32(1)))

		// Past idleTimeout, with minRunners 0, the idle one goes as idle;
		// the busy one stays.
		Expect(k8sClient.Get(ctx, key, s)).To(Succeed())
		s.Spec.MinRunners = new(int32(0))
		Expect(k8sClient.Update(ctx, s)).To(Succeed())
		clock = clock.Add(6 * time.Minute)
		reconcileOnce()
		Expect(pods()).To(ConsistOf(HaveField("Name", busy.Name)))
		hg.mu.Lock()
		Expect(hg.deleted).To(ContainElement(strconv.FormatInt(runnerID(idle), 10) + "?if_idle=true"))
		hg.mu.Unlock()

		// A runner listed idle that took a job before its removal keeps
		// its pod: Hagane refuses to remove it as idle.
		states := []haganePodState{{pod: &busy, id: runnerID(busy)}}
		hc, _, err := reconciler().haganeClient(ctx, s)
		Expect(err).NotTo(HaveOccurred())
		_, err = reconciler().reapHagane(ctx, s, hc, haganeScope(s), haganeScaleSettings(s), states, 0)
		Expect(err).NotTo(HaveOccurred())
		Expect(pods()).To(HaveLen(1))
	})

	It("waits for its credentials, and says when Hagane refuses them", func() {
		Expect(k8sClient.Create(ctx, newScaleSet(func(s *hyperspikeiov1.HaganeRunnerScaleSetSpec) {
			s.CredentialsSecretRef.Name = "missing"
		}))).To(Succeed())
		reconcileOnce()
		_, s := reconcileOnce()
		ready := meta.FindStatusCondition(s.Status.Conditions, conditionReady)
		Expect(ready).NotTo(BeNil())
		Expect(ready.Reason).To(Equal("CredentialsUnavailable"))

		s.Spec.CredentialsSecretRef.Name = tokenSecret
		Expect(k8sClient.Update(ctx, s)).To(Succeed())
		hg.set(func(h *fakeHagane) { h.refuse = http.StatusForbidden })
		_, s = reconcileOnce()
		ready = meta.FindStatusCondition(s.Status.Conditions, conditionReady)
		Expect(ready.Reason).To(Equal("HaganeRefused"))
		Expect(pods()).To(BeEmpty())
	})

	It("removes its runners from Hagane when deleted", func() {
		hg.set(func(h *fakeHagane) { h.queued = 2 })
		Expect(k8sClient.Create(ctx, newScaleSet(nil))).To(Succeed())
		reconcileOnce()
		reconcileOnce()
		Expect(pods()).To(HaveLen(2))
		s := &hyperspikeiov1.HaganeRunnerScaleSet{}
		Expect(k8sClient.Get(ctx, key, s)).To(Succeed())
		Expect(k8sClient.Delete(ctx, s)).To(Succeed())
		_, err := reconciler().Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		hg.mu.Lock()
		Expect(hg.deleted).To(HaveLen(2))
		Expect(hg.status).To(BeEmpty())
		hg.mu.Unlock()
	})

	tokenSecretNow := func() *corev1.Secret {
		GinkgoHelper()
		sec := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: tokenSecret, Namespace: DEFAULT}, sec)).To(Succeed())
		return sec
	}
	eventsSeen := func() []string {
		var out []string
		for {
			select {
			case e := <-rec.Events:
				out = append(out, e)
			default:
				return out
			}
		}
	}

	It("rotates a token it didn't make at once, then daily, writing each to its Secret", func() {
		Expect(k8sClient.Create(ctx, newScaleSet(nil))).To(Succeed())
		reconcileOnce()
		_, s := reconcileOnce()

		// The token a person put there is replaced, and revoked.
		sec := tokenSecretNow()
		Expect(string(sec.Data[runnerTokenKey])).To(Equal("hgt_scaler-1"))
		Expect(sec.Annotations).To(HaveKeyWithValue(haganeTokenFingerprintAnnotation, tokenFingerprint("hgt_scaler-1")))
		Expect(sec.Annotations).NotTo(HaveKey(haganeTokenRevokeAnnotation))
		hg.mu.Lock()
		Expect(hg.revoked).To(Equal([]string{"hgt_scaler"}))
		Expect(hg.tokens).NotTo(HaveKey("hgt_scaler"))
		hg.mu.Unlock()
		Expect(meta.IsStatusConditionTrue(s.Status.Conditions, conditionCredentialRotated)).To(BeTrue(), "%+v", s.Status.Conditions)
		Expect(meta.IsStatusConditionTrue(s.Status.Conditions, conditionReady)).To(BeTrue(), "%+v", s.Status.Conditions)
		Expect(s.Status.CredentialExpiresAt).NotTo(BeNil())
		Expect(s.Status.CredentialExpiresAt.Time).To(BeTemporally("~", time.Now().Add(haganeTokenLifetime), time.Minute))
		Expect(testutil.ToFloat64(haganeCredentialExpiry.WithLabelValues(DEFAULT, key.Name))).
			To(BeNumerically("~", float64(time.Now().Add(haganeTokenLifetime).Unix()), 60))
		Expect(eventsSeen()).To(ContainElement(ContainSubstring("CredentialRotated")))

		// Not again until a day has passed; then the new token rotates.
		reconcileOnce()
		hg.mu.Lock()
		Expect(hg.rotations).To(Equal(1))
		hg.mu.Unlock()
		clock = clock.Add(25 * time.Hour)
		reconcileOnce()
		Expect(string(tokenSecretNow().Data[runnerTokenKey])).To(Equal("hgt_scaler-2"))
		hg.mu.Lock()
		Expect(hg.rotations).To(Equal(2))
		Expect(hg.revoked).To(Equal([]string{"hgt_scaler", "hgt_scaler-1"}))
		hg.mu.Unlock()
	})

	It("keeps its token and says so when rotating fails, well before it expires", func() {
		Expect(k8sClient.Create(ctx, newScaleSet(nil))).To(Succeed())
		reconcileOnce()
		reconcileOnce()
		hg.set(func(h *fakeHagane) { h.rotateRefuse = http.StatusServiceUnavailable })
		clock = clock.Add(25 * time.Hour)
		failures := testutil.ToFloat64(haganeCredentialRotationFailures.WithLabelValues(DEFAULT, key.Name))
		_, s := reconcileOnce()
		c := meta.FindStatusCondition(s.Status.Conditions, conditionCredentialRotated)
		Expect(c).NotTo(BeNil())
		Expect(c.Status).To(Equal(metav1.ConditionFalse))
		Expect(c.Reason).To(Equal(reasonRotationFailing))
		Expect(c.Message).To(ContainSubstring("the token expires at"))
		Expect(eventsSeen()).To(ContainElement(ContainSubstring("CredentialRotationFailed")))
		Expect(testutil.ToFloat64(haganeCredentialRotationFailures.WithLabelValues(DEFAULT, key.Name))).To(Equal(failures + 1))
		// It still works on the token it has.
		Expect(meta.IsStatusConditionTrue(s.Status.Conditions, conditionReady)).To(BeTrue(), "%+v", s.Status.Conditions)
		Expect(string(tokenSecretNow().Data[runnerTokenKey])).To(Equal("hgt_scaler-1"))

		// Retries are spaced; once Hagane answers, it rotates.
		reconcileOnce()
		Expect(testutil.ToFloat64(haganeCredentialRotationFailures.WithLabelValues(DEFAULT, key.Name))).To(Equal(failures + 1))
		hg.set(func(h *fakeHagane) { h.rotateRefuse = 0 })
		clock = clock.Add(6 * time.Minute)
		_, s = reconcileOnce()
		Expect(meta.IsStatusConditionTrue(s.Status.Conditions, conditionCredentialRotated)).To(BeTrue(), "%+v", s.Status.Conditions)
		Expect(string(tokenSecretNow().Data[runnerTokenKey])).To(Equal("hgt_scaler-2"))
	})

	It("finishes revoking the old token after a restart", func() {
		hg.set(func(h *fakeHagane) { h.revokeRefuse = http.StatusServiceUnavailable })
		Expect(k8sClient.Create(ctx, newScaleSet(nil))).To(Succeed())
		reconcileOnce()
		reconcileOnce()
		// Stored, not yet revoked: the Secret remembers.
		sec := tokenSecretNow()
		Expect(string(sec.Data[runnerTokenKey])).To(Equal("hgt_scaler-1"))
		Expect(sec.Annotations).To(HaveKeyWithValue(haganeTokenRevokeAnnotation, "true"))
		hg.set(func(h *fakeHagane) { h.revokeRefuse = 0 })
		reconcileOnce() // a new reconciler, as after a restart
		Expect(tokenSecretNow().Annotations).NotTo(HaveKey(haganeTokenRevokeAnnotation))
		hg.mu.Lock()
		Expect(hg.revoked).To(Equal([]string{"hgt_scaler"}))
		Expect(hg.rotations).To(Equal(1))
		hg.mu.Unlock()
	})

	It("keeps a daily CronJob, on the operator's image, that may rotate only its own Secret", func() {
		Expect(k8sClient.Create(ctx, newScaleSet(func(s *hyperspikeiov1.HaganeRunnerScaleSetSpec) {
			s.Repository = "widgets"
			s.CASecretRef = &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "hagane-ca"}, Key: caCertKey}
		}))).To(Succeed())
		reconcileOnce()
		reconcileOnce()
		name := types.NamespacedName{Name: key.Name + "-hagane-token-rotation", Namespace: DEFAULT}
		cj := &batchv1.CronJob{}
		Expect(k8sClient.Get(ctx, name, cj)).To(Succeed())
		Expect(cj.Spec.Schedule).To(MatchRegexp(`^\d+ \d+ \* \* \*$`))
		Expect(cj.Spec.ConcurrencyPolicy).To(Equal(batchv1.ForbidConcurrent))
		Expect(cj.OwnerReferences).To(HaveLen(1))
		pod := cj.Spec.JobTemplate.Spec.Template.Spec
		Expect(pod.ServiceAccountName).To(Equal(name.Name))
		Expect(pod.Containers).To(HaveLen(1))
		c := pod.Containers[0]
		Expect(c.Image).To(Equal(testOperatorImage))
		Expect(c.Command).To(Equal([]string{operatorBinary}))
		Expect(c.Args).To(Equal([]string{RotateHaganeTokenCommand, "--namespace=" + DEFAULT, "--secret=" + tokenSecret,
			"--key=" + runnerTokenKey, "--url=" + hg.URL, "--org=" + testOrgName, "--repository=widgets",
			"--ca-file=" + haganeCADir + "/" + haganeCAFile}))
		Expect(pod.Volumes).To(HaveLen(1))
		Expect(pod.Volumes[0].Secret.SecretName).To(Equal("hagane-ca"))

		role := &rbacv1.Role{}
		Expect(k8sClient.Get(ctx, name, role)).To(Succeed())
		Expect(role.Rules).To(Equal([]rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"secrets"},
			ResourceNames: []string{tokenSecret}, Verbs: []string{"get", "update"}}}))
		rb := &rbacv1.RoleBinding{}
		Expect(k8sClient.Get(ctx, name, rb)).To(Succeed())
		Expect(rb.Subjects).To(Equal([]rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: name.Name, Namespace: DEFAULT}}))
		Expect(k8sClient.Get(ctx, name, &corev1.ServiceAccount{})).To(Succeed())
	})

	It("rotates from the CronJob while the controller is stopped, and the two don't both rotate", func() {
		Expect(k8sClient.Create(ctx, newScaleSet(nil))).To(Succeed())
		reconcileOnce()
		reconcileOnce()
		secret := types.NamespacedName{Name: tokenSecret, Namespace: DEFAULT}
		scope := hagane.Scope{Org: testOrgName}
		hc, err := hagane.New(hg.URL, "", nil)
		Expect(err).NotTo(HaveOccurred())
		job := HaganeTokenRotation{Client: k8sClient, Now: func() time.Time { return clock }, Holder: "cronjob/a"}

		// Not due: the CronJob leaves it.
		out, err := job.Rotate(ctx, secret, runnerTokenKey, hc, scope, true)
		Expect(err).NotTo(HaveOccurred())
		Expect(out.Rotated).To(BeFalse())

		// A day later, with the controller stopped, the CronJob rotates
		// it; the controller then finds it fresh.
		clock = clock.Add(25 * time.Hour)
		out, err = job.Rotate(ctx, secret, runnerTokenKey, hc, scope, true)
		Expect(err).NotTo(HaveOccurred())
		Expect(out.Rotated).To(BeTrue())
		sec := tokenSecretNow()
		Expect(string(sec.Data[runnerTokenKey])).To(Equal("hgt_scaler-2"))
		Expect(sec.Annotations).NotTo(HaveKey(haganeTokenRotatingAnnotation))
		Expect(sec.Annotations).NotTo(HaveKey(haganeTokenRevokeAnnotation))
		reconcileOnce()
		hg.mu.Lock()
		Expect(hg.rotations).To(Equal(2))
		hg.mu.Unlock()

		// While the CronJob holds the lease the controller backs off,
		// without calling it a failure; a lapsed lease is taken over.
		clock = clock.Add(25 * time.Hour)
		sec = tokenSecretNow()
		sec.Annotations[haganeTokenRotatingAnnotation] = "cronjob/b " + clock.Add(-time.Minute).UTC().Format(time.RFC3339)
		Expect(k8sClient.Update(ctx, sec)).To(Succeed())
		_, s := reconcileOnce()
		Expect(meta.IsStatusConditionFalse(s.Status.Conditions, conditionCredentialRotated)).To(BeFalse(), "%+v", s.Status.Conditions)
		hg.mu.Lock()
		Expect(hg.rotations).To(Equal(2))
		hg.mu.Unlock()
		clock = clock.Add(haganeRotationLease)
		reconcileOnce()
		Expect(string(tokenSecretNow().Data[runnerTokenKey])).To(Equal("hgt_scaler-3"))

		// Two that claim at once: the Secret's resourceVersion lets only
		// one through, and the other backs off before calling Hagane.
		clock = clock.Add(25 * time.Hour)
		racer := HaganeTokenRotation{Client: k8sClient, Now: func() time.Time { return clock }, Holder: "controller"}
		job.Client = &raceClient{Client: k8sClient, before: func() {
			defer GinkgoRecover()
			_, err := racer.Rotate(ctx, secret, runnerTokenKey, hc.WithToken("hgt_scaler-3"), scope, true)
			Expect(err).NotTo(HaveOccurred())
		}}
		_, err = job.Rotate(ctx, secret, runnerTokenKey, hc, scope, true)
		Expect(err).To(MatchError(ErrHaganeRotationBusy))
		Expect(string(tokenSecretNow().Data[runnerTokenKey])).To(Equal("hgt_scaler-4"))
		hg.mu.Lock()
		Expect(hg.rotations).To(Equal(4))
		hg.mu.Unlock()
	})

	It("names the scale sets that fit the same jobs more specifically, so each job is counted once", func() {
		hg.set(func(h *fakeHagane) { h.queued, h.ceded = 1, 2 })
		Expect(k8sClient.Create(ctx, newScaleSet(nil))).To(Succeed())
		peer := newScaleSet(func(s *hyperspikeiov1.HaganeRunnerScaleSetSpec) { s.Labels = []string{"linux:host"} })
		peer.Name = "hrss-linux"
		other := newScaleSet(func(s *hyperspikeiov1.HaganeRunnerScaleSetSpec) {
			s.Labels = []string{"linux"}
			s.Org = "elsewhere"
		})
		other.Name = "hrss-elsewhere"
		Expect(k8sClient.Create(ctx, peer)).To(Succeed())
		Expect(k8sClient.Create(ctx, other)).To(Succeed())
		DeferCleanup(func() {
			for _, o := range []*hyperspikeiov1.HaganeRunnerScaleSet{peer, other} {
				cleanup(ctx, &hyperspikeiov1.HaganeRunnerScaleSet{ObjectMeta: metav1.ObjectMeta{Name: o.Name, Namespace: o.Namespace}})
			}
		})
		reconcileOnce()
		_, s := reconcileOnce()
		Expect(s.Status.CededJobs).To(Equal(int64(2)))
		hg.mu.Lock()
		q, err := url.ParseQuery(hg.demands[len(hg.demands)-1])
		hg.mu.Unlock()
		Expect(err).NotTo(HaveOccurred())
		// The one-label set in the same org ranks first; the other org's
		// is none of Hagane's business here.
		Expect(q["scale_set"]).To(Equal([]string{DEFAULT + "/hrss"}))
		Expect(q["peer"]).To(Equal([]string{DEFAULT + "/hrss-linux||linux"}))

		// The peer itself names none: hrss ranks after it.
		peers, err := reconciler().haganePeers(ctx, peer)
		Expect(err).NotTo(HaveOccurred())
		Expect(peers).To(BeEmpty())

		// A repository's scale set ranks before the org's, whatever its labels.
		Expect(k8sClient.Get(ctx, key, s)).To(Succeed())
		s.Spec.Repository = "widgets"
		Expect(k8sClient.Update(ctx, s)).To(Succeed())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: peer.Name, Namespace: DEFAULT}, peer)).To(Succeed())
		peers, err = reconciler().haganePeers(ctx, peer)
		Expect(err).NotTo(HaveOccurred())
		Expect(peers).To(Equal([]hagane.Peer{{Name: DEFAULT + "/hrss", Repository: "widgets",
			Labels: []string{"ubuntu-latest", "linux"}}}))
	})
})

const testOperatorImage = "ghcr.io/hyperspike/forge-operator:test"

// raceClient runs before, once, ahead of its first Update: another writer
// getting there first.
type raceClient struct {
	client.Client
	before func()
	done   bool
}

func (c *raceClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if !c.done {
		c.done = true
		c.before()
	}
	return c.Client.Update(ctx, obj, opts...)
}
