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

// Package metrics holds anvil's own series, served with controller-runtime's
// on the manager's metrics endpoint. They count from when the pod started:
// the operator reports the state that has to outlast a restart, such as when
// the last backup completed.
package metrics

import (
	"crypto/subtle"
	"net/http"
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/client-go/rest"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

// Results of a backup, a restart and an admin account check, in the result
// label.
const (
	resultLabel = "result"

	ResultCompleted = "completed"
	ResultFailed    = "failed"
	ResultRestarted = "restarted"
	ResultOK        = "ok"
	ResultReset     = "reset"
)

var (
	backups = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "anvil_backups_total",
		Help: "Backups this anvil wrote, by result (completed or failed).",
	}, []string{resultLabel})

	backupDuration = prometheus.NewHistogram(prometheus.HistogramOpts{
		Name: "anvil_backup_duration_seconds",
		Help: "How long completed backups took to write.",
		// 10 seconds to about 11 hours.
		Buckets: prometheus.ExponentialBuckets(10, 2, 13),
	})

	backupSize = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "anvil_backup_size_bytes",
		Help: "Size of the latest completed backup.",
	})

	backupLastSuccess = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "anvil_backup_last_success_timestamp_seconds",
		Help: "When the latest backup this anvil wrote completed.",
	})

	restarts = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "anvil_forge_restarts_total",
		Help: "Restarts of the forge to load changed login sources, by result (restarted, or failed after retrying).",
	}, []string{resultLabel})

	adminSyncs = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "anvil_admin_syncs_total",
		Help: "Checks of the admin account against its Secret, by result (ok, reset to the Secret's password, or failed).",
	}, []string{resultLabel})
)

func init() {
	ctrlmetrics.Registry.MustRegister(backups, backupDuration, backupSize, backupLastSuccess, restarts, adminSyncs)
	// Export every result at 0 from the start: increase() can't see a
	// counter's first value, so a series that first appears at 1 would hide
	// the failure that made it.
	for vec, results := range map[*prometheus.CounterVec][]string{
		backups:    {ResultCompleted, ResultFailed},
		restarts:   {ResultRestarted, ResultFailed},
		adminSyncs: {ResultOK, ResultReset, ResultFailed},
	} {
		for _, r := range results {
			vec.WithLabelValues(r)
		}
	}
}

// BackupCompleted records a backup of size bytes that ran from started to
// finished.
func BackupCompleted(started, finished time.Time, size int64) {
	backups.WithLabelValues(ResultCompleted).Inc()
	backupDuration.Observe(finished.Sub(started).Seconds())
	backupSize.Set(float64(size))
	backupLastSuccess.Set(float64(finished.Unix()))
}

// BackupFailed records a backup that failed or was interrupted.
func BackupFailed() {
	backups.WithLabelValues(ResultFailed).Inc()
}

// Restart records a restart of the forge, with ResultRestarted or
// ResultFailed.
func Restart(result string) {
	restarts.WithLabelValues(result).Inc()
}

// AdminSync records a check of the admin account, with ResultOK, ResultReset
// or ResultFailed.
func AdminSync(result string) {
	adminSyncs.WithLabelValues(result).Inc()
}

// TokenFilter admits requests carrying "Authorization: Bearer <token>",
// the way the forge's /metrics does. The operator gives anvil the forge's
// metrics token, so the ServiceMonitor scrapes both with one credential; the
// forge's ServiceAccount can't review tokens, which the default filter needs.
func TokenFilter(token string) func(*rest.Config, *http.Client) (metricsserver.Filter, error) {
	want := []byte("Bearer " + token)
	return func(*rest.Config, *http.Client) (metricsserver.Filter, error) {
		return func(_ logr.Logger, next http.Handler) (http.Handler, error) {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), want) != 1 {
					http.Error(w, "Unauthorized", http.StatusUnauthorized)
					return
				}
				next.ServeHTTP(w, r)
			}), nil
		}, nil
	}
}
