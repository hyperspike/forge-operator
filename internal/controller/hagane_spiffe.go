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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	hapi "github.com/hyperspike/hagane/client"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
	"hyperspike.io/forge-operator/internal/svid"
)

// SPIFFE on a Hagane (docs/design/hagane-spiffe.md): the enterprise trusts
// spec.spiffe's trust domain, the operator's bot is bound to the
// operator's SPIFFE ID, and, once an SVID works, the operator's token is
// revoked and its Secret deleted.

// +kubebuilder:rbac:groups=spire.spiffe.io,resources=clusterspiffeids,verbs=get;list;watch;create;update;delete;deletecollection
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch

const (
	conditionSpiffeReady = "SPIFFEReady"

	reasonNoWorkloadAPI           = "OperatorHasNoWorkloadAPI"
	reasonControllerManagerAbsent = "ControllerManagerMissing"
	reasonTrustDomainRefused      = "TrustDomainRefused"
	reasonBundleUnreachable       = "BundleUnreachable"
	reasonSVIDRefused             = "SVIDRefused"
	reasonBundleMissing           = "BundleMissing"

	// haganeOperatorBot is the enterprise bot `hagane operator-token`
	// makes, which the operator acts as.
	haganeOperatorBot = "forge-operator"

	// spiffeRecheck is how often the operator checks its SVID still works,
	// and reads a configMapRef bundle.
	spiffeRecheck = time.Minute

	labelSpiffeHagane    = "hyperspike.io/hagane"
	labelSpiffeNamespace = "hyperspike.io/hagane-namespace"
	labelSpiffeFor       = "hyperspike.io/spiffe-for"

	fieldMatchLabels = "matchLabels"
)

// clusterSPIFFEIDGVK is spire-controller-manager's registration kind.
var clusterSPIFFEIDGVK = schema.GroupVersionKind{Group: "spire.spiffe.io", Version: "v1alpha1", Kind: "ClusterSPIFFEID"}

// operatorSVIDs gives the operator's JWT-SVIDs (SetOperatorSVIDs); nil, the
// operator has no Workload API.
var operatorSVIDs svid.Source = (*svid.Cached)(nil)

// SetOperatorSVIDs sets where the operator gets its JWT-SVIDs.
func SetOperatorSVIDs(s svid.Source) {
	if s != nil {
		operatorSVIDs = s
	}
}

// OperatorWorkload is the operator's own pod, as a ClusterSPIFFEID selects
// it: its namespace, its ServiceAccount and its pod labels.
type OperatorWorkload struct {
	Namespace, ServiceAccount string
	Labels                    map[string]string
}

// operatorWorkload is the operator's pod (SetOperatorWorkload). The labels
// are the pod template's in config/manager: SetOperatorWorkload replaces them
// with the running pod's own.
var operatorWorkload = OperatorWorkload{Namespace: "forge-operator-system", ServiceAccount: "forge-operator-controller-manager",
	Labels: map[string]string{"control-plane": "controller-manager"}}

// WorkloadLabels are a pod's labels a ClusterSPIFFEID can select it by: all
// but those its controller stamps per revision, which change on each rollout.
func WorkloadLabels(pod *corev1.Pod) map[string]string {
	out := map[string]string{}
	for k, v := range pod.Labels {
		switch k {
		case "pod-template-hash", "controller-revision-hash", "statefulset.kubernetes.io/pod-name",
			"apps.kubernetes.io/pod-index", "batch.kubernetes.io/controller-uid", "controller-uid":
			continue
		}
		out[k] = v
	}
	return out
}

// SetOperatorWorkload sets the operator's pod, for its ClusterSPIFFEIDs.
func SetOperatorWorkload(w OperatorWorkload) {
	if w.Namespace != "" {
		operatorWorkload.Namespace = w.Namespace
	}
	if w.ServiceAccount != "" {
		operatorWorkload.ServiceAccount = w.ServiceAccount
	}
	if len(w.Labels) > 0 {
		operatorWorkload.Labels = w.Labels
	}
}

// haganeOperatorID is the operator's SPIFFE ID for h.
func haganeOperatorID(h *hyperv1.Hagane) string {
	sp := h.Spec.Spiffe
	if sp.OperatorID != "" {
		return sp.OperatorID
	}
	return "spiffe://" + sp.TrustDomain + "/forge-operator/hagane/" + h.Namespace + "/" + h.Name
}

// spiffeSandboxPrefix is where agents' sandboxes' IDs are, which no bot
// may be bound to (§6).
func spiffeSandboxPrefix(td string) string { return "spiffe://" + td + "/forge-operator/sandbox/" }

// spiffePrivateHost is the bundle endpoint's host, which Hagane may reach
// at a private address (HAGANE_SPIFFE_PRIVATE_HOSTS).
func spiffePrivateHost(h *hyperv1.Hagane) string {
	if h.Spec.Spiffe == nil || h.Spec.Spiffe.Bundle.Endpoint == "" {
		return ""
	}
	u, err := url.Parse(h.Spec.Spiffe.Bundle.Endpoint)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// spireServed is whether spire-controller-manager's CRD is installed.
func (r *HaganeReconciler) spireServed() bool {
	if r.SpireServed != nil {
		return *r.SpireServed
	}
	return kindServed(r.RESTMapper(), clusterSPIFFEIDGVK)
}

// reconcileSpiffe keeps spec.spiffe, after the operator's token: it
// returns when to look again.
func (r *HaganeReconciler) reconcileSpiffe(ctx context.Context, h *hyperv1.Hagane) (time.Duration, error) {
	if h.Spec.Spiffe == nil {
		return r.removeSpiffe(ctx, h)
	}
	sp := h.Spec.Spiffe
	st := h.Status.Spiffe
	if st == nil {
		st = &hyperv1.HaganeSpiffeStatus{Credential: hyperv1.HaganeCredentialToken}
		h.Status.Spiffe = st
	}
	if st.TrustDomain != "" && st.TrustDomain != sp.TrustDomain {
		// Another domain: start over from the token, with the old one gone.
		return r.removeSpiffe(ctx, h)
	}
	st.Audience, st.OperatorID = haganeURL(h), haganeOperatorID(h)
	if c, ok := operatorSVIDs.(*svid.Cached); ok && c == nil {
		r.mark(h, conditionSpiffeReady, metav1.ConditionFalse, reasonNoWorkloadAPI, svid.ErrNoWorkloadAPI.Error())
		return 0, nil
	}
	if sp.SpireControllerManager != nil {
		if !r.spireServed() {
			r.mark(h, conditionSpiffeReady, metav1.ConditionFalse, reasonControllerManagerAbsent,
				"spire-controller-manager's ClusterSPIFFEID CRD isn't installed; spec.spiffe.spireControllerManager needs it")
			return 0, nil
		}
		if err := r.upsertClusterSPIFFEID(ctx, h, "operator", st.OperatorID, operatorWorkload); err != nil {
			return 0, err
		}
	}
	if st.Credential == hyperv1.HaganeCredentialSPIFFE {
		// Every call below goes as the SVID: check it first, and go back
		// to a token at once if it no longer works (§3, recovery).
		if err := r.checkOperatorSVID(ctx, h); err != nil {
			st.Credential = hyperv1.HaganeCredentialToken
			r.mark(h, conditionOperatorTokenReady, metav1.ConditionFalse, "FellBackToToken",
				"the operator's SVID stopped working; minting a token again")
			r.mark(h, conditionSpiffeReady, metav1.ConditionFalse, reasonSVIDRefused,
				fmt.Sprintf("Hagane refused the operator's SVID for %s: %v", st.OperatorID, err))
			return time.Second, nil
		}
	}
	conn, reason, msg, err := haganeConnFor(ctx, r.Client, h)
	if err != nil {
		return 0, err
	}
	if conn == nil {
		r.mark(h, conditionSpiffeReady, metav1.ConditionFalse, reason, msg)
		return 0, nil
	}
	if done, err := r.trustSpiffeDomain(ctx, h, conn); err != nil || !done {
		return spiffeRecheck, err
	}
	if done, err := r.bindOperatorBot(ctx, h, conn); err != nil || !done {
		return spiffeRecheck, err
	}
	if st.Credential != hyperv1.HaganeCredentialSPIFFE {
		if err := r.checkOperatorSVID(ctx, h); err != nil {
			r.mark(h, conditionSpiffeReady, metav1.ConditionFalse, reasonSVIDRefused,
				fmt.Sprintf("Hagane refused the operator's SVID for %s: %v", st.OperatorID, err))
			return spiffeRecheck, nil
		}
	}
	if st.Credential != hyperv1.HaganeCredentialSPIFFE {
		if err := r.retireOperatorToken(ctx, h, conn); err != nil {
			return 0, err
		}
		st.Credential = hyperv1.HaganeCredentialSPIFFE
	} else if left, err := r.operatorTokenLeft(ctx, h); err != nil {
		return 0, err
	} else if left {
		// A mint that started before the move to SPIFFE finished after it:
		// its token is live, and nobody holds it but its Job's pod.
		if err := r.retireOperatorToken(ctx, h, conn); err != nil {
			return 0, err
		}
	}
	r.mark(h, conditionSpiffeReady, metav1.ConditionTrue, "Authenticated",
		"the operator authenticates to Hagane as "+st.OperatorID+"; its token is revoked")
	r.mark(h, conditionOperatorTokenReady, metav1.ConditionTrue, "SPIFFE",
		"the operator authenticates with its SVID, so it holds no token")
	return spiffeRecheck, nil
}

// checkOperatorSVID calls Hagane as the operator's bot with its SVID.
func (r *HaganeReconciler) checkOperatorSVID(ctx context.Context, h *hyperv1.Hagane) error {
	st := h.Status.Spiffe
	asSVID, err := newHaganeAPI(haganeAPIBase(h, &corev1.Secret{}), func(ctx context.Context) (string, error) {
		return operatorSVIDs.JWT(ctx, st.OperatorID, st.Audience)
	})
	if err != nil {
		return err
	}
	g, err := asSVID.GetEnterpriseBotWithResponse(ctx, h.Status.Enterprise, haganeOperatorBot)
	if err == nil && g.StatusCode() != http.StatusOK {
		err = haganeErr("the operator's SVID", g, nil, http.StatusOK)
	}
	if err != nil {
		if c, ok := operatorSVIDs.(*svid.Cached); ok {
			c.Forget(st.OperatorID, st.Audience)
		}
	}
	return err
}

// spiffeBundleBody is the trust domain's keys for a create or update: the
// endpoint, or the configMapRef's JWK set. ok false with a message when
// the ConfigMap can't give one.
func (r *HaganeReconciler) spiffeBundleBody(ctx context.Context, h *hyperv1.Hagane) (map[string]any, string, string, error) {
	b := h.Spec.Spiffe.Bundle
	if b.Endpoint != "" {
		return map[string]any{"bundle_endpoint": b.Endpoint}, shortHash([]byte("endpoint\x00" + b.Endpoint)), "", nil
	}
	ref := b.ConfigMapRef
	ns := ref.Namespace
	if ns == "" {
		ns = h.Namespace
	}
	cm := &corev1.ConfigMap{}
	if err := r.Get(ctx, client.ObjectKey{Name: ref.Name, Namespace: ns}, cm); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, "", "the ConfigMap " + ns + "/" + ref.Name + " isn't there", nil
		}
		return nil, "", "", err
	}
	key := ref.Key
	if key == "" && len(cm.Data) == 1 {
		for k := range cm.Data {
			key = k
		}
	}
	raw, ok := cm.Data[key]
	if key == "" || !ok {
		return nil, "", "the ConfigMap " + ns + "/" + ref.Name + " has no key " + strconvQuote(key) + "; set configMapRef.key", nil
	}
	var jwks map[string]any
	if err := json.Unmarshal([]byte(raw), &jwks); err != nil {
		return nil, "", "the ConfigMap " + ns + "/" + ref.Name + "'s " + key + " isn't a JWK set: " + err.Error(), nil
	}
	return map[string]any{"bundle": jwks, "bundle_endpoint": ""}, shortHash([]byte("bundle\x00" + raw)), "", nil
}

func strconvQuote(s string) string { return fmt.Sprintf("%q", s) }

// trustSpiffeDomain has the enterprise trust spec.spiffe's domain, with
// its bundle and the sandboxes' prefix unbindable. done false with
// SPIFFEReady saying why.
func (r *HaganeReconciler) trustSpiffeDomain(ctx context.Context, h *hyperv1.Hagane, conn *haganeConn) (bool, error) {
	sp, st := h.Spec.Spiffe, h.Status.Spiffe
	body, hash, missing, err := r.spiffeBundleBody(ctx, h)
	if err != nil {
		return false, err
	}
	if missing != "" {
		r.mark(h, conditionSpiffeReady, metav1.ConditionFalse, reasonBundleMissing, missing)
		return false, nil
	}
	body["unbindable_prefixes"] = []string{spiffeSandboxPrefix(sp.TrustDomain)}
	hash = shortHash([]byte(hash + "\x00" + spiffeSandboxPrefix(sp.TrustDomain)))
	g, err := conn.api.GetTrustDomainWithResponse(ctx, conn.enterprise, sp.TrustDomain)
	if err != nil {
		return false, fmt.Errorf("the trust domain: %w", err)
	}
	switch {
	case g.StatusCode() == http.StatusNotFound:
		create := map[string]any{fieldName: sp.TrustDomain}
		for k, v := range body {
			if k == "bundle_endpoint" && v == "" {
				continue
			}
			create[k] = v
		}
		raw, _ := json.Marshal(create)
		c, err := conn.api.CreateTrustDomainWithBodyWithResponse(ctx, conn.enterprise, "application/json", bytes.NewReader(raw))
		if err != nil {
			return false, fmt.Errorf("trusting %s: %w", sp.TrustDomain, err)
		}
		if c.StatusCode() != http.StatusCreated {
			r.mark(h, conditionSpiffeReady, metav1.ConditionFalse, reasonTrustDomainRefused,
				haganeErr("trusting "+sp.TrustDomain, c, nil, http.StatusCreated).Error())
			return false, nil
		}
		st.BundleHash = hash
	case g.StatusCode() != http.StatusOK:
		return false, haganeErr("the trust domain", g, nil, http.StatusOK)
	case st.BundleHash != hash:
		raw, _ := json.Marshal(body)
		u, err := conn.api.UpdateTrustDomainWithBodyWithResponse(ctx, conn.enterprise, sp.TrustDomain, "application/json",
			bytes.NewReader(raw))
		if err != nil {
			return false, fmt.Errorf("updating %s: %w", sp.TrustDomain, err)
		}
		if u.StatusCode() != http.StatusOK {
			r.mark(h, conditionSpiffeReady, metav1.ConditionFalse, reasonTrustDomainRefused,
				haganeErr("updating "+sp.TrustDomain, u, nil, http.StatusOK).Error())
			return false, nil
		}
		st.BundleHash = hash
	case g.JSON200 != nil && g.JSON200.RefreshError != "":
		r.mark(h, conditionSpiffeReady, metav1.ConditionFalse, reasonBundleUnreachable,
			"Hagane can't refresh "+sp.TrustDomain+"'s keys: "+g.JSON200.RefreshError)
		// The keys it has still verify; carry on.
	}
	st.TrustDomain = sp.TrustDomain
	return true, nil
}

// bindOperatorBot binds the operator's bot to its SPIFFE ID.
func (r *HaganeReconciler) bindOperatorBot(ctx context.Context, h *hyperv1.Hagane, conn *haganeConn) (bool, error) {
	id := h.Status.Spiffe.OperatorID
	g, err := conn.api.GetEnterpriseBotWithResponse(ctx, conn.enterprise, haganeOperatorBot)
	if err := haganeErr("the operator's bot", g, err, http.StatusOK); err != nil {
		return false, err
	}
	if b := g.JSON200; b.SpiffeId != nil && *b.SpiffeId == id {
		return true, nil
	}
	u, err := conn.api.UpdateEnterpriseBotWithResponse(ctx, conn.enterprise, haganeOperatorBot, hapi.UpdateBot{SpiffeId: &id})
	if err != nil {
		return false, fmt.Errorf("binding the operator's bot: %w", err)
	}
	if u.StatusCode() != http.StatusOK {
		r.mark(h, conditionSpiffeReady, metav1.ConditionFalse, reasonTrustDomainRefused,
			haganeErr("binding the operator's bot to "+id, u, nil, http.StatusOK).Error())
		return false, nil
	}
	return true, nil
}

// retireOperatorToken revokes the operator bot's tokens and deletes the
// token Secret, now that its SVID works.
func (r *HaganeReconciler) retireOperatorToken(ctx context.Context, h *hyperv1.Hagane, conn *haganeConn) error {
	l, err := conn.api.ListEnterpriseBotTokensWithResponse(ctx, conn.enterprise, haganeOperatorBot)
	if err := haganeErr("the operator's tokens", l, err, http.StatusOK); err != nil {
		return err
	}
	for _, t := range l.JSON200.Items {
		if t.Revoked {
			continue
		}
		d, err := conn.api.RevokeEnterpriseBotTokenWithResponse(ctx, conn.enterprise, haganeOperatorBot, t.Id)
		if err := haganeErr("revoking the operator's token", d, err, http.StatusNoContent, http.StatusNotFound); err != nil {
			return err
		}
	}
	sec := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: haganeOperatorToken(h), Namespace: h.Namespace}}
	if err := client.IgnoreNotFound(r.Delete(ctx, sec)); err != nil {
		return err
	}
	// A mint Job's pod keeps the token as its termination message.
	jobs := &batchv1.JobList{}
	if err := r.List(ctx, jobs, client.InNamespace(h.Namespace),
		client.MatchingLabels(haganeSelector(h, operatorTokenComponent))); err != nil {
		return err
	}
	for i := range jobs.Items {
		err := r.Delete(ctx, &jobs.Items[i], client.PropagationPolicy(metav1.DeletePropagationBackground))
		if client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	log.FromContext(ctx).Info("the operator authenticates with its SVID; its token is revoked", "hagane", h.Name)
	return nil
}

// operatorTokenLeft says whether the operator's token Secret, or a Job
// that mints it, is still there while the operator is on its SVID.
func (r *HaganeReconciler) operatorTokenLeft(ctx context.Context, h *hyperv1.Hagane) (bool, error) {
	sec := &corev1.Secret{}
	err := r.Get(ctx, client.ObjectKey{Name: haganeOperatorToken(h), Namespace: h.Namespace}, sec)
	if err == nil {
		return true, nil
	}
	if !apierrors.IsNotFound(err) {
		return false, err
	}
	jobs := &batchv1.JobList{}
	if err := r.List(ctx, jobs, client.InNamespace(h.Namespace),
		client.MatchingLabels(haganeSelector(h, operatorTokenComponent))); err != nil {
		return false, err
	}
	return len(jobs.Items) > 0, nil
}

// removeSpiffe undoes spec.spiffe: first a token again, then the bot
// unbound, the domain no longer trusted and the ClusterSPIFFEIDs gone.
func (r *HaganeReconciler) removeSpiffe(ctx context.Context, h *hyperv1.Hagane) (time.Duration, error) {
	st := h.Status.Spiffe
	if st == nil {
		meta.RemoveStatusCondition(&h.Status.Conditions, conditionSpiffeReady)
		return 0, nil
	}
	if st.Credential == hyperv1.HaganeCredentialSPIFFE {
		// reconcileOperatorToken mints a token next time round.
		st.Credential = hyperv1.HaganeCredentialToken
		r.mark(h, conditionSpiffeReady, metav1.ConditionFalse, reasonProgressing, "minting a token before SPIFFE is removed")
		return time.Second, nil
	}
	conn, _, _, err := haganeConnFor(ctx, r.Client, h)
	if err != nil {
		return 0, err
	}
	if conn == nil {
		r.mark(h, conditionSpiffeReady, metav1.ConditionFalse, reasonProgressing, "waiting for the operator's token")
		return 0, nil
	}
	if st.OperatorID != "" {
		empty := ""
		u, err := conn.api.UpdateEnterpriseBotWithResponse(ctx, conn.enterprise, haganeOperatorBot, hapi.UpdateBot{SpiffeId: &empty})
		if err := haganeErr("unbinding the operator's bot", u, err, http.StatusOK, http.StatusNotFound); err != nil {
			return 0, err
		}
	}
	if st.TrustDomain != "" {
		d, err := conn.api.DeleteTrustDomainWithResponse(ctx, conn.enterprise, st.TrustDomain)
		if err := haganeErr("no longer trusting "+st.TrustDomain, d, err, http.StatusNoContent, http.StatusNotFound); err != nil {
			return 0, err
		}
	}
	if err := r.deleteClusterSPIFFEIDs(ctx, h); err != nil {
		return 0, err
	}
	h.Status.Spiffe = nil
	meta.RemoveStatusCondition(&h.Status.Conditions, conditionSpiffeReady)
	return 0, nil
}

// clusterSPIFFEIDName is the name of the ClusterSPIFFEID for role (such
// as operator, or scaleset/<name>) of h: cluster-scoped, so the
// namespace is in it.
func clusterSPIFFEIDName(h client.Object, role string) string {
	n := "forge-operator-" + strings.ReplaceAll(role, "/", "-")
	if len(n) > 40 {
		n = n[:40]
	}
	return strings.TrimRight(n, "-.") + "-" + shortHash([]byte(h.GetNamespace() + "/" + h.GetName() + "/" + role))[:10]
}

// upsertClusterSPIFFEID registers id for workload w, as role of owner.
func (r *HaganeReconciler) upsertClusterSPIFFEID(ctx context.Context, h *hyperv1.Hagane, role, id string, w OperatorWorkload) error {
	return upsertClusterSPIFFEID(ctx, r.Client, h, h.Spec.Spiffe, role, id, w)
}

// upsertClusterSPIFFEID registers SPIFFE ID id, for the pods of w, with
// spire-controller-manager (as class sp names), labelled for owner, which
// deletes it (a cluster-scoped object can't be owned).
func upsertClusterSPIFFEID(ctx context.Context, c client.Client, owner client.Object, sp *hyperv1.HaganeSpiffeSpec,
	role, id string, w OperatorWorkload) error {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(clusterSPIFFEIDGVK)
	obj.SetName(clusterSPIFFEIDName(owner, role))
	err := c.Get(ctx, client.ObjectKeyFromObject(obj), obj)
	if client.IgnoreNotFound(err) != nil {
		return err
	}
	exists := err == nil
	labels := obj.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	labels[labelSpiffeHagane] = owner.GetName()
	labels[labelSpiffeNamespace] = owner.GetNamespace()
	labels[labelSpiffeFor] = strings.ReplaceAll(strings.SplitN(role, "/", 2)[0], "/", "-")
	labels["app.kubernetes.io/managed-by"] = haganeOperatorBot
	obj.SetLabels(labels)
	podLabels := map[string]any{}
	for _, k := range slices.Sorted(maps.Keys(w.Labels)) {
		podLabels[k] = w.Labels[k]
	}
	spec := map[string]any{
		"spiffeIDTemplate":          id,
		"namespaceSelector":         map[string]any{fieldMatchLabels: map[string]any{corev1.LabelMetadataName: w.Namespace}},
		"podSelector":               map[string]any{fieldMatchLabels: podLabels},
		"workloadSelectorTemplates": []any{"k8s:ns:" + w.Namespace, "k8s:sa:" + w.ServiceAccount},
		"jwtTtl":                    "5m",
	}
	if sp.SpireControllerManager != nil && sp.SpireControllerManager.ClassName != "" {
		spec["className"] = sp.SpireControllerManager.ClassName
	}
	obj.Object["spec"] = spec
	if exists {
		return c.Update(ctx, obj)
	}
	return c.Create(ctx, obj)
}

// deleteClusterSPIFFEIDs deletes every ClusterSPIFFEID owner's labels mark,
// or only those for one of roles when given.
func deleteClusterSPIFFEIDs(ctx context.Context, c client.Client, owner client.Object, served bool, roles ...string) error {
	if !served {
		return nil
	}
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(clusterSPIFFEIDGVK.GroupVersion().WithKind(clusterSPIFFEIDGVK.Kind + "List"))
	if err := c.List(ctx, list, client.MatchingLabels{labelSpiffeHagane: owner.GetName(), labelSpiffeNamespace: owner.GetNamespace()}); err != nil {
		if meta.IsNoMatchError(err) {
			return nil
		}
		return err
	}
	for i := range list.Items {
		if len(roles) > 0 && !slices.Contains(roles, list.Items[i].GetLabels()[labelSpiffeFor]) {
			continue
		}
		if err := client.IgnoreNotFound(c.Delete(ctx, &list.Items[i])); err != nil {
			return err
		}
	}
	return nil
}

func (r *HaganeReconciler) deleteClusterSPIFFEIDs(ctx context.Context, h *hyperv1.Hagane) error {
	return deleteClusterSPIFFEIDs(ctx, r.Client, h, r.spireServed(), "operator")
}
