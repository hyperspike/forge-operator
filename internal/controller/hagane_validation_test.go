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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

func haganeSample(name string) *hyperv1.Hagane {
	return &hyperv1.Hagane{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: DEFAULT},
		Spec: hyperv1.HaganeSpec{
			Version: "0.42.0",
			Ingress: &hyperv1.IngressSpec{Host: anubisTestHost,
				Certificate: &hyperv1.CertificateIssuerSpec{Issuer: "letsencrypt"}},
			Gitdb: hyperv1.HaganeGitdbSpec{Version: "0.46.0"},
		},
	}
}

var _ = Describe("Hagane validation", func() {
	ctx := context.Background()
	create := func(mutate func(*hyperv1.Hagane)) error {
		h := haganeSample("hagane-cel")
		mutate(h)
		err := k8sClient.Create(ctx, h)
		if err == nil {
			Expect(k8sClient.Delete(ctx, h)).To(Succeed())
		}
		return err
	}

	It("takes the sample", func() {
		Expect(create(func(*hyperv1.Hagane) {})).To(Succeed())
	})
	It("takes a name of at most 41 characters, gitdb's NodeSet's 52 less -gitdb-node", func() {
		for name, ok := range map[string]bool{strings.Repeat("h", 41): true, strings.Repeat("h", 42): false} {
			h := haganeSample(name)
			err := k8sClient.Create(ctx, h)
			if !ok {
				Expect(err).To(MatchError(ContainSubstring("at most 41 characters")))
				continue
			}
			Expect(err).To(Succeed())
			Expect(gitdbName(h, "node")).To(HaveLen(52))
			h.Spec.Replicas = new(int32(1))
			Expect(k8sClient.Update(ctx, h)).To(Succeed(), "the rule doesn't block updates")
			Expect(k8sClient.Delete(ctx, h)).To(Succeed())
		}
	})
	It("needs one SPIFFE mode and one bundle source", func() {
		spiffe := func(m func(*hyperv1.HaganeSpiffeSpec)) func(*hyperv1.Hagane) {
			return func(h *hyperv1.Hagane) {
				h.Spec.Spiffe = &hyperv1.HaganeSpiffeSpec{TrustDomain: "prod.example.com",
					SpireControllerManager: &hyperv1.HaganeSpireControllerManager{},
					Bundle:                 hyperv1.HaganeSpiffeBundle{Endpoint: "https://oidc.example.com/keys"}}
				m(h.Spec.Spiffe)
			}
		}
		Expect(create(spiffe(func(*hyperv1.HaganeSpiffeSpec) {}))).To(Succeed())
		Expect(create(spiffe(func(s *hyperv1.HaganeSpiffeSpec) { s.External = &hyperv1.HaganeSpiffeExternal{} }))).NotTo(Succeed())
		Expect(create(spiffe(func(s *hyperv1.HaganeSpiffeSpec) { s.SpireControllerManager = nil }))).NotTo(Succeed())
		Expect(create(spiffe(func(s *hyperv1.HaganeSpiffeSpec) { s.Bundle.Endpoint = "" }))).NotTo(Succeed())
		Expect(create(spiffe(func(s *hyperv1.HaganeSpiffeSpec) {
			s.Bundle.ConfigMapRef = &hyperv1.HaganeConfigMapKeyRef{Name: "b"}
		}))).NotTo(Succeed())
		Expect(create(spiffe(func(s *hyperv1.HaganeSpiffeSpec) { s.Bundle.Endpoint = "http://oidc.example.com/keys" }))).NotTo(Succeed())
		Expect(create(spiffe(func(s *hyperv1.HaganeSpiffeSpec) { s.TrustDomain = "Prod.Example" }))).NotTo(Succeed())
		Expect(create(spiffe(func(s *hyperv1.HaganeSpiffeSpec) {
			s.WorkloadAPI = hyperv1.HaganeWorkloadAPI{CSIDriver: "csi.spiffe.io", HostPath: "/run/spire"}
		}))).NotTo(Succeed())
	})
	It("needs exactly one of ingress and gateway", func() {
		Expect(create(func(h *hyperv1.Hagane) { h.Spec.Ingress = nil })).NotTo(Succeed())
		Expect(create(func(h *hyperv1.Hagane) {
			h.Spec.Gateway = &hyperv1.GatewaySpec{Host: anubisTestHost,
				ParentRefs: []gwv1.ParentReference{{Name: "gw"}}}
		})).NotTo(Succeed())
	})
	It("needs a version or an image", func() {
		Expect(create(func(h *hyperv1.Hagane) { h.Spec.Version = "" })).NotTo(Succeed())
		Expect(create(func(h *hyperv1.Hagane) {
			h.Spec.Version = ""
			h.Spec.Image = "registry.example.com/hagane:dev"
		})).To(Succeed())
	})
	It("needs secrets.bao for signing.tokenSecret, and takes only openpgp or ssh", func() {
		tok := &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "gitdb-bao"}, Key: fieldToken}
		Expect(create(func(h *hyperv1.Hagane) {
			h.Spec.Signing = &hyperv1.HaganeSigning{TokenSecret: tok}
		})).To(MatchError(ContainSubstring("signing.tokenSecret needs secrets.bao")))
		Expect(create(func(h *hyperv1.Hagane) {
			h.Spec.Signing = &hyperv1.HaganeSigning{TokenSecret: tok}
			h.Spec.Secrets.Bao = &hyperv1.HaganeBaoSpec{Address: "https://bao:8200",
				TokenSecret: corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "bao"}, Key: fieldToken}}
		})).To(Succeed())
		Expect(create(func(h *hyperv1.Hagane) { h.Spec.Signing = &hyperv1.HaganeSigning{Format: "x509"} })).NotTo(Succeed())
		Expect(create(func(h *hyperv1.Hagane) { h.Spec.Signing = &hyperv1.HaganeSigning{Disabled: true} })).To(Succeed())
	})
	It("takes webhookHosts that are hosts, with an optional port", func() {
		Expect(create(func(h *hyperv1.Hagane) {
			h.Spec.WebhookHosts = []string{"argocd-server.argocd.svc", "Hooks.Internal:8443", "10.0.0.7"}
		})).To(Succeed())
		for _, bad := range []string{"https://argocd", "argocd/path", "*.svc", "", "a.svc:port"} {
			Expect(create(func(h *hyperv1.Hagane) { h.Spec.WebhookHosts = []string{bad} })).NotTo(Succeed(), bad)
		}
		Expect(create(func(h *hyperv1.Hagane) { h.Spec.WebhookHosts = []string{"a.svc", "a.svc"} })).NotTo(Succeed(), "a set")
	})
	It("needs blobs for more than one replica", func() {
		Expect(create(func(h *hyperv1.Hagane) { h.Spec.Replicas = new(int32(2)) })).NotTo(Succeed())
		Expect(create(func(h *hyperv1.Hagane) {
			h.Spec.Replicas = new(int32(2))
			h.Spec.Blobs = &hyperv1.HaganeBlobsSpec{URL: "s3://bucket/hagane"}
		})).To(Succeed())
	})
	It("needs blobs for more than one search node, which is the default", func() {
		Expect(create(func(h *hyperv1.Hagane) { h.Spec.Search = &hyperv1.HaganeSearchSpec{} })).NotTo(Succeed())
		Expect(create(func(h *hyperv1.Hagane) {
			h.Spec.Search = &hyperv1.HaganeSearchSpec{Nodes: new(int32(1))}
		})).To(Succeed())
		Expect(create(func(h *hyperv1.Hagane) {
			h.Spec.Search = &hyperv1.HaganeSearchSpec{}
			h.Spec.Blobs = &hyperv1.HaganeBlobsSpec{URL: "s3://bucket/hagane"}
		})).To(Succeed())
	})
	It("refuses skipVerify, which Hagane doesn't do", func() {
		Expect(create(func(h *hyperv1.Hagane) {
			h.Spec.SMTP = &hyperv1.SMTPSpec{Host: "mx", From: "h@example.com", SkipVerify: true}
		})).NotTo(Succeed())
		Expect(create(func(h *hyperv1.Hagane) { h.Spec.SMTP = &hyperv1.SMTPSpec{Host: "mx", From: "h@example.com"} })).To(Succeed())
	})
	It("needs exactly one of an identity provider's issuer and Entra tenant", func() {
		idp := func(mutate func(*hyperv1.HaganeIdentityProviderSpec)) func(*hyperv1.Hagane) {
			return func(h *hyperv1.Hagane) {
				p := hyperv1.HaganeIdentityProviderSpec{Slug: "kc", ClientID: "hagane-kc"}
				mutate(&p)
				h.Spec.Enterprise = &hyperv1.HaganeEnterpriseSpec{Slug: testOrgName}
				h.Spec.IdentityProviders = []hyperv1.HaganeIdentityProviderSpec{p}
			}
		}
		Expect(create(idp(func(*hyperv1.HaganeIdentityProviderSpec) {}))).NotTo(Succeed())
		Expect(create(idp(func(p *hyperv1.HaganeIdentityProviderSpec) { p.Issuer = "https://kc.example.com" }))).To(Succeed())
		Expect(create(idp(func(p *hyperv1.HaganeIdentityProviderSpec) {
			p.Issuer = "https://kc.example.com"
			p.EntraTenant = "0b5d3f5e-1111-4222-8333-444455556666"
		}))).NotTo(Succeed())
		Expect(create(idp(func(p *hyperv1.HaganeIdentityProviderSpec) {
			p.EntraTenant = "0b5d3f5e-1111-4222-8333-444455556666"
			p.SubjectClaim = "sub"
		}))).NotTo(Succeed())
	})
	It("needs an enterprise for identity providers, and keeps its slug", func() {
		Expect(create(func(h *hyperv1.Hagane) {
			h.Spec.IdentityProviders = []hyperv1.HaganeIdentityProviderSpec{{Slug: "kc", ClientID: "hagane-kc", Issuer: "https://kc.example.com"}}
		})).NotTo(Succeed())
		h := haganeSample("hagane-ent")
		h.Spec.Enterprise = &hyperv1.HaganeEnterpriseSpec{Slug: testOrgName}
		Expect(k8sClient.Create(ctx, h)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, h)).To(Succeed()) })
		h.Spec.Enterprise.Name = "Acme"
		Expect(k8sClient.Update(ctx, h)).To(Succeed(), "the name may change")
		h.Spec.Enterprise.Slug = "acme-two"
		Expect(k8sClient.Update(ctx, h)).NotTo(Succeed())
		h.Spec.Enterprise = nil
		Expect(k8sClient.Update(ctx, h)).NotTo(Succeed(), "nor may it go")
	})
	It("needs blobs for the registry's bytes in the bucket", func() {
		Expect(create(func(h *hyperv1.Hagane) { h.Spec.Registry = &hyperv1.HaganeRegistrySpec{} })).To(Succeed())
		Expect(create(func(h *hyperv1.Hagane) {
			h.Spec.Registry = &hyperv1.HaganeRegistrySpec{Bucket: &hyperv1.HaganeRegistryBucketSpec{}}
		})).NotTo(Succeed())
		Expect(create(func(h *hyperv1.Hagane) {
			h.Spec.Registry = &hyperv1.HaganeRegistrySpec{Host: "Bad_Host"}
		})).NotTo(Succeed())
	})
})
