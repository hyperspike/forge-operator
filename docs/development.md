# Development

## Prerequisites

- Go 1.27+
- Docker (for images and the integration suites)
- kubectl
- minikube for the local cluster, or any Kubernetes cluster

Tool binaries (controller-gen, kustomize, golangci-lint, envtest, helm,
kubebuilder, crd-ref-docs) are versioned under `bin/` and downloaded by the
Makefile on demand. `make help` lists every target.

## Layout

| Path | |
|------|---|
| `api/v1/` | CRD types. Doc comments become the CRD schema and the [API reference](reference/api.md). |
| `cmd/` | Manager entrypoint and flags. |
| `internal/controller/` | Reconcilers. `gitea_controller.go` and its `gitea_*.go` files build instances. |
| `internal/client/` | The forge API client and the cloud object storage clients. |
| `internal/crds/` | Applies the embedded CRDs at startup. |
| `anvil/` | The sidecar; separate Go modules, with their own Makefile. |
| `waf/` | forge-waf, the Coraza WAF; its own Go module and Makefile. |
| `config/` | Kustomize: CRDs and RBAC (generated), the bundle, the chart's input, samples. |
| `dist/` | The generated bundle and Helm chart. |
| `hack/` | Cluster scripts and cloud OpenTofu. |
| `test/integration/`, `test/e2e/` | Suites outside `make test`. |

## Build and test

```sh
make                    # manifests, generate, fmt, vet, then build ./manager
make test               # envtest and unit tests, writes cover.out
make test-integration   # controllers against Gitea, Forgejo and object stores in containers
make test-e2e           # end-to-end against a local cluster, by hand (see below)
make lint               # golangci-lint, with kube-api-linter for api/
make scan-gosec         # gosec
make cloudscan          # trivy over the cloud resources the operator creates
```

One spec, without the whole chain:

```sh
KUBEBUILDER_ASSETS="$(bin/setup-envtest-release-0.25 use 1.37 --bin-dir "$PWD/bin" -p path)" \
  go test ./internal/controller/ -ginkgo.focus "some spec"
```

anvil: `cd anvil && make test`, `make build`, `make lint`, and
`make test-integration` against Postgres migrated by each forge's image.

forge-waf: `cd waf && make test` (unit tests, the request corpus and CRS's
regression suite), `make lint`, and `make test-integration`, which drives
real traffic through it in Block mode against Gitea and Forgejo containers.
See [`waf/README.md`](../waf/README.md).

## Generated files

Commit these with the change that causes them:

| After changing | Run |
|----------------|-----|
| `api/v1` types or any `+kubebuilder` marker | `make manifests generate` |
| `api/v1` doc comments | `make api-docs` |
| `hack/diagrams/generate.py` | `make docs-diagrams` (draw.io desktop app; commit the `.drawio` and `.png` in `docs/img/`) |
| RBAC markers or `config/` | `make helm-chart` (and `make helm-lint`) |
| the root `go.mod` | `make check-tidy` in `anvil/` |

## Local cluster

```sh
make minikube              # minikube with Cilium, its Gateway API, a registry and CloudNativePG
                           # POSTGRES=zalando installs the Zalando operator instead
                           # TLS=1 VALKEY=1 PROMETHEUS=1 add the backing operators
make registry-proxy        # in another shell: the in-cluster registry on :5000

TAG=latest
make docker-build IMG=localhost:5000/controller:$TAG
docker push localhost:5000/controller:$TAG
make build-installer IMG=localhost:5000/controller:$TAG
kubectl apply -f dist/install.yaml
kubectl -n forge-operator-system rollout status deployment/forge-operator-controller-manager

kubectl apply -f config/samples/v1_forge.yaml
make tunnel                # in another shell: reach the shared Gateway
```

A build without `VERSION=` is a development build, whose instances use the
`anvil:latest` sidecar. `make minikube-destroy` removes the cluster.
`make aws` / `make gcp` (with `quickstart-aws` / `quickstart-gcp`) stand up
EKS or GKE clusters with OpenTofu.

## End-to-end tests

`make test-e2e` runs a Gitea and a Forgejo for real on the cluster from
`make minikube`, with the operator already installed (above). Each forge
gets its own namespace and the smallest useful setup: the forge pod (forge
and anvil), its Postgres and the operator. Postgres is CloudNativePG, which
`make minikube` installs; `E2E_POSTGRES=zalando` uses Zalando, on a cluster
made with `POSTGRES=zalando`.
It has no Valkey, TLS, Prometheus or Ingress. The suite checks that:

- the Forge becomes Ready, with anvil in the forge pod
- the admin, and a user the operator manages, can sign in to the API
- a User, Org and Repo are created and the user's token lands in its Secret
- anvil adds an `Auth` login source, and restarts the forge when the
  source's scopes change
- an AI agent works as in [AI agents](gitea/agents.md) (label `agent`),
  with a stand-in for the agent CLI and the model gateway. A bot `User`,
  an agent `Runner` on one org and an ordinary `Runner` on another are
  set up. An issue labelled `agent` becomes a pull request from the bot,
  opened by a job pod with the agent's deadline, and RuntimeClass if one
  is set. Before it works, the job checks that it can reach the gateway
  and not a decoy Service, the Kubernetes API or the internet. The pull
  request's CI waits for approval and never runs on the ordinary runner.
  A second agent `Runner`, with the shortest `maxDurationMinutes`, stops
  a job that sleeps past it.
- a [`ForgeAgent`](resources/agents.md) (label `forgeagent`) turns a
  labelled issue into a pull request through the forge's MCP server
  (`spec.mcp`), with a stand-in agent command and its own bot, orgs and
  agent `Runner`. The pull request comes from the agent's fork, by the
  bot, and the issue's text reaches the agent only as data. `spec.audit`
  is on: on Gitea the bot's `pr:create` must be in the audit log; on
  Forgejo `AuditReady` must become `Derived`, and the agent's fork must be
  in the log anvil derives, since that log leaves pull requests out.

A run takes about 15–30 minutes, longer with the agent specs, whose job
image is large. That is too heavy for CI's runners, so CI
doesn't run it. It is run by hand, and at least once before every release.

```sh
make test-e2e                    # both forges
make test-e2e E2E_FOCUS=forgejo  # one of them: gitea or forgejo
make test-e2e E2E_KEEP=1         # leave the e2e-gitea and e2e-forgejo namespaces
make test-e2e E2E_FOCUS='!agent' # skip the agent specs
make test-e2e E2E_FOCUS='!agent && !waf'  # the forge's specs and the ForgeAgent's only
```

The suite creates and deletes namespaces, so it refuses any kubeconfig
context but minikube's `north`. `E2E_CONTEXT=<context>` names another one.
Every kubectl call it makes names the context it checked at the start, so
switching contexts while it runs doesn't move it to another cluster.
`E2E_GITEA_IMAGE` and `E2E_FORGEJO_IMAGE` pick the forge images.
`E2E_AGENT_IMAGE` picks the agent job image, which needs bash, git, curl
and jq (default `ghcr.io/catthehacker/ubuntu:act-24.04`), and
`E2E_RUNTIME_CLASS` names a RuntimeClass for the agent Runner, such as
gVisor's, which the cluster must already have. gVisor doesn't run on
`make minikube`, whose CRI-O unmounts a container's root filesystem
before runsc reads it. Use a containerd cluster, such as kind with
runsc's containerd shim, and set `cluster_domain: cluster.local` in the
`postgres-operator` ConfigMap from `hack/postgres-operator.yaml`, which
names minikube's `cluster.north`.
`E2E_WAF_IMAGE` names the forge-waf image for the WAF spec (label `waf`);
a development build of the operator defaults to `forge-waf:latest`, which
only a release publishes, so push one with `cd waf && make docker-build
docker-push IMG=localhost:5000/forge-waf:latest`.

## Releasing

1. Tag a release candidate from `main`, e.g. `v1.2.3-rc.1`. It publishes the
   operator, anvil and forge-waf images, `install.yaml`, the chart and the OLM bundle
   image, as a GitHub pre-release. Its images are tagged with the
   candidate's version only, never `latest`.
2. Install the candidate on a fresh `make minikube` cluster:
   `kubectl apply -f https://github.com/hyperspike/forge-operator/releases/download/v1.2.3-rc.1/install.yaml`.
3. Run `make test-e2e` from the tagged commit. Fix any failures and tag the
   next candidate.
4. Tag `v1.2.3` on the same commit as the candidate that passed. As well as
   the above, a release publishes the OLM catalog of every release's bundle
   (`make catalog`, from the release tags that have `config/manifests`),
   and the `chart-pages` workflow rebuilds the chart's Helm repository on
   GitHub Pages from every release's chart (`make helm-index`).

New ghcr.io packages start private, so the first release to push one (the
chart, the bundle, the catalog, forge-waf) fails its anonymous-pull check, or
leaves forges unable to pull it, until the
package's visibility is set to public; then re-run the job.

Releases sign every image they push (operator, anvil, forge-waf, chart,
bundle, catalog) keylessly with cosign and attest their build provenance, as well
as `install.yaml` and the chart's `.tgz`; nothing needs a secret but the
chart's GPG key. They sign the chart (`.prov`) with a key whose public half
is in `KEYS`, held in the `HELM_SIGNING_KEY` and `HELM_SIGNING_PASSPHRASE`
hyperspike organization secrets, which valkey-operator signs with too. Only the job that
packages the chart reads them, and it can't write to the repository or the
registry. A release fails if either secret is missing or the chart doesn't
verify against the committed `KEYS`. [Verifying releases](signing.md#setting-up-or-rotating-the-key)
covers creating and rotating the key with `hack/chart-signing-key.sh`.

A development build (no `VERSION=`) runs the last release's `anvil:latest`
(`latest-forgejo` for Forgejo), and pulls it every time the pod starts, so
a node's cached copy of an earlier release isn't used.
Only a tagged candidate tests the operator and anvil together as they ship.

## Deploying from source

```sh
make docker-build docker-push IMG=<registry>/forge-operator:<tag>
make deploy IMG=<registry>/forge-operator:<tag>
# or: make helm-deploy IMG=<registry>/forge-operator:<tag>
```

`make docker-build` builds for `linux/amd64`; `GOARCH=arm64` builds for arm64
nodes instead. `make docker-buildx IMG=...` pushes one image for every
architecture in `ARCHES` (`amd64 arm64`), the way releases are built: Go
cross-compiles a `manager-linux-<arch>` binary per architecture on the host
and the Dockerfile only copies the one for `TARGETARCH`, so buildx needs no
QEMU. anvil's Makefile has the same targets, producing
`manager-<backend>-linux-<arch>`.

`make undeploy` (or `make helm-uninstall`) removes it; the CRDs stay.

## Contributing

Work on a branch and open a pull request against `main`. Commits and PR
titles use [Conventional Commits](https://www.conventionalcommits.org) with a
scope, e.g. `feat(gitea): ...`, `fix(anvil): ...`, `docs: ...`. Update the
docs in the same pull request as the behaviour they describe.
