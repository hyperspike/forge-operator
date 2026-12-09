#!/usr/bin/env bash
# Creates a key releases sign the Helm chart with, adds its public half to
# KEYS, and stores the secret key and its passphrase as the repository's
# HELM_SIGNING_KEY and HELM_SIGNING_PASSPHRASE secrets (the names
# valkey-operator uses). The secret key only exists in a temporary GnuPG
# home, removed on exit, unless BACKUP names a file to write it and its
# passphrase to: keep that offline. See docs/signing.md.
#
# To rotate, run it again: the new public key is appended to KEYS, so charts
# signed with the old one still verify.
#
# The key is RSA 4096 rather than ed25519: Helm 3, and the tools built on it
# such as Argo CD, verify with golang.org/x/crypto/openpgp, which has no
# EdDSA. It doesn't expire: Helm 4 checks expiry when it verifies, not when
# the chart was signed, so an expired key fails --verify for every chart it
# ever signed.
#
# Usage: [KEY_UID='name <email>'] [BACKUP=file] hack/chart-signing-key.sh [REPO]
# Needs gpg, openssl and gh.
set -euo pipefail

repo=${1:-${GITHUB_REPOSITORY:-hyperspike/forge-operator}}
uid=${KEY_UID:-forge-operator Helm chart signing}
root=$(git rev-parse --show-toplevel)

# gpg-agent's socket lives in GNUPGHOME, and its path must stay short.
GNUPGHOME=$(mktemp -d)
export GNUPGHOME
trap 'gpgconf --kill gpg-agent 2>/dev/null || true; rm -rf "$GNUPGHOME"' EXIT

passphrase=$(openssl rand -base64 32)
gpg() { command gpg --batch --quiet --pinentry-mode loopback --passphrase-fd 3 "$@" 3<<<"$passphrase"; }

gpg --quick-gen-key "$uid" rsa4096 sign never
fpr=$(gpg --list-keys --with-colons | awk -F: '$1 == "fpr" { print $10; exit }')

gpg --armor --comment "$uid, fingerprint $fpr" --export "$fpr" >>"$root/KEYS"
if [ -n "${BACKUP:-}" ]; then
	(umask 077; { gpg --armor --export-secret-keys "$fpr"; printf 'Passphrase: %s\n' "$passphrase"; } >"$BACKUP")
	echo "Wrote the secret key and its passphrase to $BACKUP: move it offline."
fi
gpg --armor --export-secret-keys "$fpr" | gh secret set HELM_SIGNING_KEY -R "$repo"
printf '%s' "$passphrase" | gh secret set HELM_SIGNING_PASSPHRASE -R "$repo"

echo "Added the key to KEYS and set $repo's HELM_SIGNING_KEY and HELM_SIGNING_PASSPHRASE."
echo "Fingerprint: $fpr"
echo "Commit KEYS, and add the fingerprint to docs/signing.md."
