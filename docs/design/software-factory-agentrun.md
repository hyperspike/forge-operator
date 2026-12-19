# Design: `AgentRun` on agent-sandbox or Agent Substrate

Status: deferred · Phase 4 of the [software factory plan](software-factory.md)

## Summary

`AgentRun` is the full software-factory primitive: one task, one sandbox, one PR. It is for sessions that a CI job can't hold, because they are longer, interactive, or need a warm pool. Until users need that, [agent runners](software-factory-agent-runners.md) cover the same ground with a job per pod.

```yaml
apiVersion: hyperspike.io/v1
kind: AgentRun
spec:
  repo: {name: api}
  issue: 4211
  identity: {userRef: triage-bot}
  sandbox:                                     # exactly one backend
    agentSandbox: {templateRef: {name: agent-gvisor}}   # agents.x-k8s.io
    # substrate: {atespace: agents, actorTemplate: claude-harness}  # ate.dev
  image: ghcr.io/acme/agent-tools:1.4          # user-supplied harness
  modelGateway: {service: {name: agentgateway, namespace: ai}, port: 8080}
  timeoutMinutes: 60
status:
  conditions: [{type: Ready}, {type: Succeeded}]
  pullRequest: https://git.example.com/platform/api/pulls/88
```

## Design outline

- **Backend.** `spec.sandbox` names one backend: agent-sandbox, the default, or [Agent Substrate](#optional-backend-agent-substrate). The operator depends on neither. It finds them by their CRDs and reports `SandboxBackendNotInstalled` when the named one is missing.
- **Sandbox (agent-sandbox).** The controller creates a `SandboxClaim` against an admin-owned `SandboxTemplate`, with `shutdownPolicy: Delete` and a TTL. kubernetes-sigs/agent-sandbox is `v1beta1` and released weekly, so the version is pinned and detected at runtime.
- **Egress.** The controller sets `networkPolicyManagement: Unmanaged` and writes its own policy. It uses the same builder as agent runners, so the DNS, FQDN and gateway rules stay identical, and the policy exists before the claim. agent-sandbox's default policy allows internet egress, and has a startup window ([#1045](https://github.com/kubernetes-sigs/agent-sandbox/issues/1045)).
- **Identity.** A token per run, minted from the bot `User`: repo-limited on Forgejo, and on Gitea a scoped PAT for a bot that only has access to that repository. It is injected after the claim, because pooled sandboxes share the template's ServiceAccount, and revoked when the run ends. It uses the same minting client as [bot users](software-factory-bot-users.md).
- **Model.** A gateway reference, the same as agent runners. Later, `modelGatewayRef` to a `Gateway` or `HTTPRoute`.
- **Status.** `Ready`, then `Succeeded` with the PR URL.
- **Triggers.** An [agent resource](software-factory-agent.md) turns forge events into `AgentRun`s. It replaces the report's `AgentTrigger` and `Repo.spec.agentTriggers`. Events are labels, mentions (once callers can be checked; see [agent workflows](software-factory-agent-workflows.md#security)) and schedules. Nobody else, neither kagent nor OpenHands, provides that bridge from webhook to agent to PR.
- **Harness.** The agent comes from a referenced image or a kagent `Harness`, never one owned by forge-operator.
- **New CRDs.** They go in `internal/crds/apply.go`'s `resourceNames`.

## Entry criteria

- agent-sandbox's API has stopped changing, and has a stable `v1` or a `v1beta1` held for a few releases.
- Users ask for sessions longer or more interactive than a CI job, or need warm pools to cut start-up time.
- Phase 1 has shipped, since `AgentRun` reuses its token minting and egress policy.

## Optional backend: Agent Substrate

[Agent Substrate](https://github.com/agent-substrate/substrate) (Apache-2.0, 1.0 on 5 Nov 2026) runs each agent as an *actor*. When an actor goes idle, its memory and files are snapshotted and its worker goes back to the pool. The next request restores it onto a warm worker. Workers run in gVisor or a Cloud Hypervisor microVM, set per `WorkerPool` (`sandboxClasses: gvisor | microvm`), not through a RuntimeClass. kagent 1.0, a CNCF Sandbox project, runs its agents on it.

It suits runs that spend most of their time idle, such as an agent waiting on review comments across days, because an idle actor holds no pod. agent-sandbox's `Suspended` mode ends the pod and loses memory, but Agent Substrate keeps it. It also keeps credentials out of the sandbox, which agent-sandbox only proposes ([#1045](https://github.com/kubernetes-sigs/agent-sandbox/issues/1045)). It is optional: agent-sandbox stays the default, and nothing else in the software factory needs Agent Substrate.

```yaml
spec:
  sandbox:
    substrate:
      atespace: agents              # the atespace the actor is created in
      actorTemplate: claude-harness # admin-owned ActorTemplate
```

How the outline maps onto it:

- **Sandbox.** The controller calls `CreateActor` on the `substrate.ateapi.v1.Control` gRPC API against the admin-owned `ActorTemplate`, and `DeleteActor` when the run ends or times out, which also deletes the actor's snapshot. The admin owns `WorkerPool`s and `ActorTemplate`s. The operator never creates them.
- **Harness.** The template owns the containers, and their images must be pinned by digest, so `spec.image` is rejected with this backend. Template env takes literal values only, and `CreateActor` takes no per-run input. The task (repo, issue, gateway URL) is therefore sent as a request through the Substrate Router (`ate-target-actor: <atespace>/<actor>`). The harness must accept it there. The A2A contract that kagent harnesses already speak is the likely choice.
- **Egress.** Actors are default-deny behind the `atenet-egress` gateway, with a per-actor `EgressPolicy`. A worker pod can host several actors, so a NetworkPolicy on the pod can't tell runs apart. The controller instead turns the agent-runner rules (the forge, the model gateway, the forge's MCP server when it has `spec.mcp`, the allowed FQDNs and CIDRs) into the actor's `EgressPolicy`, so both backends allow the same egress. The actor's traffic reaches the forge and the MCP server from the egress gateway's pods, which carry no runner labels, so the forge's ingress policy (with `spec.networkPolicy`) and the MCP server's policy (through `spec.mcp.clientsFrom`) must admit the gateway.
- **Identity.** The per-run token never enters the sandbox. The controller mints it as for agent-sandbox and writes it to a Secret that the `k8s.io` credential provider may read. The egress gateway then adds it to the actor's requests to the forge. It is revoked when the run ends. Later, the actor JWT (`sub=actor/<atespace>/<name>`) can replace the stored token through [workload identity](software-factory-workload-identity.md) on Forgejo. Actor JWTs stay valid until `exp` after the actor is deleted, so request the shortest TTL (300 s). Verifiers must reject `worker-for-actor/...` subjects, which are signed with the same keys.
- **Status.** Actors answer requests and have no exit status. `Succeeded` comes from the forge instead: the bot opens a PR that references the issue, or the harness answers the task request with the PR. Otherwise the run times out after `timeoutMinutes`.
- **Dependency.** A gRPC client of the ate-api-server, pinned to Agent Substrate's 1.x API. Its README promises that API won't break within 1.x.

Known limits:

- Snapshots can't be restored across nodes with mixed CPU platforms, such as GCP's E2 machines, and gVisor can't snapshot GPU (CUDA) state.
- A credential request carries the actor's SPIFFE ID but not the user it acts for ([critique](https://www.janbrennenstuhl.eu/agent-substrate-identity/)). Each run's token is bound to one bot and one repository, so this matters less for `AgentRun`. It still means the forge can't tell which human asked for the run.
- It has mostly been run on GKE.

Extra entry criteria for this backend:

- A user asks for it, or for idle runs that keep their memory.
- The `EgressPolicy` schema can express the agent-runner rules, including closing off DNS exfiltration.
- A Secret can be bound to one actor for credential injection, not to the whole atespace. If it can't, each run, or each bot, gets its own atespace.
