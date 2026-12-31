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
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// The operator's own credential on a Hagane (docs/design/hagane-resources.md):
// the enterprise bot forge-operator, an owner of the enterprise, whose token
// `hagane operator-token` mints. Users, Orgs, Repos and MigrateRepos on the
// Hagane call its API with it.

const (
	conditionOperatorTokenReady = "OperatorTokenReady"
	operatorTokenContainer      = "operator-token"
	operatorTokenComponent      = "hagane-operator-token"

	// A token lives 30 days; the operator mints the next at 20, and the
	// last one keeps working an hour after.
	operatorTokenRotate = 20 * 24 * time.Hour

	operatorTokenMintedAt = "hyperspike.io/minted-at" // #nosec G101 -- an annotation name, not a credential
	fieldEnterprise       = "enterprise"
	fieldURL              = "url"
)

func haganeOperatorToken(h *hyperv1.Hagane) string { return h.Name + "-operator-token" }

// haganeEnterpriseSlug is the enterprise the install has: spec.enterprise's,
// or, unset, one with the Hagane's name as its slug (at most 40 characters,
// as Hagane's slugs are).
func haganeEnterpriseSlug(h *hyperv1.Hagane) string {
	if e := h.Spec.Enterprise; e != nil {
		return e.Slug
	}
	s := strings.ToLower(h.Name)
	if len(s) > 40 {
		s = s[:40]
	}
	return strings.TrimRight(s, "-.")
}

// haganeAPIURL is the API's root inside the cluster: Hagane's Service, in
// plain HTTP, as gitdb and the runners reach it.
func haganeAPIURL(h *hyperv1.Hagane) string {
	return "http://" + h.Name + "." + h.Namespace + ".svc/api/v1"
}

// reconcileOperatorToken keeps the token in <name>-operator-token, minting
// one when there is none for the enterprise, or it is due. It returns when
// to look again.
func (r *HaganeReconciler) reconcileOperatorToken(ctx context.Context, h *hyperv1.Hagane) (time.Duration, error) {
	slug := h.Status.Enterprise
	if slug == "" {
		r.mark(h, conditionOperatorTokenReady, metav1.ConditionFalse, reasonProgressing, "waiting for the enterprise")
		return 0, nil
	}
	if sp := h.Status.Spiffe; sp != nil && sp.Credential == hyperv1.HaganeCredentialSPIFFE {
		// Its SVID, in place of a token (reconcileSpiffe).
		return 0, nil
	}
	if h.Spec.Spiffe != nil && r.APIReader != nil {
		// Deleting the token Secret on the move to SPIFFE wakes this
		// reconciler before the cache has the status that says so: a token
		// minted then would be held by nobody.
		fresh := &hyperv1.Hagane{}
		if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(h), fresh); err != nil {
			return 0, client.IgnoreNotFound(err)
		}
		if sp := fresh.Status.Spiffe; sp != nil && sp.Credential == hyperv1.HaganeCredentialSPIFFE {
			h.Status.Spiffe = sp.DeepCopy()
			return 0, nil
		}
	}
	return r.reconcileMintedToken(ctx, h, mintedToken{
		condition: conditionOperatorTokenReady, secret: haganeOperatorToken(h),
		component: operatorTokenComponent, container: operatorTokenContainer,
		keyField: fieldEnterprise, key: slug, prefix: "hgbot_", rotate: operatorTokenRotate,
		url: haganeAPIURL(h), args: []string{"operator-token", slug, "--out", "/dev/termination-log"},
		what: "forge-operator's token for the enterprise " + slug,
	})
}

// mintedToken is a token a Job of the Hagane's image mints and leaves as
// its termination message, kept in a Secret with the key it is for and
// the URL to use it at.
type mintedToken struct {
	condition, secret, component, container string
	// keyField holds key, what the token is for: a new key mints anew.
	keyField, key string
	prefix        string
	// rotate is how long a token is kept before the next is minted; 0 is
	// for good.
	rotate time.Duration
	url    string
	args   []string
	what   string
}

// reconcileMintedToken keeps m's Secret, running m's Job when there is no
// token for m.key or it is due. It returns when to look again.
func (r *HaganeReconciler) reconcileMintedToken(ctx context.Context, h *hyperv1.Hagane, m mintedToken) (time.Duration, error) {
	sec := &corev1.Secret{}
	err := r.Get(ctx, client.ObjectKey{Name: m.secret, Namespace: h.Namespace}, sec)
	if client.IgnoreNotFound(err) != nil {
		return 0, err
	}
	now := time.Now()
	held := err == nil && string(sec.Data[m.keyField]) == m.key && len(sec.Data[fieldToken]) > 0
	var minted time.Time
	if held {
		minted, _ = time.Parse(time.RFC3339, sec.Annotations[operatorTokenMintedAt])
	}
	ready := m.what + " is in " + m.secret
	if held && m.rotate == 0 && string(sec.Data[fieldURL]) == m.url {
		r.mark(h, m.condition, metav1.ConditionTrue, "Minted", ready)
		return 0, nil
	}
	if due := minted.Add(m.rotate); m.rotate > 0 && !minted.IsZero() && now.Before(due) {
		r.mark(h, m.condition, metav1.ConditionTrue, "Minted", ready)
		return due.Sub(now), nil
	}
	if held && m.rotate == 0 {
		// Only the URL moved: no new token is needed.
		sec.Data[fieldURL] = []byte(m.url)
		if err := r.Update(ctx, sec); err != nil {
			return 0, err
		}
		r.mark(h, m.condition, metav1.ConditionTrue, "Minted", ready)
		return 0, nil
	}
	// One Job a mint: named for the token it replaces.
	name := m.secret + "-" + shortHash([]byte(m.key + "/" + sec.Annotations[operatorTokenMintedAt]))[:10]
	spec := haganeCommandJob(h, haganeImage(h), m.container, m.args...)
	spec.Template.Labels = haganeSelector(h, m.component)
	spec.Template.Spec.Containers[0].TerminationMessagePolicy = corev1.TerminationMessageFallbackToLogsOnError
	state, err := r.runJob(ctx, h, name, m.component, spec)
	if err != nil {
		return 0, err
	}
	switch state {
	case jobRunning:
		r.mark(h, m.condition, metav1.ConditionFalse, reasonProgressing, "minting "+m.what)
		return 0, nil
	case jobFailed:
		msg, err := r.terminationMessage(ctx, h, name, m.container)
		if err != nil {
			return 0, err
		}
		if msg == "" {
			msg = "the Job failed" + r.jobStuckDetail(ctx, h, name)
		}
		r.mark(h, m.condition, metav1.ConditionFalse, "Failed",
			"minting "+m.what+": "+lastLine(msg)+"; delete the Job "+name+" to run it again")
		return 0, nil
	}
	tok, err := r.terminationMessage(ctx, h, name, m.container)
	if err != nil {
		return 0, err
	}
	if tok = strings.TrimSpace(tok); !strings.HasPrefix(tok, m.prefix) {
		r.mark(h, m.condition, metav1.ConditionFalse, "Failed",
			"the Job "+name+" printed no token; delete it to run it again")
		return 0, nil
	}
	out := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: m.secret, Namespace: h.Namespace}}
	if err := r.upsert(ctx, h, out, m.component, func() error {
		if out.Annotations == nil {
			out.Annotations = map[string]string{}
		}
		out.Annotations[operatorTokenMintedAt] = now.UTC().Format(time.RFC3339)
		out.Data = map[string][]byte{fieldToken: []byte(tok), m.keyField: []byte(m.key), fieldURL: []byte(m.url)}
		return nil
	}); err != nil {
		return 0, err
	}
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: h.Namespace}}
	if err := client.IgnoreNotFound(r.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationBackground))); err != nil {
		return 0, err
	}
	r.mark(h, m.condition, metav1.ConditionTrue, "Minted", ready)
	return m.rotate, nil
}

// terminationMessage is what a Job's container left as its termination
// message: on success what it wrote to /dev/termination-log, on failure its
// log's tail.
func (r *HaganeReconciler) terminationMessage(ctx context.Context, h *hyperv1.Hagane, job, container string) (string, error) {
	pods := &corev1.PodList{}
	if err := r.List(ctx, pods, client.InNamespace(h.Namespace), client.MatchingLabels{batchv1.JobNameLabel: job}); err != nil {
		return "", err
	}
	for i := range pods.Items {
		for _, cs := range pods.Items[i].Status.ContainerStatuses {
			if cs.Name == container && cs.State.Terminated != nil {
				return cs.State.Terminated.Message, nil
			}
		}
	}
	return "", nil
}
