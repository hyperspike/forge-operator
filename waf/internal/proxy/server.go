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
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"

	"hyperspike.io/forge-operator/waf/rules"
)

const (
	// readHeaderTimeout bounds slow header reads. Bodies and responses
	// have no timeout: a clone or a push can take as long as it takes.
	readHeaderTimeout = 10 * time.Second
	idleTimeout       = 120 * time.Second
	// shutdownTimeout is how long in-flight requests get once the pod is
	// stopping.
	shutdownTimeout = 25 * time.Second
	// upstreamCheckTimeout bounds the readiness probe's call to the
	// upstream.
	upstreamCheckTimeout = 3 * time.Second
)

// Config is how the proxy runs.
type Config struct {
	// Listen is where requests are served, such as :3000.
	Listen string
	// AdminListen serves /healthz, /readyz and /metrics.
	AdminListen string
	// Upstream is the forge, or the next hop in front of it.
	Upstream *url.URL
	// FallbackUpstream, if set, takes requests while Upstream refuses
	// connections: the forge, behind a next hop that can be down.
	FallbackUpstream *url.URL
	// UpstreamCheckInterval is how often Upstream is checked when
	// FallbackUpstream is set; zero is DefaultUpstreamCheckInterval.
	UpstreamCheckInterval time.Duration
	// UpstreamCA, if set, is a PEM bundle that verifies an https
	// upstream, read again when it changes.
	UpstreamCA string
	// UpstreamServerName overrides the name an https upstream's
	// certificate is checked for, the fallback's too.
	UpstreamServerName string
	// UpstreamHealthPath is requested from the upstream by /readyz; empty
	// skips the check.
	UpstreamHealthPath string
	// CertFile and KeyFile, if set, make Listen serve TLS. They are read
	// again when they change, as cert-manager renews them.
	CertFile, KeyFile string
	// RulesDir is the rule set directory, a mounted ConfigMap. Empty means
	// no files: the Setup with CRS and the forge plugin.
	RulesDir string
	// ReloadInterval is how often RulesDir is checked for changes.
	ReloadInterval time.Duration
	// Setup applies when the rule set has no crs-setup.conf.
	Setup rules.Setup
	// TrustedProxies are the peers whose X-Forwarded-For is believed.
	TrustedProxies TrustedProxies
}

// Run serves the proxy until ctx is done, then lets in-flight requests
// finish.
func Run(ctx context.Context, cfg Config) error {
	if cfg.Upstream == nil || cfg.Upstream.Host == "" {
		return errors.New("an upstream URL is required")
	}
	metrics := NewMetrics()
	engine := NewEngine(cfg.Setup, metrics)
	reloader := &reloader{dir: cfg.RulesDir, engine: engine}
	reloader.check()
	if !engine.Ready() {
		return errors.New("no rule set compiled")
	}

	transport, err := upstreamTransports(cfg)
	if err != nil {
		return err
	}
	ups := &Upstreams{Primary: cfg.Upstream, Fallback: cfg.FallbackUpstream, onChange: func(fallingBack bool) {
		if fallingBack {
			metrics.fallback.Set(1)
		} else {
			metrics.fallback.Set(0)
		}
	}}
	ups.check(ctx)
	every := cfg.UpstreamCheckInterval
	if every <= 0 {
		every = DefaultUpstreamCheckInterval
	}
	handler := NewHandler(HandlerConfig{
		Engine:         engine,
		Metrics:        metrics,
		Upstreams:      ups,
		Transport:      transport,
		TrustedProxies: cfg.TrustedProxies,
		Audit:          slog.Default(),
	})
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       idleTimeout,
		ErrorLog:          slog.NewLogLogger(slog.Default().Handler(), slog.LevelWarn),
		// HTTP/2 stays off, for the Rapid Reset CVEs, as on anvil's
		// servers. An ingress controller speaks HTTP/1.1 to its backends.
		TLSNextProto: map[string]func(*http.Server, *tls.Conn, http.Handler){},
	}
	if cfg.CertFile != "" {
		certs := &certLoader{certFile: cfg.CertFile, keyFile: cfg.KeyFile}
		if _, err := certs.load(); err != nil {
			return fmt.Errorf("loading the certificate: %w", err)
		}
		srv.TLSConfig = &tls.Config{
			MinVersion:     tls.VersionTLS12,
			GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return certs.load() },
			NextProtos:     []string{"http/1.1"},
		}
	}
	admin := &http.Server{
		Handler:           adminMux(engine, metrics, transport, ups, cfg),
		ReadHeaderTimeout: readHeaderTimeout,
	}

	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return err
	}
	adminLn, err := net.Listen("tcp", cfg.AdminListen)
	if err != nil {
		_ = ln.Close()
		return err
	}
	errc := make(chan error, 2)
	go func() {
		if srv.TLSConfig != nil {
			errc <- srv.ServeTLS(ln, "", "")
			return
		}
		errc <- srv.Serve(ln)
	}()
	go func() { errc <- admin.Serve(adminLn) }()
	go reloader.run(ctx, cfg.ReloadInterval)
	go ups.run(ctx, every)
	slog.Info("forge-waf serving",
		slog.String("address", ln.Addr().String()),
		slog.Bool("tls", srv.TLSConfig != nil),
		slog.String("admin", adminLn.Addr().String()),
		slog.String("upstream", cfg.Upstream.String()),
		slog.Any("fallback", cfg.FallbackUpstream),
		slog.String("crs", rules.CRSVersion),
		slog.String("rules", engine.Hash()))

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	err = errors.Join(srv.Shutdown(shutdown), admin.Shutdown(shutdown))
	return err
}

func adminMux(engine *Engine, m *Metrics, transport http.RoundTripper, ups *Upstreams, cfg Config) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintln(w, "ok")
	})
	client := &http.Client{Transport: transport, Timeout: upstreamCheckTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	// upstream reports why the health check fails on the upstream requests
	// go to now, the fallback while it is in use, or nil.
	upstream := func(ctx context.Context) error {
		if cfg.UpstreamHealthPath == "" {
			return nil
		}
		u := *ups.Current()
		u.Path, u.RawQuery = cfg.UpstreamHealthPath, ""
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return err
		}
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		_ = resp.Body.Close()
		if resp.StatusCode >= 400 {
			return errors.New(resp.Status)
		}
		return nil
	}
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if !engine.Ready() {
			http.Error(w, "no rules loaded", http.StatusServiceUnavailable)
			return
		}
		if err := upstream(r.Context()); err != nil {
			http.Error(w, "upstream: "+err.Error(), http.StatusServiceUnavailable)
			return
		}
		_, _ = fmt.Fprintln(w, engine.Hash())
	})
	// The upstream's health alone, for a probe of the upstream that can't
	// reach it itself: a sidecar's forge listens on loopback, which the
	// kubelet can't reach.
	mux.HandleFunc("GET /upstream/healthz", func(w http.ResponseWriter, r *http.Request) {
		if err := upstream(r.Context()); err != nil {
			http.Error(w, "upstream: "+err.Error(), http.StatusServiceUnavailable)
			return
		}
		_, _ = fmt.Fprintln(w, "ok")
	})
	// The loaded rule set's hash, whatever the upstream's state, for the
	// operator to see whether a change has reached the WAF.
	mux.HandleFunc("GET /rules", func(w http.ResponseWriter, _ *http.Request) {
		if !engine.Ready() {
			http.Error(w, "no rules loaded", http.StatusServiceUnavailable)
			return
		}
		_, _ = fmt.Fprintln(w, engine.Hash())
	})
	mux.Handle("GET /metrics", promhttp.HandlerFor(m.Registry, promhttp.HandlerOpts{}))
	return mux
}

// reloader loads the rule set directory when its contents change.
type reloader struct {
	dir    string
	engine *Engine
	last   string
}

func (r *reloader) run(ctx context.Context, every time.Duration) {
	if r.dir == "" || every <= 0 {
		return
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			r.check()
		}
	}
}

// check loads the directory if it changed since the last check. A set
// that fails to compile is logged and counted, and the loaded one stays.
// The first check always leaves a set loaded: when the directory can't be
// compiled, the proxy starts with CRS and the plugin alone, under the
// directory's crs-setup.conf if that compiles, so a forge in Block mode
// doesn't come up in the flags' mode instead.
func (r *reloader) check() {
	s := rules.Set{}
	if r.dir != "" {
		var err error
		if s, err = rules.ReadDir(r.dir); err != nil {
			slog.Error("reading the rules", slog.String("dir", r.dir), slog.String("error", err.Error()))
			r.fallback(nil)
			return
		}
	}
	hash := s.Hash()
	if hash == r.last {
		return
	}
	r.last = hash
	if err := r.engine.Load(s); err != nil {
		slog.Error("the rules don't compile; keeping the rules in use",
			slog.String("rules", hash), slog.String("in_use", r.engine.Hash()), slog.String("error", err.Error()))
		r.fallback(s)
		return
	}
	slog.Info("rules loaded", slog.String("rules", hash), slog.Int("files", len(s)))
}

func (r *reloader) fallback(s rules.Set) {
	if r.engine.Ready() {
		return
	}
	if setup, ok := s[rules.SetupFile]; ok {
		err := r.engine.Load(rules.Set{rules.SetupFile: setup})
		if err == nil {
			slog.Warn("serving the built-in rules under the directory's crs-setup.conf")
			return
		}
		slog.Error("compiling the built-in rules under the directory's crs-setup.conf", slog.String("error", err.Error()))
	}
	if err := r.engine.Load(rules.Set{}); err != nil {
		slog.Error("compiling the built-in rules", slog.String("error", err.Error()))
	}
}

// upstreamTransports reaches the upstream and the fallback, each with its
// own transport, since each certificate is checked for its own host.
func upstreamTransports(cfg Config) (http.RoundTripper, error) {
	primary, err := upstreamTransport(cfg, cfg.Upstream)
	if err != nil || cfg.FallbackUpstream == nil {
		return primary, err
	}
	fallback, err := upstreamTransport(cfg, cfg.FallbackUpstream)
	if err != nil {
		return nil, err
	}
	return &routeTransport{primaryHost: cfg.Upstream.Host, primary: primary, fallback: fallback}, nil
}

// routeTransport sends a request to the primary's transport or the
// fallback's, by its host.
type routeTransport struct {
	primaryHost       string
	primary, fallback http.RoundTripper
}

func (t *routeTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host == t.primaryHost {
		return t.primary.RoundTrip(r)
	}
	return t.fallback.RoundTrip(r)
}

// upstreamTransport reaches target, verifying it when https with
// UpstreamCA when it is set.
func upstreamTransport(cfg Config, target *url.URL) (http.RoundTripper, error) {
	t, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return nil, errors.New("http.DefaultTransport is not an *http.Transport")
	}
	t = t.Clone()
	t.MaxIdleConnsPerHost = 64
	// Responses stream as they are; the forge compresses what it wants to.
	t.DisableCompression = true
	t.ForceAttemptHTTP2 = false
	if target.Scheme != schemeHTTPS {
		return t, nil
	}
	tc := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: cfg.UpstreamServerName}
	if cfg.UpstreamCA != "" {
		ca := &caLoader{file: cfg.UpstreamCA}
		if _, err := ca.load(); err != nil {
			return nil, fmt.Errorf("loading the upstream CA: %w", err)
		}
		serverName := cfg.UpstreamServerName
		if serverName == "" {
			serverName = target.Hostname()
		}
		// The pool is read per connection so a renewed CA applies without a
		// restart; verification is the standard chain and name check.
		tc.InsecureSkipVerify = true // #nosec G402 -- VerifyConnection verifies the chain and name
		tc.VerifyConnection = func(cs tls.ConnectionState) error {
			pool, err := ca.load()
			if err != nil {
				return err
			}
			if len(cs.PeerCertificates) == 0 {
				return errors.New("the upstream sent no certificate")
			}
			inter := x509.NewCertPool()
			for _, c := range cs.PeerCertificates[1:] {
				inter.AddCert(c)
			}
			_, err = cs.PeerCertificates[0].Verify(x509.VerifyOptions{
				Roots: pool, Intermediates: inter, DNSName: serverName,
			})
			return err
		}
	}
	t.TLSClientConfig = tc
	return t, nil
}

// caLoader reads a PEM bundle again when it changes.
type caLoader struct {
	file string

	mu      sync.Mutex
	modTime time.Time
	pool    *x509.CertPool
}

func (l *caLoader) load() (*x509.CertPool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	mod, err := latestModTime(l.file)
	if err == nil && l.pool != nil && mod.Equal(l.modTime) {
		return l.pool, nil
	}
	if err == nil {
		var pem []byte
		if pem, err = os.ReadFile(l.file); err == nil {
			pool := x509.NewCertPool()
			if pool.AppendCertsFromPEM(pem) {
				l.pool, l.modTime = pool, mod
				return pool, nil
			}
			err = fmt.Errorf("%s holds no certificates", l.file)
		}
	}
	if l.pool != nil {
		slog.Warn("keeping the previous upstream CA", slog.String("error", err.Error()))
		return l.pool, nil
	}
	return nil, err
}

// certLoader serves the certificate in its files, loading them again when
// they change, so a certificate cert-manager renews applies without a
// restart.
type certLoader struct {
	certFile, keyFile string

	mu      sync.Mutex
	modTime time.Time
	cert    *tls.Certificate
}

// load reads the key pair when its files changed since the last load. A
// pair that fails to load keeps the previous one, since a Secret volume
// can be read between its two files being swapped.
func (l *certLoader) load() (*tls.Certificate, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	mod, err := latestModTime(l.certFile, l.keyFile)
	if err == nil && l.cert != nil && mod.Equal(l.modTime) {
		return l.cert, nil
	}
	if err == nil {
		var pair tls.Certificate
		if pair, err = tls.LoadX509KeyPair(l.certFile, l.keyFile); err == nil {
			l.cert, l.modTime = &pair, mod
			return l.cert, nil
		}
	}
	if l.cert != nil {
		slog.Warn("keeping the previous certificate", slog.String("error", err.Error()))
		return l.cert, nil
	}
	return nil, err
}

// latestModTime is the newest modification time of files. os.Stat follows
// the symlinks a Secret volume swaps on update.
func latestModTime(files ...string) (time.Time, error) {
	var latest time.Time
	for _, f := range files {
		st, err := os.Stat(f)
		if err != nil {
			return time.Time{}, err
		}
		if st.ModTime().After(latest) {
			latest = st.ModTime()
		}
	}
	return latest, nil
}
