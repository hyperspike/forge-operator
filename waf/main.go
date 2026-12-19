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

// forge-waf is a web application firewall for Gitea and Forgejo: a
// reverse proxy that inspects each request with Coraza and the OWASP Core
// Rule Set, tuned for a forge, before it reaches the forge.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	"hyperspike.io/forge-operator/waf/internal/proxy"
	"hyperspike.io/forge-operator/waf/rules"
)

// version is set at build time.
var version = "dev"

func main() {
	os.Exit(run())
}

func run() int {
	var (
		listen       = flag.String("listen", ":8080", "address to serve requests on")
		adminListen  = flag.String("admin-listen", ":9090", "address to serve /healthz, /readyz and /metrics on")
		upstream     = flag.String("upstream", "", "the forge's URL, such as http://127.0.0.1:3001")
		upstreamCA   = flag.String("upstream-ca", "", "PEM CA bundle that verifies an https upstream")
		upstreamName = flag.String("upstream-server-name", "",
			"name an https upstream's certificate is checked for; default the upstream's host")
		fallback = flag.String("fallback-upstream", "",
			"URL requests go to while --upstream refuses connections, such as the forge behind Anubis")
		healthPath = flag.String("upstream-health-path", "/api/healthz",
			"upstream path /readyz requests; empty skips the check")
		tlsCert        = flag.String("tls-cert", "", "PEM certificate to serve TLS with")
		tlsKey         = flag.String("tls-key", "", "PEM key to serve TLS with")
		rulesDir       = flag.String("rules-dir", "", "rule set directory: crs-setup.conf, before-*.conf and after-*.conf")
		reloadInterval = flag.Duration("reload-interval", 10*time.Second,
			"how often the rule set directory is checked for changes")
		mode      = flag.String("mode", string(rules.Detect), "Detect or Block, when the rule set has no crs-setup.conf")
		paranoia  = flag.Int("paranoia-level", 1, "CRS paranoia level, 1 to 4, when the rule set has no crs-setup.conf")
		threshold = flag.Int("anomaly-threshold", 5,
			"inbound anomaly score that blocks, when the rule set has no crs-setup.conf")
		trusted     = flag.String("trusted-proxies", "", "comma-separated CIDRs whose X-Forwarded-For names the client")
		check       = flag.Bool("check", false, "compile the rule set directory, report, and exit")
		showVersion = flag.Bool("version", false, "print the version and exit")
	)
	flag.Parse()
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))

	if *showVersion {
		fmt.Printf("forge-waf %s (CRS %s)\n", version, rules.CRSVersion)
		return 0
	}
	setup := rules.Setup{Mode: rules.Mode(*mode), ParanoiaLevel: *paranoia, InboundAnomalyThreshold: *threshold}
	if err := setup.Validate(); err != nil {
		slog.Error("invalid setup", slog.String("error", err.Error()))
		return 2
	}
	if *check {
		return checkRules(*rulesDir, setup)
	}
	if *upstream == "" {
		slog.Error("--upstream is required")
		return 2
	}
	up, err := url.Parse(*upstream)
	if err != nil || up.Host == "" || (up.Scheme != "http" && up.Scheme != "https") {
		slog.Error("--upstream must be an http or https URL", slog.String("upstream", *upstream))
		return 2
	}
	var fallbackURL *url.URL
	if *fallback != "" {
		fallbackURL, err = url.Parse(*fallback)
		if err != nil || fallbackURL.Host == "" || (fallbackURL.Scheme != "http" && fallbackURL.Scheme != "https") {
			slog.Error("--fallback-upstream must be an http or https URL", slog.String("fallback", *fallback))
			return 2
		}
	}
	if (*tlsCert == "") != (*tlsKey == "") {
		slog.Error("--tls-cert and --tls-key go together")
		return 2
	}
	proxies, err := proxy.ParseTrustedProxies(*trusted)
	if err != nil {
		slog.Error("invalid --trusted-proxies", slog.String("error", err.Error()))
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	err = proxy.Run(ctx, proxy.Config{
		Listen:             *listen,
		AdminListen:        *adminListen,
		Upstream:           up,
		FallbackUpstream:   fallbackURL,
		UpstreamCA:         *upstreamCA,
		UpstreamServerName: *upstreamName,
		UpstreamHealthPath: *healthPath,
		CertFile:           *tlsCert,
		KeyFile:            *tlsKey,
		RulesDir:           *rulesDir,
		ReloadInterval:     *reloadInterval,
		Setup:              setup,
		TrustedProxies:     proxies,
	})
	if err != nil {
		slog.Error("forge-waf stopped", slog.String("error", err.Error()))
		return 1
	}
	return 0
}

func checkRules(dir string, setup rules.Setup) int {
	s := rules.Set{}
	if dir != "" {
		var err error
		if s, err = rules.ReadDir(dir); err != nil {
			slog.Error("reading the rules", slog.String("error", err.Error()))
			return 1
		}
	}
	if _, err := s.Compile(rules.Options{Setup: &setup}); err != nil {
		slog.Error("the rules don't compile", slog.String("error", err.Error()))
		return 1
	}
	slog.Info("the rules compile",
		slog.String("rules", s.Hash()), slog.Int("files", len(s)), slog.String("crs", rules.CRSVersion))
	return 0
}
