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
	"fmt"
	"sync"
	"time"

	certv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
	valkeyv1 "hyperspike.io/valkey-operator/api/v1"
)

// Reasons for Ready being False because an operator the spec needs isn't
// installed, and for MonitoringReady being False.
const (
	reasonPostgresOperatorMissing   = "PostgresOperatorMissing"
	reasonValkeyOperatorMissing     = "ValkeyOperatorMissing"
	reasonCertManagerMissing        = "CertManagerMissing"
	reasonPrometheusOperatorMissing = "PrometheusOperatorMissing"
)

// conditionMonitoringReady reports whether the ServiceMonitors of
// spec.prometheus can be created.
const conditionMonitoringReady = "MonitoringReady"

// The CRs other operators serve that a Forge's spec makes the reconciler
// create.
var (
	valkeyGVK         = valkeyv1.GroupVersion.WithKind("Valkey")
	certificateGVK    = certv1.SchemeGroupVersion.WithKind("Certificate")
	serviceMonitorGVK = monitoringv1.SchemeGroupVersion.WithKind("ServiceMonitor")
)

// dependency is an operator a Forge's spec needs, found by the kind it
// serves.
type dependency struct {
	// wanted reports whether the spec needs the operator.
	wanted func(*hyperv1.Forge) bool
	// gvk is the kind whose CRD the operator installs.
	gvk func(*hyperv1.Forge) schema.GroupVersionKind
	// condition is the condition besides Ready that reports the operator
	// missing, or empty for Ready alone.
	condition string
	reason    string
	// action is the event's action.
	action  string
	message func(*hyperv1.Forge) string
}

// forgeDependencies are checked before anything is provisioned, so a Forge
// waits on a missing one with a reason in Ready instead of failing part way
// through with a no-match error. Ready names the first missing one, in this
// order. Add-ons the forge runs without aren't here: spec.gateway reports
// the Gateway API in GatewayReady and spec.prometheus the Prometheus
// operator in MonitoringReady, and the Forge carries on.
var forgeDependencies = []dependency{
	{
		wanted: func(*hyperv1.Forge) bool { return true },
		gvk: func(g *hyperv1.Forge) schema.GroupVersionKind {
			if g.Spec.Postgres.Provider == Cnpg {
				return cnpgClusterGVK
			}
			return zalandoGVK
		},
		condition: conditionDatabaseReady,
		reason:    reasonPostgresOperatorMissing,
		action:    "Database",
		message: func(g *hyperv1.Forge) string {
			return fmt.Sprintf("spec.postgres.provider is %q, but its operator's CRD isn't installed", postgresProvider(g))
		},
	},
	{
		wanted:    func(g *hyperv1.Forge) bool { return g.Spec.Valkey },
		gvk:       func(*hyperv1.Forge) schema.GroupVersionKind { return valkeyGVK },
		condition: conditionCacheReady,
		reason:    reasonValkeyOperatorMissing,
		action:    "Cache",
		message: func(*hyperv1.Forge) string {
			return "spec.valkey is set, but the Valkey operator's CRD isn't installed"
		},
	},
	{
		wanted: func(g *hyperv1.Forge) bool { return g.Spec.TLS || ingressCertificateWanted(g) },
		gvk:    func(*hyperv1.Forge) schema.GroupVersionKind { return certificateGVK },
		reason: reasonCertManagerMissing,
		action: "Certificate",
		message: func(g *hyperv1.Forge) string {
			field := "spec.tls"
			if !g.Spec.TLS {
				field = "spec.ingress.certificate"
			}
			return field + " is set, but cert-manager's Certificate CRD isn't installed"
		},
	},
	{
		wanted: func(g *hyperv1.Forge) bool { return objectStorageType(g) == Rook },
		gvk:    func(*hyperv1.Forge) schema.GroupVersionKind { return obcGVK },
		reason: reasonObjectBucketClaimMissing,
		action: "ObjectStorage",
		message: func(*hyperv1.Forge) string {
			return "spec.objectStorage.type is rook, but the ObjectBucketClaim CRD of Rook's bucket provisioner isn't installed"
		},
	},
}

// missingDependency checks every operator the Forge's spec needs. Each one
// missing is marked on its own condition, with a warning when it's newly
// missing, and the first is Ready's reason. An installed one's condition
// loses its missing reason, so it doesn't linger while the Forge waits on
// another. It returns false when all are installed.
func (r *ForgeReconciler) missingDependency(gitea *hyperv1.Forge) bool {
	missing := false
	for _, d := range forgeDependencies {
		if !d.wanted(gitea) {
			continue
		}
		// Transitions are judged on the dependency's own condition where it
		// has one; other paths rewrite Ready.
		cond := d.condition
		if cond == "" {
			cond = conditionReady
		}
		prev := meta.FindStatusCondition(gitea.Status.Conditions, cond)
		if r.kindServed(d.gvk(gitea)) {
			if d.condition != "" && prev != nil && prev.Reason == d.reason {
				markGitea(gitea, d.condition, metav1.ConditionFalse, "Provisioning", "operator installed")
			}
			continue
		}
		// A dependency reported only in Ready is announced when it's the
		// one Ready names.
		if d.condition == "" && missing {
			continue
		}
		msg := d.message(gitea)
		if prev == nil || prev.Reason != d.reason {
			r.Recorder.Eventf(gitea, nil, corev1.EventTypeWarning, d.reason, d.action, "%s", msg)
		}
		if d.condition != "" {
			markGitea(gitea, d.condition, metav1.ConditionFalse, d.reason, msg)
		}
		if !missing {
			markReady(gitea, false, d.reason, msg)
		}
		missing = true
	}
	return missing
}

// monitoringServed reports whether the ServiceMonitors of spec.prometheus
// can be created, and sets MonitoringReady, with an event when it changes.
// Without the Prometheus operator the forge still runs and serves its
// metrics; only the ServiceMonitors wait.
func (r *ForgeReconciler) monitoringServed(gitea *hyperv1.Forge) bool {
	if !gitea.Spec.Prometheus {
		meta.RemoveStatusCondition(&gitea.Status.Conditions, conditionMonitoringReady)
		return false
	}
	status, reason, msg := metav1.ConditionTrue, "Configured", "ServiceMonitors are applied"
	served := r.kindServed(serviceMonitorGVK)
	if !served {
		status, reason = metav1.ConditionFalse, reasonPrometheusOperatorMissing
		msg = "spec.prometheus is set, but the Prometheus operator's ServiceMonitor CRD isn't installed"
	}
	prev := meta.FindStatusCondition(gitea.Status.Conditions, conditionMonitoringReady)
	if prev == nil || prev.Status != status || prev.Reason != reason {
		eventType := corev1.EventTypeNormal
		if !served {
			eventType = corev1.EventTypeWarning
		}
		r.Recorder.Eventf(gitea, nil, eventType, reason, "Monitoring", "%s", msg)
	}
	markGitea(gitea, conditionMonitoringReady, status, reason, msg)
	return served
}

// ingressCertificateWanted reports whether the Forge requests its Ingress's
// Certificate from cert-manager: spec.ingress.certificate, on an Ingress
// the operator makes.
func ingressCertificateWanted(gitea *hyperv1.Forge) bool {
	return gitea.Spec.Gateway == nil && gitea.Spec.Ingress.Certificate != nil &&
		gitea.Spec.Ingress.ClassName != openShiftIngressClass
}

// missTTL is how long a kind found not served is taken as still missing. A
// Forge waiting on an operator is reconciled on every event it watches, and
// each miss makes the manager's RESTMapper ask the API server again.
const missTTL = 30 * time.Second

// kindCache remembers kinds found not served, for missTTL.
type kindCache struct {
	mu     sync.Mutex
	misses map[schema.GroupVersionKind]time.Time
}

// kindServed is kindServed through the reconciler's kindCache, when it has
// one; tests leave it nil and see a newly served kind at once.
func (r *ForgeReconciler) kindServed(gvk schema.GroupVersionKind) bool {
	c := r.missingKinds
	if c == nil {
		return kindServed(r.RESTMapper(), gvk)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if t, ok := c.misses[gvk]; ok && time.Since(t) < missTTL {
		return false
	}
	if kindServed(r.RESTMapper(), gvk) {
		delete(c.misses, gvk)
		return true
	}
	if c.misses == nil {
		c.misses = map[schema.GroupVersionKind]time.Time{}
	}
	c.misses[gvk] = time.Now()
	return false
}
