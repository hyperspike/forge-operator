package controller

import (
	"fmt"
	"strconv"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

const (
	// conditionAuditReady reports whether spec.audit's log is on.
	conditionAuditReady = "AuditReady"
	// auditSection is the app.ini section of Gitea's audit log.
	auditSection = "audit"
	// defaultAuditRetentionDays is Gitea's own default.
	defaultAuditRetentionDays = 30
)

// auditOwnedKeys are the [audit] settings spec.audit writes.
var auditOwnedKeys = []string{"RECORD_OUTPUT", "RETENTION_DAYS"}

func auditEnabled(gitea *hyperv1.Forge) bool {
	return gitea.Spec.Audit != nil && gitea.Spec.Audit.Enabled
}

// auditVersion is the forge release, from the image's tag or, for a tag
// that names none, the one the forge's API reported.
func auditVersion(gitea *hyperv1.Forge) (forgeVersion, bool) {
	if v, ok := imageVersion(forgeImage(gitea)); ok {
		return v, true
	}
	return parseForgeVersion(gitea.Status.Version)
}

// auditConfig is the [audit] section for spec.audit, and whether to write
// it: on Gitea, whose releases before 28 ignore the section, so a tag that
// names no release still gets it. Forgejo has no native audit log.
func auditConfig(gitea *hyperv1.Forge) (string, bool) {
	if !auditEnabled(gitea) || isForgejo(forgeImage(gitea)) {
		return "", false
	}
	days := int32(defaultAuditRetentionDays)
	if d := gitea.Spec.Audit.RetentionDays; d != nil {
		days = *d
	}
	return "RECORD_OUTPUT=database\nRETENTION_DAYS=" + strconv.Itoa(int(days)), true
}

// markAudit sets AuditReady for spec.audit, and removes it without.
func markAudit(gitea *hyperv1.Forge) {
	if !auditEnabled(gitea) {
		meta.RemoveStatusCondition(&gitea.Status.Conditions, conditionAuditReady)
		return
	}
	if isForgejo(forgeImage(gitea)) {
		markGitea(gitea, conditionAuditReady, metav1.ConditionFalse, "Unsupported",
			"Forgejo has no audit log of its own, and the one anvil derives for it isn't built yet")
		return
	}
	v, ok := auditVersion(gitea)
	switch {
	case !ok:
		markGitea(gitea, conditionAuditReady, metav1.ConditionUnknown, "UnknownVersion", fmt.Sprintf(
			"can't tell the Gitea release from %s yet; Gitea 28 and later record audit events", forgeImage(gitea)))
	case v.less(giteaAudit):
		markGitea(gitea, conditionAuditReady, metav1.ConditionFalse, "Unsupported", fmt.Sprintf(
			"Gitea %s has no audit log; Gitea %s and later do", v, giteaAudit))
	default:
		markGitea(gitea, conditionAuditReady, metav1.ConditionTrue, "Native", fmt.Sprintf(
			"Gitea %s records audit events in its database (Site Administration, Audit Logs)", v))
	}
}
