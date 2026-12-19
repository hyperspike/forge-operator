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

package proxy

import (
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"

	"hyperspike.io/forge-operator/waf/rules"
)

// Actions a request ends with, the action label of
// forge_waf_requests_total.
const (
	// ActionPass is a request no blocking rule flagged.
	ActionPass = "pass"
	// ActionDetect is a request the rules would have blocked in Block mode.
	ActionDetect = "detect"
	// ActionBlock is a request the WAF refused.
	ActionBlock = "block"
)

// Metrics are the proxy's Prometheus metrics, served on the admin port.
type Metrics struct {
	Registry *prometheus.Registry

	requests     *prometheus.CounterVec
	ruleMatches  *prometheus.CounterVec
	inspection   prometheus.Histogram
	loadedAt     prometheus.Gauge
	loaded       *prometheus.GaugeVec
	reloadErrors prometheus.Counter
	fallback     prometheus.Gauge
}

// NewMetrics registers the proxy's metrics, and Go's, on a new registry.
func NewMetrics() *Metrics {
	m := &Metrics{
		Registry: prometheus.NewRegistry(),
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "forge_waf_requests_total",
			Help: "Requests inspected, by what the WAF did: pass, detect (would have blocked in Block mode) or block.",
		}, []string{"action"}),
		ruleMatches: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "forge_waf_rule_matches_total",
			Help: "Logged rule matches, by rule ID.",
		}, []string{"rule_id"}),
		inspection: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "forge_waf_inspection_duration_seconds",
			Help:    "Time spent inspecting a request's headers and body, before it is forwarded.",
			Buckets: []float64{.0001, .00025, .0005, .001, .0025, .005, .01, .025, .05, .1, .25, .5, 1},
		}),
		loadedAt: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "forge_waf_rules_loaded_timestamp",
			Help: "When the rule set in use was loaded, in seconds since the epoch.",
		}),
		loaded: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "forge_waf_rules_loaded",
			Help: "The rule set in use: 1 for its hash and the CRS version compiled in.",
		}, []string{"hash", "crs_version"}),
		reloadErrors: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "forge_waf_rules_reload_errors_total",
			Help: "Rule sets that failed to compile; the previous set stayed in use.",
		}),
		fallback: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "forge_waf_upstream_fallback",
			Help: "1 while requests go to the fallback upstream because the upstream refuses connections.",
		}),
	}
	for _, a := range []string{ActionPass, ActionDetect, ActionBlock} {
		m.requests.WithLabelValues(a)
	}
	m.Registry.MustRegister(m.requests, m.ruleMatches, m.inspection, m.loadedAt, m.loaded, m.reloadErrors, m.fallback,
		collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	return m
}

func (m *Metrics) rulesLoaded(hash string, at time.Time) {
	m.loaded.Reset()
	m.loaded.WithLabelValues(hash, rules.CRSVersion).Set(1)
	m.loadedAt.Set(float64(at.Unix()))
}

func (m *Metrics) request(action string, ruleIDs []int, inspected time.Duration) {
	m.requests.WithLabelValues(action).Inc()
	for _, id := range ruleIDs {
		m.ruleMatches.WithLabelValues(strconv.Itoa(id)).Inc()
	}
	m.inspection.Observe(inspected.Seconds())
}
