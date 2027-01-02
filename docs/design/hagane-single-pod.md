# Design: Hagane in one pod, and growing out of it

Status: proposed, 2026-12-29. Asked for by Dan the same day: "a single pod of hagane with the gitdb containers and the server, it should be able to connect to postgres … we shouldn't have to run valkey at MVD … a deployment should be able to go from a single pod w/ a database to multi-region via forge-operator scale up". Dan's decisions on the three questions asked first:

1. **Postgres:** both. The CloudNativePG `Cluster` the operator makes stays the default, and `spec.postgres.external` points the install at a Postgres it doesn't manage.
2. **Scale-up:** the pod's own gitdb node drains into the `NodeSet`. The end state is today's scaled install.
3. **Multi-region:** designed now too, in Hagane's [multi-region](https://github.com/hyperspike/hagane/blob/main/docs/design/multi-region.md) design. This one stops at one region and shows where that one continues.

It extends [deploying Hagane](hagane.md), which it calls "the driver design".

## Summary

The smallest install is one pod and a database:

```yaml
apiVersion: hyperspike.io/v1
kind: Hagane
metadata:
  name: hagane
spec:
  version: "0.42.0"
  host: git.example.com
  ingress: {}
  gitdb: {version: "0.9.0"}
  postgres:
    external:
      host: pg.example.com
      adminSecret: {name: pg-admin}       # a login with CREATEDB and CREATEROLE
      caSecret: {name: pg-ca, key: ca.crt}
```

The pod `hagane-0` runs four containers: `hagane serve`, gitdb's router, its reconciler and one gitdb node. The node's repos live on the pod's volume. There is no Valkey and no gitdb-operator. Migrations and gitdb's bootstrap are still Jobs, which run and finish.

Raising any count (`replicas`, `gitdb.replicas`, `gitdb.routers`, `registry.replicas`) or turning on `search` grows it into today's shape: a Deployment of `serve`, a `NodeSet` with its gitdb-operator, router and reconciler Deployments. The pod's node drains into the `NodeSet`'s nodes and the pod goes, with no downtime and no repo copied by hand. Growing is one way.

## Background

- **Hagane already runs without Valkey.**
  - Rate-limit buckets are then per process. With one process, that is exact.
  - The result cache recomputes, and pollers wake on Postgres `NOTIFY` (`hagane_wake`), which never needed Valkey.
  - Only the maintenance window loses something: sessions signed in during it, and credentials revoked during it, are kept in Valkey. Without it, nobody new can sign in while the install is read-only. `hagane maintenance on` already says so.
- **The driver always makes Valkey.** It makes a `Valkey` and waits on `CacheReady` before it starts Hagane, and valkey-operator is one of its dependencies.
- **The driver always splits gitdb.** The nodes are a `NodeSet` rolled by a gitdb-operator of the install's own, beside router and reconciler Deployments. With `gitdb.replicas: 1` that is already four pods and an operator before Hagane's.
- **gitdb has the growth path.** Its `single-node` profile sets `replication_factor` and `write_quorum` to 1 (M5.S1). Adding nodes and raising `replication_factor` makes the reconciler add replicas, and healing seeds them. Dropping the profile once no repo has a single replica moves the routers to quorum 2. That is gitdb's documented path from one node to three, done with Helm values; here the operator does it.
- **A node is more than a pod.** gitdb-operator gives each node a login (`node_<id>`, `IN ROLE gitdb_node`, no password), a mutual TLS certificate (`spiffe://gitdb/node/<id>`), a Postgres client certificate (CN `node_<id>`), a disk, and a stable address (`<id>.<service>.<ns>.svc`). It writes the node's Kubernetes host and zone into its `nodes` row for placement. Retiring one is `drain`, wait for zero replicas, `dead`, then removing its login, certificates and disk.
- **gitdb's nodes log into Postgres with client certificates only.** `NodeSet`'s DSN always carries `sslcert`. A Postgres the operator doesn't run, such as RDS or Cloud SQL, can't be given a client CA, so it needs password logins.
- **The driver design's non-goals included external databases.** This design takes that one back.

## Goals

1. A `Hagane` with no counts set is one pod on Postgres, `Ready`, with no Valkey and no gitdb-operator.
2. That Postgres can be the operator's own CloudNativePG `Cluster` (the default) or any Postgres 16+ the install is given an admin login for.
3. Raising a count grows the install into the driver design's shape with no downtime for reads or pushes, and with every repo at `replication_factor` at the end.
4. Valkey is something an install turns on, at any size.
5. Nothing here blocks the multi-region design: placement, node identity and the database settings stay the shapes it builds on.

## Non-goals

- Shrinking back into one pod. Lowering counts on a grown install lowers them as today (a `NodeSet` of one node is still a `NodeSet`).
- A Postgres in the same pod. The database is always its own server.
- Valkey in the pod. When an install wants Valkey, it is valkey-operator's, as now.
- The code graph on an external Postgres without pgGraph (see Open questions).

## Design

### Shape

`status.topology` is `Pod` or `Cell`:

- A new install is `Pod` when `replicas`, `gitdb.replicas`, `gitdb.routers` and `registry.replicas` are each unset or 1, and `search` is off. The registry fits in the pod (see As built: the registry in the pod).
- Anything else makes it `Cell`. Once `Cell`, it stays `Cell`.
- An install that exists before this change and has no `status.topology` is `Cell`.

The defaults change with it. Until now `gitdb.replicas` defaulted to 3. It now defaults to 1 on a `Pod` install and stays 3 on a `Cell` install with the field unset, so nothing running changes size. The defaults are still the operator's, not the CRD's, as now.

A `Cell` install's `gitdb.replicas` below 3 keeps the single-node profile at 1 and quorum 2 at 2 or more, as today.

### Valkey

`spec.valkey` is new and optional:

```yaml
valkey: {}              # valkey-operator's Valkey <name>-valkey, with AOF, as now
```

- Absent: no `Valkey`, no `HAGANE_VALKEY_*`, and `CacheReady` is `False` with reason `NotConfigured`. That condition is informational: `Ready` no longer waits on it.
- On a `Cell` with more than one `serve` replica and no Valkey, the condition's message says what that costs: each replica keeps its own rate-limit buckets (an install's budget is per replica), and nobody new signs in during a maintenance window.
- valkey-operator stops being a dependency of every `Hagane`. It is checked only when `spec.valkey` is set.
- Upgrades need nothing new: `hagane maintenance on` already runs without Valkey and only warns. For a maintenance plan, the warning goes into the `Upgrading` condition's message.
- Existing installs: an install that has a `Valkey` the operator made and no `spec.valkey` is given `spec.valkey: {}` once, by the reconciler, before anything else, so turning this on doesn't delete a cache that keeps maintenance-window sessions. This is the only spec write the operator makes, and it says so in an event.

### The pod

A StatefulSet `<name>` of one replica, with a headless Service `<name>-pod` so the pod has a stable address (`<name>-0.<name>-pod.<ns>.svc`). Its volume claim template `data` is the gitdb node's disk (`gitdb.storage`).

| Container | Image | What |
|---|---|---|
| `hagane` | hagane | `serve`, with the same environment as the Deployment's, less `HAGANE_VALKEY_*` when off |
| `gitdb-node` | gitdb node | `GITDB_NODE_ID=<name>-pod-0`, data on `data`, advertising the pod's address |
| `gitdb-router` | gitdb router | as the router Deployment's container |
| `gitdb-reconciler` | gitdb reconciler | as the reconciler Deployment's container |

- **Users and files.** Hagane runs as 65532, gitdb as 10001, each set on its container. The pod's `fsGroup` is 10001, so the data volume is gitdb's and every Secret (mounted 0440) is readable by both, since a pod's `fsGroup` is a supplementary group of all its containers. Hagane's key file already may be group-readable.
- **One identity each.** Every container keeps the certificates and Postgres logins it has in the split shape (Hagane's authz certificate; the router's and reconciler's mTLS and Postgres certificates). Nothing is shared between containers but the pod's network, so growing changes where a container runs, not who it is.
- **The node.** forge-operator does what gitdb-operator does for a node:
  - the login `node_<name>-pod-0`, by a Job running `gitdb-admin node login <id>` as gitdb's migrator (new in gitdb, below);
  - the mTLS certificate `spiffe://gitdb/node/<name>-pod-0` and the Postgres certificate CN `node_<name>-pod-0`, from the install's CAs;
  - the `nodes` row's host and zone, from the pod's Kubernetes node, by `gitdb-admin node domain <id> --zone … --host …` once the pod is scheduled. gitdb-operator's `publishDomain` does this with its own database login; the operator has none, so it is a Job too, run only when the pod's host changes.
- **Probes.** Each container keeps its own readiness and liveness probe. The pod is ready when all four are, which is when the install can serve a push.
- **Services.** The Services of the split shape select by a label per role, not per workload: `hyperspike.io/hagane-serve=true` (as the search StatefulSet already uses), and new `hyperspike.io/gitdb-router=true` and `hyperspike.io/gitdb-node=true`. The pod carries all three; the Deployments and the `NodeSet`'s pods carry theirs. So during growth, one Service reaches both the pod and the new pods, and nothing is repointed.
- **Rolling it.** A StatefulSet of one replica rolls by stopping the pod first. Every change is downtime of one pod restart, as gitdb's single-node docs say. Upgrades take it once, not twice (below).
- **Network policy** is the union of the split shape's for those roles, on the one pod.

### Upgrades on one pod

The driver design's order (gitdb's migration, gitdb's roll, Hagane's maintenance and migration, Hagane's roll) exists so that each process runs beside versions it was released with. In one pod no two versions run side by side: the pod stops, then starts with both new images. So:

1. the check, as now;
2. gitdb's migration Job, then Hagane's maintenance window if the plan says so, then Hagane's migration Job, with the old pod still serving (both migrations are expand migrations the old binaries take);
3. the StatefulSet's template gets both images at once; one restart;
4. maintenance off.

A `blocked` plan holds both images, as now.

### External Postgres

```yaml
postgres:
  external:
    host: pg.example.com          # or host1:5432,host2:5432
    port: 5432
    adminSecret: {name: pg-admin} # username, password
    caSecret: {name: pg-ca, key: ca.crt}
    sslMode: verify-full          # default
    databases:                    # optional: names, when the admin can't CREATE DATABASE
      hagane: hagane
      signals: hagane_signals
      gitdb: gitdb
```

- **What the admin login needs:** `CREATEDB` (or the databases made beforehand, named under `databases`), `CREATEROLE`, and `BYPASSRLS`, since gitdb's migrator must hold it to make `gitdb_owner`, which has it. On RDS and Cloud SQL, that is the master user. Postgres 16 or newer, with `pg_trgm`.
- **A setup Job** replaces the `Cluster`'s `postInitSQL`, managed roles and `Database`s. It runs before either migration, as the admin login, once per change of the external block:
  - `hagane db setup` (new in Hagane): makes the databases if missing, `pg_trgm`, and `hagane_owner` with its password;
  - `gitdb-admin db setup` (new in gitdb): `gitdb_migrator`, `gitdb_reconciler`, `gitdb_router` and `gitdb_operator` with passwords, the grants `postInitSQL` makes today, and `pg_read_all_stats` for the reconciler.
  - Passwords are generated by the operator into `<name>-db-*` Secrets, as CloudNativePG's are now, so the rest of the install reads them the same way.
- **gitdb logs in with passwords there.** Each gitdb login's DSN carries `passfile=` instead of `sslcert=` (pgx reads a `.pgpass` file). Node logins too: `gitdb-admin node login <id> --password-file`, and in a `Cell` the `NodeSet`'s new `postgres.passwords: true`, which makes gitdb-operator give each node a generated password in `<id>-pg` instead of a certificate (new in gitdb-operator).
- **Backups.** Hagane's own base-backup catalogs need replication access, which managed services don't give. With `external`, the upgrade check's backup guard reads the provider's snapshots as the operator says: `postgres.external.backups: Provider` makes the check take a restore point it can't verify as given, and says so in its results. See Open questions.
- **The code graph** needs the `graph` and `vector` extensions. `graph` with `external` is refused by CEL unless `postgres.external.extensions` lists both.
- CloudNativePG stays the default: no `external` block, and the install makes its `Cluster` as now, at `postgres.instances` (default 1).

### Growing

Growing starts when the spec first makes the install a `Cell`. `status.growth` records the step, so a restarted operator picks up where it was. Reads and pushes go on throughout: the pod keeps serving until the last step.

1. **Make the cell's parts beside the pod.**
   - The gitdb-operator, the `NodeSet` at `gitdb.replicas` (3 by default from here on), and the router and reconciler Deployments, as the driver design makes them. gitdb's reconcilers elect a leader through Postgres, so the pod's reconciler and the Deployment's take turns without a handoff.
   - The `serve` Deployment at `replicas`. The Services select its pods alongside the pod's at once.
   - Valkey, when `spec.valkey` is set.
   - The routers and the reconcilers keep the `single-node` profile, so pushes still need one replica, while `REPLICATION_FACTOR` is set to `min(3, gitdb.replicas + 1)` on the reconcilers.
2. **Replicate.** The reconciler adds replicas to every repo below the factor, on the new nodes, spread by zone and host, and healing seeds them. The operator waits for the `NodeSet`'s nodes to be ready.
3. **Retire the pod's node.** A Job runs `gitdb-admin node retire <name>-pod-0 --wait` (new in gitdb): drain, wait until it holds no replicas, mark it `dead`, disable its login. The reconciler moves each of its replicas only once a replacement is current elsewhere, so no repo is ever below where it was. The Job reports progress in its log; `status.growth` shows `RetiringNode`.
4. **Drop the profile.** Once `gitdb-admin cluster status --json` (a Job; it reads `gitdb_single_replica_repos`'s query) says no repo has a single healthy replica, the routers and the reconcilers roll without the profile and with quorum 2.
5. **Remove the pod.** The StatefulSet and its headless Service go. The pod's `data` claim is deleted after a day, not at once, so a mistake can still be undone by hand. Its certificates and the node's Secrets go now.
6. `status.topology` becomes `Cell`, `status.growth` is cleared, and a `Normal` event says how long it took.

If a step fails (a Job fails, a `NodeSet` node never becomes ready), growth stops there with `Growing=True`, reason `Failed`. Nothing before step 3 changes what serves, so taking the counts back down before step 3 calls growth off: the cell's new parts are deleted and the pod carries on. From step 3 on, it can only go forward.

An upgrade doesn't start while the install is growing, and growth doesn't start during an upgrade.

### Status and conditions

- `status.topology`: `Pod` or `Cell`.
- `status.growth`: `step`, `startedAt`, and the node being retired.
- `Growing`: new, `True` during growth.
- `CacheReady`: `False/NotConfigured` without Valkey, no longer part of `Ready`.
- `DatabaseReady`: for `external`, the setup Job's result and a connection by `hagane_owner`.

## Changes outside forge-operator

**gitdb:**

1. `gitdb-admin node login <id> [--password-file F]`: the node's login, made or reset, as gitdb-operator's `EnsureNodeLogin`.
2. `gitdb-admin node domain <id> --zone Z --host H`: as `publishDomain`.
3. `gitdb-admin node retire <id> --wait`: drain, wait for no replicas, `dead`, disable the login; progress on stdout, a summary in `--summary-file`.
4. `gitdb-admin cluster status --json [--summary-file]`: nodes, replication factor, repos with one healthy replica.
5. `gitdb-admin db setup`: gitdb's roles and grants on a Postgres it doesn't own the superuser of, with passwords from files.
6. `NodeSet.spec.postgres.passwords`: password logins for nodes, in gitdb-operator.

**Hagane:**

1. `hagane db setup --admin-dsn …`: the databases, `pg_trgm` and `hagane_owner`.
2. The upgrade check's backup guard for a provider's backups (Open questions).

Nothing else in Hagane changes: `serve` already runs without Valkey and with gitdb's router at any address.

## Testing

- **envtest:** a new install with no counts makes the StatefulSet, no `Valkey`, no `NodeSet` and no gitdb-operator, and is `Ready`. A spec with `valkey: {}` adds the `Valkey`; an old install with one gets `spec.valkey` once. Each growth step, driven by fake Jobs and a fake `NodeSet` status, in order; calling growth off before step 3; an operator restart at each step.
- **gitdb:** `node retire --wait` against `testcluster` with two nodes; `db setup` against a Postgres with a non-superuser admin.
- **minikube, by hand:**
  - one pod on CloudNativePG: push and clone over HTTPS, sign in, an online upgrade;
  - one pod on an external Postgres (a plain postgres:18 container outside CNPG, admin without superuser);
  - growth from one pod to three nodes and two `serve` replicas while a loop pushes and clones; every repo at three replicas at the end, no push refused.

## Phases

| | Repo | What |
|---|---|---|
| **P1** | forge-operator | `spec.valkey` and `CacheReady` out of `Ready`; the existing-install migration. Small, and useful by itself. Built; see below. |
| **P2** | gitdb, forge-operator | The pod: `node login`, `node domain`; the StatefulSet, role labels on the Services, one-restart upgrades (U3 for the pod). Built; see below. |
| **P3** | gitdb, Hagane, forge-operator | External Postgres: `db setup` in both, password logins, `NodeSet.spec.postgres.passwords`. |
| **P4** | gitdb, forge-operator | Growing: `node retire --wait`, `cluster status`, the growth steps. |

## As built in P1

- **`spec.valkey: {}`** has no fields yet. valkey-operator is a dependency only with it.
- **Without it:** no `Valkey`, no `HAGANE_VALKEY_*` and no Valkey mount on any pod, no `<name>-valkey` network policy, and the Valkey Secret leaves the pods' input hash. Removing `spec.valkey` deletes the operator's `Valkey` and its policy. `CacheReady` is `False/NotConfigured`; its message names the per-replica buckets when `replicas > 1`.
- **With it**, as before: `Ready` waits for the Valkey.
- **Existing installs:** the reconciler runs a one-time step per install, marked by the annotation `hyperspike.io/valkey-decided`. An install with the operator's `Valkey` and no `spec.valkey` gets `spec.valkey: {}` and a `ValkeyKept` event. The annotation goes on every install, so a later removal of `spec.valkey` is respected and never set back.
- Hagane needed nothing: its upgrade check skips Valkey when `HAGANE_VALKEY_URL` is unset.

## As built in P2

P2 is also U3 for the pod: the driver's upgrade (check, plan, gitdb first, maintenance, migrate, roll) with one restart.

- **Shape:** `status.topology` is decided on the first reconcile and never again. A new install with no count above 1 and no `search` is `Pod`. Anything else, and any install with an observed generation from before, is `Cell`. `gitdbNodes` is 1 on a `Pod` install and keeps its old default, 3, on a `Cell`. A `Pod` install asked for more stays one pod with `Growing=False/NotSupported`, and search stays off, until P4.
- **The pod** is the StatefulSet `<name>`, service name `<name>-pod`, claim template `data` (`gitdb.storage`), claims kept when the Hagane is deleted. The node is `<name>-pod-0` and advertises `<name>-0.<name>-pod.<ns>.svc`.
- **Two stages at install.** Until gitdb's bootstrap, the pod runs gitdb's three containers alone, without the routers' authz. Hagane's part writes the template, with `serve` and authz, only after Hagane's migration. From then on, only Hagane's part changes the template, behind the migration gate, so an upgrade changes it once.
- **Ports.** Containers share the pod's network, so where gitdb's defaults are Hagane's the pod moves gitdb's: the router's API to 9446 (Hagane's authz is 9443), metrics to 9091 (router), 9092 (reconciler) and 9093 (node), with probes by number, and pprof, which gitdb listens for on 127.0.0.1:6060 in each process, to 6061 (router) and 6062 (reconciler), the node keeping 6060. Services name their target ports, so the router Service's `api` reaches 9446 in the pod and 9443 in a Deployment. Volume names are per pod, so each gitdb container's are prefixed (`router-`, `reconciler-`, `node-`).
- **Users.** The pod's `fsGroup` is gitdb's (10001), so the node owns its disk and every 0440 Secret is readable by both. Each container sets its own user: 65532 for Hagane, 10001 for gitdb.
- **The node's login** is a Job running `gitdb-admin node login <id>` as `gitdb_operator`, the role gitdb made for this (CREATEROLE, admin on `gitdb_node`, never a node itself). It isn't the migrator. The certificates are `<id>-mtls` (`spiffe://gitdb/node/<id>`, the pod's DNS names) and `<id>-pg` (CN `node_<id>`).
- **`node domain` is dropped.** One node has no placement to spread, and at growth the pod's node is the one that retires, so its zone and host never matter. gitdb-operator writes the new nodes' own.
- **Role labels are deferred to P4.** Instead, the router Service selects the pod (`component: hagane-pod`) on a `Pod` install. Adding a label to the existing Deployments' templates would roll every running install's routers for nothing now. P4 needs one Service across both, and decides then.
- **Network policy:** `<name>-pod` opens the routers' doors and the gitdb processes' metrics, and the node's ports to the pod itself. The serve policy applies too, through `hyperspike.io/hagane-serve`. The authz and node policies take the pod as a peer.
- **Upgrades.** During the check, gitdb's turn and the drain, the pod's gitdb release is held at `status.gitdbVersion`. gitdb's turn is its migration alone: the step waits for the target release's migrate Job, not the spec's, which is held in the reconcile that accepts the check. Then Hagane's migration runs, with the old pod still serving, and the roll writes both images at once. The pod is rolled out when the StatefulSet has observed its generation, has one updated, ready replica on one revision, and its template carries the target image and gitdb release. `status.gitdbVersion` follows the rolled-out template.

## As built: the registry in the pod

Added 2027-01-01, so that a small install with a registry (pivot's, whose Argo CD pulls its charts from Hagane) is two pods, the pod and its database, rather than a cell of eight.

- **No door of its own.** `hagane serve` answers `/v2/` and `/api/registry/token` whenever `HAGANE_REGISTRY_STORAGE_URL` is set; `hagane registry` only lets pushes scale apart from the API. So on a `Pod` install the Ingress or HTTPRoute sends the registry's paths to serve's Service, and there is no `<name>-registry` Deployment. Only `registry.replicas` above 1 makes a new install a `Cell`.
- **distribution is a container** of `<name>-0`, on `127.0.0.1:5000`, with its volumes prefixed `registry-` and its port named `distribution` (serve's is `http`). It runs as Hagane's user; the pod's `fsGroup` (gitdb's) makes its volume writable. The pod's network policies select the pod and don't open 5000, so only the pod's own containers reach it.
- **Its volume stays the claim `<name>-distribution`,** not a claim template: a `Pod` install can turn the registry on after it is made, and a StatefulSet's claim templates can't change.
- **One restart at install.** distribution reads the JWKS only at start, so the pod's template gets serve and distribution together, once `registry-jwks` (which makes the key itself, and needs only Hagane's migration) has printed it. The pod's annotation `hagane.hyperspike.io/distribution-hash` is the JWKS's and distribution's config's hash, so new keys restart the pod, as every change to it does.
- **Turning the registry on** for a `Pod` install that runs keeps its template until the keys are printed, then restarts it once with distribution.

## Open questions

1. **BYPASSRLS on managed Postgres.** gitdb's migrator and owner need it. RDS's master user is not a superuser; whether it can make a BYPASSRLS role on every supported release has to be tried. If it can't, gitdb on RDS needs its RLS policies to name the owner instead.
2. **Backups on external Postgres.** Hagane's base-backup catalogs need a replication connection. Either the provider's snapshots count (and Hagane's check trusts what the operator says), or Hagane gets a logical-dump catalog for those installs. The first is proposed.
3. **`pg_create_restore_point` on managed Postgres.** gitdb's restore points and Hagane's cuts use it; it needs superuser on RDS. Without it, cuts are timestamps, which PITR on RDS takes anyway.
4. **The graph on external Postgres.** pgGraph isn't on any managed service. Proposed: refused, as above, until someone asks.
