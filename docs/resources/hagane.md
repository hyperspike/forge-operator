# Hagane

A `Hagane` runs a Hagane forge and everything it
needs in its namespace: a CloudNativePG cluster on Hagane's own Postgres
image, a Valkey, an internal certificate authority, and gitdb (its nodes,
routers, reconcilers and a gitdb-operator of its own) for the repositories.

```yaml
apiVersion: hyperspike.io/v1
kind: Hagane
metadata:
  name: hagane
  namespace: git
spec:
  version: 0.42.0            # ghcr.io/hyperspike/hagane:<version>; or image:
  ingress:
    host: git.example.com
    certificate:
      issuer: letsencrypt    # a ClusterIssuer; unset, provide the Secret <name>-tls
  # gateway:                 # or an HTTPRoute on existing Gateways
  #   host: git.example.com
  #   parentRefs: [{name: public, namespace: gateways, sectionName: https}]
  gitdb:
    version: 0.46.0          # ghcr.io/hyperspike/gitdb-<part>:<version>
    replicas: 3              # nodes; 1 runs gitdb's single-node profile
    storage: {size: 100Gi}
  secrets:
    bao:                     # unset: a development key; see below
      address: https://bao.vault.svc:8200
      tokenSecret: {name: hagane-bao, key: token}
  # blobs:                   # needed for more than one replica
  #   url: s3://bucket/hagane
  #   credentialsSecret: {name: hagane-s3}
  # licence: {name: hagane-licence}   # key "licence"; unset runs the trial
```

## Requirements

- CloudNativePG 1.30 or later, the Valkey operator and cert-manager. Until
  each is there, `Ready` is False with `PostgresOperatorMissing`,
  `ValkeyOperatorMissing` or `CertManagerMissing`.
- gitdb's `NodeSet` CRD, which the operator applies at start with its own.
  The OLM bundle doesn't ship it: install it from gitdb's chart there, or
  `Ready` stays False with `GitdbCRDMissing`.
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
   certificates. `DatabaseReady` follows it.
3. **Valkey.** `<name>-valkey`, standalone with AOF. `CacheReady` follows it.
4. **gitdb.** Its migration, the `NodeSet`, the routers, the reconcilers and
   the gitdb-operator. Then a one-off bootstrap sets up Hagane's account in
   gitdb, `forge/hagane`, whose token goes to `<name>-gitdb-forge`.
   `GitdbReady` follows it.
5. **Hagane.** A migrate Job per image (`Migrated`), then the Deployment,
   its Services and network policies (`InstanceReady`). `Ready` is True
   once a replica is available.

## Secrets

With `spec.secrets.bao`, Hagane seals its secrets and keeps its signing
keys in OpenBao's Transit engine. If OpenBao's certificate is a private
CA's, put the CA's PEM in a Secret and name it in
`spec.secrets.bao.caSecret`: Hagane then trusts only that CA for OpenBao.

Without `spec.secrets.bao`, Hagane seals its secrets with a key file the
operator generates in `<name>-secrets-key`, and `SecretsReady` is False
with `DevelopmentKey`. That's for trying Hagane out: anyone who can read
the Secret can open every sealed value. Set `spec.secrets.bao` for
anything else.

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

## Not yet

Git over SSH from outside the cluster and
the code graph come in later releases of the operator, as do fields for
mail and identity providers. Until then, `spec.env` passes Hagane any
other `HAGANE_*` setting, such as `HAGANE_SMTP_URL`; the ones the operator
sets keep its values.
