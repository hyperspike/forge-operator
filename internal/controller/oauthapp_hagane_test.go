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
	"time"

	hapi "github.com/hyperspike/hagane/client"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

var _ = Describe("An OAuthApp on a Hagane", func() {
	ctx := context.Background()
	const (
		appName   = "argocd"
		issuer    = "https://" + anubisTestHost
		appsPath  = "/enterprises/hg/oauth-apps"
		callback  = "https://argocd.example.com/auth/callback"
		secretKey = appName + "-oauth-client"
	)
	var (
		c   client.Client
		api *fakeHaganeAPI
		h   *hyperv1.Hagane
	)
	onH := hyperv1.InstanceType{Kind: instanceKindHagane, Name: "hg"}

	BeforeEach(func() {
		api = newFakeHaganeAPI("hgbot_oauth")
		srv := httptest.NewServer(api)
		DeferCleanup(srv.Close)
		h = haganeSample("hg")
		token := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: haganeOperatorToken(h), Namespace: DEFAULT},
			Data: map[string][]byte{fieldToken: []byte("hgbot_oauth\n"), fieldEnterprise: []byte("hg"),
				fieldURL: []byte(srv.URL + "/api/v1")},
		}
		tls := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: haganePublicCert(h), Namespace: DEFAULT},
			Data:       map[string][]byte{caCertKey: []byte("the CA")},
		}
		c = fake.NewClientBuilder().WithScheme(haganeScheme()).WithObjects(h, token, tls).
			WithStatusSubresource(&hyperv1.OAuthApp{}).Build()
	})

	sample := func() *hyperv1.OAuthApp {
		return &hyperv1.OAuthApp{
			ObjectMeta: metav1.ObjectMeta{Name: appName, Namespace: DEFAULT},
			Spec: hyperv1.OAuthAppSpec{Instance: onH, RedirectURIs: []string{callback},
				SkipSecondaryAuthorization: true,
				SecretLabels:               map[string]string{"app.kubernetes.io/part-of": appName}},
		}
	}
	reconcile := func() (*hyperv1.OAuthApp, ctrl.Result) {
		r := &OAuthAppReconciler{Client: c, Scheme: c.Scheme(), Recorder: events.NewFakeRecorder(100)}
		res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: appName, Namespace: DEFAULT}})
		Expect(err).NotTo(HaveOccurred())
		app := &hyperv1.OAuthApp{}
		if err := c.Get(ctx, client.ObjectKey{Name: appName, Namespace: DEFAULT}, app); err != nil {
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
			return nil, res
		}
		return app, res
	}
	ready := func(app *hyperv1.OAuthApp) *metav1.Condition {
		return apimeta.FindStatusCondition(app.Status.Conditions, conditionReady)
	}
	secret := func() *corev1.Secret {
		s := &corev1.Secret{}
		Expect(c.Get(ctx, client.ObjectKey{Name: secretKey, Namespace: DEFAULT}, s)).To(Succeed())
		return s
	}

	It("makes a confidential enterprise app, with its credentials in the Secret, and then leaves it be", func() {
		Expect(c.Create(ctx, sample())).To(Succeed())
		app, _ := reconcile()
		cond := ready(app)
		Expect(cond.Status).To(Equal(metav1.ConditionTrue), cond.Message)
		Expect(app.Finalizers).To(ContainElement(oauthAppFinalizer))
		Expect(app.Status.ApplicationID).To(BeZero())
		Expect(app.Status.Issuer).To(Equal(issuer))
		Expect(app.Status.SecretName).To(Equal(secretKey))

		Expect(api.oauthApps).To(HaveLen(1))
		made := api.oauthApps[app.Status.ClientID]
		Expect(made).NotTo(BeNil())
		Expect(made.Name).To(Equal(appName))
		Expect(made.RedirectUris).To(ConsistOf(callback))
		Expect(made.Confidential).To(BeTrue())
		Expect(made.Trusted).To(BeTrue())

		s := secret()
		Expect(metav1.IsControlledBy(s, app)).To(BeTrue())
		Expect(s.Labels).To(HaveKeyWithValue("app.kubernetes.io/part-of", appName))
		Expect(s.Annotations).NotTo(HaveKey(oauthApplicationIDAnnotation))
		// No discovery document with the endpoints: they're the issuer's.
		Expect(s.Data).To(Equal(map[string][]byte{
			oauthKeyClientID:     []byte(made.ClientId),
			oauthKeyClientSecret: []byte(api.oauthSecrets[made.ClientId]),
			oauthKeyIssuer:       []byte(issuer),
			oauthKeyDiscovery:    []byte(issuer + "/.well-known/openid-configuration"),
			oauthKeyAuthorize:    []byte(issuer + "/login/oauth/authorize"),
			oauthKeyToken:        []byte(issuer + "/login/oauth/token"),
			oauthKeyUserinfo:     []byte(issuer + "/login/oauth/userinfo"),
			oauthKeyCA:           []byte("the CA"),
		}))

		By("changing nothing the second time")
		api.resetCalls()
		app, _ = reconcile()
		Expect(api.called()).To(BeEmpty())
		Expect(ready(app).Status).To(Equal(metav1.ConditionTrue))
	})

	It("makes a public app, whose Secret has no client secret, with the endpoints of the discovery document", func() {
		api.discovery = map[string]string{"issuer": issuer, "authorization_endpoint": issuer + "/authorize",
			"token_endpoint": issuer + "/token", "userinfo_endpoint": issuer + "/userinfo"}
		app := sample()
		app.Spec.Confidential = new(false)
		Expect(c.Create(ctx, app)).To(Succeed())
		app, _ = reconcile()
		Expect(ready(app).Status).To(Equal(metav1.ConditionTrue), ready(app).Message)
		Expect(api.oauthApps[app.Status.ClientID].Confidential).To(BeFalse())
		s := secret()
		Expect(s.Data).NotTo(HaveKey(oauthKeyClientSecret))
		Expect(s.Data).To(HaveKeyWithValue(oauthKeyClientID, []byte(app.Status.ClientID)))
		Expect(s.Data).To(HaveKeyWithValue(oauthKeyAuthorize, []byte(issuer+"/authorize")))
		Expect(s.Data).To(HaveKeyWithValue(oauthKeyToken, []byte(issuer+"/token")))
		Expect(s.Data).To(HaveKeyWithValue(oauthKeyUserinfo, []byte(issuer+"/userinfo")))

		By("never regenerating a secret it doesn't have")
		api.resetCalls()
		Expect(c.Delete(ctx, s)).To(Succeed())
		app, _ = reconcile()
		Expect(api.called()).To(BeEmpty())
		Expect(secret().Data).To(HaveKeyWithValue(oauthKeyClientID, []byte(app.Status.ClientID)))
	})

	It("corrects drift with an update, keeping the secret", func() {
		Expect(c.Create(ctx, sample())).To(Succeed())
		app, _ := reconcile()
		id := app.Status.ClientID
		before := secret().Data[oauthKeyClientSecret]

		By("someone changing the app in Hagane")
		api.oauthApps[id].Trusted = false
		api.oauthApps[id].RedirectUris = []string{"https://evil.example.com/cb"}
		api.resetCalls()
		app, _ = reconcile()
		Expect(api.called()).To(Equal([]string{"PATCH " + appsPath + "/" + id}))
		Expect(api.oauthApps[id].Trusted).To(BeTrue())
		Expect(api.oauthApps[id].RedirectUris).To(ConsistOf(callback))

		By("the spec changing")
		app.Spec.Name = "Argo CD"
		app.Spec.RedirectURIs = append(app.Spec.RedirectURIs, "http://localhost:8085/auth/callback")
		Expect(c.Update(ctx, app)).To(Succeed())
		api.resetCalls()
		app, _ = reconcile()
		Expect(api.called()).To(Equal([]string{"PATCH " + appsPath + "/" + id}))
		Expect(api.oauthApps[id].Name).To(Equal("Argo CD"))
		Expect(api.oauthApps[id].RedirectUris).To(HaveLen(2))
		Expect(app.Status.ClientID).To(Equal(id))
		Expect(secret().Data[oauthKeyClientSecret]).To(Equal(before))
	})

	It("regenerates the secret when the Secret is deleted or loses it", func() {
		Expect(c.Create(ctx, sample())).To(Succeed())
		app, _ := reconcile()
		id := app.Status.ClientID
		first := api.oauthSecrets[id]

		Expect(c.Delete(ctx, secret())).To(Succeed())
		api.resetCalls()
		app, _ = reconcile()
		Expect(api.called()).To(Equal([]string{"POST " + appsPath + "/" + id + "/secret"}))
		Expect(app.Status.ClientID).To(Equal(id))
		Expect(api.oauthSecrets[id]).NotTo(Equal(first))
		s := secret()
		Expect(s.Data).To(HaveKeyWithValue(oauthKeyClientSecret, []byte(api.oauthSecrets[id])))
		Expect(s.Labels).To(HaveKeyWithValue("app.kubernetes.io/part-of", appName))

		By("the Secret losing its client secret")
		delete(s.Data, oauthKeyClientSecret)
		Expect(c.Update(ctx, s)).To(Succeed())
		api.resetCalls()
		reconcile()
		Expect(api.called()).To(Equal([]string{"POST " + appsPath + "/" + id + "/secret"}))
		Expect(secret().Data).To(HaveKeyWithValue(oauthKeyClientSecret, []byte(api.oauthSecrets[id])))
	})

	It("adopts the enterprise's app of its name, with a new secret", func() {
		now := time.Now()
		leaked := &hapi.OAuthApp{ClientId: "0b6d5c3e-9a40-4f0e-8a51-3f4b1f0c2d7e", Name: appName,
			RedirectUris: []string{callback}, Confidential: true, Trusted: true, CreatedAt: now, UpdatedAt: now}
		api.oauthApps[leaked.ClientId] = leaked
		api.oauthSecrets[leaked.ClientId] = "lost"
		other := &hapi.OAuthApp{ClientId: "1c7e6d4f-0b51-4a1f-9b62-4a5c2a1d3e8f", Name: appName, Org: new(testOrgName),
			RedirectUris: []string{callback}, Confidential: true, CreatedAt: now, UpdatedAt: now}
		api.oauthApps[other.ClientId] = other

		Expect(c.Create(ctx, sample())).To(Succeed())
		app, _ := reconcile()
		Expect(ready(app).Status).To(Equal(metav1.ConditionTrue), ready(app).Message)
		Expect(app.Status.ClientID).To(Equal(leaked.ClientId))
		Expect(api.called()).To(Equal([]string{"POST " + appsPath + "/" + leaked.ClientId + "/secret"}))
		Expect(api.oauthApps).To(HaveLen(2))
		Expect(api.oauthSecrets[leaked.ClientId]).NotTo(Equal("lost"))
		Expect(secret().Data).To(HaveKeyWithValue(oauthKeyClientSecret, []byte(api.oauthSecrets[leaked.ClientId])))
	})

	It("refuses to pick between the enterprise's apps of its name", func() {
		now := time.Now()
		for _, id := range []string{"0b6d5c3e-9a40-4f0e-8a51-3f4b1f0c2d7e", "1c7e6d4f-0b51-4a1f-9b62-4a5c2a1d3e8f"} {
			api.oauthApps[id] = &hapi.OAuthApp{ClientId: id, Name: appName, RedirectUris: []string{callback},
				Confidential: true, CreatedAt: now, UpdatedAt: now}
		}
		Expect(c.Create(ctx, sample())).To(Succeed())
		r := &OAuthAppReconciler{Client: c, Scheme: c.Scheme()}
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: appName, Namespace: DEFAULT}})
		Expect(err).To(MatchError(ContainSubstring("2 OAuth apps named")))
		app := &hyperv1.OAuthApp{}
		Expect(c.Get(ctx, client.ObjectKey{Name: appName, Namespace: DEFAULT}, app)).To(Succeed())
		Expect(ready(app).Reason).To(Equal(reasonSyncFailed))
		Expect(api.called()).To(BeEmpty())
	})

	It("makes the app again when confidential changes", func() {
		Expect(c.Create(ctx, sample())).To(Succeed())
		app, _ := reconcile()
		old := app.Status.ClientID

		app.Spec.Confidential = new(false)
		Expect(c.Update(ctx, app)).To(Succeed())
		api.resetCalls()
		app, _ = reconcile()
		Expect(ready(app).Status).To(Equal(metav1.ConditionTrue), ready(app).Message)
		Expect(api.called()).To(Equal([]string{"DELETE " + appsPath + "/" + old, "POST " + appsPath}))
		Expect(app.Status.ClientID).NotTo(Equal(old))
		Expect(api.oauthApps).To(HaveLen(1))
		Expect(api.oauthApps[app.Status.ClientID].Confidential).To(BeFalse())
		s := secret()
		Expect(s.Data).To(HaveKeyWithValue(oauthKeyClientID, []byte(app.Status.ClientID)))
		Expect(s.Data).NotTo(HaveKey(oauthKeyClientSecret))
	})

	It("makes the app again when it is deleted in Hagane", func() {
		Expect(c.Create(ctx, sample())).To(Succeed())
		app, _ := reconcile()
		old := app.Status.ClientID
		delete(api.oauthApps, old)
		app, _ = reconcile()
		Expect(app.Status.ClientID).NotTo(Equal(old))
		Expect(api.oauthApps).To(HaveKey(app.Status.ClientID))
		Expect(secret().Data).To(HaveKeyWithValue(oauthKeyClientSecret, []byte(api.oauthSecrets[app.Status.ClientID])))
	})

	It("deletes the app with the OAuthApp", func() {
		Expect(c.Create(ctx, sample())).To(Succeed())
		app, _ := reconcile()
		id := app.Status.ClientID
		Expect(c.Delete(ctx, app)).To(Succeed())
		api.resetCalls()
		app, _ = reconcile()
		Expect(app).To(BeNil())
		Expect(api.called()).To(Equal([]string{"DELETE " + appsPath + "/" + id}))
		Expect(api.oauthApps).To(BeEmpty())
	})

	It("waits for the Hagane, and lets go of an OAuthApp whose Hagane is gone", func() {
		Expect(c.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: haganeOperatorToken(h), Namespace: DEFAULT}})).To(Succeed())
		Expect(c.Create(ctx, sample())).To(Succeed())
		app, res := reconcile()
		Expect(ready(app).Reason).To(Equal(reasonHaganeNotReady))
		Expect(res).To(Equal(ctrl.Result{}), "the Hagane is watched")
		Expect(api.called()).To(BeEmpty())
		Expect(api.oauthApps).To(BeEmpty())

		Expect(c.Delete(ctx, h)).To(Succeed())
		app, _ = reconcile()
		Expect(ready(app).Reason).To(Equal(reasonHaganeNotFound))

		app.Status.ClientID = "0b6d5c3e-9a40-4f0e-8a51-3f4b1f0c2d7e"
		Expect(c.Status().Update(ctx, app)).To(Succeed())
		Expect(c.Delete(ctx, app)).To(Succeed())
		app, _ = reconcile()
		Expect(app).To(BeNil())
	})

	It("holds an OAuthApp with an app while its Hagane isn't ready", func() {
		Expect(c.Create(ctx, sample())).To(Succeed())
		app, _ := reconcile()
		Expect(c.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: haganeOperatorToken(h), Namespace: DEFAULT}})).To(Succeed())
		Expect(c.Delete(ctx, app)).To(Succeed())
		app, _ = reconcile()
		Expect(app).NotTo(BeNil())
		Expect(ready(app).Reason).To(Equal(reasonHaganeNotReady))
		Expect(app.Finalizers).To(ContainElement(oauthAppFinalizer))
	})

	It("requeues the OAuthApps on a Hagane when its operator's credential becomes ready", func() {
		old := h.DeepCopy()
		apimeta.SetStatusCondition(&h.Status.Conditions, metav1.Condition{Type: conditionOperatorTokenReady,
			Status: metav1.ConditionTrue, Reason: "Minted"})
		Expect(readiness(old)).NotTo(Equal(readiness(h)))
	})
})
