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

package svid

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/spiffe/go-spiffe/v2/spiffeid"
	"github.com/spiffe/go-spiffe/v2/workloadapi"
)

// TokenFile is a JWT-SVID kept in a file, for a client that reads its
// credential from one (such as ANTHROPIC_IDENTITY_TOKEN_FILE).
type TokenFile struct {
	Audience, Path string
}

const (
	// retry is how soon a failed fetch is tried again.
	retry = 5 * time.Second
	// minRenew bounds how often a file is rewritten.
	minRenew = 10 * time.Second
)

// Keeper writes each file's SVID, of the workload's own identity, and
// rewrites it halfway through its life, until ctx ends.
type Keeper struct {
	Files []TokenFile
	f     fetcher
	now   func() time.Time
	sleep func(context.Context, time.Duration) error
}

// NewKeeper keeps files from the Workload API SocketEnv names.
func NewKeeper(ctx context.Context, files []TokenFile) (*Keeper, error) {
	if os.Getenv(SocketEnv) == "" {
		return nil, ErrNoWorkloadAPI
	}
	c, err := workloadapi.New(ctx)
	if err != nil {
		return nil, err
	}
	return &Keeper{Files: files, f: workloadFetcher(c), now: time.Now, sleep: sleepCtx}, nil
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Round writes every file once, and says when to write them again.
func (k *Keeper) Round(ctx context.Context) (time.Duration, error) {
	next := time.Duration(-1)
	var errs []error
	for _, f := range k.Files {
		tok, exp, err := k.f(ctx, spiffeid.ID{}, f.Audience)
		if err == nil {
			err = writeAtomic(f.Path, tok)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", f.Path, err))
			continue
		}
		renew := max(exp.Sub(k.now())/2, minRenew)
		if next < 0 || renew < next {
			next = renew
		}
	}
	if err := errors.Join(errs...); err != nil {
		return retry, err
	}
	return next, nil
}

// Run keeps the files until ctx ends, logging failures to logf.
func (k *Keeper) Run(ctx context.Context, logf func(string, ...any)) error {
	for {
		wait, err := k.Round(ctx)
		if err != nil {
			logf("writing token files: %v", err)
		}
		if err := k.sleep(ctx, wait); err != nil {
			return nil
		}
	}
}

// Ready is whether every file has been written.
func Ready(files []TokenFile) bool {
	for _, f := range files {
		if st, err := os.Stat(f.Path); err != nil || st.Size() == 0 {
			return false
		}
	}
	return true
}

// writeAtomic replaces path's contents, so a reader sees the old token or
// the new one, never part of one.
func writeAtomic(path, content string) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.WriteString(content); err != nil {
		_ = tmp.Close()
		return err
	}
	// The job's container reads it as whatever user its image runs as; the
	// directory is its own, mounted read-only, and the token lasts minutes.
	if err := tmp.Chmod(0o644); err != nil { // #nosec G302 -- see above
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
