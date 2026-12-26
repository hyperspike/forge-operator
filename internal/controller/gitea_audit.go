package controller

import (
	"fmt"
	"strconv"
	"strings"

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

// markAudit sets AuditReady for spec.audit, and removes it without. feed
// is anvil's report of a Forgejo's change feed, nil before its first.
func markAudit(gitea *hyperv1.Forge, feed *auditFeedState) {
	if !auditEnabled(gitea) {
		meta.RemoveStatusCondition(&gitea.Status.Conditions, conditionAuditReady)
		return
	}
	if isForgejo(forgeImage(gitea)) {
		markChangeFeed(gitea, feed)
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

// markChangeFeed sets AuditReady from anvil's report of a Forgejo's change
// feed: Derived once anvil streams the slot and the access log, False
// while the schema drifted from what anvil maps, the slot falls behind or
// the access log is quiet, and Unknown until anvil has the replication
// role and the slot.
func markChangeFeed(gitea *hyperv1.Forge, feed *auditFeedState) {
	if feed == nil {
		markGitea(gitea, conditionAuditReady, metav1.ConditionUnknown, "Pending",
			"waiting for anvil to stream the database's change feed into the audit log")
		return
	}
	msg := feed.Message
	switch feed.State {
	case "Derived":
		if msg == "" {
			msg = "anvil derives the audit log from the database's change feed and writes it to its stdout"
		}
		markGitea(gitea, conditionAuditReady, metav1.ConditionTrue, "Derived", msg)
	case "SchemaDrift":
		if msg == "" {
			msg = "the Forgejo schema has tables or columns anvil doesn't map: " + strings.Join(feed.Missing, ", ")
		}
		markGitea(gitea, conditionAuditReady, metav1.ConditionFalse, "SchemaDrift", msg)
	case "SlotLagging":
		if msg == "" {
			msg = fmt.Sprintf("anvil's replication slot holds %d bytes of WAL, near spec.audit.walKeepSize", feed.LagBytes)
		}
		markGitea(gitea, conditionAuditReady, metav1.ConditionFalse, "SlotLagging", msg)
	case "Degraded":
		if msg == "" {
			msg = "anvil streams the change feed, but no access-log lines arrive, so events have no actor"
		}
		markGitea(gitea, conditionAuditReady, metav1.ConditionFalse, "Degraded", msg)
	default:
		if msg == "" {
			msg = "waiting for anvil to stream the database's change feed into the audit log"
		}
		markGitea(gitea, conditionAuditReady, metav1.ConditionUnknown, "Pending", msg)
	}
}
