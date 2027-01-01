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
	"maps"
	"net"

	certv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	cmetav1 "github.com/cert-manager/cert-manager/pkg/apis/meta/v1"
	netv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

func haganePublicCert(h *hyperv1.Hagane) string { return h.Name + "-tls" }

// haganePublicCertSpec is the Certificate for Hagane's host from c's
// issuer, or nil when c names none: then the TLS Secret <name>-tls is the
// deployer's to provide.
func haganePublicCertSpec(h *hyperv1.Hagane, c *hyperv1.CertificateIssuerSpec) *certv1.CertificateSpec {
	if c == nil || c.Issuer == "" {
		return nil
	}
	kind := c.IssuerKind
	if kind == "" {
		kind = "ClusterIssuer"
	}
	spec := &certv1.CertificateSpec{
		SecretName: haganePublicCert(h),
		IssuerRef:  cmetav1.IssuerReference{Name: c.Issuer, Kind: kind},
	}
	if host := haganeHost(h); net.ParseIP(host) != nil {
		spec.IPAddresses = []string{host}
	} else {
		spec.DNSNames = []string{host}
	}
	if host := haganeRegistryHost(h); host != "" {
		spec.DNSNames = append(spec.DNSNames, host)
	}
	return spec
}

// haganeRegistryHost is spec.registry.host, if the registry has one.
func haganeRegistryHost(h *hyperv1.Hagane) string {
	if haganeRegistryOn(h) {
		return h.Spec.Registry.Host
	}
	return ""
}

// The registry door's paths: OCI's, and its token endpoint
// (Hagane's server.RegistryTokenPath).
const (
	registryPath      = "/v2/"
	registryTokenPath = "/api/registry/token"
)

// haganeRegistryIngressPaths send the registry's paths to the door: its
// own in a cell, serve in one pod.
func haganeRegistryIngressPaths(h *hyperv1.Hagane) []netv1.HTTPIngressPath {
	prefix, exact := netv1.PathTypePrefix, netv1.PathTypeExact
	door := netv1.IngressBackend{Service: &netv1.IngressServiceBackend{
		Name: haganeRegistryBackend(h), Port: netv1.ServiceBackendPort{Name: httpPortName}}}
	return []netv1.HTTPIngressPath{
		{Path: registryPath, PathType: &prefix, Backend: door},
		{Path: registryTokenPath, PathType: &exact, Backend: door},
	}
}

// haganeIngressSpec routes the host to Hagane's HTTP Service, over TLS
// with <name>-tls.
func haganeIngressSpec(h *hyperv1.Hagane) netv1.IngressSpec {
	class := h.Spec.Ingress.ClassName
	if class == "" {
		class = defaultIngressClass
	}
	prefix := netv1.PathTypePrefix
	host := haganeHost(h)
	paths := []netv1.HTTPIngressPath{{
		Path:     "/",
		PathType: &prefix,
		Backend: netv1.IngressBackend{Service: &netv1.IngressServiceBackend{
			Name: h.Name, Port: netv1.ServiceBackendPort{Name: httpPortName},
		}},
	}}
	if haganeRegistryOn(h) {
		paths = append(haganeRegistryIngressPaths(h), paths...)
	}
	spec := netv1.IngressSpec{
		IngressClassName: new(class),
		TLS:              []netv1.IngressTLS{{Hosts: []string{host}, SecretName: haganePublicCert(h)}},
		Rules: []netv1.IngressRule{{
			Host:             host,
			IngressRuleValue: netv1.IngressRuleValue{HTTP: &netv1.HTTPIngressRuleValue{Paths: paths}},
		}},
	}
	if rh := haganeRegistryHost(h); rh != "" {
		spec.TLS[0].Hosts = append(spec.TLS[0].Hosts, rh)
		spec.Rules = append(spec.Rules, netv1.IngressRule{
			Host:             rh,
			IngressRuleValue: netv1.IngressRuleValue{HTTP: &netv1.HTTPIngressRuleValue{Paths: haganeRegistryIngressPaths(h)}},
		})
	}
	return spec
}

// haganeHTTPRouteSpec routes the host to Hagane's HTTP Service.
func haganeHTTPRouteSpec(h *hyperv1.Hagane) gwv1.HTTPRouteSpec {
	gw := h.Spec.Gateway
	parents := make([]gwv1.ParentReference, len(gw.ParentRefs))
	for i, ref := range gw.ParentRefs {
		parents[i] = withParentDefaults(ref)
	}
	var hostnames []gwv1.Hostname
	if host := haganeHost(h); net.ParseIP(host) == nil {
		hostnames = []gwv1.Hostname{gwv1.Hostname(host)}
	}
	group, kind := gwv1.Group(""), gwv1.Kind("Service")
	port, weight := gwv1.PortNumber(80), int32(1)
	backend := func(svc string) []gwv1.HTTPBackendRef {
		return []gwv1.HTTPBackendRef{{BackendRef: gwv1.BackendRef{
			BackendObjectReference: gwv1.BackendObjectReference{
				Group: &group, Kind: &kind, Name: gwv1.ObjectName(svc), Port: &port,
			},
			Weight: &weight,
		}}}
	}
	pathType, path := gwv1.PathMatchPathPrefix, "/"
	rules := []gwv1.HTTPRouteRule{{
		Matches:     []gwv1.HTTPRouteMatch{{Path: &gwv1.HTTPPathMatch{Type: &pathType, Value: &path}}},
		BackendRefs: backend(h.Name),
	}}
	if haganeRegistryOn(h) {
		// The longest match wins, so the door's paths come before "/" on
		// every hostname; Hagane answers /v2/ only on the registry's own
		// host when it has one.
		exact, v2, token := gwv1.PathMatchExact, registryPath, registryTokenPath
		rules = append(rules, gwv1.HTTPRouteRule{
			Matches: []gwv1.HTTPRouteMatch{
				{Path: &gwv1.HTTPPathMatch{Type: &pathType, Value: &v2}},
				{Path: &gwv1.HTTPPathMatch{Type: &exact, Value: &token}},
			},
			BackendRefs: backend(haganeRegistryBackend(h)),
		})
		if rh := haganeRegistryHost(h); rh != "" && hostnames != nil {
			hostnames = append(hostnames, gwv1.Hostname(rh))
		}
	}
	return gwv1.HTTPRouteSpec{
		CommonRouteSpec: gwv1.CommonRouteSpec{ParentRefs: parents},
		Hostnames:       hostnames,
		Rules:           rules,
	}
}

// upsertHaganeExposure keeps the Ingress, or the HTTPRoute, and the public
// Certificate, and deletes the one the spec no longer asks for.
func (r *HaganeReconciler) upsertHaganeExposure(ctx context.Context, h *hyperv1.Hagane) error {
	ing := &netv1.Ingress{ObjectMeta: metav1.ObjectMeta{Name: h.Name, Namespace: h.Namespace}}
	route := &gwv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Name: h.Name, Namespace: h.Namespace}}
	cert := &certv1.Certificate{ObjectMeta: metav1.ObjectMeta{Name: haganePublicCert(h), Namespace: h.Namespace}}
	certKey := types.NamespacedName{Name: haganePublicCert(h), Namespace: h.Namespace}
	grant := newReferenceGrant(gatewayV1, certKey)
	var certificate *hyperv1.CertificateIssuerSpec
	switch {
	case h.Spec.Ingress != nil:
		certificate = h.Spec.Ingress.Certificate
		if err := r.deleteHaganeOwned(ctx, h, route, grant); err != nil {
			return err
		}
		if err := r.upsert(ctx, h, ing, haganeApp, func() error {
			if ing.Annotations == nil {
				ing.Annotations = map[string]string{}
			}
			maps.Copy(ing.Annotations, h.Spec.Ingress.Annotations)
			ing.Spec = haganeIngressSpec(h)
			return nil
		}); err != nil {
			return err
		}
	case h.Spec.Gateway != nil:
		certificate = h.Spec.Gateway.Certificate
		if err := r.deleteHaganeOwned(ctx, h, ing); err != nil {
			return err
		}
		if !kindServed(r.RESTMapper(), gatewayV1.WithKind("HTTPRoute")) {
			r.mark(h, conditionGatewayReady, metav1.ConditionFalse, reasonGatewayAPIMissing,
				"spec.gateway is set but the Gateway API HTTPRoute CRD (gateway.networking.k8s.io/v1) is not installed")
			return nil
		}
		if err := r.upsert(ctx, h, route, haganeApp, func() error {
			applyManagedAnnotations(route, h.Spec.Gateway.Annotations)
			route.Spec = haganeHTTPRouteSpec(h)
			return nil
		}); err != nil {
			return err
		}
		if spec, ok := secretReferenceGrantSpec(h.Spec.Gateway.ParentRefs, h.Namespace, haganePublicCert(h)); ok &&
			kindServed(r.RESTMapper(), gatewayV1.WithKind("ReferenceGrant")) {
			g := grant.(*gwv1.ReferenceGrant)
			if err := r.upsert(ctx, h, g, haganeApp, func() error {
				g.Spec = spec
				return nil
			}); err != nil {
				return err
			}
		} else if err := r.deleteHaganeOwned(ctx, h, grant); err != nil {
			return err
		}
		if status, reason, message := routesAccepted(h.Namespace, []routeStatus{{kind: "HTTPRoute", name: route.Name,
			generation: route.Generation, parents: route.Spec.ParentRefs, status: route.Status.RouteStatus}}); status != metav1.ConditionTrue {
			r.mark(h, conditionGatewayReady, metav1.ConditionFalse, reason, message)
		} else {
			r.mark(h, conditionGatewayReady, metav1.ConditionTrue, "Accepted", "the Gateways accepted the HTTPRoute for "+haganeURL(h))
		}
	}
	if spec := haganePublicCertSpec(h, certificate); spec != nil {
		return r.upsert(ctx, h, cert, haganeApp, func() error {
			cert.Spec = *spec
			return nil
		})
	}
	return r.deleteHaganeOwned(ctx, h, cert)
}

// deleteHaganeOwned deletes the objects h controls; others, and kinds the
// cluster doesn't serve, are left alone.
func (r *HaganeReconciler) deleteHaganeOwned(ctx context.Context, h *hyperv1.Hagane, objs ...client.Object) error {
	for _, obj := range objs {
		err := r.Get(ctx, client.ObjectKeyFromObject(obj), obj)
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			continue
		}
		if err != nil {
			return err
		}
		if metav1.IsControlledBy(obj, h) {
			if err := client.IgnoreNotFound(r.Delete(ctx, obj)); err != nil {
				return err
			}
		}
	}
	return nil
}
