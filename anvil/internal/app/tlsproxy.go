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

package app

import (
	"context"
	"flag"
	"log/slog"
	"net/url"
	"os"
	"os/signal"
	"syscall"

	"hyperspike.io/forge-operator/anvil/internal/tlsproxy"
)

// tlsProxyCommand terminates TLS for a plain-HTTP server in the same pod:
// the operator runs it in front of gitea-mcp and Anubis on a Forge with
// spec.tls. It needs no backend, database or Kubernetes access.
const tlsProxyCommand = "tls-proxy"

// runTLSProxy parses the subcommand's flags, serves until SIGTERM, and
// returns the exit code.
func runTLSProxy(args []string) int {
	fs := flag.NewFlagSet(tlsProxyCommand, flag.ContinueOnError)
	listen := fs.String("listen", ":8443", "The address to serve TLS on.")
	upstream := fs.String("upstream", "http://127.0.0.1:8080", "The plain-HTTP server to forward to.")
	cert := fs.String("cert", "/etc/tls/tls.crt", "The PEM certificate, reloaded when it changes.")
	key := fs.String("key", "/etc/tls/tls.key", "The PEM key, reloaded when it changes.")
	passthrough := fs.Bool("passthrough", false,
		"Forward requests unchanged, keeping their Host, Origin and forwarding headers, without the MCP cross-origin check.")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	u, err := url.Parse(*upstream)
	if err != nil {
		slog.Error("tls-proxy: bad upstream", slog.String("upstream", *upstream), slog.String("error", err.Error()))
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := tlsproxy.Run(ctx, tlsproxy.Config{Listen: *listen, Upstream: u, CertFile: *cert, KeyFile: *key, Passthrough: *passthrough}); err != nil {
		slog.Error("tls-proxy failed", slog.String("error", err.Error()))
		return 1
	}
	return 0
}
