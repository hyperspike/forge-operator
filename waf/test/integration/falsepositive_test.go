//go:build integration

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

// Package integration drives real forge traffic through forge-waf in Block
// mode, at paranoia levels 1 and 2, in front of Gitea and Forgejo
// containers: git, LFS, packages, the Actions runner protocol, the API and
// the web UI, with code in every field that takes it. The WAF must block
// none of it.
package integration

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	tcexec "github.com/testcontainers/testcontainers-go/exec"
	"github.com/testcontainers/testcontainers-go/wait"

	"hyperspike.io/forge-operator/waf/internal/proxy"
	"hyperspike.io/forge-operator/waf/rules"
)

// The forge images are the ones the operator deploys. GITEA_IMAGE and
// FORGEJO_IMAGE override them.
const (
	defaultGiteaImage   = "gitea/gitea:28.5.0"
	defaultForgejoImage = "codeberg.org/forgejo/forgejo:17.0.5"

	owner    = "alice"
	password = "c0rrect-h0rse-Battery-staple!42"
	repo     = "demo"
)

type forgeKind struct{ name, image, binary string }

func forgeKinds() []forgeKind {
	return []forgeKind{
		{"gitea", envOr("GITEA_IMAGE", defaultGiteaImage), "gitea"},
		{"forgejo", envOr("FORGEJO_IMAGE", defaultForgejoImage), "forgejo"},
	}
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// pushMiB is the size of the random file pushed, over the WAF's 13 MiB body
// limit. WAF_PUSH_MIB raises it, to 500 for the design's large push.
func pushMiB() int {
	if n, err := strconv.Atoi(os.Getenv("WAF_PUSH_MIB")); err == nil && n > 0 {
		return n
	}
	return 32
}

func TestNoFalsePositives(t *testing.T) {
	for _, kind := range forgeKinds() {
		t.Run(kind.name, func(t *testing.T) {
			env := start(t, kind)
			for _, pl := range []int{1, 2} {
				t.Run(fmt.Sprintf("PL%d", pl), func(t *testing.T) {
					env.load(t, pl)
					env.run(t, pl)
				})
			}
		})
	}
}

// env is a forge behind an in-process forge-waf.
type env struct {
	kind      forgeKind
	container testcontainers.Container
	engine    *proxy.Engine
	metrics   *proxy.Metrics
	audit     *syncBuffer
	// waf is the WAF's URL, the forge's ROOT_URL.
	waf   string
	token string
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) take() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.b.String()
	s.b.Reset()
	return out
}

func start(t *testing.T, kind forgeKind) *env {
	t.Helper()
	ctx := context.Background()
	// The WAF's address must be known before the forge starts: it is the
	// forge's ROOT_URL, which clone and LFS URLs are built from.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	e := &env{kind: kind, audit: &syncBuffer{}, waf: "http://" + ln.Addr().String()}
	ctr, err := testcontainers.Run(ctx, kind.image,
		testcontainers.WithExposedPorts("3000/tcp"),
		testcontainers.WithEnv(map[string]string{
			"GITEA__security__INSTALL_LOCK":              "true",
			"GITEA__database__DB_TYPE":                   "sqlite3",
			"GITEA__server__ROOT_URL":                    e.waf + "/",
			"GITEA__server__OFFLINE_MODE":                "true",
			"GITEA__server__LFS_START_SERVER":            "true",
			"GITEA__service__DISABLE_REGISTRATION":       "true",
			"GITEA__log__LEVEL":                          "Warn",
			"GITEA__actions__ENABLED":                    "true",
			"GITEA__packages__ENABLED":                   "true",
			"GITEA__migrations__ALLOW_LOCALNETWORKS":     "true",
			"GITEA__migrations__ALLOW_UNENCRYPTED":       "true",
			"GITEA__webhook__ALLOWED_HOST_LIST":          "*",
			"GITEA__repository__ENABLE_PUSH_CREATE_USER": "true",
			// The WAF is on the host, not loopback, from the forge's side.
			"GITEA__security__REVERSE_PROXY_TRUSTED_PROXIES": "*",
		}),
		testcontainers.WithWaitStrategyAndDeadline(3*time.Minute,
			wait.ForHTTP("/api/healthz").WithPort("3000/tcp").WithStatusCodeMatcher(func(s int) bool { return s == 200 }),
		),
	)
	if ctr != nil {
		t.Cleanup(func() { _ = ctr.Terminate(context.Background()) })
	}
	if err != nil {
		t.Fatalf("starting %s: %v", kind.image, err)
	}
	e.container = ctr
	endpoint, err := ctr.PortEndpoint(ctx, "3000/tcp", "http")
	if err != nil {
		t.Fatal(err)
	}
	upstream, _ := url.Parse(endpoint)

	e.metrics = proxy.NewMetrics()
	e.engine = proxy.NewEngine(rules.Setup{Mode: rules.Block, ParanoiaLevel: 1, InboundAnomalyThreshold: 5}, e.metrics)
	e.load(t, 1)
	srv := &http.Server{
		Handler: proxy.NewHandler(proxy.HandlerConfig{
			Engine: e.engine, Metrics: e.metrics, Upstream: upstream,
			Audit: slog.New(slog.NewJSONHandler(e.audit, nil)),
		}),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	if _, err := e.cli(ctx, "admin", "user", "create", "--admin", "--username", owner, "--password", password,
		"--email", owner+"@example.com", "--must-change-password=false"); err != nil {
		t.Fatal(err)
	}
	tok, err := e.cli(ctx, "admin", "user", "generate-access-token", "--username", owner,
		"--token-name", "waf", "--scopes", "all", "--raw")
	if err != nil {
		t.Fatal(err)
	}
	e.token = lastLine(tok)
	return e
}

func (e *env) load(t *testing.T, pl int) {
	t.Helper()
	setup, err := rules.Setup{Mode: rules.Block, ParanoiaLevel: pl, InboundAnomalyThreshold: 5}.Render()
	if err != nil {
		t.Fatal(err)
	}
	if err := e.engine.Load(rules.Set{rules.SetupFile: setup}); err != nil {
		t.Fatal(err)
	}
}

func (e *env) cli(ctx context.Context, args ...string) (string, error) {
	cmd := append([]string{e.kind.binary}, args...)
	code, out, err := e.container.Exec(ctx, cmd, tcexec.Multiplexed(), tcexec.WithUser("git"))
	if err != nil {
		return "", err
	}
	b, _ := io.ReadAll(out)
	if code != 0 {
		return "", fmt.Errorf("%s exited %d: %s", strings.Join(cmd, " "), code, b)
	}
	return string(b), nil
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

// blocked is how many requests the WAF has refused.
func (e *env) blocked(t *testing.T) float64 {
	t.Helper()
	mfs, err := e.metrics.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, mf := range mfs {
		if mf.GetName() != "forge_waf_requests_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "action" && l.GetValue() == proxy.ActionBlock {
					return m.GetCounter().GetValue()
				}
			}
		}
	}
	return 0
}

// step runs one piece of traffic and fails the test if the WAF blocked
// any of it, with the audit lines that say why.
func (e *env) step(t *testing.T, name string, fn func(t *testing.T)) {
	t.Helper()
	t.Run(name, func(t *testing.T) {
		before := e.blocked(t)
		e.audit.take()
		// Deferred, so a step that stops with t.Fatal is checked too.
		defer func() {
			if after := e.blocked(t); after != before {
				t.Errorf("the WAF blocked %v requests:\n%s", after-before, e.audit.take())
			} else if t.Failed() {
				t.Logf("the WAF blocked nothing; it flagged:\n%s", e.audit.take())
			}
		}()
		fn(t)
	})
}
