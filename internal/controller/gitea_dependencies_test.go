/*
Copyright 2024.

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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// mappedClient is a client whose RESTMapper serves only the kinds given.
type mappedClient struct {
	client.Client
	mapper meta.RESTMapper
}

func (c mappedClient) RESTMapper() meta.RESTMapper { return c.mapper }

// hidingMapper is a RESTMapper that doesn't serve one kind, as if its CRD
// weren't installed, and maps the rest as the mapper it wraps does.
type hidingMapper struct {
	meta.RESTMapper
	hidden schema.GroupKind
}

func (m hidingMapper) RESTMapping(gk schema.GroupKind, versions ...string) (*meta.RESTMapping, error) {
	if gk == m.hidden {
		return nil, &meta.NoKindMatchError{GroupKind: gk, SearchedVersions: versions}
	}
	return m.RESTMapper.RESTMapping(gk, versions...)
}

var _ = Describe("Forge dependencies", func() {
	var (
		mapper   *meta.DefaultRESTMapper
		recorder *events.FakeRecorder
		r        *ForgeReconciler
		gitea    *hyperv1.Forge
	)
	serve := func(gvk schema.GroupVersionKind) { mapper.Add(gvk, meta.RESTScopeNamespace) }
	readyReason := func() string {
		GinkgoHelper()
		c := meta.FindStatusCondition(gitea.Status.Conditions, conditionReady)
		Expect(c).NotTo(BeNil())
		return c.Reason
	}

	BeforeEach(func() {
		mapper = meta.NewDefaultRESTMapper(nil)
		recorder = events.NewFakeRecorder(10)
		r = &ForgeReconciler{Client: mappedClient{Client: k8sClient, mapper: mapper}, Recorder: recorder}
		gitea = &hyperv1.Forge{Spec: hyperv1.ForgeSpec{Valkey: true, TLS: true, Prometheus: true}}
	})

	It("reports the first missing operator in Ready, in order", func() {
		Expect(r.missingDependency(gitea)).To(BeTrue())
		Expect(readyReason()).To(Equal(reasonPostgresOperatorMissing))
		Expect(meta.FindStatusCondition(gitea.Status.Conditions, conditionDatabaseReady).Reason).
			To(Equal(reasonPostgresOperatorMissing))

		serve(zalandoGVK)
		Expect(r.missingDependency(gitea)).To(BeTrue())
		Expect(readyReason()).To(Equal(reasonValkeyOperatorMissing))
		Expect(meta.FindStatusCondition(gitea.Status.Conditions, conditionCacheReady).Reason).
			To(Equal(reasonValkeyOperatorMissing))

		serve(valkeyGVK)
		Expect(r.missingDependency(gitea)).To(BeTrue())
		Expect(readyReason()).To(Equal(reasonCertManagerMissing))

		serve(certificateGVK)
		Expect(r.missingDependency(gitea)).To(BeFalse())
	})

	It("marks every missing operator on its own condition", func() {
		Expect(r.missingDependency(gitea)).To(BeTrue())
		Expect(readyReason()).To(Equal(reasonPostgresOperatorMissing))
		Expect(meta.FindStatusCondition(gitea.Status.Conditions, conditionCacheReady).Reason).
			To(Equal(reasonValkeyOperatorMissing))
	})

	It("clears an installed operator's reason while waiting on another", func() {
		Expect(r.missingDependency(gitea)).To(BeTrue())
		serve(zalandoGVK)
		serve(valkeyGVK)
		Expect(r.missingDependency(gitea)).To(BeTrue())
		Expect(readyReason()).To(Equal(reasonCertManagerMissing))
		for _, t := range []string{conditionDatabaseReady, conditionCacheReady} {
			c := meta.FindStatusCondition(gitea.Status.Conditions, t)
			Expect(c).NotTo(BeNil(), t)
			Expect(c.Reason).To(Equal("Provisioning"), t)
		}
	})

	It("waits on cert-manager for spec.ingress.certificate", func() {
		serve(zalandoGVK)
		gitea.Spec = hyperv1.ForgeSpec{Ingress: hyperv1.IngressSpec{Certificate: &hyperv1.CertificateIssuerSpec{}}}
		Expect(r.missingDependency(gitea)).To(BeTrue())
		Expect(readyReason()).To(Equal(reasonCertManagerMissing))
		Expect(meta.FindStatusCondition(gitea.Status.Conditions, conditionReady).Message).
			To(ContainSubstring("spec.ingress.certificate"))

		gitea.Spec.Ingress.ClassName = openShiftIngressClass
		Expect(r.missingDependency(gitea)).To(BeFalse())
	})

	It("doesn't wait on the Prometheus operator, but reports it in MonitoringReady", func() {
		serve(zalandoGVK)
		serve(valkeyGVK)
		serve(certificateGVK)
		Expect(r.missingDependency(gitea)).To(BeFalse())
		Expect(r.monitoringServed(gitea)).To(BeFalse())
		c := meta.FindStatusCondition(gitea.Status.Conditions, conditionMonitoringReady)
		Expect(c).NotTo(BeNil())
		Expect(c.Reason).To(Equal(reasonPrometheusOperatorMissing))
		Expect(recorder.Events).To(Receive(ContainSubstring(reasonPrometheusOperatorMissing)))
		Expect(r.monitoringServed(gitea)).To(BeFalse())
		Expect(recorder.Events).NotTo(Receive())

		serve(serviceMonitorGVK)
		Expect(r.monitoringServed(gitea)).To(BeTrue())
		Expect(meta.IsStatusConditionTrue(gitea.Status.Conditions, conditionMonitoringReady)).To(BeTrue())

		gitea.Spec.Prometheus = false
		Expect(r.monitoringServed(gitea)).To(BeFalse())
		Expect(meta.FindStatusCondition(gitea.Status.Conditions, conditionMonitoringReady)).To(BeNil())
	})

	It("remembers a missing kind for a while with a kindCache", func() {
		r.missingKinds = &kindCache{}
		Expect(r.kindServed(zalandoGVK)).To(BeFalse())
		serve(zalandoGVK)
		Expect(r.kindServed(zalandoGVK)).To(BeFalse(), "still remembered as missing")
		r.missingKinds.misses[zalandoGVK] = time.Now().Add(-missTTL)
		Expect(r.kindServed(zalandoGVK)).To(BeTrue())
	})

	It("checks the Postgres operator of spec.postgres.provider", func() {
		serve(zalandoGVK)
		gitea.Spec = hyperv1.ForgeSpec{Postgres: hyperv1.PostgresSpec{Provider: Cnpg}}
		Expect(r.missingDependency(gitea)).To(BeTrue())
		Expect(readyReason()).To(Equal(reasonPostgresOperatorMissing))
		serve(cnpgClusterGVK)
		Expect(r.missingDependency(gitea)).To(BeFalse())
	})

	It("ignores operators the spec doesn't ask for", func() {
		serve(zalandoGVK)
		gitea.Spec = hyperv1.ForgeSpec{}
		Expect(r.missingDependency(gitea)).To(BeFalse())
	})

	It("emits a warning only when an operator is newly missing", func() {
		serve(zalandoGVK)
		Expect(r.missingDependency(gitea)).To(BeTrue())
		Expect(recorder.Events).To(Receive(ContainSubstring(reasonValkeyOperatorMissing)))
		Expect(r.missingDependency(gitea)).To(BeTrue())
		Expect(recorder.Events).NotTo(Receive())

		// Another path rewriting Ready doesn't announce Valkey again.
		markReady(gitea, false, reasonMigrating, "migrating")
		Expect(r.missingDependency(gitea)).To(BeTrue())
		Expect(recorder.Events).NotTo(Receive())

		serve(valkeyGVK)
		Expect(r.missingDependency(gitea)).To(BeTrue())
		Expect(recorder.Events).To(Receive(ContainSubstring(reasonCertManagerMissing)))
	})
})
