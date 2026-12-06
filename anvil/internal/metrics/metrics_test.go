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

package metrics

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestTokenFilter(t *testing.T) {
	filter, err := TokenFilter("s3cret")(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	h, err := filter(logr.Discard(), http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	if err != nil {
		t.Fatal(err)
	}
	for header, want := range map[string]int{
		"":              http.StatusUnauthorized,
		"Bearer wrong":  http.StatusUnauthorized,
		"s3cret":        http.StatusUnauthorized,
		"Bearer s3cret": http.StatusOK,
	} {
		req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		if header != "" {
			req.Header.Set("Authorization", header)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Errorf("Authorization %q: status %d, want %d", header, rec.Code, want)
		}
	}
}

func TestBackupCompleted(t *testing.T) {
	before := testutil.ToFloat64(backups.WithLabelValues(ResultCompleted))
	started := time.Unix(1_800_000_000, 0)
	BackupCompleted(started, started.Add(90*time.Second), 4096)
	if got := testutil.ToFloat64(backups.WithLabelValues(ResultCompleted)); got != before+1 {
		t.Errorf("completed = %v, want %v", got, before+1)
	}
	if got := testutil.ToFloat64(backupSize); got != 4096 {
		t.Errorf("size = %v", got)
	}
	if got := testutil.ToFloat64(backupLastSuccess); got != 1_800_000_090 {
		t.Errorf("last success = %v", got)
	}
}

// Every result is exported before it happens, so increase() sees the first.
func TestResultsStartAtZero(t *testing.T) {
	if got := testutil.CollectAndCount(backups); got != 2 {
		t.Errorf("backups series = %d, want 2", got)
	}
	if got := testutil.CollectAndCount(restarts); got != 2 {
		t.Errorf("restarts series = %d, want 2", got)
	}
	if got := testutil.CollectAndCount(adminSyncs); got != 3 {
		t.Errorf("admin sync series = %d, want 3", got)
	}
}
