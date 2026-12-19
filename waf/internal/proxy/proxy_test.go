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
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"hyperspike.io/forge-operator/waf/internal/corpus"
	"hyperspike.io/forge-operator/waf/rules"
)

// received is what the upstream saw of a request.
type received struct {
	method, path, host string
	header             http.Header
	bodyLen            int
}

type upstream struct {
	*httptest.Server
	mu   sync.Mutex
	got  []received
	read bool // whether the handler reads the body
}

func newUpstream(t *testing.T) *upstream {
	t.Helper()
	u := &upstream{read: true}
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := 0
		if u.read {
			b, _ := io.ReadAll(r.Body)
			n = len(b)
		}
		u.mu.Lock()
		u.got = append(u.got, received{r.Method, r.URL.Path, r.Host, r.Header.Clone(), n})
		u.mu.Unlock()
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(u.Close)
	return u
}

func (u *upstream) last(t *testing.T) received {
	t.Helper()
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.got) == 0 {
		t.Fatal("the upstream received nothing")
	}
	return u.got[len(u.got)-1]
}

func (u *upstream) count() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.got)
}

type fixture struct {
	handler  *Handler
	engine   *Engine
	metrics  *Metrics
	upstream *upstream
	audit    *bytes.Buffer
}

func newFixture(t *testing.T, setup rules.Setup, set rules.Set) *fixture {
	t.Helper()
	m := NewMetrics()
	e := NewEngine(setup, m)
	if err := e.Load(set); err != nil {
		t.Fatal(err)
	}
	up := newUpstream(t)
	u, _ := url.Parse(up.URL)
	audit := &bytes.Buffer{}
	h := NewHandler(HandlerConfig{
		Engine:         e,
		Metrics:        m,
		Upstream:       u,
		TrustedProxies: TrustedProxies{netip.MustParsePrefix("10.0.0.0/8")},
		Audit:          slog.New(slog.NewJSONHandler(audit, nil)),
	})
	return &fixture{handler: h, engine: e, metrics: m, upstream: up, audit: audit}
}

func block(pl int) rules.Setup {
	return rules.Setup{Mode: rules.Block, ParanoiaLevel: pl, InboundAnomalyThreshold: 5}
}

func (f *fixture) serve(r *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, r)
	return rec
}

func auditLines(t *testing.T, b *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(b.String()), "\n") {
		if l == "" {
			continue
		}
		m := map[string]any{}
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("audit line %q: %v", l, err)
		}
		out = append(out, m)
	}
	return out
}

// TestCorpusPasses sends every request in testdata/pass through the WAF in
// Block mode, at paranoia levels 1 and 2. Each must reach the forge.
func TestCorpusPasses(t *testing.T) {
	cases, err := corpus.Load("../../testdata/pass")
	if err != nil {
		t.Fatal(err)
	}
	if len(cases) == 0 {
		t.Fatal("no cases")
	}
	for _, pl := range []int{1, 2} {
		f := newFixture(t, block(pl), rules.Set{})
		for _, c := range cases {
			req, err := c.Request()
			if err != nil {
				t.Fatal(err)
			}
			f.audit.Reset()
			rec := f.serve(req)
			if rec.Code != http.StatusOK {
				t.Errorf("PL%d %s (%s): status %d\n%s", pl, c.Name, c.Comment, rec.Code, f.audit)
			}
		}
	}
}

// TestCorpusBlocks sends every request in testdata/block through the WAF
// in Block mode at paranoia level 1. None may reach the forge: the
// exclusions mustn't widen past the fields they name.
func TestCorpusBlocks(t *testing.T) {
	cases, err := corpus.Load("../../testdata/block")
	if err != nil {
		t.Fatal(err)
	}
	if len(cases) == 0 {
		t.Fatal("no cases")
	}
	f := newFixture(t, block(1), rules.Set{})
	for _, c := range cases {
		req, err := c.Request()
		if err != nil {
			t.Fatal(err)
		}
		before := f.upstream.count()
		rec := f.serve(req)
		if rec.Code < 400 || f.upstream.count() != before {
			t.Errorf("%s (%s): status %d, reached the upstream: %v", c.Name, c.Comment, rec.Code, f.upstream.count() != before)
		}
	}
}

func TestStreamingRoutesDontBufferTheBody(t *testing.T) {
	f := newFixture(t, block(1), rules.Set{})
	// 20 MiB: over the 13 MiB limit on any route that reads bodies.
	body := bytes.Repeat([]byte("' UNION SELECT 1-- <script>"), 20<<20/27)
	req := httptest.NewRequest(http.MethodPost, "/alice/demo.git/git-receive-pack", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/x-git-receive-pack-request")
	rec := f.serve(req)
	if rec.Code != http.StatusOK {
		t.Fatalf("push: status %d\n%s", rec.Code, f.audit)
	}
	if got := f.upstream.last(t).bodyLen; got != len(body) {
		t.Fatalf("the forge received %d bytes of %d", got, len(body))
	}

	req = httptest.NewRequest(http.MethodPost, "/api/v1/repos/alice/demo/issues", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if rec := f.serve(req); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("an API body over the limit: status %d, want 413", rec.Code)
	}
}

func TestDetectModeForwardsAndCounts(t *testing.T) {
	f := newFixture(t, rules.DefaultSetup(), rules.Set{})
	req := httptest.NewRequest(http.MethodGet, "/alice/demo?q=%3Cscript%3Ealert(1)%3C%2Fscript%3E&token=sekrit", nil)
	req.Header.Set("Authorization", "token topsecret")
	if rec := f.serve(req); rec.Code != http.StatusOK {
		t.Fatalf("Detect blocked: %d", rec.Code)
	}
	if got := testutil.ToFloat64(f.metrics.requests.WithLabelValues(ActionDetect)); got != 1 {
		t.Fatalf("detect = %v", got)
	}
	if got := testutil.ToFloat64(f.metrics.ruleMatches.WithLabelValues("941100")); got != 1 {
		t.Fatalf("941100 matches = %v", got)
	}
	lines := auditLines(t, f.audit)
	if len(lines) != 1 {
		t.Fatalf("%d audit lines:\n%s", len(lines), f.audit)
	}
	line := lines[0]
	if line["action"] != ActionDetect || line["path"] != "/alice/demo" || line["method"] != "GET" {
		t.Fatalf("audit line: %v", line)
	}
	raw := f.audit.String()
	for _, secret := range []string{"sekrit", "topsecret", "alert(1)", "<script>"} {
		if strings.Contains(raw, secret) {
			t.Errorf("the audit line holds %q: %s", secret, raw)
		}
	}
	if !strings.Contains(raw, "ARGS_GET:q") && !strings.Contains(raw, "ARGS:q") {
		t.Errorf("the matched variable isn't named: %s", raw)
	}
}

func TestBlockModeRefuses(t *testing.T) {
	f := newFixture(t, block(1), rules.Set{})
	req := httptest.NewRequest(http.MethodGet, "/alice/demo?q=%3Cscript%3Ealert(1)%3C%2Fscript%3E", nil)
	if rec := f.serve(req); rec.Code != http.StatusForbidden {
		t.Fatalf("status %d", rec.Code)
	}
	if f.upstream.count() != 0 {
		t.Fatal("a blocked request reached the upstream")
	}
	if got := testutil.ToFloat64(f.metrics.requests.WithLabelValues(ActionBlock)); got != 1 {
		t.Fatalf("block = %v", got)
	}
	line := auditLines(t, f.audit)[0]
	if line["status"] != float64(403) || line["rule"] != float64(949110) {
		t.Fatalf("audit line: %v", line)
	}
}

func TestPassIsCountedAndNotLogged(t *testing.T) {
	f := newFixture(t, block(1), rules.Set{})
	if rec := f.serve(httptest.NewRequest(http.MethodGet, "/alice/demo", nil)); rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	if got := testutil.ToFloat64(f.metrics.requests.WithLabelValues(ActionPass)); got != 1 {
		t.Fatalf("pass = %v", got)
	}
	if f.audit.Len() != 0 {
		t.Fatalf("a clean request was logged: %s", f.audit)
	}
}

func TestUserRules(t *testing.T) {
	setup, _ := block(1).Render()
	f := newFixture(t, block(1), rules.Set{
		rules.SetupFile: setup,
		// A virtual patch.
		"after-10-cve.conf": `SecRule REQUEST_FILENAME "@streq /alice/demo/settings/hooks/git/pre-receive" "id:1100,phase:1,deny,status:403,log,msg:'patched'"`,
		// An exclusion: this route's q is free text.
		"before-10-search.conf": `SecRule REQUEST_FILENAME "@streq /explore/code" "id:1101,phase:1,pass,nolog,ctl:ruleRemoveTargetByTag=attack-xss;ARGS:q"`,
	})
	if rec := f.serve(httptest.NewRequest(http.MethodPost, "/alice/demo/settings/hooks/git/pre-receive", nil)); rec.Code != http.StatusForbidden {
		t.Fatalf("the virtual patch didn't block: %d", rec.Code)
	}
	if rec := f.serve(httptest.NewRequest(http.MethodGet, "/explore/code?q=%3Cscript%3E", nil)); rec.Code != http.StatusOK {
		t.Fatalf("the exclusion didn't apply: %d\n%s", rec.Code, f.audit)
	}
}

func TestPluginCanBeTurnedOff(t *testing.T) {
	c, err := corpus.Load("../../testdata/pass")
	if err != nil {
		t.Fatal(err)
	}
	f := newFixture(t, block(1), rules.Set{
		"before-00-off.conf": `SecAction "id:1200,phase:1,pass,nolog,setvar:'tx.forge-rule-exclusions-plugin_enabled=0'"`,
	})
	for _, cs := range c {
		if cs.Name != "web-issue-new-sql" {
			continue
		}
		req, _ := cs.Request()
		if rec := f.serve(req); rec.Code != http.StatusForbidden {
			t.Fatalf("with the plugin off, code in an issue passed: %d", rec.Code)
		}
		return
	}
	t.Fatal("no web-issue-new-sql case")
}

func TestReloadSwapsAndKeepsTheOldSetOnError(t *testing.T) {
	f := newFixture(t, block(1), rules.Set{})
	first := f.engine.Hash()
	patch := rules.Set{"after-10-x.conf": `SecRule REQUEST_FILENAME "@streq /x" "id:1300,phase:1,deny,status:403,log"`}
	if err := f.engine.Load(patch); err != nil {
		t.Fatal(err)
	}
	if f.engine.Hash() == first || f.engine.Hash() != patch.Hash() {
		t.Fatal("the hash didn't change with the set")
	}
	if rec := f.serve(httptest.NewRequest(http.MethodGet, "/x", nil)); rec.Code != http.StatusForbidden {
		t.Fatalf("the new rule isn't applied: %d", rec.Code)
	}
	bad := rules.Set{"after-10-x.conf": `SecRule REQUEST_FILENAME "@nope /x" "id:1300,phase:1,deny"`}
	if err := f.engine.Load(bad); err == nil {
		t.Fatal("bad rules loaded")
	}
	if f.engine.Hash() != patch.Hash() {
		t.Fatal("a failed load replaced the set in use")
	}
	if rec := f.serve(httptest.NewRequest(http.MethodGet, "/x", nil)); rec.Code != http.StatusForbidden {
		t.Fatal("a failed load dropped the rules in use")
	}
	if got := testutil.ToFloat64(f.metrics.reloadErrors); got != 1 {
		t.Fatalf("reload errors = %v", got)
	}
}

func TestForwarding(t *testing.T) {
	f := newFixture(t, block(1), rules.Set{})
	req := httptest.NewRequest(http.MethodGet, "http://git.example.com/alice/demo", nil)
	req.RemoteAddr = "10.244.0.9:41000" // the ingress controller, trusted
	req.Header.Set("X-Forwarded-For", "198.51.100.4")
	req.Header.Set("X-Real-IP", "198.51.100.4")
	req.Header.Set("X-Forwarded-Proto", "https")
	if rec := f.serve(req); rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	got := f.upstream.last(t)
	if got.host != "git.example.com" {
		t.Errorf("Host = %q", got.host)
	}
	if v := got.header.Get("X-Forwarded-For"); v != "198.51.100.4, 10.244.0.9" {
		t.Errorf("X-Forwarded-For = %q", v)
	}
	if v := got.header.Get("X-Real-IP"); v != "198.51.100.4" {
		t.Errorf("X-Real-IP = %q", v)
	}
	if v := got.header.Get("X-Forwarded-Proto"); v != "https" {
		t.Errorf("X-Forwarded-Proto = %q", v)
	}
}

// An ingress controller that only appends X-Forwarded-For, as Envoy-based
// ones do, passes the client's own X-Real-IP through: the WAF replaces it
// with the client it found.
func TestTrustedPeerCantPassRealIPThrough(t *testing.T) {
	f := newFixture(t, block(1), rules.Set{})
	req := httptest.NewRequest(http.MethodGet, "http://git.example.com/alice/demo", nil)
	req.RemoteAddr = "10.244.0.9:41000" // the ingress controller, trusted
	req.Header.Set("X-Forwarded-For", "198.51.100.4")
	req.Header.Set("X-Real-IP", "192.0.2.1") // written by the client
	if rec := f.serve(req); rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	if v := f.upstream.last(t).header.Get("X-Real-IP"); v != "198.51.100.4" {
		t.Errorf("X-Real-IP = %q, want the client from X-Forwarded-For", v)
	}
}

func TestUntrustedPeerCantSetForwardedHost(t *testing.T) {
	f := newFixture(t, block(1), rules.Set{})
	req := httptest.NewRequest(http.MethodGet, "http://git.example.com/alice/demo", nil)
	req.RemoteAddr = "203.0.113.7:41000"
	req.Header.Set("X-Forwarded-Host", "evil.example.com")
	req.Header.Set("X-Forwarded-Proto", "https")
	if rec := f.serve(req); rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	got := f.upstream.last(t)
	if v := got.header.Get("X-Forwarded-Host"); v != "git.example.com" {
		t.Errorf("X-Forwarded-Host = %q, want the request's Host", v)
	}
	if v := got.header.Get("X-Forwarded-Proto"); v != "http" {
		t.Errorf("X-Forwarded-Proto = %q, want the request's scheme", v)
	}
}

func TestUntrustedPeerCantSetRealIP(t *testing.T) {
	f := newFixture(t, block(1), rules.Set{})
	req := httptest.NewRequest(http.MethodGet, "http://git.example.com/alice/demo", nil)
	req.RemoteAddr = "203.0.113.7:41000" // a client reaching the WAF directly
	req.Header.Set("X-Real-IP", "198.51.100.4")
	if rec := f.serve(req); rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	if v := f.upstream.last(t).header.Get("X-Real-IP"); v != "203.0.113.7" {
		t.Errorf("X-Real-IP = %q, want the peer", v)
	}
}

func TestClientIP(t *testing.T) {
	trusted := TrustedProxies{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("127.0.0.1/32")}
	for _, c := range []struct {
		remote string
		xff    []string
		want   string
	}{
		{"203.0.113.1:1", nil, "203.0.113.1"},
		// An untrusted peer's X-Forwarded-For is ignored.
		{"203.0.113.1:1", []string{"198.51.100.1"}, "203.0.113.1"},
		{"10.1.2.3:1", []string{"198.51.100.1"}, "198.51.100.1"},
		// The client can write the left of the header; only the rightmost
		// untrusted entry counts.
		{"127.0.0.1:1", []string{"6.6.6.6, 198.51.100.1, 10.1.2.3"}, "198.51.100.1"},
		{"127.0.0.1:1", []string{"6.6.6.6", "198.51.100.1"}, "198.51.100.1"},
		{"10.1.2.3:1", []string{"garbage"}, "10.1.2.3"},
		{"[::ffff:10.1.2.3]:1", []string{"2001:db8::1"}, "2001:db8::1"},
	} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = c.remote
		for _, v := range c.xff {
			r.Header.Add("X-Forwarded-For", v)
		}
		if got := trusted.ClientIP(r).String(); got != c.want {
			t.Errorf("%s %v: %s, want %s", c.remote, c.xff, got, c.want)
		}
	}
	if _, err := ParseTrustedProxies("10.0.0.0/8, 127.0.0.1,::1"); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseTrustedProxies("10.0.0.0/33"); err == nil {
		t.Fatal("a bad CIDR parsed")
	}
}

func TestClientIPReachesTheRules(t *testing.T) {
	f := newFixture(t, block(1), rules.Set{
		"after-10-deny.conf": `SecRule REMOTE_ADDR "@ipMatch 198.51.100.4" "id:1400,phase:1,deny,status:403,log"`,
	})
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "10.244.0.9:41000"
	req.Header.Set("X-Forwarded-For", "198.51.100.4")
	if rec := f.serve(req); rec.Code != http.StatusForbidden {
		t.Fatalf("a rule on the client's address didn't see it: %d", rec.Code)
	}
	if line := auditLines(t, f.audit)[0]; line["client"] != "198.51.100.4" {
		t.Fatalf("audit client = %v", line["client"])
	}
}

func TestWouldBlock(t *testing.T) {
	f := newFixture(t, rules.DefaultSetup(), rules.Set{
		"after-10-own.conf": `SecRule ARGS:own "@streq x" "id:1500,phase:1,log,deny,status:403,msg:'own rule'"`,
		"after-11-log.conf": `SecRule ARGS:note "@streq x" "id:1501,phase:1,log,pass,msg:'just a note'"`,
	})
	f.serve(httptest.NewRequest(http.MethodGet, "/?own=x", nil))
	f.serve(httptest.NewRequest(http.MethodGet, "/?note=x", nil))
	if got := testutil.ToFloat64(f.metrics.requests.WithLabelValues(ActionDetect)); got != 1 {
		t.Fatalf("detect = %v, want 1 (the denying rule only)", got)
	}
	if got := testutil.ToFloat64(f.metrics.requests.WithLabelValues(ActionPass)); got != 1 {
		t.Fatalf("pass = %v, want 1 (the logging rule)", got)
	}
}

func TestHealthAndMetricsSkipTheRules(t *testing.T) {
	f := newFixture(t, block(4), rules.Set{})
	for _, p := range []string{"/api/healthz", "/metrics"} {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		req.Header.Del("User-Agent")
		if rec := f.serve(req); rec.Code != http.StatusOK {
			t.Fatalf("%s at PL4: %d\n%s", p, rec.Code, f.audit)
		}
	}
}

func TestRefusesConnect(t *testing.T) {
	f := newFixture(t, rules.DefaultSetup(), rules.Set{})
	req := httptest.NewRequest(http.MethodConnect, "/", nil)
	req.Host = "example.com:443"
	if rec := f.serve(req); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("CONNECT: %d", rec.Code)
	}
	if f.upstream.count() != 0 {
		t.Fatal("CONNECT reached the upstream")
	}
}

// A rules directory that doesn't compile at startup leaves the proxy on
// the built-in rules, but under the directory's crs-setup.conf: a forge
// set to Block mustn't come up in the flags' Detect.
func TestStartupFallbackKeepsTheDirectorysSetup(t *testing.T) {
	setup, err := block(1).Render()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for name, body := range map[string]string{
		rules.SetupFile:   setup,
		"after-10-x.conf": `SecRule REQUEST_FILENAME "@nope /x" "id:1300,phase:1,deny"`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f := newFixture(t, block(1), rules.Set{})
	f.engine = NewEngine(rules.Setup{Mode: rules.Detect, ParanoiaLevel: 1, InboundAnomalyThreshold: 5}, f.metrics)
	f.handler.engine = f.engine
	(&reloader{dir: dir, engine: f.engine}).check()
	if !f.engine.Ready() {
		t.Fatal("no rules loaded")
	}
	req := httptest.NewRequest(http.MethodGet, "/explore/repos?q=%27%20UNION%20SELECT%201--%20%3Cscript%3E", nil)
	if rec := f.serve(req); rec.Code != http.StatusForbidden {
		t.Fatalf("the fallback dropped Block mode: %d", rec.Code)
	}
}
