# Security

## Rootless pods

```yaml
spec:
  rootless: true
```

`rootless` runs Gitea from the rootless variant of its image (`spec.image`
with a `-rootless` tag suffix) and runs every container, including anvil and
the init containers, as UID 1000 with no added capabilities, no privilege
escalation, a `RuntimeDefault` seccomp profile and a read-only root
filesystem. The pod meets the `restricted`
[Pod Security Standard](https://kubernetes.io/docs/concepts/security/pod-security-standards/),
so the namespace can enforce it:

```sh
kubectl label namespace git pod-security.kubernetes.io/enforce=restricted
```

The data volume is owned by UID 1000 either way, so `rootless` can be
turned on and off on an existing instance; it rolls the pod.

[Runners](../resources/runners.md) run jobs in Docker, which needs
privileges even with their own `rootless`; keep them in a namespace of
their own that allows that.

## NetworkPolicies

```yaml
spec:
  networkPolicy:
    enabled: true
    ingressFrom:                        # the ingress controller or Gateway proxies
    - namespaceSelector:
        matchLabels:
          kubernetes.io/metadata.name: ingress-nginx
    clientsFrom:                        # other in-cluster clients, e.g. CI
    - namespaceSelector:
        matchLabels:
          kubernetes.io/metadata.name: argocd
    # operatorsFrom: the Postgres and Valkey operators (defaulted)
    # metricsFrom:   Prometheus (defaults to every namespace, metrics ports only)
```

The operator creates NetworkPolicies `<name>`, `<name>-db` and
`<name>-valkey`, plus `<name>-anubis` with
[bot protection](bot-protection.md) and `<name>-waf` with the
[WAF](waf.md#deployment) in `Deployment` placement, that restrict **ingress** only; Gitea keeps its egress for
mirrors, migrations and webhooks. They need a CNI that enforces them.

| Port | Accepts |
|------|---------|
| Gitea HTTP | `ingressFrom` (or, while [Anubis](bot-protection.md) or the [WAF's Deployment](waf.md#deployment) serves, those in its place), runners (see below), Woodpecker servers (see below), the operator's namespace, the [MCP server](mcp.md) with `spec.mcp`, `clientsFrom` |
| Anubis HTTP (with `botProtection.anubis`) | `ingressFrom`, or the WAF's Deployment while it serves |
| WAF HTTP (with `waf.placement: Deployment`) | `ingressFrom` |
| WAF admin (with [`waf`](waf.md)) | the operator's namespace; `metricsFrom` with `prometheus` |
| Gitea SSH | runners and `clientsFrom`; plus `ingressFrom` with `gateway.ssh`, or everyone with `externalSSH` |
| Postgres, Valkey | Gitea, their own cluster's pods, `operatorsFrom`; Postgres also Woodpecker servers |
| Metrics (with `prometheus`) | `metricsFrom` |

Runners are the runner and job pods of the `Runner`s that register with
this Gitea, directly or through an `Org`: pods labelled
`hyperspike.io/role: runner`, `hyperspike.io/instance: <gitea>` and
`hyperspike.io/instance-namespace: <its namespace>`, in a namespace that
holds such a `Runner`. Woodpecker servers are admitted the same way, with
`hyperspike.io/role: woodpecker`, from the namespaces of the `Woodpecker`s
that build this Gitea. The namespaces follow the `Runner`s and
`Woodpecker`s as they are created and deleted. With no such `Runner`, no
runner is admitted, and SSH has no rule unless `clientsFrom`,
`gateway.ssh` or `externalSSH` gives it one. The namespace is the
boundary: anyone who can create pods there can set the labels. A `Runner`
with `remote` or a `connection` pointing at this Gitea isn't one of them;
admit its namespace with `clientsFrom`.

`clientScope: Cluster` opts out of this, admitting any pod labelled
`hyperspike.io/role: runner` or `woodpecker`, in any namespace, as
operators before it did. That keeps remote Runners and pods that haven't
been relabelled yet working, but also admits every CI job pod in the
cluster, which runs whatever code its workflow does. `clientScope: Forge`
is the scoping above.

Left unset, `clientScope` is `Forge` for a Gitea created with this release
or later, and `Cluster` for one that already existed, so upgrading the
operator doesn't cut off the runners it admitted before; the Gitea's
`status.clientScope` says which, and a Warning event
(`NetworkPolicyClientScope`) on an existing Gitea suggests narrowing it.
To move an existing Gitea to `Forge`, set it once its runner, job and
Woodpecker server pods have restarted with the new labels, and admit any
`Runner` with `remote` or a `connection` through `clientsFrom` first.
Until those pods have restarted they can't reach Gitea (and Woodpecker
its database), and jobs running in them fail.

Woodpecker's workflow pods clone over Gitea's HTTP port and aren't
labelled by the operator; admit their namespace with `clientsFrom`.

`ingressFrom` defaults by ingress class: the `ingress-nginx` namespace for
`nginx`, and namespaces labelled `network.openshift.io/policy-group: ingress`
for `openshift-default`. Other classes and `spec.gateway` have no default:
set it, or the Ingress or Gateway can't reach Gitea (a Warning event says
so). `operatorsFrom` defaults to the `postgres-operator` (Zalando) or
`cnpg-system` (CloudNativePG) namespace and `valkey-operator-system`.

Disabling `networkPolicy` deletes the policies. The [MCP server](mcp.md#who-can-reach-it)'s
policy, `<name>-mcp`, is the exception: it exists whenever `spec.mcp` is
enabled, and limits the server's egress as well as its ingress.

The operator's own metrics endpoint has an optional NetworkPolicy too; see
[Monitoring](monitoring.md#the-operators-metrics).

## Credentials

| Credential | Where | Rotation |
|------------|-------|----------|
| Site administrator `gitea`: password, API token and user ID | Secret `<name>-admin` | Generated once. The Secret is the source of truth: anvil keeps the password in the database matching it, so editing the Secret changes the password within a minute or two, without a restart, and a change made in the web UI is reset (anvil logs a warning when it does). The same goes for demoting, deactivating or barring the account from signing in. If it's renamed, anvil renames it back within a minute or so, without a restart, unless it owns packages or another user has taken the name. anvil finds the account by the user ID the operator records in the Secret's `id` key, and never makes another user the admin: a user who registers the name `gitea` after a rename is left alone, and the pod doesn't start until that user is renamed or deleted. |
| Gitea's `SECRET_KEY`, `INTERNAL_TOKEN`, JWT secrets | the data volume's `app.ini` | Generated on first start and kept; carried over by a [restore](backup-restore.md#restoring). |
| Database user | the Postgres operator's Secret | Managed by the Postgres operator. |
| Valkey password | Secret `<name>-valkey` | Managed by the Valkey operator. |
| Commit signing key | Secret `<name>-signing` | Generated once with `signing` and no `secretRef`; delete the Secret to replace it. With `secretRef`, copied from that Secret whenever it changes. See [Commit signing](#commit-signing). |
| `/metrics` bearer token | Secret `<name>-metrics-token` | Generated once with `prometheus: true`; delete the Secret to replace it. |
| Object storage key | Secret `<name>-object` | Replaced weekly; the old key works for a day more. None with IRSA or Pod Identity. |
| `User` passwords | Secret `<user>-password`, or the one `spec.password` names | Read when the account is created. |
| Access tokens | one Secret per token | Replaced when its Secret is deleted or its scopes change. |

Secrets a spec references (SMTP, `configFrom`, the search URL, the signing
key, webhook and Actions secrets) are watched, so editing them applies without touching the
resource that names them.

The operator's own cache holds Secrets and ConfigMaps without their data, and
reads secret values from the API server only when it uses them.

## Commit signing

The forge makes some commits itself: a repository's initial commit, edits
in the web editor, merges, and wiki pages. `spec.signing` has it sign
them with an instance key. Set it, even empty, to turn signing on:

```yaml
spec:
  signing: {}
```

The operator generates an Ed25519 SSH key, keeps it in the `<name>-signing`
Secret and signs as `Gitea` (or `Forgejo`) `<noreply@` the instance's host`>`.
To use your own key, or OpenPGP:

```yaml
spec:
  signing:
    format: openpgp          # ssh (the default) or openpgp
    secretRef:               # leave out to have a key generated
      name: forge-signing
      key: private.asc       # an armored OpenPGP secret key, or an OpenSSH private key for ssh
    name: Forge              # defaults to the OpenPGP key's user ID
    email: forge@example.com
```

The key mustn't have a passphrase. The operator checks it and copies it into
`<name>-signing`, which the pod mounts. An SSH key is mounted read-only in
the forge container. An OpenPGP key is imported, before the forge starts,
into a keyring at `/data/git/.gnupg` on the data volume. The keyring keeps
earlier keys, so commits they signed still verify. A new key, a
change to the referenced Secret, or a new format rolls the pod. While the
referenced key is missing or can't be used, `SigningReady` is False and the
pod goes on signing with the key it has.

SSH signing needs Gitea 1.25 or later; every Forgejo release the operator
supports has it. On an older Gitea, use `format: openpgp`: with `ssh`,
`SigningReady` is False and the forge doesn't sign, since it can't use the
SSH key it has.

A generated OpenPGP key takes `name` and `email` as its user ID, so they
can't contain `(`, `)`, `<` or `>`; with one, `SigningReady` is False.

Which commits are signed, and when, is the forge's own `[repository.signing]`
policy (`INITIAL_COMMIT`, `CRUD_ACTIONS`, `MERGES`, `WIKI`), which
[`config`](configuration.md) sets:

```yaml
spec:
  config:
    - section: repository.signing
      settings:
        MERGES: always
        WIKI: always
```

The operator owns that section's key and identity settings (`SIGNING_KEY`,
`SIGNING_NAME`, `SIGNING_EMAIL`, `SIGNING_FORMAT` and `FORMAT`).

The forge publishes the public key at `/api/v1/signing-key.gpg` (OpenPGP),
or for SSH at `/api/v1/signing-key.pub` (Gitea) or `/api/v1/signing-key.ssh`
(Forgejo), and marks commits signed with it as
verified. To trust them outside the forge, import the OpenPGP key with `gpg
--import`, or add the SSH key to git's allowed signers file:

```sh
echo "forge@example.com $(curl -s https://git.example.com/api/v1/signing-key.pub)" >> ~/.config/git/allowed_signers  # .ssh on Forgejo
git config --global gpg.ssh.allowedSignersFile ~/.config/git/allowed_signers
git log --show-signature
```

## Audit log

`spec.audit` records security-relevant events: sign-ins, access tokens,
SSH and GPG keys, membership and permissions, repository and site
settings, and the forge starting. On Gitea 28 and later it turns on
Gitea's own audit log, which keeps events in the forge's database.
Administrators see every event under Site Administration, Audit Logs
(`/-/admin/audit_logs`, with an export), and each user sees their own
under Settings.

```yaml
apiVersion: hyperspike.io/v1
kind: Forge
metadata:
  name: git
spec:
  audit:
    enabled: true
    retentionDays: 90   # default 30; 0 keeps events forever
```

Each event names the action (`user:accesstoken:add`), the actor, what it
acted on, the origin (`ui`, `api` or `cli`) and the client's address, for
example:

```text
user:accesstoken:add  root  api  172.17.0.1  Added access token probe for user root with scope read:user.
```

The operator writes `[audit] RECORD_OUTPUT=database` and `RETENTION_DAYS`,
so `spec.config` can't set those two while `spec.audit` is on; changing
`spec.audit` restarts the forge. Gitea deletes older events once a day.

The `AuditReady` condition reports the result: `Native` when Gitea
records events, `Unsupported` on Gitea before 28, which has no audit log,
and `UnknownVersion` while the image's tag names no release and the forge
hasn't reported one yet.

### Forgejo

Forgejo has no audit log of its own, so on Forgejo anvil derives one
([design](../design/anvil-forgejo-audit.md)). It reads the database's
logical replication change feed for the security tables (access tokens,
two-factor and WebAuthn, users and their emails, organizations, teams and
collaborators, branch and tag protection, SSH, deploy and GPG keys, OAuth2
applications, authentication sources, Actions secrets, webhooks,
repositories and authorized integrations), and turns each change into an
event in Gitea 28's format, with Gitea's action names. Forgejo-only
actions start with `forgejo:`.

```yaml
spec:
  image: codeberg.org/forgejo/forgejo:17.0.5-rootless
  audit:
    enabled: true
    walKeepSize: 4Gi                  # default 2Gi
    correlationWindowSeconds: 5       # default 5
    trustedProxyCIDR: 10.244.0.0/16   # default spec.waf.podCIDR
```

- **Where the events go.** anvil writes one JSON event per line to its
  **stdout**; its own logs go to stderr. Collect the anvil container's
  stdout stream with your log pipeline (Fluent Bit, Vector, Loki), which
  keeps them: anvil stores nothing, and `retentionDays` applies to Gitea
  only.

  ```json
  {"action":"user:accesstoken:add","actor":{"type":"user","id":7,"name":"triage-bot"},
   "scope":{"type":"user","id":7,"name":"triage-bot"},
   "message":"Added access token agent with scope write:repository.",
   "metadata":{"attribution":"exact","actor_kind":"bot","source":"changefeed","lsn":"0/3A1F2B8",
     "forge":"forgejo","table":"access_token","token":"agent","token_scope":"write:repository",
     "token_last_eight":"9f2c01ab","request_id":"7d1e0c","user_agent":"agent/1.0"},
   "time":"2026-12-04T15:02:11Z","ip_address":"10.0.4.17","origin":"api"}
  ```

- **Who did it.** The change feed says what changed, not who. Forgejo
  also sends its access log to anvil, one line per request over a Unix
  socket in the pod, and anvil holds each change for
  `correlationWindowSeconds` while it finds the request that made it:
  one whose route can make that change, that ran when the change was
  committed, and whose user could make it (their own account, unless
  they are a site admin). `metadata.attribution` says how sure anvil is:

  | `attribution` | Actor |
  |---|---|
  | `exact` | One request explains the change: its user, client address, origin (`api` or `ui`), `user_agent` and `request_id` (the ingress's `X-Request-ID`). |
  | `inferred` | Several requests by one user: that user; the address only if they share it. |
  | `ambiguous` | Requests by different users: no actor; up to five in `metadata.candidates`. |
  | `system` | anvil's own change (resetting the admin, `Auth` login sources): the system actor `anvil`, with `metadata.anvil_operation`. |
  | `none` | Nothing explains it: a cron job, `forgejo admin` in the pod, a direct database edit, or a lost log line. |

  `metadata.actor_kind` is `bot` for a [bot User](agents.md) of this
  forge and `human` otherwise.
- **Sign-ins** change no audited row, so they come from the access log:
  `forgejo:authentication:success`, `forgejo:authentication:fail` and
  Gitea's `user:authentication:fail:twofactor`, for the sign-in form,
  two-factor and WebAuthn, and OAuth2 callbacks. The forge signs the user
  in while it serves the request, so the request itself is anonymous: a
  success is attributed (`inferred`) to the user of the next request from
  the same address and browser, and a failure has only the address. API
  requests refused with 401 aren't sign-in failures here, since the log
  can't tell bad credentials from none.
- **The client's address.** Forgejo logs the proxy's address unless it
  trusts the proxy's `X-Forwarded-For`. The operator can't discover the
  range the ingress controller, Gateway, Anubis and WAF connect from, so
  set `trustedProxyCIDR` (usually the pod CIDR), or `spec.waf.podCIDR`
  which it defaults to; without either, `ip_address` is the proxy's.
- **The forge's settings.** The operator adds an `anvil` writer to
  `[log] LOGGER_ACCESS_MODE` (after any your `spec.config` sets) and owns
  `[log] ACCESS_LOG_TEMPLATE`, `[log.anvil]` and
  `[security] DISABLE_QUERY_AUTH_TOKEN`, which it turns on so tokens stay
  out of URLs. Your own access-log output then uses anvil's line format.
  anvil also drops the values of `token`, `access_token`, `code`, `state`
  and `password` query parameters.
- **What is never written.** Every column of the tables read is
  classified; password hashes, token hashes, 2FA secrets, key material,
  client secrets, webhook secrets and Actions secret values are never
  written. A change to one still makes an event (a password change is
  `user:password`), and an authentication source's settings appear only
  as a hash. A column a later Forgejo release adds is left out until it
  is classified.
- **Delivery.** Postgres keeps the changes in a replication slot while
  anvil is down, and anvil writes them when it returns: delivery is at
  least once, so a consumer can drop repeats by `metadata.lsn`, `table`
  and `row.id`. The slot holds at most `walKeepSize` of WAL. Past that,
  Postgres drops it, and anvil starts again with a `system:audit:gap`
  event naming the last time it confirmed. The slot survives a failover:
  Patroni keeps it on Zalando's replicas, and CloudNativePG synchronises
  it (`synchronizeLogicalDecoding`).
- **Postgres.** The change feed needs the operator's Postgres. Turning it
  on restarts a Zalando cluster once; see
  [Postgres](database.md#postgres).
- **Metrics.** anvil exports `anvil_audit_events_total`,
  `anvil_audit_slot_lag_bytes`, `anvil_audit_gaps_total` and
  `anvil_audit_accesslog_lines_total` (`parsed`, `redacted` or
  `malformed`).

On Forgejo `AuditReady` is `Pending` (Unknown) until anvil streams the
feed, then `Derived`. It is False with `SchemaDrift` when a table or
column anvil maps is missing from the database (the condition names it;
the feed runs without it), with `SlotLagging` when the slot holds over
80% of `walKeepSize`, and with `Degraded` when no access-log line has
arrived for five minutes, so events have no actor. The kubelet's probes
alone log a line every few seconds.

Turning audit off leaves the replication slot in Postgres, where it holds
at most `walKeepSize` of WAL until Postgres invalidates it. Drop it with
`SELECT pg_drop_replication_slot('anvil_audit');`.

An agent's actions are recorded under its bot user, so bots (see
[AI agents](agents.md)) are told apart from people by their names.

### Changes made in Postgres

The forge's log only sees what goes through the forge. With `spec.audit`
on, on both forges and both Postgres providers, Postgres also logs schema
and role changes (`CREATE`, `ALTER`, `DROP`, `GRANT`, new roles) from
every role through [pgaudit](https://github.com/pgaudit/pgaudit):
`pgaudit.log = 'ddl, role'`, with the table named and statement
parameters left out. These are server parameters on the `postgresql` or
CloudNativePG `Cluster`, which the operator owns; your other parameters
stay. The first one restarts a CloudNativePG cluster once, as it then
preloads pgaudit; Zalando's Spilo already preloads it, and Patroni reloads
the settings. The lines go to the Postgres server log (`AUDIT: SESSION,...`),
so collect them with the cluster's other logs.

`pgaudit: true` also logs every write to the forge's database by a role
other than the forge's, such as someone editing it with `psql` through
the `postgres` user:

```yaml
spec:
  audit:
    enabled: true
    pgaudit: true
```

That setting is per database and role (`ALTER DATABASE ... SET` and
`ALTER ROLE ... IN DATABASE ... SET`), which only a superuser can run, so
a Job, `<name>-pgaudit`, runs it once with the superuser's credentials and
is deleted when it has; turning `pgaudit` off runs it again to reset the
settings. On Zalando it uses the `postgres` user's Secret. On
CloudNativePG, set `enableSuperuserAccess: true` on the `<name>-db`
`Cluster` first: until then the condition says so, and nothing runs. The
Job's pod is admitted to the database by its NetworkPolicy.

The `PGAuditReady` condition reports it: `DDLAndRoles` with the
cluster-wide level, `Writes` once other roles' writes are logged,
`Applying` while the Job runs, `Failed` when it gave up (it is kept, for
its log), and `SuperuserAccessOff` on CloudNativePG without superuser
access. The forge's role isn't a superuser, so it can't turn pgaudit off
for its own session; a superuser can, so pgaudit can't vouch for what one
does.

## The operator's permissions

The manager's ClusterRole is generated from the controllers' RBAC markers
([`config/rbac/role.yaml`](../../config/rbac/role.yaml)). It's cluster-wide,
since instances can be in any namespace and the manager applies its own
CRDs; `--watch-namespaces` limits where it acts, not what RBAC allows. It
can create CRDs and patch only its own, and can't delete any.

In the cloud, the operator's identity needs the permissions listed in the
[object storage](../object-storage/README.md) pages, and nothing else.

## Supply chain

Every release artifact (the operator and anvil images, the chart, the OLM
bundle and catalog, and `install.yaml`) is signed with cosign or carries
SLSA build provenance, or both, and the chart also has a GPG `.prov`; see
[Verifying releases](../signing.md).
