# Design: a managed MCP server per forge

Status: blocked on a Phase 0 spike · Phase 2 of the [software factory plan](software-factory.md)

## Summary

`Forge.spec.mcp` deploys an MCP server next to the forge. Agents then reach issues, PRs and repositories through scoped tools instead of raw API calls. The server runs in stateless HTTP mode and holds no credentials of its own: each agent sends its bot token on every request, so one server serves every bot, and the forge enforces each token's scopes and repository limits.

```yaml
apiVersion: hyperspike.io/v1
kind: Forge
spec:
  mcp:
    enabled: true
    readOnly: false
    clientsFrom:
    - namespaceSelector: {matchLabels: {agents: "true"}}
```

## Background

- **gitea-mcp** v1.13.0, the official server, exposes 48 scope-tagged tools over stdio or stateless HTTP. It accepts a PAT, a per-request bearer token or OAuth 2.1 ([gitea-mcp](https://gitea.com/gitea/gitea-mcp)).
- **forgejo-mcp** is a community server that publishes signed OCI images ([README](https://cdn.jsdelivr.net/gh/goern/forgejo-mcp@main/README.md)).
- **Unverified:** whether gitea-mcp works against Forgejo's API, which is mostly compatible, and whether either image is published for linux/arm64. This repo requires arm64 for every default image the operator deploys.
- ToolHive cut its `MCPServer` CRD from about 9,500 lines to 651 by dropping an embedded PodTemplateSpec ([toolhive#2015](https://github.com/stacklok/toolhive/pull/2015)).

## Phase 0 spike

Run gitea-mcp against Forgejo v17, tool by tool, with a repo-limited bot token, and record which tools fail. Then check both images' platforms. The spike decides between:

- **A. gitea-mcp on both forges**, if Forgejo passes. This is the simplest: one image and one set of flags.
- **B. gitea-mcp on Gitea, forgejo-mcp on Forgejo**, chosen by `isForgejo`, with each image's flags mapped. The cost is two sets of e2e tests.
- **C. Gitea only**, with Forgejo reporting `MCPUnsupported`, if neither works well enough on Forgejo.

If neither image publishes arm64, the operator can't make it a default image. The field would then need `image` to be set explicitly.

## Design outline

- **Spec:** `enabled`, `image` (default chosen by the spike), `replicas`, `resources`, `readOnly`, and `clientsFrom` (NetworkPolicy peers, like `networkPolicy.clientsFrom`). There is no PodTemplateSpec.
- **Objects:** a Deployment, a Service, a NetworkPolicy, and, with `spec.tls`, a cert-manager Certificate, as the forge's own Service has. They are owned by the Forge and named `<forge>-mcp`.
- **No stored token.** The server is started with no PAT. Requests without a bearer token fail. Agents send their bot's token, from the same Actions secret their workflow already uses (see [bot users](software-factory-bot-users.md)).
- **Network.**
  - Ingress allows `clientsFrom`, plus job pods of agent Runners (`hyperspike.io/runner-job: "true"`) on this forge.
  - The MCP pods' egress goes only to the forge's pods.
  - The forge's ingress policy admits the MCP pods.
  - [Agent runners](software-factory-agent-runners.md) on this forge allow egress to the MCP Service automatically, like the forge itself.
  - Job pods get `FORGE_MCP_URL`.
- **Behind a gateway (optional, docs only).** The docs show agentgateway fronting the MCP Service, so that agents reach forge tools and third-party tools through one JWT and RBAC policy point. The operator doesn't configure agentgateway.
- **OAuth 2.1 mode** is deferred. It needs an OAuth app per client, which `OAuthApp` could provide, but no one has asked for it.
- **Config hash:** a change to `mcp` rolls the MCP Deployment, not the forge.

## Open questions

- Is stateless HTTP mode's per-request token compatible with how agent CLIs configure MCP servers? Most send a static header from their config, and the workflow templates can write it from the Actions secret.
- Should `readOnly: true` be the default? A write-capable server adds nothing a write-scoped token doesn't already allow, but read-only is the safer default for a new field.
