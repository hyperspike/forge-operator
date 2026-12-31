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
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/yaml"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
	"hyperspike.io/forge-operator/internal/hagane"
)

const (
	haganeScaleSetFinalizer = "haganerunnerscaleset.hyperspike.io/finalizer"
	// haganeScaleSetLabel names the scale set a runner pod belongs to.
	haganeScaleSetLabel = "hyperspike.io/hagane-scale-set"
	haganeRunnerApp     = "hagane-runner"

	haganeDefaultMaxRunners  = 10
	haganeDefaultPoll        = 15 * time.Second
	haganeDefaultIdleTimeout = 5 * time.Minute
	// haganeStartWithin is how long a new runner has at least to connect
	// to Hagane before Hagane refuses it: long enough for a pod to pull its
	// images. It is longer than idleTimeout, after which a pod that hasn't
	// started is replaced anyway, and at most Hagane's day.
	haganeStartWithin    = 15 * time.Minute
	haganeStartWithinMax = 24 * time.Hour

	haganeCADir  = "/hagane-ca"
	haganeCAFile = "ca.crt"
	// haganeCAVolume and haganeTokenVolume are the volumes the operator
	// adds to a runner pod.
	haganeCAVolume    = "hagane-ca"
	haganeTokenVolume = "runner-token"
)

// HaganeRunnerScaleSetReconciler follows Hagane's demand for a scale set's
// labels with one-job runner pods, each registered just in time.
type HaganeRunnerScaleSetReconciler struct {
	client.Client
	// APIReader reads the credentials Secret past the cache while rotating
	// its token; the Client when nil.
	APIReader client.Reader
	Scheme    *runtime.Scheme
	// RotationImage is the operator's own image, which each scale set's
	// token rotation CronJob runs; no CronJob when empty.
	RotationImage string
	Recorder      events.EventRecorder
	// Now is the clock pods' ages are measured by; time.Now when nil.
	Now func() time.Time
	// cilium overrides whether the cluster serves CiliumNetworkPolicies,
	// for tests.
	cilium *bool
	// SpireServed overrides whether the cluster serves ClusterSPIFFEIDs,
	// for tests.
	SpireServed *bool
}

// +kubebuilder:rbac:groups=hyperspike.io,resources=haganerunnerscalesets,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=hyperspike.io,resources=haganerunnerscalesets/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=hyperspike.io,resources=haganerunnerscalesets/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=pods,verbs=create;delete;get;list;watch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=create;get;list;watch;update
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=create;get;list;watch;update
// +kubebuilder:rbac:groups="",resources=serviceaccounts,verbs=create;get;list;watch;update
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=roles;rolebindings,verbs=create;get;list;watch;update
// +kubebuilder:rbac:groups=batch,resources=cronjobs,verbs=create;get;list;watch;update;delete

func (r *HaganeRunnerScaleSetReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// haganeSettings are a scale set's tunables with their defaults.
type haganeSettings struct {
	minRunners, maxRunners int
	poll, idleTimeout      time.Duration
	dind                   bool
	// identity is the sandbox's SPIFFE identity, nil without one.
	identity *sandboxIdentity
}

func haganeScaleSettings(s *hyperv1.HaganeRunnerScaleSet) haganeSettings {
	out := haganeSettings{maxRunners: haganeDefaultMaxRunners, poll: haganeDefaultPoll,
		idleTimeout: haganeDefaultIdleTimeout, dind: true}
	sp := s.Spec
	if sp.MinRunners != nil {
		out.minRunners = int(*sp.MinRunners)
	}
	if sp.MaxRunners != nil {
		out.maxRunners = int(*sp.MaxRunners)
	}
	if sp.PollIntervalSeconds != nil {
		out.poll = time.Duration(*sp.PollIntervalSeconds) * time.Second
	}
	if sp.IdleTimeoutMinutes != nil {
		out.idleTimeout = time.Duration(*sp.IdleTimeoutMinutes) * time.Minute
	}
	if sp.DockerInDocker != nil {
		out.dind = *sp.DockerInDocker
	}
	return out
}

func haganeScope(s *hyperv1.HaganeRunnerScaleSet) hagane.Scope {
	return hagane.Scope{Org: s.Spec.Org, Repository: s.Spec.Repository}
}

// haganeClass is the scale set's class as Hagane names it.
func haganeClass(s *hyperv1.HaganeRunnerScaleSet) string {
	if s.Spec.Class == hyperv1.HaganeRunnerAgent {
		return "agent"
	}
	return "standard"
}

// haganeLabelNames are the names of the scale set's labels, the part
// before any colon, which a job's runs-on names.
func haganeLabelNames(s *hyperv1.HaganeRunnerScaleSet) []string {
	out := make([]string, 0, len(s.Spec.Labels))
	for _, l := range s.Spec.Labels {
		name, _, _ := strings.Cut(l, ":")
		if name = strings.TrimSpace(name); name != "" && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

func haganePodSelector(s *hyperv1.HaganeRunnerScaleSet) client.MatchingLabels {
	return client.MatchingLabels{runnerModeLabel: runnerModeValue, haganeScaleSetLabel: s.Name}
}

func haganeConfigName(s *hyperv1.HaganeRunnerScaleSet) string {
	return s.Name + "-hagane-runner-config"
}

// haganeRunnerName is the name a pod's runner has in Hagane: the pod's
// name and namespace, as other runners' are.
func haganeRunnerName(pod *corev1.Pod) string {
	return pod.Name + "." + pod.Namespace
}

// registrationRefused says Hagane refused to register s, and when to try
// again; a 429 goes back to Reconcile, which waits as long as Hagane says.
func registrationRefused(s *hyperv1.HaganeRunnerScaleSet, scope hagane.Scope, refused error,
	poll time.Duration) (ctrl.Result, error) {
	if _, ok := hagane.RateLimited(refused); ok {
		return ctrl.Result{}, refused
	}
	markCondition(s, &s.Status.Conditions, conditionReady, metav1.ConditionFalse, "HaganeRefused",
		fmt.Sprintf("Hagane refused the token for the runners of %s: %v", scope, refused))
	return ctrl.Result{RequeueAfter: poll}, nil
}

// Reconcile follows Hagane's demand: see reconcileScaleSet.
func (r *HaganeRunnerScaleSetReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	s := &hyperv1.HaganeRunnerScaleSet{}
	if err := r.Get(ctx, req.NamespacedName, s); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !s.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, r.finalize(ctx, s)
	}
	if controllerutil.AddFinalizer(s, haganeScaleSetFinalizer) {
		if err := r.Update(ctx, s); err != nil {
			return ctrl.Result{}, err
		}
	}
	before := s.DeepCopy()
	res, err := r.reconcileScaleSet(ctx, s)
	if wait, ok := hagane.RateLimited(err); ok {
		// An error would retry within milliseconds, each try spending
		// more of the budget Hagane says is gone.
		markCondition(s, &s.Status.Conditions, conditionReady, metav1.ConditionFalse, "RateLimited",
			fmt.Sprintf("Hagane is rate limiting the scale set's credential; trying again in %s: %v", wait, err))
		res, err = ctrl.Result{RequeueAfter: wait}, nil
	}
	s.Status.ObservedGeneration = s.Generation
	changed := !equality.Semantic.DeepEqual(before.Status, s.Status)
	return finishStatus(ctx, r.Client, s, before, changed, res, err)
}

// haganeClient builds the scale set's Hagane client from its Secrets,
// which are read from the API server each time, so a rotated token is
// used at once. It also returns the CA, for the runner pods.
func (r *HaganeRunnerScaleSetReconciler) haganeClient(ctx context.Context, s *hyperv1.HaganeRunnerScaleSet) (*hagane.Client, []byte, error) {
	if s.Spec.CredentialsSecretRef == nil {
		return nil, nil, errors.New("the scale set has no credentialsSecretRef")
	}
	token, _, err := secretValue(ctx, r.Client, s.Namespace, *s.Spec.CredentialsSecretRef)
	if err != nil {
		return nil, nil, err
	}
	ca, err := r.haganeCA(ctx, s)
	if err != nil {
		return nil, nil, err
	}
	c, err := hagane.New(s.Spec.URL, strings.TrimSpace(token), ca)
	return c, ca, err
}

// haganeCA is the PEM CAs caSecretRef names, if any.
func (r *HaganeRunnerScaleSetReconciler) haganeCA(ctx context.Context, s *hyperv1.HaganeRunnerScaleSet) ([]byte, error) {
	var ca []byte
	if ref := s.Spec.CASecretRef; ref != nil {
		v, _, err := secretValue(ctx, r.Client, s.Namespace, *ref)
		if err != nil {
			return nil, err
		}
		ca = []byte(v)
	}
	return ca, nil
}

// scaleSetClient is the scale set's Hagane client, on its token (kept
// rotated, by the controller and its CronJob) or its SVID, and the CA
// for its runner pods; or why there is none.
func (r *HaganeRunnerScaleSetReconciler) scaleSetClient(ctx context.Context, s *hyperv1.HaganeRunnerScaleSet) (
	*hagane.Client, []byte, *agentBlocked, error) {
	if s.Spec.Spiffe != nil {
		ca, err := r.haganeCA(ctx, s)
		if err != nil {
			return nil, nil, &agentBlocked{"CredentialsUnavailable", err.Error()}, nil
		}
		hc, blocked, err := r.reconcileScaleSetSpiffe(ctx, s, ca)
		return hc, ca, blocked, err
	}
	if s.Status.Credential == hyperv1.HaganeCredentialSPIFFE {
		if err := r.removeScalerBot(ctx, s); err != nil {
			return nil, nil, nil, fmt.Errorf("undoing spiffe: %w", err)
		}
	}
	// First, so the token rotates on schedule whatever else is wrong.
	if err := r.upsertHaganeRotationJob(ctx, s); err != nil {
		return nil, nil, nil, fmt.Errorf("token rotation CronJob: %w", err)
	}
	hc, ca, err := r.haganeClient(ctx, s)
	if err != nil {
		return nil, nil, &agentBlocked{"CredentialsUnavailable", err.Error()}, nil
	}
	s.Status.Credential = hyperv1.HaganeCredentialToken
	return r.rotateHaganeCredential(ctx, s, hc), ca, nil, nil
}

// haganePodState is what Hagane says of a runner pod.
type haganePodState struct {
	pod *corev1.Pod
	id  int64
	// busy is a runner running a job; gone one Hagane no longer lists
	// (its job is done, or it was removed), whose pod is about to exit.
	busy, gone bool
}

// reconcileScaleSet reads Hagane's demand for the scale set's labels, and
// keeps a runner pod for each job queued, plus minRunners waiting, up to
// maxRunners. Pods that ended are removed with their runners; idle pods
// past idleTimeout that the demand doesn't need are removed when Hagane
// agrees their runner is idle, so a runner that just took a job keeps it.
// Hagane's demand can't be watched, so it polls; the pods are watched, so
// one that finishes is removed at once.
func (r *HaganeRunnerScaleSetReconciler) reconcileScaleSet(ctx context.Context, s *hyperv1.HaganeRunnerScaleSet) (ctrl.Result, error) {
	settings := haganeScaleSettings(s)
	fail := func(err error) (ctrl.Result, error) {
		markReadyCondition(s, &s.Status.Conditions, err, "", "", "")
		return ctrl.Result{}, err
	}
	hc, ca, blocked, err := r.scaleSetClient(ctx, s)
	if err != nil {
		return fail(err)
	}
	if blocked != nil {
		markCondition(s, &s.Status.Conditions, conditionReady, metav1.ConditionFalse, blocked.reason, blocked.message)
		// The Secrets are watched; a change reconciles again.
		return ctrl.Result{RequeueAfter: settings.poll}, nil
	}
	scope := haganeScope(s)
	// Registered, so Hagane splits the demand with every other scale set
	// of the org, whoever runs it. Not registered, it would count jobs
	// another scale set counts too, so it starts nothing.
	registered, refused := r.registerHagane(ctx, s, hc, settings)
	if refused != nil {
		return registrationRefused(s, scope, refused, settings.poll)
	}
	if !registered {
		markCondition(s, &s.Status.Conditions, conditionReady, metav1.ConditionFalse, reasonNotRegistered,
			"the scale set isn't registered with Hagane; see the Registered condition")
		return ctrl.Result{RequeueAfter: settings.poll}, nil
	}
	demand, err := hc.Demand(ctx, scope, haganeClass(s), haganeLabelNames(s), haganeScaleSetName(s))
	if errors.Is(err, hagane.ErrNotRegistered) || errors.Is(err, hagane.ErrNotManager) {
		// Removed, or taken over, since it was renewed: register it
		// again at the next poll.
		s.Status.ScaleSetID = 0
		markCondition(s, &s.Status.Conditions, conditionRegistered, metav1.ConditionFalse, reasonRegistrationFailed, err.Error())
		markCondition(s, &s.Status.Conditions, conditionReady, metav1.ConditionFalse, reasonNotRegistered,
			"the scale set isn't registered with Hagane; see the Registered condition")
		return ctrl.Result{RequeueAfter: settings.poll}, nil
	}
	if err != nil {
		if hagane.IsStatus(err, 401) || hagane.IsStatus(err, 403) || hagane.IsStatus(err, 404) {
			markCondition(s, &s.Status.Conditions, conditionReady, metav1.ConditionFalse, "HaganeRefused",
				fmt.Sprintf("Hagane refused the token for the runners of %s: %v", scope, err))
			return ctrl.Result{RequeueAfter: settings.poll}, nil
		}
		return fail(fmt.Errorf("reading the demand of %s: %w", scope, err))
	}
	if err := r.upsertHaganeConfig(ctx, s); err != nil {
		return fail(fmt.Errorf("runner config ConfigMap: %w", err))
	}
	// Before any pod starts, so none runs outside its sandbox.
	if blocked, err := r.syncHaganeSandbox(ctx, s); err != nil {
		return fail(err)
	} else if blocked != nil {
		markCondition(s, &s.Status.Conditions, conditionReady, metav1.ConditionFalse, blocked.reason, blocked.message)
		return ctrl.Result{RequeueAfter: settings.poll}, nil
	}
	if si, blocked, err := r.syncSandboxIdentity(ctx, s); err != nil {
		return fail(fmt.Errorf("the sandbox's SPIFFE identity: %w", err))
	} else if blocked != nil {
		markCondition(s, &s.Status.Conditions, conditionReady, metav1.ConditionFalse, blocked.reason, blocked.message)
		return ctrl.Result{RequeueAfter: settings.poll}, nil
	} else {
		settings.identity = si
	}
	states, err := r.haganePods(ctx, s, hc, scope)
	if err != nil {
		return fail(err)
	}

	waiting := 0
	for _, st := range states {
		if !st.busy && !st.gone && st.pod.DeletionTimestamp.IsZero() {
			waiting++
		}
	}
	need := int(demand.Queued) + settings.minRunners
	created, scaleErr := r.scaleUpHagane(ctx, s, hc, ca, settings, min(need-waiting, settings.maxRunners-len(states)))
	stuck, err := r.reapHagane(ctx, s, hc, scope, settings, states, need)
	if err != nil {
		return fail(errors.Join(scaleErr, err))
	}

	active, idle, pending := 0, created, created > 0
	for _, st := range states {
		switch {
		case st.busy:
			active++
		case st.pod.DeletionTimestamp.IsZero() && !st.gone && !slices.Contains(stuck, st.pod):
			idle++
			pending = pending || st.pod.Status.Phase == corev1.PodPending
		}
	}
	s.Status.QueuedJobs, s.Status.HeldJobs, s.Status.RunningJobs = demand.Queued, demand.Held, demand.Running
	s.Status.CededJobs = demand.Ceded
	s.Status.ActiveRunners = int32(active) // #nosec G115 -- bounded by maxRunners
	s.Status.IdleRunners = int32(idle)     // #nosec G115 -- bounded by maxRunners
	if scaleErr != nil {
		return fail(scaleErr)
	}
	requeue := ctrl.Result{RequeueAfter: settings.poll}
	if r.markHaganePodsNotStarting(s, settings, stuck, pending) {
		return requeue, nil
	}
	markCondition(s, &s.Status.Conditions, conditionReady, metav1.ConditionTrue, reasonSynced,
		fmt.Sprintf("following the demand of %s", scope))
	return requeue, nil
}

// haganePods lists the scale set's runner pods and what Hagane says of
// their runners. Pods that ended are deleted, and their runners with them.
func (r *HaganeRunnerScaleSetReconciler) haganePods(ctx context.Context, s *hyperv1.HaganeRunnerScaleSet,
	hc *hagane.Client, scope hagane.Scope) ([]haganePodState, error) {
	pods := &corev1.PodList{}
	if err := r.List(ctx, pods, client.InNamespace(s.Namespace), haganePodSelector(s)); err != nil {
		return nil, err
	}
	runners, err := hc.Runners(ctx, scope)
	if err != nil {
		return nil, fmt.Errorf("listing the runners of %s: %w", scope, err)
	}
	status := map[int64]string{}
	for _, rn := range runners {
		status[rn.ID] = rn.Status
	}
	var states []haganePodState
	for i := range pods.Items {
		p := &pods.Items[i]
		if !metav1.IsControlledBy(p, s) {
			continue
		}
		id, _ := strconv.ParseInt(p.Annotations[runnerIDAnnotation], 10, 64)
		if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
			// A runner whose pod failed before its job ended is removed,
			// which cancels the job rather than leaving it to time out.
			if err := hc.DeleteRunner(ctx, scope, id); id != 0 && err != nil {
				log.FromContext(ctx).Error(err, "removing the runner of an ended pod", "pod", p.Name)
			}
			if err := client.IgnoreNotFound(r.Delete(ctx, p)); err != nil {
				return nil, err
			}
			continue
		}
		st, listed := status[id]
		states = append(states, haganePodState{pod: p, id: id, busy: st == hagane.RunnerActive,
			gone: !listed && p.Status.Phase == corev1.PodRunning})
	}
	return states, nil
}

// scaleUpHagane starts n runner pods (none when n <= 0), each with a runner
// Hagane makes for it. It returns how many it started.
func (r *HaganeRunnerScaleSetReconciler) scaleUpHagane(ctx context.Context, s *hyperv1.HaganeRunnerScaleSet,
	hc *hagane.Client, ca []byte, settings haganeSettings, n int) (int, error) {
	created := 0
	for range n {
		if err := r.startHaganeRunner(ctx, s, hc, ca, settings); err != nil {
			return created, err
		}
		created++
	}
	if created > 0 {
		r.Recorder.Eventf(s, nil, corev1.EventTypeNormal, "RunnersScaledUp", "Scale",
			"started %d runner pods for the jobs Hagane has queued", created)
	}
	return created, nil
}

// startHaganeRunner has Hagane make a just-in-time runner and starts the
// pod that runs as it, with its token in a Secret the pod owns.
func (r *HaganeRunnerScaleSetReconciler) startHaganeRunner(ctx context.Context, s *hyperv1.HaganeRunnerScaleSet,
	hc *hagane.Client, ca []byte, settings haganeSettings) error {
	scope := haganeScope(s)
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: s.Name + "-" + rand.String(5), Namespace: s.Namespace}}
	within := min(max(haganeStartWithin, settings.idleTimeout+5*time.Minute), haganeStartWithinMax)
	jit, err := hc.CreateJitRunner(ctx, scope, haganeRunnerName(pod), haganeClass(s), s.Spec.Labels, within)
	if err != nil {
		return fmt.Errorf("making a runner in %s: %w", scope, err)
	}
	removeRunner := func(what string) {
		if derr := hc.DeleteRunner(ctx, scope, jit.Runner.ID); derr != nil {
			log.FromContext(ctx).Error(derr, what, "runner", jit.Runner.ID)
		}
	}
	pod = haganeRunnerPod(s, settings, pod.Name, jit, ca)
	err = controllerutil.SetControllerReference(s, pod, r.Scheme)
	if err == nil {
		err = r.Create(ctx, pod)
	}
	if err != nil {
		removeRunner("removing the runner of a pod that wasn't created")
		return fmt.Errorf("runner pod: %w", err)
	}
	// The pod waits for its token Secret, which goes with the pod.
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: runnerTokenSecretName(pod.Name), Namespace: s.Namespace,
			Labels: map[string]string{haganeScaleSetLabel: s.Name}},
		Type:       corev1.SecretTypeOpaque,
		StringData: map[string]string{runnerTokenKey: jit.Token},
	}
	err = controllerutil.SetOwnerReference(pod, secret, r.Scheme)
	if err == nil {
		err = r.Create(ctx, secret)
	}
	if err != nil {
		if derr := client.IgnoreNotFound(r.Delete(ctx, pod)); derr != nil {
			log.FromContext(ctx).Error(derr, "removing a runner pod without its token", "pod", pod.Name)
		}
		removeRunner("removing the runner of a pod without its token")
		return fmt.Errorf("runner token Secret: %w", err)
	}
	return nil
}

// reapHagane removes runner pods the demand doesn't need: idle ones past
// idleTimeout beyond need, oldest first, if Hagane removes their runner as
// idle (one that took a job meanwhile keeps it); and pods still Pending
// past idleTimeout, unscheduled or unable to pull an image, whatever the
// demand, which it returns. The next poll starts others for them.
func (r *HaganeRunnerScaleSetReconciler) reapHagane(ctx context.Context, s *hyperv1.HaganeRunnerScaleSet,
	hc *hagane.Client, scope hagane.Scope, settings haganeSettings, states []haganePodState, need int) ([]*corev1.Pod, error) {
	now := r.now()
	var stuck, candidates []haganePodState
	idle := 0
	for _, st := range states {
		p := st.pod
		if st.busy || st.gone || !p.DeletionTimestamp.IsZero() {
			continue
		}
		old := now.Sub(p.CreationTimestamp.Time) >= settings.idleTimeout
		if old && p.Status.Phase == corev1.PodPending {
			stuck = append(stuck, st)
			continue
		}
		idle++
		if old {
			candidates = append(candidates, st)
		}
	}
	slices.SortFunc(candidates, func(a, b haganePodState) int {
		return a.pod.CreationTimestamp.Compare(b.pod.CreationTimestamp.Time)
	})
	if s.Spec.Agent == nil {
		candidates = candidates[:max(0, min(idle-need, len(candidates)))]
	}
	// An agent scale set's pods are recycled past idleTimeout even when
	// needed: their deadline counts the wait, and leaves the job only
	// maxDurationMinutes after it.
	removed := 0
	var stuckPods []*corev1.Pod
	for _, st := range slices.Concat(stuck, candidates) {
		if st.id != 0 {
			err := hc.DeleteIdleRunner(ctx, scope, st.id)
			if errors.Is(err, hagane.ErrBusy) {
				continue // it took a job since the runners were listed
			}
			if err != nil {
				return nil, fmt.Errorf("removing an idle runner of %s: %w", scope, err)
			}
		}
		if err := client.IgnoreNotFound(r.Delete(ctx, st.pod)); err != nil {
			return nil, err
		}
		if st.pod.Status.Phase == corev1.PodPending {
			stuckPods = append(stuckPods, st.pod)
		} else {
			removed++
		}
	}
	if removed > 0 {
		r.Recorder.Eventf(s, nil, corev1.EventTypeNormal, "RunnersScaledDown", "Scale",
			"removed %d idle runner pods the demand no longer needs", removed)
	}
	return stuckPods, nil
}

// markHaganePodsNotStarting sets Ready False while runner pods don't start,
// as an Ephemeral Runner's does (markPodsNotStarting). It reports whether
// it set the condition.
func (r *HaganeRunnerScaleSetReconciler) markHaganePodsNotStarting(s *hyperv1.HaganeRunnerScaleSet,
	settings haganeSettings, stuck []*corev1.Pod, pending bool) bool {
	prev := meta.FindStatusCondition(s.Status.Conditions, conditionReady)
	was := prev != nil && prev.Status == metav1.ConditionFalse && prev.Reason == reasonPodsNotStarting
	if len(stuck) == 0 {
		if !was || !pending {
			return false
		}
		markCondition(s, &s.Status.Conditions, conditionReady, metav1.ConditionFalse, reasonPodsNotStarting, prev.Message)
		return true
	}
	msg := fmt.Sprintf("runner pod %s didn't start within %s (%s); it was replaced",
		stuck[0].Name, settings.idleTimeout, podStartProblem(stuck[0]))
	if len(stuck) > 1 {
		msg = fmt.Sprintf("%d runner pods, such as %s, didn't start within %s (%s); they were replaced",
			len(stuck), stuck[0].Name, settings.idleTimeout, podStartProblem(stuck[0]))
	}
	markCondition(s, &s.Status.Conditions, conditionReady, metav1.ConditionFalse, reasonPodsNotStarting, msg)
	if !was {
		r.Recorder.Eventf(s, nil, corev1.EventTypeWarning, reasonPodsNotStarting, "Scale", "%s", msg)
	}
	return true
}

// haganeRunnerConfig is the part of forgejo-runner's config.yaml the
// operator writes: one job at a time, and the cache Hagane serves rather
// than the runner's own (Hagane's guides/actions-cache.md).
type haganeRunnerConfig struct {
	Log    map[string]string `json:"log"`
	Runner struct {
		Capacity int               `json:"capacity"`
		Envs     map[string]string `json:"envs"`
		Timeout  string            `json:"timeout,omitempty"`
	} `json:"runner"`
	Cache struct {
		Enabled bool `json:"enabled"`
	} `json:"cache"`
}

func haganeConfigYAML(s *hyperv1.HaganeRunnerScaleSet) (string, error) {
	var c haganeRunnerConfig
	c.Log = map[string]string{"level": "info"}
	c.Runner.Capacity = 1
	c.Runner.Envs = map[string]string{"ACTIONS_CACHE_URL": strings.TrimSuffix(s.Spec.URL, "/") + "/api/actions/"}
	if s.Spec.Agent != nil {
		c.Runner.Timeout = haganeJobTimeout(s)
	}
	b, err := yaml.Marshal(c)
	return string(b), err
}

func (r *HaganeRunnerScaleSetReconciler) upsertHaganeConfig(ctx context.Context, s *hyperv1.HaganeRunnerScaleSet) error {
	cfg, err := haganeConfigYAML(s)
	if err != nil {
		return err
	}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: haganeConfigName(s), Namespace: s.Namespace}}
	_, err = controllerutil.CreateOrUpdate(ctx, r.Client, cm, func() error {
		cm.Labels = map[string]string{haganeScaleSetLabel: s.Name}
		cm.Data = map[string]string{runnerConfigKey: cfg}
		return controllerutil.SetControllerReference(s, cm, r.Scheme)
	})
	return err
}

// haganeRunnerPod is the pod a just-in-time runner runs in: the template,
// with forgejo-runner's one-job as the runner container, waiting for a job
// its labels match, and, unless turned off, a Docker daemon beside it.
func haganeRunnerPod(s *hyperv1.HaganeRunnerScaleSet, settings haganeSettings, name string,
	jit hagane.JitRunner, ca []byte) *corev1.Pod {
	var tmpl corev1.PodTemplateSpec
	if s.Spec.Template != nil {
		tmpl = *s.Spec.Template.DeepCopy()
	}
	spec := &tmpl.Spec
	if settings.dind {
		d := dindRunnerPod(nil)
		spec.Volumes = append(spec.Volumes, d.Volumes...)
		spec.InitContainers = append(spec.InitContainers, d.InitContainers...)
		dc := d.Containers[0]
		c := haganeRunnerContainer(spec)
		c.Env = append(c.Env, dc.Env...)
		for _, m := range dc.VolumeMounts {
			if m.Name != dataVolume {
				c.VolumeMounts = append(c.VolumeMounts, m)
			}
		}
	}
	c := haganeRunnerContainer(spec)
	if c.Image == "" {
		c.Image = defaultImage(forgejoRunnerImage)
	}
	c.Command = []string{"forgejo-runner", "-c", runnerConfigDir + "/" + runnerConfigKey, "one-job", "--wait",
		"--url", jit.URL, "--uuid", jit.UUID, "--token-url", "file://" + runnerTokenDir + "/" + runnerTokenKey}
	for _, l := range s.Spec.Labels {
		c.Command = append(c.Command, "--label", l)
	}
	c.Args = nil
	c.VolumeMounts = append(c.VolumeMounts,
		corev1.VolumeMount{Name: haganeTokenVolume, MountPath: runnerTokenDir, ReadOnly: true},
		corev1.VolumeMount{Name: runnerConfigVol, MountPath: runnerConfigDir, ReadOnly: true},
		corev1.VolumeMount{Name: dataVolume, MountPath: runnerDataDir})
	if c.WorkingDir == "" {
		c.WorkingDir = runnerDataDir
	}
	spec.Volumes = append(spec.Volumes,
		corev1.Volume{Name: haganeTokenVolume, VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{SecretName: runnerTokenSecretName(name)}}},
		corev1.Volume{Name: runnerConfigVol, VolumeSource: corev1.VolumeSource{
			ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: haganeConfigName(s)}}}},
		corev1.Volume{Name: dataVolume, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})
	annotations := map[string]string{}
	maps.Copy(annotations, tmpl.Annotations)
	annotations[runnerIDAnnotation] = strconv.FormatInt(jit.Runner.ID, 10)
	if len(ca) > 0 {
		// Go reads every directory of SSL_CERT_DIR: the system's and Hagane's.
		c.Env = append(c.Env, corev1.EnvVar{Name: "SSL_CERT_DIR", Value: "/etc/ssl/certs:" + haganeCADir})
		c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: haganeCAVolume, MountPath: haganeCADir, ReadOnly: true})
		ref := s.Spec.CASecretRef
		spec.Volumes = append(spec.Volumes, corev1.Volume{Name: haganeCAVolume, VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{SecretName: ref.Name,
				Items: []corev1.KeyToPath{{Key: ref.Key, Path: haganeCAFile}}}}})
		sum := sha256.Sum256(ca)
		annotations["hyperspike.io/hagane-ca-hash"] = hex.EncodeToString(sum[:8])
	}
	spec.RestartPolicy = corev1.RestartPolicyNever
	sandboxHaganePod(s, settings, spec)
	identifyHaganePod(s, settings.identity, spec)
	podLabels := map[string]string{}
	maps.Copy(podLabels, tmpl.Labels)
	podLabels[appNameLabel] = haganeRunnerApp
	podLabels[runnerModeLabel] = runnerModeValue
	podLabels[haganeScaleSetLabel] = s.Name
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: s.Namespace, Labels: podLabels, Annotations: annotations},
		Spec:       *spec,
	}
}

// haganeRunnerContainer is the pod's runner container, added when the
// template has none.
func haganeRunnerContainer(spec *corev1.PodSpec) *corev1.Container {
	for i := range spec.Containers {
		if spec.Containers[i].Name == runnerContainer {
			return &spec.Containers[i]
		}
	}
	spec.Containers = append([]corev1.Container{{Name: runnerContainer}}, spec.Containers...)
	return &spec.Containers[0]
}

// finalize deregisters the scale set from Hagane and removes the runners of
// its pods, as a courtesy, then lets the scale set go; its pods and
// ConfigMap are owned, and go with it.
func (r *HaganeRunnerScaleSetReconciler) finalize(ctx context.Context, s *hyperv1.HaganeRunnerScaleSet) error {
	if !controllerutil.ContainsFinalizer(s, haganeScaleSetFinalizer) {
		return nil
	}
	hc, _, err := r.haganeClient(ctx, s)
	if s.Spec.Spiffe != nil {
		var ident scaleSetIdentity
		var blocked *agentBlocked
		if ident, blocked, err = r.scaleSetSpiffe(ctx, s); err == nil && blocked != nil {
			err = errors.New(blocked.message)
		}
		// Only the ID it has used: the spec may name another since.
		if err == nil && (s.Status.Credential != hyperv1.HaganeCredentialSPIFFE || s.Status.SpiffeID != ident.id) {
			err = errors.New("the scale set never authenticated with its SVID")
		}
		var ca []byte
		if err == nil {
			ca, err = r.haganeCA(ctx, s)
		}
		if err == nil {
			hc, err = hagane.NewWithAuth(s.Spec.URL, func(ctx context.Context) (string, error) {
				return operatorSVIDs.JWT(ctx, ident.id, ident.audience)
			}, ca)
		}
	}
	if err == nil {
		// Deregistered first, so its jobs go to the other scale sets at
		// once. Failing, the lease runs out by itself.
		if err := r.deregisterHagane(ctx, s, hc); err != nil {
			r.Recorder.Eventf(s, nil, corev1.EventTypeWarning, "ScaleSetNotDeregistered", "Delete",
				"deregistering the scale set from Hagane: %v; its lease runs out in %s", err, haganeLease(haganeScaleSettings(s)))
		}
		pods := &corev1.PodList{}
		if err := r.List(ctx, pods, client.InNamespace(s.Namespace), haganePodSelector(s)); err != nil {
			return err
		}
		var errs []error
		for i := range pods.Items {
			id, _ := strconv.ParseInt(pods.Items[i].Annotations[runnerIDAnnotation], 10, 64)
			if id != 0 && metav1.IsControlledBy(&pods.Items[i], s) {
				errs = append(errs, hc.DeleteRunner(ctx, haganeScope(s), id))
			}
		}
		if err := errors.Join(errs...); err != nil {
			r.Recorder.Eventf(s, nil, corev1.EventTypeWarning, "RunnersNotRemoved", "Delete",
				"removing the scale set's runners from Hagane: %v", err)
		}
	} else {
		r.Recorder.Eventf(s, nil, corev1.EventTypeWarning, "RunnersNotRemoved", "Delete",
			"the scale set's runners are left in Hagane, which removes them once offline: %v", err)
	}
	if err := deleteClusterSPIFFEIDs(ctx, r.Client, s, r.spireServed(), spiffeRoleSandbox); err != nil {
		return err
	}
	if err := r.removeScalerBot(ctx, s); err != nil {
		r.Recorder.Eventf(s, nil, corev1.EventTypeWarning, "ScalerBotNotRemoved", "Delete",
			"removing the scale set's bot and SPIFFE registration: %v", err)
	}
	forgetHaganeScaleSetMetrics(s.Namespace, s.Name)
	haganeRotationFailed(s.UID, time.Time{})
	controllerutil.RemoveFinalizer(s, haganeScaleSetFinalizer)
	return r.Update(ctx, s)
}

// haganeScaleSetSecretRefs lists the Secrets a scale set reads.
func haganeScaleSetSecretRefs(obj client.Object) []string {
	s, ok := obj.(*hyperv1.HaganeRunnerScaleSet)
	if !ok {
		return nil
	}
	return secretNames(s.Spec.CredentialsSecretRef, s.Spec.CASecretRef)
}

// SetupWithManager sets up the controller with the Manager.
func (r *HaganeRunnerScaleSetReconciler) SetupWithManager(mgr ctrl.Manager) error {
	b, err := watchSecretRefs(mgr, ctrl.NewControllerManagedBy(mgr), &hyperv1.HaganeRunnerScaleSet{},
		&hyperv1.HaganeRunnerScaleSetList{}, haganeScaleSetSecretRefs)
	if err != nil {
		return err
	}
	return b.
		For(&hyperv1.HaganeRunnerScaleSet{}).
		// Runner pods carry runnerModeLabel, which the Pod cache selects.
		Owns(&corev1.Pod{}).
		Owns(&corev1.ConfigMap{}).
		Owns(&netv1.NetworkPolicy{}).
		Owns(&batchv1.CronJob{}).
		Named("haganerunnerscaleset").
		Complete(r)
}
