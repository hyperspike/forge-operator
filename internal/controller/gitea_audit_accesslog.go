package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// Forgejo's access log tells anvil who made the changes its change feed
// sees: the forge writes one line per request to a Unix socket anvil
// listens on, in a pod-local emptyDir.
const (
	// logSection and accessLogWriter are the app.ini [log] section and
	// the access logger's writer anvil adds, configured in [log.anvil].
	logSection       = "log"
	accessLogWriter  = "anvil"
	accessLogSection = logSection + "." + accessLogWriter
	accessLogModeKey = "LOGGER_ACCESS_MODE"
	accessLogTplKey  = "ACCESS_LOG_TEMPLATE"
	requestIDKey     = "REQUEST_ID_HEADERS"
	requestIDHeader  = "X-Request-ID"
	// auditRunVolume is the emptyDir both containers mount at auditRunDir.
	auditRunVolume = "anvil-run"
	auditRunDir    = "/run/anvil"
	accessLogPath  = auditRunDir + "/access.sock"
	// disableQueryToken keeps tokens out of URLs, and so out of the log.
	disableQueryToken = "DISABLE_QUERY_AUTH_TOKEN" // #nosec G101 -- a setting name, not a credential
	// auditBotsKey is where the status ConfigMap lists the bot users;
	// anvil's audit.BotsKey.
	auditBotsKey = "bots"
)

// defaultCorrelationWindow is spec.audit.correlationWindowSeconds's default.
const defaultCorrelationWindow = 5 * time.Second

// accessLogTemplate is anvil's audit.AccessLogTemplate, which anvil
// parses: space-separated, every free-text field query-escaped, so a
// field can't hold a separator or a line break. Change both together.
const accessLogTemplate = `{{.Start.UnixNano}} {{urlquery .Ctx.RemoteHost}} {{urlquery .Identity}} ` +
	`{{.Ctx.Req.Method}} {{urlquery .Ctx.Req.URL.RequestURI}} {{.ResponseWriter.Status}} ` +
	`{{urlquery (.ResponseWriter.Header.Get "Location")}} {{urlquery .Ctx.Req.UserAgent}} {{urlquery .RequestID}}`

// accessLogOwnedKeys are the [log] settings the change feed owns.
var accessLogOwnedKeys = []string{accessLogTplKey}

// auditAccessLogOwned reports whether the change feed's access log owns
// section's key: [log.anvil], the template it parses, and the setting
// that keeps tokens out of URLs.
func auditAccessLogOwned(gitea *hyperv1.Forge, section, key string) bool {
	if !changeFeedAudit(gitea) {
		return false
	}
	return section == accessLogSection ||
		section == logSection && slices.Contains(accessLogOwnedKeys, key) ||
		section == securitySection && key == disableQueryToken
}

// correlationWindow is spec.audit.correlationWindowSeconds, or its
// default.
func correlationWindow(gitea *hyperv1.Forge) time.Duration {
	if a := gitea.Spec.Audit; a != nil && a.CorrelationWindowSeconds != nil && *a.CorrelationWindowSeconds > 0 {
		return time.Duration(*a.CorrelationWindowSeconds) * time.Second
	}
	return defaultCorrelationWindow
}

// trustedProxyCIDR is the range the forge's frontends connect from, or ""
// when the operator doesn't know it.
func trustedProxyCIDR(gitea *hyperv1.Forge) string {
	if a := gitea.Spec.Audit; a != nil && a.TrustedProxyCIDR != "" {
		return a.TrustedProxyCIDR
	}
	if gitea.Spec.WAF != nil {
		return gitea.Spec.WAF.PodCIDR
	}
	return ""
}

// auditAccessLogConfig adds the access log's settings to the inline
// config for a Forgejo with the change feed: anvil's conn writer, which
// dials the socket for each line (RECONNECT_ON_MSG: with RECONNECT alone
// Forgejo never dials again after a write fails, so one anvil restart
// would end attribution), the template, tokens kept out of query strings,
// and the frontends trusted for the client's address. The [security]
// lines go after the WAF's, which already trust the pod CIDR in Deployment
// placement.
func auditAccessLogConfig(gitea *hyperv1.Forge, sections map[string]string) {
	if !changeFeedAudit(gitea) {
		return
	}
	sections[logSection] = strings.Join([]string{
		accessLogModeKey + "=" + accessLogWriter,
		accessLogTplKey + "=" + accessLogTemplate,
		// The ingress controller's request ID, carried into the events.
		requestIDKey + "=" + requestIDHeader,
	}, "\n")
	sections[accessLogSection] = strings.Join([]string{
		"MODE=conn", "PROTOCOL=unix", "ADDR=" + accessLogPath, "RECONNECT_ON_MSG=true", "FLAGS=none", "LEVEL=Info",
	}, "\n")
	security := []string{sections[securitySection], disableQueryToken + "=true"}
	if cidr := trustedProxyCIDR(gitea); cidr != "" && wafSecurityConfig(gitea) == "" {
		// The same lines the WAF writes, so either one's leftovers are
		// recognized when the other goes.
		security = append(security, fmt.Sprintf("REVERSE_PROXY_TRUSTED_PROXIES=%s,127.0.0.0/8,::1/128\nREVERSE_PROXY_LIMIT=%d",
			cidr, wafProxyLimit))
	}
	sections[securitySection] = strings.Join(slices.DeleteFunc(security, func(s string) bool { return s == "" }), "\n")
}

// auditAccessLogMode keeps anvil's writer in [log] LOGGER_ACCESS_MODE
// beside the user's own, which spec.config may set, and takes it out
// without the change feed, along with the leftovers of a config held from
// before audit went off.
func auditAccessLogMode(gitea *hyperv1.Forge, sections map[string]string) {
	on := changeFeedAudit(gitea)
	if !on {
		delete(sections, accessLogSection)
	}
	body, ok := sections[logSection]
	if !ok && !on {
		return
	}
	var lines []string
	found := false
	for line := range strings.SplitSeq(body, "\n") {
		k, v, _ := strings.Cut(line, "=")
		key := strings.ToUpper(strings.TrimSpace(k))
		switch {
		case key == accessLogModeKey:
			found = true
			modes := slices.DeleteFunc(strings.Split(v, ","), func(m string) bool {
				m = strings.TrimSpace(m)
				return m == "" || m == accessLogWriter
			})
			for i := range modes {
				modes[i] = strings.TrimSpace(modes[i])
			}
			if on {
				modes = append(modes, accessLogWriter)
			}
			if len(modes) == 0 {
				continue
			}
			line = accessLogModeKey + "=" + strings.Join(modes, ",")
		case !on && (key == accessLogTplKey && strings.TrimSpace(v) == accessLogTemplate ||
			key == requestIDKey && strings.TrimSpace(v) == requestIDHeader):
			continue
		case strings.TrimSpace(line) == "":
			continue
		}
		lines = append(lines, line)
	}
	if on && !found {
		lines = append(lines, accessLogModeKey+"="+accessLogWriter)
	}
	if len(lines) == 0 {
		delete(sections, logSection)
		return
	}
	sections[logSection] = strings.Join(lines, "\n")
}

// auditAccessLogPod shares the socket's directory between the forge and
// anvil, and tells anvil where it is and how long to wait for a request.
func auditAccessLogPod(gitea *hyperv1.Forge, spec *corev1.PodSpec) {
	if !changeFeedAudit(gitea) {
		return
	}
	spec.Volumes = append(spec.Volumes, corev1.Volume{
		Name:         auditRunVolume,
		VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
	})
	mount := corev1.VolumeMount{Name: auditRunVolume, MountPath: auditRunDir}
	for _, i := range []int{0, 1} {
		spec.Containers[i].VolumeMounts = append(spec.Containers[i].VolumeMounts, mount)
	}
	spec.Containers[1].Env = append(spec.Containers[1].Env,
		corev1.EnvVar{Name: "ANVIL_AUDIT_ACCESS_LOG", Value: accessLogPath},
		corev1.EnvVar{Name: "ANVIL_AUDIT_CORRELATION_WINDOW", Value: correlationWindow(gitea).String()},
	)
}

// auditBots lists the forge's bot users, the Users with spec.bot, by
// name, for anvil's actor_kind.
func (r *ForgeReconciler) auditBots(ctx context.Context, gitea *hyperv1.Forge) (string, error) {
	users := &hyperv1.UserList{}
	if err := r.List(ctx, users); err != nil {
		return "", err
	}
	key := client.ObjectKeyFromObject(gitea)
	var names []string
	for i := range users.Items {
		u := &users.Items[i]
		if u.Spec.Bot && instanceKey(u.Spec.Instance, u.Namespace) == key {
			names = append(names, u.Name)
		}
	}
	slices.Sort(names)
	return strings.Join(names, "\n"), nil
}

// botCreatedOrDeleted passes a User's creation and deletion: spec.bot
// can't change on an existing User.
var botCreatedOrDeleted = predicate.Funcs{UpdateFunc: func(event.UpdateEvent) bool { return false }}

// botsOnForge requeues the Forge a bot User is in, for its audit bot list.
func botsOnForge() handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []reconcile.Request {
		u, ok := obj.(*hyperv1.User)
		if !ok || !u.Spec.Bot || u.Spec.Instance.Name == "" {
			return nil
		}
		return []reconcile.Request{{NamespacedName: instanceKey(u.Spec.Instance, u.Namespace)}}
	})
}
