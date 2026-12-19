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

package tlsproxy

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writePair writes a self-signed certificate for 127.0.0.1 with the given
// serial, and returns it.
func writePair(t *testing.T, dir string, serial int64, mod time.Time) *x509.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		Subject:      pkix.Name{CommonName: "mcp"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certFile, keyFile := filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{certFile, keyFile} {
		if err := os.Chtimes(f, mod, mod); err != nil {
			t.Fatal(err)
		}
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

func TestCertLoaderReloadsChangedFiles(t *testing.T) {
	dir := t.TempDir()
	start := time.Now().Add(-time.Minute)
	writePair(t, dir, 1, start)
	l := &certLoader{certFile: filepath.Join(dir, "tls.crt"), keyFile: filepath.Join(dir, "tls.key")}
	serial := func() int64 {
		t.Helper()
		c, err := l.load()
		if err != nil {
			t.Fatal(err)
		}
		leaf, err := x509.ParseCertificate(c.Certificate[0])
		if err != nil {
			t.Fatal(err)
		}
		return leaf.SerialNumber.Int64()
	}
	if got := serial(); got != 1 {
		t.Fatalf("serial = %d, want 1", got)
	}
	writePair(t, dir, 2, start.Add(30*time.Second))
	if got := serial(); got != 2 {
		t.Fatalf("after renewal serial = %d, want 2", got)
	}
	// A half-written pair keeps the certificate that worked.
	if err := os.WriteFile(l.keyFile, []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := serial(); got != 2 {
		t.Fatalf("with a broken key serial = %d, want 2", got)
	}
}

func TestCertLoaderFailsWithoutAPair(t *testing.T) {
	dir := t.TempDir()
	l := &certLoader{certFile: filepath.Join(dir, "tls.crt"), keyFile: filepath.Join(dir, "tls.key")}
	if _, err := l.load(); err == nil {
		t.Fatal("loading missing files succeeded")
	}
}

// seen is what the upstream received.
type seen struct {
	host, origin, fetchSite, auth, forwardedProto string
}

func upstream(t *testing.T) (*url.URL, chan seen) {
	t.Helper()
	got := make(chan seen, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- seen{r.Host, r.Header.Get("Origin"), r.Header.Get("Sec-Fetch-Site"),
			r.Header.Get("Authorization"), r.Header.Get("X-Forwarded-Proto")}
		if r.URL.Path == "/stream" {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "data: one\n\n")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		_, _ = fmt.Fprint(w, "ok")
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return u, got
}

func TestHandlerForwardsWithTheUpstreamHost(t *testing.T) {
	up, got := upstream(t)
	h := Handler(up)
	req := httptest.NewRequest(http.MethodPost, "https://git-mcp.default.svc/mcp", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer bot-token")
	req.Header.Set("Origin", "https://git-mcp.default.svc")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %q", rec.Code, rec.Body)
	}
	s := <-got
	if s.host != up.Host {
		t.Errorf("upstream Host = %q, want %q", s.host, up.Host)
	}
	if s.origin != "" || s.fetchSite != "" {
		t.Errorf("browser headers reached the upstream: origin %q, sec-fetch-site %q", s.origin, s.fetchSite)
	}
	if s.auth != "Bearer bot-token" {
		t.Errorf("Authorization = %q", s.auth)
	}
	if s.forwardedProto != "https" {
		t.Errorf("X-Forwarded-Proto = %q", s.forwardedProto)
	}
}

func TestHandlerRefusesCrossOriginRequests(t *testing.T) {
	up, got := upstream(t)
	h := Handler(up)
	for _, method := range []string{http.MethodPost, http.MethodGet} {
		req := httptest.NewRequest(method, "https://git-mcp.default.svc/mcp", nil)
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s: status = %d, want 403", method, rec.Code)
		}
	}
	select {
	case s := <-got:
		t.Fatalf("a cross-origin request reached the upstream: %+v", s)
	default:
	}
}

func TestPassthroughHandlerKeepsTheClientsHeaders(t *testing.T) {
	got := make(chan http.Header, 1)
	hosts := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.Header.Clone()
		hosts <- r.Host
		_, _ = fmt.Fprint(w, "ok")
	}))
	t.Cleanup(srv.Close)
	up, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	h := PassthroughHandler(up)
	// A cross-site form post, such as an identity provider's, which
	// Handler would refuse.
	req := httptest.NewRequest(http.MethodPost, "https://git.example.com/user/oauth2/idp/callback", strings.NewReader("code=1"))
	req.Header.Set("Origin", "https://idp.example.com")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	req.Header.Set("X-Real-IP", "203.0.113.7")
	req.Header.Set("X-Forwarded-For", "203.0.113.7")
	req.Header.Set("X-Forwarded-Proto", "https")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %q", rec.Code, rec.Body)
	}
	hdr := <-got
	if host := <-hosts; host != "git.example.com" {
		t.Errorf("upstream Host = %q, want the client's", host)
	}
	for name, want := range map[string]string{
		"Origin":            "https://idp.example.com",
		"Sec-Fetch-Site":    "cross-site",
		"X-Real-Ip":         "203.0.113.7",
		"X-Forwarded-For":   "203.0.113.7",
		"X-Forwarded-Proto": "https",
	} {
		if v := hdr.Get(name); v != want {
			t.Errorf("%s = %q, want %q", name, v, want)
		}
	}
}

func TestRunServesTLSAndStreams(t *testing.T) {
	dir := t.TempDir()
	leaf := writePair(t, dir, 1, time.Now())
	up, _ := upstream(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Config{Listen: addr, Upstream: up,
			CertFile: filepath.Join(dir, "tls.crt"), KeyFile: filepath.Join(dir, "tls.key")})
	}()
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}}
	var resp *http.Response
	for range 50 {
		if resp, err = client.Get("https://" + addr + "/stream"); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	// The first event arrives while the upstream is still streaming.
	line, err := bufio.NewReader(resp.Body).ReadString('\n')
	if err != nil || line != "data: one\n" {
		t.Fatalf("first line = %q, %v", line, err)
	}
	_ = resp.Body.Close()

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run = %v", err)
		}
	case <-time.After(shutdownTimeout + 5*time.Second):
		t.Fatal("Run didn't stop")
	}
}

func TestRunNeedsACertificate(t *testing.T) {
	up, _ := upstream(t)
	dir := t.TempDir()
	err := Run(context.Background(), Config{Listen: "127.0.0.1:0", Upstream: up,
		CertFile: filepath.Join(dir, "tls.crt"), KeyFile: filepath.Join(dir, "tls.key")})
	if err == nil {
		t.Fatal("Run started without a certificate")
	}
}
