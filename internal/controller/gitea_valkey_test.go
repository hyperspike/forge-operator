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
	valkeyv1 "hyperspike.io/valkey-operator/api/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	hyperspikeiov1 "hyperspike.io/forge-operator/api/v1"
)

var _ = DescribeTable("Valkey certificate issuer",
	func(spec hyperspikeiov1.ForgeSpec, want *valkeyv1.IssuerRef) {
		Expect(valkeyIssuer(&hyperspikeiov1.Forge{Spec: spec})).To(Equal(want))
	},
	Entry("without an issuer", hyperspikeiov1.ForgeSpec{CertIssuerType: certv1.ClusterIssuerKind}, nil),
	Entry("with a namespaced issuer", hyperspikeiov1.ForgeSpec{CertIssuer: "ca", CertIssuerType: certv1.IssuerKind},
		&valkeyv1.IssuerRef{Name: "ca", Kind: certv1.IssuerKind}),
	Entry("defaults to a ClusterIssuer", hyperspikeiov1.ForgeSpec{CertIssuer: "ca"},
		&valkeyv1.IssuerRef{Name: "ca", Kind: certv1.ClusterIssuerKind}),
)

// envtest doesn't install the Valkey CRD, so these run against a fake client.
var _ = Describe("Forge Valkey", func() {
	ctx := context.Background()

	var (
		gitea *hyperspikeiov1.Forge
		vkKey = types.NamespacedName{Name: "cache-valkey", Namespace: DEFAULT}
	)

	BeforeEach(func() {
		gitea = &hyperspikeiov1.Forge{
			ObjectMeta: metav1.ObjectMeta{Name: "cache", Namespace: DEFAULT, UID: "cache-uid"},
			Spec:       hyperspikeiov1.ForgeSpec{Valkey: true, ClusterDomain: "cluster.north"},
		}
	})

	reconciler := func(objs ...client.Object) *ForgeReconciler {
		c := fake.NewClientBuilder().WithScheme(k8sClient.Scheme()).
			WithObjects(append([]client.Object{gitea}, objs...)...).Build()
		return &ForgeReconciler{Client: c, Scheme: k8sClient.Scheme(), Recorder: events.NewFakeRecorder(100),
			watched: map[string]bool{kindValkey: true}}
	}
	getValkey := func(r *ForgeReconciler) *valkeyv1.Valkey {
		GinkgoHelper()
		vk := &valkeyv1.Valkey{}
		Expect(r.Get(ctx, vkKey, vk)).To(Succeed())
		return vk
	}
	// existing is a Valkey made before volumePermissions was dropped and
	// the cluster domain passed on.
	existing := func() *valkeyv1.Valkey {
		vk := &valkeyv1.Valkey{
			ObjectMeta: metav1.ObjectMeta{Name: vkKey.Name, Namespace: DEFAULT},
			Spec:       valkeyv1.ValkeySpec{Shards: 3, VolumePermissions: true, ClusterDomain: "cluster.local"},
		}
		return vk
	}

	It("makes a Valkey that the restricted Pod Security level admits, in the cluster's domain", func() {
		r := reconciler()
		Expect(r.upsertValkey(ctx, gitea)).To(Succeed())
		vk := getValkey(r)
		Expect(vk.Spec.VolumePermissions).To(BeFalse(), "its init container runs as root")
		Expect(vk.Spec.ClusterDomain).To(Equal("cluster.north"))
		Expect(metav1.IsControlledBy(vk, gitea)).To(BeTrue())
	})

	It("puts right a Valkey it made before", func() {
		vk := existing()
		Expect(controllerutil.SetControllerReference(gitea, vk, k8sClient.Scheme())).To(Succeed())
		r := reconciler(vk)
		Expect(r.upsertValkey(ctx, gitea)).To(Succeed())
		vk = getValkey(r)
		Expect(vk.Spec.VolumePermissions).To(BeFalse())
		Expect(vk.Spec.ClusterDomain).To(Equal("cluster.north"))
		Expect(vk.Spec.Shards).To(Equal(int32(3)), "nothing else changes")
	})

	It("leaves a Valkey it doesn't control alone", func() {
		r := reconciler(existing())
		Expect(r.upsertValkey(ctx, gitea)).To(Succeed())
		vk := getValkey(r)
		Expect(vk.Spec.VolumePermissions).To(BeTrue())
		Expect(vk.Spec.ClusterDomain).To(Equal("cluster.local"))
	})
})
