# Design: agent runners

Status: implemented (#866, #867, #967, #968; guides in [runners](../resources/runners.md#agent-runners) and [AI agents](../gitea/agents.md)) · Phase 1 of the [software factory plan](software-factory.md)

## Summary

`Runner.spec.agent` turns a Runner with the Kubernetes backend into a sandbox for AI agents. Every job already runs in a pod of its own, and the agent block adds three limits to those pods:

1. **Isolation.** A RuntimeClass, such as gVisor or Kata, so a job that escapes its container lands in a sandboxed kernel, not on the node.
2. **A deadline.** A hard limit on how long a job pod lives, enforced by the kubelet, mirroring Copilot's 59-minute cap.
3. **Default-deny egress.** A job can reach only the forge, a model gateway, cluster DNS and the hosts the spec names. On Cilium this is a CiliumNetworkPolicy with DNS-aware FQDN rules. Without Cilium it is a plain NetworkPolicy, and FQDN entries are refused.

The model gateway, such as agentgateway or LiteLLM, holds the model provider's keys and runs outside the Runner's namespace. Job pods get its URL as `MODEL_GATEWAY_URL` and never see a key. The bot's forge token reaches the job as an Actions secret (see [bot users](software-factory-bot-users.md)), so the Runner holds no credentials of its own.

```yaml
apiVersion: hyperspike.io/v1
kind: Runner
metadata:
  name: agents
spec:
  org: {name: platform}
  backend: Kubernetes
  mode: Ephemeral                  # Persistent on Forgejo; see below
  labels: ["agent:kubernetes://ghcr.io/acme/agent-tools:1.4"]
  agent:
    runtimeClassName: gvisor
    maxDurationMinutes: 60
    egress:
      modelGateway: {name: agentgateway, namespace: ai, port: 8080}
      fqdns:
      - {host: proxy.golang.org}
      - {host: "*.npmjs.org"}
      cidrs: []
```

## Background

- **gitea-runner's Kubernetes backend** (v6.1.0, `docs/kubernetes.md`, `act/container/kubernetes.go`) starts each job as a pod in the runner's namespace. `kubernetes.pod_template` in `config.yaml` is merged into every job pod as a whole manifest, metadata included, like a strategic merge patch. A container named `job` merges into the job container. Job pods mount no ServiceAccount token unless the template asks for one, and they carry `app.kubernetes.io/managed-by: gitea-runner` and `com.gitea.runner.uuid`. By default, the runner copies files into the job over `pods/exec`. The `auto` and `direct` transfer modes instead have the job fetch them from the runner pod.
- **Forgejo.** Ephemeral runners on Forgejo run forgejo-runner, which has no Kubernetes backend, and the Runner reports `KubernetesBackendUnsupported`. Persistent runners on Forgejo run gitea-runner, which does have one. Persistent with the Kubernetes backend is still one pod per job: only the runner pod persists, and it runs no jobs itself. Forgejo gets the same sandbox through `mode: Persistent`.
- **The forge's ingress policy** (`giteaNetworkPolicy`) admits pods labelled `hyperspike.io/role: runner`, `hyperspike.io/instance` and `hyperspike.io/instance-namespace` (the Forge's name and namespace) to the forge's HTTP and SSH ports, from the namespaces of the Runners that register with it. Woodpecker servers are admitted the same way by `hyperspike.io/role: woodpecker`. Runner pods and Kubernetes-backend job pods carry these labels. The namespace is the boundary, since anyone who can create pods there can set the labels.
- **No Cilium support exists yet.** The operator writes only `networking.k8s.io` NetworkPolicies, for ingress. Optional APIs are detected through the RESTMapper, as `detectGatewayAPI` does in `gitea_gateway.go`.
- **The egress pattern** comes from the [report](../reports/Code%20factories%20for%20forge%20operator.md#kubernetes-now-has-a-standard-sandbox-and-the-egress-pattern-is-settled). Default-deny makes the gateway the only way out. Cilium's DNS proxy closes off DNS exfiltration through cluster DNS, which agent-sandbox [#1045](https://github.com/kubernetes-sigs/agent-sandbox/issues/1045) records. The forge is the one destination the operator controls, so forge access uses the bot's own scoped token, with no gateway in between.

## Goals

- An agent job can reach the forge, the model gateway and the listed hosts, and nothing else: not the internet, other namespaces or the Kubernetes API.
- A job pod is never running without that policy in place, not even briefly.
- Gitea and Forgejo get the same boundary.
- Model keys never enter a job pod.
- A cluster that can't enforce the spec says so and runs no jobs.

## Non-goals

- **Deploying the gateway.** agentgateway, LiteLLM or any other gateway is the user's to run. The docs give recipes.
- **Egress control for the runner pod.** It needs the API server, the forge, and wherever `uses:` actions come from, which is `github.com` unless the forge sets `DEFAULT_ACTIONS_URL`. It runs no job code. Restricting it is a separate change.
- **Agent sandboxing on the Docker backend.** Docker-in-pod puts every job in one pod with a Docker daemon, which a per-job policy can't separate. `agent` requires `backend: Kubernetes`.
- **Job resources and node placement.** A general `jobTemplate`-style field for every Kubernetes-backend Runner is separate from this design. `agent` sets only what the sandbox needs.
- **Per-call identity at the gateway.** Phase 1 identifies callers by network position only. See [later](#later-caller-identity-at-the-gateway).

## API

### `RunnerSpec`

```go
// agent runs each job in a sandbox for AI agents: a RuntimeClass, a
// deadline, and egress limited to the forge, a model gateway, cluster
// DNS and the hosts listed. It needs backend Kubernetes, which on
// Forgejo needs mode Persistent. Changing it rolls the runner pods; jobs
// already running keep the policy they started with until they end.
// +optional
Agent *RunnerAgent `json:"agent,omitempty"`
```

CEL on `RunnerSpec`: `!has(self.agent) || (has(self.backend) && self.backend == 'Kubernetes')`, with the message "agent needs backend Kubernetes". Also, `!has(self.agent) || !has(self.config) || !has(self.config.timeoutMinutes) || self.config.timeoutMinutes <= self.agent.maxDurationMinutes`, with the message "config.timeoutMinutes can't exceed agent.maxDurationMinutes".

### `RunnerAgent`

```go
type RunnerAgent struct {
    // runtimeClassName is the RuntimeClass job pods run with, such as
    // gvisor or kata. Unset uses the cluster's default runtime. A
    // RuntimeClass that doesn't exist stops the Runner with
    // RuntimeClassNotFound.
    // +kubebuilder:validation:MaxLength=253
    // +optional
    RuntimeClassName string `json:"runtimeClassName,omitempty"`

    // maxDurationMinutes is the longest a job pod may run before the
    // kubelet stops it (activeDeadlineSeconds). gitea-runner's own job
    // timeout defaults to the same, so the job is reported as failed
    // rather than lost. Defaults to 60.
    // +kubebuilder:default:=60
    // +kubebuilder:validation:Minimum=1
    // +kubebuilder:validation:Maximum=1440
    // +optional
    MaxDurationMinutes int32 `json:"maxDurationMinutes,omitempty"`

    // egress is where job pods may connect, besides the forge and
    // cluster DNS, which are always allowed.
    // +optional
    Egress RunnerAgentEgress `json:"egress,omitempty"`
}

type RunnerAgentEgress struct {
    // modelGateway is the Service that proxies model requests and holds
    // the provider keys. Job pods may connect to it, and get its URL as
    // MODEL_GATEWAY_URL.
    // +optional
    ModelGateway *ServicePortRef `json:"modelGateway,omitempty"`

    // fqdns are hosts outside the cluster that job pods may connect to,
    // such as package mirrors. They need Cilium: without it, the Runner
    // stops with CiliumRequired rather than allowing more or less than
    // listed.
    // +listType=atomic
    // +kubebuilder:validation:MaxItems=64
    // +optional
    FQDNs []EgressFQDN `json:"fqdns,omitempty"`

    // cidrs are address ranges job pods may connect to, for hosts with
    // fixed addresses. They work with any NetworkPolicy implementation.
    // +listType=set
    // +kubebuilder:validation:MaxItems=64
    // +kubebuilder:validation:items:MaxLength=43
    // +kubebuilder:validation:items:XValidation:rule="isCIDR(self)",message="must be a CIDR"
    // +optional
    CIDRs []string `json:"cidrs,omitempty"`
}

// EgressFQDN is a host, or a pattern of hosts, and the ports allowed to
// it.
type EgressFQDN struct {
    // host is a host name, such as proxy.golang.org, or a pattern with "*"
    // wildcards, such as "*.npmjs.org".
    // +kubebuilder:validation:MaxLength=253
    // +required
    Host string `json:"host"`

    // ports allowed to the host. Defaults to 443.
    // +listType=set
    // +kubebuilder:validation:MaxItems=8
    // +optional
    Ports []int32 `json:"ports,omitempty"`
}

// ServicePortRef is a port of a Service, in any namespace.
type ServicePortRef struct {
    // name of the Service.
    // +required
    Name string `json:"name"`
    // namespace of the Service. Defaults to the Runner's.
    // +optional
    Namespace string `json:"namespace,omitempty"`
    // port is the Service's port number.
    // +required
    Port int32 `json:"port"`
    // scheme of the URL job pods get. Defaults to http.
    // +kubebuilder:validation:Enum=http;https
    // +optional
    Scheme string `json:"scheme,omitempty"`
}
```

An `EgressFQDN` is one required `host` rather than exclusive `name` and `pattern` fields, which kube-api-linter rejects: a `*` makes it a pattern.

### Conditions

`Ready` is False with one of these reasons. While it is False, no runner pods run with the agent config.

| Reason | When |
|---|---|
| `CiliumRequired` | `egress.fqdns` is set and the cluster serves no `cilium.io/v2` `CiliumNetworkPolicy`. |
| `RuntimeClassNotFound` | `runtimeClassName` names a RuntimeClass that doesn't exist. |
| `ModelGatewayNotFound` | `modelGateway.service` doesn't exist, or has no port `port`. |
| `ModelGatewayInRunnerNamespace` | `modelGateway.service` is in the Runner's namespace, where the runner's ServiceAccount can exec into its pods. |
| `KubernetesBackendUnsupported` | Unchanged: Forgejo with `mode: Ephemeral`. The message now points at `mode: Persistent`. |

## Design

### Job pods

The operator renders `kubernetes.pod_template` into the runner's `config.yaml`, which it already writes (`runnerConfigFile` in `runner_config.go`):

```yaml
kubernetes:
  pod_template:
    metadata:
      labels:
        hyperspike.io/role: runner            # with the next two, the forge's ingress policy admits it
        hyperspike.io/instance: git
        hyperspike.io/instance-namespace: forge
        hyperspike.io/runner: agents          # the egress policy selects it
        hyperspike.io/runner-job: "true"
    spec:
      runtimeClassName: gvisor
      activeDeadlineSeconds: 3600
      automountServiceAccountToken: false     # the default, but set explicitly
      enableServiceLinks: false               # no other Services' addresses in env
      containers:
      - name: job
        env:
        - {name: MODEL_GATEWAY_URL, value: "http://agentgateway.ai.svc:8080"}
```

- **Labels.** Job pods get `hyperspike.io/runner` and `hyperspike.io/runner-job`, which are new, rather than the runner pods' `labels(runner.Name)`. That set is the runner StatefulSet's selector, and a StatefulSet adopts orphan pods matching its selector. `hyperspike.io/role: runner` with the Forge's `hyperspike.io/instance` and `hyperspike.io/instance-namespace` lets job pods reach the forge's HTTP and SSH ports under the forge's ingress policy, from the Runner's namespace. Job pods of Kubernetes-backend Runners without `agent` carry them too.
- **Deadline.** `activeDeadlineSeconds` is `maxDurationMinutes × 60`. gitea-runner's `runner.timeout` is set one minute shorter, unless `config.timeoutMinutes` is lower still. The runner then cancels the job and reports it as failed before the kubelet kills the pod.
- **Transfer mode.** It stays at the default, `pods/exec`, so a job never needs to connect to the runner pod. If the Runner enables the cache, the egress policy allows job pods to reach the runner pod on the cache port. The operator then pins `cache.port` to 8088, because a random port can't be written into a policy.
- **Config hash.** The pod template is part of `config.yaml`, so a change to `agent` changes the runner config hash and rolls the runner pods, as other config changes do.

### Egress policy

The controller writes one policy, named `<runner>-jobs` (the name the job pod Role already uses, for a different kind), owned by the Runner and selecting `hyperspike.io/runner: <name>` and `hyperspike.io/runner-job: "true"` in the Runner's namespace. It allows:

| Destination | Ports | How it is selected |
|---|---|---|
| Cluster DNS | 53 UDP and TCP | `kube-system` pods labelled `k8s-app: kube-dns` |
| The forge's pods | `http`, `ssh` | `giteaPodSelector` in the Forge's namespace |
| The forge's `ROOT_URL` host | 443, or the URL's port | FQDN on Cilium; see [the forge's URL](#the-forges-url-from-a-job) |
| The model gateway's pods | the Service port's `targetPort` | the Service's selector, in its namespace |
| The runner pods | the cache port, if the cache is on | `runnerPodLabels` |
| `fqdns` | each entry's ports | Cilium `toFQDNs` |
| `cidrs` | all | `ipBlock` / `toCIDR` |

Everything else, including the Kubernetes API server, is denied.

**On Cilium** (detected through the RESTMapper, like `detectGatewayAPI`), the policy is a `cilium.io/v2` `CiliumNetworkPolicy`:

- **DNS.** The rule to cluster DNS carries an L7 `dns` rule. It allows only the forge's host, the `fqdns` entries, and names under the cluster domain. That closes DNS exfiltration: queries for any other name are refused by Cilium's DNS proxy before they reach CoreDNS, which would forward them upstream. Cluster-domain names are allowed because resolv.conf search paths expand short names into them (`ndots:5`), and CoreDNS answers those itself. The cluster domain is the one the operator already uses for the Forge, `Forge.spec.clusterDomain`, or the detected domain.
- **FQDNs.** `toFQDNs` with `matchName` or `matchPattern`, and the listed ports. Cilium allows the IPs that its DNS proxy saw resolved for those names, which is why the DNS rule must also list them.
- **In-cluster destinations.** Forge pods, gateway pods and runner pods are allowed with `toEndpoints`, using the namespace label `k8s:io.kubernetes.pod.namespace`.

**Without Cilium**, it is a `networking.k8s.io/v1` NetworkPolicy with `policyTypes: [Egress]` and the same peers. Host names can't be expressed:

- `fqdns` set: no policy is written, the agent pod template isn't rendered, the runner pods are scaled to zero, and `Ready` is False with `CiliumRequired`.
- The forge's `ROOT_URL` host: see the next section.

If Cilium is installed after the Runner, a reconcile triggered by the CRD appearing replaces the NetworkPolicy with a CiliumNetworkPolicy. The operator's cache must therefore start watching the Cilium kind once it is served, as Gateway API detection does now.

### Ordering

A job pod must never exist without its policy. NetworkPolicies select pods by label, and the labels are on the pod from creation, so it is enough that the policy exists before the first job pod. The controller:

1. writes the egress policy, and checks the RuntimeClass and the gateway Service;
2. only then writes `config.yaml` with the agent pod template;
3. only then lets runner pods run: the StatefulSet's replicas for Persistent, and job-pod creation for Ephemeral.

If step 1 fails, the controller doesn't move on, and a Runner that already has runner pods keeps the config it had. On a change to `agent` (a new FQDN, say), the policy is updated before the runner config, so pods started from the new config are never under the old policy. Jobs from the old config, under a policy that just got wider or narrower, finish under the new policy.

### The forge's URL from a job

actions/checkout, and most agent tools, use the URL the forge gives the job (`github.server_url`), which is the forge's `ROOT_URL`. With an ingress or Gateway, that is the public host, so a job connects to the ingress's address, not to the forge's pods.

- **On Cilium**, the `ROOT_URL` host is added to the FQDN and DNS rules, which covers wherever it resolves.
- **Without Cilium**, the operator can't allow a host name. When the Forge has no ingress, `ROOT_URL` is the in-cluster Service and the forge-pods rule covers it. When it has one, the controller allows the ingress controller's pods (the same peers `ingressPeers` admits). That works only if the cluster routes traffic for the load balancer's address to those pods inside the cluster, which kube-proxy does for a LoadBalancer Service's `status.loadBalancer.ingress` IPs, but not for every cloud load balancer. The Phase 0 spike decided whether that is reliable enough.

#### Result: the ingress rule works where the node rewrites the address

Done on 26 Dec 2026 (`hack/spikes/forge-url.sh`), on two-node kind clusters with Kubernetes 1.37, ingress-nginx 1.15.1 behind MetalLB 0.16.2, and Calico 3.33.1 with kube-proxy in iptables, ipvs and nftables mode, plus kindnet's own NetworkPolicy with iptables and nftables. All five agree. A job pod under the policy the operator writes (cluster DNS and the `ingress-nginx` namespace, with no port) tries the ingress host at each address it might resolve to. A control policy without the ingress rule blocks every case, so the rule is what lets traffic through. A third policy adds the address to `cidrs` (run with iptables on both CNIs).

| The host resolves to | Job on the controller's node | Job on another node | With the address in `cidrs` |
|---|---|---|---|
| A LoadBalancer IP, `ipMode: VIP` or unset (MetalLB, kube-vip, most clouds' IP load balancers) | works | works | works |
| A LoadBalancer IP with `ipMode: Proxy` | blocked | blocked | works |
| A load balancer the Service lists only by host name (AWS ELB and NLB) | blocked | blocked | works |
| A node, at the controller's `hostPort` (minikube's ingress addon) | works | blocked | works |
| A node, at the controller's NodePort | works | blocked | works |

The rule matches only when the job's own node rewrites the destination to the controller's pod before the CNI checks the policy. kube-proxy does that for a LoadBalancer IP in VIP mode in all three modes, and for its own node's address at a NodePort, as the CNI's portmap does for a `hostPort`. It does nothing for a Proxy-mode IP, a host name, or another node's address. The packet then leaves for an address outside the cluster, which no pod selector matches. A load balancer outside the cluster that forwards to NodePorts and isn't in the Service's status (a CDN, DNS pointing at the nodes, an externally managed load balancer) is the same case as a host name.

**Decision.** A Forge with an ingress and no Cilium doesn't report `CiliumRequired`. The ingress rule stays: it never allows more than the ingress controller's pods. Where it doesn't match, jobs are blocked, not given wider egress. Two changes followed ([#964](https://github.com/hyperspike/forge-operator/issues/964)):

- **Allow the Ingress's addresses as well.** The Forge copies its Ingress's `status.loadBalancer.ingress`, or its Gateways' `status.addresses`, into its own `status.addresses`, and the controller adds an `ipBlock` for each IP there, on the `ROOT_URL`'s port only. That covers Proxy-mode IPs, and the other nodes when the status lists node addresses (a controller that reports its node's IP, such as ingress-nginx with `--report-node-internal-ip-address`). The `cidrs` column shows an `ipBlock` is enough. The port matters, since a node's address also serves the kubelet and every NodePort.
- **Fail with a reason when the status names only host names.** On a cluster without Cilium, an Ingress or Gateway whose status has addresses but no IP (AWS's load balancers) gives `CiliumRequired`. The message names the host and suggests `agent.egress.cidrs` for the load balancer's subnets. Today those jobs fail in actions/checkout, with no condition explaining why. With no addresses yet, the policy is written without them, which allows less, and is rewritten when they arrive: the Forge watches its Ingress and Gateways, and the Runner the Forge's `status.addresses`.

**On Cilium with its own Gateway** (checked on `make minikube`, Cilium 1.20 with its Gateway API on, 26 Dec 2026). A Forge with `spec.gateway` on the `cilium` GatewayClass, its Gateway given an address from a `CiliumLoadBalancerIPPool`, reports that address in `status.addresses` once the Gateway does, and the agent Runner's CiliumNetworkPolicy gets the `toCIDRSet` rule on 443. Job-labelled pods reach the forge through the Gateway at its load balancer IP and at its Service's ClusterIP. They do so with the `toCIDRSet` rule removed as well. Cilium's Envoy checks the client's egress policy against the route's backend, so the rule for the forge's pods is what admits them. A pod allowed only DNS gets `403 Access denied` from Envoy at the same address. On Cilium the address rule is therefore redundant for a Cilium Gateway, though not for a load balancer Cilium doesn't serve, and the sandbox holds either way.

### Model gateway

The controller reads the gateway Service and watches it, so a changed selector or port updates the policy. It doesn't require the gateway to be agentgateway. Any HTTP proxy that adds provider credentials works, and the docs cover agentgateway and LiteLLM. Those credentials need not be static keys. The Claude and OpenAI APIs accept SPIRE JWT-SVIDs through workload identity federation, so a gateway with a SPIFFE identity can exchange it for short-lived provider tokens. That is the gateway's configuration, not the Runner's. The isolation rules below apply either way, since a federated token is still worth stealing for its lifetime.

`MODEL_GATEWAY_URL` is `<scheme>://<service>.<namespace>.svc:<port>`. Agent CLIs each read their own variable (`ANTHROPIC_BASE_URL`, `OPENAI_BASE_URL` and so on). The workflow templates in [agent workflows](software-factory-agent-workflows.md) map it, which keeps per-agent knowledge out of the Runner.

The gateway's namespace must not be the Runner's. The runner's ServiceAccount holds `pods/exec` in its own namespace (`runnerJobRules`), so anything acting as it could exec into a gateway pod there and read the provider keys. A gateway in the Runner's namespace stops the Runner with `ModelGatewayInRunnerNamespace`.

### RBAC

- `cilium.io` `ciliumnetworkpolicies`: get, list, watch, create, update, delete.
- `networking.k8s.io` `networkpolicies`: already granted.
- `node.k8s.io` `runtimeclasses`: get, list, watch, which is cluster-scoped read-only.
- `services` in other namespaces: get, list, watch. Check whether the operator's existing grant covers this when watching a single namespace (`cmd/namespaces.go`). With namespace-restricted watching, a gateway outside the watched namespaces can't be read, and the Runner reports `ModelGatewayNotFound`.

## Testing

- **envtest.**
  - The CEL rules.
  - The rendered pod template: labels, RuntimeClass, deadline, env.
  - The NetworkPolicy for every peer combination, and the CiliumNetworkPolicy with a stub CRD installed.
  - Ordering: no config with the agent template before the policy exists.
  - `CiliumRequired`, `RuntimeClassNotFound`, `ModelGatewayNotFound`, `ModelGatewayInRunnerNamespace`.
  - A Forgejo Ephemeral agent Runner reports `KubernetesBackendUnsupported` with the new message.
- **e2e (`test/e2e`, on the minikube kvm2 environment with Cilium).** An agent Runner on each forge. A workflow checks out the repo, calls the gateway (a stub HTTP server is enough), resolves and fetches an allowed FQDN, and then fails to fetch `example.com`, resolve `example.com`, reach the API server, or reach a pod in another namespace. A job that runs past `maxDurationMinutes` fails.
- **e2e without Cilium.** The same Runner with only `cidrs` works; adding an FQDN gives `CiliumRequired` and no runner pods.

### Result: on a cluster

Run for #964, on 26 Dec 2026, from `main` after #967 and #968.

- **`make minikube` (Cilium, CRI-O).** `make test-e2e`: 20 of 20 specs on Gitea and Forgejo, the agent specs included (#968).
- **kind v0.33.0 (kindnet's NetworkPolicy, containerd 2.3) with gVisor release-20261225.0.** `make test-e2e E2E_FOCUS='!waf' E2E_RUNTIME_CLASS=gvisor`: 18 of 18 on both forges. The WAF specs were left out because they need an ingress. Agent jobs ran under runsc with plain NetworkPolicy egress: a PR from the bot, the gateway reachable, the decoy, the API server and the internet not, CI held for approval, and the `maxDurationMinutes` job stopped.
- **The same kind cluster, a Runner by hand.** With only `egress.cidrs`, the Runner is `Ready` and its NetworkPolicy allows the CIDR. Adding an `fqdns` entry makes it `CiliumRequired`, and a Persistent Runner's StatefulSet scales to 0.
- **gVisor on `make minikube` doesn't start containers.** CRI-O asks runsc to join a UTS namespace it doesn't support, which `--uts-namespace-policy=ignore` gets past. After that the pod's sandbox starts, but the container's image is empty inside it (`error finding executable`). CRI-O mounts the container's root filesystem for `create` and then unmounts it; runc already holds the mount, but runsc's gofer opens the bare directory. gVisor supports containerd, so run the gVisor pass on a containerd cluster.

## Rollout

1. **Job pod labels and the forge's ingress policy.** `hyperspike.io/role: runner` and the Forge's instance labels on every Kubernetes-backend Runner's job pods, and the forge's ingress policy narrowed to its own runners and Woodpeckers, from their namespaces. Done in #859.
2. **The `agent` API.** The RuntimeClass and deadline, with no egress yet: pod template, conditions and docs.
3. **NetworkPolicy egress.** Forge, DNS, gateway, CIDRs and runner cache, plus ordering.
4. **CiliumNetworkPolicy.** Detection, FQDNs and DNS rules.
5. **Docs.** `docs/resources/runners.md` (agent runners), and `docs/gitea/agents.md` (the gateway recipes for agentgateway and LiteLLM, and the full issue-to-PR walkthrough with a bot).

## Later: caller identity at the gateway

In Phase 1, the gateway sees requests from job pods with no credential, and can only identify them by source address. That is enough to keep the keys out of the sandbox, but not to attribute model calls to a bot, a repository or a run.

**Actions OIDC** fixes this without new credentials. Forgejo v15 and later (with forgejo-runner ≥ 12.5) give each job a JWT signed by the forge, with repository and workflow claims. Gitea gets the same in 29.0 ([go-gitea/gitea#39052](https://github.com/go-gitea/gitea/pull/39052)). A job then sends that token to the gateway, and agentgateway validates it against the forge's JWKS, so its access logs name the repository and run.

### Result: gateway spike

Done on 26 Dec 2026 on kind with Cilium 1.20.5, Forgejo 17.0.5, a Persistent gitea-runner 6.1.0 with the Kubernetes backend, and agentgateway 1.8.1 as in [the recipe](../gitea/agents.md#agentgateway), in front of a stub Anthropic API (`hack/spikes/agentgateway.sh`). The runner got the `config.yaml` that `runnerConfigYAML` writes and the job pods got the CiliumNetworkPolicy that `agentCiliumPolicy` renders. The job image is Alpine with bash, curl and jq.

- **No key in the job.** The job pod had no key-like variable, and its call to `MODEL_GATEWAY_URL` with no credential got 200. The stub saw the gateway's key in `x-api-key` and no `Authorization`, and a client's own `x-api-key` was replaced by the gateway's.
- **The pod template merges.** Job pods carried the operator's labels, `automountServiceAccountToken: false`, `enableServiceLinks: false` and `MODEL_GATEWAY_URL`, which steps see. gitea-runner replaces `activeDeadlineSeconds` with what is left of the runner's job timeout (1739 s against the template's 1800). Since the operator sets that timeout a minute under the deadline, the pod still stops before `maxDurationMinutes`.
- **Egress.** The job reached the forge's pods and the gateway, and nothing else: not the stub behind the gateway, not the gateway's other ports, not the Kubernetes API, not `example.com` or `1.1.1.1`, and `example.com` didn't resolve.
- **musl and the search list (the open question below).** On musl, the job couldn't resolve the forge's `ROOT_URL` host, `git.forge.svc.cluster.local`. The pod's search list ends with the node's own domain (`local` on kind). That candidate, `git.forge.svc.cluster.local.local`, matches no DNS rule, so Cilium answers `REFUSED`, and musl gives up instead of trying the absolute name. glibc (Debian) carries on and resolves it. So do musl names that are found before the search list reaches the node's domain, such as `agentgateway.ai.svc`, and names with a trailing dot. Every host name with fewer dots than `ndots:5` goes through the search list, so on a cluster whose nodes have a search domain (as EKS and GKE nodes usually do), Alpine-based agent images can't resolve the forge's ingress host or any `fqdns` entry. With Cilium's `dnsProxy.dnsRejectResponseCode: nameError`, refused names get `NXDOMAIN`, musl continues and resolves them, and blocked names stay blocked (`DNS_REJECT=nameError`). That is a cluster-wide setting, so the operator can't rely on it. The fix is in the controller: give agent job pods `dnsPolicy: None` with a `dnsConfig` holding cluster DNS and only the cluster's search domains, so no candidate falls outside the DNS rules. Built for #964: the operator reads cluster DNS's address from its own pod's resolv.conf.
- **Actions OIDC through gitea-runner.** gitea-runner doesn't give jobs Forgejo's request variables. It sets `ACTIONS_ID_TOKEN_REQUEST_URL` and `_TOKEN` from the task context keys `actions_id_token_request_url` and `_token` (`internal/app/run/runner.go`), which are Gitea's names. Forgejo sends them as `forgejo_actions_id_token_request_url` and `_token` (`services/actions/task.go`). A job can still get a token. On Forgejo the request token is the job's runtime token, which gitea-runner passes as `ACTIONS_RUNTIME_TOKEN`, and the URL is `<server_url>/api/actions/_apis/pipelines/workflows/<run_id>/idtoken`. Two caveats:
  - Forgejo turns ID tokens on with `enable-openid-connect: true` on the job or workflow. `permissions: id-token: write` doesn't do it.
  - The runtime token reaches gitea-runner as `gitea_runtime_token`, which Forgejo marks for removal after Forgejo 19. gitea-runner would then fall back to the job's automatic token, which can't mint ID tokens.

  The fix belongs in gitea-runner: read Forgejo's keys too. The operator can't set the variables, since they change with every run.
- **The ID token.** Its issuer is `ROOT_URL` plus `api/actions`, and its JWKS is at `api/actions/.well-known/keys` (RS256). It lasts an hour (`[actions] ID_TOKEN_EXPIRATION_TIME`), so longer agent jobs must fetch another one. The default audience is `ROOT_URL` plus the owner; `?audience=` sets another. Its claims include `repository`, `repository_owner`, `run_id`, `run_attempt`, `workflow`, `workflow_ref`, `ref`, `event_name` and `actor`. The default `sub` is `repo:<owner>-<owner id>/<repo>-<repo id>:ref:<ref>`.
- **agentgateway validates it and logs the claims.** `llm.policies.jwtAuth`, with Forgejo's issuer, the audience, and `jwks.url` on the in-cluster Service, accepted the job's token (200) and refused a forged one or one with the default audience (401, logged with the reason). In `strict` mode it also refused requests without a token. It removes the token before calling the provider. Every access log line carries `jwt.sub` and `agentgateway.user`, and `frontendPolicies.accessLog.add` adds the other claims: `forge.repository="acme/app" forge.run_id="2" forge.workflow_ref="acme/app/.forgejo/workflows/oidc.yml@refs/heads/main"`. The issuer is only a string to match, so `jwks.url` can name the forge's Service when `ROOT_URL` is an ingress host the gateway can't reach.

So caller identity works on Forgejo today with no operator change, if the workflow fetches the token itself and sends it as the gateway credential (`ANTHROPIC_AUTH_TOKEN` for Claude Code). The pieces that would make it ordinary are the gitea-runner fix, and a documented workflow snippet once [`ForgeAgent`](software-factory-agent.md) writes the workflow.


## Later: routing for self-hosted models

These are the Phase 3 items from the [report](../reports/Code%20factories%20for%20forge%20operator.md#kv-cache-aware-routing-makes-self-hosted-models-pay-for-agents). They build on the caller identity above:

- **Affinity keys.** A session key per job (`x-session-id`), and a repository-and-commit key (`x-forge-repo: owner/name@sha`). The gateway derives them from the job's OIDC claims, so agents can't spoof them. llm-d's `session-affinity-filter` reads the first, and `additionalSessionHeaders` the second.
- **`modelGatewayRef` to a `Gateway` or `HTTPRoute`.** The operator writes agentgateway routes only when it detects agentgateway's CRDs. They are `v1alpha1`, so there is no hard dependency.
- **Cache metrics.** Prefix-cache hit rate per repository and bot, read from the gateway's or llm-d's metrics, to show which agents and repositories cache poorly.

llm-d, vLLM and `InferencePool`s remain the user's to run.

## Open questions

- **Escaping through another runner (settled by the Phase 0 spike, [#857](https://github.com/hyperspike/forge-operator/issues/857)).** This design limits the job pod, not what the bot can make other runners do by pushing a workflow. The spike showed that on both forges, so an agent runner alone must never be described as containing an agent that has write access. [`ForgeAgent`](software-factory-agent.md#security-keeping-the-agent-in-its-sandbox) closes it with a home repository and a fork.
- **Cilium DNS rules and search paths (answered by the gateway spike).** glibc carries on past a `REFUSED` search domain, but musl doesn't, so on Alpine images a host name whose search list reaches the node's own domain fails to resolve. See [the result](#result-gateway-spike) for the cause and the fix: agent job pods get a `dnsConfig` with only the cluster's search domains.
- **The forge's URL without Cilium (settled by the Phase 0 spike, [#857](https://github.com/hyperspike/forge-operator/issues/857)).** Plain NetworkPolicy supports a Forge with an ingress when the host resolves to a VIP-mode LoadBalancer IP, or to the node a job runs on. Elsewhere, the Ingress's IPs are added as `ipBlock`s, and host-name-only load balancers report `CiliumRequired`. See [the result](#result-the-ingress-rule-works-where-the-node-rewrites-the-address).
- **Services in other namespaces when watching a set of namespaces.** Should a gateway outside the watched namespaces be allowed? The simplest rule is no.
- **A Runner on a forge the operator doesn't deploy** (`remote`, or `instance.connection`). There are no forge pods to select. The forge's URL becomes an FQDN rule, so this works only on Cilium.
