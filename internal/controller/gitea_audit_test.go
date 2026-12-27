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
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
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
			markAudit(f, nil)
			c := meta.FindStatusCondition(f.Status.Conditions, conditionAuditReady)
			Expect(c).NotTo(BeNil())
			Expect(c.Status).To(Equal(status))
			Expect(c.Reason).To(Equal(reason))
		},
		Entry("Native on Gitea 28", forge("gitea/gitea:28.5.0-rootless", on), metav1.ConditionTrue, "Native"),
		Entry("Unsupported on Gitea 1.27", forge("gitea/gitea:1.27.3-rootless", on), metav1.ConditionFalse, "Unsupported"),
		Entry("Pending on Forgejo until anvil reports", forge("codeberg.org/forgejo/forgejo:17.0.5-rootless", on),
			metav1.ConditionUnknown, "Pending"),
		Entry("from the API's version for a tag that names none", func() *hyperv1.Forge {
			f := forge("gitea/gitea:nightly-rootless", on)
			f.Status.Version = "28.6.0+dev-12-gabcdef"
			return f
		}(), metav1.ConditionTrue, "Native"),
		Entry("Unknown until then", forge("gitea/gitea:nightly-rootless", on), metav1.ConditionUnknown, "UnknownVersion"),
	)

	DescribeTable("reports a Forgejo's change feed",
		func(feed *auditFeedState, status metav1.ConditionStatus, reason string) {
			f := forge("codeberg.org/forgejo/forgejo:17.0.5-rootless", on)
			markAudit(f, feed)
			c := meta.FindStatusCondition(f.Status.Conditions, conditionAuditReady)
			Expect(c).NotTo(BeNil())
			Expect(c.Status).To(Equal(status))
			Expect(c.Reason).To(Equal(reason))
			Expect(c.Message).NotTo(BeEmpty())
		},
		Entry("Derived while streaming", &auditFeedState{State: "Derived"}, metav1.ConditionTrue, "Derived"),
		Entry("SchemaDrift", &auditFeedState{State: "SchemaDrift", Missing: []string{"user.is_admin"}},
			metav1.ConditionFalse, "SchemaDrift"),
		Entry("SlotLagging", &auditFeedState{State: "SlotLagging", LagBytes: 1 << 30}, metav1.ConditionFalse, "SlotLagging"),
		Entry("Degraded without the access log", &auditFeedState{State: "Degraded"}, metav1.ConditionFalse, "Degraded"),
		Entry("Pending on an error", &auditFeedState{State: "Error", Message: "connection refused"},
			metav1.ConditionUnknown, "Pending"),
	)

	It("gives anvil the change feed's settings and the replication role's Secret", func() {
		f := forge("codeberg.org/forgejo/forgejo:17.0.5-rootless", on)
		f.Name = "audited"
		f.Spec.Postgres.Provider = Cnpg
		sts := &appsv1.StatefulSet{}
		sts.Spec.Template.Spec.Containers = []corev1.Container{{Name: Gitea}, {Name: anvilContainer}}
		auditAnvil(f, sts)
		anvil := sts.Spec.Template.Spec.Containers[1]
		Expect(anvil.Env).To(ContainElements(
			corev1.EnvVar{Name: "ANVIL_AUDIT", Value: "changefeed"},
			corev1.EnvVar{Name: "ANVIL_AUDIT_WAL_KEEP_BYTES", Value: "2147483648"},
			corev1.EnvVar{Name: "ANVIL_AUDIT_STATUS", Value: "audited-audit-status"},
			corev1.EnvVar{Name: "ANVIL_AUDIT_SLOT_FAILOVER", Value: labelTrue},
		))
		Expect(sts.Spec.Template.Spec.Containers[0].Env).To(BeEmpty())
		Expect(sts.Spec.Template.Spec.Volumes).To(ConsistOf(HaveField("Secret.SecretName", "audited-db-audit")))
		Expect(*sts.Spec.Template.Spec.Volumes[0].Secret.Optional).To(BeTrue(), "the forge mustn't wait for the role")

		f.Spec.Postgres.Provider = ""
		Expect(auditCredentialsSecret(f)).To(Equal("audited-audit.audited-audited.credentials.postgresql.acid.zalan.do"))

		sts = &appsv1.StatefulSet{}
		sts.Spec.Template.Spec.Containers = []corev1.Container{{Name: Gitea}, {Name: anvilContainer}}
		auditAnvil(forge("gitea/gitea:28.5.0-rootless", on), sts)
		Expect(sts.Spec.Template.Spec.Containers[1].Env).To(BeEmpty(), "Gitea records its own")
	})

	It("sends a Forgejo's access log to anvil, beside the user's own", func() {
		f := forge("codeberg.org/forgejo/forgejo:17.0.5-rootless", &hyperv1.AuditSpec{Enabled: true})
		sections := map[string]string{securitySection: "INSTALL_LOCK=true"}
		auditAccessLogConfig(f, sections)
		Expect(sections[accessLogSection]).To(ContainSubstring("RECONNECT_ON_MSG=true"))
		Expect(sections[accessLogSection]).To(ContainSubstring("ADDR=/run/anvil/access.sock"))
		Expect(sections[logSection]).To(ContainSubstring("ACCESS_LOG_TEMPLATE=" + accessLogTemplate))
		Expect(sections[securitySection]).To(Equal("INSTALL_LOCK=true\nDISABLE_QUERY_AUTH_TOKEN=true"),
			"no trusted proxies without a known range")

		// spec.config's own access-log output keeps going.
		mergeSettings(sections, []configSetting{{section: logSection, key: accessLogModeKey, value: "console"}})
		auditAccessLogMode(f, sections)
		Expect(sections[logSection]).To(ContainSubstring("LOGGER_ACCESS_MODE=console,anvil"))
		auditAccessLogMode(f, sections)
		Expect(sections[logSection]).To(ContainSubstring("LOGGER_ACCESS_MODE=console,anvil"), "idempotent")

		Expect(ownedKey(f, accessLogSection, "ADDR")).NotTo(BeEmpty())
		Expect(ownedKey(f, logSection, accessLogTplKey)).NotTo(BeEmpty())
		Expect(ownedKey(f, securitySection, disableQueryToken)).NotTo(BeEmpty())
		Expect(ownedKey(f, logSection, accessLogModeKey)).To(BeEmpty(), "merged, not owned")

		f.Spec.Audit.TrustedProxyCIDR = "10.244.0.0/16"
		sections = map[string]string{securitySection: "INSTALL_LOCK=true"}
		auditAccessLogConfig(f, sections)
		Expect(sections[securitySection]).To(ContainSubstring(
			"REVERSE_PROXY_TRUSTED_PROXIES=10.244.0.0/16,127.0.0.0/8,::1/128\nREVERSE_PROXY_LIMIT=3"))
		Expect(wafSecurityLeftover(sections[securitySection])).To(BeTrue(), "recognized as a leftover once audit is off")

		// Off: a held config loses anvil's writer, its section and the template.
		f.Spec.Audit.Enabled = false
		auditAccessLogMode(f, sections)
		Expect(sections).NotTo(HaveKey(accessLogSection))
		Expect(sections).NotTo(HaveKey(logSection))
		sections[logSection] = "LOGGER_ACCESS_MODE=console,anvil"
		auditAccessLogMode(f, sections)
		Expect(sections[logSection]).To(Equal("LOGGER_ACCESS_MODE=console"))
	})

	It("shares the access log's socket between the forge and anvil", func() {
		f := forge("codeberg.org/forgejo/forgejo:17.0.5-rootless", on)
		f.Spec.Audit = &hyperv1.AuditSpec{Enabled: true, CorrelationWindowSeconds: new(int32(8))}
		spec := &corev1.PodSpec{Containers: []corev1.Container{{Name: Gitea}, {Name: anvilContainer}}}
		auditAccessLogPod(f, spec)
		Expect(spec.Volumes).To(ConsistOf(HaveField("Name", auditRunVolume)))
		Expect(spec.Containers[0].VolumeMounts).To(ConsistOf(HaveField("MountPath", "/run/anvil")))
		Expect(spec.Containers[1].VolumeMounts).To(ConsistOf(HaveField("MountPath", "/run/anvil")))
		Expect(spec.Containers[1].Env).To(ContainElements(
			corev1.EnvVar{Name: "ANVIL_AUDIT_ACCESS_LOG", Value: "/run/anvil/access.sock"},
			corev1.EnvVar{Name: "ANVIL_AUDIT_CORRELATION_WINDOW", Value: "8s"},
		))
	})

	It("rounds walKeepSize up to whole megabytes", func() {
		f := forge("codeberg.org/forgejo/forgejo:17.0.5-rootless", on)
		Expect(auditWALKeepSetting(f)).To(Equal("2048MB"))
		q := resource.MustParse("1500k")
		f.Spec.Audit = &hyperv1.AuditSpec{Enabled: true, WalKeepSize: &q}
		Expect(auditWALKeepSetting(f)).To(Equal("2MB"))
	})

	It("removes AuditReady with spec.audit, and owns [audit]'s keys only with it", func() {
		f := forge("gitea/gitea:28.5.0-rootless", on)
		markAudit(f, nil)
		Expect(ownedKey(f, auditSection, "RECORD_OUTPUT")).NotTo(BeEmpty())
		Expect(ownedKey(f, auditSection, "RETENTION_DAYS")).NotTo(BeEmpty())

		f.Spec.Audit = nil
		markAudit(f, nil)
		Expect(meta.FindStatusCondition(f.Status.Conditions, conditionAuditReady)).To(BeNil())
		Expect(ownedKey(f, auditSection, "RECORD_OUTPUT")).To(BeEmpty())
	})
})
