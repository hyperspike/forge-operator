package svid

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/spiffe/go-spiffe/v2/spiffeid"
)

func TestKeeper(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	f := &fakeFetcher{life: 5 * time.Minute, now: clock}
	files := []TokenFile{{Audience: "https://api.anthropic.com", Path: filepath.Join(dir, "anthropic")},
		{Audience: "https://other.example", Path: filepath.Join(dir, "other")}}
	k := &Keeper{Files: files, f: f.fetch, now: clock}
	if Ready(files) {
		t.Fatal("ready before any is written")
	}
	wait, err := k.Round(context.Background())
	if err != nil || wait != 150*time.Second {
		t.Fatalf("round: %v %v", wait, err)
	}
	if !Ready(files) {
		t.Fatal("not ready once written")
	}
	b, _ := os.ReadFile(files[0].Path)
	if string(b) != "svid-1" {
		t.Fatalf("anthropic file %q", b)
	}
	for _, p := range f.params {
		if !p.Subject.IsZero() {
			t.Fatalf("asked for subject %s, not the workload's own", p.Subject)
		}
	}
	if f.params[1].Audience != "https://other.example" {
		t.Fatalf("audiences %+v", f.params)
	}
	ents, _ := os.ReadDir(dir)
	if len(ents) != 2 {
		t.Fatalf("left behind %v", ents)
	}

	// A failure retries soon and leaves the last token in place.
	k.f = func(context.Context, spiffeid.ID, string) (string, time.Time, error) {
		return "", time.Time{}, errors.New("agent down")
	}
	if wait, err := k.Round(context.Background()); err == nil || wait != retry {
		t.Fatalf("failing round: %v %v", wait, err)
	}
	if b, _ := os.ReadFile(files[0].Path); string(b) != "svid-1" {
		t.Fatalf("after a failure %q", b)
	}
	// A short-lived SVID is still not rewritten more often than minRenew.
	f.life = 4 * time.Second
	k.f = f.fetch
	if wait, _ := k.Round(context.Background()); wait != minRenew {
		t.Fatalf("short-lived: %v", wait)
	}
}
