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
	"strconv"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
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
}

func newFakeHagane() *fakeHagane {
	h := &fakeHagane{status: map[int64]string{}, nextID: 100}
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
	if r.Header.Get("Authorization") != "Bearer hgt_scaler" {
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
	case r.Method == http.MethodGet && path == base+"/demand":
		h.demands = append(h.demands, r.URL.RawQuery)
		reply(http.StatusOK, map[string]any{"queued": h.queued, "held": 1, "running": 0, "runners": map[string]any{}})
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
	)

	reconciler := func() *HaganeRunnerScaleSetReconciler {
		return &HaganeRunnerScaleSetReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(),
			Recorder: events.NewFakeRecorder(100), Now: func() time.Time { return clock }}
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
})
