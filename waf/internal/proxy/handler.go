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
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"regexp"
	"strings"

	txhttp "github.com/corazawaf/coraza/v3/http"
	"github.com/corazawaf/coraza/v3/types"
)

// maxNameLen bounds the variable names an audit line carries; an argument
// name is the client's to choose.
const maxNameLen = 128

// Handler inspects each request with the engine's current rule set and
// forwards what passes to the upstream.
type Handler struct {
	engine   *Engine
	metrics  *Metrics
	trusted  TrustedProxies
	upstream http.Handler
	audit    *slog.Logger
}

// HandlerConfig is what a Handler needs.
type HandlerConfig struct {
	Engine  *Engine
	Metrics *Metrics
	// Upstream is the forge (or the next hop) to forward to.
	Upstream *url.URL
	// Upstreams, if set, replaces Upstream, adding a fallback.
	Upstreams *Upstreams
	// Transport reaches the upstream; nil is http.DefaultTransport.
	Transport http.RoundTripper
	// TrustedProxies are the peers whose X-Forwarded-For is believed.
	TrustedProxies TrustedProxies
	// Audit receives one line per request a rule matched.
	Audit *slog.Logger
}

// NewHandler returns the proxy's request handler.
func NewHandler(cfg HandlerConfig) *Handler {
	audit := cfg.Audit
	if audit == nil {
		audit = slog.Default()
	}
	ups := cfg.Upstreams
	if ups == nil {
		ups = &Upstreams{Primary: cfg.Upstream}
	}
	return &Handler{
		engine:   cfg.Engine,
		metrics:  cfg.Metrics,
		trusted:  cfg.TrustedProxies,
		upstream: upstreamProxy(ups, cfg.Transport, cfg.TrustedProxies),
		audit:    audit,
	}
}

type peerKey struct{}

// clientKey holds the client address ClientIP found, as a netip.Addr.
type clientKey struct{}

// upstreamProxy forwards to upstream as a transparent hop: the Host, and
// the X-Forwarded-Host and X-Forwarded-Proto an ingress controller set,
// reach the forge as the client's request had them, and the WAF appends
// its peer to X-Forwarded-For, as a proxy does. X-Real-IP is always the
// client the WAF found itself, since the forge and Anubis trust the WAF
// and read it before X-Forwarded-For: an ingress controller that only
// appends X-Forwarded-For, as Envoy-based ones do, would otherwise pass a
// client's own X-Real-IP through. X-Forwarded-Host and X-Forwarded-Proto
// are kept only from a trusted proxy, and otherwise come from the request.
func upstreamProxy(ups *Upstreams, transport http.RoundTripper, trusted TrustedProxies) http.Handler {
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(ups.Current())
			pr.Out.Host = pr.In.Host
			// Rewrite strips the forwarding headers. Inspection replaced
			// RemoteAddr with the client's, so the peer comes from the
			// context.
			peer, _ := pr.In.Context().Value(peerKey{}).(string)
			if host, _, err := net.SplitHostPort(peer); err == nil {
				peer = host
			}
			xff := strings.Join(pr.In.Header.Values("X-Forwarded-For"), ", ")
			switch {
			case xff != "" && peer != "":
				xff += ", " + peer
			case peer != "":
				xff = peer
			}
			if xff != "" {
				pr.Out.Header.Set("X-Forwarded-For", xff)
			}
			if client, ok := pr.In.Context().Value(clientKey{}).(netip.Addr); ok && client.IsValid() {
				pr.Out.Header.Set("X-Real-IP", client.String())
			} else {
				pr.Out.Header.Del("X-Real-IP")
			}
			if a, err := netip.ParseAddr(peer); err == nil && trusted.trusts(a) {
				for _, h := range []string{"X-Forwarded-Host", "X-Forwarded-Proto"} {
					if v, ok := pr.In.Header[h]; ok {
						pr.Out.Header[h] = v
					}
				}
			}
			if pr.Out.Header.Get("X-Forwarded-Host") == "" {
				pr.Out.Header.Set("X-Forwarded-Host", pr.In.Host)
			}
			if pr.Out.Header.Get("X-Forwarded-Proto") == "" {
				proto := "http"
				if pr.In.TLS != nil {
					proto = schemeHTTPS
				}
				pr.Out.Header.Set("X-Forwarded-Proto", proto)
			}
		},
		Transport: transport,
		// Git and the event streams send each chunk as it is written.
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if ups.isPrimary(r.URL.Host) {
				ups.primaryRefused(err)
			}
			if r.Context().Err() == nil {
				slog.Warn("forwarding to the upstream", slog.String("error", err.Error()))
			}
			w.WriteHeader(http.StatusBadGateway)
		},
	}
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		// A forge is no forward proxy.
		http.Error(w, "CONNECT is not served", http.StatusMethodNotAllowed)
		return
	}
	if hasDotSegment(r.URL.Path) {
		// The forge and the plugin's route patterns could read such a path
		// differently, and no forge client sends one.
		http.Error(w, "path has dot segments", http.StatusBadRequest)
		return
	}
	client := h.trusted.ClientIP(r)
	ctx := context.WithValue(r.Context(), peerKey{}, r.RemoteAddr)
	ctx = context.WithValue(ctx, clientKey{}, client)
	in := r.WithContext(ctx)
	if client.IsValid() {
		// Coraza reads REMOTE_ADDR from RemoteAddr.
		in.RemoteAddr = net.JoinHostPort(client.String(), "0")
	}
	rec, waf := h.engine.begin()
	defer h.engine.end(rec)
	txhttp.WrapHandler(waf, h.upstream).ServeHTTP(w, in)
	h.finish(rec, r, client)
}

// finish counts the request and writes its audit line.
func (h *Handler) finish(rec *record, r *http.Request, client netip.Addr) {
	matched, interruption, inspected := rec.snapshot()
	action := ActionPass
	if interruption != nil {
		action = ActionBlock
	} else if wouldBlock(matched) {
		action = ActionDetect
	}
	ids := make([]int, 0, len(matched))
	for _, m := range matched {
		ids = append(ids, m.Rule().ID())
	}
	h.metrics.request(action, ids, inspected)
	if len(matched) == 0 {
		return
	}
	attrs := []any{
		slog.String("id", rec.id),
		slog.String("action", action),
		slog.String("client", clientString(client)),
		slog.String("method", r.Method),
		slog.String("path", r.URL.Path),
	}
	if interruption != nil {
		attrs = append(attrs, slog.Int("status", status(interruption)), slog.Int("rule", interruption.RuleID))
	}
	attrs = append(attrs, slog.Any("rules", auditRules(matched)))
	h.audit.Info("waf", attrs...)
}

func clientString(a netip.Addr) string {
	if !a.IsValid() {
		return ""
	}
	return a.String()
}

func status(it *types.Interruption) int {
	if it.Status != 0 {
		return it.Status
	}
	return http.StatusForbidden
}

// auditRule is one matched rule in an audit line: what matched, not the
// values, which can hold secrets.
type auditRule struct {
	ID       int      `json:"id"`
	Message  string   `json:"msg,omitempty"`
	Severity string   `json:"severity,omitempty"`
	Matched  []string `json:"matched,omitempty"`
}

func auditRules(matched []types.MatchedRule) []auditRule {
	out := make([]auditRule, 0, len(matched))
	for _, m := range matched {
		a := auditRule{ID: m.Rule().ID(), Message: m.Message(), Severity: m.Rule().Severity().String()}
		seen := map[string]bool{}
		for _, d := range m.MatchedDatas() {
			name := d.Variable().Name()
			if d.Key() != "" {
				name += ":" + d.Key()
			}
			if len(name) > maxNameLen {
				name = name[:maxNameLen]
			}
			if !seen[name] {
				seen[name] = true
				a.Matched = append(a.Matched, name)
			}
		}
		out = append(out, a)
	}
	return out
}

// denyAction finds a deny or drop among a rule's actions, the last quoted
// string of its SecLang.
var denyAction = regexp.MustCompile(`(?:^|,)\s*(?:deny|drop)\s*(?:,|$)`)

// wouldBlock reports whether a matched rule would have refused the
// request with the rule engine on: CRS's anomaly evaluation, or a rule of
// the user's own that denies.
func wouldBlock(matched []types.MatchedRule) bool {
	for _, m := range matched {
		raw := strings.TrimSpace(m.Rule().Raw())
		raw = strings.TrimSuffix(raw, `"`)
		if i := strings.LastIndex(raw, `"`); i >= 0 {
			raw = raw[i+1:]
		}
		raw = strings.Join(strings.Fields(strings.ReplaceAll(raw, "\\\n", " ")), "")
		if denyAction.MatchString(raw) {
			return true
		}
	}
	return false
}

// hasDotSegment reports a "." or ".." path segment, after decoding.
func hasDotSegment(p string) bool {
	for _, seg := range strings.Split(p, "/") {
		if seg == "." || seg == ".." {
			return true
		}
	}
	return false
}
