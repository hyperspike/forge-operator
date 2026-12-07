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
// installed.
const (
	reasonPostgresOperatorMissing   = "PostgresOperatorMissing"
	reasonValkeyOperatorMissing     = "ValkeyOperatorMissing"
	reasonCertManagerMissing        = "CertManagerMissing"
	reasonPrometheusOperatorMissing = "PrometheusOperatorMissing"
)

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

// forgeDependencies are checked in order before anything is provisioned, so
// a Forge waits on the first missing one with a reason in Ready instead of
// failing part way through with a no-match error. The Gateway API isn't
// here: spec.gateway reports it in GatewayReady and the Forge carries on.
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
		wanted: func(g *hyperv1.Forge) bool { return g.Spec.TLS },
		gvk:    func(*hyperv1.Forge) schema.GroupVersionKind { return certificateGVK },
		reason: reasonCertManagerMissing,
		action: "Certificate",
		message: func(*hyperv1.Forge) string {
			return "spec.tls is set, but cert-manager's Certificate CRD isn't installed"
		},
	},
	{
		wanted: func(g *hyperv1.Forge) bool { return g.Spec.Prometheus },
		gvk:    func(*hyperv1.Forge) schema.GroupVersionKind { return serviceMonitorGVK },
		reason: reasonPrometheusOperatorMissing,
		action: "Monitoring",
		message: func(*hyperv1.Forge) string {
			return "spec.prometheus is set, but the Prometheus operator's ServiceMonitor CRD isn't installed"
		},
	},
}

// missingDependency reports the first operator the Forge's spec needs whose
// CRD isn't installed, marking it on the Forge's conditions and emitting a
// warning when it's newly missing. It returns false when all are installed.
func (r *ForgeReconciler) missingDependency(gitea *hyperv1.Forge) bool {
	for _, d := range forgeDependencies {
		if !d.wanted(gitea) || kindServed(r.RESTMapper(), d.gvk(gitea)) {
			continue
		}
		msg := d.message(gitea)
		if c := meta.FindStatusCondition(gitea.Status.Conditions, conditionReady); c == nil || c.Reason != d.reason {
			r.Recorder.Eventf(gitea, nil, corev1.EventTypeWarning, d.reason, d.action, "%s", msg)
		}
		if d.condition != "" {
			markGitea(gitea, d.condition, metav1.ConditionFalse, d.reason, msg)
		}
		markReady(gitea, false, d.reason, msg)
		return true
	}
	return false
}
