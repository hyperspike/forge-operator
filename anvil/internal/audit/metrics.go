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

package audit

import (
	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

var (
	eventsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "anvil_audit_events_total",
		Help: "Audit events written, by action, origin, attribution and actor kind.",
	}, []string{"action", "origin", "attribution", "actor_kind"})
	slotLagBytes = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "anvil_audit_slot_lag_bytes",
		Help: "WAL the audit replication slot retains, in bytes.",
	})
	gapsTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "anvil_audit_gaps_total",
		Help: "Times the audit change feed lost changes, each also written as a system:audit:gap event.",
	})
	// AccessLogLines counts access-log lines by result: parsed, malformed
	// or redacted.
	AccessLogLines = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "anvil_audit_accesslog_lines_total",
		Help: "Forge access-log lines anvil received, by result: parsed, malformed or redacted.",
	}, []string{"result"})
)

func init() {
	metrics.Registry.MustRegister(eventsTotal, slotLagBytes, gapsTotal, AccessLogLines)
}

// CountEvent is the JSONSink callback that keeps anvil_audit_events_total.
func CountEvent(ev Event) {
	attribution, _ := ev.Metadata[MetaAttribution].(string)
	kind, _ := ev.Metadata[MetaActorKind].(string)
	eventsTotal.WithLabelValues(ev.Action, ev.Origin, attribution, kind).Inc()
	if ev.Action == ActionGap {
		gapsTotal.Inc()
	}
}
