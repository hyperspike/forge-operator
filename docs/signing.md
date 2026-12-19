# Verifying releases

Every release artifact is signed or attested by the workflow that built it:

| Artifact | Built by | cosign signature | GitHub build attestation | GPG `.prov` |
|---|---|:---:|:---:|:---:|
| `ghcr.io/hyperspike/forge-operator` (operator image) | `image.yaml` | yes | yes | |
| `ghcr.io/hyperspike/anvil` (sidecar images, `:<tag>` and `:<tag>-forgejo`) | `anvil-image.yaml` | yes | yes | |
| `ghcr.io/hyperspike/forge-waf` (web application firewall image) | `waf-image.yaml` | yes | yes | |
| `ghcr.io/hyperspike/charts/forge-operator` (OCI Helm chart) | `publish.yaml` | yes | yes | yes |
| `ghcr.io/hyperspike/forge-operator-bundle` (OLM bundle image) | `publish.yaml` | yes | yes | |
| `ghcr.io/hyperspike/forge-operator-catalog` (OLM catalog image, not for release candidates) | `publish.yaml` | yes | yes | |
| Release files: `install.yaml`, `forge-operator-<version>.tgz` | `publish.yaml` | | yes | chart only |

Images are signed and attested by the digest of their multi-platform index,
which is what their tags point at, so verifying by tag works.

The cosign signatures are keyless: they are made with the release
workflow's GitHub OIDC identity and logged in Rekor, so there is no public
key to fetch. The build attestations are
[SLSA build provenance](https://slsa.dev/spec/v1.0/provenance), recording
the workflow run and commit that built the artifact.

Releases up to v0.6.0 only signed the operator and anvil
images.

## Images and OCI artifacts

```sh
LATEST=$(curl -s https://api.github.com/repos/hyperspike/forge-operator/releases/latest | jq -cr .tag_name)

cosign verify ghcr.io/hyperspike/forge-operator:$LATEST \
  --certificate-identity-regexp '^https://github.com/hyperspike/forge-operator/\.github/workflows/(image|anvil-image|waf-image|publish)\.yaml@refs/tags/v' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com

gh attestation verify oci://ghcr.io/hyperspike/forge-operator:$LATEST -R hyperspike/forge-operator
```

The same works for `anvil:$LATEST` (and `anvil:$LATEST-forgejo`), `forge-waf:$LATEST`,
`forge-operator-bundle:$LATEST`, `forge-operator-catalog:$LATEST` and the
chart, `charts/forge-operator:${LATEST#v}`. The regexp accepts only the
release workflows, run for a release tag. To pin one workflow and tag, use
`--certificate-identity` with its full ref instead, e.g.
`https://github.com/hyperspike/forge-operator/.github/workflows/image.yaml@refs/tags/$LATEST`.

## Release files

```sh
gh release download $LATEST -R hyperspike/forge-operator -p install.yaml
gh attestation verify install.yaml -R hyperspike/forge-operator
```

The same works for the chart's `.tgz`.

## Helm chart provenance

Each release's chart is also signed with a GPG key, and its
[provenance file](https://helm.sh/docs/topics/provenance/)
(`forge-operator-<version>.tgz.prov`) ships everywhere the chart does:

- in the OCI chart on `ghcr.io/hyperspike/charts/forge-operator`, as an
  `application/vnd.cncf.helm.chart.provenance.v1.prov` layer;
- on the GitHub release, next to the `.tgz`, which is where the classic Helm
  repository on GitHub Pages points.

The public key is [`KEYS`](../KEYS) at the root of the repository, also
served at `https://hyperspike.github.io/forge-operator/KEYS`. This is what
Helm verifies, and what Argo CD's Helm verification will check.

### Verifying a chart

Helm 3 reads a binary keyring, not an armored key, so convert `KEYS` first:

```sh
curl -fsSL https://hyperspike.github.io/forge-operator/KEYS | gpg --dearmor > forge-operator.gpg
gpg --show-keys forge-operator.gpg   # check the fingerprint against the one below
```

Then pass `--verify` when you pull or install:

```sh
LATEST=$(curl -s https://api.github.com/repos/hyperspike/forge-operator/releases/latest | jq -cr .tag_name)

# OCI
helm pull oci://ghcr.io/hyperspike/charts/forge-operator --version ${LATEST#v} \
  --verify --keyring forge-operator.gpg

# classic repository
helm repo add forge-operator https://hyperspike.github.io/forge-operator
helm install forge-operator forge-operator/forge-operator --version ${LATEST#v} \
  --namespace forge-operator-system --create-namespace --verify --keyring forge-operator.gpg
```

Helm refuses the chart if the signature or the chart's digest doesn't
match. Charts released before signing started have no `.prov`, and
`--verify` fails for them.

Chart signing key fingerprint: `55BFF4B5AB35D4F36BE2AB6A5B950B7F0061721A`

### How the chart is signed

`.github/workflows/publish.yaml` packages the chart in a job that can only
read the repository. It turns the armored key in the `HELM_SIGNING_KEY`
secret into a binary keyring in a temporary directory, runs
`make helm-package` with `HELM_SIGN_KEY`, `HELM_KEYRING` and
`HELM_PASSPHRASE_FILE`, checks the result with `make helm-verify` against
`KEYS`, and removes the key. A second job, which never sees the key,
verifies the chart again, pushes it with `make helm-push`, signs and
attests it, and attaches the `.tgz` and `.prov` to the release. The same
split is used by argoproj/argo-helm.

A release fails if the secrets are missing or the signature doesn't match
`KEYS`, rather than publishing an unsigned chart.

### Setting up or rotating the key

forge-operator and valkey-operator sign their charts with the same key, and
both commit the same `KEYS`. Its secret half and passphrase are the
hyperspike organization secrets `HELM_SIGNING_KEY` and
`HELM_SIGNING_PASSPHRASE`, which only those two repositories can use.

`hack/chart-signing-key.sh`, the same script in both repositories, creates
an RSA 4096 key in a temporary GnuPG home, sets the organization secrets with
`gh`, and appends the public key to `KEYS`. It also deletes any repository
secrets with those names, since they would override the organization's.
Setting organization secrets needs the `admin:org` scope:

```sh
gh auth refresh -h github.com -s admin:org
BACKUP=~/hyperspike-helm-signing-key.asc hack/chart-signing-key.sh
```

`BACKUP` writes the secret key and its passphrase to a file to keep offline;
without it, the only copy is the organization secret, which can't be read
back. `KEY_UID='name <email>'`, `ORG` and `REPOS` override the defaults.
Then copy `KEYS` to the other repository, commit it in both, and update the
fingerprint above in both.

The key doesn't expire. Helm checks a key's expiry when it verifies, not
when the chart was signed, so once a key expires `--verify` fails for every
chart it signed. To rotate, run the script again: it appends the new public
key to `KEYS` instead of replacing the old one, so older releases still
verify.

To store a key you already have instead:

```sh
gpg --armor --export-secret-keys <fingerprint> | gh secret set HELM_SIGNING_KEY \
  -o hyperspike --visibility selected --repos forge-operator,valkey-operator
gh secret set HELM_SIGNING_PASSPHRASE \
  -o hyperspike --visibility selected --repos forge-operator,valkey-operator   # prompts for it
gpg --armor --export <fingerprint> >> KEYS
```
