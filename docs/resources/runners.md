# Actions runners

A `Runner` runs [gitea-runner](https://gitea.com/gitea/runner) (formerly
act_runner) pods that run Actions workflows. The operator runs
`gitea/runner` 6.1, which needs Gitea 1.26.2 or later; Forgejo 17 accepts
it too. They register in one of three places:

| `spec` | Registered to | Token |
|--------|---------------|-------|
| `org` | an `Org`, for its repositories | minted by the operator |
| `instance` | a whole `Forge`, or an [external instance](external.md) through `connection`, for every repository on it | minted by the operator |
| `remote` | any forge, such as a Gitea in another cluster | one you mint there |

Set exactly one.

```yaml
apiVersion: hyperspike.io/v1
kind: Runner
metadata:
  name: platform-runners
  namespace: ci
spec:
  org:
    name: platform
    namespace: git           # defaults to the Runner's namespace
  # instance:                # or every repository on a Gitea
  #   name: git
  #   namespace: git
  replicas: 3
  labels:
  - ubuntu-latest:docker://node:20-bookworm
  - ubuntu-24.04:docker://ubuntu:24.04
  config:
    capacity: 2              # jobs per runner at once; default 1
    timeoutMinutes: 60       # default 180
    shutdownTimeoutMinutes: 60  # how long a stopping runner lets jobs finish; default 60
    # network: host          # Docker network for job containers; default one per job
    cache:
      enabled: true
  storage:
    size: 50Gi               # Docker images and build caches; default 10Gi
  resources:
    requests: {cpu: "1", memory: 2Gi}
  daemonResources:           # the Docker daemon sidecar, when not rootless
    requests: {cpu: "1", memory: 2Gi}
```

For `org` and `instance`, the operator gets a registration token from the
forge, keeps it in a Secret named after the `Runner`, and runs a StatefulSet
of `replicas` pods that register themselves on first start, as
`<runner>-<n>.<namespace>`. Each runner has its own volume and keeps its
credentials there, so the token is only used to register. The forge's
token can be reset in its settings, so the operator fetches the current one
again whenever runners are about to register: when the StatefulSet is
created or scaled up, or the `Runner` moves to another org or instance. Actions must be
enabled on the instance (it is by default on current Gitea and Forgejo).
Instance-wide runners need the operator's site-admin token, which it has
for instances it deploys.

- **Labels** are what jobs' `runs-on` matches: a name, then how jobs with it
  run (`docker://<image>`, or `host`). Empty uses gitea-runner's defaults.
  Runners declare their labels each time they start, so a change rolls the
  pods without registering again.
- **Config** sets the parts of gitea-runner's `config.yaml` above, kept in the
  ConfigMap `<runner>-config`; a change rolls the pods. See
  [Stopping runners](#stopping-runners) for `shutdownTimeoutMinutes`.
- **TLS.** When the instance's certificate is signed by a private CA (its
  own with `spec.tls`, or a connection's `caSecretRef`), the operator copies
  the CA into the ConfigMap `<runner>-ca` in the `Runner`'s namespace, and the runners
  trust it on top of the public CAs, so the `Runner` can be in any
  namespace. A new CA rolls the pods.
- **TLS in jobs.** Job containers trust that CA too, and so do `spec.remote`
  runners' jobs with `caSecretRef`, so `actions/checkout`, `git`, `curl` and
  the like reach the forge. The operator writes the ConfigMap
  `<runner>-job-ca` with the CA as `ca.crt` and, as `bundle.crt`, the public
  roots the operator's image trusts followed by the CA, since most tools take
  only a whole bundle, which replaces the image's own. It is mounted at
  `/etc/forge-ca` in every job container, through the Docker daemon or, with
  the Kubernetes backend, the job pod template, and these variables point at
  it:

  | Variable | File | Read by |
  |----------|------|---------|
  | `SSL_CERT_FILE` | `bundle.crt` | OpenSSL, Go, Ruby, Python's `ssl` |
  | `GIT_SSL_CAINFO` | `bundle.crt` | git, so `actions/checkout` |
  | `CURL_CA_BUNDLE` | `bundle.crt` | curl |
  | `REQUESTS_CA_BUNDLE` | `bundle.crt` | Python's `requests` |
  | `NODE_EXTRA_CA_CERTS` | `ca.crt` | Node, on top of its own roots |
  | `FORGE_CA_CERT` | `ca.crt` | your own steps |

  The public roots are as current as the operator's image. When a
  private CA signed the forge's public certificate too (a managed forge's
  `spec.ingress.certificate` or `spec.gateway.certificate`), jobs trust
  that CA as well.
- **The forge's registry.** A job's `docker login`, `pull` and `push` are
  done by the jobs' Docker daemon, not the job container, so the daemon
  trusts the forge's private CAs too, for the forge's hosts only: it reads
  `certs.d/<host>/ca.crt` for the in-cluster Service's host, the public
  host when a private CA signed its certificate, and `spec.remote`'s host.
  They are in `<runner>-job-ca` as `registry-<host>.crt`. Pushing as
  `<public host>/<owner>/<image>` names the image as a cluster pulls it;
  the nodes then need to trust the CA themselves to pull it.

## Remote runners

A `Runner` with `spec.remote` registers with a forge the operator doesn't
manage, using a registration token you mint there: from the site
administration, org or repository **Actions → Runners → Create new
runner** page, or its API. The token decides whether the runners serve the
instance, an org or a repository. The operator makes no API calls to that
forge, so the cluster holds no API token for it, only the registration
token. This is how to run jobs for a Gitea in one cluster on another
cluster's nodes: the runners only make outbound connections.

```yaml
apiVersion: hyperspike.io/v1
kind: Runner
metadata:
  name: burst
  namespace: ci
spec:
  remote:
    url: https://git.example.com     # as the runner pods reach it
    registrationTokenSecretRef:
      name: gitea-runner-token
      key: token
    caSecretRef:                     # only for a privately signed certificate
      name: gitea-ca
      key: ca.crt
  replicas: 2
  labels:
  - cluster-b:docker://node:20-bookworm
```

Both Secrets must be in the `Runner`'s namespace; `Ready` is False with
`SecretNotFound` or `SecretKeyNotFound` until they are. The token is read
only when a runner first registers, so it can be one that has since
expired, as long as each runner has already registered with it. Give the
runners a label naming the cluster and pick it with `runs-on`.

The operator can't remove a remote forge's registrations: scaling down or
deleting the `Runner` leaves offline runners named `<runner>-<n>.<namespace>`
for the forge's admins to remove.

The runner pods are labelled `hyperspike.io/role: runner`. A `Runner` with
`remote` isn't admitted by a managed instance's
[NetworkPolicies](../gitea/security.md#networkpolicies), even when it points
at one, unless the instance's `networkPolicy.clientScope` is `Cluster` (the
default for an instance created before that field); admit its namespace
there with `clientsFrom`, or set `clientScope: Cluster`.

## Ephemeral runners

With `mode: Ephemeral`, the operator follows the forge's job queue instead
of keeping `replicas` runners: it starts a pod for each queued job the
`Runner`'s labels match, the pod's runner takes one job and exits, and the
forge removes its registration. No job ever shares a runner, or its Docker
daemon, with another, and nothing runs while the queue is empty.

```yaml
apiVersion: hyperspike.io/v1
kind: Runner
metadata:
  name: platform-burst
  namespace: ci
spec:
  org:
    name: platform
  mode: Ephemeral
  labels:                      # required: queued jobs are matched on them
  - ubuntu-latest:docker://node:20-bookworm
  autoscaling:
    maxRunners: 20             # pods at once, busy or not; default 10
    minIdle: 1                 # Gitea only: pods waiting for a job; default 0
    pollIntervalSeconds: 20    # how often the queue is read; default 20
    idleTimeoutMinutes: 5      # an unneeded pod waits, or a pod takes to start, this long; default 5
```

It needs the forge's API, so `org` or `instance` (including an
[external](external.md) connection), not `remote`, and Gitea 1.26.2+ or
Forgejo 15+; an older forge sets `Ready` False with
`EphemeralUnsupported`, and its version is checked again every 10 minutes,
so an upgrade is picked up.

- **Gitea.** Pods run gitea-runner registered with `--ephemeral`, with the
  registration token the operator keeps, which every pod holds. Any pod
  can take any job its labels match. `minIdle` keeps pods registered and
  waiting, so a job doesn't wait for a pod to start.
- **Forgejo.** For each queued job the operator creates an ephemeral
  runner over Forgejo's API and starts a forgejo-runner pod with that
  runner's own credentials, in a Secret the pod owns, that takes exactly
  that job (`one-job --handle`). Pods hold no registration token, and
  `minIdle` doesn't apply, since a pod is started for a job. forgejo-runner
  has no rootless image, so `rootless` isn't supported
  (`RootlessUnsupported`); `config` is written for forgejo-runner.

Several Ephemeral `Runner`s on the same org or instance share its queue:
each queued job goes to the one whose labels match it with the fewest
labels, then the first by namespace and name, so they don't each start a
pod for it. `status.queuedJobs` is the Runner's share, `activeRunners` and
`idleRunners` count its pods, and the `JobsUnmatched` condition is True,
with a Warning event, while queued jobs match no Ephemeral `Runner`'s
labels. The operator exports the same as the metrics
`forge_operator_runner_queued_jobs` and `forge_operator_runner_pods`.
Instance-wide and org `Runner`s don't share a queue, so both may start a
pod for an org's job; the one left without a job is removed after
`idleTimeoutMinutes`.

Pods that finish are deleted. A pod the queue no longer needs, waiting
longer than `idleTimeoutMinutes`, is deleted with its registration; one
that took a job meanwhile finishes it first ([Stopping
runners](#stopping-runners)). Registrations left by pods that are gone,
such as one killed mid-job, are removed once offline.

A pod still Pending after `idleTimeoutMinutes`, because it can't be
scheduled or can't pull an image, is deleted with its registration, and the
next poll starts another for its job. `Ready` turns False with reason
`RunnerPodsNotStarting`, a Warning event and the pod's scheduling or
image error, and stays False while the replacement is Pending, so a pod
that can never start doesn't make `Ready` flap.

The queue is read
every `pollIntervalSeconds`, which is how long a job may wait for its pod
to be created; the pod then has to start, and every job pulls its images
into an empty Docker daemon. A registry mirror (dockerd
`--registry-mirror`) and an external `actions/cache` server cut that.

Switching a `Runner` to Ephemeral deletes its StatefulSet and volumes;
switching back deletes its ephemeral pods, which finish their jobs. Either
way, the registrations the old pods leave are removed once they're
offline, except on Forgejo after switching back: only an Ephemeral
`Runner` reads Forgejo's runner list, so remove those in the forge's
settings.

### Starting pods on job events

Polling means a job can wait up to `pollIntervalSeconds` for its pod to be
created. When the operator runs with `--runner-webhook-url`, each Ephemeral
`Runner` of an org gets an org webhook of its own, signed with a secret in
the Secret `<runner>-webhook`, and the forge tells the operator as soon as a
job is queued (Gitea's `workflow_job`, Forgejo's `workflow_job_waiting`).
The operator then reads the queue at once; the poll still runs, so a missed
delivery only costs time. Instance-wide `Runner`s keep polling: neither
forge sends job events to system webhooks.

The manager listens on `--runner-webhook-bind-address` (`:9444`), behind the
`forge-operator-runner-webhook` Service; the install and the chart include
it, and its NetworkPolicy admits any source, since deliveries are checked
against their `Runner`'s secret. Set the URL forges reach it at:

```yaml
args:
- --runner-webhook-url=http://forge-operator-runner-webhook.forge-operator-system.svc:9444
```

Gitea and Forgejo only deliver to private addresses they allow. The
operator adds the URL's host to the `[webhook] ALLOWED_HOST_LIST` of the
forges it deploys (rolling them once when it is first set). Gitea 28 and
later admit a private address only through an IP entry, so for them the
operator writes the host and the webhook Service's ClusterIPs to
`[security] ALLOWED_HOST_LIST`. It finds the Service from a host of the
form `<name>.<namespace>.svc`, and watches it: if the Service is recreated
with a new ClusterIP, the Gitea 28 forges roll onto it. While the Service
is missing, Gitea 28 refuses deliveries and Ephemeral Runners poll the
queue. A host that isn't a Service name is taken to be public, or used
as given if it's an IP. A `Forge` whose tag names no release (`latest`)
gets both forms in `[webhook]`. Other hosts a forge's webhooks deliver to
go in its `spec.webhookHosts`, which the operator writes to the same list
(see [Trusting the issuer for outbound HTTPS](../gitea/exposing.md#trusting-the-issuer-for-outbound-https)). Your own
`ALLOWED_HOST_LIST` in `spec.config` replaces the operator's, so include
its entries. A forge outside the cluster needs the operator reachable from
it, and its own allowlist set. A failure to create the webhook is a `WebhookFailed` event, and the
Runner keeps polling. The same server receives [ForgeAgents](agents.md#the-webhook)'
labelled issues. `status.webhookID` is the org webhook's id; it is
removed with the `Runner`, when it stops being Ephemeral, and when the
operator runs without the URL.

## Stopping runners

A runner pod stops when `replicas` is scaled down, when a change rolls the
pods, and when its node is drained. A stopping runner takes no new jobs and
lets the ones it is running finish for up to `config.shutdownTimeoutMinutes`
(default 60), then cancels what is left. The pods' termination grace
period is that plus a minute, so:

- a node drain, or a cluster upgrade that drains nodes, waits up to that
  long for each busy runner. Lower it if that is too long to wait; `0`
  cancels running jobs at once, as gitea-runner does by default.
- jobs that run longer than the shutdown timeout are still cancelled.
- a StatefulSet always removes its highest-numbered pods when scaled down,
  idle or not, so a scale-down can wait on a busy pod while others sit
  idle.

The Docker daemon has to outlive the runner for this, since the jobs'
containers run in it. Without `rootless`, the daemon is a
[native sidecar](https://kubernetes.io/docs/concepts/workloads/pods/sidecar-containers/)
(Kubernetes 1.29+), which the kubelet stops only after the runner has
exited. With `rootless`, the runner image stops gitea-runner first and the
daemon after it.

Runner pods started by an operator release from before this behaviour
still have Kubernetes' default 30-second grace period and act_runner's
`shutdown_timeout` of 0. Upgrading the operator rolls them once onto the
new template, and that roll cancels the jobs they are running. Upgrade
when the runners are idle, or expect those jobs to need a re-run.

## Scaling persistent runners

A Persistent `Runner` has the scale subresource, so `kubectl scale
runner/<name> --replicas=5`, a HorizontalPodAutoscaler or a KEDA
`ScaledObject` can set `replicas`; `status.replicas` and `status.selector`
report the StatefulSet's pods. That scales on whatever metric you give
it, not on the job queue, and a StatefulSet removes its highest-numbered
pods first, idle or not: those finish their jobs before stopping
([Stopping runners](#stopping-runners)), so a scale-down can wait on a busy
pod while others sit idle. To follow the queue, use
[Ephemeral runners](#ephemeral-runners); don't let an autoscaler own the
replicas of a `Runner` you also scale by hand.

KEDA (2.18+) has a `forgejo-runner` scaler, for clusters that already run
KEDA and prefer it to Ephemeral runners on Forgejo. It starts a Job per
matching job in the queue, counting running jobs as well as waiting ones,
and each Job's pod runs `forgejo-runner one-job` as one runner registered
beforehand (`forgejo-runner register`), whose `.runner` file every pod
shares; the scaler reads the queue with a user's access token. A sketch of
KEDA's example, with the Docker daemon as a native sidecar so it outlives
the runner:

```yaml
apiVersion: keda.sh/v1alpha1
kind: ScaledJob
metadata:
  name: forgejo-runner
  namespace: ci
spec:
  minReplicaCount: 0
  maxReplicaCount: 10
  jobTargetRef:
    template:
      spec:
        restartPolicy: Never
        initContainers:
        - name: daemon
          image: docker:29.10.1-dind
          restartPolicy: Always
          securityContext: {privileged: true}
          env: [{name: DOCKER_TLS_CERTDIR, value: /certs}]
          startupProbe: {tcpSocket: {port: 2376}, periodSeconds: 2, failureThreshold: 150}
          volumeMounts: [{name: certs, mountPath: /certs}]
        containers:
        - name: runner
          image: data.forgejo.org/forgejo/runner:13.3.0
          command: [sh, -c, "cp /registration/.runner /data/.runner && exec forgejo-runner -c /registration/config.yaml one-job"]
          env:
          - {name: DOCKER_HOST, value: tcp://localhost:2376}
          - {name: DOCKER_TLS_VERIFY, value: "1"}
          - {name: DOCKER_CERT_PATH, value: /certs/client}
          volumeMounts:
          - {name: certs, mountPath: /certs}
          - {name: data, mountPath: /data}
          - {name: registration, mountPath: /registration}   # .runner and config.yaml
        volumes:
        - {name: certs, emptyDir: {}}
        - {name: data, emptyDir: {}}
        - {name: registration, secret: {secretName: forgejo-runner-registration}}
  triggers:
  - type: forgejo-runner
    metadata:
      name: burst                    # the registered runner
      address: https://git.example.com
      org: platform                  # or owner and repo, or global: "true"
      labels: ubuntu-latest
    authenticationRef:
      name: forgejo-runner-creds     # a TriggerAuthentication with parameter token
```

`.runner` holds the runner's credentials, so keep it in a Secret. Check the
scaler's current parameters in
[KEDA's documentation](https://keda.sh/docs/latest/scalers/forgejo/); the
operator doesn't manage any of this.

## Isolation

Jobs run in Docker containers, which needs privileges, unless the
[Kubernetes backend](#kubernetes-backend) runs them as pods. Pick the
strongest option your nodes support, and give runners a namespace of their
own whose Pod Security level allows them:

| Mode | Docker daemon | Pod |
|------|---------------|-----|
| default | root, in a privileged `docker:dind` sidecar | privileged |
| `rootless: true` | UID 1000 in a user namespace, in the runner container (`gitea/runner:*-dind-rootless`) | privileged, which rootless Docker needs to set up its namespaces |
| `rootless: true` + `userNamespaces: true` | root of the pod's own user namespace (`hostUsers: false`), which is an unprivileged user on the node, in a `docker:dind` sidecar | **not** privileged: unmasked `/proc`, unconfined seccomp and AppArmor, and the capabilities Docker needs, all within the pod's user namespace |

`userNamespaces` needs nodes with user-namespace support: Kubernetes 1.33+,
Linux 6.3+ and containerd 2.0+ or CRI-O 1.25+. A job that escapes its
container then lands as an unprivileged user on the node.

With `userNamespaces`, the daemon isn't rootless Docker, whose nested user
namespace would leave job containers too few IDs for images with files
owned by `nobody` (65534), and whose network needs `/dev/net/tun`, which
such a pod can't mount. Instead the daemon is root within the pod's user
namespace, so job containers get all 65536 of the pod's IDs, and jobs
reach the network through a bridge, as with the default daemon. What jobs
can't do:

- **Resource limits.** The pod's cgroup belongs to the node, so the daemon
  can't create cgroups for job containers: they run in the daemon's,
  without limits of their own, as with rootless Docker. `docker run
  --memory` and similar flags fail; `daemonResources` limits all the jobs
  together.
- **Privileged containers.** `docker run --privileged` fails.

The daemon uses legacy iptables when the node hasn't loaded the
`nf_tables` modules, which a user namespace can't load.

Treat runners as able to run whatever the org's repositories push. Don't
share a runner between orgs with different trust levels.

### Kubernetes backend

`backend: Kubernetes` runs no Docker daemon: gitea-runner starts each job
as a pod in the `Runner`'s namespace, through the API server, and the
runner pod itself is unprivileged (UID 1000, read-only root filesystem, no
capabilities). Labels name the job image with `kubernetes://`:

```yaml
spec:
  backend: Kubernetes
  labels:
  - ubuntu-latest:kubernetes://docker.gitea.com/runner-images:ubuntu-latest
```

The operator grants the runners' ServiceAccount the Role `<runner>-jobs` in
that namespace: pods (create, get, list, delete), `pods/exec` (create,
get), `pods/log` (get) and Secrets (create, delete), which it holds itself
to grant. Job pods are only as privileged as the namespace's Pod Security
level and the job images allow, so the namespace's level, not the
runner's, is the boundary. Jobs can't use Docker actions or `docker://`
steps, and a job container's `options`, `volumes` and `credentials` fail
the job; see gitea-runner's
[Kubernetes backend](https://gitea.com/gitea/runner/src/branch/main/docs/kubernetes.md).
It needs Kubernetes 1.30+, works with Persistent and, on Gitea, Ephemeral
runners, and isn't available to Ephemeral runners on Forgejo
(`KubernetesBackendUnsupported`), which run forgejo-runner: use
`mode: Persistent` there, whose runners still start a pod per job.

Job pods carry these labels, through gitea-runner's `kubernetes.pod_template`:

| Label | Value |
|-------|-------|
| `hyperspike.io/role` | `runner` |
| `hyperspike.io/instance`, `hyperspike.io/instance-namespace` | the name and namespace of the managed forge the `Runner` registers with |
| `hyperspike.io/runner` | the `Runner`'s name |
| `hyperspike.io/runner-job` | `true` |

Runner pods carry the first two rows too. The forge's NetworkPolicy admits
pods with those labels, from the namespaces of its `Runner`s, to its HTTP
and SSH ports (see [NetworkPolicies](../gitea/security.md#networkpolicies)).
Select job pods with the last two, for your own NetworkPolicies, for
example. None of them is in the runner StatefulSet's selector, so it never
adopts a job pod.

Labels aren't an authentication boundary: anyone who can create pods in a
`Runner`'s namespace can set them. Use them to select job pods, not to
trust them, and limit who can create pods in those namespaces.

Upgrading to an operator that writes these labels restarts the runner
pods of every `Runner` on a managed forge once, and a job still running is
stopped after `shutdown_timeout`. With
[NetworkPolicies](../gitea/security.md#networkpolicies) enabled, the
forge keeps admitting every runner in the cluster (`clientScope` resolves
to `Cluster` for a forge that existed before the upgrade), so those pods
aren't cut off. Set the forge's `networkPolicy.clientScope: Forge` once
they have restarted with the new labels; a job still running in an old
pod at that point can't reach the forge and fails.

### Agent runners

`agent` turns a Kubernetes-backend `Runner` into a sandbox for jobs that
run AI agents, or any code you don't trust to reach the network:

```yaml
apiVersion: hyperspike.io/v1
kind: Runner
metadata:
  name: agents
  namespace: agents
spec:
  org: {name: platform}
  backend: Kubernetes
  mode: Ephemeral                  # Persistent on Forgejo
  labels: ["agent:kubernetes://ghcr.io/acme/agent-tools:1.4"]
  agent:
    runtimeClassName: gvisor
    maxDurationMinutes: 60
    egress:
      modelGateway: {name: agentgateway, namespace: ai, port: 8080}
      fqdns:                       # needs Cilium
      - {host: proxy.golang.org}
      - {host: "*.npmjs.org", ports: [443]}
      cidrs: [203.0.113.0/24]
```

Each job pod then gets:

- **The RuntimeClass**, such as gVisor or Kata, so a job that escapes its
  container lands in a sandboxed kernel rather than on the node.
- **A deadline.** The kubelet stops the pod after `maxDurationMinutes`
  (default 60). gitea-runner's job timeout is a minute shorter, or
  `config.timeoutMinutes` if that's shorter still, so the job is
  reported as failed rather than lost.
- **No Kubernetes credentials or Service links:** no ServiceAccount token,
  and no other Services' addresses in its environment.
- **The model gateway's URL** as `MODEL_GATEWAY_URL`, such as
  `http://agentgateway.ai.svc:8080`. The gateway (agentgateway, LiteLLM or
  any proxy that adds the provider's credentials) holds the model keys, so
  job pods never see one. Map the URL to the variable your agent reads,
  such as `ANTHROPIC_BASE_URL`, in the workflow.
- **The forge's [MCP server](../gitea/mcp.md)'s URL** as `FORGE_MCP_URL`,
  such as `http://git-mcp.default.svc/mcp`, when the `Forge` the runners
  register with has `spec.mcp`. A forge reached through a connection or
  `spec.remote` has no server the operator knows of.
- **The forge's private CA**, when its in-cluster certificate has one,
  as every job gets it (see **TLS in jobs** under [Actions runners](#actions-runners)), so jobs can verify
  the forge's Services and, with `spec.tls`, its MCP server.
- **Default-deny egress.** The policy `<runner>-jobs` lets job pods reach
  only:

  | Destination | Ports |
  |---|---|
  | Cluster DNS (`kube-system` pods labelled `k8s-app: kube-dns`) | 53 UDP and TCP |
  | The forge's pods | `http`, `ssh` |
  | The forge's MCP server's pods, when it has `spec.mcp` | `mcp` |
  | The ingress controller's pods, when the `Forge` has `ingress.host` | all |
  | The model gateway's pods | the Service port's target port |
  | The `Runner`'s own pods, for the cache server | `config.cache.port`, pinned to 8088 unless set |
  | `egress.cidrs` | all |
  | On Cilium, the forge's external host by name, and `egress.fqdns` | 443, or each entry's `ports` |

  Everything else, the Kubernetes API and the internet included, is
  denied.

On a cluster that serves Cilium's `CiliumNetworkPolicy`, the policy is
one of those; elsewhere it is a NetworkPolicy. Cilium adds two things a
NetworkPolicy can't do:

- **Host names.** `egress.fqdns` and the forge's external host are allowed
  by name, so a Runner whose forge the operator doesn't deploy (`remote`
  or a `connection`) works too, by the host in its URL.
- **DNS filtering.** Cluster DNS answers job pods only for names under the
  cluster domain (the `Forge`'s `clusterDomain`, `CLUSTER_DOMAIN`, or the
  domain in the operator pod's DNS search list), the
  forge's host and `egress.fqdns`. Cilium's DNS proxy refuses any other
  query, so a job can't send data out by looking up names under a domain
  someone else runs.

  Job pods get `dnsPolicy: None`, with cluster DNS and only the cluster's
  search domains (`<namespace>.svc.<domain>`, `svc.<domain>`, `<domain>`),
  so no name in the search list falls outside those rules. The kubelet
  would add the node's own search domains, whose names Cilium refuses, and
  musl, unlike glibc, gives up at the first refusal, so Alpine-based job
  images couldn't resolve the forge's host. The operator reads cluster
  DNS's address from its own pod's `/etc/resolv.conf`; when it runs on its
  node's DNS (or outside the cluster) it can't, and job pods keep the
  kubelet's DNS. Names under the node's domains then need their full name.

`host` takes Cilium's `matchName`, or `matchPattern` when it has a `*`:
check how your Cilium version matches a `*` against several labels before
relying on `*.example.com` for `a.b.example.com`.

The operator checks for Cilium on every reconcile, so installing it later
moves `Runner`s onto a `CiliumNetworkPolicy` without a restart. It
restores a changed `CiliumNetworkPolicy` only if Cilium was there when it
started.

Jobs reach the forge at its `ROOT_URL`, the `Forge`'s external host. The
policy allows two things for it:

- The ingress controller's pods (the `Forge`'s `networkPolicy.ingressFrom`,
  or the default for its Ingress class). That works when the job's node
  sends the host's address straight to those pods. kube-proxy does that for
  a LoadBalancer Service's IPs, unless the load balancer sets `ipMode:
  Proxy`, and for its own node's address at a NodePort or `hostPort`, which
  is how a single-node cluster such as minikube's ingress addon works.
- The IPs the `Forge`'s Ingress reports in `status.loadBalancer.ingress`,
  or its Gateways in `status.addresses`, on port 443 only. That covers a
  Proxy-mode IP, and other nodes when the ingress controller reports node
  addresses. The `Forge` lists them in `status.addresses`, and the policy
  follows them as they change.

A load balancer known only by host name, such as AWS's, matches neither,
so a `Forge` whose Ingress or Gateways report only host names gets
`CiliumRequired`. With Cilium the policy allows the host by name instead.
Without it, add the load balancer's subnets to `egress.cidrs`. A CIDR
allows every port, which on a node includes the kubelet's, so prefer the
load balancer's subnets to the nodes'.

The operator writes the policy before the runner config that carries
the agent settings, and before it starts any runner pod, so no job pod
runs without it. A change to `agent` updates the policy first, and rolls
the runner pods. Job pods of runner pods started before `agent` was set
are under the policy too, since they already carry the job labels, but
get the RuntimeClass and deadline only once their runner pod is replaced.

While the cluster can't enforce the spec, the `Runner` runs no runner
pods: a Persistent one's StatefulSet is scaled to zero and an Ephemeral
one starts none, and `Ready` is False with one of these reasons:

| Reason | When |
|---|---|
| `CiliumRequired` | Without Cilium: `egress.fqdns` is set, the runners register with a forge the operator doesn't deploy (`remote` or a `connection`), the `Forge` is behind a Gateway without `networkPolicy.ingressFrom`, or its Ingress or Gateways report only host names in `status.addresses`. A NetworkPolicy can't allow a host name. |
| `RuntimeClassNotFound` | `runtimeClassName` names a RuntimeClass that doesn't exist. |
| `ModelGatewayNotFound` | The gateway Service doesn't exist, has no port `port` or no selector, or is in a namespace the operator doesn't watch. |
| `ModelGatewayInRunnerNamespace` | The gateway is in the `Runner`'s namespace, where the runners' ServiceAccount can exec into its pods and read its keys. |

The operator watches the RuntimeClass and the gateway Service, so
creating or fixing them resumes the `Runner`.

An agent runner limits what a job can reach, not what the bot account
running the agent can make other runners do: a bot that can push a
workflow can run it on any runner serving the repository. Give agents
read access and have them work from a fork; see
[bots](users.md#bots) and the
[software factory design](../design/software-factory-agent.md#security-keeping-the-agent-in-its-sandbox).
[AI agents](../gitea/agents.md) puts an agent runner, a bot and a model
gateway together, with recipes for agentgateway and LiteLLM.

## Deleting

Deleting a `Runner` removes its runners from the org or instance, then
deletes its StatefulSet, volumes, Secret and ConfigMaps. Scaling `replicas`
down deletes the volumes of the replicas scaled away, and removes their
registrations once they're offline. Remote runners are only deleted from
the cluster.

Removing registrations needs the forge's runners API (Gitea 1.25 and
later). Without it, a `RunnersNotRemoved` Warning event names the runners
to remove in the forge's settings, and the `Runner` is deleted anyway.

## Status

`Ready` is True once the registration token, ServiceAccount and StatefulSet
are in place, or, for an Ephemeral `Runner`, once it follows the job queue
([Ephemeral runners](#ephemeral-runners) covers `RunnerPodsNotStarting`,
and [agent runners](#agent-runners) the reasons an agent `Runner` is
held). `status.url` is the URL the runners connect to (the
instance's in-cluster Service for `org` and `instance`), and `status.tls`
says whether that is over TLS.

An `instance` `Runner` on a [connection](external.md) registers through
the admin API, so the operator first checks the connection's token may use
it. A token that isn't a site administrator's with `write:admin`, such as
an org owner's, sets `Ready` False with `AdminTokenRequired` before
anything is created. The token Secret is watched; the token's account
being made an admin in the forge isn't, so the `Runner` asks again hourly.
