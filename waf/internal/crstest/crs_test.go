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

// Package crstest runs the Core Rule Set's own regression tests through
// forge-waf, with the forge plugin loaded, so that neither the plugin nor
// the way the proxy drives Coraza breaks CRS. It follows Coraza's own
// harness (testing/coreruleset in github.com/corazawaf/coraza), whose
// overrides for the Go middleware testdata/ftw-overrides.yml copies.
package crstest

import (
	"bufio"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bmatcuk/doublestar/v4"
	crstests "github.com/corazawaf/coraza-coreruleset/crs/tests/v4"
	"github.com/corazawaf/coraza/v3/types"
	albedo "github.com/coreruleset/albedo/server"
	"github.com/coreruleset/go-ftw/v2/config"
	"github.com/coreruleset/go-ftw/v2/output"
	"github.com/coreruleset/go-ftw/v2/runner"
	"github.com/coreruleset/go-ftw/v2/test"
	"github.com/rs/zerolog"

	"hyperspike.io/forge-operator/waf/internal/proxy"
	"hyperspike.io/forge-operator/waf/rules"
)

// testing is the configuration CRS's regression tests expect
// (https://github.com/coreruleset/coreruleset/blob/main/tests/regression/README.md):
// every rule at paranoia level 4, detecting only, and a marker rule that
// writes the X-CRS-Test header to the log for go-ftw to find each test's
// lines by.
const testing900005 = `SecAction "id:900005,\
  phase:1,\
  nolog,\
  pass,\
  ctl:ruleEngine=DetectionOnly,\
  ctl:ruleRemoveById=910000,\
  setvar:tx.blocking_paranoia_level=4,\
  setvar:tx.crs_validate_utf8_encoding=1,\
  setvar:tx.arg_name_length=100,\
  setvar:tx.arg_length=400,\
  setvar:tx.total_arg_length=64000,\
  setvar:tx.max_num_args=255,\
  setvar:tx.max_file_size=64100,\
  setvar:tx.combined_file_sizes=65535"

SecRule REQUEST_HEADERS:X-CRS-Test "@rx ^.*$" \
  "id:999999,\
  phase:1,\
  pass,\
  t:none,\
  log,\
  msg:'X-CRS-Test %{MATCHED_VAR}',\
  ctl:ruleRemoveById=1-999999"
`

func TestCRSRegression(t *testing.T) {
	if testing.Short() {
		t.Skip("the CRS regression suite takes a minute")
	}
	logPath := filepath.Join(t.TempDir(), "error.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = logFile.Close() }()
	var mu sync.Mutex
	w := bufio.NewWriter(logFile)

	m := proxy.NewMetrics()
	engine := proxy.NewEngine(rules.DefaultSetup(), m)
	engine.Observe = func(rule types.MatchedRule) {
		mu.Lock()
		defer mu.Unlock()
		_, _ = io.WriteString(w, rule.ErrorLog()+"\n")
		_ = w.Flush()
	}
	if err := engine.Load(rules.Set{"before-00-crs-tests.conf": testing900005}); err != nil {
		t.Fatal(err)
	}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		albedo.Handler().ServeHTTP(w, r)
	}))
	defer backend.Close()
	up, _ := url.Parse(backend.URL)
	srv := httptest.NewServer(proxy.NewHandler(proxy.HandlerConfig{
		Engine: engine, Metrics: m, Upstream: up,
		Audit: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}))
	defer srv.Close()

	var tests []*test.FTWTest
	err = doublestar.GlobWalk(crstests.FS, "**/*.yaml", func(path string, _ fs.DirEntry) error {
		// The response rules aren't loaded: forge-waf doesn't inspect
		// responses.
		if strings.HasPrefix(path, "RESPONSE-") {
			return nil
		}
		b, err := fs.ReadFile(crstests.FS, path)
		if err != nil {
			return err
		}
		ft, err := test.GetTestFromYaml(b, path)
		if err != nil {
			return err
		}
		tests = append(tests, ft)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(tests) == 0 {
		t.Fatal("no tests")
	}

	u, _ := url.Parse(srv.URL)
	host := u.Hostname()
	port, _ := strconv.Atoi(u.Port())
	zerolog.SetGlobalLevel(zerolog.WarnLevel)
	cfg, err := config.NewConfigFromFile("testdata/ftw.yml")
	if err != nil {
		t.Fatal(err)
	}
	cfg.LogFile = logPath
	cfg.TestOverride.Overrides.DestAddr = &host
	cfg.TestOverride.Overrides.Port = &port
	rc := config.NewRunnerConfiguration(cfg)
	rc.ReadTimeout = 5 * time.Second
	if err := rc.LoadPlatformOverrides("testdata/ftw-overrides.yml"); err != nil {
		t.Fatal(err)
	}
	res, err := runner.Run(rc, tests, output.NewOutput("quiet", os.Stdout))
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%d run, %d ignored", len(res.Stats.Success)+len(res.Stats.Failed), len(res.Stats.Ignored))
	if len(res.Stats.Failed) > 0 {
		t.Errorf("%d failed: %v", len(res.Stats.Failed), res.Stats.Failed)
	}
}
