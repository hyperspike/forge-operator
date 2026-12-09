#!/usr/bin/env bash
# Writes the Helm repository that GitHub Pages serves into OUT_DIR: an
# index.yaml of the forge-operator chart every release uploaded, whose URLs
# point at the release assets, and a page saying how to add the repository.
# It's rebuilt from all the releases each time, so it needs no state of its
# own and picks up releases from before it existed. KEYS, the public key the
# charts are signed with, is served next to the index; each chart's .prov is
# a release asset beside it.
#
# Usage: hack/helm-index.sh OUT_DIR PAGES_URL
# Needs gh (GH_TOKEN in CI); HELM picks the helm binary.
set -euo pipefail

out=$1
pages_url=$2
helm=${HELM:-helm}
repo=${GITHUB_REPOSITORY:-hyperspike/forge-operator}

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir -p "$out"
rm -f "$out/index.yaml"

# Each published release and the chart it carries (helm sorts the index by
# version). Releases from before the chart was renamed forge-operator carry
# none.
gh api "repos/$repo/releases" --paginate \
	--jq '.[] | select(.draft | not) | .tag_name as $t | .assets[]
		| select(.name | test("^forge-operator-.*\\.tgz$")) | "\($t) \(.name)"' >"$work/assets"

while read -r tag asset; do
	dir="$work/charts/$tag"
	mkdir -p "$dir"
	gh release download "$tag" -R "$repo" -p "$asset" -D "$dir"
	merge=()
	[ -f "$out/index.yaml" ] && merge=(--merge "$out/index.yaml")
	"$helm" repo index "$dir" --url "https://github.com/$repo/releases/download/$tag" ${merge[@]+"${merge[@]}"}
	mv "$dir/index.yaml" "$out/index.yaml"
done <"$work/assets"

[ -f "$out/index.yaml" ] || { echo "no release carries a forge-operator chart" >&2; exit 1; }
echo "indexed $(wc -l <"$work/assets" | tr -d ' ') charts"
cp "$(git rev-parse --show-toplevel)/KEYS" "$out/KEYS"

cat >"$out/index.html" <<HTML
<!doctype html>
<html lang="en">
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>forge-operator Helm repository</title>
<style>body{font:16px/1.5 system-ui,sans-serif;max-width:42rem;margin:3rem auto;padding:0 1rem}pre{background:#f4f4f5;padding:1rem;overflow-x:auto}</style>
<h1>forge-operator Helm repository</h1>
<p>The Helm chart of <a href="https://github.com/$repo">forge-operator</a>.</p>
<pre>helm repo add forge-operator $pages_url
helm install forge-operator forge-operator/forge-operator \\
  --namespace forge-operator-system --create-namespace</pre>
<p>Charts are signed: check one with
<code>helm pull forge-operator/forge-operator --verify --keyring forge-operator.gpg</code>, where
<code>forge-operator.gpg</code> is <a href="KEYS">KEYS</a> run through <code>gpg --dearmor</code>.</p>
<p>The chart is also published to <code>oci://ghcr.io/hyperspike/charts/forge-operator</code>.
See the <a href="https://github.com/$repo/blob/main/docs/installation.md">installation guide</a>.</p>
</html>
HTML
