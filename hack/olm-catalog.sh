#!/usr/bin/env bash
# Renders the file-based OLM catalog of forge-operator into OUT_DIR: one
# channel holding every release's bundle, each upgrading from the one
# before. A release has a bundle if its tag has config/manifests; release
# candidates are left out. Every bundle image must already be pushed, since
# opm reads them.
#
# Usage: hack/olm-catalog.sh OUT_DIR CHANNEL BUNDLE_REPO
# Needs the release tags fetched; OPM picks the opm binary.
set -euo pipefail

out=$1
channel=$2
bundle_repo=$3
opm=${OPM:-opm}
package=forge-operator
here=$(cd "$(dirname "$0")" && pwd)

tags=()
while read -r tag; do
	git cat-file -e "$tag:config/manifests/kustomization.yaml" 2>/dev/null && tags+=("$tag")
done < <(git tag --list 'v*' --sort=version:refname | grep -E '^v[0-9]+\.[0-9]+\.[0-9]+$')
[ ${#tags[@]} -gt 0 ] || { echo "no release tag has config/manifests" >&2; exit 1; }

dir="$out/$package"
rm -rf "$dir"
mkdir -p "$dir"
catalog="$dir/catalog.yaml"

{
	cat <<YAML
---
schema: olm.package
name: $package
defaultChannel: $channel
icon:
  base64data: $(base64 <"$here/../docs/img/logo.svg" | tr -d '\n')
  mediatype: image/svg+xml
---
schema: olm.channel
package: $package
name: $channel
entries:
YAML
	prev=""
	for tag in "${tags[@]}"; do
		echo "- name: $package.$tag"
		[ -n "$prev" ] && echo "  replaces: $package.$prev"
		prev=$tag
	done
	for tag in "${tags[@]}"; do
		"$opm" render "$bundle_repo:$tag" -o yaml
	done
} >"$catalog"

"$opm" validate "$out"
echo "rendered ${#tags[@]} bundles into $catalog"
