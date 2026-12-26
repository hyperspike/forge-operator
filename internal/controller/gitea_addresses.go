package controller

import (
	"context"
	"net"
	"slices"

	netv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=gateways,verbs=get;list;watch

// maxForgeAddresses is status.addresses' MaxItems.
const maxForgeAddresses = 32

// observeAddresses sets status.addresses to where the forge's external
// host is served: the Ingress's load balancer, or the addresses of the
// Gateways in spec.gateway.parentRefs. An agent Runner's job pods are
// allowed the IPs among them, which a plain NetworkPolicy can't reach by
// host name. The Ingress is owned and the Gateways are watched, so a
// change to either reconciles the Forge again.
func (r *ForgeReconciler) observeAddresses(ctx context.Context, gitea *hyperv1.Forge) error {
	var addrs []hyperv1.ForgeAddress
	var err error
	switch {
	case gitea.Spec.Gateway != nil:
		addrs = r.gatewayAddresses(ctx, gitea)
	case gitea.Spec.Ingress.Host != "":
		if addrs, err = r.ingressAddresses(ctx, gitea); err != nil {
			return err
		}
	}
	gitea.Status.Addresses = normalizeAddresses(addrs)
	return nil
}

// ingressAddresses are the load balancer addresses of the Forge's Ingress.
func (r *ForgeReconciler) ingressAddresses(ctx context.Context, gitea *hyperv1.Forge) ([]hyperv1.ForgeAddress, error) {
	ing := &netv1.Ingress{}
	err := r.Get(ctx, client.ObjectKeyFromObject(gitea), ing)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var addrs []hyperv1.ForgeAddress
	for _, lb := range ing.Status.LoadBalancer.Ingress {
		if lb.IP != "" {
			addrs = append(addrs, hyperv1.ForgeAddress{Type: hyperv1.ForgeAddressIP, Value: lb.IP})
		}
		if lb.Hostname != "" {
			addrs = append(addrs, hyperv1.ForgeAddress{Type: hyperv1.ForgeAddressHostname, Value: lb.Hostname})
		}
	}
	return addrs, nil
}

// gatewayAddresses are the addresses the Gateways in spec.gateway.parentRefs
// report. A Gateway that can't be read, because it doesn't exist yet or is
// in a namespace the operator doesn't watch, adds none: its HTTPRoute
// reports that through GatewayReady.
func (r *ForgeReconciler) gatewayAddresses(ctx context.Context, gitea *hyperv1.Forge) []hyperv1.ForgeAddress {
	if !detectGatewayAPI(r.RESTMapper()).Gateway {
		return nil
	}
	var addrs []hyperv1.ForgeAddress
	for _, key := range gatewayKeys(gitea) {
		gw := &gwv1.Gateway{}
		if err := r.Get(ctx, key, gw); err != nil {
			log.FromContext(ctx).V(1).Info("reading a Gateway's addresses", "gateway", key, "error", err.Error())
			continue
		}
		for _, a := range gw.Status.Addresses {
			switch {
			case a.Type == nil || *a.Type == gwv1.IPAddressType:
				addrs = append(addrs, hyperv1.ForgeAddress{Type: hyperv1.ForgeAddressIP, Value: a.Value})
			case *a.Type == gwv1.HostnameAddressType:
				addrs = append(addrs, hyperv1.ForgeAddress{Type: hyperv1.ForgeAddressHostname, Value: a.Value})
			}
			// A NamedAddress, or an implementation's own type, means
			// nothing a NetworkPolicy can use.
		}
	}
	return addrs
}

// gatewayKeys are the Gateways spec.gateway.parentRefs name, without
// repeats.
func gatewayKeys(gitea *hyperv1.Forge) []types.NamespacedName {
	if gitea.Spec.Gateway == nil {
		return nil
	}
	var keys []types.NamespacedName
	for _, ref := range gitea.Spec.Gateway.ParentRefs {
		ref = withParentDefaults(ref)
		if string(*ref.Group) != gwv1.GroupName || string(*ref.Kind) != "Gateway" {
			continue
		}
		key := types.NamespacedName{Namespace: gitea.Namespace, Name: string(ref.Name)}
		if ref.Namespace != nil {
			key.Namespace = string(*ref.Namespace)
		}
		if !slices.Contains(keys, key) {
			keys = append(keys, key)
		}
	}
	return keys
}

// normalizeAddresses sorts addrs, IPs first, drops repeats and values that
// aren't what their type says, and keeps at most maxForgeAddresses.
func normalizeAddresses(addrs []hyperv1.ForgeAddress) []hyperv1.ForgeAddress {
	addrs = slices.DeleteFunc(addrs, func(a hyperv1.ForgeAddress) bool {
		isIP := net.ParseIP(a.Value) != nil
		return a.Value == "" || len(a.Value) > 253 || isIP != (a.Type == hyperv1.ForgeAddressIP)
	})
	slices.SortFunc(addrs, func(a, b hyperv1.ForgeAddress) int {
		if a.Type != b.Type {
			if a.Type == hyperv1.ForgeAddressIP {
				return -1
			}
			return 1
		}
		switch {
		case a.Value < b.Value:
			return -1
		case a.Value > b.Value:
			return 1
		}
		return 0
	})
	addrs = slices.Compact(addrs)
	if len(addrs) > maxForgeAddresses {
		addrs = addrs[:maxForgeAddresses]
	}
	if len(addrs) == 0 {
		return nil
	}
	return addrs
}

// gatewayParentsField indexes Forges by the Gateways spec.gateway.parentRefs
// name, as <namespace>/<name>.
const gatewayParentsField = ".spec.gateway.parentRefs.gateways"

func gatewayParents(obj client.Object) []string {
	forge, ok := obj.(*hyperv1.Forge)
	if !ok {
		return nil
	}
	keys := gatewayKeys(forge)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k.String())
	}
	return out
}

// gatewayForges enqueues the Forges whose spec.gateway.parentRefs name a
// Gateway.
func (r *ForgeReconciler) gatewayForges() handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, gw client.Object) []reconcile.Request {
		forges := &hyperv1.ForgeList{}
		key := client.ObjectKeyFromObject(gw).String()
		if err := r.List(ctx, forges, client.MatchingFields{gatewayParentsField: key}); err != nil {
			log.FromContext(ctx).Error(err, "listing the Forges behind a Gateway", "gateway", key)
			return nil
		}
		reqs := make([]reconcile.Request, 0, len(forges.Items))
		for i := range forges.Items {
			reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&forges.Items[i])})
		}
		return reqs
	})
}

// gatewayAddressesChanged passes Gateway creations, deletions and changes
// to status.addresses, the only part of a Gateway a Forge reads.
var gatewayAddressesChanged = predicate.Funcs{
	UpdateFunc: func(e event.UpdateEvent) bool {
		before, ok1 := e.ObjectOld.(*gwv1.Gateway)
		after, ok2 := e.ObjectNew.(*gwv1.Gateway)
		if !ok1 || !ok2 {
			return true
		}
		return !slices.EqualFunc(before.Status.Addresses, after.Status.Addresses,
			func(a, b gwv1.GatewayStatusAddress) bool {
				return a.Value == b.Value && ptrEqual(a.Type, b.Type)
			})
	},
}

func ptrEqual[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// forgeAddressesChanged passes Forge updates that change status.addresses,
// which an agent Runner's egress policy is built from.
var forgeAddressesChanged = predicate.Funcs{
	CreateFunc:  func(event.CreateEvent) bool { return false },
	DeleteFunc:  func(event.DeleteEvent) bool { return false },
	GenericFunc: func(event.GenericEvent) bool { return false },
	UpdateFunc: func(e event.UpdateEvent) bool {
		before, ok1 := e.ObjectOld.(*hyperv1.Forge)
		after, ok2 := e.ObjectNew.(*hyperv1.Forge)
		return ok1 && ok2 && !slices.Equal(before.Status.Addresses, after.Status.Addresses)
	},
}
