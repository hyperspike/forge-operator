package svid

import (
	"context"
	"testing"
	"time"

	"github.com/spiffe/go-spiffe/v2/spiffeid"
	"github.com/spiffe/go-spiffe/v2/svid/jwtsvid"
)

type fakeFetcher struct {
	n      int
	params []jwtsvid.Params
	life   time.Duration
	now    func() time.Time
}

func (f *fakeFetcher) fetch(_ context.Context, sub spiffeid.ID, aud string) (string, time.Time, error) {
	f.n++
	f.params = append(f.params, jwtsvid.Params{Subject: sub, Audience: aud})
	return "svid-" + string(rune('0'+f.n)), f.now().Add(f.life), nil
}

func TestCached(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	f := &fakeFetcher{life: 3 * time.Minute, now: clock}
	c := newCached(f.fetch, clock)
	ctx := context.Background()
	id := "spiffe://prod.example.com/forge-operator/hagane/forge/hg"

	a, err := c.JWT(ctx, id, "https://hg.example.com")
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := c.JWT(ctx, id, "https://hg.example.com"); b != a || f.n != 1 {
		t.Fatalf("not reused: %q %q after %d fetches", a, b, f.n)
	}
	if want := spiffeid.RequireFromString(id); f.params[0].Subject != want || f.params[0].Audience != "https://hg.example.com" {
		t.Fatalf("asked for %+v", f.params[0])
	}
	if _, _ = c.JWT(ctx, id, "https://other.example.com"); f.n != 2 {
		t.Fatalf("another audience reused: %d fetches", f.n)
	}
	// A minute before it expires, another.
	now = now.Add(2*time.Minute + time.Second)
	if b, _ := c.JWT(ctx, id, "https://hg.example.com"); b == a || f.n != 3 {
		t.Fatalf("near expiry: %q, %d fetches", b, f.n)
	}
	c.Forget(id, "https://hg.example.com")
	if _, _ = c.JWT(ctx, id, "https://hg.example.com"); f.n != 4 {
		t.Fatalf("forgotten, yet reused: %d fetches", f.n)
	}
	if _, err := c.JWT(ctx, "not-an-id", "x"); err == nil {
		t.Fatal("a bad SPIFFE ID")
	}
	var none *Cached
	if _, err := none.JWT(ctx, id, "x"); err != ErrNoWorkloadAPI {
		t.Fatalf("no Workload API: %v", err)
	}
}
