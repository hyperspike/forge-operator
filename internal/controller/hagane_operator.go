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

	operatorTokenMintedAt = "hyperspike.io/minted-at"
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
	sec := &corev1.Secret{}
	err := r.Get(ctx, client.ObjectKey{Name: haganeOperatorToken(h), Namespace: h.Namespace}, sec)
	if client.IgnoreNotFound(err) != nil {
		return 0, err
	}
	now := time.Now()
	var minted time.Time
	if err == nil && string(sec.Data[fieldEnterprise]) == slug && len(sec.Data[fieldToken]) > 0 {
		minted, _ = time.Parse(time.RFC3339, sec.Annotations[operatorTokenMintedAt])
	}
	if due := minted.Add(operatorTokenRotate); !minted.IsZero() && now.Before(due) {
		r.mark(h, conditionOperatorTokenReady, metav1.ConditionTrue, "Minted",
			"forge-operator's token for the enterprise "+slug+" is in "+haganeOperatorToken(h))
		return due.Sub(now), nil
	}
	// One Job a mint: named for the token it replaces.
	name := haganeOperatorToken(h) + "-" + shortHash([]byte(slug + "/" + sec.Annotations[operatorTokenMintedAt]))[:10]
	spec := haganeCommandJob(h, haganeImage(h), operatorTokenContainer,
		"operator-token", slug, "--out", "/dev/termination-log")
	spec.Template.Labels = haganeSelector(h, operatorTokenComponent)
	spec.Template.Spec.Containers[0].TerminationMessagePolicy = corev1.TerminationMessageFallbackToLogsOnError
	state, err := r.runJob(ctx, h, name, operatorTokenComponent, spec)
	if err != nil {
		return 0, err
	}
	switch state {
	case jobRunning:
		r.mark(h, conditionOperatorTokenReady, metav1.ConditionFalse, reasonProgressing, "minting forge-operator's token")
		return 0, nil
	case jobFailed:
		msg, err := r.terminationMessage(ctx, h, name, operatorTokenContainer)
		if err != nil {
			return 0, err
		}
		if msg == "" {
			msg = "the Job failed" + r.jobStuckDetail(ctx, h, name)
		}
		r.mark(h, conditionOperatorTokenReady, metav1.ConditionFalse, "Failed",
			"minting forge-operator's token: "+lastLine(msg)+"; delete the Job "+name+" to run it again")
		return 0, nil
	}
	tok, err := r.terminationMessage(ctx, h, name, operatorTokenContainer)
	if err != nil {
		return 0, err
	}
	if tok = strings.TrimSpace(tok); !strings.HasPrefix(tok, "hgbot_") {
		r.mark(h, conditionOperatorTokenReady, metav1.ConditionFalse, "Failed",
			"the Job "+name+" printed no token; delete it to run it again")
		return 0, nil
	}
	out := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: haganeOperatorToken(h), Namespace: h.Namespace}}
	if err := r.upsert(ctx, h, out, operatorTokenComponent, func() error {
		if out.Annotations == nil {
			out.Annotations = map[string]string{}
		}
		out.Annotations[operatorTokenMintedAt] = now.UTC().Format(time.RFC3339)
		out.Data = map[string][]byte{fieldToken: []byte(tok), fieldEnterprise: []byte(slug), fieldURL: []byte(haganeAPIURL(h))}
		return nil
	}); err != nil {
		return 0, err
	}
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: h.Namespace}}
	if err := client.IgnoreNotFound(r.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationBackground))); err != nil {
		return 0, err
	}
	r.mark(h, conditionOperatorTokenReady, metav1.ConditionTrue, "Minted",
		"forge-operator's token for the enterprise "+slug+" is in "+haganeOperatorToken(h))
	return operatorTokenRotate, nil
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
