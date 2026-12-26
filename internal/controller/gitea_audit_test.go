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
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

var _ = Describe("Audit log", func() {
	forge := func(image string, audit *hyperv1.AuditSpec) *hyperv1.Forge {
		f := &hyperv1.Forge{}
		f.Spec.Image = image
		f.Spec.Audit = audit
		return f
	}
	on := &hyperv1.AuditSpec{Enabled: true}

	It("writes Gitea's [audit] section, with Gitea's default retention", func() {
		cfg, ok := auditConfig(forge("gitea/gitea:28.5.0-rootless", on))
		Expect(ok).To(BeTrue())
		Expect(cfg).To(Equal("RECORD_OUTPUT=database\nRETENTION_DAYS=30"))

		cfg, ok = auditConfig(forge("gitea/gitea:28.5.0-rootless", &hyperv1.AuditSpec{Enabled: true, RetentionDays: new(int32(0))}))
		Expect(ok).To(BeTrue())
		Expect(cfg).To(HaveSuffix("RETENTION_DAYS=0"), "0 keeps events forever")
	})

	It("writes nothing when off, or on Forgejo", func() {
		for _, f := range []*hyperv1.Forge{
			forge("gitea/gitea:28.5.0-rootless", nil),
			forge("gitea/gitea:28.5.0-rootless", &hyperv1.AuditSpec{}),
			forge("codeberg.org/forgejo/forgejo:17.0.5-rootless", on),
		} {
			_, ok := auditConfig(f)
			Expect(ok).To(BeFalse())
		}
	})

	DescribeTable("reports AuditReady",
		func(f *hyperv1.Forge, status metav1.ConditionStatus, reason string) {
			markAudit(f)
			c := meta.FindStatusCondition(f.Status.Conditions, conditionAuditReady)
			Expect(c).NotTo(BeNil())
			Expect(c.Status).To(Equal(status))
			Expect(c.Reason).To(Equal(reason))
		},
		Entry("Native on Gitea 28", forge("gitea/gitea:28.5.0-rootless", on), metav1.ConditionTrue, "Native"),
		Entry("Unsupported on Gitea 1.27", forge("gitea/gitea:1.27.3-rootless", on), metav1.ConditionFalse, "Unsupported"),
		Entry("Unsupported on Forgejo", forge("codeberg.org/forgejo/forgejo:17.0.5-rootless", on),
			metav1.ConditionFalse, "Unsupported"),
		Entry("from the API's version for a tag that names none", func() *hyperv1.Forge {
			f := forge("gitea/gitea:nightly-rootless", on)
			f.Status.Version = "28.6.0+dev-12-gabcdef"
			return f
		}(), metav1.ConditionTrue, "Native"),
		Entry("Unknown until then", forge("gitea/gitea:nightly-rootless", on), metav1.ConditionUnknown, "UnknownVersion"),
	)

	It("removes AuditReady with spec.audit, and owns [audit]'s keys only with it", func() {
		f := forge("gitea/gitea:28.5.0-rootless", on)
		markAudit(f)
		Expect(ownedKey(f, auditSection, "RECORD_OUTPUT")).NotTo(BeEmpty())
		Expect(ownedKey(f, auditSection, "RETENTION_DAYS")).NotTo(BeEmpty())

		f.Spec.Audit = nil
		markAudit(f)
		Expect(meta.FindStatusCondition(f.Status.Conditions, conditionAuditReady)).To(BeNil())
		Expect(ownedKey(f, auditSection, "RECORD_OUTPUT")).To(BeEmpty())
	})
})
