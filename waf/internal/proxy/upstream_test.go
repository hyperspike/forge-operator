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
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"hyperspike.io/forge-operator/waf/rules"
)

// closedAddr is an address that refuses connections, as a Service with no
// ready pods does.
func closedAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func fallbackFixture(t *testing.T, primary *url.URL) (*Handler, *Upstreams, *upstream) {
	t.Helper()
	m := NewMetrics()
	e := NewEngine(block(1), m)
	if err := e.Load(rules.Set{}); err != nil {
		t.Fatal(err)
	}
	fb := newUpstream(t)
	fbURL, _ := url.Parse(fb.URL)
	ups := &Upstreams{Primary: primary, Fallback: fbURL}
	h := NewHandler(HandlerConfig{Engine: e, Metrics: m, Upstreams: ups})
	return h, ups, fb
}

func serveGet(h http.Handler) int {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://git.example.com/alice/demo", nil))
	return rec.Code
}

func TestFallbackWhilePrimaryRefuses(t *testing.T) {
	primary := &url.URL{Scheme: "http", Host: closedAddr(t)}
	h, ups, fb := fallbackFixture(t, primary)
	ups.check(context.Background())
	if ups.Current() != ups.Fallback {
		t.Fatal("a refusing primary is still in use")
	}
	if code := serveGet(h); code != http.StatusOK || fb.count() != 1 {
		t.Fatalf("status %d, fallback saw %d", code, fb.count())
	}
}

func TestFallbackAfterARefusedRequest(t *testing.T) {
	addr := closedAddr(t)
	h, ups, fb := fallbackFixture(t, &url.URL{Scheme: "http", Host: addr})
	// Not checked yet: the first request finds the primary down.
	if code := serveGet(h); code != http.StatusBadGateway {
		t.Fatalf("status %d, want 502 from the refusing primary", code)
	}
	if ups.Current() != ups.Fallback {
		t.Fatal("a refused request didn't switch to the fallback")
	}
	if code := serveGet(h); code != http.StatusOK || fb.count() != 1 {
		t.Fatalf("the next request didn't go to the fallback: %d, %d", code, fb.count())
	}
}

func TestBackToThePrimaryOnceItAnswers(t *testing.T) {
	addr := closedAddr(t)
	h, ups, fb := fallbackFixture(t, &url.URL{Scheme: "http", Host: addr})
	ups.check(context.Background())
	if ups.Current() != ups.Fallback {
		t.Fatal("not on the fallback")
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Skipf("the port was taken meanwhile: %v", err)
	}
	primary := &httptest.Server{Listener: ln, Config: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "primary")
	})}}
	primary.Start()
	defer primary.Close()
	ups.check(context.Background())
	if ups.Current() != ups.Primary {
		t.Fatal("still on the fallback with the primary answering")
	}
	if code := serveGet(h); code != http.StatusOK || fb.count() != 0 {
		t.Fatalf("status %d, fallback saw %d", code, fb.count())
	}
}

func TestNoFallbackKeepsThePrimary(t *testing.T) {
	ups := &Upstreams{Primary: &url.URL{Scheme: "http", Host: closedAddr(t)}}
	ups.check(context.Background())
	ups.primaryRefused(&net.OpError{Op: "dial"})
	if ups.Current() != ups.Primary {
		t.Fatal("without a fallback, the primary is the only upstream")
	}
}
