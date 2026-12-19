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

// Package tlsproxy terminates TLS in front of a server in the same pod that
// can only serve plain HTTP, such as gitea-mcp or Anubis. The server listens
// on loopback, so only the proxy can reach it.
package tlsproxy

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"sync"
	"time"
)

const (
	// readHeaderTimeout bounds slow header reads; it doesn't limit the
	// streamed responses MCP sends.
	readHeaderTimeout = 10 * time.Second
	// shutdownTimeout is how long in-flight requests get once the pod is
	// stopping.
	shutdownTimeout = 20 * time.Second
)

// Config is where the proxy listens, what it forwards to, and its
// certificate.
type Config struct {
	// Listen is the address to serve TLS on, such as :8443.
	Listen string
	// Upstream is the plain-HTTP server to forward to, such as
	// http://127.0.0.1:8080.
	Upstream *url.URL
	// CertFile and KeyFile are the PEM certificate and key, as cert-manager
	// writes them into a mounted Secret.
	CertFile, KeyFile string
	// Passthrough forwards requests as they arrive, with PassthroughHandler,
	// in place of Handler's MCP checks.
	Passthrough bool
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

// Handler forwards requests to upstream. It runs the cross-origin check
// gitea-mcp runs on every MCP request, against the Host the client sent,
// then drops the browser headers it checked: the request reaches the
// upstream with the upstream's loopback Host, which the MCP SDK requires
// of a request arriving on loopback, and which a browser's Origin would no
// longer match.
func Handler(upstream *url.URL) http.Handler {
	protection := http.NewCrossOriginProtection()
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(upstream)
			pr.SetXForwarded()
			pr.Out.Header.Del("Origin")
			pr.Out.Header.Del("Sec-Fetch-Site")
		},
		// MCP streams server-sent events; send each as it is written.
		FlushInterval: -1,
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		check := r
		// The check exempts safe methods; MCP asks for Origin validation on
		// every request.
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			check = r.Clone(r.Context())
			check.Method = http.MethodPost
		}
		if err := protection.Check(check); err != nil {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		proxy.ServeHTTP(w, r)
	})
}

// PassthroughHandler forwards requests to upstream unchanged: their Host,
// Origin and forwarding headers (X-Real-IP, X-Forwarded-*) are the ones the
// ingress controller or Gateway sent, which Anubis judges the client by and
// passes on to the forge. The proxy is a hop inside the pod, so it adds no
// forwarding headers of its own.
func PassthroughHandler(upstream *url.URL) http.Handler {
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(upstream)
			pr.Out.Host = pr.In.Host
			// Rewrite drops these from the outbound request; restore the
			// ones the client sent.
			for _, h := range []string{"X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto"} {
				if v, ok := pr.In.Header[h]; ok {
					pr.Out.Header[h] = v
				}
			}
		},
		FlushInterval: -1,
	}
}

// Run serves the proxy until ctx is done, then lets in-flight requests
// finish. It fails at once when the certificate can't be loaded.
func Run(ctx context.Context, cfg Config) error {
	if cfg.Upstream == nil || cfg.Upstream.Host == "" {
		return errors.New("tls-proxy: an upstream URL is required")
	}
	certs := &certLoader{certFile: cfg.CertFile, keyFile: cfg.KeyFile}
	if _, err := certs.load(); err != nil {
		return fmt.Errorf("tls-proxy: loading the certificate: %w", err)
	}
	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return err
	}
	handler := Handler(cfg.Upstream)
	if cfg.Passthrough {
		handler = PassthroughHandler(cfg.Upstream)
	}
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: readHeaderTimeout,
		TLSConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
			GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
				return certs.load()
			},
			// HTTP/2 stays off, as on anvil's other servers, for the Rapid
			// Reset CVEs.
			NextProtos: []string{"http/1.1"},
		},
		ErrorLog: slog.NewLogLogger(slog.Default().Handler(), slog.LevelWarn),
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.ServeTLS(ln, "", "") }()
	slog.Info("serving TLS", slog.String("address", ln.Addr().String()), slog.String("upstream", cfg.Upstream.String()))
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shutdown); err != nil {
		return err
	}
	if err := <-errc; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
