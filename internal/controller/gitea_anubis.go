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
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"maps"

	certv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// defaultAnubisImage is the Anubis a Forge runs when
// spec.botProtection.anubis.image is unset.
const defaultAnubisImage = "ghcr.io/techarohq/anubis:v1.29.0"

const (
	// anubisPort is where Anubis serves, on loopback behind the TLS proxy
	// with spec.tls.
	anubisPort = 8923
	// anubisTLSPort is where the TLS proxy in front of Anubis listens.
	anubisTLSPort = 8443
	// anubisMetricsPort serves Anubis's metrics and /healthz.
	anubisMetricsPort = 9090
	// anubisMetricsPortName names the metrics port, which the probes use.
	anubisMetricsPortName = "metrics"
	// anubisHealthPath answers on the metrics port.
	anubisHealthPath = "/healthz"
	// anubisPolicyDir holds the policy, and the forge's routes that policies
	// can import.
	anubisPolicyDir = "/etc/anubis/policy"
	// anubisPolicyKey is the policy Anubis loads.
	anubisPolicyKey = "policy.yaml"
	// anubisForgeRulesKey holds the rules letting the forge's
	// non-browser routes through.
	anubisForgeRulesKey = "forge.yaml"
	// anubisDefaultPolicyKey is policyFrom's default key.
	anubisDefaultPolicyKey = "botPolicy.yaml"
	// anubisKeyDir holds the signing key.
	anubisKeyDir = "/etc/anubis/key"
	// anubisKeyKey is the signing key's Secret key: the hex of an ed25519
	// seed, which is what ED25519_PRIVATE_KEY_HEX_FILE reads.
	anubisKeyKey = "ed25519.hex" // #nosec G101 -- a key name, not a credential
	// anubisCADir holds the forge's CA, for a Forge with spec.tls.
	anubisCADir = "/etc/anubis/ca"
	// anubisTLSDir holds the TLS proxy's certificate and key.
	anubisTLSDir = "/etc/anubis/tls"
	// roleAnubis labels Anubis's pods by what they are.
	roleAnubis = "anubis"
	// conditionAnubisReady reports whether Anubis is available, and so
	// whether the forge's traffic goes through it.
	conditionAnubisReady = "AnubisReady"
)

// anubisForgeRules let through, unchallenged, the routes that non-browser
// clients use, which can't run a challenge's JavaScript: git over HTTP,
// LFS, the API (packages, Actions runners and Woodpecker included), the
// container registry, feeds, go get, and the OAuth2 and OpenID endpoints
// that other services call. Requests that match a rule skip every later
// rule.
const anubisForgeRules = `# The forge's routes for clients that can't run a challenge.
- name: forge-git-smart-http
  action: ALLOW
  path_regex: ^/[^/]+/[^/]+/(?:info/refs|git-upload-pack|git-receive-pack)$
- name: forge-git-lfs
  action: ALLOW
  path_regex: ^/[^/]+/[^/]+/info/lfs/
- name: forge-api
  action: ALLOW
  path_regex: ^/api/
- name: forge-container-registry
  action: ALLOW
  path_regex: ^/v2/
- name: forge-oauth2
  action: ALLOW
  path_regex: ^/(?:login/oauth/(?:access_token|userinfo|keys|introspect)|\.well-known/openid-configuration)$
- name: forge-oauth2-callback
  action: ALLOW
  path_regex: ^/user/oauth2/[^/]+/callback$
- import: (data)/clients/go-get.yaml
- import: (data)/apps/gitea-rss-feeds.yaml
`

// anubisDefaultPolicy is the operator's policy: the forge's routes, then
// Anubis's default rules and thresholds, with its in-memory store.
const anubisDefaultPolicy = `bots:
  - import: ` + anubisPolicyDir + "/" + anubisForgeRulesKey + `
  - import: (data)/meta/default-config.yaml
`

func anubisEnabled(gitea *hyperv1.Forge) bool {
	bp := gitea.Spec.BotProtection
	return bp != nil && bp.Anubis != nil && bp.Anubis.Enabled
}

// anubisServing is whether the forge's HTTP traffic goes through Anubis:
// once it is enabled and its pods are available, as observeAnubis found
// them. Until then the Ingress or HTTPRoute keeps sending traffic to the
// forge, so enabling Anubis doesn't take the forge offline.
func anubisServing(gitea *hyperv1.Forge) bool {
	return anubisEnabled(gitea) && meta.IsStatusConditionTrue(gitea.Status.Conditions, conditionAnubisReady)
}

// anubisName is the name of Anubis's Deployment, Service, ConfigMap,
// Certificate and NetworkPolicy.
func anubisName(gitea *hyperv1.Forge) string {
	return gitea.Name + "-anubis"
}

// anubisKeyName is the Secret holding Anubis's signing key.
func anubisKeyName(gitea *hyperv1.Forge) string {
	return anubisName(gitea) + "-key"
}

// anubisTLSSecret holds the TLS proxy's certificate and key. It isn't the
// forge's: the proxy never sees the forge's private key.
func anubisTLSSecret(gitea *hyperv1.Forge) string {
	return anubisName(gitea) + "-tls"
}

// frontendService is the Service the Ingress, HTTPRoute and
// BackendTLSPolicy send the forge's HTTP traffic to: the WAF Deployment's
// while it serves, so the WAF comes first, then Anubis's while it serves,
// the forge's otherwise. All name their HTTP port http.
func frontendService(gitea *hyperv1.Forge) string {
	if wafRouted(gitea) {
		return wafName(gitea)
	}
	if anubisServing(gitea) {
		return anubisName(gitea)
	}
	return gitea.Name
}

// anubisSelector selects a Forge's Anubis pods. It shares none of
// labels(): those select the forge's own pods.
func anubisSelector(gitea *hyperv1.Forge) map[string]string {
	return map[string]string{
		appNameLabel:                "anubis",
		appInstanceLabel:            anubisName(gitea),
		"app.kubernetes.io/part-of": Gitea,
	}
}

// anubisPodLabels are Anubis's pods' labels: the selector, their role, and
// the Forge they serve.
func anubisPodLabels(gitea *hyperv1.Forge) map[string]string {
	l := anubisSelector(gitea)
	l[roleLabel] = roleAnubis
	maps.Copy(l, forgeLabels(client.ObjectKeyFromObject(gitea)))
	return l
}

// anubisConfig is the data of Anubis's ConfigMap: the policy it loads, the
// forge's rules, and with spec.tls the forge's CA.
func anubisConfig(policy string, ca []byte) map[string]string {
	data := map[string]string{anubisPolicyKey: policy, anubisForgeRulesKey: anubisForgeRules}
	if len(ca) > 0 {
		data[caCertKey] = string(ca)
	}
	return data
}

// anubisPod renders Anubis's pod template. Anubis forwards what passes to
// the forge's Service, as the client sent it; it only allows redirects
// after a challenge to the forge's own host. config is its ConfigMap's
// data, whose hash rolls the pods, since Anubis reads its policy and the
// CA when it starts.
func anubisPod(gitea *hyperv1.Forge, config map[string]string, openShift bool) corev1.PodTemplateSpec {
	spec := gitea.Spec.BotProtection.Anubis
	img := spec.Image
	if img == "" {
		img = defaultImage(defaultAnubisImage)
	}
	bind := fmt.Sprintf(":%d", anubisPort)
	if gitea.Spec.TLS {
		bind = fmt.Sprintf("%s:%d", loopback, anubisPort)
	}
	env := []corev1.EnvVar{
		{Name: "BIND", Value: bind},
		{Name: "METRICS_BIND", Value: fmt.Sprintf(":%d", anubisMetricsPort)},
		{Name: "TARGET", Value: apiURL(gitea)},
		{Name: "POLICY_FNAME", Value: anubisPolicyDir + "/" + anubisPolicyKey},
		{Name: "ED25519_PRIVATE_KEY_HEX_FILE", Value: anubisKeyDir + "/" + anubisKeyKey},
		{Name: "REDIRECT_DOMAINS", Value: externalHost(gitea)},
		{Name: "SERVE_ROBOTS_TXT", Value: fmt.Sprint(spec.ServeRobotsTxt)},
	}
	configMap := corev1.LocalObjectReference{Name: anubisName(gitea)}
	vols := []corev1.Volume{
		{Name: tmpVolume, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		{Name: "policy", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
			LocalObjectReference: configMap,
			Items:                []corev1.KeyToPath{{Key: anubisPolicyKey, Path: anubisPolicyKey}, {Key: anubisForgeRulesKey, Path: anubisForgeRulesKey}},
		}}},
		{Name: "key", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: anubisKeyName(gitea)}}},
	}
	mounts := []corev1.VolumeMount{
		{Name: tmpVolume, MountPath: "/tmp"},
		{Name: "policy", MountPath: anubisPolicyDir, ReadOnly: true},
		{Name: "key", MountPath: anubisKeyDir, ReadOnly: true},
	}
	if _, ok := config[caCertKey]; ok {
		// Go reads the roots it verifies the forge with from SSL_CERT_FILE.
		env = append(env, corev1.EnvVar{Name: "SSL_CERT_FILE", Value: anubisCADir + "/" + caCertKey})
		vols = append(vols, corev1.Volume{Name: "ca", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
			LocalObjectReference: configMap,
			Items:                []corev1.KeyToPath{{Key: caCertKey, Path: caCertKey}},
		}}})
		mounts = append(mounts, corev1.VolumeMount{Name: "ca", MountPath: anubisCADir, ReadOnly: true})
	}
	probe := &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
			Path: anubisHealthPath, Port: intstr.FromString(anubisMetricsPortName),
		}},
		PeriodSeconds: 10,
	}
	c := corev1.Container{
		Name:  "anubis",
		Image: img,
		Env:   env,
		Ports: []corev1.ContainerPort{
			{Name: anubisMetricsPortName, ContainerPort: anubisMetricsPort, Protocol: corev1.ProtocolTCP},
		},
		VolumeMounts:   mounts,
		ReadinessProbe: probe,
		LivenessProbe:  probe.DeepCopy(),
	}
	if spec.Resources != nil {
		c.Resources = *spec.Resources.DeepCopy()
	}
	containers := []corev1.Container{c}
	if gitea.Spec.TLS {
		containers = append(containers, anubisTLSProxy(gitea, &vols))
	} else {
		containers[0].Ports = append(containers[0].Ports,
			corev1.ContainerPort{Name: httpPortName, ContainerPort: anubisPort, Protocol: corev1.ProtocolTCP})
	}
	pod := corev1.PodSpec{
		Containers: containers,
		Volumes:    vols,
		// Anubis needs neither the Kubernetes API nor other Services'
		// addresses.
		AutomountServiceAccountToken: new(false),
		EnableServiceLinks:           new(false),
		ImagePullSecrets:             gitea.Spec.ImagePullSecrets,
	}
	applyRestricted(&pod, openShift)
	return corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{
			Labels:      anubisPodLabels(gitea),
			Annotations: map[string]string{configHashKey: configHash(config)},
		},
		Spec: pod,
	}
}

// anubisTLSProxy is anvil's tls-proxy serving the pod's http port in front
// of Anubis on loopback. It passes requests through as they arrive:
// Anubis judges clients by the forwarding headers the ingress controller or
// Gateway set, and the forge needs the client's Host.
func anubisTLSProxy(gitea *hyperv1.Forge, vols *[]corev1.Volume) corev1.Container {
	*vols = append(*vols, corev1.Volume{Name: tlsVolume, VolumeSource: corev1.VolumeSource{
		Secret: &corev1.SecretVolumeSource{SecretName: anubisTLSSecret(gitea)},
	}})
	probe := &corev1.Probe{
		ProbeHandler:  corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromString(httpPortName)}},
		PeriodSeconds: 10,
	}
	return corev1.Container{
		Name:            tlsVolume,
		Image:           anvilImage(gitea),
		ImagePullPolicy: anvilPullPolicy(),
		Args: []string{"tls-proxy", "-passthrough",
			"-listen", fmt.Sprintf(":%d", anubisTLSPort),
			"-upstream", fmt.Sprintf("http://%s:%d", loopback, anubisPort),
			"-cert", anubisTLSDir + "/tls.crt",
			"-key", anubisTLSDir + "/tls.key",
		},
		Ports:          []corev1.ContainerPort{{Name: httpPortName, ContainerPort: anubisTLSPort, Protocol: corev1.ProtocolTCP}},
		VolumeMounts:   []corev1.VolumeMount{{Name: tlsVolume, MountPath: anubisTLSDir, ReadOnly: true}},
		ReadinessProbe: probe,
		LivenessProbe:  probe.DeepCopy(),
	}
}

// anubisService has the forge Service's http port, on 443 with spec.tls,
// so the Ingress, HTTPRoute and BackendTLSPolicy name the same port
// whichever Service they point at.
func anubisService(gitea *hyperv1.Forge) []corev1.ServicePort {
	port := corev1.ServicePort{
		Name: httpPortName, Port: 80, TargetPort: intstr.FromString(httpPortName),
		Protocol: corev1.ProtocolTCP, AppProtocol: new(schemeHTTP),
	}
	if gitea.Spec.TLS {
		port.Port, port.AppProtocol = 443, new(schemeHTTPS)
	}
	return []corev1.ServicePort{port}
}

// anubisCertificate is Anubis's Service's certificate, from the forge's
// issuer, so the Gateway's BackendTLSPolicy verifies it with the forge's
// CA.
func anubisCertificate(gitea *hyperv1.Forge, clusterDomain string) *certv1.Certificate {
	return serviceCertificate(gitea, anubisName(gitea), anubisTLSSecret(gitea), anubisSelector(gitea), clusterDomain)
}

// anubisNetworkPolicy admits the ingress controller or Gateway to Anubis
// while it is, or is about to be, what the Ingress or HTTPRoute targets,
// and the WAF's Deployment while it runs, since it forwards to Anubis.
// Its egress is open: a policy's store, such as Valkey, and its DNSBL
// lookups are wherever the policy says.
func anubisNetworkPolicy(gitea *hyperv1.Forge, front frontends) *netv1.NetworkPolicy {
	var from []netv1.NetworkPolicyPeer
	if peers, _ := ingressPeers(gitea); front.anubis {
		from = append(from, peers...)
	}
	if front.waf {
		from = append(from, wafPeer(gitea))
	}
	var ingress []netv1.NetworkPolicyIngressRule
	// A rule without peers admits everyone; with none to admit it admits
	// no one, as the forge's would.
	if len(from) > 0 {
		ingress = []netv1.NetworkPolicyIngressRule{{Ports: namedPort(httpPortName), From: from}}
	}
	return &netv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: anubisName(gitea), Namespace: gitea.Namespace, Labels: anubisSelector(gitea)},
		Spec: netv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: anubisSelector(gitea)},
			PolicyTypes: []netv1.PolicyType{netv1.PolicyTypeIngress},
			Ingress:     ingress,
		},
	}
}

// observeAnubis records AnubisReady from Anubis's Deployment before the
// reconcile builds anything from it, so the NetworkPolicies, Ingress and
// routes agree on whether traffic goes through Anubis. The Deployment is
// owned, so its pods becoming available requeue the Forge.
func (r *ForgeReconciler) observeAnubis(ctx context.Context, gitea *hyperv1.Forge) error {
	if !anubisEnabled(gitea) {
		meta.RemoveStatusCondition(&gitea.Status.Conditions, conditionAnubisReady)
		return nil
	}
	dep := &appsv1.Deployment{}
	err := r.Get(ctx, types.NamespacedName{Name: anubisName(gitea), Namespace: gitea.Namespace}, dep)
	if client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("anubis: deployment: %w", err)
	}
	if err != nil || dep.Status.AvailableReplicas == 0 || !metav1.IsControlledBy(dep, gitea) {
		markGitea(gitea, conditionAnubisReady, metav1.ConditionFalse, "Deploying",
			"waiting for Anubis's pods; traffic goes to the forge until they are available")
		return nil
	}
	if !meta.IsStatusConditionTrue(gitea.Status.Conditions, conditionAnubisReady) {
		r.Recorder.Eventf(gitea, nil, corev1.EventTypeNormal, "Running", "AnubisUp",
			"Anubis %s is available; the forge's HTTP traffic goes through it", anubisName(gitea))
	}
	markGitea(gitea, conditionAnubisReady, metav1.ConditionTrue, "Available",
		"the forge's HTTP traffic goes through Anubis "+anubisName(gitea))
	return nil
}

// anubisFronted is whether the forge's Ingress or HTTPRoute sends traffic
// to Anubis now, as the last reconcile that reached them left them.
func (r *ForgeReconciler) anubisFronted(ctx context.Context, gitea *hyperv1.Forge) (bool, error) {
	routed, err := r.routedFrontend(ctx, gitea)
	return routed == anubisName(gitea), err
}

// routedFrontend is the Service the forge's Ingress or HTTPRoute sends
// traffic to now, as the last reconcile that reached them left them, or
// empty without either.
func (r *ForgeReconciler) routedFrontend(ctx context.Context, gitea *hyperv1.Forge) (string, error) {
	key := types.NamespacedName{Name: gitea.Name, Namespace: gitea.Namespace}
	ing := &netv1.Ingress{}
	switch err := r.Get(ctx, key, ing); {
	case err == nil:
		for _, rule := range ing.Spec.Rules {
			if rule.HTTP == nil {
				continue
			}
			for _, p := range rule.HTTP.Paths {
				if p.Backend.Service != nil {
					return p.Backend.Service.Name, nil
				}
			}
		}
	case !apierrors.IsNotFound(err):
		return "", fmt.Errorf("ingress: %w", err)
	}
	route := &gwv1.HTTPRoute{}
	key.Name = gatewayRouteName(gitea)
	switch err := r.Get(ctx, key, route); {
	case err == nil:
		for _, rule := range route.Spec.Rules {
			for _, b := range rule.BackendRefs {
				return string(b.Name), nil
			}
		}
	case !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err):
		return "", fmt.Errorf("HTTPRoute: %w", err)
	}
	return "", nil
}

// anubisPolicy is the policy Anubis loads: policyFrom's, or the operator's.
// ok is false when policyFrom's ConfigMap or key is missing; AnubisReady
// then says so, keeping the status observeAnubis gave it, since Anubis
// pods already running keep serving with the policy they loaded.
func (r *ForgeReconciler) anubisPolicy(ctx context.Context, gitea *hyperv1.Forge) (policy string, ok bool, err error) {
	from := gitea.Spec.BotProtection.Anubis.PolicyFrom
	if from == nil {
		return anubisDefaultPolicy, true, nil
	}
	key := from.Key
	if key == "" {
		key = anubisDefaultPolicyKey
	}
	cm := &corev1.ConfigMap{}
	if err := r.Get(ctx, types.NamespacedName{Name: from.Name, Namespace: gitea.Namespace}, cm); err != nil {
		if !apierrors.IsNotFound(err) {
			return "", false, fmt.Errorf("anubis: policy ConfigMap: %w", err)
		}
		markPolicyNotFound(gitea, fmt.Sprintf("ConfigMap %s, named in spec.botProtection.anubis.policyFrom, doesn't exist", from.Name))
		return "", false, nil
	}
	policy, ok = cm.Data[key]
	if !ok {
		markPolicyNotFound(gitea, fmt.Sprintf("ConfigMap %s has no key %s for spec.botProtection.anubis.policyFrom", from.Name, key))
		return "", false, nil
	}
	return policy, true, nil
}

// markPolicyNotFound reports a missing policyFrom in AnubisReady, which
// stays True while Anubis's pods serve with the policy they loaded.
func markPolicyNotFound(gitea *hyperv1.Forge, message string) {
	status := metav1.ConditionFalse
	if meta.IsStatusConditionTrue(gitea.Status.Conditions, conditionAnubisReady) {
		status = metav1.ConditionTrue
		message += "; Anubis keeps the policy it loaded"
	}
	markGitea(gitea, conditionAnubisReady, status, "PolicyNotFound", message)
}

// newAnubisKey is a random ed25519 seed, hex-encoded.
func newAnubisKey() (string, error) {
	seed := make([]byte, 32)
	if _, err := rand.Read(seed); err != nil {
		return "", err
	}
	return hex.EncodeToString(seed), nil
}

// upsertAnubis keeps spec.botProtection.anubis's Deployment, Service,
// ConfigMap, signing key and, with spec.tls, Certificate, or deletes them
// when it is disabled. It runs after the Ingress and routes, so that on
// disabling they point back at the forge before Anubis goes. Its
// NetworkPolicy goes with the Forge's other policies.
func (r *ForgeReconciler) upsertAnubis(ctx context.Context, gitea *hyperv1.Forge) error {
	if !anubisEnabled(gitea) {
		// The WAF's Deployment, rolling to forward to the forge instead,
		// is owned, so its rollout finishing requeues the Forge.
		if waiting, err := r.wafForwardsToAnubis(ctx, gitea); err != nil || waiting {
			return err
		}
		return r.deleteAnubis(ctx, gitea)
	}
	policy, ok, err := r.anubisPolicy(ctx, gitea)
	if err != nil || !ok {
		// Without a policy the Deployment keeps the one it has, if any.
		return err
	}
	var ca []byte
	if gitea.Spec.TLS {
		if ca, err = r.getCACertificate(ctx, gitea); err != nil {
			return fmt.Errorf("anubis: forge CA: %w", err)
		}
	}
	key, err := newAnubisKey()
	if err != nil {
		return fmt.Errorf("anubis: signing key: %w", err)
	}
	// Created once and kept: a new key would void every passed challenge.
	if err := r.upsertSecret(ctx, gitea, anubisKeyName(gitea), map[string]string{anubisKeyKey: key}, true); err != nil {
		return fmt.Errorf("anubis: signing key: %w", err)
	}

	config := anubisConfig(policy, ca)
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: anubisName(gitea), Namespace: gitea.Namespace}}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, cm, func() error {
		cm.Labels = anubisSelector(gitea)
		cm.Data = config
		return controllerutil.SetControllerReference(gitea, cm, r.Scheme)
	}); err != nil {
		return fmt.Errorf("anubis: ConfigMap: %w", err)
	}

	if gitea.Spec.TLS {
		want := anubisCertificate(gitea, r.clusterDomain(ctx, gitea))
		cert := &certv1.Certificate{ObjectMeta: metav1.ObjectMeta{Name: want.Name, Namespace: want.Namespace}}
		if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, cert, func() error {
			cert.Labels = want.Labels
			cert.Spec = want.Spec
			return controllerutil.SetControllerReference(gitea, cert, r.Scheme)
		}); err != nil {
			return fmt.Errorf("anubis: certificate: %w", err)
		}
	} else if err := r.deleteControlled(ctx, gitea, &certv1.Certificate{
		ObjectMeta: metav1.ObjectMeta{Name: anubisName(gitea), Namespace: gitea.Namespace}}, "Certificate"); err != nil {
		return err
	}

	tmpl := anubisPod(gitea, config, r.OpenShift)
	if err := setTemplateHash(&tmpl); err != nil {
		return err
	}
	replicas := int32(1)
	if n := gitea.Spec.BotProtection.Anubis.Replicas; n != nil {
		replicas = *n
	}
	dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: anubisName(gitea), Namespace: gitea.Namespace}}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, dep, func() error {
		dep.Labels = anubisSelector(gitea)
		dep.Spec.Replicas = &replicas
		dep.Spec.Selector = &metav1.LabelSelector{MatchLabels: anubisSelector(gitea)}
		if templateChanged(&dep.Spec.Template, &tmpl) {
			dep.Spec.Template = tmpl
		}
		return controllerutil.SetControllerReference(gitea, dep, r.Scheme)
	}); err != nil {
		return fmt.Errorf("anubis: deployment: %w", err)
	}

	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: anubisName(gitea), Namespace: gitea.Namespace}}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, svc, func() error {
		svc.Labels = anubisSelector(gitea)
		svc.Spec.Selector = anubisSelector(gitea)
		svc.Spec.Ports = anubisService(gitea)
		return controllerutil.SetControllerReference(gitea, svc, r.Scheme)
	}); err != nil {
		return fmt.Errorf("anubis: service: %w", err)
	}
	return nil
}

// deleteAnubis deletes Anubis's Deployment, Service, ConfigMap, signing key
// and Certificate.
func (r *ForgeReconciler) deleteAnubis(ctx context.Context, gitea *hyperv1.Forge) error {
	om := metav1.ObjectMeta{Name: anubisName(gitea), Namespace: gitea.Namespace}
	for _, o := range []struct {
		obj  client.Object
		kind string
	}{
		{&appsv1.Deployment{ObjectMeta: om}, "Deployment"},
		{&corev1.Service{ObjectMeta: om}, "Service"},
		{&corev1.ConfigMap{ObjectMeta: om}, "ConfigMap"},
		{&certv1.Certificate{ObjectMeta: om}, "Certificate"},
		{&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: anubisKeyName(gitea), Namespace: gitea.Namespace}}, "Secret"},
	} {
		if err := r.deleteControlled(ctx, gitea, o.obj, o.kind); err != nil {
			return err
		}
	}
	return nil
}

// configMapRefsField indexes Forges by the user-owned ConfigMaps their spec
// references.
const configMapRefsField = ".spec.configMapRefs"

// giteaConfigMapRefs lists the ConfigMaps spec.botProtection.anubis.policyFrom
// and spec.waf.rulesFrom name.
func giteaConfigMapRefs(obj client.Object) []string {
	gitea, ok := obj.(*hyperv1.Forge)
	if !ok {
		return nil
	}
	refs := wafConfigMapRefs(gitea)
	if anubisEnabled(gitea) && gitea.Spec.BotProtection.Anubis.PolicyFrom != nil {
		refs = append(refs, gitea.Spec.BotProtection.Anubis.PolicyFrom.Name)
	}
	return refs
}
