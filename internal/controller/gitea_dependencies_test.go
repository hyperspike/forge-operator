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
		Expect(r.missingDependency(gitea)).To(BeTrue())
		Expect(readyReason()).To(Equal(reasonPrometheusOperatorMissing))

		serve(serviceMonitorGVK)
		Expect(r.missingDependency(gitea)).To(BeFalse())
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

		serve(valkeyGVK)
		Expect(r.missingDependency(gitea)).To(BeTrue())
		Expect(recorder.Events).To(Receive(ContainSubstring(reasonCertManagerMissing)))
	})
})
