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
	"net/netip"
	"strconv"
	"strings"

	certv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

const (
	// roleWAF labels the WAF Deployment's pods by what they are.
	roleWAF = "waf"
	// wafDefaultReplicas is spec.waf.replicas' default: one pod can roll
	// or be evicted while the other serves.
	wafDefaultReplicas = 2
	// wafTLSDir is where the WAF Deployment's pods find their certificate.
	wafTLSDir = "/etc/forge-waf/tls"
	// wafCADir is where they find the CA they verify the next hop with.
	wafCADir = "/etc/forge-waf/ca"
	// wafProxyLimit is how many proxies the forge reads X-Forwarded-For
	// through in Deployment placement: the WAF, Anubis and the ingress
	// controller. It stops at the first address outside the trusted
	// proxies, so a shorter chain is read correctly.
	wafProxyLimit = 3
)

// wafName is the name of the WAF Deployment's objects: its Deployment,
// Service, PodDisruptionBudget, Certificate, NetworkPolicy and
// ServiceMonitor.
func wafName(gitea *hyperv1.Forge) string {
	return gitea.Name + "-waf"
}

// wafCAName is the ConfigMap holding the forge's CA for the WAF's pods.
func wafCAName(gitea *hyperv1.Forge) string {
	return wafName(gitea) + "-ca"
}

// wafTLSSecret holds the WAF Service's certificate and key, from the
// forge's issuer. It isn't the forge's: the WAF never sees the forge's
// private key.
func wafTLSSecret(gitea *hyperv1.Forge) string {
	return wafName(gitea) + "-tls"
}

// wafSelector selects a Forge's WAF Deployment pods. It shares none of
// labels(): those select the forge's own pods.
func wafSelector(gitea *hyperv1.Forge) map[string]string {
	return map[string]string{
		appNameLabel:                "forge-waf",
		appInstanceLabel:            wafName(gitea),
		"app.kubernetes.io/part-of": Gitea,
	}
}

// wafPodLabels are the WAF Deployment's pods' labels: the selector, their
// role, and the Forge they serve.
func wafPodLabels(gitea *hyperv1.Forge) map[string]string {
	l := wafSelector(gitea)
	l[roleLabel] = roleWAF
	maps.Copy(l, forgeLabels(client.ObjectKeyFromObject(gitea)))
	return l
}

// wafUpstreams are where the WAF Deployment forwards: Anubis while bot
// protection is on, so the WAF comes first, with the forge's Service as
// the fallback the WAF takes itself while Anubis has no ready pod; the
// forge's Service alone otherwise. Whether Anubis is ready doesn't change
// the pod template, so an Anubis outage doesn't roll the WAF.
func wafUpstreams(gitea *hyperv1.Forge) (upstream, fallback string) {
	if !anubisEnabled(gitea) {
		return apiURL(gitea), ""
	}
	scheme := schemeHTTP
	if gitea.Spec.TLS {
		scheme = schemeHTTPS
	}
	return fmt.Sprintf("%s://%s.%s.svc", scheme, anubisName(gitea), gitea.Namespace), apiURL(gitea)
}

// wafDeploymentPod renders the WAF Deployment's pod template. With
// spec.tls it serves its own certificate for the <name>-waf Service and
// verifies the next hop with ca, the forge's CA, or the system roots when
// ca is empty. It reloads both when they change, so a renewal doesn't
// roll it.
func wafDeploymentPod(gitea *hyperv1.Forge, ca []byte, openShift bool) corev1.PodTemplateSpec {
	upstream, fallback := wafUpstreams(gitea)
	args := []string{"--upstream=" + upstream}
	if fallback != "" {
		args = append(args, "--fallback-upstream="+fallback)
	}
	var mounts []corev1.VolumeMount
	vols := wafVolumes(gitea)
	if gitea.Spec.TLS {
		args = append(args, "--tls-cert="+wafTLSDir+"/tls.crt", "--tls-key="+wafTLSDir+"/tls.key")
		mounts = append(mounts, corev1.VolumeMount{Name: tlsVolume, MountPath: wafTLSDir, ReadOnly: true})
		vols = append(vols, corev1.Volume{Name: tlsVolume, VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{SecretName: wafTLSSecret(gitea)},
		}})
		if len(ca) > 0 {
			args = append(args, "--upstream-ca="+wafCADir+"/"+caCertKey)
			mounts = append(mounts, corev1.VolumeMount{Name: "ca", MountPath: wafCADir, ReadOnly: true})
			vols = append(vols, corev1.Volume{Name: "ca", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: wafCAName(gitea)},
			}}})
		}
	}
	pod := corev1.PodSpec{
		// Its NetworkPolicy admits only ingressFrom, normally the ingress
		// controller's pods: trusting the pod CIDR keeps the X-Real-IP
		// they set, which Anubis reads, rather than replacing it with the
		// controller's address. A host-network controller connects from
		// a node address, which trustedProxies can add.
		Containers: []corev1.Container{wafContainerFor(gitea, args, mounts, gitea.Spec.WAF.PodCIDR)},
		Volumes:    vols,
		// The WAF needs neither the Kubernetes API nor other Services'
		// addresses.
		AutomountServiceAccountToken: new(false),
		EnableServiceLinks:           new(false),
		ImagePullSecrets:             gitea.Spec.ImagePullSecrets,
		TopologySpreadConstraints: []corev1.TopologySpreadConstraint{{
			MaxSkew:           1,
			TopologyKey:       "kubernetes.io/hostname",
			WhenUnsatisfiable: corev1.ScheduleAnyway,
			LabelSelector:     &metav1.LabelSelector{MatchLabels: wafSelector(gitea)},
		}},
	}
	applyRestricted(&pod, openShift)
	return corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{Labels: wafPodLabels(gitea)},
		Spec:       pod,
	}
}

// wafService has the forge Service's http port, on 443 with spec.tls, so
// the Ingress, HTTPRoute and BackendTLSPolicy name the same port whichever
// Service they point at, and the admin port Prometheus scrapes.
func wafService(gitea *hyperv1.Forge) []corev1.ServicePort {
	ports := anubisService(gitea)
	return append(ports, corev1.ServicePort{
		Name: wafMetricsPortName, Port: wafAdminPort,
		TargetPort: intstr.FromString(wafAdminPortName), Protocol: corev1.ProtocolTCP,
	})
}

// wafNetworkPolicy admits the ingress controller or Gateway to the WAF's
// pods while it is, or is about to be, what the Ingress or HTTPRoute
// targets, and the operator and Prometheus to its admin port. It lets the
// pods reach only cluster DNS and the next hops, Anubis and the forge.
func wafNetworkPolicy(gitea *hyperv1.Forge, operatorNamespace string, front frontends) *netv1.NetworkPolicy {
	var ingress []netv1.NetworkPolicyIngressRule
	if peers, _ := ingressPeers(gitea); front.waf && len(peers) > 0 {
		ingress = append(ingress, netv1.NetworkPolicyIngressRule{Ports: namedPort(httpPortName), From: peers})
	}
	var admin []netv1.NetworkPolicyPeer
	if operatorNamespace != "" {
		admin = append(admin, namespacePeer(operatorNamespace))
	}
	if gitea.Spec.Prometheus {
		admin = append(admin, metricsPeers(gitea)...)
	}
	if len(admin) > 0 {
		ingress = append(ingress, netv1.NetworkPolicyIngressRule{Ports: namedPort(wafAdminPortName), From: admin})
	}
	forge := giteaPodSelector(gitea)
	return &netv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: wafName(gitea), Namespace: gitea.Namespace, Labels: wafSelector(gitea)},
		Spec: netv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: wafSelector(gitea)},
			PolicyTypes: []netv1.PolicyType{netv1.PolicyTypeIngress, netv1.PolicyTypeEgress},
			Ingress:     ingress,
			Egress: []netv1.NetworkPolicyEgressRule{
				dnsEgressRule(),
				{To: []netv1.NetworkPolicyPeer{
					{PodSelector: &forge},
					{PodSelector: &metav1.LabelSelector{MatchLabels: anubisSelector(gitea)}},
				}, Ports: namedPort(httpPortName)},
			},
		},
	}
}

// wafPeer selects the WAF Deployment's pods, as a client of the next hop.
func wafPeer(gitea *hyperv1.Forge) netv1.NetworkPolicyPeer {
	return netv1.NetworkPolicyPeer{PodSelector: &metav1.LabelSelector{MatchLabels: wafSelector(gitea)}}
}

// wafSecurityKeys are the [security] settings wafSecurityConfig writes.
var wafSecurityKeys = []string{"REVERSE_PROXY_TRUSTED_PROXIES", "REVERSE_PROXY_LIMIT"}

// wafSecurityLeftover reports whether a [security] section holds the
// settings wafSecurityConfig writes, as it writes them, rather than the
// user's own REVERSE_PROXY_* settings.
func wafSecurityLeftover(body string) bool {
	var proxies, limit string
	for line := range strings.SplitSeq(body, "\n") {
		k, v, _ := strings.Cut(line, "=")
		switch strings.ToUpper(strings.TrimSpace(k)) {
		case wafSecurityKeys[0]:
			proxies = strings.TrimSpace(v)
		case wafSecurityKeys[1]:
			limit = strings.TrimSpace(v)
		}
	}
	cidr, ok := strings.CutSuffix(proxies, ",127.0.0.0/8,::1/128")
	if !ok || limit != strconv.Itoa(wafProxyLimit) {
		return false
	}
	_, err := netip.ParsePrefix(cidr)
	return err == nil
}

// wafSecurityConfig is what app.ini's [security] adds in Deployment
// placement: the forge reads the client's address from X-Forwarded-For
// sent from the pod CIDR, where the WAF, Anubis and the ingress controller
// connect from, rather than logging the WAF's. It starts once the
// Deployment serves, and stops as soon as spec.waf leaves Deployment
// placement, so that each switch rolls the forge's pod once: with the
// sidecar's removal, or its addition.
func wafSecurityConfig(gitea *hyperv1.Forge) string {
	if !wafRouted(gitea) || wafPlacement(gitea) != hyperv1.WAFDeployment || gitea.Spec.WAF.PodCIDR == "" {
		return ""
	}
	return fmt.Sprintf("REVERSE_PROXY_TRUSTED_PROXIES=%s,127.0.0.0/8,::1/128\nREVERSE_PROXY_LIMIT=%d",
		gitea.Spec.WAF.PodCIDR, wafProxyLimit)
}

// upsertWAFDeployment keeps the WAF's Deployment, Service,
// PodDisruptionBudget, Certificate, CA and ServiceMonitor while the WAF
// runs in Deployment placement, or still serves there after a switch, and
// deletes them otherwise. It runs after the Ingress and routes, so that
// they have moved off the WAF before it goes. Its NetworkPolicy goes with
// the Forge's other policies.
func (r *ForgeReconciler) upsertWAFDeployment(ctx context.Context, gitea *hyperv1.Forge) error {
	if !wafDeployed(gitea) {
		return r.deleteWAFDeployment(ctx, gitea)
	}
	var ca []byte
	if gitea.Spec.TLS {
		var err error
		if ca, err = r.getCACertificate(ctx, gitea); err != nil {
			return fmt.Errorf("waf: forge CA: %w", err)
		}
	}
	om := func(name string) metav1.ObjectMeta { return metav1.ObjectMeta{Name: name, Namespace: gitea.Namespace} }
	if len(ca) > 0 {
		cm := &corev1.ConfigMap{ObjectMeta: om(wafCAName(gitea))}
		if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, cm, func() error {
			cm.Labels = wafSelector(gitea)
			cm.Data = map[string]string{caCertKey: string(ca)}
			return controllerutil.SetControllerReference(gitea, cm, r.Scheme)
		}); err != nil {
			return fmt.Errorf("waf: CA ConfigMap: %w", err)
		}
	} else if err := r.deleteControlled(ctx, gitea, &corev1.ConfigMap{ObjectMeta: om(wafCAName(gitea))}, "ConfigMap"); err != nil {
		return err
	}
	if gitea.Spec.TLS {
		want := serviceCertificate(gitea, wafName(gitea), wafTLSSecret(gitea), wafSelector(gitea), r.clusterDomain(ctx, gitea))
		cert := &certv1.Certificate{ObjectMeta: om(want.Name)}
		if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, cert, func() error {
			cert.Labels = want.Labels
			cert.Spec = want.Spec
			return controllerutil.SetControllerReference(gitea, cert, r.Scheme)
		}); err != nil {
			return fmt.Errorf("waf: certificate: %w", err)
		}
	} else if err := r.deleteControlled(ctx, gitea, &certv1.Certificate{ObjectMeta: om(wafName(gitea))}, "Certificate"); err != nil {
		return err
	}

	tmpl := wafDeploymentPod(gitea, ca, r.OpenShift)
	if err := setTemplateHash(&tmpl); err != nil {
		return err
	}
	replicas := int32(wafDefaultReplicas)
	if n := gitea.Spec.WAF.Replicas; n != nil {
		replicas = *n
	}
	dep := &appsv1.Deployment{ObjectMeta: om(wafName(gitea))}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, dep, func() error {
		dep.Labels = wafSelector(gitea)
		dep.Spec.Replicas = &replicas
		dep.Spec.Selector = &metav1.LabelSelector{MatchLabels: wafSelector(gitea)}
		if templateChanged(&dep.Spec.Template, &tmpl) {
			dep.Spec.Template = tmpl
		}
		return controllerutil.SetControllerReference(gitea, dep, r.Scheme)
	}); err != nil {
		return fmt.Errorf("waf: deployment: %w", err)
	}

	svc := &corev1.Service{ObjectMeta: om(wafName(gitea))}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, svc, func() error {
		svc.Labels = wafSelector(gitea)
		svc.Spec.Selector = wafSelector(gitea)
		svc.Spec.Ports = wafService(gitea)
		return controllerutil.SetControllerReference(gitea, svc, r.Scheme)
	}); err != nil {
		return fmt.Errorf("waf: service: %w", err)
	}

	pdb := &policyv1.PodDisruptionBudget{ObjectMeta: om(wafName(gitea))}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, pdb, func() error {
		pdb.Labels = wafSelector(gitea)
		pdb.Spec.Selector = &metav1.LabelSelector{MatchLabels: wafSelector(gitea)}
		pdb.Spec.MaxUnavailable = new(intstr.FromInt32(1))
		return controllerutil.SetControllerReference(gitea, pdb, r.Scheme)
	}); err != nil {
		return fmt.Errorf("waf: pod disruption budget: %w", err)
	}

	if r.monitoringServed(gitea) && gitea.Spec.Prometheus {
		return r.applyServiceMonitor(ctx, gitea, wafName(gitea), wafSelector(gitea),
			[]monitoringv1.Endpoint{{Port: wafMetricsPortName, RelabelConfigs: forgeRelabel(gitea)}})
	}
	return r.deleteControlled(ctx, gitea, &monitoringv1.ServiceMonitor{ObjectMeta: om(wafName(gitea))}, "ServiceMonitor")
}

// deleteWAFDeployment deletes the WAF Deployment's objects.
func (r *ForgeReconciler) deleteWAFDeployment(ctx context.Context, gitea *hyperv1.Forge) error {
	om := metav1.ObjectMeta{Name: wafName(gitea), Namespace: gitea.Namespace}
	for _, o := range []struct {
		obj  client.Object
		kind string
	}{
		{&appsv1.Deployment{ObjectMeta: om}, "Deployment"},
		{&corev1.Service{ObjectMeta: om}, "Service"},
		{&policyv1.PodDisruptionBudget{ObjectMeta: om}, "PodDisruptionBudget"},
		{&certv1.Certificate{ObjectMeta: om}, "Certificate"},
		{&monitoringv1.ServiceMonitor{ObjectMeta: om}, "ServiceMonitor"},
		{&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: wafCAName(gitea), Namespace: gitea.Namespace}}, "ConfigMap"},
	} {
		if err := r.deleteControlled(ctx, gitea, o.obj, o.kind); err != nil {
			return err
		}
	}
	return nil
}

// wafForwardsToAnubis reports whether a WAF pod may still forward to
// Anubis: the WAF Deployment's template names it, or the Deployment hasn't
// finished rolling to a template that doesn't. Anubis stays until it
// doesn't, so turning Anubis off doesn't cut the WAF's requests off.
func (r *ForgeReconciler) wafForwardsToAnubis(ctx context.Context, gitea *hyperv1.Forge) (bool, error) {
	dep := &appsv1.Deployment{}
	err := r.Get(ctx, types.NamespacedName{Name: wafName(gitea), Namespace: gitea.Namespace}, dep)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("waf: deployment: %w", err)
	}
	for _, c := range dep.Spec.Template.Spec.Containers {
		for _, a := range c.Args {
			if strings.HasPrefix(a, "--upstream=") && strings.Contains(a, "//"+anubisName(gitea)+".") {
				return true, nil
			}
		}
	}
	if deploymentRolledOut(dep) {
		return false, nil
	}
	// An unfinished rollout matters only while there is an Anubis its old
	// pods may reach; without one, a WAF that never fronted Anubis would
	// bring Anubis's policies back on every rollout.
	err = r.Get(ctx, types.NamespacedName{Name: anubisName(gitea), Namespace: gitea.Namespace}, &appsv1.Deployment{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("anubis: deployment: %w", err)
	}
	return true, nil
}

// deploymentRolledOut reports whether every pod of dep runs its current
// template. status.replicas leaves out terminating pods, which can still
// be finishing a request through the old upstream, so terminatingReplicas
// must be zero too where the API server reports it (the
// DeploymentReplicaSetTerminatingReplicas feature).
func deploymentRolledOut(dep *appsv1.Deployment) bool {
	want := int32(1)
	if dep.Spec.Replicas != nil {
		want = *dep.Spec.Replicas
	}
	st := dep.Status
	if st.TerminatingReplicas != nil && *st.TerminatingReplicas > 0 {
		return false
	}
	return st.ObservedGeneration >= dep.Generation && st.UpdatedReplicas >= want && st.Replicas <= st.UpdatedReplicas
}
