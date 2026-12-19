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
	"errors"
	"fmt"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"

	hyperspikeiov1 "hyperspike.io/forge-operator/api/v1"
	"hyperspike.io/forge-operator/waf/rules"
)

var _ = Describe("Forge WAF", func() {
	ctx := context.Background()

	waf := func() *hyperspikeiov1.WAFSpec {
		return &hyperspikeiov1.WAFSpec{Enabled: true}
	}
	forge := func(name string) *hyperspikeiov1.Forge {
		g := &hyperspikeiov1.Forge{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: DEFAULT}}
		g.Spec.Ingress.Host = anubisTestHost
		g.Spec.WAF = waf()
		return g
	}
	env := func(c *corev1.Container) map[string]string {
		m := map[string]string{}
		for _, e := range c.Env {
			m[e.Name] = e.Value
		}
		return m
	}
	portNames := func(c *corev1.Container) []string {
		names := make([]string, 0, len(c.Ports))
		for _, p := range c.Ports {
			names = append(names, p.Name)
		}
		return names
	}
	server := func(g *hyperspikeiov1.Forge) map[string]string {
		m := map[string]string{}
		for l := range strings.SplitSeq(serverSvc(g), "\n") {
			k, v, _ := strings.Cut(l, "=")
			m[k] = v
		}
		return m
	}

	It("moves the forge to loopback behind the WAF, and gives it back its port and TLS without it", func() {
		g := forge("waf-server")
		g.Spec.TLS = true
		s := server(g)
		Expect(s).To(HaveKeyWithValue("HTTP_ADDR", "127.0.0.1"))
		Expect(s).To(HaveKeyWithValue("HTTP_PORT", "3001"))
		Expect(s).To(HaveKeyWithValue("PROTOCOL", "http"))
		Expect(s).NotTo(HaveKey("CERT_FILE"), "the WAF terminates TLS")
		Expect(s).To(HaveKeyWithValue("ROOT_URL", "https://"+anubisTestHost), "URLs don't change")

		g.Spec.WAF.Enabled = false
		s = server(g)
		Expect(s).NotTo(HaveKey("HTTP_ADDR"))
		Expect(s).To(HaveKeyWithValue("HTTP_PORT", "3000"))
		Expect(s).To(HaveKeyWithValue("PROTOCOL", "https"))
		Expect(s).To(HaveKeyWithValue("CERT_FILE", "/certs/tls.crt"))
	})

	It("renders crs-setup.conf from the spec, with the API's defaults when unset", func() {
		Expect(wafSetup(&hyperspikeiov1.WAFSpec{})).To(Equal(rules.DefaultSetup()))
		Expect(wafSetup(&hyperspikeiov1.WAFSpec{Mode: hyperspikeiov1.WAFBlock, ParanoiaLevel: 2, InboundAnomalyThreshold: 10})).
			To(Equal(rules.Setup{Mode: rules.Block, ParanoiaLevel: 2, InboundAnomalyThreshold: 10}))
	})

	It("names rulesFrom files by stage, position and ConfigMap, as the WAF reads them", func() {
		set := rules.Set{}
		for i, src := range []hyperspikeiov1.WAFRulesSource{
			{Name: "Exclusions_For.Wiki", Key: "a", Stage: hyperspikeiov1.WAFBeforeCRS},
			{Name: "cve-2026-1", Key: "b", Stage: hyperspikeiov1.WAFAfterCRS},
		} {
			set[wafFileName(src, i)] = ""
		}
		Expect(set).To(HaveKey("before-00-exclusions-for.wiki.conf"))
		Expect(set).To(HaveKey("after-01-cve-2026-1.conf"))
		Expect(set.Validate()).To(Succeed())
	})

	It("counts a Deployment rolled out only once its old pods have terminated", func() {
		dep := &appsv1.Deployment{Spec: appsv1.DeploymentSpec{Replicas: new(int32(2))}}
		dep.Status.Replicas, dep.Status.UpdatedReplicas = 2, 2
		Expect(deploymentRolledOut(dep)).To(BeTrue())
		dep.Status.TerminatingReplicas = new(int32(1))
		Expect(deploymentRolledOut(dep)).To(BeFalse(), "an old pod can still be forwarding")
		dep.Status.TerminatingReplicas = new(int32(0))
		Expect(deploymentRolledOut(dep)).To(BeTrue())
	})

	It("keeps rulesFrom file names within a ConfigMap key's length", func() {
		long := strings.Repeat("a", 252) + "b"
		name := wafFileName(hyperspikeiov1.WAFRulesSource{Name: long, Key: "a", Stage: hyperspikeiov1.WAFBeforeCRS}, 15)
		Expect(len(name)).To(BeNumerically("<=", 253))
		Expect(name).To(HavePrefix("before-15-aaa"))
		Expect(rules.Set{name: ""}.Validate()).To(Succeed())
	})

	It("measures a rule set as ConfigMap data", func() {
		Expect(wafRulesSize(rules.Set{"a.conf": "12345"})).To(Equal(11))
		Expect(wafRulesSize(rules.Set{"a": strings.Repeat("x", wafMaxRules)})).To(BeNumerically(">", wafMaxRules))
	})

	It("puts the WAF on the forge's http port, with the forge probed through it and anvil going around it", func() {
		g := forge("waf-pod")
		g.Spec.TLS = true
		g.Spec.WAF.TrustedProxies = []string{"10.0.0.0/8", "192.0.2.1"}
		pod := &corev1.PodSpec{Containers: []corev1.Container{
			{Name: Gitea, Ports: []corev1.ContainerPort{{Name: httpPortName, ContainerPort: 3000}, {Name: "ssh", ContainerPort: 2222}},
				LivenessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Scheme: corev1.URISchemeHTTPS}}}},
			{Name: anvilContainer, Env: []corev1.EnvVar{{Name: "GITEA_TLS", Value: labelTrue}}},
		}}
		addWAFSidecar(g, pod)
		Expect(pod.Containers).To(HaveLen(3))
		Expect(portNames(&pod.Containers[0])).To(Equal([]string{"ssh"}))
		// Not through the WAF: a WAF that's down mustn't restart the forge.
		Expect(pod.Containers[0].LivenessProbe.HTTPGet).To(BeNil())
		Expect(pod.Containers[0].LivenessProbe.Exec.Command).To(ContainElement("http://127.0.0.1:3001/api/healthz"))
		Expect(env(&pod.Containers[1])).To(HaveKeyWithValue("GITEA_LOOPBACK_PORT", "3001"))

		w := pod.Containers[2]
		Expect(w.Name).To(Equal(wafContainer))
		Expect(w.Image).To(Equal(wafRepository + ":latest"))
		Expect(w.Args).To(ConsistOf(
			"--listen=:3000", "--admin-listen=:9090", "--upstream=http://127.0.0.1:3001",
			"--rules-dir=/etc/forge-waf/rules", "--tls-cert=/certs/tls.crt", "--tls-key=/certs/tls.key",
			"--trusted-proxies=10.0.0.0/8,192.0.2.1",
		))
		Expect(w.Args).NotTo(ContainElement(HavePrefix("--mode")), "mode is in the rules, so changing it doesn't roll the pod")
		Expect(portNames(&w)).To(Equal([]string{httpPortName, wafAdminPortName}))
		Expect(w.ReadinessProbe.HTTPGet.Path).To(Equal("/readyz"))
		Expect(*w.SecurityContext.ReadOnlyRootFilesystem).To(BeTrue())
		var rulesVol *corev1.Volume
		for i := range pod.Volumes {
			if pod.Volumes[i].Name == wafRulesVolume {
				rulesVol = &pod.Volumes[i]
			}
		}
		Expect(rulesVol).NotTo(BeNil())
		Expect(rulesVol.ConfigMap.Name).To(Equal("waf-pod-waf-rules"))
		Expect(*rulesVol.ConfigMap.Optional).To(BeTrue(), "the pod starts before the first valid rule set")

		g.Spec.WAF.Image = "registry.internal/forge-waf:pinned"
		pod.Containers = pod.Containers[:2]
		addWAFSidecar(g, pod)
		Expect(pod.Containers[2].Image).To(Equal("registry.internal/forge-waf:pinned"))
	})

	It("admits the operator and Prometheus to the WAF's admin port", func() {
		g := forge("waf-policy")
		g.Spec.NetworkPolicy = &hyperspikeiov1.NetworkPolicySpec{Enabled: true}
		g.Spec.Prometheus = true
		np := giteaNetworkPolicy(g, "forge-operator-system", forgeClients{})
		var admin *netv1.NetworkPolicyIngressRule
		for i := range np.Spec.Ingress {
			if np.Spec.Ingress[i].Ports[0].Port.String() == wafAdminPortName {
				admin = &np.Spec.Ingress[i]
			}
		}
		Expect(admin).NotTo(BeNil())
		Expect(admin.From).To(ContainElement(namespacePeer("forge-operator-system")))
		Expect(admin.From).To(ContainElements(metricsPeers(g)))

		g.Spec.WAF.Enabled = false
		np = giteaNetworkPolicy(g, "forge-operator-system", forgeClients{})
		for _, rule := range np.Spec.Ingress {
			Expect(rule.Ports[0].Port.String()).NotTo(Equal(wafAdminPortName))
		}
	})

	It("indexes the ConfigMaps rulesFrom names", func() {
		g := forge("waf-refs")
		g.Spec.WAF.RulesFrom = []hyperspikeiov1.WAFRulesSource{{Name: "exclusions", Key: "a", Stage: hyperspikeiov1.WAFBeforeCRS}}
		Expect(giteaConfigMapRefs(g)).To(Equal([]string{"exclusions"}))
		g.Spec.WAF.Enabled = false
		Expect(giteaConfigMapRefs(g)).To(BeEmpty())
	})

	It("refuses a paranoia level CRS doesn't have", func() {
		g := forge("waf-pl")
		g.Spec.WAF.ParanoiaLevel = 5
		err := k8sClient.Create(ctx, g)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("paranoiaLevel"))
	})

	It("refuses a trusted proxy that isn't an address or a CIDR, which would stop the WAF starting", func() {
		g := forge("waf-proxies")
		g.Spec.WAF.TrustedProxies = []string{"10.0.0.0/8", "ingress-nginx"}
		err := k8sClient.Create(ctx, g)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("must be an IP address or a CIDR"))
	})

	Describe("Deployment placement", func() {
		deployment := func(name string) *hyperspikeiov1.Forge {
			g := forge(name)
			g.Spec.WAF.Placement = hyperspikeiov1.WAFDeployment
			g.Spec.WAF.PodCIDR = "10.244.0.0/16"
			return g
		}
		serving := func(g *hyperspikeiov1.Forge, p hyperspikeiov1.WAFPlacement) {
			g.Status.WAF = &hyperspikeiov1.WAFStatus{Placement: p}
		}
		anubisServes := func(g *hyperspikeiov1.Forge) {
			g.Spec.BotProtection = &hyperspikeiov1.BotProtectionSpec{Anubis: &hyperspikeiov1.AnubisSpec{Enabled: true}}
			meta.SetStatusCondition(&g.Status.Conditions, metav1.Condition{
				Type: conditionAnubisReady, Status: metav1.ConditionTrue, Reason: "Available"})
		}

		It("runs the WAF in front of the forge's Service, or Anubis's with the forge as its fallback", func() {
			g := deployment("waf-dep-pod")
			pod := wafDeploymentPod(g, nil, false)
			Expect(pod.Labels).To(HaveKeyWithValue(roleLabel, roleWAF))
			for k, v := range labels(g.Name) {
				if k == appNameLabel || k == appInstanceLabel {
					Expect(pod.Labels[k]).NotTo(Equal(v), "the forge's Service mustn't select the WAF")
				}
			}
			Expect(pod.Spec.Containers).To(HaveLen(1))
			w := pod.Spec.Containers[0]
			Expect(w.Args).To(ContainElement("--upstream=http://waf-dep-pod.default.svc"))
			Expect(w.Args).NotTo(ContainElement(HavePrefix("--fallback-upstream=")))
			Expect(w.Args).To(ContainElement("--trusted-proxies=10.244.0.0/16"), "keeps the ingress controller's X-Real-IP")
			Expect(*pod.Spec.AutomountServiceAccountToken).To(BeFalse())
			Expect(pod.Spec.TopologySpreadConstraints).To(HaveLen(1))

			By("forwarding to Anubis, and the forge while Anubis is down, whether or not Anubis is ready")
			g.Spec.BotProtection = &hyperspikeiov1.BotProtectionSpec{Anubis: &hyperspikeiov1.AnubisSpec{Enabled: true}}
			unready := wafDeploymentPod(g, nil, false)
			anubisServes(g)
			ready := wafDeploymentPod(g, nil, false)
			w = ready.Spec.Containers[0]
			Expect(w.Args).To(ContainElements(
				"--upstream=http://waf-dep-pod-anubis.default.svc",
				"--fallback-upstream=http://waf-dep-pod.default.svc",
			), "the WAF comes first")
			Expect(ready).To(Equal(unready), "Anubis's readiness doesn't roll the WAF")

			By("serving its own certificate and verifying the next hop's with spec.tls")
			g.Spec.TLS = true
			pod = wafDeploymentPod(g, []byte("CA"), false)
			w = pod.Spec.Containers[0]
			Expect(w.Args).To(ContainElements(
				"--upstream=https://waf-dep-pod-anubis.default.svc",
				"--fallback-upstream=https://waf-dep-pod.default.svc",
				"--tls-cert=/etc/forge-waf/tls/tls.crt", "--tls-key=/etc/forge-waf/tls/tls.key",
				"--upstream-ca=/etc/forge-waf/ca/ca.crt",
			))
			Expect(pod.Spec.Volumes).To(ContainElement(HaveField("Secret.SecretName", "waf-dep-pod-waf-tls")))
			Expect(wafService(g)[0].Port).To(Equal(int32(443)))
		})

		It("is routed to once it serves, ahead of Anubis", func() {
			g := deployment("waf-dep-route")
			Expect(frontendService(g)).To(Equal("waf-dep-route"), "not before its pods are available")
			Expect(wafSidecar(g)).To(BeFalse())
			serving(g, hyperspikeiov1.WAFDeployment)
			Expect(frontendService(g)).To(Equal("waf-dep-route-waf"))
			Expect(giteaIngress(g).Spec.Rules[0].HTTP.Paths[0].Backend.Service.Name).To(Equal("waf-dep-route-waf"))
			anubisServes(g)
			Expect(frontendService(g)).To(Equal("waf-dep-route-waf"))
			Expect(wafDeploymentPod(g, nil, false).Spec.Containers[0].Args).To(ContainElement(HaveSuffix("anubis.default.svc")))
			g.Spec.WAF.Enabled = false
			Expect(frontendService(g)).To(Equal("waf-dep-route-anubis"), "turning it off routes around it at once")
		})

		It("admits the ingress controller only to the first hop, and each hop the one before", func() {
			g := deployment("waf-dep-np")
			g.Spec.NetworkPolicy = &hyperspikeiov1.NetworkPolicySpec{Enabled: true}
			nginx := namespacePeer(nginxNamespace)
			waf := wafPeer(g)
			anubis := netv1.NetworkPolicyPeer{PodSelector: &metav1.LabelSelector{MatchLabels: anubisSelector(g)}}
			anubisServes(g)
			serving(g, hyperspikeiov1.WAFDeployment)

			all := desiredNetworkPolicies(g, "forge-operator-system", forgeClients{})
			Expect(all["waf-dep-np-waf"].Spec.Ingress[0].From).To(ConsistOf(nginx))
			Expect(all["waf-dep-np-waf"].Spec.Ingress[1].Ports[0].Port.String()).To(Equal(wafAdminPortName))
			Expect(all["waf-dep-np-waf"].Spec.Egress).To(HaveLen(2))
			Expect(all["waf-dep-np-anubis"].Spec.Ingress[0].From).To(ConsistOf(waf), "Anubis admits only the WAF")
			forgeHTTP := all["waf-dep-np"].Spec.Ingress[0].From
			Expect(forgeHTTP).To(ContainElements(anubis, waf))
			Expect(forgeHTTP).NotTo(ContainElement(nginx), "nothing outside goes around the WAF")
			Expect(networkPolicyNames(g)).To(ContainElement("waf-dep-np-waf"))

			By("admitting the ingress controller to both while the Ingress moves from Anubis to the WAF")
			front := switchingFrontends(g, anubisName(g))
			Expect(front).To(Equal(frontends{anubis: true, anubisRuns: true, waf: true}))
			all = desiredNetworkPoliciesFor(g, "", forgeClients{}, front)
			Expect(all["waf-dep-np-anubis"].Spec.Ingress[0].From).To(ConsistOf(nginx, waf))
			Expect(all["waf-dep-np-waf"].Spec.Ingress[0].From).To(ConsistOf(nginx))

			By("keeping the WAF's policy and admissions until the Ingress has moved off it")
			g.Spec.WAF.Enabled = false
			Expect(desiredNetworkPolicies(g, "", forgeClients{})).NotTo(HaveKey("waf-dep-np-waf"))
			front = switchingFrontends(g, wafName(g))
			all = desiredNetworkPoliciesFor(g, "", forgeClients{}, front)
			Expect(all).To(HaveKey("waf-dep-np-waf"))
			Expect(all["waf-dep-np-anubis"].Spec.Ingress[0].From).To(ConsistOf(nginx, waf))
		})

		It("trusts X-Forwarded-For from the pod CIDR", func() {
			g := deployment("waf-dep-xff")
			Expect(wafSecurityConfig(g)).To(BeEmpty(), "not before the Deployment serves")
			serving(g, hyperspikeiov1.WAFDeployment)
			Expect(wafSecurityConfig(g)).To(Equal("REVERSE_PROXY_TRUSTED_PROXIES=10.244.0.0/16,127.0.0.0/8,::1/128\nREVERSE_PROXY_LIMIT=3"))
			g.Spec.WAF.Placement = hyperspikeiov1.WAFSidecar
			Expect(wafSecurityConfig(g)).To(BeEmpty())
			s := server(g)
			Expect(s).To(HaveKeyWithValue("HTTP_PORT", "3001"))
			g.Spec.WAF.Placement = hyperspikeiov1.WAFDeployment
			Expect(server(g)).To(HaveKeyWithValue("HTTP_PORT", "3000"), "the forge keeps its port without the sidecar")
		})

		It("refuses Deployment placement without a pod CIDR, and replicas without Deployment", func() {
			g := forge("waf-dep-cel")
			g.Spec.WAF.Placement = hyperspikeiov1.WAFDeployment
			err := k8sClient.Create(ctx, g)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("placement Deployment needs podCIDR"))

			g = forge("waf-dep-cel")
			g.Spec.WAF.Replicas = new(int32(3))
			err = k8sClient.Create(ctx, g)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("replicas applies to placement Deployment"))

			g = deployment("waf-dep-cel")
			g.Spec.WAF.PodCIDR = "10.244.0.0"
			err = k8sClient.Create(ctx, g)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("must be a CIDR"))
		})

		Describe("objects", func() {
			const name = "waf-dep"
			key := types.NamespacedName{Name: name + "-waf", Namespace: DEFAULT}
			var (
				r   *ForgeReconciler
				rec *events.FakeRecorder
				g   *hyperspikeiov1.Forge
			)
			BeforeEach(func() {
				newGitea(ctx, name)
				g = &hyperspikeiov1.Forge{}
				Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: DEFAULT}, g)).To(Succeed())
				g.Spec.Ingress.Host = anubisTestHost
				g.Spec.WAF = &hyperspikeiov1.WAFSpec{Enabled: true, Placement: hyperspikeiov1.WAFDeployment, PodCIDR: "10.244.0.0/16"}
				rec = events.NewFakeRecorder(20)
				r = &ForgeReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Recorder: rec}
				om := metav1.ObjectMeta{Name: key.Name, Namespace: DEFAULT}
				DeferCleanup(func() {
					cleanup(ctx, &appsv1.Deployment{ObjectMeta: om})
					cleanup(ctx, &corev1.Service{ObjectMeta: om})
					cleanup(ctx, &policyv1.PodDisruptionBudget{ObjectMeta: om})
					cleanup(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name + "-0", Namespace: DEFAULT}})
					cleanup(ctx, g)
				})
			})
			available := func() {
				dep := &appsv1.Deployment{}
				Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
				dep.Status.Replicas, dep.Status.UpdatedReplicas, dep.Status.AvailableReplicas, dep.Status.ReadyReplicas = 2, 2, 2, 2
				dep.Status.ObservedGeneration = dep.Generation
				Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())
			}

			It("creates the Deployment, Service and PodDisruptionBudget, takes over once available, and goes when disabled", func() {
				Expect(r.observeWAFPlacement(ctx, g)).To(Succeed())
				Expect(wafServing(g)).To(BeEmpty())
				Expect(r.upsertWAFDeployment(ctx, g)).To(Succeed())
				dep := &appsv1.Deployment{}
				Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
				Expect(metav1.IsControlledBy(dep, g)).To(BeTrue())
				Expect(*dep.Spec.Replicas).To(Equal(int32(2)))
				svc := &corev1.Service{}
				Expect(k8sClient.Get(ctx, key, svc)).To(Succeed())
				Expect(svc.Spec.Selector).To(Equal(wafSelector(g)))
				Expect(svc.Spec.Ports[0].Name).To(Equal(httpPortName))
				pdb := &policyv1.PodDisruptionBudget{}
				Expect(k8sClient.Get(ctx, key, pdb)).To(Succeed())
				Expect(pdb.Spec.MaxUnavailable.IntValue()).To(Equal(1))

				available()
				Expect(r.observeWAFPlacement(ctx, g)).To(Succeed())
				Expect(wafServing(g)).To(Equal(hyperspikeiov1.WAFDeployment))
				Expect(wafRouted(g)).To(BeTrue())

				g.Spec.WAF.Enabled = false
				Expect(r.upsertWAFDeployment(ctx, g)).To(Succeed())
				Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, &appsv1.Deployment{}))).To(BeTrue())
				Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, &corev1.Service{}))).To(BeTrue())
				Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, &policyv1.PodDisruptionBudget{}))).To(BeTrue())
			})

			It("switches placement only once the new one is available", func() {
				By("moving from Sidecar: the sidecar stays until the Deployment serves")
				g.Status.WAF = &hyperspikeiov1.WAFStatus{Placement: hyperspikeiov1.WAFSidecar}
				Expect(r.observeWAFPlacement(ctx, g)).To(Succeed())
				Expect(wafServing(g)).To(Equal(hyperspikeiov1.WAFSidecar))
				Expect(wafSidecar(g)).To(BeTrue())
				Expect(wafDeployed(g)).To(BeTrue())
				Expect(frontendService(g)).To(Equal(name))
				Expect(r.upsertWAFDeployment(ctx, g)).To(Succeed())
				available()
				Expect(r.observeWAFPlacement(ctx, g)).To(Succeed())
				Expect(wafServing(g)).To(Equal(hyperspikeiov1.WAFDeployment))
				Expect(wafSidecar(g)).To(BeFalse(), "the forge's pod rolls to drop it")
				Expect(rec.Events).To(Receive(ContainSubstring("from its Deployment placement now")))

				By("moving back: the Deployment stays until the sidecar is ready")
				g.Spec.WAF.Placement = hyperspikeiov1.WAFSidecar
				g.Spec.WAF.PodCIDR = ""
				Expect(r.observeWAFPlacement(ctx, g)).To(Succeed())
				Expect(wafServing(g)).To(Equal(hyperspikeiov1.WAFDeployment))
				Expect(wafSidecar(g)).To(BeTrue())
				Expect(wafDeployed(g)).To(BeTrue())
				Expect(frontendService(g)).To(Equal(name + "-waf"))
				pod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{Name: name + "-0", Namespace: DEFAULT},
					Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: wafContainer, Image: "forge-waf"}}},
				}
				Expect(k8sClient.Create(ctx, pod)).To(Succeed())
				pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: wafContainer, Ready: true}}
				Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
				Expect(r.observeWAFPlacement(ctx, g)).To(Succeed())
				Expect(wafServing(g)).To(Equal(hyperspikeiov1.WAFSidecar))
				Expect(wafDeployed(g)).To(BeFalse())
				Expect(frontendService(g)).To(Equal(name))
				Expect(r.upsertWAFDeployment(ctx, g)).To(Succeed())
				Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, &appsv1.Deployment{}))).To(BeTrue())
			})

			It("keeps Anubis until no WAF pod forwards to it", func() {
				anubisServes(g)
				Expect(r.upsertWAFDeployment(ctx, g)).To(Succeed())
				available()
				forwards, err := r.wafForwardsToAnubis(ctx, g)
				Expect(err).NotTo(HaveOccurred())
				Expect(forwards).To(BeTrue())

				g.Spec.BotProtection.Anubis.Enabled = false
				Expect(r.upsertWAFDeployment(ctx, g)).To(Succeed())
				forwards, err = r.wafForwardsToAnubis(ctx, g)
				Expect(err).NotTo(HaveOccurred())
				Expect(forwards).To(BeFalse(), "a rollout doesn't count without an Anubis to reach")

				sel := &metav1.LabelSelector{MatchLabels: anubisSelector(g)}
				anubis := &appsv1.Deployment{
					ObjectMeta: metav1.ObjectMeta{Name: anubisName(g), Namespace: DEFAULT},
					Spec: appsv1.DeploymentSpec{Selector: sel, Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{Labels: anubisSelector(g)},
						Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "anubis", Image: "anubis"}}},
					}},
				}
				Expect(k8sClient.Create(ctx, anubis)).To(Succeed())
				DeferCleanup(func() { cleanup(ctx, anubis) })
				forwards, err = r.wafForwardsToAnubis(ctx, g)
				Expect(err).NotTo(HaveOccurred())
				Expect(forwards).To(BeTrue(), "until the Deployment has rolled to the forge")
				available()
				forwards, err = r.wafForwardsToAnubis(ctx, g)
				Expect(err).NotTo(HaveOccurred())
				Expect(forwards).To(BeFalse())
			})

			It("keeps Anubis's policies while the WAF still forwards to it", func() {
				g.Spec.NetworkPolicy = &hyperspikeiov1.NetworkPolicySpec{Enabled: true}
				anubisServes(g)
				Expect(r.upsertWAFDeployment(ctx, g)).To(Succeed())
				available()
				g.Spec.BotProtection.Anubis.Enabled = false
				front, err := r.settledFrontends(ctx, g)
				Expect(err).NotTo(HaveOccurred())
				Expect(front.anubisRuns).To(BeTrue())
				all := desiredNetworkPoliciesFor(g, "", forgeClients{}, front)
				Expect(all).To(HaveKey(name + "-anubis"))
				Expect(all[name].Spec.Ingress[0].From).To(ContainElement(HaveField("PodSelector.MatchLabels", anubisSelector(g))))

				Expect(r.upsertWAFDeployment(ctx, g)).To(Succeed())
				available()
				front, err = r.settledFrontends(ctx, g)
				Expect(err).NotTo(HaveOccurred())
				Expect(front.anubisRuns).To(BeFalse())
				Expect(desiredNetworkPoliciesFor(g, "", forgeClients{}, front)).NotTo(HaveKey(name + "-anubis"))
			})

			It("reports the rules every serving pod runs", func() {
				serving(g, hyperspikeiov1.WAFDeployment)
				g.Status.WAF.RulesHash = "aaaaaaaaaaaaaaaa"
				for i, ip := range []string{"10.1.0.1", "10.1.0.2"} {
					pod := &corev1.Pod{
						ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("%s-waf-%d", name, i), Namespace: DEFAULT, Labels: wafPodLabels(g)},
						Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: wafContainer, Image: "forge-waf"}}},
					}
					Expect(k8sClient.Create(ctx, pod)).To(Succeed())
					DeferCleanup(func() { cleanup(ctx, pod) })
					pod.Status.PodIP = ip
					pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: wafContainer, Ready: true}}
					Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
				}
				hashes := map[string]string{"10.1.0.1:9090": "aaaaaaaaaaaaaaaa", "10.1.0.2:9090": "bbbbbbbbbbbbbbbb"}
				orig := wafLoadedRules
				DeferCleanup(func() { wafLoadedRules = orig })
				wafLoadedRules = func(_ context.Context, addr string) (string, error) { return hashes[addr], nil }
				Expect(r.observeWAF(ctx, g, true)).To(Equal(wafReloadCheck))
				Expect(g.Status.WAF.LoadedRulesHash).To(Equal("bbbbbbbbbbbbbbbb"), "the pod that hasn't loaded them")
				hashes["10.1.0.2:9090"] = "aaaaaaaaaaaaaaaa"
				Expect(r.observeWAF(ctx, g, true)).To(BeZero())
				Expect(meta.FindStatusCondition(g.Status.Conditions, conditionWAFReady).Reason).To(Equal("Loaded"))
			})
		})
	})

	Describe("rules", func() {
		const name = "waf-rules"
		key := types.NamespacedName{Name: name + "-waf-rules", Namespace: DEFAULT}
		var (
			r   *ForgeReconciler
			rec *events.FakeRecorder
			g   *hyperspikeiov1.Forge
		)
		BeforeEach(func() {
			newGitea(ctx, name)
			g = &hyperspikeiov1.Forge{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: DEFAULT}, g)).To(Succeed())
			g.Spec.WAF = waf()
			rec = events.NewFakeRecorder(20)
			r = &ForgeReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Recorder: rec}
			DeferCleanup(func() {
				cleanup(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: DEFAULT}})
				cleanup(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name + "-0", Namespace: DEFAULT}})
				cleanup(ctx, g)
			})
		})
		condition := func() *metav1.Condition {
			return meta.FindStatusCondition(g.Status.Conditions, conditionWAFReady)
		}
		userRules := func(cmName, text string) {
			cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: cmName, Namespace: DEFAULT}, Data: map[string]string{"rules.conf": text}}
			Expect(k8sClient.Create(ctx, cm)).To(Succeed())
			DeferCleanup(func() { cleanup(ctx, cm) })
		}

		It("writes a rule set that compiles, keeps it when an edit doesn't, and deletes it when disabled", func() {
			userRules("waf-rules-patch", `SecRule REQUEST_URI "@contains /evil" "id:1001,phase:1,deny,status:403,log"`)
			g.Spec.WAF.Mode = hyperspikeiov1.WAFBlock
			g.Spec.WAF.RulesFrom = []hyperspikeiov1.WAFRulesSource{{Name: "waf-rules-patch", Key: "rules.conf", Stage: hyperspikeiov1.WAFAfterCRS}}

			Expect(r.observeWAFPlacement(ctx, g)).To(Succeed())
			current, err := r.upsertWAF(ctx, g)
			Expect(err).NotTo(HaveOccurred())
			Expect(current).To(BeTrue())
			cm := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, key, cm)).To(Succeed())
			Expect(metav1.IsControlledBy(cm, g)).To(BeTrue())
			Expect(cm.Data).To(HaveKey("after-00-waf-rules-patch.conf"))
			Expect(cm.Data[rules.SetupFile]).To(ContainSubstring("SecRuleEngine On"))
			hash := rules.Set(cm.Data).Hash()
			Expect(g.Status.WAF).To(Equal(&hyperspikeiov1.WAFStatus{
				Placement: hyperspikeiov1.WAFSidecar, Mode: hyperspikeiov1.WAFBlock,
				CRSVersion: rules.CRSVersion, RulesHash: hash,
			}))

			By("keeping the rules when an edit doesn't compile, and naming its source")
			bad := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "waf-rules-patch", Namespace: DEFAULT}, bad)).To(Succeed())
			bad.Data["rules.conf"] = `SecRule ARGS "@nope x" "id:1002,phase:1,deny"`
			Expect(k8sClient.Update(ctx, bad)).To(Succeed())
			current, err = r.upsertWAF(ctx, g)
			Expect(err).NotTo(HaveOccurred())
			Expect(current).To(BeFalse())
			c := condition()
			Expect(c.Status).To(Equal(metav1.ConditionFalse))
			Expect(c.Reason).To(Equal("InvalidRules"))
			Expect(c.Message).To(ContainSubstring("ConfigMap waf-rules-patch key rules.conf"))
			Expect(c.Message).To(ContainSubstring("the WAF keeps the rules it runs"))
			Expect(rec.Events).To(Receive(ContainSubstring("InvalidRules")))
			Expect(k8sClient.Get(ctx, key, cm)).To(Succeed())
			Expect(rules.Set(cm.Data).Hash()).To(Equal(hash), "the ConfigMap is as it was")
			Expect(g.Status.WAF.RulesHash).To(Equal(hash))
			_, err = r.upsertWAF(ctx, g)
			Expect(err).NotTo(HaveOccurred())
			Expect(rec.Events).NotTo(Receive(), "the event is sent once")

			By("reporting a missing source")
			g.Spec.WAF.RulesFrom[0].Key = "other.conf"
			_, err = r.upsertWAF(ctx, g)
			Expect(err).NotTo(HaveOccurred())
			Expect(condition().Reason).To(Equal("RulesSourceMissing"))
			Expect(condition().Message).To(ContainSubstring("has no key other.conf"))

			By("changing the mode without touching the pod")
			g.Spec.WAF.RulesFrom = nil
			g.Spec.WAF.Mode = hyperspikeiov1.WAFDetect
			_, err = r.upsertWAF(ctx, g)
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, key, cm)).To(Succeed())
			Expect(cm.Data[rules.SetupFile]).To(ContainSubstring("SecRuleEngine DetectionOnly"))
			Expect(g.Status.WAF.Mode).To(Equal(hyperspikeiov1.WAFDetect))

			g.Spec.WAF.Enabled = false
			_, err = r.upsertWAF(ctx, g)
			Expect(err).NotTo(HaveOccurred())
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, &corev1.ConfigMap{}))).To(BeTrue())
			Expect(condition()).To(BeNil())
			Expect(g.Status.WAF).To(BeNil())
		})

		It("says what the WAF runs while the first rule set is invalid", func() {
			userRules("waf-rules-bad", `SecRule ARGS "@nope x" "id:1003,phase:1,deny"`)
			g.Spec.WAF.RulesFrom = []hyperspikeiov1.WAFRulesSource{{Name: "waf-rules-bad", Key: "rules.conf", Stage: hyperspikeiov1.WAFBeforeCRS}}
			current, err := r.upsertWAF(ctx, g)
			Expect(err).NotTo(HaveOccurred())
			Expect(current).To(BeFalse())
			Expect(condition().Message).To(ContainSubstring("in Detect mode until they are fixed"))
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, &corev1.ConfigMap{}))).To(BeTrue())
		})

		It("reports the rules the WAF runs, and whether a change has reached it", func() {
			current, err := r.upsertWAF(ctx, g)
			Expect(err).NotTo(HaveOccurred())
			Expect(r.observeWAF(ctx, g, current)).To(BeZero(), "the pod's readiness is watched")
			Expect(condition().Reason).To(Equal("Unavailable"))

			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: name + "-0", Namespace: DEFAULT},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: wafContainer, Image: "forge-waf"}}},
			}
			Expect(k8sClient.Create(ctx, pod)).To(Succeed())
			pod.Status.PodIP = "10.1.2.3"
			pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: wafContainer, Ready: true}}
			Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())

			loaded, asked := "0123456789abcdef", ""
			orig := wafLoadedRules
			DeferCleanup(func() { wafLoadedRules = orig })
			wafLoadedRules = func(_ context.Context, addr string) (string, error) {
				asked = addr
				return loaded, nil
			}
			Expect(r.observeWAF(ctx, g, current)).To(Equal(wafReloadCheck), "no event says the kubelet updated the volume")
			Expect(asked).To(Equal("10.1.2.3:9090"))
			Expect(condition().Status).To(Equal(metav1.ConditionTrue), "the old rules still protect the forge")
			Expect(condition().Reason).To(Equal("Reloading"))
			Expect(g.Status.WAF.LoadedRulesHash).To(Equal(loaded))

			loaded = g.Status.WAF.RulesHash
			Expect(r.observeWAF(ctx, g, current)).To(BeZero())
			Expect(condition().Reason).To(Equal("Loaded"))
			Expect(rec.Events).To(Receive(ContainSubstring("WAF in Detect mode")))

			wafLoadedRules = func(context.Context, string) (string, error) { return "", errors.New("connection refused") }
			Expect(r.observeWAF(ctx, g, current)).To(Equal(wafReloadCheck))
			Expect(condition().Reason).To(Equal("Unavailable"))
		})
	})

	Describe("StatefulSet", func() {
		const name = "waf-sts"
		key := types.NamespacedName{Name: name, Namespace: DEFAULT}
		It("adds the sidecar, and rolls the pod for it but not for a rule change", func() {
			newGitea(ctx, name)
			g := &hyperspikeiov1.Forge{}
			Expect(k8sClient.Get(ctx, key, g)).To(Succeed())
			DeferCleanup(func() {
				cleanup(ctx, &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: DEFAULT}})
				cleanup(ctx, g)
			})
			r := &ForgeReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Recorder: events.NewFakeRecorder(20)}
			Expect(r.upsertGiteaSts(ctx, g, "aaaa", nil)).To(Succeed())
			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, key, sts)).To(Succeed())
			Expect(sts.Spec.Template.Spec.Containers).To(HaveLen(2))
			before := sts.Spec.Template.Annotations[templateHashKey]

			g.Spec.WAF = waf()
			Expect(r.upsertGiteaSts(ctx, g, "aaaa", nil)).To(Succeed())
			Expect(k8sClient.Get(ctx, key, sts)).To(Succeed())
			Expect(containerNamed(sts.Spec.Template.Spec.Containers, wafContainer)).NotTo(BeNil())
			Expect(sts.Spec.Template.Annotations[templateHashKey]).NotTo(Equal(before))

			rv := sts.ResourceVersion
			g.Spec.WAF.Mode = hyperspikeiov1.WAFBlock
			g.Spec.WAF.ParanoiaLevel = 2
			Expect(r.upsertGiteaSts(ctx, g, "aaaa", nil)).To(Succeed())
			Expect(k8sClient.Get(ctx, key, sts)).To(Succeed())
			Expect(sts.ResourceVersion).To(Equal(rv))
		})
	})
})
