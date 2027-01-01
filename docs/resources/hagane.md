# Hagane

A `Hagane` runs a Hagane forge and everything it
needs in its namespace: a CloudNativePG cluster on Hagane's own Postgres
image, an internal certificate authority, gitdb (its nodes, routers,
reconcilers and a gitdb-operator of its own) for the repositories, and,
with `spec.valkey`, a Valkey.

```yaml
apiVersion: hyperspike.io/v1
kind: Hagane
metadata:
  name: hagane
  namespace: git
spec:
  version: 0.2.0             # ghcr.io/hyperspike/hagane:<version>; or image:
  ingress:
    host: git.example.com
    certificate:
      issuer: letsencrypt    # a ClusterIssuer; unset, provide the Secret <name>-tls
  # gateway:                 # or an HTTPRoute on existing Gateways
  #   host: git.example.com
  #   parentRefs: [{name: public, namespace: gateways, sectionName: https}]
  gitdb:
    version: 0.3.0           # ghcr.io/hyperspike/gitdb-<part>:<version>
    replicas: 3              # nodes; 1 runs gitdb's single-node profile
    storage: {size: 100Gi}
  # signing: {format: ssh}  # gitdb signs merges and web edits; openpgp by default
  # webhookHosts: [argocd-server.argocd.svc]   # private webhook targets
  secrets:
    bao:                     # unset: a development key; see below
      address: https://bao.vault.svc:8200
      tokenSecret: {name: hagane-bao, key: token}
  # blobs:                   # needed for more than one replica
  #   url: s3://bucket/hagane
  #   credentialsSecret: {name: hagane-s3}
  # licence: {name: hagane-licence}   # key "licence"; unset runs the trial
  # valkey: {}               # a Valkey for Hagane; see below
```

## Requirements

- CloudNativePG 1.30 or later and cert-manager, and the Valkey operator
  with `spec.valkey`. Until each is there, `Ready` is False with
  `PostgresOperatorMissing`, `CertManagerMissing` or
  `ValkeyOperatorMissing`.
- gitdb's `NodeSet` CRD, which the operator applies at start with its own
  (gitdb 0.3.0's). The OLM bundle doesn't ship it: install it from gitdb's
  chart there, or `Ready` stays False with `GitdbCRDMissing`.
- A name of at most 41 characters. gitdb caps a NodeSet's name at 52, and
  the Hagane's is `<name>-gitdb-node`.
- The operator creates a ClusterRole for each `Hagane`'s gitdb-operator, to
  read nodes and persistent volumes, and deletes it with the `Hagane`.

## What it makes, in order

1. **Certificates.** An internal CA, `<name>-ca` (self-signed, or signed by
   `spec.certIssuer` as an intermediate), for gitdb's mutual TLS, the
   routers' API and Hagane's authz listener; and a separate Postgres
   client CA, `<name>-pg-client-ca`, which gitdb's logins present
   certificates from.
2. **Postgres.** A `Cluster` `<name>-db` with the `hagane`, `hagane_signals`
   and `gitdb` databases. Hagane logs in with passwords, gitdb with client
   certificates. `DatabaseReady` follows it. With `postgres.instances` of 2
   or more, every commit waits for one standby (quorum-based synchronous
   replication, with CloudNativePG's failover quorum), since gitdb
   acknowledges a push once it commits. With exactly 2, a down standby
   lets writes go on without it (`dataDurability: preferred`) rather than
   stop them; with 3 or more, either standby confirms (`required`).
3. **Valkey,** with `spec.valkey`: `<name>-valkey`, standalone with AOF.
   `CacheReady` follows it, and `Ready` waits for it.
4. **gitdb.** Its migration, the `NodeSet`, the routers, the reconcilers and
   the gitdb-operator. Then a one-off bootstrap sets up Hagane's account in
   gitdb, `forge/hagane`, whose token goes to `<name>-gitdb-forge`.
   `GitdbReady` follows it.
5. **Hagane.** A migrate Job per image (`Migrated`), then the Deployment,
   its Services and network policies (`InstanceReady`). `Ready` is True
   once a replica is available.

## One pod

A new `Hagane` whose spec sets no counts (`replicas`, `gitdb.replicas`,
`gitdb.routers` and `registry.replicas` unset or 1, no `search`) is one pod:
`status.topology: Pod`. The StatefulSet `<name>` runs one pod, `<name>-0`,
with four containers: `hagane serve`, and gitdb's node (`<name>-pod-0`,
its repos on the pod's volume `data-<name>-0`, from `gitdb.storage`), router
and reconciler, in gitdb's single-node profile. With `spec.registry`, a
fifth runs distribution (see [Registry](#registry)). There is no gitdb-operator,
`NodeSet` or Deployment; the operator makes the node's login itself (the
Job `<name>-gitdb-node-login`). Until Hagane has its gitdb account the pod
runs gitdb alone, for the bootstrap, and then restarts with Hagane.

Everything else is as for a larger install: the Postgres `Cluster`, the
migrate and bootstrap Jobs, the Services, the ingress or gateway. Every
change to the pod restarts it, and pushes and reads stop while it does.
An upgrade restarts it once: gitdb's migration and Hagane's run first,
while the old pod serves, then the pod starts with both new images.

The shape is decided once. An install that existed before
`status.topology` is a `Cell`, as is one made with a count above 1, and
keeps `gitdb.replicas` at 3 when it is unset. Growing a `Pod` install into
a cell isn't built yet: asking for more leaves it one pod, with the
condition `Growing` False and reason `NotSupported`.

## Valkey

Hagane runs without Valkey: rate-limit buckets are then kept by each
replica, the results cache recomputes, and background work is woken by
Postgres. What it costs: nobody new can sign in while Hagane is in
maintenance (those signed in stay signed in), and with more than one
replica a caller's rate budget is per replica. `CacheReady` is False with
`NotConfigured` and says so; `Ready` doesn't wait on it.

`spec.valkey: {}` runs one, through the Valkey operator; removing it
deletes it. An install made before `spec.valkey` existed keeps the Valkey
it has: the operator sets `spec.valkey: {}` on it once, with a
`ValkeyKept` event, and marks every install with the annotation
`hyperspike.io/valkey-decided` so it never does so again.

## Secrets

With `spec.secrets.bao`, Hagane seals its secrets and keeps its signing
keys in OpenBao's Transit engine. If OpenBao's certificate is a private
CA's, put the CA's PEM in a Secret and name it in
`spec.secrets.bao.caSecret`: Hagane then trusts only that CA for OpenBao.

If an identity provider, a webhook target or a mirror is signed by a
private CA, put the CA's PEM in a Secret under `ca.crt` and name it in
`spec.trustCA`. Hagane trusts it in addition to the public CAs, on every
pod and Job. Changing it rolls Hagane.

Without `spec.secrets.bao`, Hagane seals its secrets with a key file the
operator generates in `<name>-secrets-key`, and `SecretsReady` is False
with `DevelopmentKey`. That's for trying Hagane out: anyone who can read
the Secret can open every sealed value. Set `spec.secrets.bao` for
anything else.

## Commit signing

gitdb signs the commits and tags Hagane's API writes: merges, squashes,
web edits, cherry-picks and tags. Commits users push keep their own
signatures. It is on by default, in OpenPGP, so that tools that check
signatures with gpg, such as Argo CD's source integrity, can verify what
Hagane merged:

```yaml
spec:
  signing:
    format: openpgp          # or ssh (git's gpg.format=ssh); the key is the same
    # disabled: true         # write them unsigned
    # tokenSecret: {name: gitdb-bao, key: token}   # with secrets.bao: gitdb's own token
```

gitdb's nodes sign, and its routers list the public keys (gitdb's
`AdminService.ListSigningKeys`, which Hagane serves). The operator puts the
public key in the ConfigMap `<name>-signing-key-public`:

| Key | What |
|-----|------|
| `signing-key.gpg` | The armored OpenPGP public key, user ID `gitdb`, for `gpg --import` or Argo CD's GnuPG keys. |
| `signing-key.pub` | The same key as an SSH public key, for an allowed-signers file. |
| `fingerprints` | Each key version's OpenPGP and SSH fingerprints. |

```sh
kubectl get configmap hagane-signing-key-public -o jsonpath='{.data.signing-key\.gpg}' | gpg --import
```

**Without `spec.secrets.bao`** the operator generates an Ed25519 key once
into the Secret `<name>-signing-key` (`gitdb-signing.1.key`, the seed, and
`gitdb-signing.1.created`, its creation time in Unix seconds) and never
replaces it. The creation time is part of the OpenPGP key, and so of its
fingerprint. gitdb 0.2.4 and later read it from the `.created` file, so
the routers and a `Pod` install's node mount the Secret as it is, and a
`Cell`'s nodes read both files from the shared Secret `<name>-gitdb-node`,
where the operator copies them.

Before gitdb 0.2.4, gitdb took the creation time from the key file's
modification time, and a Secret volume's files are as new as the pod. So
for those releases an init container copies the key into each pod the
operator builds (the one pod, the routers) with its creation time as its
mtime. gitdb-operator's nodes can't be given one, so a `Cell` on gitdb
before 0.2.4 without `secrets.bao` signs only with `format: ssh`, and
otherwise `SigningReady` is False with `NeedsOpenBao`. A `gitdb.version`
that isn't a release (a custom build) is taken to be 0.2.4 or later.

**With `spec.secrets.bao`** gitdb signs with the Transit key
`gitdb-signing` (type `ed25519`) and no private key leaves OpenBao. The
token, `signing.tokenSecret` or else `secrets.bao.tokenSecret`, needs:

```hcl
path "transit/sign/gitdb-signing*" { capabilities = ["update"] }
path "transit/keys/gitdb-signing*" { capabilities = ["read"] }
# until the key exists, unless you create it yourself:
path "transit/keys/gitdb-signing"  { capabilities = ["create", "update"] }
```

The operator makes the key if it is missing and the token may; otherwise
`SigningReady` is False with `TransitKeyMissing` until you create it. gitdb
reads the token at start, so a new token rolls its pods. With the default
`signing_mode`, a write fails, and can be retried, while Transit is down.

`SigningReady` is True once gitdb's pods run with the key. Turning signing
on, or changing its format, restarts gitdb's pods (a `Pod` install's one
pod). Rotating the key isn't built yet; the file names and the ConfigMap
are per key version, so a rotated key's old commits will keep verifying.

## Webhooks

Hagane refuses to deliver webhooks to private addresses, so an in-cluster
target such as Argo CD's API server needs naming in `spec.webhookHosts`:

```yaml
spec:
  webhookHosts:
    - argocd-server.argocd.svc
    - hooks.internal:8443   # a port, when the URL has one
```

The operator sets `HAGANE_WEBHOOK_ALLOWED_HOSTS` on `hagane serve`, which
delivers the webhooks (and on the search nodes, which are serve). Each
entry matches the webhook URL's host exactly, ignoring case, and admits it
whatever address it resolves to; other private addresses stay refused. It
never sets `HAGANE_WEBHOOK_ALLOW_PRIVATE`, which admits every private
address. It needs a Hagane release that reads `HAGANE_WEBHOOK_ALLOWED_HOSTS`;
an older one ignores it. Changing it rolls Hagane.

## Storage

Without `spec.blobs`, attachments, LFS objects, releases and Actions
artifacts are kept on a volume, `<name>-blobs` (`spec.storage`, 10Gi by
default), which one pod can use, so the Deployment is replaced rather than
rolled. More than one replica needs `spec.blobs`.

## Search

Without `spec.search`, Postgres answers issue searches. With it, Hagane's
issue index runs on search nodes, and the nodes are the API: only a
process that is a node uses the index. The Deployment is scaled to zero
and the StatefulSet `<name>-search` runs `spec.search.nodes` pods (three
by default; more than one needs `spec.blobs`), each with a volume for its
shards (`spec.search.storage`, 10Gi by default) and its pod name as its
node name. They reach each other on port 9500 through the headless
Service `<name>-search`, in mutual TLS from `<name>-search-ca`, a CA that
signs nothing else, and find each other through Postgres. `SearchReady`
says how many are ready. The shards can be rebuilt from Postgres, so the
volumes aren't backed up; removing `spec.search` deletes the StatefulSet
and leaves its volumes.

```yaml
spec:
  blobs:
    url: s3://hagane/blobs
  search:
    nodes: 3
    storage:
      size: 20Gi
```

## Registry

With `spec.registry`, Hagane serves an OCI registry (container images,
Helm charts) at the repos' addresses: `<host>/<owner>/<repo>[/<image>]`.
The operator runs:

- **the door,** `hagane registry`, as the Deployment `<name>-registry`
  (`spec.registry.replicas`), which the Ingress or HTTPRoute sends `/v2/`
  and `/api/registry/token` to;
- **CNCF distribution,** the Deployment `<name>-distribution`, which keeps
  the bytes and takes only the door and Hagane's API (network policy). Its
  configuration and generated HTTP secret are in the Secret
  `<name>-distribution`;
- **the keys distribution trusts,** printed by a `hagane registry-jwks`
  Job into the Secret `<name>-registry-jwks`. distribution reads them only
  at start, so the operator prints them again every hour and with each new
  image, and restarts distribution when they change. After
  `hagane rotate-signing-key registry`, wait for that (an hour at most)
  before rotating again.

The bytes are on a volume, `<name>-distribution` (`spec.registry.storage`,
10Gi by default), with one distribution replica, or with
`spec.registry.bucket` in `spec.blobs`' bucket under `<blobs prefix>/registry`.
There Hagane collects unused bytes itself; on the volume, distribution's
`garbage-collect` does (Hagane's registry guide). Pulls from the bucket are
sent to it, unless `spec.blobs.endpoint` is set or `bucket.redirect` is
false: then the bytes stream through Hagane.

`spec.registry.host` gives the registry a host of its own, added to the
Ingress or HTTPRoute and to its certificate. Removing `spec.registry`
deletes the door and distribution and keeps the volume and the Secrets.

```yaml
spec:
  blobs:
    url: s3://hagane/blobs
  registry:
    host: cr.example.com
    replicas: 2
    bucket: {}
```

`RegistryReady` says whether the door and distribution are available.

On [one pod](#one-pod) there is no door and no distribution Deployment:
`hagane serve` answers `/v2/` and `/api/registry/token` itself, as it
always can, and distribution is a container of `<name>-0`, which serve
reaches on `127.0.0.1:5000`. Its volume is still the claim
`<name>-distribution`. The pod's template gets serve and distribution
together, once the keys are printed, so a new install starts Hagane
once. A change to the keys restarts the pod, as every change to it does.
`registry.replicas` above 1 makes a new install a cell.

## The code graph

`spec.graph` turns on Hagane's code graph. The operator adds the database
`codeboard` to the Cluster, with the `vector`, `graph` and `pg_trgm`
extensions made by CloudNativePG (graph needs the superuser), and two
managed roles: `codeboard_graph_reader` (NOLOGIN BYPASSRLS, which only the
superuser can make) and the database's owner `hagane_graph_owner`, a
member of it, with its password in `<name>-graph-owner`. The migrate Job
then migrates `codeboard` too and makes serve's logins,
`hagane_graph_app`, `hagane_graph_analytics` and, unless
`graph.dependencies` is false, `hagane_graph_reference`, whose DSNs are
in `<name>-db`. `graph.builders` and `graph.analysis` set
`HAGANE_GRAPH_BUILDERS` and `HAGANE_GRAPH_ANALYSIS`. Symbol embeddings
need a model, so their worker isn't set up.

```yaml
spec:
  graph:
    builders: 2
```

## Mail

`spec.smtp` is `Forge`'s SMTP block. The operator writes
`HAGANE_SMTP_URL`, with the login from `smtp.user` and `smtp.password`,
to `<name>-smtp`, and sets `HAGANE_EMAIL_FROM` to `smtp.from`. `smtps`
is implicit TLS, `smtp+starttls` STARTTLS and `smtp` the clear, for a
local relay. Hagane always verifies the server's certificate, so
`skipVerify` is refused; `notifyMail` and the like are Gitea's. Until the
Secrets exist, `MailReady` is False and Hagane mails nothing.

## Licence

`spec.licence` names a Secret with the licence in its key `licence`.
It is mounted as `HAGANE_LICENCE_FILE`, which Hagane installs at start
and every hour, so the Secret can be rotated in place.

## Identity providers

`spec.enterprise` is the install's enterprise, which a
`hagane enterprise create` Job makes (one that exists is left as it is).
Without it, the enterprise is named after the Hagane: its name, lowered
and cut to 40 characters. Its slug can't change, and it can't be removed:
a `spec.enterprise` added later must name the same slug, or
`IdentityProvidersReady` is False with `EnterpriseChanged`. Each of
`spec.identityProviders` is one of its OIDC providers: an `issuer`, or for
Entra ID an `entraTenant`, and a `clientID`, with an optional
`clientSecret` Secret key, `name`, `subjectClaim` and `autoProvision`.

```yaml
spec:
  enterprise:
    slug: acme
    name: Acme
  identityProviders:
    - slug: keycloak
      name: Keycloak
      issuer: https://keycloak.example.com/realms/hagane
      clientID: hagane
      clientSecret: {name: keycloak-client, key: secret}
```

The operator adds each provider once with `hagane idp add`, keeps its
client id, name and auto-provisioning with `hagane idp set`, and runs
`hagane idp secret` whenever the secret's value changes. A provider Hagane
already has is taken over and set from the spec. One removed from the
spec is disabled (`idp set --disabled=true`), not deleted, and enabled
again if it comes back. `status.identityProviders` records what was
applied. Hagane keeps a provider's issuer, Entra tenant and subject claim:
if those change, `IdentityProvidersReady` is False with `ChangedInSpec`,
and the provider needs adding again under a new slug.

## Orgs and repos

Org and Repo resources can live on a Hagane: give the Org
`instance: {kind: Hagane, name: <the Hagane>}`, and Repos name the Org as
they do on Gitea.

```yaml
apiVersion: hyperspike.io/v1
kind: Org
metadata:
  name: acme
spec:
  instance: {kind: Hagane, name: hagane}
  fullname: Acme
  teams:
    - name: Platform
      permission: write
      members: [alice, bob]
  webhooks:
    - url: https://ci.example.com/hook
      events: [push, pull_request]
```

The operator acts as the bot `forge-operator`, an owner of the
enterprise. A Job runs `hagane operator-token <enterprise>` to make the
bot and a 30-day token, which the operator keeps in the Secret
`<name>-operator-token` and mints again every 20 days
(`OperatorTokenReady`). The bot owns the orgs it makes.

On a Hagane, what Hagane has no place for is ignored, and the Ready
condition's message lists it: an org's description, website, location and
visibility, a repo's readme, licence and gitignores, and a branch
protection's allowlists. A branch protection becomes a ruleset of the
same name. Webhooks are delivered in Gitea's format, so a receiver written
for Gitea keeps working; Gitea's events are mapped to Hagane's. An Owners
team isn't made, because on Hagane only a person makes org owners.

A team can take its members from a group of one of the Hagane's identity
providers instead of listing them:

```yaml
  teams:
    - name: Engineering
      permission: write
      idpGroup: {name: engineering}
```

The group must have come in through the provider's SCIM; when two
providers have a group of that name, set `idpGroup.provider`.

An OAuthApp on a Hagane is one of the enterprise's own OAuth apps, for a
tool such as Argo CD to sign people in through Hagane; see
[OAuth2 applications](oauthapps.md#on-a-hagane).

Runner, Auth, Backup and ForgeAgent resources aren't for a
Hagane: on one they are Ready False with reason `NotSupported`, which says
what to use instead (a `HaganeRunnerScaleSet`, `spec.identityProviders`,
...). A Repo or MigrateRepo owned by a User is refused the same way:
Hagane's repositories belong to orgs.

## Users

A bot User on a Hagane is an enterprise bot, and its `tokens` are Hagane
tokens, written to Secrets as on Gitea. Gitea's scopes are mapped to
Hagane's (`write:repository` gives `repo:write` and `pulls:write`), and a
Hagane scope such as `actions:read` can be given as it is. Hagane tokens
live 30 days at most, so each is replaced at 20 days, or sooner with
`rotateAfterHours`; the old one is revoked after `gracePeriodMinutes`.
A token's [`secretTemplate`](users.md#shaping-the-secret-for-a-consumer)
is rendered again on each rotation, so a consumer such as Argo CD that
reads a Secret of its own shape keeps a live token; `{{ .URL }}` is the
Hagane's `status.url`.

```yaml
apiVersion: hyperspike.io/v1
kind: User
metadata:
  name: ci-bot
spec:
  instance: {kind: Hagane, name: hagane}
  bot: true
  fullName: CI
  tokens:
    - name: ci
      scopes: [write:repository]
      repositories: [acme/site]
```

A person is provisioned through SCIM, as an identity provider would, so
Orgs and teams can name them before they first sign in. The operator uses
its own SCIM token for the Hagane's `spec.scimProvider`, or its first
identity provider, which it mints once that provider is in and keeps in
`<name>-scim-token` (`ScimTokenReady`). The provider's own token keeps
working. `loginName` is required: it must be the person's subject at the
provider, or their sign-in won't find the account.

```yaml
apiVersion: hyperspike.io/v1
kind: User
metadata:
  name: ann
spec:
  instance: {kind: Hagane, name: hagane}
  loginName: f3a9c1d2-...   # the subject the IdP sends
  email: ann@example.com
  fullName: Ann
```

Deleting the User deactivates the person; it doesn't erase them. A person
the identity provider already provisioned is left alone, and the User
reports `ManagedByIdentityProvider`. A person's `password`, `sshkeys` and
`tokens` are theirs to set in Hagane, and are ignored.

On a Hagane with no identity provider (no `spec.identityProviders`), a
person is a local account, which signs in to Hagane itself with a
passkey. The operator invites them, and writes the one-time link to the
Secret `<user>-invite` (`url`), which the User owns; pass it on to them.
Hagane mails it as well when it has mail and the User has an `email`.
`loginName` isn't needed.

```yaml
apiVersion: hyperspike.io/v1
kind: User
metadata:
  name: ann
spec:
  instance: {kind: Hagane, name: hagane}
  email: ann@example.com
  fullName: Ann
```

```sh
kubectl get secret ann-invite -o jsonpath='{.data.url}' | base64 -d
```

Until Ann enrolls, the User is `Ready=False` with reason
`AwaitingEnrolment`, and `status.localAccount` says when the link
expires. A link lasts 7 days; the operator makes a new one when it
expires unused, when an owner withdraws it, or when the Secret is
deleted. Once she has enrolled, the Secret is deleted and the User is
`Ready`; the operator never invites her again, and a lost passkey is a
reset an owner makes in Hagane. If an owner disables her account, the
User is `Ready=False` with reason `LocalAccountDisabled` until it is
enabled again; if an owner deletes it, `LocalAccountDeleted`.

Hagane can refuse: `LocalAccountsOff` or `LocalAccountsOwnersOnly` (the
enterprise's local-account policy), and `LoginTaken` (a bot, org, person
or local account of that name exists already, or an invitation the
operator didn't make, which it leaves alone). The operator tries again
every 30 minutes. An enterprise that requires passkeys doesn't stop the
invitation: the operator's token is the enterprise's service account,
which may invite people who won't be owners.

Deleting the User revokes an invitation not yet used, and disables an
enrolled account, without deleting it: its data stays, and so does its
seat until an owner deletes it in Hagane. While the enterprise requires
passkeys, Hagane doesn't let the operator disable an account; the User
goes anyway, with a Warning event (`PasskeyRequired`) saying the account
is still enabled, for an owner to disable in Hagane. A User invited this
way stays a local account if an identity provider is added later.

## Migrating repositories

A MigrateRepo into an Org on a Hagane uses Hagane's imports when it names
a `service` (github, gitlab, gitea or forgejo) and an `authToken`, which
bring issues and pull requests too; the operator deletes the import's
connection once it is finished. Anything else is cloned through a pull
mirror, which a one-time migration removes after its first sync, and
`mirror: true` keeps. A failed import reports `MigrationFailed`, and isn't
retried; delete the MigrateRepo to try again.

## Agent runners

A `HaganeRunnerScaleSet` with `spec.agent` runs each job in a sandbox for
AI agents, as an agent Runner does on Gitea: the RuntimeClass, a deadline,
no Kubernetes credentials, and egress only to the Hagane, cluster DNS, the
model gateway and what `agent.egress` lists. It needs
`dockerInDocker: false`, and the Hagane at `spec.url` must be its Service
in the cluster or an address, unless the cluster runs Cilium, which can
allow host names. The pod's deadline counts the time it waits for a job,
so idle pods are replaced after `idleTimeoutMinutes`.

## Upgrading

Change `spec.version` (or `spec.image`, or `spec.gitdb.version`). The
running release keeps running while the new image's `hagane upgrade check`
runs as the Job `<name>-upgrade-check-…`, and `status.upgrade` says what it
found:

- **online:** Hagane's migration, then its pods roll.
- **maintenance:** writes are refused and running Actions jobs finish
  (`spec.upgrade.drainSeconds`, 600 by default), then the migration, the
  roll, and the end of the window. With `spec.upgrade.maintenance: Deny`
  it waits, `UpgradeBlocked` with reason `MaintenanceNeeded`, until you
  annotate the Hagane `hyperspike.io/allow-maintenance=<target image>`.
- **blocked:** nothing changes. `UpgradeBlocked` says what blocks it and a
  Warning event is recorded. It checks again when you change the spec, and
  every 10 minutes. `spec.upgrade.allowNoBackup` lets it go ahead without
  a restorable backup from the last hour.

When gitdb's release changes too, gitdb goes first: its migration, then
its nodes and routers, before Hagane's. With search on, the upgrade isn't
done until every search node runs the new image and is ready, and then
the registry's door.

`Upgrading` follows each step. If one of its Jobs fails, the upgrade stops
there, with reason `Failed` naming the Job; delete the Job to run it again.
A Job whose pod can't start within 10 minutes (an image that can't be
pulled, a pod that can't be scheduled) fails with the pod's reason; a check
that never ran blocks.
A failure inside a maintenance window leaves the install in maintenance.
Setting the version back calls the upgrade off, and ends a window it
turned on. An upgrade can only go from the release before it, which the
check enforces.

## SPIFFE

`spec.spiffe` gives the operator, scale sets, bot Users and agents'
sandboxes SPIFFE identities in place of token Secrets. The operator doesn't
install SPIRE. It works with SPIRE run in the cluster with
spire-controller-manager, where the operator writes the `ClusterSPIFFEID`s,
or with any other issuer, where it writes nothing:

```yaml
spec:
  spiffe:
    trustDomain: prod.example.com
    spireControllerManager: {className: spire-system-spire}   # or external: {}
    bundle:
      endpoint: https://spire-spiffe-oidc-discovery-provider.spire-server.svc/keys
      # configMapRef: {name: spire-bundle, namespace: spire-server}
```

- **The bundle.** Hagane trusts the trust domain with the keys of SPIRE's
  OIDC discovery provider (`/keys`). It may reach that one host at a
  private address. A private CA for it is `spec.trustCA`. In place of an
  endpoint, `configMapRef` names the ConfigMap SPIRE Server's
  `k8s_configmap` BundlePublisher writes (`format = "jwks"`), which the
  operator uploads on every change. IDs under
  `spiffe://<td>/forge-operator/sandbox/` are made unbindable: no bot may
  be bound there.
- **The operator.** Deploy it with the `config/spiffe` component, which
  mounts the Workload API (the `csi.spiffe.io` driver). The operator binds
  its bot to `spiffe://<td>/forge-operator/hagane/<namespace>/<name>`, or
  to `spec.spiffe.operatorID` with `external`. Once Hagane takes that
  SVID, it revokes the bot's tokens and deletes `<name>-operator-token`.
  If the SVID stops working, the operator mints a token again.
  `SPIFFEReady` and `status.spiffe` report what it did.
- **Bot Users.** `spec.spiffe.serviceAccount` binds the bot to
  `spiffe://<td>/ns/<namespace>/sa/<name>`, a ServiceAccount in the User's
  namespace, and registers it. `spec.spiffe.id` names an external
  issuer's ID instead. `scopes` narrow what its SVIDs may do. Its pods send
  the SVID as their bearer token, or as git's password over HTTPS.
- **Scale sets** take `spiffe` in place of `credentialsSecretRef`: see
  [Runners for Hagane](hagane-runner-scale-set.md#spiffe).
- **Agents' sandboxes.** `agent.identity` registers a scale set's pods as
  `spiffe://<td>/forge-operator/sandbox/<namespace>/<name>`, mounts the
  Workload API read-only, and keeps `tokenFiles` fresh for providers that
  read a token from a file:

```yaml
  agent:
    identity:
      tokenFiles:
      - audience: https://api.anthropic.com
        path: /var/run/secrets/anthropic.com/token
        env: ANTHROPIC_IDENTITY_TOKEN_FILE
```

  A sidecar of the operator's image writes them and rewrites each one
  halfway through its life. Hagane never lets a bot be bound to a
  sandbox's ID, so code in the sandbox gets nothing from Hagane with its
  SVID, whatever audience it asks for.

## Not yet

Git over SSH from outside the cluster comes in a later release of the
operator, as do SAML identity providers and the embedding worker. Until
then, `spec.env` passes Hagane any other `HAGANE_*` setting; the ones the
operator sets keep its values.
