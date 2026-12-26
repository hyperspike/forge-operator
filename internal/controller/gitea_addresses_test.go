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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// testLBIP is a load balancer address the specs report.
const testLBIP = "203.0.113.7"

// addrForge names the Forge, and its Ingress, in the address specs.
const addrForge = "addr"

var _ = Describe("Forge addresses", func() {
	ctx := context.Background()
	ip, hostname := hyperv1.ForgeAddressIP, hyperv1.ForgeAddressHostname
	createNamespace := func(ctx context.Context, name string) string {
		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx,
			&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}))).To(Succeed())
		return name
	}
	reconciler := func() *ForgeReconciler {
		return &ForgeReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Recorder: events.NewFakeRecorder(20)}
	}

	It("sorts IPs first, and drops repeats and values that aren't their type", func() {
		Expect(normalizeAddresses([]hyperv1.ForgeAddress{
			{Type: hostname, Value: "lb.example.net"},
			{Type: ip, Value: "203.0.113.9"},
			{Type: ip, Value: testLBIP},
			{Type: ip, Value: testLBIP},
			{Type: ip, Value: "not-an-ip"},
			{Type: hostname, Value: "198.51.100.1"},
			{Type: hostname, Value: ""},
		})).To(Equal([]hyperv1.ForgeAddress{
			{Type: ip, Value: testLBIP},
			{Type: ip, Value: "203.0.113.9"},
			{Type: hostname, Value: "lb.example.net"},
		}))
		Expect(normalizeAddresses(nil)).To(BeNil())
	})

	It("names each Gateway parentRef once, in the Forge's namespace unless another is given", func() {
		other := gwv1.Namespace("edge")
		route := gwv1.Kind("Service")
		f := &hyperv1.Forge{ObjectMeta: metav1.ObjectMeta{Name: addrForge, Namespace: "addr-ns"}}
		f.Spec.Gateway = &hyperv1.GatewaySpec{Host: "git.example.net", ParentRefs: []gwv1.ParentReference{
			{Name: "edge-gw"},
			{Name: "edge-gw", SectionName: new(gwv1.SectionName("https"))},
			{Name: "shared", Namespace: &other},
			{Name: "mesh", Kind: &route},
		}}
		Expect(gatewayParents(f)).To(Equal([]string{"addr-ns/edge-gw", "edge/shared"}))
	})

	It("reads the Ingress's load balancer, and nothing without a host", func() {
		ns := createNamespace(ctx, "addresses-ingress")
		f := &hyperv1.Forge{ObjectMeta: metav1.ObjectMeta{Name: addrForge, Namespace: ns}}
		f.Spec.Ingress.Host = "git.example.net"
		r := reconciler()
		Expect(r.observeAddresses(ctx, f)).To(Succeed())
		Expect(f.Status.Addresses).To(BeNil(), "no Ingress yet")

		pathType := netv1.PathTypePrefix
		ing := &netv1.Ingress{
			ObjectMeta: metav1.ObjectMeta{Name: addrForge, Namespace: ns},
			Spec: netv1.IngressSpec{Rules: []netv1.IngressRule{{Host: "git.example.net",
				IngressRuleValue: netv1.IngressRuleValue{HTTP: &netv1.HTTPIngressRuleValue{Paths: []netv1.HTTPIngressPath{{
					Path: "/", PathType: &pathType,
					Backend: netv1.IngressBackend{Service: &netv1.IngressServiceBackend{
						Name: addrForge, Port: netv1.ServiceBackendPort{Number: 3000}}},
				}}}}}}},
		}
		Expect(k8sClient.Create(ctx, ing)).To(Succeed())
		ing.Status.LoadBalancer.Ingress = []netv1.IngressLoadBalancerIngress{
			{IP: testLBIP}, {Hostname: "a1.elb.amazonaws.com"},
		}
		Expect(k8sClient.Status().Update(ctx, ing)).To(Succeed())

		Expect(r.observeAddresses(ctx, f)).To(Succeed())
		Expect(f.Status.Addresses).To(Equal([]hyperv1.ForgeAddress{
			{Type: ip, Value: testLBIP}, {Type: hostname, Value: "a1.elb.amazonaws.com"},
		}))

		f.Spec.Ingress.Host = ""
		Expect(r.observeAddresses(ctx, f)).To(Succeed())
		Expect(f.Status.Addresses).To(BeNil())
	})

	It("reads the addresses of the Gateways it is attached to", func() {
		ns := createNamespace(ctx, "addresses-gateway")
		gw := &gwv1.Gateway{
			ObjectMeta: metav1.ObjectMeta{Name: "edge-gw", Namespace: ns},
			Spec: gwv1.GatewaySpec{GatewayClassName: "cilium", Listeners: []gwv1.Listener{{
				Name: "https", Port: 443, Protocol: gwv1.HTTPSProtocolType}}},
		}
		Expect(k8sClient.Create(ctx, gw)).To(Succeed())
		named := gwv1.NamedAddressType
		gw.Status.Addresses = []gwv1.GatewayStatusAddress{
			{Value: "198.51.100.4"},
			{Type: new(gwv1.HostnameAddressType), Value: "gw.example.net"},
			{Type: &named, Value: "internal-pool"},
		}
		Expect(k8sClient.Status().Update(ctx, gw)).To(Succeed())

		f := &hyperv1.Forge{ObjectMeta: metav1.ObjectMeta{Name: addrForge, Namespace: ns}}
		f.Spec.Gateway = &hyperv1.GatewaySpec{Host: "git.example.net", ParentRefs: []gwv1.ParentReference{
			{Name: "edge-gw"}, {Name: "missing"},
		}}
		Expect(reconciler().observeAddresses(ctx, f)).To(Succeed())
		Expect(f.Status.Addresses).To(Equal([]hyperv1.ForgeAddress{
			{Type: ip, Value: "198.51.100.4"}, {Type: hostname, Value: "gw.example.net"},
		}), "a NamedAddress and a missing Gateway add nothing")
	})

	It("passes Gateway and Forge updates only when the addresses change", func() {
		before := &gwv1.Gateway{Status: gwv1.GatewayStatus{Addresses: []gwv1.GatewayStatusAddress{{Value: "198.51.100.4"}}}}
		after := before.DeepCopy()
		after.Status.Conditions = []metav1.Condition{{Type: "Programmed", Status: metav1.ConditionTrue}}
		Expect(gatewayAddressesChanged.Update(event.UpdateEvent{ObjectOld: before, ObjectNew: after})).To(BeFalse())
		after.Status.Addresses[0].Value = "198.51.100.5"
		Expect(gatewayAddressesChanged.Update(event.UpdateEvent{ObjectOld: before, ObjectNew: after})).To(BeTrue())

		var old, cur client.Object = &hyperv1.Forge{}, &hyperv1.Forge{}
		Expect(forgeAddressesChanged.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: cur})).To(BeFalse())
		cur.(*hyperv1.Forge).Status.Addresses = []hyperv1.ForgeAddress{{Type: ip, Value: testLBIP}}
		Expect(forgeAddressesChanged.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: cur})).To(BeTrue())
	})
})
