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
	mcpPort     = 8080
	mcpPortName = "mcp"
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

// mcpURL is where clients in the cluster reach a Forge's MCP server.
func mcpURL(gitea *hyperv1.Forge) string {
	return fmt.Sprintf("http://%s.%s.svc%s", mcpName(gitea), gitea.Namespace, mcpPath)
}

// mcpSelector selects a Forge's MCP pods. It shares none of labels(): those
// select the forge's own pods, for its Service among others.
func mcpSelector(gitea *hyperv1.Forge) map[string]string {
	return map[string]string{
		"app.kubernetes.io/name":    "gitea-mcp",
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
	mounts := []corev1.VolumeMount{{Name: "tmp", MountPath: "/tmp"}}
	vols := []corev1.Volume{{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}}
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
			Path: "/healthz", Port: intstr.FromString(mcpPortName),
		}},
		PeriodSeconds: 10,
	}
	c := corev1.Container{
		Name:           "mcp",
		Image:          img,
		Args:           args,
		Ports:          []corev1.ContainerPort{{Name: mcpPortName, ContainerPort: mcpPort, Protocol: corev1.ProtocolTCP}},
		VolumeMounts:   mounts,
		ReadinessProbe: probe,
		LivenessProbe:  probe.DeepCopy(),
	}
	if spec.Resources != nil {
		c.Resources = *spec.Resources.DeepCopy()
	}
	pod := corev1.PodSpec{
		Containers: []corev1.Container{c},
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
		svc.Spec.Ports = []corev1.ServicePort{{
			Name: httpPortName, Port: 80, TargetPort: intstr.FromString(mcpPortName),
			Protocol: corev1.ProtocolTCP, AppProtocol: new(schemeHTTP),
		}}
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

// deleteMCP deletes the MCP server's Deployment, Service and CA. Its
// NetworkPolicy goes with the Forge's other policies.
func (r *ForgeReconciler) deleteMCP(ctx context.Context, gitea *hyperv1.Forge) error {
	om := func(name string) metav1.ObjectMeta { return metav1.ObjectMeta{Name: name, Namespace: gitea.Namespace} }
	if err := r.deleteControlled(ctx, gitea, &appsv1.Deployment{ObjectMeta: om(mcpName(gitea))}, "Deployment"); err != nil {
		return err
	}
	if err := r.deleteControlled(ctx, gitea, &corev1.Service{ObjectMeta: om(mcpName(gitea))}, "Service"); err != nil {
		return err
	}
	return r.deleteControlled(ctx, gitea, &corev1.ConfigMap{ObjectMeta: om(mcpCAName(gitea))}, "ConfigMap")
}
