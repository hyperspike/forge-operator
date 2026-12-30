# SPIFFE on Hagane: identities in place of token Secrets, and agents' sandboxes

Status: decided 2026-12-30 (Dan); S0–S5 built 2026-12-30, S6 (the trial) not yet. Stacked on the Hagane PR (`feat/hagane`). Where the build differs from the first draft, the text says what was built; [As built](#as-built) lists the changes.

Roadmap row 3 of Hagane still lists two items: agents' sandboxes, and SPIFFE in place of the bot token's Secret. Half of the first is built. R5 moved the agent sandbox to `HaganeRunnerScaleSet.spec.agent`: a RuntimeClass, a deadline, no Kubernetes token, and an egress policy. Nothing in the sandbox has an identity yet, though. Agents reach model providers with a key held as an Actions secret (Hagane 00600's `agent_secrets`) or by going through agentgateway.

This design gives identities to the operator, the scale sets, bot Users and agents' sandboxes, so that SPIFFE takes the place of the Secrets the Hagane path keeps today. It works with SPIRE in two ways:

- **`spireControllerManager`**: SPIRE runs in the cluster with [spire-controller-manager](https://github.com/spiffe/spire-controller-manager). The operator writes the `ClusterSPIFFEID`s for the workloads it runs.
- **`external`**: any SPIFFE issuer (SPIRE run elsewhere, a commercial implementation, a SPIRE the operator mustn't touch). The operator writes no registrations. It is told the SPIFFE IDs and checks that the workloads get them.

In both modes the operator doesn't install SPIRE.

## What holds a secret today

| Secret | Holder | Lifetime | With SPIFFE |
|---|---|---|---|
| `<hagane>-operator-token` | the operator (enterprise bot `forge-operator`) | 30 days, re-minted at 20 by the `operator-token` Job | Bootstrap only. Deleted once the operator's SVID authenticates (§3). |
| `HaganeRunnerScaleSet.spec.credentialsSecretRef` | the operator (a bot with `org:runners`), with a rotation CronJob | 30 days, rotated daily | Optional. A SPIFFE ID per scale set takes its place, and the CronJob goes (§4). |
| `<user>-<token>` for a bot `User` | the user's workloads | ≤ 30 days, rotated | Optional. `spec.spiffe` binds the bot to the workload's ID (§5). |
| `<pod>-token` (a runner's JIT token) | forgejo-runner in one pod | until the pod's one job | Kept. It lives as long as the pod, is owned by it, and forgejo-runner has no other way to register. |
| The model key in an agent's job (`agent_secrets`) | the agent's process | until rotated by hand | Optional. The sandbox's SVID reaches the provider through workload identity federation (§6). |
| `<hagane>-scim`, `<hagane>-gitdb-*`, database passwords | Hagane, gitdb, CNPG | | Unchanged. Out of scope. |

## 1. The Hagane resource: `spec.spiffe`

```yaml
apiVersion: hyperspike.io/v1
kind: Hagane
spec:
  spiffe:
    trustDomain: prod.example.com
    # One of the two:
    spireControllerManager:
      className: spire-system-spire     # its ClusterSPIFFEIDs' spec.className; empty for classless
    external: {}
    bundle:                             # how Hagane gets the domain's JWT keys; one of
      endpoint: https://spire-spiffe-oidc-discovery-provider.spire-server.svc/keys
      # configMapRef: {name: spire-bundle, namespace: spire-server}   # key: its only key, unless named
    workloadAPI:                        # how pods the operator makes reach the agent; one of
      csiDriver: csi.spiffe.io          # default
      # hostPath: /run/spire/agent-sockets
      socketName: spire-agent.sock
```

It is CEL-validated. Exactly one of `spireControllerManager` or `external` is set, exactly one bundle source is given, and `trustDomain` must match the trust domain pattern Hagane accepts.

The reconciler, after `OperatorTokenReady` and before the resources:

1. **Trusts the domain** in the enterprise (`createTrustDomain`, then `updateTrustDomain` when the source changes).
   - **`bundle.endpoint`**: Hagane fetches the bundle itself and refreshes it as `spiffe_refresh_hint` says, or at once on an unknown `kid`. SPIRE's OIDC discovery provider serves `/keys`, a JWK set whose keys say `use: sig`, which `spiffe.ParseBundle` already takes. SPIRE's own bundle endpoint uses the `https_spiffe` profile by default, which Hagane doesn't speak, so that endpoint is documented as unsupported. An in-cluster endpoint is a private address. Hagane gets **`HAGANE_SPIFFE_PRIVATE_HOSTS`** (new, Hagane side, §7) set to that one host, rather than `HAGANE_SPIFFE_ALLOW_PRIVATE=1`, which would open every private address to every enterprise owner. A private CA is the Hagane's `spec.trustCA`, which its server already trusts.
   - **`bundle.configMapRef`**: SPIRE Server's `k8s_configmap` BundlePublisher with `format = "jwks"` writes the keys to a ConfigMap on every change. The operator watches it and uploads each version with `updateTrustDomain`. Nothing then has to be reachable over the network. The cost is that Hagane can't refetch on an unknown `kid`. A key SPIRE has prepared is in the bundle long before it signs, so only a forced rotation would see a gap, and the gap is as long as the watch takes.
2. **Reports `SPIFFEReady`**, with reasons `TrustDomainRefused` (Hagane's message), `BundleUnreachable` (the trust domain's `refresh_error`), `ControllerManagerMissing` (`ClusterSPIFFEID` isn't served) and `WorkloadAPIMissing` (the CSI driver isn't registered).
3. **Puts `HAGANE_SPIFFE_AUDIENCE`** at its default, the base URL. Workloads ask for that audience; `status.spiffe.audience` reports it.

Removing `spec.spiffe` stops trusting the domain (`deleteTrustDomain`), which revokes every SVID credential at once (README, SPIFFE). Before that the operator falls back to tokens: it mints the operator token again (§3), and a scale set on `spiffe` is set to `Ready=False/HaganeNotSPIFFE`.

### SPIFFE IDs

The operator names every ID it registers under one path, so they can't collide with IDs people use:

| Workload | SPIFFE ID |
|---|---|
| the operator (for one Hagane) | `spiffe://<td>/forge-operator/hagane/<ns>/<hagane>` |
| a scale set's scaler (on the operator's pod) | `spiffe://<td>/forge-operator/scaleset/<ns>/<name>` |
| a bot `User`'s workload | from `User.spec.spiffe` (§5); by default `spiffe://<td>/ns/<ns>/sa/<sa>`, spire-controller-manager's own default |
| an agent scale set's sandbox | `spiffe://<td>/forge-operator/sandbox/<ns>/<name>` |

In `external` mode these are the IDs the operator expects, and the docs give `spire-server entry create` lines for each. Each field that carries an ID (`spec.spiffe.operatorID`, a scale set's `spiffe.id`, a sandbox's `identity.id`) can override it.

## 2. Getting SVIDs in the operator

The operator's Deployment gains an optional Workload API mount (kustomize overlay `config/spiffe`, Helm value `spiffe.enabled`), a `csi.spiffe.io` volume, and `SPIFFE_ENDPOINT_SOCKET`. With it, the operator holds a `workloadapi.JWTSource` (go-spiffe v2) for the life of the process. Without it, no Hagane can use `spec.spiffe`, and `SPIFFEReady` is `False/OperatorHasNoWorkloadAPI`.

A pod gets every SVID whose entry matches it, so one operator pod holds the operator's ID for each Hagane and one ID per scale set. The client asks for one by ID (`jwtsvid.Params{Audience, Subject}`). `internal/hagane.Client` takes a token source in place of a fixed token. It asks for an SVID with the Hagane's audience, at most every 5 minutes or when the one it holds has under a minute left. SPIRE's default JWT-SVID lifetime is 5 minutes. Hagane needs under an hour.

In `spireControllerManager` mode the operator writes a `ClusterSPIFFEID` per ID it needs:

```yaml
apiVersion: spire.spiffe.io/v1alpha1
kind: ClusterSPIFFEID
metadata:
  name: forge-operator-hagane-hg-<hash>        # cluster-scoped, so the namespace is in the hash
  labels: {hyperspike.io/hagane: hg, hyperspike.io/hagane-namespace: forge}
spec:
  className: spire-system-spire
  spiffeIDTemplate: spiffe://prod.example.com/forge-operator/hagane/forge/hg
  namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: <operator's namespace>}}
  podSelector: {matchLabels: {control-plane: controller-manager, app.kubernetes.io/name: forge-operator}}
  workloadSelectorTemplates: ["k8s:sa:{{ .PodSpec.ServiceAccountName }}"]   # forge-operator-controller-manager
  jwtTtl: 5m
```

A `ClusterSPIFFEID` is cluster-scoped, so the operator can't set an owner reference on it. A finalizer on the Hagane and on each scale set deletes them. The RBAC is `spire.spiffe.io/clusterspiffeids` (create, delete, get, list, watch, update) and nothing else of SPIRE's. The pod selector names the operator's own Deployment, and the workload selector names its ServiceAccount, so a pod in the operator's namespace with the same labels doesn't get the ID.

## 3. The operator's own credential

1. On a new install, the `operator-token` Job mints the bootstrap token as now. The operator needs it to trust the domain and to bind its bot.
2. With `SPIFFEReady`, the operator binds the enterprise bot `forge-operator` to its ID (`updateEnterpriseBot`, `spiffe_id`). It then makes one call with an SVID (`getEnterpriseBot`) and checks it acted as that bot.
3. If that worked, it revokes the bootstrap token, deletes `<hagane>-operator-token`, and records `status.operatorCredential: SPIFFE`. From then on every call (Users, Orgs, Repos, audit settings) authenticates with an SVID.
4. Recovery stays possible. If SVIDs stop working (the trust domain is broken, SPIRE is down, the binding was removed by hand), the operator runs the `operator-token` Job again. The Job reaches the database, not the API. It reports `OperatorTokenReady=True/FellBackToToken` and goes back to step 2 when `SPIFFEReady` returns.

The bootstrap token therefore lives for minutes rather than 30 days, and while SPIRE is healthy no long-lived credential to the enterprise's owner bot exists in the cluster.

## 4. Scale sets

```yaml
kind: HaganeRunnerScaleSet
spec:
  url: https://hg.forge.svc:8443
  haganeRef: {name: hg}                 # new, optional: a Hagane this operator runs
  spiffe: {}                            # in place of credentialsSecretRef
  # spiffe: {id: spiffe://prod.example.com/ci/scaler-a}   # external mode, or an override
```

CEL requires exactly one of `credentialsSecretRef` or `spiffe`. `spiffe` needs `haganeRef` (for the trust domain and mode) or, without one, `spiffe.id` and `spiffe.trustDomain`, for a Hagane the operator doesn't run.

With `spiffe`:

- The operator makes the scaler bot itself. It is an org bot named `scaler-<namespace>-<name>`, an owner of the org, bound to the scale set's ID, whose SVIDs Hagane narrows to `org:runners` (`repo:runners` with `repository`) through the bot's `spiffe_scopes` (§7.6). The operator makes it with its own credential, so `spiffe` needs a `haganeRef`. With `external` and no `haganeRef`, the bot and its binding are the user's to make, and the operator only uses the ID.
- It writes the scale set's `ClusterSPIFFEID` on its own pod (§2) in controller-manager mode.
- There is no Secret, rotation or CronJob. The rotation's lease, the 30-day tokens and `hagane_rotation_job.go` aren't used for this scale set. `status.credential` says `SPIFFE`.
- **The ID is the scale set's own.** A scale set could otherwise have the operator call Hagane as another workload. An ID under `/forge-operator/` must be under `/forge-operator/scaleset/<namespace>/`. No Hagane's operator ID is taken. When the operator registers the ID, only that prefix is registered, so `spiffe.id` stays empty. The operator binds no bot to an ID its own Workload API doesn't give it, and on deletion it uses only the ID it has already authenticated with.
- Runner pods don't change. They still get their JIT token, never the scaler's identity.

Why one ID per scale set and not the operator's own bot: Hagane binds one bot per SPIFFE ID. The operator's bot is an enterprise owner, and a scale set needs only `org:runners` in one org. Keeping them apart keeps a scale set from reaching more than its own org's runners.

## 5. Bot Users

```yaml
kind: User
spec:
  instance: {kind: Hagane, name: hg}
  bot: true
  spiffe:
    serviceAccount: {name: triage-bot}          # in the User's namespace; the operator registers it
    # id: spiffe://prod.example.com/ci/triage  # or: an external issuer's ID; nothing registered
    scopes: [issues:write]                       # optional: what its SVIDs may do
  tokens: []                                                # may now be empty
```

- The bot is bound to the ID (`spiffe_id` on `createEnterpriseBot` / `updateEnterpriseBot`). A conflict (`spiffe_id_taken`) is `Ready=False/SPIFFEIDTaken`.
- In controller-manager mode, `serviceAccount` makes a `ClusterSPIFFEID` for that ServiceAccount, in the User's namespace, with the ID `spiffe://<td>/ns/<ns>/sa/<sa>`. The bot is bound first, and the ID is registered only once the binding has worked. Hagane binds one bot per ID, so the pods never get an ID another bot holds. `serviceAccount` and `id` are exclusive. Pods mount the Workload API themselves (the `csi.spiffe.io` volume).
- `scopes` narrow its SVIDs as a token's scopes narrow it (§7.6).
- The ID must be the bot's alone. The operator refuses an ID under `/forge-operator/` (its own and its sandboxes', §6).
- `tokens` stays, for clients that can't fetch an SVID. Both may be set while moving over.
- Pods send the SVID as their bearer token. For git over HTTPS they send it as the password, which needs Hagane's git proxy change (§7).

## 6. Agents' sandboxes

```yaml
kind: HaganeRunnerScaleSet
spec:
  class: Agent
  dockerInDocker: false
  agent:
    runtimeClassName: gvisor
    maxDurationMinutes: 60
    egress: {modelGateway: {name: agentgateway, namespace: ai, port: 8080}}
    identity:                             # new
      id: ""                              # default spiffe://<td>/forge-operator/sandbox/<ns>/<name>
      tokenFiles:                         # optional: a sidecar keeps these fresh
      - audience: https://api.anthropic.com
        path: /var/run/secrets/anthropic.com/token
        env: ANTHROPIC_IDENTITY_TOKEN_FILE
```

- **The identity.** In controller-manager mode the operator writes a `ClusterSPIFFEID` for the scale set's pods. Its pod selector is the scale set's label and its workload selector is the pod's ServiceAccount. All of a scale set's pods share the identity, as they share its policy. The runner container gets the Workload API read-only (CSI) and `SPIFFE_ENDPOINT_SOCKET`. The sandbox's `automountServiceAccountToken: false` stays, because the CSI driver attests the pod through the kubelet, not with its token. No egress rule is added: the socket is on the node.
- **Token files.** For a provider that wants a file (the Anthropic SDK's `ANTHROPIC_IDENTITY_TOKEN_FILE`, [WIF with SPIFFE](https://platform.claude.com/docs/en/manage-claude/wif-providers/spiffe)), a native sidecar writes each audience's JWT-SVID to a memory-backed `emptyDir`. It runs the operator's own image (`/manager spiffe-token-files --file <audience>=<path>`), rewrites each file atomically halfway through its life, and its startup probe holds the job back until every file is written. Paths are under `/var/run/secrets/`, and the sidecar and sets the env on the runner. The job's process, and so the agent, reads it there. The federation rule's other values (`ANTHROPIC_FEDERATION_RULE_ID` and the rest) aren't secrets and come through `template`'s env or Actions variables.
- **agentgateway.** No change is needed now. The gateway still checks the job's Actions OIDC token for `hagane_models`. A gateway that wants the sandbox's SVID as well can check it against the same trust domain. The docs show the CEL rule.
- **What this replaces.** A model key granted through `agent_secrets` can go. The agent's credential to the provider is then a 5-minute SVID that is useless outside its audience, and the provider's federation rule pins it to this scale set's ID.

**The risk: an agent can ask for any audience.** Code in the sandbox can fetch an SVID for Hagane's audience as easily as for Anthropic's. That is harmless only while no bot is bound to the sandbox's ID. Three guards:

1. The operator never binds a bot to an ID under `/forge-operator/sandbox/`, and refuses a `User.spec.spiffe` there.
2. Hagane refuses to bind a bot to an ID that a trust domain marks as not bindable. A trust domain gains `unbindable_prefixes` (new, Hagane side, §7), which the operator sets to `spiffe://<td>/forge-operator/sandbox/`. A binding made by hand through the API or SPA is then refused as well.
3. An SVID whose subject has no bot is already refused (README, SPIFFE), so an unbound sandbox SVID gets nothing from Hagane.

The pod's Hagane credentials remain what Hagane gives the job: the Actions job token and `HAGANE_AGENT_TOKEN`. SPIFFE in the sandbox is for what lies outside Hagane.

## 7. Hagane-side changes

These are on Hagane's branch `spiffe-operator`, migration 00860 (built as S0):

1. **git over HTTPS with an SVID.** Until now `gitproxy` passed any JWT to gitdb untouched (`spiffe.LooksLikeJWT`), so a bot's SVID couldn't clone. The proxy now authenticates it first and exchanges an SVID as it does an API token. A JWT that isn't an SVID (a git token Hagane issued) still goes to gitdb.
2. **`HAGANE_SPIFFE_PRIVATE_HOSTS`.** A comma-separated list of host names whose bundle endpoints may be private, so an in-cluster discovery provider works without `HAGANE_SPIFFE_ALLOW_PRIVATE=1`. The check is on the URL's name (`egress.ClientAllowingHosts`). Any other name, even one that resolves to the same address, stays public-only.
3. **`unbindable_prefixes` on trust domains,** enforced by a trigger on every binding (org bots, enterprise bots, or SQL). Making a prefix unbindable while a bot is bound under it gets a 409, and SVIDs already accepted under a new prefix are revoked.
4. **`x-passkey-service: allow`** on `createTrustDomain` and `updateTrustDomain` (approved). `updateEnterpriseBot` isn't passkey-gated, so it needed nothing.
5. **Found while building, and fixed:**
   - **An enterprise's SVIDs are verified only with its own bundle.** Before, a JWT-SVID verified against the bundle of any enterprise that trusted a domain of the same name, and then logged in as the bot bound to its subject, in whichever enterprise. An owner of one enterprise could upload keys for `acme.example` and act as another enterprise's bots. They could also refuse that enterprise's SVIDs by reusing its `kid`. `TestSPIFFEOtherEnterprise` reproduces both.
   - **A key rotation no longer revokes every SVID.** A bundle change revoked every SVID credential of the domain. SPIRE adds a JWT key at every rotation while its agent keeps serving SVIDs that the older key signed. A workload's next request then failed until its SVID was re-fetched. Credentials now keep their `kid`, and a change revokes only those whose key was removed or replaced.
6. **`spiffe_scopes` on bots** (`createBot`, `updateBot`, and the enterprise's). An SVID held everything its bot's roles give, since it carries no scopes. A scaler bot is an org owner that needs only `org:runners`. A bot's SVIDs now hold only the permissions its `spiffe_scopes` give (`spiffe_permissions` in the answer), within the caller's own, as a minted token does. A change revokes the SVIDs it has used.

## Phases

| Phase | Where | What |
|---|---|---|
| **S0** | Hagane | §7: git proxy, private hosts, unbindable prefixes, passkey-service. |
| **S1** | forge-operator | `spec.spiffe` (both modes and both bundle sources), `SPIFFEReady`, the operator's Workload API mount, the SVID token source in `internal/hagane`. |
| **S2** | forge-operator | The operator's credential on SVIDs (§3), with the token fallback. |
| **S3** | forge-operator | Scale sets with `spiffe` and `haganeRef` (§4). |
| **S4** | forge-operator | Bot Users' `spec.spiffe` (§5). |
| **S5** | forge-operator | The sandbox's identity and token files (§6). |
| **S6** | both | A trial on minikube profile `hagane` with SPIRE's Helm chart (spire-server, spire-agent, the CSI driver, spire-controller-manager, the OIDC discovery provider), and one external-mode run against a SPIRE outside the cluster, as in the Forgejo spike (`hack/spikes/spire-workload-identity.sh`). |

Built: Hagane `spiffe-operator` eecb205a and cc709acd. forge-operator `feat/hagane-spiffe`: d241b739 (S1, S2), a1b1046f (S3, S4), 41ce31f9 (the ID guards), 3ed7d19c (S5).

Tests: Hagane runs its real server, with SVIDs signed by test keys (`internal/server/spiffe_test.go`, `internal/authz/svid_git_test.go`). forge-operator runs envtest with a trimmed `ClusterSPIFFEID` CRD (`testdata/crds`). The fake Hagane takes `svid:<id>|<audience>` as an SVID, from a fake Workload API source.

## As built

- **Bundle CA:** the Hagane's `spec.trustCA`, not a `caSecretRef` of its own.
- **ConfigMap key:** its only key when it has one, so `key` is optional.
- **Scaler bot:** `scaler-<namespace>-<name>`, not `scaler-<name>`, which two namespaces could share. It is an org owner whose SVIDs are narrowed by Hagane's new `spiffe_scopes` (§7.6), the same way scaler tokens were scoped `org:runners` before.
- **ID guards (§4, §5, §6):** a scale set, a User or a sandbox can't name another workload's ID, and the operator registers only IDs under the namespace's own prefix.
- **Bot User `serviceAccount`:** it is in the User's namespace, and it can't be combined with `id`.
- **Token files:** written by the operator's own image instead of spiffe-helper. spiffe-helper's README doesn't say whether X.509 fetching can be turned off, when JWT files are renewed, or which image is published. The operator already links go-spiffe and already runs as the rotation CronJob.
- **`agent.identity`** is refused on a Gitea `Runner`.

## S6: the trial (minikube, 2026-12-30)

On minikube profile `hagane`, with SPIRE 1.16.1 from the `spiffe/spire` chart 0.31.2 (server, agent, CSI driver, controller manager with class `spire`, OIDC discovery provider with a cert-manager certificate), Hagane main (0.3.2, then 0.3.3 with 00861), and the operator built from this branch:

- **S2:** the operator moved onto its SVID, revoked its token and deleted the Secret. Hagane went from 0.3.2 to 0.3.3 online with the operator on its SVID throughout.
- **S3:** a scale set with `spiffe: {}` got its bot `scaler-git-linux` (`{org.runners.write}`), its ClusterSPIFFEID, and its registration. Deleting it removed both.
- **S4:** a bot User with `serviceAccount` was bound to `spiffe://hagane.test/ns/agents/sa/triage`. A pod under that ServiceAccount called Hagane as the bot with its SVID alone.
- **S5:** an Agent scale set's pod ran the sidecar. The runner read `ANTHROPIC_IDENTITY_TOKEN_FILE` from a read-only directory, with no ServiceAccount token. The SVID's subject was `.../forge-operator/sandbox/git/agents` and its audience `https://api.anthropic.com` only, with a 5-minute life. The same subject for Hagane's audience got 401, and binding a bot under the sandbox prefix was refused by the database.

Found and fixed:

1. **No SVID for the operator.** Its ClusterSPIFFEID selected `app.kubernetes.io/name`, which the pod template doesn't set. It now selects the pod's own labels, read at startup.
2. **A leaked token.** Deleting the token Secret woke the reconciler before the cache had the SPIFFE status. A mint Job ran, and its token stayed live and unrevoked in the Job pod's termination message. The operator now re-reads the Hagane past the cache before minting, and while on its SVID it collects any mint Job or Secret left.
3. **A scaler locked out of its own scale set.** Hagane tied a registration to one credential, and each JWT-SVID is a credential of its own. At the first renewal the scaler was "another scaler" until the lease ran out. Hagane 00861: a bot's SVIDs manage what any of them registered.
4. **429s retried in milliseconds.** The scale set controller returned Hagane's 429 as an error. It now waits as long as `Retry-After` says, with `Ready` reason `RateLimited`.

Not SPIFFE, seen on the way: the trial database had 00580, a number main later renumbered to 00621, so 0.3.2's migrations refused to run until it was dropped. Runners can't reach `https://hagane.test` from inside the cluster without a host alias. Under load, Hagane's readiness probe timed out, and runners exited on `Declare` timeouts.

## Decided (Dan, 2026-12-30)

1. **The guide recommends the discovery provider's endpoint.** The BundlePublisher ConfigMap is built too.
2. **The passkey-service policy change** in §7.4 is approved.
3. **Each scale set gets its own SPIFFE ID and its own org bot.**
4. **A scale set with `spiffe` has no token rotation.** `credentialsSecretRef` and `spiffe` are mutually exclusive.
