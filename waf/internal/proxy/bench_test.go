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
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"hyperspike.io/forge-operator/waf/rules"
)

// benchHandler is the WAF in front of an upstream that answers at once,
// so what is measured is inspection.
func benchHandler(b *testing.B, pl int) http.Handler {
	b.Helper()
	m := NewMetrics()
	e := NewEngine(rules.Setup{Mode: rules.Block, ParanoiaLevel: pl, InboundAnomalyThreshold: 5}, m)
	if err := e.Load(rules.Set{}); err != nil {
		b.Fatal(err)
	}
	up := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	b.Cleanup(up.Close)
	u, _ := url.Parse(up.URL)
	return NewHandler(HandlerConfig{Engine: e, Metrics: m, Upstream: u, Audit: slog.New(slog.NewTextHandler(io.Discard, nil))})
}

func bench(b *testing.B, h http.Handler, mk func() *http.Request) {
	b.ReportAllocs()
	for b.Loop() {
		r := mk()
		// As clients send them; httptest sets neither.
		if r.ContentLength > 0 {
			r.Header.Set("Content-Length", strconv.FormatInt(r.ContentLength, 10))
		}
		if r.Header.Get("User-Agent") == "" {
			r.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64; rv:133.0) Gecko/20100101 Firefox/133.0")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != http.StatusOK {
			b.Fatalf("status %d", rec.Code)
		}
	}
}

// BenchmarkCrawlerGET is what a crawler costs the WAF per page: a bodiless
// GET of a deep repository URL, the traffic Anubis turns away after the
// WAF has seen it.
func BenchmarkCrawlerGET(b *testing.B) {
	h := benchHandler(b, 1)
	bench(b, h, func() *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/alice/demo/src/commit/4b825dc642cb6eb9a060e54bf8d69288fbee4904/internal/models/user.go?display=source", nil)
		r.Header.Set("User-Agent", "Mozilla/5.0 (compatible; GPTBot/1.2; +https://openai.com/gptbot)")
		r.Header.Set("Accept", "text/html,application/xhtml+xml")
		r.Header.Set("Accept-Language", "en-US,en;q=0.9")
		return r
	})
}

func BenchmarkAPIIssue(b *testing.B) {
	h := benchHandler(b, 1)
	body := `{"title":"A bug","body":"Steps:\n\n` + "```sql\\nSELECT 1 FROM user WHERE 1=1\\n```" + `","labels":[3]}`
	bench(b, h, func() *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/repos/alice/demo/issues", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "token 0123456789abcdef")
		return r
	})
}

func BenchmarkFormWithCodePL2(b *testing.B) {
	h := benchHandler(b, 2)
	body := "title=x&content=" + url.QueryEscape(strings.Repeat("rows, err := db.Query(\"SELECT id FROM users WHERE id = $1\", id)\n", 200))
	bench(b, h, func() *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/alice/demo/issues/new", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		return r
	})
}
