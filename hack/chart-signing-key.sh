#!/usr/bin/env bash
# Creates the key releases sign the Helm chart with, writes its public half
# to KEYS, and stores the secret key and its passphrase as the repository's
# CHART_SIGNING_KEY and CHART_SIGNING_PASSPHRASE secrets. The secret key
# only exists in a temporary GnuPG home, which is removed on exit; nothing
# else keeps a copy, so rotating means running this again and committing the
# new KEYS.
#
# The key is RSA 4096 rather than ed25519: Helm 3, and the tools built on it
# such as Argo CD, verify with golang.org/x/crypto/openpgp, which has no
# EdDSA.
#
# Usage: hack/chart-signing-key.sh [REPO]   (needs gpg, openssl and gh)
set -euo pipefail

repo=${1:-${GITHUB_REPOSITORY:-hyperspike/forge-operator}}
uid="forge-operator Helm chart"
root=$(git rev-parse --show-toplevel)

# gpg-agent's socket lives in GNUPGHOME, and its path must stay short.
GNUPGHOME=$(mktemp -d)
export GNUPGHOME
trap 'gpgconf --kill gpg-agent 2>/dev/null || true; rm -rf "$GNUPGHOME"' EXIT

passphrase=$(openssl rand -base64 32)
gpg() { command gpg --batch --quiet --pinentry-mode loopback --passphrase-fd 3 "$@" 3<<<"$passphrase"; }

gpg --quick-gen-key "$uid" rsa4096 sign never
fpr=$(gpg --list-keys --with-colons "$uid" | awk -F: '$1 == "fpr" { print $10; exit }')

gpg --armor --comment "$uid signing key, fingerprint $fpr" --export "$fpr" >"$root/KEYS"
gpg --armor --export-secret-keys "$fpr" | gh secret set CHART_SIGNING_KEY -R "$repo"
printf '%s' "$passphrase" | gh secret set CHART_SIGNING_PASSPHRASE -R "$repo"

echo "Wrote KEYS and set $repo's CHART_SIGNING_KEY and CHART_SIGNING_PASSPHRASE."
echo "Fingerprint: $fpr"
echo "Commit KEYS, and update the fingerprint in docs/installation.md."
