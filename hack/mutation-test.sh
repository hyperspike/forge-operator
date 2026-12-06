#!/usr/bin/env bash
# Mutation-tests files in internal/controller with gremlins: each mutant (a
# flipped comparison, condition or operator) is compiled into the package
# and the package's tests, envtest suite included, run against it. A mutant
# the tests don't catch "lives", and points at behaviour no test checks.
#
# It's slow (the controller suite runs once per mutant, about 30 seconds),
# so it isn't part of make test or CI. make mutation-test runs it; see
# CLAUDE.md for when to.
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
# repository without bin/ (the read-only envtest binaries can't be copied),
# .git or anvil/ (a module of its own), removed afterwards.
set -euo pipefail

: "${GREMLINS:?set GREMLINS to the gremlins binary}"
: "${KUBEBUILDER_ASSETS:?set KUBEBUILDER_ASSETS to envtest binaries}"

files=${MUTATION_FILES:-"conditions.go pod_template.go images.go object_names.go anvil.go forge_version.go postgres_resources.go repo_settings.go cache.go"}

root=$(cd "$(dirname "$0")/.." && pwd)
work=$(mktemp -d "${TMPDIR:-/tmp}/forge-mutation.XXXXXX")
cleanup() { [ -n "$work" ] && [ -d "$work" ] && rm -rf "$work"; }
trap cleanup EXIT

rsync -a --exclude /bin --exclude /.git --exclude /anvil --exclude /cover.out \
	--exclude '/manager*' --exclude /.claude "$root/" "$work/"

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
for b in $files; do
	[ -f "$work/internal/controller/$b" ] || { echo "no internal/controller/$b" >&2; exit 1; }
done

cd "$work"
"$GREMLINS" unleash ./internal/controller "${excludes[@]}" "$@"
