#!/usr/bin/env bash
# Mutation-tests files in internal/controller with gremlins: each mutant (a
# flipped comparison, condition or operator) is compiled into the package
# and the package's tests, envtest suite included, run against it. A mutant
# the tests don't catch "lives", and points at behaviour no test checks.
#
# It's slow (the controller suite runs once per mutant, about 30 seconds),
# so it isn't part of make test or CI. make mutation-test runs it: run it
# when changing tests for the files it mutates. A mutant that lives is a
# behaviour no test checks: add a test, unless the mutant can't change
# behaviour (such as < to <= inside an a != b guard).
#
#   hack/mutation-test.sh [gremlins unleash flags...]
#
# MUTATION_FILES   file names in internal/controller to mutate (default:
#                  the condition helpers and the pure functions their
#                  tests cover without a cluster)
# GREMLINS         the gremlins binary
# KUBEBUILDER_ASSETS  envtest's binaries, as for make test
#
# gremlins copies the module for each worker. It runs from a copy of the
# repository's tracked and unignored files, removed afterwards: ignored
# files (bin/'s read-only envtest binaries, OpenTofu provider caches and
# state, credentials) would be copied again per worker, and anvil/ is a
# module of its own.
set -euo pipefail

: "${GREMLINS:?set GREMLINS to the gremlins binary}"
: "${KUBEBUILDER_ASSETS:?set KUBEBUILDER_ASSETS to envtest binaries}"

files=${MUTATION_FILES:-"conditions.go pod_template.go images.go object_names.go anvil.go forge_version.go postgres_resources.go repo_settings.go cache.go"}

root=$(cd "$(dirname "$0")/.." && pwd)
work=$(mktemp -d "${TMPDIR:-/tmp}/forge-mutation.XXXXXX")
cleanup() { [ -n "$work" ] && [ -d "$work" ] && rm -rf "$work"; }
trap cleanup EXIT

for b in $files; do
	case $b in
	*_test.go) echo "$b is a test: give the source files to mutate" >&2; exit 1 ;;
	*.go) ;;
	*) echo "$b is not a .go file" >&2; exit 1 ;;
	esac
	[ -f "$root/internal/controller/$b" ] || { echo "no internal/controller/$b" >&2; exit 1; }
done

# Tracked files deleted in the working tree are listed too; skip them.
(cd "$root" && git ls-files -z --cached --others --exclude-standard -- . ':!anvil' ':!.claude' |
	while IFS= read -r -d '' f; do if [ -e "$f" ]; then printf '%s\0' "$f"; fi; done |
	tar -cf - --null -T -) | tar -xf - -C "$work"

# gremlins only takes files to leave out, so exclude every other file in
# the package. Its paths are relative to the package.
excludes=()
for f in "$work"/internal/controller/*.go; do
	b=$(basename "$f")
	case " $files " in
	*" $b "*) ;;
	*) excludes+=(-E "(^|/)${b//./\\.}\$") ;;
	esac
done

# A file with nothing to mutate leaves gremlins nothing to run, and it
# exits 0 as if every mutant had been killed.
cd "$work"
"$GREMLINS" unleash ./internal/controller "${excludes[@]}" "$@" | tee "$work/gremlins.log"
if grep -q 'No results to report' "$work/gremlins.log"; then
	echo "gremlins found no mutants in: $files" >&2
	exit 1
fi
