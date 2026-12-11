# Design: `AgentRun` on agent-sandbox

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
  sandboxTemplateRef: {name: agent-gvisor}     # agents.x-k8s.io
  image: ghcr.io/acme/agent-tools:1.4          # user-supplied harness
  modelGateway: {service: {name: agentgateway, namespace: ai}, port: 8080}
  timeoutMinutes: 60
status:
  conditions: [{type: Ready}, {type: Succeeded}]
  pullRequest: https://git.example.com/platform/api/pulls/88
```

## Design outline

- **Sandbox.** The controller creates a `SandboxClaim` against an admin-owned `SandboxTemplate`, with `shutdownPolicy: Delete` and a TTL. kubernetes-sigs/agent-sandbox is `v1beta1` and released weekly, so the version is pinned and detected at runtime.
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
