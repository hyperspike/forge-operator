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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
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

	"hyperspike.io/forge-operator/waf/rules"
)

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func eventually(t *testing.T, what string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func get(c *http.Client, u string) (int, string) {
	resp, err := c.Get(u)
	if err != nil {
		return 0, err.Error()
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// writeRules writes a file into dir as the kubelet updates a ConfigMap
// volume: a new ..data directory, swapped in by renaming a symlink.
func writeRules(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	data := filepath.Join(dir, fmt.Sprintf("..%d", time.Now().UnixNano()))
	if err := os.Mkdir(data, 0o750); err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(data, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(dir, name)
		if _, err := os.Lstat(link); os.IsNotExist(err) {
			if err := os.Symlink(filepath.Join("..data", name), link); err != nil {
				t.Fatal(err)
			}
		}
	}
	tmp := filepath.Join(dir, "..data_tmp")
	if err := os.Symlink(filepath.Base(data), tmp); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, filepath.Join(dir, "..data")); err != nil {
		t.Fatal(err)
	}
}

func TestRunReloadsTheRulesDirectory(t *testing.T) {
	up := newUpstream(t)
	u, _ := url.Parse(up.URL)
	dir := t.TempDir()
	deny := func(path string) string {
		return fmt.Sprintf(`SecRule REQUEST_FILENAME "@streq %s" "id:1600,phase:1,deny,status:403,log,msg:'patched'"`, path)
	}
	writeRules(t, dir, map[string]string{"after-10-patch.conf": deny("/a")})

	cfg := Config{
		Listen: freeAddr(t), AdminListen: freeAddr(t), Upstream: u,
		RulesDir: dir, ReloadInterval: 20 * time.Millisecond, Setup: block(1),
		UpstreamHealthPath: "/api/healthz",
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, cfg) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	c := &http.Client{Timeout: 5 * time.Second}
	base, admin := "http://"+cfg.Listen, "http://"+cfg.AdminListen
	var firstHash string
	eventually(t, "readiness", func() bool {
		code, body := get(c, admin+"/readyz")
		firstHash = strings.TrimSpace(body)
		return code == http.StatusOK
	})
	if code, _ := get(c, base+"/a"); code != http.StatusForbidden {
		t.Fatalf("/a: %d, want the patch to block it", code)
	}
	if code, _ := get(c, base+"/b"); code != http.StatusOK {
		t.Fatalf("/b: %d", code)
	}

	writeRules(t, dir, map[string]string{"after-10-patch.conf": deny("/b")})
	eventually(t, "the new rules", func() bool { code, _ := get(c, base+"/b"); return code == http.StatusForbidden })
	if code, _ := get(c, base+"/a"); code != http.StatusOK {
		t.Fatalf("/a after the reload: %d", code)
	}
	_, hash := get(c, admin+"/readyz")
	if strings.TrimSpace(hash) == firstHash {
		t.Fatal("readyz reports the old hash")
	}

	// A bad edit keeps the rules in use, and counts.
	writeRules(t, dir, map[string]string{"after-10-patch.conf": `SecRule ARGS "@nope x" "id:1601,phase:1,deny"`})
	eventually(t, "the reload error", func() bool {
		_, m := get(c, admin+"/metrics")
		return strings.Contains(m, "forge_waf_rules_reload_errors_total 1")
	})
	if code, _ := get(c, base+"/b"); code != http.StatusForbidden {
		t.Fatalf("a bad edit dropped the rules in use: %d", code)
	}
	_, m := get(c, admin+"/metrics")
	if !strings.Contains(m, fmt.Sprintf(`forge_waf_rules_loaded{crs_version="%s",hash=%q} 1`, rules.CRSVersion, strings.TrimSpace(hash))) {
		t.Fatalf("metrics don't name the loaded set:\n%s", m)
	}
}

func TestReadyzChecksTheUpstream(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/healthz" {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer up.Close()
	u, _ := url.Parse(up.URL)
	m := NewMetrics()
	e := NewEngine(rules.DefaultSetup(), m)
	cfg := Config{Upstream: u, UpstreamHealthPath: "/api/healthz"}
	mux := adminMux(e, m, http.DefaultTransport, &Upstreams{Primary: u}, cfg)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("readyz without rules: %d", rec.Code)
	}
	if err := e.Load(rules.Set{}); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "upstream") {
		t.Fatalf("readyz with the upstream down: %d %s", rec.Code, rec.Body)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("healthz: %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/upstream/healthz", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("upstream/healthz with the upstream down: %d", rec.Code)
	}
	// The loaded rules are reported whatever the upstream's state.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/rules", nil))
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != e.Hash() {
		t.Fatalf("rules: %d %q, want %s", rec.Code, rec.Body, e.Hash())
	}
}

// issue writes a CA and a certificate it signs for names, and returns the
// CA's PEM file and the pair's files.
func issue(t *testing.T, dir string, names ...string) (caFile, certFile, keyFile string) {
	t.Helper()
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	caTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	ca, _ := x509.ParseCertificate(caDER)
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: names[0]}, DNSNames: names,
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:   time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, _ := x509.MarshalECPrivateKey(key)
	caFile, certFile, keyFile = filepath.Join(dir, "ca.crt"), filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	for f, b := range map[string][]byte{
		caFile:   pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}),
		certFile: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		keyFile:  pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}),
	} {
		if err := os.WriteFile(f, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return caFile, certFile, keyFile
}

func TestTLSInAndOut(t *testing.T) {
	dir := t.TempDir()
	caFile, certFile, keyFile := issue(t, dir, "forge.default.svc")
	// The upstream serves the certificate too, as the forge would with
	// spec.tls; the WAF verifies it with the CA.
	up := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "forge")
	}))
	pair, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		t.Fatal(err)
	}
	up.TLS = &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}
	up.StartTLS()
	defer up.Close()
	u, _ := url.Parse(up.URL)

	cfg := Config{
		Listen: freeAddr(t), AdminListen: freeAddr(t), Upstream: u,
		UpstreamCA: caFile, UpstreamServerName: "forge.default.svc",
		CertFile: certFile, KeyFile: keyFile, Setup: rules.DefaultSetup(),
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, cfg) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()

	pem, _ := os.ReadFile(caFile)
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(pem)
	c := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
	}}
	eventually(t, "TLS", func() bool { code, body := get(c, "https://"+cfg.Listen+"/"); return code == 200 && body == "forge" })

	// An upstream whose certificate doesn't verify is refused.
	bad := cfg
	bad.Listen, bad.AdminListen, bad.UpstreamServerName = freeAddr(t), freeAddr(t), "someone-else.default.svc"
	ctx2, cancel2 := context.WithCancel(context.Background())
	done2 := make(chan error, 1)
	go func() { done2 <- Run(ctx2, bad) }()
	defer func() {
		cancel2()
		if err := <-done2; err != nil {
			t.Error(err)
		}
	}()
	eventually(t, "a refused upstream", func() bool { code, _ := get(c, "https://"+bad.Listen+"/"); return code == http.StatusBadGateway })
}
