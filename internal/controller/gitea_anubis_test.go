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
	"encoding/hex"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8slabels "k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	hyperspikeiov1 "hyperspike.io/forge-operator/api/v1"
)

// anubisTestHost is the forge's external host in these specs.
const anubisTestHost = "git.example.com"

var _ = Describe("Forge Anubis bot protection", func() {
	ctx := context.Background()

	forge := func(name string) *hyperspikeiov1.Forge {
		g := &hyperspikeiov1.Forge{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: DEFAULT}}
		g.Spec.Ingress.Host = anubisTestHost
		g.Spec.BotProtection = &hyperspikeiov1.BotProtectionSpec{Anubis: &hyperspikeiov1.AnubisSpec{Enabled: true}}
		return g
	}
	serving := func(g *hyperspikeiov1.Forge) {
		meta.SetStatusCondition(&g.Status.Conditions, metav1.Condition{
			Type: conditionAnubisReady, Status: metav1.ConditionTrue, Reason: "Available"})
	}
	env := func(c corev1.Container) map[string]string {
		m := map[string]string{}
		for _, e := range c.Env {
			m[e.Name] = e.Value
		}
		return m
	}

	It("runs Anubis against the forge's Service with the operator's policy and a kept key", func() {
		g := forge("anubis-pod")
		pod := anubisPod(g, anubisConfig(anubisDefaultPolicy, nil), false)
		Expect(pod.Spec.Containers).To(HaveLen(1))
		c := pod.Spec.Containers[0]
		Expect(c.Image).To(Equal(defaultAnubisImage))
		Expect(env(c)).To(Equal(map[string]string{
			"BIND":                         ":8923",
			"METRICS_BIND":                 ":9090",
			"TARGET":                       "http://anubis-pod.default.svc",
			"POLICY_FNAME":                 "/etc/anubis/policy/policy.yaml",
			"ED25519_PRIVATE_KEY_HEX_FILE": "/etc/anubis/key/ed25519.hex",
			"REDIRECT_DOMAINS":             anubisTestHost,
			"SERVE_ROBOTS_TXT":             "false",
		}))
		Expect(c.Ports).To(ContainElement(corev1.ContainerPort{Name: httpPortName, ContainerPort: 8923, Protocol: corev1.ProtocolTCP}))
		Expect(c.ReadinessProbe.HTTPGet.Path).To(Equal("/healthz"))
		Expect(c.ReadinessProbe.HTTPGet.Port.String()).To(Equal("metrics"), "health stays off the proxied port")
		Expect(*c.SecurityContext.ReadOnlyRootFilesystem).To(BeTrue())
		Expect(*pod.Spec.AutomountServiceAccountToken).To(BeFalse())
		Expect(pod.Spec.Volumes).To(ContainElement(HaveField("Secret.SecretName", "anubis-pod-anubis-key")))
		Expect(pod.Annotations).To(HaveKey(configHashKey))

		other := anubisPod(g, anubisConfig("bots: []\n", nil), false)
		Expect(other.Annotations[configHashKey]).NotTo(Equal(pod.Annotations[configHashKey]), "a new policy rolls Anubis")

		g.Spec.BotProtection.Anubis.Image = "registry.internal/anubis:dev"
		g.Spec.BotProtection.Anubis.ServeRobotsTxt = true
		c = anubisPod(g, anubisConfig(anubisDefaultPolicy, nil), false).Spec.Containers[0]
		Expect(c.Image).To(Equal("registry.internal/anubis:dev"))
		Expect(env(c)).To(HaveKeyWithValue("SERVE_ROBOTS_TXT", "true"))
	})

	It("lets the forge's non-browser routes through before Anubis's default rules", func() {
		Expect(anubisDefaultPolicy).To(Equal("bots:\n  - import: /etc/anubis/policy/forge.yaml\n  - import: (data)/meta/default-config.yaml\n"))
		for _, rule := range []string{"forge-git-smart-http", "forge-git-lfs", "forge-api", "forge-container-registry",
			"forge-oauth2", "forge-oauth2-callback", "(data)/clients/go-get.yaml", "(data)/apps/gitea-rss-feeds.yaml"} {
			Expect(anubisForgeRules).To(ContainSubstring(rule))
		}
		data := anubisConfig("custom", []byte("CA"))
		Expect(data).To(Equal(map[string]string{"policy.yaml": "custom", "forge.yaml": anubisForgeRules, "ca.crt": "CA"}),
			"a policyFrom policy can still import the forge's rules")
	})

	It("puts anvil's TLS proxy, passing requests through, in front of Anubis with spec.tls", func() {
		g := forge("anubis-tls")
		g.Spec.TLS = true
		pod := anubisPod(g, anubisConfig(anubisDefaultPolicy, []byte("CA")), false)
		Expect(pod.Spec.Containers).To(HaveLen(2))
		anubis, proxy := pod.Spec.Containers[0], pod.Spec.Containers[1]
		Expect(env(anubis)).To(HaveKeyWithValue("BIND", "127.0.0.1:8923"))
		Expect(env(anubis)).To(HaveKeyWithValue("TARGET", "https://anubis-tls.default.svc"))
		Expect(env(anubis)).To(HaveKeyWithValue("SSL_CERT_FILE", "/etc/anubis/ca/ca.crt"), "Anubis verifies the forge")
		Expect(anubis.Ports).To(ConsistOf(HaveField("Name", "metrics")), "only the proxy serves the http port")

		Expect(proxy.Image).To(Equal(anvilImage(g)))
		Expect(proxy.Args).To(Equal([]string{"tls-proxy", "-passthrough", "-listen", ":8443", "-upstream", "http://127.0.0.1:8923",
			"-cert", "/etc/anubis/tls/tls.crt", "-key", "/etc/anubis/tls/tls.key"}))
		Expect(proxy.Ports).To(ConsistOf(corev1.ContainerPort{Name: httpPortName, ContainerPort: 8443, Protocol: corev1.ProtocolTCP}))
		Expect(pod.Spec.Volumes).To(ContainElement(HaveField("Secret.SecretName", "anubis-tls-anubis-tls")))

		Expect(anubisService(g)[0].Port).To(Equal(int32(443)))
		cert := anubisCertificate(g, "cluster.example")
		Expect(cert.Spec.SecretName).To(Equal("anubis-tls-anubis-tls"))
		Expect(cert.Spec.DNSNames).To(ContainElement("anubis-tls-anubis.default.svc"))
	})

	It("labels its pods apart from the forge's, so the forge's Service and policies don't select them", func() {
		g := forge("anubis-labels")
		pods := k8slabels.Set(anubisPodLabels(g))
		forgePods, err := metav1.LabelSelectorAsSelector(new(giteaPodSelector(g)))
		Expect(err).NotTo(HaveOccurred())
		Expect(forgePods.Matches(pods)).To(BeFalse())
		Expect(pods).To(HaveKeyWithValue(roleLabel, roleAnubis))
	})

	It("sends the Ingress, HTTPRoute and BackendTLSPolicy to Anubis only once it serves", func() {
		g := forge("anubis-front")
		backend := func() string { return giteaIngress(g).Spec.Rules[0].HTTP.Paths[0].Backend.Service.Name }
		Expect(backend()).To(Equal("anubis-front"), "the forge, while Anubis isn't available")
		serving(g)
		Expect(backend()).To(Equal("anubis-front-anubis"))
		Expect(giteaIngress(g).Spec.Rules[0].HTTP.Paths[0].Backend.Service.Port.Name).To(Equal(httpPortName))

		g.Spec.Gateway = &hyperspikeiov1.GatewaySpec{Host: anubisTestHost, ParentRefs: []gwv1.ParentReference{{Name: "gw"}}}
		Expect(string(giteaHTTPRouteSpec(g).Rules[0].BackendRefs[0].Name)).To(Equal("anubis-front-anubis"))
		tls := giteaBackendTLSPolicySpec(g)
		Expect(string(tls.TargetRefs[0].Name)).To(Equal("anubis-front-anubis"))
		Expect(string(tls.Validation.Hostname)).To(Equal("anubis-front-anubis.default.svc"))

		g.Spec.BotProtection.Anubis.Enabled = false
		Expect(string(giteaHTTPRouteSpec(g).Rules[0].BackendRefs[0].Name)).To(Equal("anubis-front"))
	})

	It("admits only Anubis from the ingress controller to the forge's HTTP port once it serves", func() {
		g := forge("anubis-np")
		g.Spec.NetworkPolicy = &hyperspikeiov1.NetworkPolicySpec{Enabled: true}
		nginx := namespacePeer(nginxNamespace)
		anubis := netv1.NetworkPolicyPeer{PodSelector: &metav1.LabelSelector{MatchLabels: anubisSelector(g)}}

		all := desiredNetworkPolicies(g, "", forgeClients{})
		Expect(all["anubis-np"].Spec.Ingress[0].From).To(ContainElement(nginx), "until Anubis serves")
		Expect(all["anubis-np"].Spec.Ingress[0].From).To(ContainElement(anubis))

		serving(g)
		all = desiredNetworkPolicies(g, "", forgeClients{})
		Expect(all["anubis-np"].Spec.Ingress[0].From).To(ContainElement(anubis))
		Expect(all["anubis-np"].Spec.Ingress[0].From).NotTo(ContainElement(nginx))
		p := all["anubis-np-anubis"]
		Expect(p).NotTo(BeNil())
		Expect(p.Spec.PodSelector.MatchLabels).To(Equal(anubisSelector(g)))
		Expect(p.Spec.Ingress).To(ConsistOf(netv1.NetworkPolicyIngressRule{Ports: namedPort(httpPortName), From: []netv1.NetworkPolicyPeer{nginx}}))
		Expect(networkPolicyNames(g)).To(ContainElement("anubis-np-anubis"), "so disabling deletes it")

		By("admitting the ingress controller to both until the Ingress has moved to Anubis")
		Expect(switchingFrontends(g, g.Name)).To(Equal(frontends{forge: true, anubis: true, anubisRuns: true}))
		Expect(switchingFrontends(g, anubisName(g))).To(Equal(wantedFrontends(g)), "no rewrite once it has")

		g.Spec.BotProtection.Anubis.Enabled = false
		all = desiredNetworkPolicies(g, "", forgeClients{})
		Expect(all).NotTo(HaveKey("anubis-np-anubis"))
		Expect(all["anubis-np"].Spec.Ingress[0].From).To(ContainElement(nginx))
		Expect(all["anubis-np"].Spec.Ingress[0].From).NotTo(ContainElement(anubis))

		By("keeping Anubis reachable until the Ingress has moved back to the forge")
		front := switchingFrontends(g, anubisName(g))
		Expect(front).To(Equal(frontends{forge: true, anubis: true, anubisRuns: true}))
		all = desiredNetworkPoliciesFor(g, "", forgeClients{}, front)
		Expect(all).To(HaveKey("anubis-np-anubis"))
		Expect(all["anubis-np"].Spec.Ingress[0].From).To(ContainElement(nginx))
		Expect(switchingFrontends(g, g.Name)).To(Equal(wantedFrontends(g)))
	})

	It("tells whether the Ingress sends traffic to Anubis", func() {
		g := forge("anubis-fronted")
		newGitea(ctx, g.Name)
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: g.Name, Namespace: DEFAULT}, g)).To(Succeed())
		g.Spec.Ingress.Host = anubisTestHost
		g.Spec.BotProtection = &hyperspikeiov1.BotProtectionSpec{Anubis: &hyperspikeiov1.AnubisSpec{Enabled: true}}
		r := &ForgeReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Recorder: events.NewFakeRecorder(20)}
		fronted, err := r.anubisFronted(ctx, g)
		Expect(err).NotTo(HaveOccurred())
		Expect(fronted).To(BeFalse(), "without an Ingress or HTTPRoute")

		ing := giteaIngress(g)
		Expect(k8sClient.Create(ctx, ing)).To(Succeed())
		DeferCleanup(func() { cleanup(ctx, ing); cleanup(ctx, g) })
		fronted, err = r.anubisFronted(ctx, g)
		Expect(err).NotTo(HaveOccurred())
		Expect(fronted).To(BeFalse())

		serving(g)
		ing.Spec = giteaIngress(g).Spec
		Expect(k8sClient.Update(ctx, ing)).To(Succeed())
		fronted, err = r.anubisFronted(ctx, g)
		Expect(err).NotTo(HaveOccurred())
		Expect(fronted).To(BeTrue())
	})

	It("refuses more than one replica without a policyFrom to bring a shared store", func() {
		g := forge("anubis-replicas")
		g.Spec.BotProtection.Anubis.Replicas = new(int32(2))
		err := k8sClient.Create(ctx, g)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("more than one replica needs policyFrom"))
	})

	It("indexes the ConfigMap policyFrom names", func() {
		g := forge("anubis-refs")
		Expect(giteaConfigMapRefs(g)).To(BeEmpty())
		g.Spec.BotProtection.Anubis.PolicyFrom = &hyperspikeiov1.AnubisPolicySource{Name: "bots"}
		Expect(giteaConfigMapRefs(g)).To(Equal([]string{"bots"}))
		g.Spec.BotProtection.Anubis.Enabled = false
		Expect(giteaConfigMapRefs(g)).To(BeEmpty())
	})

	It("creates Anubis's objects, reports AnubisReady, keeps its key, and deletes them when disabled", func() {
		const name = "anubis-reconcile"
		newGitea(ctx, name)
		g := &hyperspikeiov1.Forge{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: DEFAULT}, g)).To(Succeed())
		key := types.NamespacedName{Name: name + "-anubis", Namespace: DEFAULT}
		secretKey := types.NamespacedName{Name: name + "-anubis-key", Namespace: DEFAULT}
		om := metav1.ObjectMeta{Name: key.Name, Namespace: DEFAULT}
		DeferCleanup(func() {
			cleanup(ctx, &appsv1.Deployment{ObjectMeta: om})
			cleanup(ctx, &corev1.Service{ObjectMeta: om})
			cleanup(ctx, &corev1.ConfigMap{ObjectMeta: om})
			cleanup(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: secretKey.Name, Namespace: DEFAULT}})
			cleanup(ctx, g)
		})
		rec := events.NewFakeRecorder(20)
		r := &ForgeReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Recorder: rec}
		g.Spec.BotProtection = &hyperspikeiov1.BotProtectionSpec{Anubis: &hyperspikeiov1.AnubisSpec{Enabled: true}}

		Expect(r.observeAnubis(ctx, g)).To(Succeed())
		c := meta.FindStatusCondition(g.Status.Conditions, conditionAnubisReady)
		Expect(c).NotTo(BeNil())
		Expect(c.Reason).To(Equal("Deploying"))
		Expect(anubisServing(g)).To(BeFalse())

		Expect(r.upsertAnubis(ctx, g)).To(Succeed())
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
		Expect(metav1.IsControlledBy(dep, g)).To(BeTrue())
		Expect(*dep.Spec.Replicas).To(Equal(int32(1)))
		svc := &corev1.Service{}
		Expect(k8sClient.Get(ctx, key, svc)).To(Succeed())
		Expect(svc.Spec.Selector).To(Equal(anubisSelector(g)))
		Expect(svc.Spec.Ports[0].Name).To(Equal(httpPortName))
		cm := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, key, cm)).To(Succeed())
		Expect(cm.Data).To(HaveKeyWithValue("policy.yaml", anubisDefaultPolicy))
		secret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, secretKey, secret)).To(Succeed())
		seed, err := hex.DecodeString(string(secret.Data["ed25519.hex"]))
		Expect(err).NotTo(HaveOccurred())
		Expect(seed).To(HaveLen(32))

		rv := dep.ResourceVersion
		Expect(r.upsertAnubis(ctx, g)).To(Succeed())
		Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
		Expect(dep.ResourceVersion).To(Equal(rv), "no write when unchanged")
		again := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, secretKey, again)).To(Succeed())
		Expect(again.Data).To(Equal(secret.Data), "the key is kept, so passed challenges stay valid")

		dep.Status.Replicas, dep.Status.AvailableReplicas, dep.Status.ReadyReplicas = 1, 1, 1
		Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())
		Eventually(func() bool {
			Expect(r.observeAnubis(ctx, g)).To(Succeed())
			return anubisServing(g)
		}).Should(BeTrue())
		Expect(rec.Events).To(Receive(ContainSubstring("Secret anubis-reconcile-anubis-key is being created")))
		Expect(rec.Events).To(Receive(ContainSubstring("Anubis anubis-reconcile-anubis is available")))

		By("reporting a missing policyFrom, while running Anubis keeps serving")
		g.Spec.BotProtection.Anubis.PolicyFrom = &hyperspikeiov1.AnubisPolicySource{Name: name + "-policy"}
		Expect(r.upsertAnubis(ctx, g)).To(Succeed())
		c = meta.FindStatusCondition(g.Status.Conditions, conditionAnubisReady)
		Expect(c.Reason).To(Equal("PolicyNotFound"))
		Expect(c.Status).To(Equal(metav1.ConditionTrue))

		policy := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: name + "-policy", Namespace: DEFAULT},
			Data:       map[string]string{"botPolicy.yaml": "bots:\n  - import: /etc/anubis/policy/forge.yaml\n"},
		}
		Expect(k8sClient.Create(ctx, policy)).To(Succeed())
		DeferCleanup(func() { cleanup(ctx, policy) })
		Expect(r.upsertAnubis(ctx, g)).To(Succeed())
		Expect(k8sClient.Get(ctx, key, cm)).To(Succeed())
		Expect(cm.Data).To(HaveKeyWithValue("policy.yaml", policy.Data["botPolicy.yaml"]))
		Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
		Expect(dep.ResourceVersion).NotTo(Equal(rv), "a new policy rolls Anubis")

		g.Spec.BotProtection.Anubis.Enabled = false
		Expect(r.observeAnubis(ctx, g)).To(Succeed())
		Expect(r.upsertAnubis(ctx, g)).To(Succeed())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, &appsv1.Deployment{}))).To(BeTrue())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, &corev1.Service{}))).To(BeTrue())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, &corev1.ConfigMap{}))).To(BeTrue())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, secretKey, &corev1.Secret{}))).To(BeTrue())
		Expect(meta.FindStatusCondition(g.Status.Conditions, conditionAnubisReady)).To(BeNil())
	})
})
