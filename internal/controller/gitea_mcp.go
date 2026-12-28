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
	"fmt"
	"maps"

	certv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	cmetav1 "github.com/cert-manager/cert-manager/pkg/apis/meta/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;delete

// defaultMCPImage is the MCP server a Forge runs when spec.mcp.image is
// unset. gitea-mcp serves Forgejo too: everything an agent needs from an
// issue to a pull request works on Forgejo 17, and the tools Forgejo lacks
// an API for return a tool error (docs/design/software-factory-mcp.md).
const defaultMCPImage = "docker.gitea.com/gitea-mcp-server:1.14.0"

const (
	// mcpPort is the port gitea-mcp listens on in HTTP mode.
	mcpPort = 8080
	// mcpPortName names the port clients reach the MCP pods on: gitea-mcp's,
	// or with spec.tls the TLS proxy's, since gitea-mcp then listens on
	// loopback. The NetworkPolicies name it.
	mcpPortName = "mcp"
	// mcpTLSPort is where the TLS proxy in front of gitea-mcp listens.
	mcpTLSPort = 8443
	// mcpTLSDir is where the TLS proxy finds its certificate and key.
	mcpTLSDir = "/etc/gitea-mcp/tls"
	// mcpHealthPath answers gitea-mcp's probes, through the proxy with
	// spec.tls.
	mcpHealthPath = "/healthz"
	// mcpBinary is gitea-mcp in its image, which runs it with -healthcheck
	// as its own HEALTHCHECK.
	mcpBinary = "/app/gitea-mcp"
	// loopback is where gitea-mcp listens behind the TLS proxy.
	loopback = "127.0.0.1"
	// mcpPath is where gitea-mcp serves MCP; /healthz answers its probes.
	mcpPath = "/mcp"
	// roleMCP labels the MCP server's pods by what they are.
	roleMCP = "mcp"
	// mcpCADir is where the MCP server finds the forge's CA, for a Forge
	// with spec.tls.
	mcpCADir = "/etc/gitea-mcp/ca"
	// conditionMCPReady reports whether spec.mcp's server is available.
	conditionMCPReady = "MCPReady"
	// httpPortName names the HTTP port of the forge's pods and of the MCP
	// Service.
	httpPortName = "http"
	// mcpTransport is gitea-mcp's streamable HTTP transport.
	mcpTransport = "http"
	// appInstanceLabel is the recommended label naming an app's instance.
	appInstanceLabel = "app.kubernetes.io/instance"
	// appNameLabel is the recommended label naming an app.
	appNameLabel = "app.kubernetes.io/name"
	// tmpVolume is the writable /tmp of pods with a read-only root.
	tmpVolume = "tmp"
	// tmpDir is where tmpVolume is mounted.
	tmpDir = "/tmp"
	// tlsVolume holds a TLS proxy's certificate and key.
	tlsVolume = "tls"
)

func mcpEnabled(gitea *hyperv1.Forge) bool {
	return gitea.Spec.MCP != nil && gitea.Spec.MCP.Enabled
}

// mcpName is the name of a Forge's MCP Deployment, Service and
// NetworkPolicy.
func mcpName(gitea *hyperv1.Forge) string {
	return gitea.Name + "-mcp"
}

// mcpCAName is the ConfigMap holding the forge's CA for the MCP server.
func mcpCAName(gitea *hyperv1.Forge) string {
	return gitea.Name + "-mcp-ca"
}

// mcpTLSName is the Certificate, and its Secret's name less "-tls", of a
// Forge's MCP server with spec.tls.
func mcpTLSName(gitea *hyperv1.Forge) string {
	return mcpName(gitea)
}

// mcpTLSSecret holds the MCP server's certificate and key. It isn't the
// forge's: the proxy never sees the forge's private key.
func mcpTLSSecret(gitea *hyperv1.Forge) string {
	return mcpName(gitea) + "-tls"
}

// mcpURL is where clients in the cluster reach a Forge's MCP server: over
// HTTPS with spec.tls, as they reach the forge.
func mcpURL(gitea *hyperv1.Forge) string {
	scheme := schemeHTTP
	if gitea.Spec.TLS {
		scheme = schemeHTTPS
	}
	return fmt.Sprintf("%s://%s.%s.svc%s", scheme, mcpName(gitea), gitea.Namespace, mcpPath)
}

// mcpSelector selects a Forge's MCP pods. It shares none of labels(): those
// select the forge's own pods, for its Service among others.
func mcpSelector(gitea *hyperv1.Forge) map[string]string {
	return map[string]string{
		appNameLabel:                "gitea-mcp",
		appInstanceLabel:            mcpName(gitea),
		"app.kubernetes.io/part-of": Gitea,
	}
}

// mcpPodLabels are the MCP pods' labels: the selector, their role, and the
// Forge they serve.
func mcpPodLabels(gitea *hyperv1.Forge) map[string]string {
	l := mcpSelector(gitea)
	l[roleLabel] = roleMCP
	maps.Copy(l, forgeLabels(client.ObjectKeyFromObject(gitea)))
	return l
}

// mcpPod renders the MCP server's pod template. The server starts with no
// token: in stateless HTTP mode it uses each request's bearer token, and
// acts anonymously for requests without one. ca is the forge's CA, empty
// when the forge has no TLS or the server should trust the system roots.
//
// gitea-mcp can't serve TLS, so with spec.tls it listens on loopback and
// anvil's tls-proxy serves the pod's port in front of it, with the
// certificate cert-manager issues for the MCP Service. The proxy reloads a
// renewed certificate itself, so renewals don't roll the pods.
func mcpPod(gitea *hyperv1.Forge, ca []byte, openShift bool) corev1.PodTemplateSpec {
	spec := gitea.Spec.MCP
	img := spec.Image
	if img == "" {
		img = defaultImage(defaultMCPImage)
	}
	args := []string{"-transport", mcpTransport, "-host", apiURL(gitea), "-port", fmt.Sprint(mcpPort)}
	if spec.ReadOnly {
		args = append(args, "-read-only")
	}
	mounts := []corev1.VolumeMount{{Name: tmpVolume, MountPath: tmpDir}}
	vols := []corev1.Volume{{Name: tmpVolume, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}}
	annotations := map[string]string{}
	if len(ca) > 0 {
		args = append(args, "-ca-cert", mcpCADir+"/"+runnerCAKey)
		mounts = append(mounts, corev1.VolumeMount{Name: "ca", MountPath: mcpCADir, ReadOnly: true})
		vols = append(vols, corev1.Volume{Name: "ca", VolumeSource: corev1.VolumeSource{
			ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: mcpCAName(gitea)}},
		}})
		// The server reads the CA when it starts.
		annotations["hyperspike.io/ca-hash"] = shortHash(ca)
	}
	probe := &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
			Path: mcpHealthPath, Port: intstr.FromString(mcpPortName),
		}},
		PeriodSeconds: 10,
	}
	c := corev1.Container{
		Name:  "mcp",
		Image: img,
		// The image has no ENTRYPOINT, only CMD ["/app/gitea-mcp"], so
		// args alone would replace the binary and run "-transport".
		Command:        []string{mcpBinary},
		Args:           args,
		Ports:          []corev1.ContainerPort{{Name: mcpPortName, ContainerPort: mcpPort, Protocol: corev1.ProtocolTCP}},
		VolumeMounts:   mounts,
		ReadinessProbe: probe,
		LivenessProbe:  probe.DeepCopy(),
	}
	if spec.Resources != nil {
		c.Resources = *spec.Resources.DeepCopy()
	}
	containers := []corev1.Container{c}
	if gitea.Spec.TLS {
		containers = mcpBehindTLS(gitea, c, &vols)
	}
	pod := corev1.PodSpec{
		Containers: containers,
		Volumes:    vols,
		// The server needs neither the Kubernetes API nor other Services'
		// addresses.
		AutomountServiceAccountToken: new(false),
		EnableServiceLinks:           new(false),
		ImagePullSecrets:             gitea.Spec.ImagePullSecrets,
	}
	applyRestricted(&pod, openShift)
	return corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{Labels: mcpPodLabels(gitea), Annotations: annotations},
		Spec:       pod,
	}
}

// mcpBehindTLS moves gitea-mcp onto loopback, where only the pod reaches
// it, and puts anvil's tls-proxy on the pod's port in front of it. gitea-mcp
// keeps a liveness probe of its own, the -healthcheck its image runs, since
// the kubelet can't reach loopback.
func mcpBehindTLS(gitea *hyperv1.Forge, mcp corev1.Container, vols *[]corev1.Volume) []corev1.Container {
	mcp.Args = append(mcp.Args, "-bind", loopback)
	mcp.Ports = nil
	mcp.ReadinessProbe = nil
	mcp.LivenessProbe = &corev1.Probe{
		ProbeHandler:  corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{mcpBinary, "-healthcheck"}}},
		PeriodSeconds: 10,
	}
	*vols = append(*vols, corev1.Volume{Name: tlsVolume, VolumeSource: corev1.VolumeSource{
		Secret: &corev1.SecretVolumeSource{SecretName: mcpTLSSecret(gitea)},
	}})
	probe := &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
			Path: mcpHealthPath, Port: intstr.FromString(mcpPortName), Scheme: corev1.URISchemeHTTPS,
		}},
		PeriodSeconds: 10,
	}
	proxy := corev1.Container{
		Name:            tlsVolume,
		Image:           anvilImage(gitea),
		ImagePullPolicy: anvilPullPolicy(),
		Args: []string{"tls-proxy",
			"-listen", fmt.Sprintf(":%d", mcpTLSPort),
			"-upstream", fmt.Sprintf("http://%s:%d", loopback, mcpPort),
			"-cert", mcpTLSDir + "/tls.crt",
			"-key", mcpTLSDir + "/tls.key",
		},
		Ports:          []corev1.ContainerPort{{Name: mcpPortName, ContainerPort: mcpTLSPort, Protocol: corev1.ProtocolTCP}},
		VolumeMounts:   []corev1.VolumeMount{{Name: tlsVolume, MountPath: mcpTLSDir, ReadOnly: true}},
		ReadinessProbe: probe,
		LivenessProbe:  probe.DeepCopy(),
	}
	return []corev1.Container{mcp, proxy}
}

// mcpCertificate is the MCP Service's certificate, from the forge's issuer,
// so clients that trust the forge's CA trust it too.
func mcpCertificate(gitea *hyperv1.Forge, clusterDomain string) *certv1.Certificate {
	return serviceCertificate(gitea, mcpTLSName(gitea), mcpTLSSecret(gitea), mcpSelector(gitea), clusterDomain)
}

// serviceCertificate is the certificate, from the forge's issuer, of the
// Service name in the forge's namespace, written to secret.
func serviceCertificate(gitea *hyperv1.Forge, name, secret string, labels map[string]string, clusterDomain string) *certv1.Certificate {
	svc := name + "." + gitea.Namespace + ".svc"
	return &certv1.Certificate{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: gitea.Namespace, Labels: labels},
		Spec: certv1.CertificateSpec{
			CommonName: svc,
			SecretName: secret,
			IssuerRef:  cmetav1.IssuerReference{Name: gitea.Spec.CertIssuer, Kind: gitea.Spec.CertIssuerType},
			DNSNames:   []string{name, name + "." + gitea.Namespace, svc, svc + "." + clusterDomain},
		},
	}
}

// mcpNetworkPolicy admits spec.mcp.clientsFrom and the Forge's runner and
// job pods to the MCP server, and lets the server reach only the forge and
// cluster DNS. With no client to admit it admits no one.
func mcpNetworkPolicy(gitea *hyperv1.Forge, clients forgeClients) *netv1.NetworkPolicy {
	from := append([]netv1.NetworkPolicyPeer{}, gitea.Spec.MCP.ClientsFrom...)
	from = append(from, forgeClientPeer(gitea, roleRunner, clients.runners)...)
	var ingress []netv1.NetworkPolicyIngressRule
	// A rule without peers admits everyone.
	if len(from) > 0 {
		ingress = []netv1.NetworkPolicyIngressRule{{Ports: namedPort(mcpPortName), From: from}}
	}
	forge := giteaPodSelector(gitea)
	return &netv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: mcpName(gitea), Namespace: gitea.Namespace, Labels: mcpSelector(gitea)},
		Spec: netv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: mcpSelector(gitea)},
			PolicyTypes: []netv1.PolicyType{netv1.PolicyTypeIngress, netv1.PolicyTypeEgress},
			Ingress:     ingress,
			Egress: []netv1.NetworkPolicyEgressRule{
				dnsEgressRule(),
				{To: []netv1.NetworkPolicyPeer{{PodSelector: &forge}}, Ports: namedPort(httpPortName)},
			},
		},
	}
}

// upsertMCP keeps spec.mcp's server, or deletes it when disabled, and
// records MCPReady. The forge's CA, with spec.tls, goes in a ConfigMap
// rather than the server mounting the forge's TLS Secret, which holds the
// forge's private key.
func (r *ForgeReconciler) upsertMCP(ctx context.Context, gitea *hyperv1.Forge) error {
	if !mcpEnabled(gitea) {
		meta.RemoveStatusCondition(&gitea.Status.Conditions, conditionMCPReady)
		return r.deleteMCP(ctx, gitea)
	}
	var ca []byte
	if gitea.Spec.TLS {
		var err error
		if ca, err = r.getCACertificate(ctx, gitea); err != nil {
			return fmt.Errorf("mcp: forge CA: %w", err)
		}
	}
	if len(ca) > 0 {
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: mcpCAName(gitea), Namespace: gitea.Namespace}}
		if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, cm, func() error {
			cm.Labels = mcpSelector(gitea)
			cm.Data = map[string]string{runnerCAKey: string(ca)}
			return controllerutil.SetControllerReference(gitea, cm, r.Scheme)
		}); err != nil {
			return fmt.Errorf("mcp: CA ConfigMap: %w", err)
		}
	}

	if gitea.Spec.TLS {
		want := mcpCertificate(gitea, r.clusterDomain(ctx, gitea))
		cert := &certv1.Certificate{ObjectMeta: metav1.ObjectMeta{Name: want.Name, Namespace: want.Namespace}}
		if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, cert, func() error {
			cert.Labels = want.Labels
			cert.Spec = want.Spec
			return controllerutil.SetControllerReference(gitea, cert, r.Scheme)
		}); err != nil {
			return fmt.Errorf("mcp: certificate: %w", err)
		}
	} else if err := r.deleteControlled(ctx, gitea, &certv1.Certificate{
		ObjectMeta: metav1.ObjectMeta{Name: mcpTLSName(gitea), Namespace: gitea.Namespace}}, "Certificate"); err != nil {
		return err
	}

	tmpl := mcpPod(gitea, ca, r.OpenShift)
	if err := setTemplateHash(&tmpl); err != nil {
		return err
	}
	replicas := int32(1)
	if n := gitea.Spec.MCP.Replicas; n != nil {
		replicas = *n
	}
	dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: mcpName(gitea), Namespace: gitea.Namespace}}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, dep, func() error {
		dep.Labels = mcpSelector(gitea)
		dep.Spec.Replicas = &replicas
		dep.Spec.Selector = &metav1.LabelSelector{MatchLabels: mcpSelector(gitea)}
		if templateChanged(&dep.Spec.Template, &tmpl) {
			dep.Spec.Template = tmpl
		}
		return controllerutil.SetControllerReference(gitea, dep, r.Scheme)
	}); err != nil {
		return fmt.Errorf("mcp: deployment: %w", err)
	}

	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: mcpName(gitea), Namespace: gitea.Namespace}}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, svc, func() error {
		svc.Labels = mcpSelector(gitea)
		svc.Spec.Selector = mcpSelector(gitea)
		port := corev1.ServicePort{
			Name: httpPortName, Port: 80, TargetPort: intstr.FromString(mcpPortName),
			Protocol: corev1.ProtocolTCP, AppProtocol: new(schemeHTTP),
		}
		if gitea.Spec.TLS {
			port.Name, port.Port, port.AppProtocol = schemeHTTPS, 443, new(schemeHTTPS)
		}
		svc.Spec.Ports = []corev1.ServicePort{port}
		return controllerutil.SetControllerReference(gitea, svc, r.Scheme)
	}); err != nil {
		return fmt.Errorf("mcp: service: %w", err)
	}
	if len(ca) == 0 {
		// A forge whose TLS moved to a public CA, or that dropped TLS,
		// leaves no CA to keep.
		if err := r.deleteControlled(ctx, gitea, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: mcpCAName(gitea), Namespace: gitea.Namespace}}, "ConfigMap"); err != nil {
			return err
		}
	}

	// The Deployment is owned, so its pods becoming available requeue the
	// Forge.
	if dep.Status.AvailableReplicas == 0 {
		markGitea(gitea, conditionMCPReady, metav1.ConditionFalse, "Deploying", "waiting for the MCP server's pods")
		return nil
	}
	if !meta.IsStatusConditionTrue(gitea.Status.Conditions, conditionMCPReady) {
		r.Recorder.Eventf(gitea, nil, corev1.EventTypeNormal, "Running", "MCPUp",
			"MCP server %s is available at %s", mcpName(gitea), mcpURL(gitea))
	}
	markGitea(gitea, conditionMCPReady, metav1.ConditionTrue, "Available", "MCP server available at "+mcpURL(gitea))
	return nil
}

// deleteMCP deletes the MCP server's Deployment, Service, CA and
// Certificate. Its NetworkPolicy goes with the Forge's other policies.
func (r *ForgeReconciler) deleteMCP(ctx context.Context, gitea *hyperv1.Forge) error {
	om := func(name string) metav1.ObjectMeta { return metav1.ObjectMeta{Name: name, Namespace: gitea.Namespace} }
	if err := r.deleteControlled(ctx, gitea, &appsv1.Deployment{ObjectMeta: om(mcpName(gitea))}, "Deployment"); err != nil {
		return err
	}
	if err := r.deleteControlled(ctx, gitea, &corev1.Service{ObjectMeta: om(mcpName(gitea))}, "Service"); err != nil {
		return err
	}
	if err := r.deleteControlled(ctx, gitea, &certv1.Certificate{ObjectMeta: om(mcpTLSName(gitea))}, "Certificate"); err != nil {
		return err
	}
	return r.deleteControlled(ctx, gitea, &corev1.ConfigMap{ObjectMeta: om(mcpCAName(gitea))}, "ConfigMap")
}
