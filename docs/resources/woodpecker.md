# Woodpecker CI

A `Woodpecker` runs a [Woodpecker CI](https://woodpecker-ci.org) server
wired to a Gitea, and a `WoodpeckerAgent` runs agents that run its
workflows as Kubernetes pods. The operator does what is otherwise manual:
it creates the OAuth2 application users sign in through, a database on the
Gitea's Postgres cluster, and the secret agents register with.

```yaml
apiVersion: hyperspike.io/v1
kind: Woodpecker
metadata:
  name: ci
  namespace: git
spec:
  instance:
    name: git                  # or org: {name: platform} to limit it to one org
  url: https://ci.example.com  # public URL; the OAuth2 redirect is <url>/authorize
  admins: [alice]
  open: true                   # let users sign up on first sign-in
  ingress:
    className: nginx
    certificate: {}            # cert-manager Certificate, issuer from the Gitea
  # gateway:                   # or an HTTPRoute on existing Gateways; see below
  #   parentRefs:
  #   - {name: public, namespace: gateways, sectionName: https}
  #   certificate: {}
---
apiVersion: hyperspike.io/v1
kind: WoodpeckerAgent
metadata:
  name: ci-agents
  namespace: ci
spec:
  woodpecker:
    name: ci
    namespace: git
  replicas: 2
  maxWorkflows: 2
  labels:
    cluster: east
  pipelines:
    namespace: ci-pipelines    # defaults to the agent's namespace
    storageClassName: standard
    volumeSize: 5Gi
    readWriteMany: false       # for StorageClasses without ReadWriteMany
```

## Requirements

- The Gitea must be one the operator deploys, with `spec.postgres.provider:
  cnpg`, and CloudNativePG 1.30 or later, which added the `DatabaseRole`
  kind. Otherwise `Ready` is False with `DatabaseUnsupported`,
  `DatabaseRoleUnsupported` or `ExternalInstanceUnsupported`.
- `url` must be reachable by users' browsers and by Gitea, which delivers
  webhooks to it. Gitea refuses webhooks to private addresses by default
  (`[webhook] ALLOWED_HOST_LIST = external`). If `url`'s host resolves to a
  private address, as on a local cluster, allow it through
  [`spec.config`](../gitea/configuration.md):

  ```yaml
  config:
  - section: webhook
    settings:
      ALLOWED_HOST_LIST: external,ci.example.com
  ```

  Gitea 28 needs `[security] ALLOWED_HOST_LIST` with the private address
  itself, an IP or CIDR, since a host name doesn't admit one there (see
  [exposing the forge](../gitea/exposing.md)).

## What the operator creates

For a `Woodpecker` named `ci`:

| Object | Where | Holds |
|--------|-------|-------|
| OAuth2 application `woodpecker-<namespace>.ci` | the forge, owned by the operator's admin user | redirect `<url>/authorize` |
| Secret `ci-oauth` | Woodpecker's namespace | its client id and secret |
| `DatabaseRole`, `Database` and basic-auth Secret `woodpecker-<hash>` | the Gitea's namespace | role and database `woodpecker_<hash>`, dropped when deleted |
| Secret `ci-db` | Woodpecker's namespace | the connection string |
| Secret `ci-agent` | Woodpecker's namespace | the shared agent secret (`status.agentSecretName`) |
| Deployment, Service `ci` | Woodpecker's namespace | the server: `http` on 80, `grpc` on 9000 (`status.grpcAddress`) |
| Ingress `ci`, Certificate `ci-ingress-tls` | Woodpecker's namespace | with `spec.ingress` |
| HTTPRoute `ci`, Certificate and ReferenceGrant `ci-gateway-tls` | Woodpecker's namespace | with `spec.gateway` |

The server reads every credential from a mounted file (`*_FILE`
settings), never from its environment. It reaches Gitea through the
in-cluster Service, trusting the instance's CA when it has its own, and
sends browsers to Gitea's public URL to sign in. Its pods are labelled
`hyperspike.io/role: woodpecker`, `hyperspike.io/instance: <gitea>` and
`hyperspike.io/instance-namespace: <its namespace>`, which the Gitea's
[NetworkPolicies](../gitea/security.md#networkpolicies) admit to Gitea and
its database from the Woodpecker's namespace.

Upgrading to an operator that writes the `hyperspike.io/instance` labels
restarts every Woodpecker server once. With NetworkPolicies enabled, the
Gitea's policies can be rewritten before the server rolls: until it comes
back with the new labels, it can't reach Gitea or its database.

With `org`, only the org's members can sign in and only its repositories
can be activated (`WOODPECKER_ORGS`). `admins` are made Woodpecker admins
when they sign in; Woodpecker never takes admin away again. Repositories
are activated in Woodpecker's UI.

Deleting a `Woodpecker` deletes the OAuth2 application, the database and
its role. If the forge can't be reached, an `OAuthApplicationNotRemoved`
Warning event names the application to delete by hand.

## Agents

A `WoodpeckerAgent` runs a StatefulSet of stateless agents with the
Kubernetes backend: they keep no state, so they have no volume. The
operator grants the agents'
ServiceAccount a Role in the pipeline namespace to manage pods, their logs,
Services, PersistentVolumeClaims and Secrets; the operator holds the same
rights so it can grant them. A change to the agent secret or token rolls
the agents, and a change to the shared agent secret rolls the server.

A pipeline namespace other than the agents' own has to let them in, since
running pipelines there means creating pods and Secrets in it. Annotate it
with the namespaces whose agents may, comma-separated, or `*` for any:

```yaml
apiVersion: v1
kind: Namespace
metadata:
  name: ci-pipelines
  annotations:
    hyperspike.io/woodpecker-agent-namespaces: ci
```

Until it does, `Ready` is False with `PipelineNamespaceNotAllowed`, and the
operator looks again every minute. Removing the agents' namespace from
the annotation removes their Role and RoleBinding there.

An agent that registers with a `Woodpecker` in another namespace gets a
copy of the server's shared agent secret in its own, so the `Woodpecker`
has to admit the agent's namespace in `allowedAgents`: `Same` (the
default, its own namespace only), `All`, or `Selector` with a
`namespaceSelector` over namespace labels:

```yaml
apiVersion: hyperspike.io/v1
kind: Woodpecker
metadata:
  name: ci
  namespace: ci-system
spec:
  # ...
  allowedAgents:
    from: Selector
    namespaceSelector:
      matchLabels:
        ci.example.com/agents: "true"
```

Until it does, the agent's `Ready` is False with `WoodpeckerNotAllowed`
and the operator looks again every minute. An agent that is no longer
admitted is stopped: its StatefulSet, its copy of the secret and its
pipeline Role and RoleBinding are deleted. The agents that ran still know
the secret, so rotate it on the server to lock them out.

The operator only changes or deletes a ServiceAccount, Secret, StatefulSet,
Role or RoleBinding of an agent's names that the agent controls (in a
pipeline namespace of its own, one with its `hyperspike.io/woodpecker-agent`
label). If one of those names is taken by something else, `Ready` is False
with the object named; rename the agent or remove the object.

`labels` are offered to workflows, which pick agents with their `labels`
section:

```yaml
labels:
  cluster: east
```

An agent that registered with the shared agent secret removes itself from
the server when it stops cleanly, as on a scale-down or roll, and a
restarted one registers again. An agent killed outright, for example by
the OOM killer or with its node, stays listed offline in the server's
admin settings. Agents with their own [agent token](#agents-in-another-cluster)
are one record each, which the server keeps.

### Stopping agents

On SIGTERM a Woodpecker agent cancels the workflows it is running
([woodpecker#7652](https://github.com/woodpecker-ci/woodpecker/issues/7652)),
so a scale-down, a roll of the agents or a node drain cancels whatever
they were running; Woodpecker doesn't retry it. Run agents on nodes that
aren't drained during working hours, or roll them when no workflows run.

An agent removes a workflow's step pods, volume and Services when the
workflow ends, but not when it is killed. Step pods are labelled with the
agent pod that started them (`hyperspike.io/woodpecker-agent-pod`), and
once that pod is gone the operator deletes its step pods, the workflow's
volume, the Secrets Woodpecker made for them and their Services. Volumes
of your own that steps mount, through the server's `WOODPECKER_VOLUME` or
a trusted repository's `volumes`, are kept. The server gives a killed
agent's workflow to another agent once its lease expires, and that run
reuses the same names, so it can only start once these are gone. Deleting
the `WoodpeckerAgent` deletes everything its agents started.

### Agents in another cluster

Agents only connect out to the server, so a cluster without a route back
can run them. Create an agent in the server's **Admin → Agents** settings,
put its token in a Secret, and point the agent at the server's gRPC
address:

```yaml
apiVersion: hyperspike.io/v1
kind: WoodpeckerAgent
metadata:
  name: burst
  namespace: ci
spec:
  server:
    address: grpc.ci.example.com:443
    secure: true                    # TLS, verified against public CAs and caSecretRef
    tokenSecretRef: {name: woodpecker-agent-token, key: token}
    # caSecretRef: {name: ci-ca, key: ca.crt}
  labels:
    cluster: west
```

An agent token belongs to one agent, so `replicas` is at most 1 with
`server`; create one `WoodpeckerAgent` per token.

### Exposing the web UI through a Gateway

On a cluster that uses the Gateway API, `spec.gateway` replaces
`spec.ingress` (set at most one): the operator creates the HTTPRoute
`<name>` for `url`'s host to the Service's `http` port, attached to
Gateways that already exist.

```yaml
apiVersion: hyperspike.io/v1
kind: Woodpecker
metadata:
  name: ci
spec:
  url: https://ci.example.com
  gateway:
    parentRefs:
    - {name: public, namespace: gateways, sectionName: https}
    annotations: {}              # added to the HTTPRoute
    certificate:
      issuer: letsencrypt        # defaults to the Gitea's issuer
```

TLS terminates on the listener. With `certificate` and an https `url`,
cert-manager writes `<name>-gateway-tls`: reference it from the listener's
`certificateRefs`. For Gateways in other namespaces the operator creates a
ReferenceGrant letting them read it, and those Gateways must allow routes
from the Woodpecker's namespace. Without `certificate`, the listener's
certificate is yours to provide.

The `GatewayReady` condition is True once the Gateways accepted the
HTTPRoute and the certificate is issued. It is False, naming what is
missing, when the HTTPRoute, ReferenceGrant or cert-manager Certificate CRD
isn't installed. Agents' gRPC is separate: expose it with `spec.grpc`
below, whose `gateway` takes the same `parentRefs`.

### Exposing the server's gRPC port

The server speaks plain gRPC on port 9000 of its Service, reachable only
in its cluster. `spec.grpc` on the `Woodpecker` exposes it at a host of its
own, on port 443, with TLS terminating on an Ingress or a Gateway:

```yaml
apiVersion: hyperspike.io/v1
kind: Woodpecker
metadata:
  name: ci
spec:
  url: https://ci.example.com
  grpc:
    host: grpc.ci.example.com    # not url's host: gRPC is a separate backend
    ingress:
      className: nginx           # default; the operator sets backend-protocol: GRPC
    # gateway:                   # or a GRPCRoute on an existing Gateway's HTTPS listener
    #   parentRefs:
    #   - {name: public, namespace: gateways, sectionName: https}
    certificate:
      issuer: letsencrypt        # defaults to the Gitea's issuer
```

- **Ingress:** the operator creates the Ingress `<name>-grpc`, serving the
  Secret `<name>-grpc-tls`. With the `nginx` class it sets ingress-nginx's
  `backend-protocol: GRPC`; other controllers need their own annotations
  for a gRPC (HTTP/2 cleartext) backend.
- **Gateway:** the operator creates the GRPCRoute `<name>-grpc`. TLS
  terminates on the listener: reference `<name>-grpc-tls` from its
  `certificateRefs`. For Gateways in other namespaces the operator creates
  a ReferenceGrant letting them read it.
- **Certificate:** with `certificate`, cert-manager writes
  `<name>-grpc-tls`; without it, that Secret, or the listener's
  certificate, is yours to provide. When the issuer is a private CA, copy
  the `ca.crt` of `<name>-grpc-tls` to the agents' cluster and set it as
  their `caSecretRef`.

`status.externalGRPCAddress` is the address to give remote agents, and
the `GRPCReady` condition is True once the Ingress is in place, or the
Gateways accepted the GRPCRoute, and the certificate is issued.

## Status

`Woodpecker`'s `Ready` is True once the OAuth2 application, database and
Deployment are in place and the server is available; `status.url`,
`status.grpcAddress`, `status.externalGRPCAddress` and `status.database`
say where things are; with `spec.gateway`, `GatewayReady` reports on the
HTTPRoute, and with `spec.grpc`, `GRPCReady` on the gRPC port's exposure.
`WoodpeckerAgent`'s `Ready` is True once its secret, RBAC and StatefulSet
are in place; `status.server` is the address the agents connect to.
