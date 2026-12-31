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
	"net/http/httptest"

	"github.com/google/uuid"
	hapi "github.com/hyperspike/hagane/client"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
	"hyperspike.io/forge-operator/internal/svid"
)

var _ = Describe("SPIFFE on a Hagane", func() {
	ctx := context.Background()
	const td = "prod.example.com"
	var (
		c   client.Client
		api *fakeHaganeAPI
		h   *hyperv1.Hagane
		r   *HaganeReconciler
	)

	BeforeEach(func() {
		api = newFakeHaganeAPI("hgbot_test")
		api.bots[haganeOperatorBot] = &hapi.Bot{Login: haganeOperatorBot}
		api.botTokens[haganeOperatorBot] = []hapi.WorkloadToken{{Name: "operator"}}
		api.svidAudience = "https://" + anubisTestHost
		srv := httptest.NewServer(api)
		DeferCleanup(srv.Close)
		base := haganeAPIBase
		haganeAPIBase = func(*hyperv1.Hagane, *corev1.Secret) string { return srv.URL + "/api/v1" }
		DeferCleanup(func() { haganeAPIBase = base })
		prev := operatorSVIDs
		operatorSVIDs = fakeSVIDs{}
		DeferCleanup(func() { operatorSVIDs = prev })

		h = haganeSample("hg")
		h.Spec.Spiffe = &hyperv1.HaganeSpiffeSpec{TrustDomain: td,
			SpireControllerManager: &hyperv1.HaganeSpireControllerManager{ClassName: "spire-system-spire"},
			Bundle:                 hyperv1.HaganeSpiffeBundle{Endpoint: "https://spire-oidc.spire-server.svc/keys"}}
		h.Status.Enterprise = "hg"
		token := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: haganeOperatorToken(h), Namespace: DEFAULT},
			Data:       map[string][]byte{fieldToken: []byte("hgbot_test\n"), fieldEnterprise: []byte("hg")},
		}
		c = fake.NewClientBuilder().WithScheme(haganeScheme()).WithObjects(h, token).Build()
		served := true
		r = &HaganeReconciler{Client: c, Scheme: c.Scheme(), Recorder: events.NewFakeRecorder(100), SpireServed: &served}
	})

	cond := func(name string) *metav1.Condition { return apimeta.FindStatusCondition(h.Status.Conditions, name) }
	operatorEntry := func() *unstructured.Unstructured {
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(clusterSPIFFEIDGVK)
		obj.SetName(clusterSPIFFEIDName(h, "operator"))
		if err := c.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
			return nil
		}
		return obj
	}

	It("trusts the domain, binds its bot, and drops its token once its SVID works", func() {
		_, err := r.reconcileSpiffe(ctx, h)
		Expect(err).NotTo(HaveOccurred())

		By("the trust domain, with the sandboxes unbindable")
		d := api.trustDomains[td]
		Expect(d).NotTo(BeNil())
		Expect(d["bundle_endpoint"]).To(Equal("https://spire-oidc.spire-server.svc/keys"))
		Expect(d["unbindable_prefixes"]).To(ConsistOf("spiffe://" + td + "/forge-operator/sandbox/"))

		By("its ClusterSPIFFEID, for the operator's own pod")
		e := operatorEntry()
		Expect(e).NotTo(BeNil())
		id := "spiffe://" + td + "/forge-operator/hagane/" + DEFAULT + "/hg"
		Expect(e.Object["spec"]).To(HaveKeyWithValue("spiffeIDTemplate", id))
		Expect(e.Object["spec"]).To(HaveKeyWithValue("className", "spire-system-spire"))
		Expect(e.Object["spec"]).To(HaveKeyWithValue("workloadSelectorTemplates",
			ConsistOf("k8s:ns:forge-operator-system", "k8s:sa:forge-operator-controller-manager")))

		By("the bot bound, the token revoked, its Secret gone")
		Expect(*api.bots[haganeOperatorBot].SpiffeId).To(Equal(id))
		Expect(api.botTokens[haganeOperatorBot][0].Revoked).To(BeTrue())
		err = c.Get(ctx, client.ObjectKey{Name: haganeOperatorToken(h), Namespace: DEFAULT}, &corev1.Secret{})
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
		Expect(h.Status.Spiffe.Credential).To(Equal(hyperv1.HaganeCredentialSPIFFE))
		Expect(cond(conditionSpiffeReady).Status).To(Equal(metav1.ConditionTrue))

		By("Users, Orgs and Repos then reach Hagane with the SVID")
		Expect(c.Update(ctx, h)).To(Succeed())
		conn, _, _, err := haganeFor(ctx, c, hyperv1.InstanceType{Kind: instanceKindHagane, Name: "hg"}, DEFAULT)
		Expect(err).NotTo(HaveOccurred())
		Expect(conn).NotTo(BeNil())
		g, err := conn.api.GetEnterpriseBotWithResponse(ctx, "hg", haganeOperatorBot)
		Expect(err).NotTo(HaveOccurred())
		Expect(g.StatusCode()).To(Equal(200))

		By("no token is minted while the SVID works")
		wake, err := r.reconcileOperatorToken(ctx, h)
		Expect(err).NotTo(HaveOccurred())
		Expect(wake).To(BeZero())
	})

	It("mints no token on a stale status, and collects one minted across the move", func() {
		_, err := r.reconcileSpiffe(ctx, h)
		Expect(err).NotTo(HaveOccurred())
		Expect(c.Update(ctx, h)).To(Succeed())

		By("a reconcile woken by the Secret's deletion, with the cache's older status")
		r.APIReader = c
		stale := h.DeepCopy()
		stale.Status.Spiffe.Credential = hyperv1.HaganeCredentialToken
		_, err = r.reconcileOperatorToken(ctx, stale)
		Expect(err).NotTo(HaveOccurred())
		Expect(stale.Status.Spiffe.Credential).To(Equal(hyperv1.HaganeCredentialSPIFFE))
		jobs := &batchv1.JobList{}
		Expect(c.List(ctx, jobs, client.InNamespace(DEFAULT))).To(Succeed())
		Expect(jobs.Items).To(BeEmpty())

		By("a mint Job that finished after the move, and its live token")
		job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: haganeOperatorToken(h) + "-late", Namespace: DEFAULT,
			Labels: haganeSelector(h, operatorTokenComponent)}}
		Expect(c.Create(ctx, job)).To(Succeed())
		api.botTokens[haganeOperatorBot] = append(api.botTokens[haganeOperatorBot], hapi.WorkloadToken{Id: uuid.New(), Name: "late"})
		_, err = r.reconcileSpiffe(ctx, h)
		Expect(err).NotTo(HaveOccurred())
		Expect(c.List(ctx, jobs, client.InNamespace(DEFAULT))).To(Succeed())
		Expect(jobs.Items).To(BeEmpty())
		for _, t := range api.botTokens[haganeOperatorBot] {
			Expect(t.Revoked).To(BeTrue(), "token %s", t.Name)
		}
	})

	It("falls back to a token when the SVID stops working", func() {
		_, err := r.reconcileSpiffe(ctx, h)
		Expect(err).NotTo(HaveOccurred())
		Expect(h.Status.Spiffe.Credential).To(Equal(hyperv1.HaganeCredentialSPIFFE))
		api.svidRefused = true
		_, err = r.reconcileSpiffe(ctx, h)
		Expect(err).NotTo(HaveOccurred())
		Expect(h.Status.Spiffe.Credential).To(Equal(hyperv1.HaganeCredentialToken))
		Expect(cond(conditionSpiffeReady).Reason).To(Equal(reasonSVIDRefused))
		Expect(cond(conditionOperatorTokenReady).Reason).To(Equal("FellBackToToken"))
	})

	It("mirrors a ConfigMap's bundle, uploading each new version", func() {
		h.Spec.Spiffe.Bundle = hyperv1.HaganeSpiffeBundle{ConfigMapRef: &hyperv1.HaganeConfigMapKeyRef{Name: "spire-bundle", Namespace: "spire"}}
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "spire-bundle", Namespace: "spire"},
			Data: map[string]string{"bundle.jwks": `{"keys":[{"kty":"EC","kid":"k1"}]}`}}
		Expect(c.Create(ctx, cm)).To(Succeed())
		_, err := r.reconcileSpiffe(ctx, h)
		Expect(err).NotTo(HaveOccurred())
		Expect(api.trustDomains[td]["bundle"]).To(HaveKey("keys"))
		Expect(api.trustDomains[td]).NotTo(HaveKey("bundle_endpoint"))
		first := h.Status.Spiffe.BundleHash

		api.resetCalls()
		_, err = r.reconcileSpiffe(ctx, h)
		Expect(err).NotTo(HaveOccurred())
		Expect(api.called()).NotTo(ContainElement(HavePrefix("PATCH /enterprises/hg/trust-domains")))

		cm.Data["bundle.jwks"] = `{"keys":[{"kty":"EC","kid":"k1"},{"kty":"EC","kid":"k2"}]}`
		Expect(c.Update(ctx, cm)).To(Succeed())
		_, err = r.reconcileSpiffe(ctx, h)
		Expect(err).NotTo(HaveOccurred())
		Expect(api.called()).To(ContainElement("PATCH /enterprises/hg/trust-domains/" + td))
		Expect(h.Status.Spiffe.BundleHash).NotTo(Equal(first))
	})

	It("waits for spire-controller-manager, and for a Workload API", func() {
		served := false
		r.SpireServed = &served
		_, err := r.reconcileSpiffe(ctx, h)
		Expect(err).NotTo(HaveOccurred())
		Expect(cond(conditionSpiffeReady).Reason).To(Equal(reasonControllerManagerAbsent))
		Expect(api.trustDomains).To(BeEmpty())

		operatorSVIDs = (*svid.Cached)(nil)
		_, err = r.reconcileSpiffe(ctx, h)
		Expect(err).NotTo(HaveOccurred())
		Expect(cond(conditionSpiffeReady).Reason).To(Equal(reasonNoWorkloadAPI))
	})

	It("registers nothing in external mode", func() {
		h.Spec.Spiffe.SpireControllerManager = nil
		h.Spec.Spiffe.External = &hyperv1.HaganeSpiffeExternal{}
		h.Spec.Spiffe.OperatorID = "spiffe://" + td + "/ops/forge-operator"
		_, err := r.reconcileSpiffe(ctx, h)
		Expect(err).NotTo(HaveOccurred())
		Expect(operatorEntry()).To(BeNil())
		Expect(*api.bots[haganeOperatorBot].SpiffeId).To(Equal("spiffe://" + td + "/ops/forge-operator"))
		Expect(h.Status.Spiffe.Credential).To(Equal(hyperv1.HaganeCredentialSPIFFE))
	})

	It("undoes it all when spec.spiffe goes, minting a token first", func() {
		_, err := r.reconcileSpiffe(ctx, h)
		Expect(err).NotTo(HaveOccurred())
		h.Spec.Spiffe = nil
		_, err = r.reconcileSpiffe(ctx, h)
		Expect(err).NotTo(HaveOccurred())
		Expect(h.Status.Spiffe.Credential).To(Equal(hyperv1.HaganeCredentialToken))
		Expect(api.trustDomains).To(HaveKey(td), "kept until the operator has a token")

		// As the operator-token Job would leave it.
		token := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: haganeOperatorToken(h), Namespace: DEFAULT},
			Data: map[string][]byte{fieldToken: []byte("hgbot_test"), fieldEnterprise: []byte("hg")}}
		Expect(c.Create(ctx, token)).To(Succeed())
		_, err = r.reconcileSpiffe(ctx, h)
		Expect(err).NotTo(HaveOccurred())
		Expect(api.trustDomains).NotTo(HaveKey(td))
		Expect(api.bots[haganeOperatorBot].SpiffeId).To(BeNil())
		Expect(operatorEntry()).To(BeNil())
		Expect(h.Status.Spiffe).To(BeNil())
		Expect(cond(conditionSpiffeReady)).To(BeNil())
	})
})
