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

package hagane

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// A 429 says how long to wait, so the scaler waits that long rather than
// retrying at once and spending more of the budget.
func TestRateLimited(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		header string
		want   time.Duration
	}{{"42", 42 * time.Second}, {"", time.Minute}, {"soon", time.Minute}} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if tc.header != "" {
				w.Header().Set("Retry-After", tc.header)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"code":"rate_limited","detail":"wait"}`))
		}))
		c, err := New(srv.URL, "hgbot_x", nil)
		if err != nil {
			t.Fatal(err)
		}
		_, err = c.Runners(context.Background(), Scope{Org: "ci"})
		srv.Close()
		got, ok := RateLimited(err)
		if !ok || got != tc.want {
			t.Errorf("Retry-After %q: RateLimited = %v, %v; want %v, true (err %v)", tc.header, got, ok, tc.want, err)
		}
	}
	if _, ok := RateLimited(errors.New("other")); ok {
		t.Error("RateLimited(other error) = true")
	}
	if _, ok := RateLimited(&Error{Status: http.StatusForbidden}); ok {
		t.Error("RateLimited(403) = true")
	}
}
