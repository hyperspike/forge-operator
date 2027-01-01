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
	"fmt"
	"maps"
	"net/http"
	"slices"
	"time"

	certv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
	valkeyv1 "hyperspike.io/valkey-operator/api/v1"
)

// Conditions of a Hagane, besides Ready, DatabaseReady and CacheReady,
// which it shares with Forge.
const (
	conditionGitdbReady   = "GitdbReady"
	conditionSecretsReady = "SecretsReady"

	// reasonDevelopmentKey is SecretsReady's reason without secrets.bao.
	reasonDevelopmentKey = "DevelopmentKey"
	reasonGitdbMissing   = "GitdbCRDMissing"
	// reasonCacheNotConfigured is CacheReady's reason without
	// spec.valkey; Ready doesn't wait on it.
	reasonCacheNotConfigured = "NotConfigured"

	haganeFinalizer = "hagane.hyperspike.io/finalizer"
)

// The kinds a Hagane makes that other operators serve.
var (
	cnpgDatabaseKinds = []schema.GroupVersionKind{cnpgClusterGVK, cnpgDatabaseGVK}
	issuerGVK         = certv1.SchemeGroupVersion.WithKind("Issuer")
	nodeSetGVK        = schema.GroupVersionKind{Group: "gitdb.hyperspike.io", Version: "v1alpha1", Kind: "NodeSet"}
)

// HaganeReconciler reconciles a Hagane: its Postgres, its Valkey if any, internal CA,
// gitdb (with a gitdb-operator of its own) and Hagane.
type HaganeReconciler struct {
	client.Client
	Recorder events.EventRecorder
	Scheme   *runtime.Scheme
	// HTTP calls gitdb's admin API to set up Hagane's service account;
	// nil uses one that trusts the install's internal CA.
	HTTP func(ca []byte) *http.Client
	// GitdbURL is the routers' admin API; nil is their Service.
	GitdbURL func(*hyperv1.Hagane) string
	// UpgradeCheck reads a finished upgrade check Job (PodStatusCheckReader).
	UpgradeCheck UpgradeCheckReader
	// RegistryJWKS reads a finished registry-jwks Job; nil is
	// PodStatusJWKSReader.
	RegistryJWKS RegistryJWKSReader
	// SpireServed says whether spire-controller-manager's CRD is
	// installed; nil asks the API server.
	SpireServed *bool
	// APIReader reads past the cache, so a token isn't minted on a stale
	// status that hasn't caught up with the move to SPIFFE; nil reads the
	// cache.
	APIReader client.Reader
}

// +kubebuilder:rbac:groups=hyperspike.io,resources=haganes,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=hyperspike.io,resources=haganes/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=hyperspike.io,resources=haganes/finalizers,verbs=update
// +kubebuilder:rbac:groups=postgresql.cnpg.io,resources=clusters;databases,verbs=get;list;watch;create;update;delete
// +kubebuilder:rbac:groups=hyperspike.io,resources=valkeys,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=cert-manager.io,resources=issuers;certificates,verbs=get;list;watch;create;update;delete
// +kubebuilder:rbac:groups=gitdb.hyperspike.io,resources=nodesets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=gitdb.hyperspike.io,resources=nodesets/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=apps,resources=deployments;statefulsets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;create;delete;patch
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;watch;create;update;delete;patch
// +kubebuilder:rbac:groups="",resources=persistentvolumes;nodes,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=services;secrets;serviceaccounts,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="";events.k8s.io,resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=coordination.k8s.io,resources=leases,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=policy,resources=poddisruptionbudgets,verbs=get;list;watch;create;update;delete
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=roles;rolebindings;clusterroles;clusterrolebindings,verbs=get;list;watch;create;update;delete
// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;update;delete
// +kubebuilder:rbac:groups=networking.k8s.io,resources=ingresses,verbs=get;list;watch;create;update;delete
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=httproutes,verbs=create;delete;get;list;watch;update

// Reconcile deploys a Hagane. The status is built in memory and written
// once, at the end.
func (r *HaganeReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	h := &hyperv1.Hagane{}
	if err := r.Get(ctx, req.NamespacedName, h); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if h.GetDeletionTimestamp() != nil {
		return ctrl.Result{}, r.finalizeHagane(ctx, h)
	}
	if controllerutil.AddFinalizer(h, haganeFinalizer) {
		if err := r.Update(ctx, h); err != nil {
			return ctrl.Result{}, err
		}
	}
	if err := r.keepExistingValkey(ctx, h); err != nil {
		return ctrl.Result{}, err
	}
	before := h.DeepCopy()
	res, err := r.reconcileHagane(ctx, h)
	if err != nil {
		markReadyCondition(h, &h.Status.Conditions, err, "", "", "")
	} else if wake, werr := r.jobStartWake(ctx, h, time.Now()); werr != nil {
		err = werr
	} else if wake > 0 && (res.RequeueAfter == 0 || wake < res.RequeueAfter) {
		res.RequeueAfter = wake
	}
	h.Status.ObservedGeneration = h.Generation
	changed := !equality.Semantic.DeepEqual(before.Status, h.Status)
	return finishStatus(ctx, r.Client, h, before, changed, res, err)
}

// annotationValkeyDecided marks a Hagane whose Valkey the operator has
// decided on since spec.valkey made Valkey optional.
const annotationValkeyDecided = "hyperspike.io/valkey-decided"

// keepExistingValkey runs once per install. An install from before
// spec.valkey, which has the Valkey the operator made for it, is given
// spec.valkey, so that making Valkey optional doesn't delete a cache that
// keeps a maintenance window's sign-ins. Every install is then marked,
// so that removing spec.valkey later deletes the Valkey as asked.
func (r *HaganeReconciler) keepExistingValkey(ctx context.Context, h *hyperv1.Hagane) error {
	if h.Annotations[annotationValkeyDecided] != "" {
		return nil
	}
	kept := false
	if !haganeValkeyOn(h) && kindServed(r.RESTMapper(), valkeyGVK) {
		vk := &valkeyv1.Valkey{}
		err := r.Get(ctx, client.ObjectKey{Name: haganeValkey(h), Namespace: h.Namespace}, vk)
		switch {
		case err == nil && metav1.IsControlledBy(vk, h):
			h.Spec.Valkey = &hyperv1.HaganeValkeySpec{}
			kept = true
		case err != nil && !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err):
			return err
		}
	}
	if h.Annotations == nil {
		h.Annotations = map[string]string{}
	}
	h.Annotations[annotationValkeyDecided] = labelTrue
	if err := r.Update(ctx, h); err != nil {
		return err
	}
	if kept {
		r.Recorder.Eventf(h, nil, corev1.EventTypeNormal, "ValkeyKept", "Update",
			"set spec.valkey to keep the Valkey %s this install already has; remove spec.valkey to delete it", haganeValkey(h))
	}
	return nil
}

// jobStartWake is when the next of the install's running Jobs passes its
// start deadline, from now, or 0 for none: a pod waiting on its image
// changes nothing the reconciler watches.
func (r *HaganeReconciler) jobStartWake(ctx context.Context, h *hyperv1.Hagane, now time.Time) (time.Duration, error) {
	jobs := &batchv1.JobList{}
	if err := r.List(ctx, jobs, client.InNamespace(h.Namespace),
		client.MatchingLabels{appInstanceLabel: h.Name, appPartOfLabel: haganeApp}); err != nil {
		return 0, err
	}
	var wake time.Duration
	for i := range jobs.Items {
		job := &jobs.Items[i]
		if done, failed := jobDone(job); done || failed || job.CreationTimestamp.IsZero() || job.Annotations[jobStuckAnnotation] != "" ||
			job.Status.Ready != nil && *job.Status.Ready > 0 {
			continue
		}
		d := job.CreationTimestamp.Add(jobStartDeadline).Sub(now)
		if d <= 0 {
			// Past it and not failed: its pod runs, or Ready isn't
			// reported; look again now and then, not in a loop.
			d = time.Minute
		}
		if wake == 0 || d < wake {
			wake = d
		}
	}
	return wake, nil
}

// mark records a condition, with an event when its status or reason
// changes.
func (r *HaganeReconciler) mark(h *hyperv1.Hagane, condition string, status metav1.ConditionStatus, reason, msg string) {
	prev := meta.FindStatusCondition(h.Status.Conditions, condition)
	if prev == nil || prev.Status != status || prev.Reason != reason {
		kind := corev1.EventTypeNormal
		if status == metav1.ConditionFalse && reason != "Provisioning" && reason != reasonProgressing {
			kind = corev1.EventTypeWarning
		}
		r.Recorder.Eventf(h, nil, kind, reason, condition, "%s", msg)
	}
	markCondition(h, &h.Status.Conditions, condition, status, reason, msg)
}

// wait marks condition False with reason and makes Ready say the same.
func (r *HaganeReconciler) wait(h *hyperv1.Hagane, condition, reason, msg string) {
	if condition != conditionReady {
		r.mark(h, condition, metav1.ConditionFalse, reason, msg)
	}
	markCondition(h, &h.Status.Conditions, conditionReady, metav1.ConditionFalse, reason, msg)
}

const reasonProgressing = "Progressing"

// haganeDependency is an operator a Hagane needs, always or, with
// needed, only when its spec asks for what that operator runs.
type haganeDependency struct {
	gvks      []schema.GroupVersionKind
	condition string
	reason    string
	message   string
	needed    func(*hyperv1.Hagane) bool
}

var haganeDependencies = []haganeDependency{
	{gvks: cnpgDatabaseKinds, condition: conditionDatabaseReady, reason: reasonPostgresOperatorMissing,
		message: "CloudNativePG's Cluster and Database CRDs aren't installed; Hagane needs CloudNativePG 1.30 or later"},
	{gvks: []schema.GroupVersionKind{valkeyGVK}, condition: conditionCacheReady, reason: reasonValkeyOperatorMissing,
		message: "the Valkey operator's CRD isn't installed; spec.valkey needs it", needed: haganeValkeyOn},
	{gvks: []schema.GroupVersionKind{certificateGVK, issuerGVK}, reason: reasonCertManagerMissing,
		message: "cert-manager's Certificate and Issuer CRDs aren't installed"},
	{gvks: []schema.GroupVersionKind{nodeSetGVK}, condition: conditionGitdbReady, reason: reasonGitdbMissing,
		message: "gitdb's NodeSet CRD isn't installed; the operator applies it at start unless --install-crds=false"},
}

// missingDependency marks the first missing operator in Ready, and each on
// its own condition. It returns true when one is missing.
func (r *HaganeReconciler) missingDependency(h *hyperv1.Hagane) bool {
	missing := false
	for _, d := range haganeDependencies {
		if d.needed != nil && !d.needed(h) {
			continue
		}
		served := true
		for _, gvk := range d.gvks {
			served = served && kindServed(r.RESTMapper(), gvk)
		}
		if served {
			continue
		}
		if d.condition != "" {
			r.mark(h, d.condition, metav1.ConditionFalse, d.reason, d.message)
		}
		if !missing {
			if d.condition == "" {
				r.mark(h, conditionReady, metav1.ConditionFalse, d.reason, d.message)
			} else {
				markCondition(h, &h.Status.Conditions, conditionReady, metav1.ConditionFalse, d.reason, d.message)
			}
		}
		missing = true
	}
	return missing
}

func (r *HaganeReconciler) reconcileHagane(ctx context.Context, h *hyperv1.Hagane) (ctrl.Result, error) {
	h.Status.URL = haganeURL(h)
	r.decideTopology(h)
	if r.missingDependency(h) {
		return ctrl.Result{}, nil
	}
	// An upgrade's first steps, holding the spec to what runs until
	// Hagane's migration may start; finishUpgrade does the rest after.
	upRes, err := r.beginUpgrade(ctx, h)
	if err != nil {
		return ctrl.Result{}, err
	}
	res, err := r.reconcileInstall(ctx, h)
	if err != nil {
		return res, err
	}
	finRes, err := r.finishUpgrade(ctx, h)
	if err != nil {
		return ctrl.Result{}, err
	}
	return soonest(res, upRes, finRes), nil
}

// soonest is the earliest of results' requeues.
func soonest(results ...ctrl.Result) ctrl.Result {
	var out ctrl.Result
	for _, r := range results {
		if r.Requeue { //nolint:staticcheck // Requeue is what finishUpgrade asks for to go on at once
			out.Requeue = true
		}
		if r.RequeueAfter > 0 && (out.RequeueAfter == 0 || r.RequeueAfter < out.RequeueAfter) {
			out.RequeueAfter = r.RequeueAfter
		}
	}
	return out
}

// reconcileInstall makes the install as the (possibly held) spec says.
func (r *HaganeReconciler) reconcileInstall(ctx context.Context, h *hyperv1.Hagane) (ctrl.Result, error) {
	if err := r.upsertHaganeCAs(ctx, h); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.upsertHaganeExposure(ctx, h); err != nil {
		return ctrl.Result{}, err
	}
	dbReady, err := r.upsertHaganePostgres(ctx, h)
	if err != nil {
		return ctrl.Result{}, err
	}
	cacheReady, err := r.upsertHaganeValkey(ctx, h)
	if err != nil {
		return ctrl.Result{}, err
	}
	if err := r.upsertHaganeSecrets(ctx, h); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.upsertHaganeMail(ctx, h); err != nil {
		return ctrl.Result{}, err
	}
	if !dbReady {
		r.wait(h, conditionReady, "DatabaseNotReady", "waiting for the Postgres cluster "+haganeDBCluster(h))
		return ctrl.Result{}, nil
	}
	forge, res, err := r.reconcileGitdb(ctx, h)
	if err != nil {
		return ctrl.Result{}, err
	}
	migrated, err := r.reconcileHaganeMigration(ctx, h)
	if err != nil {
		return ctrl.Result{}, err
	}
	switch {
	case forge == nil:
		markCondition(h, &h.Status.Conditions, conditionReady, metav1.ConditionFalse, "GitdbNotReady",
			conditionMessage(h, conditionGitdbReady))
		return res, nil
	case haganeValkeyOn(h) && !cacheReady:
		r.wait(h, conditionReady, "CacheNotReady", "waiting for Valkey "+haganeValkey(h))
		return res, nil
	case !migrated:
		markCondition(h, &h.Status.Conditions, conditionReady, metav1.ConditionFalse, "NotMigrated",
			conditionMessage(h, conditionMigrated))
		return res, nil
	}
	available, err := r.upsertHaganeServer(ctx, h, forge)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !available {
		what := "Hagane's Deployment " + h.Name
		switch {
		case haganePod(h):
			what = "Hagane's pod " + h.Name + "-0"
		case haganeSearchOn(h):
			what = "Hagane's search nodes " + haganeSearch(h)
		}
		r.wait(h, conditionInstanceReady, reasonProgressing, "waiting for "+what+" to become available")
		return res, nil
	}
	r.mark(h, conditionInstanceReady, metav1.ConditionTrue, "Available", "Hagane's API is available")
	if err := r.reconcileIdentityProviders(ctx, h); err != nil {
		return ctrl.Result{}, err
	}
	tokenWake, err := r.reconcileOperatorToken(ctx, h)
	if err != nil {
		return ctrl.Result{}, err
	}
	res = soonest(res, ctrl.Result{RequeueAfter: tokenWake})
	spiffeWake, err := r.reconcileSpiffe(ctx, h)
	if err != nil {
		return ctrl.Result{}, err
	}
	res = soonest(res, ctrl.Result{RequeueAfter: spiffeWake})
	if err := r.reconcileScimToken(ctx, h); err != nil {
		return ctrl.Result{}, err
	}
	hash, err := r.haganeSecretsHash(ctx, h)
	if err != nil {
		return ctrl.Result{}, err
	}
	registryReady, wake, err := r.upsertHaganeRegistry(ctx, h, hash)
	if err != nil {
		return ctrl.Result{}, err
	}
	res = soonest(res, ctrl.Result{RequeueAfter: wake})
	if haganeRegistryOn(h) && !registryReady {
		markCondition(h, &h.Status.Conditions, conditionReady, metav1.ConditionFalse, "RegistryNotReady",
			conditionMessage(h, conditionRegistryReady))
		return res, nil
	}
	if h.Status.Upgrade == nil && h.Status.Image == "" {
		// The first install; an upgrade sets them when it is done.
		h.Status.Image = haganeImage(h)
		h.Status.Version = h.Spec.Version
	}
	r.mark(h, conditionReady, metav1.ConditionTrue, reasonSynced, "Hagane is available at "+h.Status.URL)
	return res, nil
}

// finalizeHagane deletes the cluster-scoped objects a Hagane's
// gitdb-operator needs, which can't be owned by it; the rest go with it.
func (r *HaganeReconciler) finalizeHagane(ctx context.Context, h *hyperv1.Hagane) error {
	for _, obj := range haganeClusterScoped(h) {
		if err := r.Delete(ctx, obj); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	if err := deleteClusterSPIFFEIDs(ctx, r.Client, h, r.spireServed()); err != nil {
		return err
	}
	if controllerutil.RemoveFinalizer(h, haganeFinalizer) {
		return r.Update(ctx, h)
	}
	return nil
}

// SetupWithManager sets up the controller with the Manager. Kinds of
// other operators are watched when their CRDs were there at start; the
// reconciler waits on a missing one with a reason in Ready.
func (r *HaganeReconciler) SetupWithManager(mgr ctrl.Manager) error {
	b := ctrl.NewControllerManagedBy(mgr).
		For(&hyperv1.Hagane{}).
		Owns(&appsv1.Deployment{}).
		Owns(&appsv1.StatefulSet{}).
		Owns(&batchv1.Job{}).
		Owns(&corev1.Service{}).
		Owns(&corev1.Secret{}).
		Owns(&corev1.ConfigMap{}).
		Owns(&corev1.PersistentVolumeClaim{}).
		Owns(&policyv1.PodDisruptionBudget{}).
		Owns(&netv1.NetworkPolicy{}).
		Owns(&netv1.Ingress{})
	mapper := mgr.GetRESTMapper()
	if kindServed(mapper, cnpgClusterGVK) {
		b = b.Owns(&cnpgv1.Cluster{})
	}
	if kindServed(mapper, cnpgDatabaseGVK) {
		b = b.Owns(&cnpgv1.Database{})
	}
	if kindServed(mapper, valkeyGVK) {
		b = b.Owns(&valkeyv1.Valkey{})
	}
	if kindServed(mapper, certificateGVK) {
		b = b.Owns(&certv1.Certificate{})
	}
	if kindServed(mapper, nodeSetGVK) {
		ns := &unstructured.Unstructured{}
		ns.SetGroupVersionKind(nodeSetGVK)
		b = b.Owns(ns)
	}
	if kindServed(mapper, gatewayV1.WithKind("HTTPRoute")) {
		b = b.Owns(&gwv1.HTTPRoute{})
	}
	// Secrets Hagane reads that others own: CloudNativePG's owner login,
	// Valkey's password, and the spec's.
	b = b.Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.haganesReading))
	return b.Named(haganeApp).Complete(r)
}

// haganesReading are the Haganes in secret's namespace that read it.
func (r *HaganeReconciler) haganesReading(ctx context.Context, secret client.Object) []reconcile.Request {
	list := &hyperv1.HaganeList{}
	if err := r.List(ctx, list, client.InNamespace(secret.GetNamespace())); err != nil {
		return nil
	}
	var out []reconcile.Request
	for i := range list.Items {
		h := &list.Items[i]
		names := append(haganeInputSecrets(h), haganeDBCluster(h)+"-app")
		names = append(names, haganeMailSecrets(h)...)
		if sg := h.Spec.Signing; sg != nil && sg.TokenSecret != nil {
			names = append(names, sg.TokenSecret.Name)
		}
		for _, p := range h.Spec.IdentityProviders {
			if p.ClientSecret != nil {
				names = append(names, p.ClientSecret.Name)
			}
		}
		if slices.Contains(names, secret.GetName()) {
			out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(h)})
		}
	}
	return out
}

// haganeOwn makes h the controller of obj, with h's labels for component.
func (r *HaganeReconciler) haganeOwn(h *hyperv1.Hagane, obj client.Object, component string) error {
	l := obj.GetLabels()
	if l == nil {
		l = map[string]string{}
	}
	maps.Copy(l, haganeLabels(h, component))
	obj.SetLabels(l)
	return controllerutil.SetControllerReference(h, obj, r.Scheme)
}

// upsert creates or updates obj, mutated by f, as h's.
func (r *HaganeReconciler) upsert(ctx context.Context, h *hyperv1.Hagane, obj client.Object, component string, f func() error) error {
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, obj, func() error {
		if err := f(); err != nil {
			return err
		}
		return r.haganeOwn(h, obj, component)
	})
	if err != nil {
		return fmt.Errorf("%T %s: %w", obj, obj.GetName(), err)
	}
	return nil
}
