# MCP server

`spec.mcp` runs an [MCP](https://modelcontextprotocol.io) server next to the
forge, so AI agents can work with issues, pull requests and repositories
through tools rather than raw API calls. The server is
[gitea-mcp](https://gitea.com/gitea/gitea-mcp), which serves Gitea and
Forgejo alike.

```yaml
apiVersion: hyperspike.io/v1
kind: Forge
metadata:
  name: git
spec:
  mcp:
    enabled: true
    clientsFrom:
    - namespaceSelector:
        matchLabels:
          kubernetes.io/metadata.name: agents
```

The server answers at `http://<name>-mcp.<namespace>.svc/mcp`, here
`http://git-mcp.default.svc/mcp`. The Forge's `MCPReady` condition turns
`True` once a server pod is available, and its message gives the URL.

## Tokens

The server holds no credentials. It runs gitea-mcp in stateless HTTP mode,
which uses the bearer token of each request, so one server serves every
agent, and the forge enforces each token's scopes and
[repository limits](../resources/users.md#limiting-a-token-to-repositories).
An agent sends its [bot's](../resources/users.md#bots) token in the
`Authorization` header, for example in Claude Code's MCP config:

```json
{
  "mcpServers": {
    "forge": {
      "type": "http",
      "url": "http://git-mcp.default.svc/mcp",
      "headers": {"Authorization": "Bearer ${BOT_TOKEN}"}
    }
  }
}
```

A request without a token isn't refused: it acts as a signed-out visitor
and can read what the forge shows them. That is why the server's
NetworkPolicy decides who may send requests at all.

Tools that need `read:user`, such as `get_me` and `list_my_repos`, fail
with a token limited to repositories, because such a token can't carry
that scope. Agents name the repository instead.

## Who can reach it

The operator always creates a NetworkPolicy named `<name>-mcp`, whatever
`spec.networkPolicy` says. It admits, on the server's port:

- the peers in `spec.mcp.clientsFrom`;
- the runner and job pods of Runners that register with this forge, from
  their Runners' namespaces (any runner pod with
  `spec.networkPolicy.clientScope: Cluster`).

With neither, it admits no one. The server itself may reach only the
forge's pods and cluster DNS. With `spec.networkPolicy.enabled`, the
forge's own policy admits the server's pods to its HTTP port.

[Agent runners](../resources/runners.md#agent-runners) that register
with this forge allow their job pods to reach the server, and give them
its URL as `FORGE_MCP_URL`; enabling or disabling `spec.mcp` updates
their egress policy and rolls their runner pods. Other clients need a
peer in `clientsFrom`, and egress of their own if their namespace
denies it.

## Options

| Field | Default | |
|---|---|---|
| `enabled` | | Runs the server. Setting it `false`, or removing `mcp`, deletes the server's Deployment, Service, NetworkPolicy and CA ConfigMap. |
| `image` | `docker.gitea.com/gitea-mcp-server:1.14.0` | The gitea-mcp image, moved to `--image-registry` when that is set. |
| `replicas` | 1 | Server pods, up to 10. The server keeps no state between requests. |
| `resources` | none | The server container's requests and limits. |
| `readOnly` | `false` | Exposes only the tools that read. It limits what agents can do through the server, not what their tokens allow through the API. |
| `clientsFrom` | none | NetworkPolicy peers that may call the server. |

The server pods run under the restricted Pod Security Standard, with no
ServiceAccount token and the Forge's `imagePullSecrets`. Changing `mcp`
rolls the server, not the forge.

With `spec.tls`, the server calls the forge over HTTPS and verifies it
with the CA of the forge's in-cluster certificate, which the operator
copies into the `<name>-mcp-ca` ConfigMap. The server never sees the
forge's private key. A certificate without a CA in its Secret, as from a
public ACME issuer, is verified against the system roots instead.

## Forgejo

Everything an agent needs to go from an issue to a pull request works on
Forgejo 17. These tools fail there, because Forgejo has no API for them;
the server returns a tool error and keeps running:

| Tool | Method |
|---|---|
| `pull_request_review_write` | `reply_comment`, `resolve_thread`, `unresolve_thread` |
| `project_read`, `project_write` | all |
| `actions_run_read` | `list_workflows`, `get_workflow`, `list_jobs` |
| `actions_run_write` | `enable_workflow`, `disable_workflow`, `approve_run` |
| `package_read` | `list_versions` |

See the [design](../design/software-factory-mcp.md) for how this was
tested.
