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
	"slices"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// Identity providers: each of spec.identityProviders is added once by a
// `hagane idp add` Job, and its client secret set by `hagane idp secret`
// whenever the Secret's value changes. status.identityProviders keeps the
// hashes of what was applied. Hagane's CLI can't change a provider once
// added, nor remove one, so a changed one is reported, not applied, and a
// removed one stays in Hagane.

const (
	conditionIdentityProvidersReady = "IdentityProvidersReady"
	idpComponent                    = "hagane-idp"
	idpContainer                    = "idp"
	idpSecretDir                    = "/etc/hagane/idp"
)

// idpAddHash is the hash of what idp add takes from p.
func idpAddHash(p hyperv1.HaganeIdentityProviderSpec) string {
	p.ClientSecret = nil
	b, _ := json.Marshal(p)
	return shortHash(b)
}

// idpAddArgs are idp add's arguments for p.
func idpAddArgs(p hyperv1.HaganeIdentityProviderSpec) []string {
	args := []string{"idp", "add", p.Slug, "--enterprise", p.Enterprise, "--client-id", p.ClientID}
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

// reconcileIdentityProviders applies spec.identityProviders.
func (r *HaganeReconciler) reconcileIdentityProviders(ctx context.Context, h *hyperv1.Hagane) error {
	want := h.Spec.IdentityProviders
	h.Status.IdentityProviders = slices.DeleteFunc(h.Status.IdentityProviders, func(s hyperv1.HaganeIdentityProviderStatus) bool {
		return !slices.ContainsFunc(want, func(p hyperv1.HaganeIdentityProviderSpec) bool { return p.Slug == s.Slug })
	})
	if len(want) == 0 {
		meta.RemoveStatusCondition(&h.Status.Conditions, conditionIdentityProvidersReady)
		return nil
	}
	var waiting, failed, changed []string
	for _, p := range want {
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
			waiting = append(waiting, p.Slug+" (its client secret's Secret)")
			continue
		}
		secretHash := ""
		if p.ClientSecret != nil {
			secretHash = shortHash([]byte(strings.TrimSpace(secret)))
		}
		addHash := idpAddHash(p)
		switch {
		case st.Added == "":
			name := h.Name + "-idp-add-" + shortHash([]byte(p.Slug + "|" + addHash + "|" + secretHash))[:10]
			done, msg, err := r.idpStep(ctx, h, name, haganeIdPJob(h, p, idpAddArgs(p)...))
			switch {
			case err != nil:
				return err
			case done:
				st.Added, st.Secret = addHash, secretHash
			case alreadyAdded(msg):
				// Added before, by someone or an earlier status: take it
				// as it is, and set its secret.
				st.Added = addHash
				if err := r.Delete(ctx, &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: h.Namespace}},
					client.PropagationPolicy(metav1.DeletePropagationBackground)); client.IgnoreNotFound(err) != nil {
					return err
				}
				r.Recorder.Eventf(h, nil, corev1.EventTypeNormal, "IdentityProviderExists", "IdP",
					"%s was already in Hagane; its settings are kept as they are there", p.Slug)
				waiting = append(waiting, p.Slug)
			case msg != "":
				failed = append(failed, p.Slug+": "+lastLine(msg))
			default:
				waiting = append(waiting, p.Slug)
			}
		case st.Added != addHash:
			changed = append(changed, p.Slug)
		case secretHash != "" && secretHash != st.Secret:
			name := h.Name + "-idp-secret-" + shortHash([]byte(p.Slug + "|" + secretHash))[:10]
			done, msg, err := r.idpStep(ctx, h, name, haganeIdPJob(h, p, "idp", "secret", p.Slug,
				"--client-secret-file", idpSecretDir+"/client-secret"))
			switch {
			case err != nil:
				return err
			case done:
				st.Secret = secretHash
			case msg != "":
				failed = append(failed, p.Slug+": "+lastLine(msg))
			default:
				waiting = append(waiting, p.Slug)
			}
		}
	}
	switch {
	case len(failed) > 0:
		r.mark(h, conditionIdentityProvidersReady, metav1.ConditionFalse, "Failed",
			strings.Join(failed, "; ")+"; delete the Job to run it again")
	case len(changed) > 0:
		r.mark(h, conditionIdentityProvidersReady, metav1.ConditionFalse, "ChangedInSpec", fmt.Sprintf(
			"%s changed in the spec, but Hagane's CLI can't change a provider once added: change it in the enterprise's settings",
			strings.Join(changed, ", ")))
	case len(waiting) > 0:
		r.wait(h, conditionIdentityProvidersReady, reasonProgressing, "applying "+strings.Join(waiting, ", "))
	default:
		r.mark(h, conditionIdentityProvidersReady, metav1.ConditionTrue, reasonSynced,
			fmt.Sprintf("%d identity providers applied", len(want)))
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
