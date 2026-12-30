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

package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"hyperspike.io/forge-operator/internal/controller"
	"hyperspike.io/forge-operator/internal/svid"
)

// tokenFileFlags are --file audience=path, repeated.
type tokenFileFlags []svid.TokenFile

func (f *tokenFileFlags) String() string { return fmt.Sprint(*f) }

func (f *tokenFileFlags) Set(v string) error {
	aud, path, ok := strings.Cut(v, "=")
	if !ok || aud == "" || path == "" {
		return fmt.Errorf("want audience=path, got %q", v)
	}
	*f = append(*f, svid.TokenFile{Audience: aud, Path: path})
	return nil
}

// spiffeTokenFiles keeps a sandbox's JWT-SVIDs in files, from the Workload
// API SPIFFE_ENDPOINT_SOCKET names, until it is stopped; with --check it
// only says whether they are all written (its startup probe).
func spiffeTokenFiles(args []string) int {
	fs := flag.NewFlagSet(controller.SpiffeTokenFilesCommand, flag.ContinueOnError)
	var files tokenFileFlags
	fs.Var(&files, "file", "audience=path of a JWT-SVID to keep; repeated")
	check := fs.Bool("check", false, "exit 0 if every file is written, 1 if not")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if len(files) == 0 {
		fmt.Fprintln(os.Stderr, "no --file")
		return 2
	}
	if *check {
		if svid.Ready(files) {
			return 0
		}
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	k, err := svid.NewKeeper(ctx, files)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	logf := func(format string, a ...any) { fmt.Fprintf(os.Stderr, format+"\n", a...) }
	if err := k.Run(ctx, logf); err != nil {
		logf("%v", err)
		return 1
	}
	return 0
}
