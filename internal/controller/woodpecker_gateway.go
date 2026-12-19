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
	"net"
	"net/url"
	"strings"

	certv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// woodpeckerGatewayCertName names the Certificate for spec.gateway, and the
// Secret the Gateways' listeners reference.
func woodpeckerGatewayCertName(wp *hyperv1.Woodpecker) string {
	return wp.Name + "-gateway-tls"
}

// woodpeckerHost is url's host, lowercased as Gateway API hostnames must
// be, and whether url is https.
func woodpeckerHost(wp *hyperv1.Woodpecker) (host string, https bool, err error) {
	u, err := url.Parse(woodpeckerURL(wp))
	if err != nil {
		return "", false, err
	}
	return strings.ToLower(u.Hostname()), u.Scheme == "https", nil
}

// woodpeckerHTTPRouteSpec renders the HTTPRoute for spec.gateway, with the
// fields the API server defaults set so it compares equal to the live one.
// A url on an IP address gets no hostnames, which Gateway API doesn't
// allow: the route then matches every request on its listeners.
func woodpeckerHTTPRouteSpec(wp *hyperv1.Woodpecker, host string) gwv1.HTTPRouteSpec {
	gw := wp.Spec.Gateway
	parents := make([]gwv1.ParentReference, len(gw.ParentRefs))
	for i, ref := range gw.ParentRefs {
		parents[i] = withParentDefaults(ref)
	}
	var hostnames []gwv1.Hostname
	if net.ParseIP(host) == nil {
		hostnames = []gwv1.Hostname{gwv1.Hostname(host)}
	}
	group, kind := gwv1.Group(""), gwv1.Kind("Service")
	port, weight := gwv1.PortNumber(80), int32(1)
	pathType, path := gwv1.PathMatchPathPrefix, "/"
	return gwv1.HTTPRouteSpec{
		CommonRouteSpec: gwv1.CommonRouteSpec{ParentRefs: parents},
		Hostnames:       hostnames,
		Rules: []gwv1.HTTPRouteRule{{
			Matches: []gwv1.HTTPRouteMatch{{Path: &gwv1.HTTPPathMatch{Type: &pathType, Value: &path}}},
			BackendRefs: []gwv1.HTTPBackendRef{{BackendRef: gwv1.BackendRef{
				BackendObjectReference: gwv1.BackendObjectReference{
					Group: &group, Kind: &kind, Name: gwv1.ObjectName(wp.Name), Port: &port,
				},
				Weight: &weight,
			}}},
		}},
	}
}

// upsertWoodpeckerGateway keeps what spec.gateway asks for (the HTTPRoute,
// the Certificate and the ReferenceGrant), deletes what it no longer asks
// for, and sets GatewayReady.
func (r *WoodpeckerReconciler) upsertWoodpeckerGateway(ctx context.Context, wp *hyperv1.Woodpecker, git *hyperv1.Forge) error {
	gw := wp.Spec.Gateway
	certKey := types.NamespacedName{Name: woodpeckerGatewayCertName(wp), Namespace: wp.Namespace}
	route := &gwv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Name: wp.Name, Namespace: wp.Namespace}}
	cert := &certv1.Certificate{ObjectMeta: metav1.ObjectMeta{Name: certKey.Name, Namespace: certKey.Namespace}}
	grants := []client.Object{newReferenceGrant(gatewayV1, certKey), newReferenceGrant(gatewayV1beta1, certKey)}

	// Objects of kinds the cluster doesn't serve are skipped by deleteOwned,
	// so a Woodpecker that never set spec.gateway costs a few Gets.
	if gw == nil {
		meta.RemoveStatusCondition(&wp.Status.Conditions, conditionGatewayReady)
		return r.deleteOwned(ctx, wp, append([]client.Object{route, cert}, grants...)...)
	}
	host, https, err := woodpeckerHost(wp)
	if err != nil {
		return err
	}
	ready := &gatewayReadiness{}
	api := detectGatewayAPI(r.RESTMapper())

	// An http url has no listener certificate to request, as with the
	// Ingress.
	certificate := gw.Certificate
	if !https {
		certificate = nil
	}
	if err := r.reconcileWoodpeckerCertificate(ctx, wp, git, "spec.gateway.certificate", certificate, host,
		cert, api, ready); err != nil {
		return err
	}
	if !api.HTTPRoute {
		ready.missing("spec.gateway is set but the Gateway API HTTPRoute CRD (gateway.networking.k8s.io/v1) is not installed")
		r.setRouteCondition(wp, conditionGatewayReady, ready, "")
		return nil
	}
	if err := r.reconcileWoodpeckerReferenceGrant(ctx, wp, api, gw.ParentRefs, certificate != nil, certKey, ready); err != nil {
		return err
	}
	spec := woodpeckerHTTPRouteSpec(wp, host)
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, route, func() error {
		route.Labels = woodpeckerLabels(wp.Name)
		applyManagedAnnotations(route, gw.Annotations)
		route.Spec = spec
		return controllerutil.SetControllerReference(wp, route, r.Scheme)
	}); err != nil {
		return fmt.Errorf("HTTPRoute: %w", err)
	}
	if status, reason, message := routesAccepted(wp.Namespace, []routeStatus{{kind: "HTTPRoute", name: route.Name,
		generation: route.Generation, parents: route.Spec.ParentRefs, status: route.Status.RouteStatus}}); status != metav1.ConditionTrue {
		ready.pending(reason, message)
	}
	r.setRouteCondition(wp, conditionGatewayReady, ready, "the Gateways accepted the HTTPRoute for "+woodpeckerURL(wp))
	return nil
}
