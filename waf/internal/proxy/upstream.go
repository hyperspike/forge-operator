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
	"errors"
	"log/slog"
	"net"
	"net/url"
	"sync/atomic"
	"time"
)

const (
	schemeHTTPS = "https"
	// upstreamDialTimeout bounds the check that the primary upstream
	// accepts connections.
	upstreamDialTimeout = time.Second
	// DefaultUpstreamCheckInterval is how often the primary upstream is
	// checked when a fallback is set.
	DefaultUpstreamCheckInterval = 2 * time.Second
)

// Upstreams is where requests go: Primary while it accepts connections,
// and Fallback, if set, while it doesn't. A Service with no ready pods
// refuses connections, so a fallback lets the WAF skip a next hop that is
// down, such as Anubis in front of the forge, without being reconfigured.
type Upstreams struct {
	Primary  *url.URL
	Fallback *url.URL

	fallingBack atomic.Bool
	// onChange is told whether the fallback is in use, for the metric.
	onChange func(fallingBack bool)
}

// Current is the upstream a request goes to now.
func (u *Upstreams) Current() *url.URL {
	if u.Fallback != nil && u.fallingBack.Load() {
		return u.Fallback
	}
	return u.Primary
}

// isPrimary reports whether host is the primary upstream's.
func (u *Upstreams) isPrimary(host string) bool {
	return host == u.Primary.Host
}

// set records whether the primary is down, logging and counting a change.
func (u *Upstreams) set(down bool) {
	if u.Fallback == nil || u.fallingBack.Swap(down) == down {
		return
	}
	if down {
		slog.Warn("the upstream refuses connections; forwarding to the fallback",
			slog.String("upstream", u.Primary.String()), slog.String("fallback", u.Fallback.String()))
	} else {
		slog.Info("the upstream accepts connections again; forwarding to it",
			slog.String("upstream", u.Primary.String()))
	}
	if u.onChange != nil {
		u.onChange(down)
	}
}

// primaryRefused marks the primary down after a request to it failed to
// connect, without waiting for the next check.
func (u *Upstreams) primaryRefused(err error) {
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "dial" {
		u.set(true)
	}
}

// check dials the primary and records whether it answered.
func (u *Upstreams) check(ctx context.Context) {
	if u.Fallback == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, upstreamDialTimeout)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", hostPort(u.Primary))
	if err == nil {
		_ = conn.Close()
	}
	u.set(err != nil)
}

// run checks the primary every interval until ctx is done.
func (u *Upstreams) run(ctx context.Context, every time.Duration) {
	if u.Fallback == nil {
		return
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			u.check(ctx)
		}
	}
}

// hostPort is u's host with the scheme's port when it names none.
func hostPort(u *url.URL) string {
	if u.Port() != "" {
		return u.Host
	}
	port := "80"
	if u.Scheme == schemeHTTPS {
		port = "443"
	}
	return net.JoinHostPort(u.Hostname(), port)
}
