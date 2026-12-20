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
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// A change to a Service reconciles the Forges whose spec.webhookHosts name
// it, and a change to the runner webhook's Service every Forge.
func TestWebhookServiceForges(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := hyperv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	forge := func(ns, name string, hosts ...string) *hyperv1.Forge {
		return &hyperv1.Forge{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: hyperv1.ForgeSpec{WebhookHosts: hosts}}
	}
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithIndex(&hyperv1.Forge{}, webhookServicesField, webhookServices).
		WithObjects(
			forge("pivot", "gitea", "argocd-server.argocd.svc"),
			forge("other", "forgejo", "argocd-server.argocd.svc.cluster.local", "hooks.example.com"),
			forge("plain", "forge"),
		).Build()
	r := &ForgeReconciler{Client: c, WebhookAllowedHost: "hook.forge-operator.svc"}
	h := r.webhookServiceForges()

	enqueued := func(ns, name string) []string {
		q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
		defer q.ShutDown()
		svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}}
		h.Create(context.Background(), event.CreateEvent{Object: svc}, q)
		var got []string
		for q.Len() > 0 {
			req, _ := q.Get()
			got = append(got, req.String())
			q.Done(req)
		}
		slices.Sort(got)
		return got
	}
	const argo = "argocd"
	for svc, want := range map[[2]string][]string{
		{argo, "argocd-server"}:      {"other/forgejo", "pivot/gitea"},
		{"forge-operator", "hook"}:   {"other/forgejo", "pivot/gitea", "plain/forge"},
		{argo, "argocd-redis"}:       nil,
		{"default", "argocd-server"}: nil,
	} {
		if got := enqueued(svc[0], svc[1]); !slices.Equal(got, want) {
			t.Errorf("Service %s/%s enqueued %v, want %v", svc[0], svc[1], got, want)
		}
	}
}
