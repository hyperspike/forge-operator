package controller

import (
	"context"
	"fmt"
	"net"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=create;delete;get;list;watch;update
// +kubebuilder:rbac:groups=cilium.io,resources=ciliumnetworkpolicies,verbs=create;delete;get;list;watch;update
// +kubebuilder:rbac:groups=node.k8s.io,resources=runtimeclasses,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch

// reasonHaganeUnreachable: spec.url names a Service in the cluster that a
// sandbox's policy can't allow: it doesn't exist, has no such port, or
// selects no pods.
const reasonHaganeUnreachable = "HaganeUnreachable"

// A scale set's sandbox is RunnerAgent, as an agent Runner's: the runner
// pod is the job's, since a one-job runner runs its job in the pod.

// haganeSandboxPolicyName is the egress policy of an agent scale set's
// pods.
func haganeSandboxPolicyName(s *hyperv1.HaganeRunnerScaleSet) string {
	return s.Name + "-sandbox"
}

// haganeSandboxDeadline is how long an agent scale set's pod may live: the
// job's maxDurationMinutes, plus the idle wait before it takes the job,
// which the reaper bounds by idleTimeout and a poll.
func haganeSandboxDeadline(s *hyperv1.HaganeRunnerScaleSet, settings haganeSettings) int64 {
	d := time.Duration(agentMaxDuration(s.Spec.Agent))*time.Minute + settings.idleTimeout + settings.poll
	return int64(d / time.Second)
}

// haganeJobTimeout is forgejo-runner's job timeout in an agent scale set:
// a minute under maxDurationMinutes, so the runner reports a job that runs
// too long as failed before the kubelet kills its pod.
func haganeJobTimeout(s *hyperv1.HaganeRunnerScaleSet) string {
	return fmt.Sprintf("%dm", agentMaxDuration(s.Spec.Agent)-1)
}

// sandboxHaganePod puts a runner pod of an agent scale set in its sandbox.
func sandboxHaganePod(s *hyperv1.HaganeRunnerScaleSet, settings haganeSettings, spec *corev1.PodSpec) {
	agent := s.Spec.Agent
	if agent == nil {
		return
	}
	spec.ActiveDeadlineSeconds = new(haganeSandboxDeadline(s, settings))
	spec.AutomountServiceAccountToken = new(false)
	spec.EnableServiceLinks = new(false)
	if agent.RuntimeClassName != "" {
		spec.RuntimeClassName = new(agent.RuntimeClassName)
	}
	if dns := sandboxDNSConfig(s.Namespace, agentClusterDomain(nil)); dns != nil {
		spec.DNSPolicy = corev1.DNSNone
		spec.DNSConfig = dns
	}
	if url := sandboxGatewayURL(agent, s.Namespace); url != "" {
		c := haganeRunnerContainer(spec)
		c.Env = append(c.Env, corev1.EnvVar{Name: modelGatewayEnv, Value: url})
	}
}

// clusterService is the Service a host in the cluster's domain names:
// name.namespace.svc, optionally followed by the domain.
func clusterService(host, domain string) (types.NamespacedName, bool) {
	host = strings.TrimSuffix(host, ".")
	parts := strings.SplitN(host, ".", 4)
	if len(parts) < 3 || parts[2] != "svc" || (len(parts) == 4 && parts[3] != domain) {
		return types.NamespacedName{}, false
	}
	return types.NamespacedName{Namespace: parts[1], Name: parts[0]}, true
}

// haganeSandboxPeers is how an agent scale set's pods reach the Hagane at
// spec.url: as its Service's pods, when the URL names one in the cluster;
// by address; or else by host name, which needs Cilium (hosts).
func (r *HaganeRunnerScaleSetReconciler) haganeSandboxPeers(ctx context.Context, s *hyperv1.HaganeRunnerScaleSet,
	domain string) ([]netv1.NetworkPolicyEgressRule, []forgeHost, *agentBlocked, error) {
	h, ok := urlHost(s.Spec.URL)
	if !ok {
		return nil, nil, &agentBlocked{reasonHaganeUnreachable, fmt.Sprintf("spec.url %q has no host", s.Spec.URL)}, nil
	}
	if key, ok := clusterService(h.host, domain); ok {
		svc := &corev1.Service{}
		if err := r.Get(ctx, key, svc); err != nil {
			return nil, nil, &agentBlocked{reasonHaganeUnreachable,
				fmt.Sprintf("the Hagane's Service %s can't be read: %v", key, err)}, nil
		}
		blocked := func(why string) ([]netv1.NetworkPolicyEgressRule, []forgeHost, *agentBlocked, error) {
			return nil, nil, &agentBlocked{reasonHaganeUnreachable, fmt.Sprintf("the Hagane's Service %s %s", key, why)}, nil
		}
		if !hasServicePort(svc, h.port) {
			return blocked(fmt.Sprintf("has no port %d", h.port))
		}
		if len(svc.Spec.Selector) == 0 {
			return blocked("has no selector, so its pods can't be allowed")
		}
		return []netv1.NetworkPolicyEgressRule{gatewayEgressRule(&hyperv1.ServicePortRef{Port: h.port}, svc)}, nil, nil, nil
	}
	if ip := net.ParseIP(h.host); ip != nil {
		bits := "/32"
		if ip.To4() == nil {
			bits = "/128"
		}
		return []netv1.NetworkPolicyEgressRule{{
			To:    []netv1.NetworkPolicyPeer{{IPBlock: &netv1.IPBlock{CIDR: ip.String() + bits}}},
			Ports: numberedPort(int(h.port)),
		}}, nil, nil, nil
	}
	return nil, []forgeHost{h}, nil, nil
}

func hasServicePort(svc *corev1.Service, port int32) bool {
	for _, p := range svc.Spec.Ports {
		if p.Port == port {
			return true
		}
	}
	return false
}

// ciliumServed reports whether the cluster serves CiliumNetworkPolicies.
func (r *HaganeRunnerScaleSetReconciler) ciliumServed() bool {
	if r.cilium != nil {
		return *r.cilium
	}
	return kindServed(r.RESTMapper(), ciliumNetworkPolicyGVK)
}

// syncHaganeSandbox writes the egress policy of an agent scale set's pods,
// or removes it from a scale set without agent. It runs before any pod
// starts, so none runs without its policy. A non-nil agentBlocked means the
// cluster can't give the sandbox, and the scale set must start no pods.
func (r *HaganeRunnerScaleSetReconciler) syncHaganeSandbox(ctx context.Context, s *hyperv1.HaganeRunnerScaleSet) (*agentBlocked, error) {
	name := haganeSandboxPolicyName(s)
	np := &netv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: s.Namespace}}
	cilium := r.ciliumServed()
	prune := func(objs ...client.Object) error {
		for _, obj := range objs {
			if err := r.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
				if client.IgnoreNotFound(err) != nil {
					return err
				}
				continue
			}
			if metav1.IsControlledBy(obj, s) {
				if err := client.IgnoreNotFound(r.Delete(ctx, obj)); err != nil {
					return err
				}
			}
		}
		return nil
	}
	pruneCilium := func() error {
		if !cilium {
			return nil
		}
		return prune(newCiliumNetworkPolicy(name, s.Namespace))
	}
	agent := s.Spec.Agent
	if agent == nil {
		if err := prune(np); err != nil {
			return nil, err
		}
		return nil, pruneCilium()
	}
	gateway, blocked, err := checkSandbox(ctx, r.Client, agent, s.Namespace,
		"the scale set's namespace, whose pods' template may give them a ServiceAccount that reads its keys")
	if err != nil || blocked != nil {
		return blocked, err
	}
	domain := agentClusterDomain(nil)
	rules, hosts, blocked, err := r.haganeSandboxPeers(ctx, s, domain)
	if err != nil || blocked != nil {
		return blocked, err
	}
	if gateway != nil {
		rules = append(rules, gatewayEgressRule(agent.Egress.ModelGateway, gateway))
	}
	rules = append(rules, cidrEgressRules(agent.Egress.CIDRs)...)
	selector := map[string]string{appNameLabel: haganeRunnerApp, haganeScaleSetLabel: s.Name}

	if cilium {
		sel := make(map[string]any, len(selector))
		for k, v := range selector {
			sel[k] = v
		}
		want := sandboxCiliumPolicy(name, s.Namespace, sel, agent.Egress.FQDNs, rules, hosts, domain)
		cnp := newCiliumNetworkPolicy(name, s.Namespace)
		if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, cnp, func() error {
			if cnp.GetResourceVersion() != "" && !metav1.IsControlledBy(cnp, s) {
				return fmt.Errorf("CiliumNetworkPolicy %s exists and doesn't belong to the scale set", name)
			}
			cnp.Object["spec"] = want.Object["spec"]
			return controllerutil.SetControllerReference(s, cnp, r.Scheme)
		}); err != nil {
			return nil, fmt.Errorf("sandbox CiliumNetworkPolicy: %w", err)
		}
		// Only now that the Cilium policy is in place.
		return nil, prune(np)
	}

	if len(agent.Egress.FQDNs) > 0 {
		return &agentBlocked{reasonCiliumRequired,
			"agent.egress.fqdns needs Cilium, which can allow host names; a NetworkPolicy can't"}, nil
	}
	if len(hosts) > 0 {
		return &agentBlocked{reasonCiliumRequired, fmt.Sprintf(
			"the pods reach the Hagane at %s, a host name a NetworkPolicy can't allow: point spec.url at its "+
				"Service in the cluster, or use Cilium", hosts[0].host)}, nil
	}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, np, func() error {
		if !np.CreationTimestamp.IsZero() && !metav1.IsControlledBy(np, s) {
			return fmt.Errorf("NetworkPolicy %s exists and doesn't belong to the scale set", name)
		}
		np.Spec = netv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: selector},
			PolicyTypes: []netv1.PolicyType{netv1.PolicyTypeEgress},
			Egress:      append([]netv1.NetworkPolicyEgressRule{dnsEgressRule()}, rules...),
		}
		return controllerutil.SetControllerReference(s, np, r.Scheme)
	}); err != nil {
		return nil, fmt.Errorf("sandbox NetworkPolicy: %w", err)
	}
	return nil, pruneCilium()
}
