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

	certv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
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

	hyperspikeiov1 "hyperspike.io/forge-operator/api/v1"
)

var _ = Describe("Forge MCP server", func() {
	ctx := context.Background()

	forge := func(name string) *hyperspikeiov1.Forge {
		g := &hyperspikeiov1.Forge{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: DEFAULT}}
		g.Spec.MCP = &hyperspikeiov1.ForgeMCPSpec{Enabled: true}
		return g
	}

	It("runs gitea-mcp in HTTP mode against the forge's Service, with no token", func() {
		g := forge("mcp-pod")
		pod := mcpPod(g, nil, false)
		c := pod.Spec.Containers[0]
		Expect(c.Image).To(Equal(defaultMCPImage))
		Expect(c.Command).To(Equal([]string{"/app/gitea-mcp"}), "the image has no ENTRYPOINT, only CMD")
		Expect(c.Args).To(Equal([]string{"-transport", "http", "-host", "http://mcp-pod.default.svc", "-port", "8080"}))
		Expect(c.Env).To(BeEmpty(), "the server holds no token; each request brings its own")
		Expect(c.ReadinessProbe.HTTPGet.Path).To(Equal("/healthz"))
		Expect(*c.SecurityContext.ReadOnlyRootFilesystem).To(BeTrue())
		Expect(c.VolumeMounts).To(ContainElement(HaveField("MountPath", "/tmp")), "the health check file")
		Expect(*pod.Spec.AutomountServiceAccountToken).To(BeFalse())

		g.Spec.TLS = true
		g.Spec.MCP.ReadOnly = true
		g.Spec.MCP.Image = "registry.internal/gitea-mcp:dev"
		pod = mcpPod(g, []byte("CA"), false)
		c = pod.Spec.Containers[0]
		Expect(c.Image).To(Equal("registry.internal/gitea-mcp:dev"))
		Expect(c.Args).To(ContainElements("https://mcp-pod.default.svc", "-read-only", "-ca-cert", mcpCADir+"/ca.crt"))
		Expect(pod.Spec.Volumes).To(ContainElement(HaveField("ConfigMap.Name", "mcp-pod-mcp-ca")))
		Expect(pod.Annotations).To(HaveKey("hyperspike.io/ca-hash"), "a new CA rolls the server")
	})

	It("puts anvil's TLS proxy in front of gitea-mcp with spec.tls, and keeps gitea-mcp on loopback", func() {
		g := forge("mcp-tls")
		g.Spec.TLS = true
		pod := mcpPod(g, nil, false)
		Expect(pod.Spec.Containers).To(HaveLen(2))
		mcp, proxy := pod.Spec.Containers[0], pod.Spec.Containers[1]

		Expect(mcp.Args).To(ContainElements("-bind", "127.0.0.1"))
		Expect(mcp.Ports).To(BeEmpty(), "only the proxy serves the pod's port")
		Expect(mcp.ReadinessProbe).To(BeNil())
		Expect(mcp.LivenessProbe.Exec.Command).To(Equal([]string{"/app/gitea-mcp", "-healthcheck"}))

		Expect(proxy.Image).To(Equal(anvilImage(g)))
		Expect(proxy.Args).To(Equal([]string{"tls-proxy", "-listen", ":8443", "-upstream", "http://127.0.0.1:8080",
			"-cert", mcpTLSDir + "/tls.crt", "-key", mcpTLSDir + "/tls.key"}))
		Expect(proxy.Ports).To(ConsistOf(corev1.ContainerPort{Name: mcpPortName, ContainerPort: 8443, Protocol: corev1.ProtocolTCP}))
		Expect(proxy.ReadinessProbe.HTTPGet.Scheme).To(Equal(corev1.URISchemeHTTPS))
		Expect(proxy.ReadinessProbe.HTTPGet.Path).To(Equal("/healthz"), "through the proxy to gitea-mcp")
		Expect(*proxy.SecurityContext.ReadOnlyRootFilesystem).To(BeTrue())
		Expect(pod.Spec.Volumes).To(ContainElement(HaveField("Secret.SecretName", "mcp-tls-mcp-tls")))
		Expect(pod.Annotations).To(BeEmpty(), "the proxy reloads a renewed certificate")

		Expect(mcpURL(g)).To(Equal("https://mcp-tls-mcp.default.svc/mcp"))
		cert := mcpCertificate(g, "cluster.example")
		Expect(cert.Spec.SecretName).To(Equal("mcp-tls-mcp-tls"))
		Expect(cert.Spec.DNSNames).To(ConsistOf("mcp-tls-mcp", "mcp-tls-mcp.default", "mcp-tls-mcp.default.svc",
			"mcp-tls-mcp.default.svc.cluster.example"))
	})

	It("labels its pods apart from the forge's, so the forge's Service and policies don't select them", func() {
		g := forge("mcp-labels")
		pods := k8slabels.Set(mcpPodLabels(g))
		forgePods, err := metav1.LabelSelectorAsSelector(new(giteaPodSelector(g)))
		Expect(err).NotTo(HaveOccurred())
		Expect(forgePods.Matches(pods)).To(BeFalse())
		Expect(k8slabels.SelectorFromSet(labels(g.Name)).Matches(pods)).To(BeFalse())
		Expect(pods).To(HaveKeyWithValue(roleLabel, roleMCP))
		Expect(pods).To(HaveKeyWithValue(instanceLabel, "mcp-labels"))
	})

	It("admits clientsFrom and the forge's runners, and lets the server reach only the forge and DNS", func() {
		g := forge("np")
		peer := namespacePeer("agents")
		g.Spec.MCP.ClientsFrom = []netv1.NetworkPolicyPeer{peer}
		p := mcpNetworkPolicy(g, forgeClients{runners: []string{"ci"}})
		Expect(p.Spec.PolicyTypes).To(ConsistOf(netv1.PolicyTypeIngress, netv1.PolicyTypeEgress))
		Expect(p.Spec.Ingress).To(HaveLen(1))
		Expect(p.Spec.Ingress[0].Ports[0].Port.String()).To(Equal(mcpPortName))
		Expect(p.Spec.Ingress[0].From).To(HaveLen(2))
		Expect(p.Spec.Ingress[0].From[0]).To(Equal(peer))
		Expect(p.Spec.Ingress[0].From[1].PodSelector.MatchLabels).To(HaveKeyWithValue(roleLabel, roleRunner))
		Expect(p.Spec.Egress).To(HaveLen(2))
		Expect(p.Spec.Egress[0]).To(Equal(dnsEgressRule()))
		Expect(*p.Spec.Egress[1].To[0].PodSelector).To(Equal(giteaPodSelector(g)))

		g.Spec.MCP.ClientsFrom = nil
		p = mcpNetworkPolicy(g, forgeClients{})
		Expect(p.Spec.Ingress).To(BeEmpty(), "a rule with no peers would admit everyone")
	})

	It("keeps the MCP policy without spec.networkPolicy, and has the forge admit the server", func() {
		g := forge("np")
		all := desiredNetworkPolicies(g, "", forgeClients{})
		Expect(all).To(HaveLen(1))
		Expect(all).To(HaveKey("np-mcp"))

		g.Spec.NetworkPolicy = &hyperspikeiov1.NetworkPolicySpec{Enabled: true}
		http := desiredNetworkPolicies(g, "", forgeClients{})["np"].Spec.Ingress[0]
		Expect(http.From).To(ContainElement(netv1.NetworkPolicyPeer{
			PodSelector: &metav1.LabelSelector{MatchLabels: mcpSelector(g)},
		}))

		g.Spec.MCP.Enabled = false
		all = desiredNetworkPolicies(g, "", forgeClients{})
		Expect(all).NotTo(HaveKey("np-mcp"))
		Expect(all["np"].Spec.Ingress[0].From).NotTo(ContainElement(netv1.NetworkPolicyPeer{
			PodSelector: &metav1.LabelSelector{MatchLabels: mcpSelector(g)},
		}))
	})

	It("creates the server's Deployment and Service, reports MCPReady, and deletes them when disabled", func() {
		const name = "mcp-reconcile"
		newGitea(ctx, name)
		g := &hyperspikeiov1.Forge{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: DEFAULT}, g)).To(Succeed())
		key := types.NamespacedName{Name: name + "-mcp", Namespace: DEFAULT}
		DeferCleanup(func() {
			cleanup(ctx, &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: DEFAULT}})
			cleanup(ctx, &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: DEFAULT}})
			cleanup(ctx, g)
		})
		rec := events.NewFakeRecorder(20)
		r := &ForgeReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Recorder: rec}
		g.Spec.MCP = &hyperspikeiov1.ForgeMCPSpec{Enabled: true, Replicas: new(int32(2))}

		Expect(r.upsertMCP(ctx, g)).To(Succeed())
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
		Expect(metav1.IsControlledBy(dep, g)).To(BeTrue())
		Expect(*dep.Spec.Replicas).To(Equal(int32(2)))
		svc := &corev1.Service{}
		Expect(k8sClient.Get(ctx, key, svc)).To(Succeed())
		Expect(svc.Spec.Selector).To(Equal(mcpSelector(g)))
		Expect(svc.Spec.Ports[0].Port).To(Equal(int32(80)))
		c := meta.FindStatusCondition(g.Status.Conditions, conditionMCPReady)
		Expect(c).NotTo(BeNil())
		Expect(c.Status).To(Equal(metav1.ConditionFalse))
		Expect(c.Reason).To(Equal("Deploying"))

		rv := dep.ResourceVersion
		Expect(r.upsertMCP(ctx, g)).To(Succeed())
		Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
		Expect(dep.ResourceVersion).To(Equal(rv), "no write when unchanged")

		dep.Status.Replicas = 1
		dep.Status.AvailableReplicas = 1
		dep.Status.ReadyReplicas = 1
		Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())
		Eventually(func() bool {
			Expect(r.upsertMCP(ctx, g)).To(Succeed())
			return meta.IsStatusConditionTrue(g.Status.Conditions, conditionMCPReady)
		}).Should(BeTrue())
		Expect(rec.Events).To(Receive(ContainSubstring("MCP server mcp-reconcile-mcp is available at http://mcp-reconcile-mcp.default.svc/mcp")))

		g.Spec.MCP.ReadOnly = true
		Expect(r.upsertMCP(ctx, g)).To(Succeed())
		Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
		Expect(dep.Spec.Template.Spec.Containers[0].Args).To(ContainElement("-read-only"))

		g.Spec.MCP.Enabled = false
		Expect(r.upsertMCP(ctx, g)).To(Succeed())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, &appsv1.Deployment{}))).To(BeTrue())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, &corev1.Service{}))).To(BeTrue())
		Expect(meta.FindStatusCondition(g.Status.Conditions, conditionMCPReady)).To(BeNil())
	})

	It("requests the server's Certificate and serves HTTPS with spec.tls, and drops both without it", func() {
		const name = "mcp-reconcile-tls"
		newGitea(ctx, name)
		g := &hyperspikeiov1.Forge{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: DEFAULT}, g)).To(Succeed())
		key := types.NamespacedName{Name: name + "-mcp", Namespace: DEFAULT}
		g.Spec.TLS = true
		g.Spec.CertIssuer = "selfsigned"
		g.Spec.CertIssuerType = "ClusterIssuer"
		g.Spec.ClusterDomain = "cluster.local"
		g.Spec.MCP = &hyperspikeiov1.ForgeMCPSpec{Enabled: true}
		// The forge's own Certificate, not yet issued, so there is no CA to
		// copy.
		forgeCert := mcpCertificate(g, "cluster.local")
		forgeCert.Name, forgeCert.Spec.SecretName = name, name+"-tls"
		Expect(k8sClient.Create(ctx, forgeCert)).To(Succeed())
		DeferCleanup(func() {
			cleanup(ctx, &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: DEFAULT}})
			cleanup(ctx, &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: DEFAULT}})
			cleanup(ctx, &certv1.Certificate{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: DEFAULT}})
			cleanup(ctx, forgeCert)
			cleanup(ctx, g)
		})
		r := &ForgeReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Recorder: events.NewFakeRecorder(20)}

		Expect(r.upsertMCP(ctx, g)).To(Succeed())
		cert := &certv1.Certificate{}
		Expect(k8sClient.Get(ctx, key, cert)).To(Succeed())
		Expect(metav1.IsControlledBy(cert, g)).To(BeTrue())
		Expect(cert.Spec.IssuerRef.Name).To(Equal("selfsigned"))
		Expect(cert.Spec.IssuerRef.Kind).To(Equal("ClusterIssuer"))
		svc := &corev1.Service{}
		Expect(k8sClient.Get(ctx, key, svc)).To(Succeed())
		Expect(svc.Spec.Ports).To(HaveLen(1))
		Expect(svc.Spec.Ports[0].Port).To(Equal(int32(443)))
		Expect(*svc.Spec.Ports[0].AppProtocol).To(Equal("https"))
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
		Expect(dep.Spec.Template.Spec.Containers).To(HaveLen(2))

		g.Spec.TLS = false
		Expect(r.upsertMCP(ctx, g)).To(Succeed())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, &certv1.Certificate{}))).To(BeTrue())
		Expect(k8sClient.Get(ctx, key, svc)).To(Succeed())
		Expect(svc.Spec.Ports[0].Port).To(Equal(int32(80)))
		Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
		Expect(dep.Spec.Template.Spec.Containers).To(HaveLen(1))
	})
})
