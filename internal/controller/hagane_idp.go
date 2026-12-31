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
	"slices"
	"strconv"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// Identity providers: spec.enterprise is made first, by a `hagane
// enterprise create` Job, which changes nothing for one that exists. Each of
// spec.identityProviders is then added once by `hagane idp add`, its client
// id, name and auto-provisioning kept by `hagane idp set`, and its client
// secret set by `hagane idp secret` whenever the Secret's value changes.
// One that leaves the spec is disabled with `idp set --disabled=true`, and
// enabled again if it comes back. status.identityProviders keeps the hashes
// of what was applied. Hagane keeps a provider's issuer, Entra tenant and
// subject claim, so a change to those is reported, not applied.

const (
	conditionIdentityProvidersReady = "IdentityProvidersReady"
	idpComponent                    = "hagane-idp"
	idpContainer                    = "idp"
	idpSecretDir                    = "/etc/hagane/idp" // #nosec G101 -- a path, not a credential
)

// idpAddHash is the hash of what Hagane keeps from idp add: the issuer,
// Entra tenant and subject claim.
func idpAddHash(p hyperv1.HaganeIdentityProviderSpec) string {
	return shortHash([]byte(p.Issuer + "|" + p.EntraTenant + "|" + p.SubjectClaim))
}

// idpSettingsHash is the hash of what idp set changes.
func idpSettingsHash(p hyperv1.HaganeIdentityProviderSpec) string {
	return shortHash([]byte(p.ClientID + "|" + idpName(p) + "|" + strconv.FormatBool(p.AutoProvision)))
}

// idpName is the sign-in button's words: idp add's default is the slug.
func idpName(p hyperv1.HaganeIdentityProviderSpec) string {
	if p.Name != "" {
		return p.Name
	}
	return p.Slug
}

// idpSetArgs are idp set's arguments: every setting the spec gives, and
// enabled.
func idpSetArgs(p hyperv1.HaganeIdentityProviderSpec) []string {
	return []string{"idp", "set", p.Slug, "--client-id", p.ClientID, "--name", idpName(p),
		"--auto-provision=" + strconv.FormatBool(p.AutoProvision), "--disabled=false"}
}

// idpAddArgs are idp add's arguments for p.
func idpAddArgs(enterprise string, p hyperv1.HaganeIdentityProviderSpec) []string {
	args := []string{"idp", "add", p.Slug, "--enterprise", enterprise, "--client-id", p.ClientID}
	if p.EntraTenant != "" {
		args = append(args, "--entra-tenant", p.EntraTenant)
	} else {
		args = append(args, "--issuer", p.Issuer)
	}
	if p.SubjectClaim != "" {
		args = append(args, "--subject-claim", p.SubjectClaim)
	}
	if p.Name != "" {
		args = append(args, "--name", p.Name)
	}
	if p.AutoProvision {
		args = append(args, "--auto-provision")
	}
	if p.ClientSecret != nil {
		args = append(args, "--client-secret-file", idpSecretDir+"/client-secret")
	}
	return args
}

// haganeIdPJob runs hagane with args, with p's client secret mounted, and
// its error as its termination message.
func haganeIdPJob(h *hyperv1.Hagane, p hyperv1.HaganeIdentityProviderSpec, args ...string) batchv1.JobSpec {
	spec := haganeCommandJob(h, haganeImage(h), idpContainer, args...)
	spec.Template.Labels = haganeSelector(h, idpComponent)
	c := &spec.Template.Spec.Containers[0]
	c.TerminationMessagePolicy = corev1.TerminationMessageFallbackToLogsOnError
	if ref := p.ClientSecret; ref != nil {
		c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: "idp-secret", MountPath: idpSecretDir, ReadOnly: true})
		spec.Template.Spec.Volumes = append(spec.Template.Spec.Volumes,
			secretKeyVolume("idp-secret", ref.Name, ref.Key, "client-secret"))
	}
	return spec
}

// idpJobMessage is the failed Job's termination message: its log's tail.
func (r *HaganeReconciler) idpJobMessage(ctx context.Context, h *hyperv1.Hagane, name string) (string, error) {
	pods := &corev1.PodList{}
	if err := r.List(ctx, pods, client.InNamespace(h.Namespace), client.MatchingLabels{batchv1.JobNameLabel: name}); err != nil {
		return "", err
	}
	for i := range pods.Items {
		for _, cs := range pods.Items[i].Status.ContainerStatuses {
			if cs.Name == idpContainer && cs.State.Terminated != nil {
				return strings.TrimSpace(cs.State.Terminated.Message), nil
			}
		}
	}
	return "", nil
}

// alreadyAdded says whether idp add failed only because the slug is taken
// (identity_providers' unique slug: SQLSTATE 23505).
func alreadyAdded(msg string) bool {
	return strings.Contains(msg, "23505") || strings.Contains(msg, "duplicate key")
}

// idpStep runs one Job of a provider. done is true once it has succeeded
// and is deleted; msg is why it failed.
func (r *HaganeReconciler) idpStep(ctx context.Context, h *hyperv1.Hagane, name string, spec batchv1.JobSpec) (done bool, msg string, err error) {
	state, err := r.runJob(ctx, h, name, idpComponent, spec)
	if err != nil || state == jobRunning {
		return false, "", err
	}
	if state == jobFailed {
		msg, err := r.idpJobMessage(ctx, h, name)
		if msg == "" {
			msg = "the Job " + name + " failed" + r.jobStuckDetail(ctx, h, name)
		}
		return false, msg, err
	}
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: h.Namespace}}
	return true, "", client.IgnoreNotFound(r.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationBackground)))
}

// reconcileEnterprise makes spec.enterprise once. It says whether it is
// there.
func (r *HaganeReconciler) reconcileEnterprise(ctx context.Context, h *hyperv1.Hagane) (bool, error) {
	slug := haganeEnterpriseSlug(h)
	if h.Status.Enterprise == slug {
		return true, nil
	}
	if h.Status.Enterprise != "" {
		// Made before, under another slug: spec.enterprise set later must
		// name it, since its orgs live there.
		r.mark(h, conditionIdentityProvidersReady, metav1.ConditionFalse, "EnterpriseChanged",
			"the install's enterprise is "+h.Status.Enterprise+"; spec.enterprise.slug must be "+h.Status.Enterprise)
		return false, nil
	}
	name := h.Name + "-enterprise-" + shortHash([]byte(slug))[:10]
	// spec.enterprise set while the default one's Job ran: that one goes.
	jobs := &batchv1.JobList{}
	if err := r.List(ctx, jobs, client.InNamespace(h.Namespace), client.MatchingLabels(haganeSelector(h, idpComponent))); err != nil {
		return false, err
	}
	for i := range jobs.Items {
		if j := &jobs.Items[i]; strings.HasPrefix(j.Name, h.Name+"-enterprise-") && j.Name != name {
			if err := client.IgnoreNotFound(r.Delete(ctx, j, client.PropagationPolicy(metav1.DeletePropagationBackground))); err != nil {
				return false, err
			}
		}
	}
	args := []string{"enterprise", "create", slug}
	if e := h.Spec.Enterprise; e != nil && e.Name != "" {
		args = append(args, "--name", e.Name)
	}
	done, msg, err := r.idpStep(ctx, h, name, haganeIdPJob(h, hyperv1.HaganeIdentityProviderSpec{}, args...))
	switch {
	case err != nil:
		return false, err
	case done:
		h.Status.Enterprise = slug
		return true, nil
	case msg != "":
		r.mark(h, conditionIdentityProvidersReady, metav1.ConditionFalse, "Failed",
			"making the enterprise "+slug+": "+lastLine(msg)+"; delete the Job "+name+" to run it again")
		return false, nil
	}
	r.wait(h, conditionIdentityProvidersReady, reasonProgressing, "making the enterprise "+slug)
	return false, nil
}

// idpOutcome gathers what each provider's step came to.
type idpOutcome struct{ waiting, failed, changed []string }

func (o *idpOutcome) step(slug string, done bool, msg string) bool {
	switch {
	case done:
		return true
	case msg != "":
		o.failed = append(o.failed, slug+": "+lastLine(msg))
	default:
		o.waiting = append(o.waiting, slug)
	}
	return false
}

// reconcileIdentityProviders applies spec.identityProviders.
func (r *HaganeReconciler) reconcileIdentityProviders(ctx context.Context, h *hyperv1.Hagane) error {
	want := h.Spec.IdentityProviders
	if len(want) == 0 && len(h.Status.IdentityProviders) == 0 {
		// An enterprise needs no providers.
		if ok, err := r.reconcileEnterprise(ctx, h); err != nil || !ok {
			return err
		}
		meta.RemoveStatusCondition(&h.Status.Conditions, conditionIdentityProvidersReady)
		return nil
	}
	if ok, err := r.reconcileEnterprise(ctx, h); err != nil || !ok {
		return err
	}
	enterprise := haganeEnterpriseSlug(h)
	var o idpOutcome
	for _, p := range want {
		if err := r.applyIdentityProvider(ctx, h, enterprise, p, &o); err != nil {
			return err
		}
	}
	// Those that left the spec are disabled, and kept as such.
	for i := range h.Status.IdentityProviders {
		st := &h.Status.IdentityProviders[i]
		if st.Disabled || st.Added == "" ||
			slices.ContainsFunc(want, func(p hyperv1.HaganeIdentityProviderSpec) bool { return p.Slug == st.Slug }) {
			continue
		}
		name := h.Name + "-idp-disable-" + shortHash([]byte(st.Slug))[:10]
		done, msg, err := r.idpStep(ctx, h, name, haganeIdPJob(h, hyperv1.HaganeIdentityProviderSpec{},
			"idp", "set", st.Slug, "--disabled=true"))
		if err != nil {
			return err
		}
		if o.step(st.Slug, done, msg) {
			st.Disabled = true
		}
	}
	// One never added that left the spec is forgotten.
	h.Status.IdentityProviders = slices.DeleteFunc(h.Status.IdentityProviders, func(s hyperv1.HaganeIdentityProviderStatus) bool {
		return s.Added == "" && !slices.ContainsFunc(want, func(p hyperv1.HaganeIdentityProviderSpec) bool { return p.Slug == s.Slug })
	})
	switch {
	case len(o.failed) > 0:
		r.mark(h, conditionIdentityProvidersReady, metav1.ConditionFalse, "Failed",
			strings.Join(o.failed, "; ")+"; delete the Job to run it again")
	case len(o.changed) > 0:
		r.mark(h, conditionIdentityProvidersReady, metav1.ConditionFalse, "ChangedInSpec", fmt.Sprintf(
			"%s changed its issuer, Entra tenant or subject claim, which Hagane keeps: add it again under a new slug",
			strings.Join(o.changed, ", ")))
	case len(o.waiting) > 0:
		r.wait(h, conditionIdentityProvidersReady, reasonProgressing, "applying "+strings.Join(o.waiting, ", "))
	default:
		r.mark(h, conditionIdentityProvidersReady, metav1.ConditionTrue, reasonSynced,
			fmt.Sprintf("%d identity providers applied in the enterprise %s", len(want), enterprise))
	}
	return nil
}

// applyIdentityProvider takes one provider of the spec a step towards it.
func (r *HaganeReconciler) applyIdentityProvider(ctx context.Context, h *hyperv1.Hagane, enterprise string,
	p hyperv1.HaganeIdentityProviderSpec, o *idpOutcome) error {
	i := slices.IndexFunc(h.Status.IdentityProviders, func(s hyperv1.HaganeIdentityProviderStatus) bool { return s.Slug == p.Slug })
	if i < 0 {
		h.Status.IdentityProviders = append(h.Status.IdentityProviders, hyperv1.HaganeIdentityProviderStatus{Slug: p.Slug})
		i = len(h.Status.IdentityProviders) - 1
	}
	st := &h.Status.IdentityProviders[i]
	secret, ok, err := r.secretKey(ctx, h, p.ClientSecret)
	if err != nil {
		return err
	}
	if !ok {
		o.waiting = append(o.waiting, p.Slug+" (its client secret's Secret)")
		return nil
	}
	secretHash := ""
	if p.ClientSecret != nil {
		secretHash = shortHash([]byte(strings.TrimSpace(secret)))
	}
	addHash, settings := idpAddHash(p), idpSettingsHash(p)
	switch {
	case st.Added == "":
		name := h.Name + "-idp-add-" + shortHash([]byte(p.Slug + "|" + addHash + "|" + settings + "|" + secretHash))[:10]
		done, msg, err := r.idpStep(ctx, h, name, haganeIdPJob(h, p, idpAddArgs(enterprise, p)...))
		switch {
		case err != nil:
			return err
		case alreadyAdded(msg):
			// Added before, by someone or an earlier status: take it,
			// and have idp set and idp secret make it the spec's.
			st.Added, st.Settings, st.Secret = addHash, "", ""
			if err := r.Delete(ctx, &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: h.Namespace}},
				client.PropagationPolicy(metav1.DeletePropagationBackground)); client.IgnoreNotFound(err) != nil {
				return err
			}
			r.Recorder.Eventf(h, nil, corev1.EventTypeNormal, "IdentityProviderExists", "IdP",
				"%s was already in Hagane; its settings and secret are set from the spec", p.Slug)
			o.waiting = append(o.waiting, p.Slug)
		case o.step(p.Slug, done, msg):
			st.Added, st.Settings, st.Secret, st.Disabled = addHash, settings, secretHash, false
		}
	case st.Added != addHash:
		o.changed = append(o.changed, p.Slug)
	case st.Settings != settings || st.Disabled:
		name := h.Name + "-idp-set-" + shortHash([]byte(p.Slug + "|" + settings))[:10]
		done, msg, err := r.idpStep(ctx, h, name, haganeIdPJob(h, p, idpSetArgs(p)...))
		if err != nil {
			return err
		}
		if o.step(p.Slug, done, msg) {
			st.Settings, st.Disabled = settings, false
		}
	case secretHash != "" && secretHash != st.Secret:
		name := h.Name + "-idp-secret-" + shortHash([]byte(p.Slug + "|" + secretHash))[:10]
		done, msg, err := r.idpStep(ctx, h, name, haganeIdPJob(h, p, "idp", "secret", p.Slug,
			"--client-secret-file", idpSecretDir+"/client-secret"))
		if err != nil {
			return err
		}
		if o.step(p.Slug, done, msg) {
			st.Secret = secretHash
		}
	}
	return nil
}

// lastLine is msg's last line.
func lastLine(msg string) string {
	msg = strings.TrimSpace(msg)
	if i := strings.LastIndexByte(msg, '\n'); i >= 0 {
		return msg[i+1:]
	}
	return msg
}
