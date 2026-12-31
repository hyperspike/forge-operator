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

// Package svid fetches the operator's JWT-SVIDs from the SPIFFE Workload
// API (docs/design/hagane-spiffe.md §2). One pod holds an SVID for each
// registration entry that matches it, so a caller names the SPIFFE ID it
// wants, and the audience the SVID is for.
package svid

import (
	"context"
	"errors"
	"os"
	"sync"
	"time"

	"github.com/spiffe/go-spiffe/v2/spiffeid"
	"github.com/spiffe/go-spiffe/v2/svid/jwtsvid"
	"github.com/spiffe/go-spiffe/v2/workloadapi"
)

// SocketEnv is the variable naming the Workload API's socket, as
// go-spiffe reads it.
const SocketEnv = "SPIFFE_ENDPOINT_SOCKET"

// ErrNoWorkloadAPI is a source asked for an SVID with no Workload API.
var ErrNoWorkloadAPI = errors.New("the operator has no SPIFFE Workload API: mount one and set " + SocketEnv)

// Source gives JWT-SVIDs.
type Source interface {
	// JWT is a JWT-SVID for SPIFFE ID id, addressed to audience.
	JWT(ctx context.Context, id, audience string) (string, error)
}

// fetcher is the Workload API's one call this package makes: an SVID for
// sub, addressed to audience, and when it expires.
type fetcher func(ctx context.Context, sub spiffeid.ID, audience string) (string, time.Time, error)

// workloadFetcher fetches through a Workload API client.
func workloadFetcher(c *workloadapi.Client) fetcher {
	return func(ctx context.Context, sub spiffeid.ID, audience string) (string, time.Time, error) {
		s, err := c.FetchJWTSVID(ctx, jwtsvid.Params{Audience: audience, Subject: sub})
		if err != nil {
			return "", time.Time{}, err
		}
		return s.Marshal(), s.Expiry, nil
	}
}

// Cached keeps each SVID until a minute before it expires, or for at most
// maxAge, so a caller can ask for one per request.
type Cached struct {
	f   fetcher
	now func() time.Time

	mu    sync.Mutex
	cache map[[2]string]cachedSVID
}

type cachedSVID struct {
	token          string
	fetched, until time.Time
}

// maxAge bounds how long an SVID is reused, whatever its lifetime: a
// shorter one than SPIRE's default (5 minutes) is seldom asked for.
const maxAge = 5 * time.Minute

// FromEnv connects to the Workload API SocketEnv names; nil, nil when it
// names none.
func FromEnv(ctx context.Context) (*Cached, error) {
	if os.Getenv(SocketEnv) == "" {
		return nil, nil
	}
	c, err := workloadapi.New(ctx)
	if err != nil {
		return nil, err
	}
	return newCached(workloadFetcher(c), time.Now), nil
}

func newCached(f fetcher, now func() time.Time) *Cached {
	return &Cached{f: f, now: now, cache: map[[2]string]cachedSVID{}}
}

// JWT implements Source. A nil Cached has no Workload API.
func (c *Cached) JWT(ctx context.Context, id, audience string) (string, error) {
	if c == nil {
		return "", ErrNoWorkloadAPI
	}
	sub, err := spiffeid.FromString(id)
	if err != nil {
		return "", err
	}
	key := [2]string{id, audience}
	now := c.now()
	c.mu.Lock()
	if s, ok := c.cache[key]; ok && now.Before(s.until) && now.Sub(s.fetched) < maxAge {
		c.mu.Unlock()
		return s.token, nil
	}
	c.mu.Unlock()
	tok, exp, err := c.f(ctx, sub, audience)
	if err != nil {
		return "", err
	}
	c.mu.Lock()
	c.cache[key] = cachedSVID{token: tok, fetched: now, until: exp.Add(-time.Minute)}
	c.mu.Unlock()
	return tok, nil
}

// Forget drops the SVID kept for id and audience, as when Hagane refused
// it: the next JWT fetches another.
func (c *Cached) Forget(id, audience string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	delete(c.cache, [2]string{id, audience})
	c.mu.Unlock()
}
