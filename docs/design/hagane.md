# Design: deploying Hagane

Status: decided with Dan, 2026-12-27: a new kind, gitdb through gitdb-operator, CloudNativePG on Hagane's own Postgres image, OpenBao with a development key file, and the three questions at the end as proposed. H0 (Hagane's part) is built on Hagane's `driver-h0` branch.

## Summary

A `Hagane` resource deploys Hagane (the forge Hyperspike writes), with gitdb (its git storage), their Postgres databases and Valkey. Upgrading one runs Hagane's own pre-flight check first, follows the plan the check returns, and refuses an upgrade the check blocks. That last part is slice U3 of Hagane's [maintenance and upgrades](https://github.com/hyperspike/hagane/blob/main/docs/design/maintenance-and-upgrades.md) design.

```yaml
apiVersion: hyperspike.io/v1
kind: Hagane
metadata:
  name: hagane
spec:
  version: "0.42.0"            # or image:
  host: git.example.com
  replicas: 2
  certIssuer: letsencrypt
  ingress: {}                  # or gateway:
  postgres:
    instances: 3
  gitdb:
    replicas: 3
    storage: {size: 100Gi}
  objectStorage:
    type: s3
    endpoint: https://s3.eu-west-1.amazonaws.com
    region: eu-west-1
  secrets:
    bao:
      address: https://bao.vault.svc:8200
      tokenSecret: {name: hagane-bao, key: token}
  licence: {name: hagane-licence}
```

## Background

- **`Forge` is shaped for Gitea.**
  - Its config is app.ini, and several CEL rules name app.ini keys.
  - Its pod runs Gitea's init containers and the anvil sidecar.
  - Its readiness and admin token come from Gitea's API, and the other controllers use Gitea's SDK.
  - Hagane has none of these, so it gets its own kind. `Forge` is unchanged.
- **Hagane is many processes.** All of them come from one image, `hagane`:
  - **`hagane serve`:** the API replicas. HTTP on `HAGANE_ADDR`; operations (`/healthz`, `/readyz`, `/metrics`) on `HAGANE_METRICS_LISTEN`; the authz gRPC service that gitdb's router calls, on `HAGANE_AUTHZ_LISTEN` (TLS 1.3).
  - **Search nodes:** `serve` with `HAGANE_SEARCH_DIR`, stateful, mTLS between them.
  - **The registry:** `hagane registry`, in front of CNCF distribution.
  - **One-shot commands:** `migrate`, `maintenance on|off`, `upgrade check|plan`, `licence install`, `idp add`, `sync-gitdb-users`.
- **gitdb is separate.**
  - Its nodes are a `NodeSet` (`gitdb.hyperspike.io/v1alpha1`), which gitdb-operator rolls.
  - gitdb-operator is one per gitdb install, namespaced, as gitdb's chart runs it. It logs into gitdb's database as `gitdb_operator` and makes each node's login (`node_<id>`).
  - Its router, reconciler and migrate Job are templates in gitdb's Helm chart, not resources of gitdb-operator. forge-operator deploys those, and the gitdb-operator, itself.
  - Nodes always log into Postgres with client certificates, and the chart's default is certificates for every gitdb service.
  - Hagane reaches gitdb's router on 9443 with a bearer token for the `forge/hagane` service account.
  - The router calls back into Hagane's authz service.
  - gitdb trusts Hagane's `HAGANE_BASE_URL` as an OIDC issuer for users' git tokens.
- **Four databases.**
  - `hagane` needs Postgres 15 or newer and `pg_trgm`.
  - `hagane_signals` is created by `migrate` if missing.
  - The code graph (`codeboard`) needs `vector` and pgGraph.
  - `gitdb` needs Postgres 16 or newer.
  - Migrations make `hagane_app` and the `codeboard_*` roles NOLOGIN, and the installer makes them logins. One graph role needs BYPASSRLS, which only a superuser can grant.
- **Upgrades have a check.**
  - `hagane upgrade check --json`, run with the new image and the install's environment, only reads.
  - It returns a plan: `online` (exit 0), `maintenance` (exit 10) or `blocked` (exit 1).
  - It also returns its results and the steps: gitdb first, then maintenance on, migrate, roll the API, then search, then the registry, then maintenance off.
  - `hagane serve` refuses to start on a schema older than itself, so the migration always comes before the roll.
- **What the reconciler reuses from `Forge`:**
  - CloudNativePG `Cluster`, `Database` and `DatabaseRole`, as Woodpecker already uses them;
  - Valkey through valkey-operator;
  - object storage (buckets, IRSA, keys);
  - certificates, ingress and gateway;
  - network policy;
  - the dependency table, the config hash, and status written once per reconcile;
  - `guardImage`'s rule that an image change is held until it is safe.

## Goals

1. A `Hagane` resource installs a working Hagane and gitdb, single-replica or scaled, on CloudNativePG, with TLS, and reports `Ready`.
2. Changing `version` or `image` upgrades it, as Hagane's plan says:
   - an online plan migrates, then rolls;
   - a maintenance plan drains, migrates, rolls, then ends the window;
   - a blocked plan holds the old version and says why, in a condition and an event.
3. An upgrade never runs the new binary's `serve` before its migration, and never migrates under a running process the migration's `min_binary` excludes.
4. Secrets are sealed by OpenBao in production. Without it, a generated key file runs the install, and it is marked as development.
5. Reconciles use watches, as the rest of the operator does: CNPG, Valkey, NodeSet, Jobs, Secrets.

## Non-goals

- Users, Orgs, Repos, Runners and OAuthApps on Hagane. Those controllers use Gitea's SDK. Hagane support needs an interface over a generated Hagane client, in a later design: since built in [hagane-resources.md](hagane-resources.md), with Runners replaced by `HaganeRunnerScaleSet`.
- Zalando Postgres, and external databases.
- Hagane's backups and restore, which are Hagane's own (base-backup catalogs, `restore reconcile`). The upgrade check refuses an upgrade with no recent restorable cut, which is the guard `Forge`'s pre-upgrade backup is.
- Codeboard as its own deployment. `serve` runs the graph workers in-process.
- Several cells. One `Hagane` is one cell.

## Design

### The resource

`HaganeSpec`:

| Field | What |
|---|---|
| `version` / `image` | The release, or an image. `version` picks `ghcr.io/hyperspike/hagane:<version>` and gitdb's matching release from a table in the operator. |
| `host`, `ingress`, `gateway`, `certIssuer`, `certIssuerType`, `trustCertIssuer` | As `Forge`'s, by the same shared types. SSH is gitdb's router: `ssh.host`, `ssh.service`. |
| `replicas` | API replicas (`hagane serve`). Default 1. |
| `postgres` | `instances`, `resources`, `storage`, `image`. One CNPG `Cluster` for `hagane`, `hagane_signals`, `gitdb` and, with `graph`, `codeboard`, on Hagane's Postgres image. |
| `graph` | Off by default. On: the `codeboard` database, the graph's roles, and `HAGANE_GRAPH_*`. |
| `valkey` | Default on, with AOF; maintenance windows and sessions need it. *Changed 2026-12-29 ([one pod](hagane-single-pod.md), P1):* off unless set; `CacheReady` is `NotConfigured` without it and `Ready` doesn't wait on it. |
| `gitdb` | `replicas`, `storage`, `routers`, `resources`; becomes the `NodeSet` and the router and reconciler Deployments. |
| `search` | Off by default. On: `nodes`, `storage`; a StatefulSet of search nodes with their own CA. |
| `registry` | Off by default. On: the registry door and distribution, with its bucket. |
| `objectStorage` | `Forge`'s type. Blobs, LFS, attachments, artifacts, the registry, backups and the audit anchor each get their own bucket or prefix. |
| `secrets.bao` | `address`, `tokenSecret`, `transitMount`, `transitKey`, `caSecret` (a private CA, as `HAGANE_BAO_CA_FILE`). Absent: the development key file. |
| `trustCA` | A Secret whose `ca.crt` Hagane trusts for outbound HTTPS (identity providers, webhooks, mirrors), beside the public roots: mounted on every Hagane pod and Job, as `SSL_CERT_DIR=/etc/ssl/certs:/etc/hagane/trust-ca`. |
| `smtp`, `licence`, `env` | Mail, as `Forge`'s; the licence Secret (`HAGANE_LICENCE_FILE`); extra `HAGANE_*`, refused for names the operator sets. |
| `upgrade` | `maintenance: Allow \| Deny` (default Allow: a maintenance plan may run; Deny holds it for a person), `drain` (default 10m), `allowNoBackup` (default false). |

The pod-level knobs (`nodeSelector`, `tolerations`, `affinity`, `resources`, `podAnnotations`) are copied from `ForgeSpec`. `extraContainers` is left out for now.

`HaganeStatus` has `observedGeneration`, `conditions`, `version` (what runs), `image`, `host`, `gitdbVersion`, and `upgrade`. `upgrade` holds the plan, the check's results, from and to, and the step running.

Conditions:
- `Ready`, `DatabaseReady`, `CacheReady`, `GitdbReady`, `Migrated`, `InstanceReady`, `SearchReady`, `RegistryReady`;
- `SecretsReady`, which is `False` with reason `DevelopmentKey` when there is no Bao;
- `Upgrading`, and `UpgradeBlocked`.

### Install, in order

1. **Dependencies.** The `forgeDependencies` table gains CNPG, valkey-operator and cert-manager. A missing one sets `Ready=False` with its reason, as it does for `Forge`. forge-operator applies gitdb's `NodeSet` CRD with its own, from a copy pinned to the gitdb release it deploys.
2. **Postgres.**
   - A `Cluster` `<name>-db` on Hagane's Postgres image, `ghcr.io/hyperspike/hagane-postgres:18`. It is CloudNativePG's own standard image (uid 26, pgvector) with pgGraph, hypopg, pg_qualstats and pg_stat_kcache added, built from Hagane's `deploy/graph-postgres` (`make image-postgres`). Its `spec.postgresql.shared_preload_libraries` is `graph`, `pg_stat_statements`, `pg_stat_kcache`, `pg_qualstats` and `auto_explain`, with the settings that Dockerfile's compose stage passes on its command line. The superuser Secret is read only by the operator.
   - `Database`s for `hagane`, `hagane_signals` and `gitdb`, with `pg_trgm`.
   - `DatabaseRole`s `hagane_owner` (the migrator; given `pg_create_restore_point`) and `gitdb_owner` (BYPASSRLS, CREATEROLE), each with a generated password Secret.
   - The `Cluster` trusts a client CA the operator makes (an `Issuer` of its own, given to CNPG as `spec.certificates.clientCASecret`, with the `streaming_replica` certificate it signs as `replicationTLSSecret`). gitdb's services and nodes log in with certificates from it, whose common name is their login, through `pg_hba` lines for gitdb's database only. Hagane's logins use passwords.
   - The login roles (`hagane_app`, `gitdb_router`, `gitdb_reconciler`) come after migrations, below.
   - With `graph`: a `Database` `codeboard` with `vector` and `graph`, and its owner role. The `codeboard_graph_reader` role needs BYPASSRLS, which only the superuser can grant, so the operator does that one.
3. **Valkey.** A `Valkey` `<name>-valkey`, with AOF on.
4. **Certificates.**
   - The public certificate for `host`.
   - An internal CA, an `Issuer` the operator creates, for:
     - gitdb's mTLS (the `NodeSet`'s `certificates.issuer`);
     - the router's API certificate;
     - Hagane's authz listener;
     - the search nodes.
5. **gitdb.**
   - A Job `<name>-gitdb-migrate` (`gitdb-admin migrate up`), then the login roles' passwords (`gitdb-admin` does `node_<id>` itself).
   - The `NodeSet` `<name>-gitdb`; the router, reconciler and gitdb-operator Deployments, with their certificates, Services, PDBs, ServiceAccount and RBAC, as gitdb's chart has them. The routers start paused, and gitdb-operator unpauses them after the nodes roll.
   - A bootstrap Job, run once and idempotent:
     - `gitdb-admin bootstrap`;
     - the `forge` org and the `hagane` service account, with act-as and site-admin;
     - `gitdb issuer add --oidc https://<host> --audience gitdb --user-tokens --jwks-url https://<name>-authz.<ns>.svc:9444/.well-known/jwks.json --ca-file <internal CA>`. Tokens still carry `https://<host>`, but the routers fetch the keys from Hagane's issuer listener (`HAGANE_ISSUER_LISTEN`, TLS 1.3 with the authz certificate), so the public host doesn't have to resolve or hairpin inside the cluster.
   - The account's token and principal id go into the Secret `<name>-gitdb-forge`.
6. **Hagane's migrations.**
   - A Job `<name>-migrate-<version>` runs `hagane migrate`, as `hagane_owner`.
   - It then runs `hagane setup-roles --app-password-file … [--graph-login app=…:… …]`, which gives `hagane_app` and the graph logins their generated passwords, created or reset.
   - It is one Job per version, kept until the next succeeds, so a failed one stays visible. `Migrated` follows it.
7. **Secrets.** With Bao: `HAGANE_BAO_*`, and the token Secret mounted as `HAGANE_BAO_TOKEN_FILE`. Without: a Secret `<name>-secrets-key`, made once with `hagane secrets keygen`, as `HAGANE_SECRETS_KEY_FILE`, and `SecretsReady=False/DevelopmentKey`.
8. **Hagane.**
   - A Deployment `<name>` of `replicas` `hagane serve`:
     - `HAGANE_ADDR=:8080`;
     - `HAGANE_METRICS_LISTEN=:9090`, for the probes (liveness `/healthz`, readiness `/readyz`);
     - `HAGANE_AUTHZ_LISTEN=:9443`, with the internal CA's certificate;
     - `HAGANE_BASE_URL=https://<host>`;
     - `HAGANE_OPERATOR=forge-operator`;
     - the DSNs, Valkey, gitdb and object storage settings.
   - A config hash rolls it when any input Secret changes.
   - Services for HTTP and authz; the Ingress or HTTPRoute; a PDB when `replicas > 1`.
   - After the first ready pod, a Job runs `licence install` and `sync-gitdb-users`. The router's `authz_provider_addr` and `policy_hook_addr` point at the authz Service; the policy hook is turned on (`HAGANE_GITDB_POLICY_HOOK=1`) once the router answers.
9. **Search and the registry,** when on: the search StatefulSet with stable `HAGANE_SEARCH_NODE` names; the registry door's Deployment, distribution's Deployment, and the JWKS Secret it reads at start.
10. **Network policy.** Each of the above gets ingress from only its callers, as `desiredNetworkPoliciesFor` does for `Forge`:
    - the API from the ingress, the operator and metrics;
    - authz from the router;
    - the router from the API and the ingress (git, SSH);
    - the nodes from the router and from each other;
    - the databases from their roles' pods.

### Upgrades (U3)

An upgrade starts when `spec.version` or `spec.image` differs from `status.version`/`status.image`. The reconciler holds the running image, as `guardImage` does, until each step is done. Every step is a Job named for the target version, so a restart of the operator picks up where it was.

1. **Check.**
   - A Job `<name>-upgrade-check-<to>` runs the new image's `hagane upgrade check --json`. It has the install's full environment, plus `--allow-no-backup` when `upgrade.allowNoBackup` is set.
   - The operator reads its exit code and its JSON from the Job's log. The log is the one thing it reads from a pod, and only from that Job's pod.
   - It stores the plan and results in `status.upgrade`.
2. **Blocked** (exit 1).
   - `UpgradeBlocked=True`, with the blocking results' details as the message.
   - A `Warning` event; the old version keeps running.
   - The check runs again after each change to the resource and every 10 minutes. Some blocks clear by themselves, such as a missing backup cut or work in flight.
   - Downgrades and skipped releases are blocked by the check's version path, not by the operator.
3. **Maintenance plan** (exit 10) with `upgrade.maintenance: Deny`.
   - `UpgradeBlocked=True` with reason `MaintenanceNeeded`.
   - The annotation `hyperspike.io/allow-maintenance=<to>` lets it run once.
4. **gitdb, when its release changes.**
   - The migrate Job of gitdb's new release runs first.
   - Then the `NodeSet`'s `version` changes, and gitdb-operator rolls the nodes. The router and reconciler Deployments follow.
   - The operator waits for the `NodeSet`'s `currentVersion`.
   - gitdb keeps working with the Hagane release before its own, so Hagane is still the old release here.
5. **Maintenance on** (maintenance plan only). A Job runs `hagane maintenance on --drain <drain> --reason "upgrade to <to>" --wait` with the old image. `Upgrading=True` with reason `Draining`, then `ReadOnly`.
6. **Migrate.** The migrate Job of the new version, as at install.
7. **Roll.**
   - The Deployment's image changes; the search StatefulSet follows, then the registry.
   - The operator waits for each to be available, with the new image.
8. **Maintenance off** (maintenance plan only). A Job runs `hagane maintenance off`.
9. **Done.**
   - `status.version` and `image` change; `Upgrading` goes `False`.
   - A `Normal` event says the plan and how long it took.

If a step fails, the upgrade stops on it, with `Upgrading=True` and reason `Failed`:
- A failed migrate keeps the old pods, which still run: an expand migration doesn't break the old binary.
- A failed roll stays in maintenance, if it was in maintenance, rather than open writes on an unknown state.
- Retrying is deleting the failed Job. Rolling back is setting `version` back, which the check answers: only while no contract migration ran.

`Forge`'s `hyperspike.io/allow-image` has no equivalent. The check is the authority on whether an upgrade is safe, and its blocks name what to fix.

### Hagane-side changes

The operator needs these first, in the Hagane repo:

1. **A published image,** `ghcr.io/hyperspike/hagane:<version>` (`deploy/image`, `make image`). It has `hagane` only, on distroless as uid 65532, amd64 and arm64, `CGO_ENABLED=0`. It carries its release and `upgrades_from` by ldflags, as the demo image does. Also the CloudNativePG Postgres image (`make image-postgres`). Publishing and signing them is a release step; Hagane has no CI yet.
2. **`HAGANE_GITDB_CA_FILE`:** Hagane dials gitdb's API with the system roots or plaintext only, and the router's certificate here is from the internal CA.
3. **`hagane setup-roles`:** sets the login roles' passwords (`hagane_app` and the graph's) from files, idempotently. It does what `deploy/compose/setup.sh` does in SQL, so the operator's Job has no `psql`.
4. **`--json` on `hagane maintenance status`,** so the Jobs' outcomes don't depend on its text.
5. **`hagane upgrade check --summary-file`,** the plan and what didn't pass in at most 4 KiB, for the check pod's termination message; **`HAGANE_BAO_CA_FILE`;** and a **group-readable `HAGANE_SECRETS_KEY_FILE`** (0440, as a Secret mounts under `fsGroup`). Found missing while building H1 and H3; on Hagane's `driver-h0` branch, not yet its main.

Found missing while building H2 and H4; on Hagane's `driver-h0` branch, not yet its main:

6. **`hagane enterprise create <slug> [--name <name>]`,** a new install's first enterprise, safe to run again; only the test fixtures made one before, so `idp add` failed with `no enterprise`.
7. **`hagane idp set <slug>`,** changing a provider's client id, name, auto-provisioning or disabled, as the API does.
8. **`--out FILE` on `hagane registry-jwks`,** so the operator reads the JWKS from the termination message instead of the pod's log.

## Testing

- **envtest, as the other controllers:**
  - The install's resources and their order: the CNPG CRs, the `NodeSet`, the Jobs, the Deployment and the policies.
  - The dependency waits.
  - Status written once.
  - Each upgrade plan, driven by fake check Jobs that finish with exit 0, 10 or 1 and a JSON log.
  - A blocked upgrade holds the image; a maintenance plan with `Deny` waits for the annotation.
  - A failed step stops; an operator restart resumes from the Jobs.
- **Unit tests:** the check's JSON is parsed against the shape Hagane's `internal/upgrade` writes. A fixture is copied from Hagane, and a test in Hagane keeps the fixture current.
- **e2e on minikube,** by hand as the rest is:
  - an install with CNPG, valkey-operator, gitdb-operator and cert-manager;
  - a push over HTTPS and SSH;
  - an upgrade between two built images, one online and one with an `offline` migration.

## Phases

| | Repo | What |
|---|---|---|
| **H0** | hagane | The image, the CloudNativePG Postgres image, `HAGANE_GITDB_CA_FILE`, `setup-roles`, `maintenance status --json`. Built. |
| **H1** | forge-operator | The `Hagane` kind and its install: CNPG, Valkey, certificates, gitdb (`NodeSet`, router, reconciler, bootstrap), migrations, secrets, the Deployment, ingress or gateway, network policy, status. Built; see below for where it differs. |
| **H2** | forge-operator | Search nodes and the registry. Built; see below. |
| **H3** | forge-operator | Upgrades: the check, the plans, maintenance, gitdb first, and refusing a blocked one (U3). Built; see below. |
| **H4** | forge-operator | The code graph's database; SMTP, the licence, identity providers (`hagane idp add` from a Secret). Built; see below. |
| **Later** | both | Users, Orgs, Repos and Runners on Hagane, through its generated client. |

## As built in H1

H1 differs from the install above where building it showed the plan wouldn't work:

- **gitdb's migrator is `gitdb_migrator`, not `gitdb_owner`.** gitdb's migrations make `gitdb_owner` NOLOGIN; the login that migrates must be one with BYPASSRLS and CREATEROLE that owns the database. The Cluster's `postInitSQL` creates `gitdb_migrator` (and `gitdb_reconciler`, granted `pg_read_all_stats`, which needs the superuser), and the migrations find them there. No `DatabaseRole` manages a gitdb role: CloudNativePG would set back attributes the migrations and gitdb-operator give them.
- **`hagane_owner` is the Cluster's bootstrap owner,** with the password CloudNativePG writes to `<name>-db-app`, rather than a `DatabaseRole`; `postInitSQL` gives it CREATEROLE for `hagane_app`. Both migrators are granted `pg_create_restore_point` in the template and the app database.
- **The bootstrap is gitdb-admin, then the admin API.** No image has the `gitdb` CLI. The Job runs `gitdb-admin bootstrap` (a site admin `forge-operator`, its token for a day) and leaves the token as its termination message. The operator keeps it in `<name>-gitdb-root`, deletes the Job, makes the org, the account (act-as, site admin), the OIDC issuer and the account's token over the routers' HTTPS port, writes `<name>-gitdb-forge`, and deletes the root Secret. A conflict (409) counts as done, so a retry after a partial bootstrap goes through.
- **The routers get `authz_provider_addr` and `policy_hook_addr` only after the bootstrap.** Hagane can't start without its gitdb account, so routers that asked it first would never come up. `HAGANE_GITDB_POLICY_HOOK=1` is set from the start, since Hagane starts after that change.
- **`trustCertIssuer` is dropped.** `certIssuer` signs the internal CA as an intermediate when set; otherwise it is self-signed. The public certificate's issuer is `ingress.certificate` or `gateway.certificate`, as on `Woodpecker`.
- **The Postgres client CA is separate from the internal CA,** and always self-signed: CloudNativePG lets any certificate the client CA signs log in as its common name, so the CA that signs gitdb's service identities and Hagane's authz certificate can't be it.
- **No post-start Job.** `serve` installs `HAGANE_LICENCE_FILE` itself, at start and hourly, and a new install has no users for `sync-gitdb-users`.
- **The development key mounts as it is.** First an init container copied it to a 0600 file, because Hagane refused a group-readable key; Hagane now takes 0440, so the Secret mounts with `defaultMode` 0400, which the pod's `fsGroup` makes 0440, and the init container is gone.
- **Network policy is on, but the doors are open:** Hagane's HTTP port and the routers take traffic from anywhere, since the ingress controller's or the Gateway's pods are the cluster's to name. Authz takes only the routers; the nodes take the routers, the reconcilers and each other; Postgres and Valkey take the install's pods and their operators.
- **External SSH is left out:** the routers' Service is ClusterIP. `ssh.host` and `ssh.service` come later, with `HAGANE_GIT_SSH_URL`.

## As built in H3

H3 follows the upgrade steps above, with these choices:

- **The check's summary comes from the pod's termination message.** The Job runs `hagane upgrade check --json --summary-file /dev/termination-log`: the full report goes to the log, for people, and a summary of at most 4 KiB (the release, the plan, the results that didn't pass with blocks first, and how many were cut) to the termination message. The operator reads that and the exit code from the pod's status, and no pod log (first it read the log, with `pods/log`, before Hagane had `--summary-file`). With `terminationMessagePolicy: FallbackToLogsOnError`, a check that fails before writing leaves its log's tail there. A summary whose plan isn't its exit code, or a message that isn't one, blocks with reason `CheckFailed` and the message's last lines; results cut from the summary are counted in one more.
- **A Job whose pod never starts fails.** Any of the install's Jobs (the check, the window, a migration, the bootstrap) older than 10 minutes with no pod that started, because its image can't be pulled, it can't be scheduled, or no pod appeared, is annotated `hyperspike.io/stuck` with the pod's reason and given an `activeDeadlineSeconds`, so Kubernetes ends it, and counts as failed: a check that never ran blocks, any other step stops with the reason in its message. The reconciler wakes at each running Job's start deadline, since a pod in image-pull backoff changes nothing it watches.
- **The hold is in memory.** Until Hagane's migration may start (the check, gitdb's turn, the drain), the reconcile runs with the spec set back to `status.image` and `status.version`, and to `status.gitdbVersion` until gitdb's turn. Nothing is written to the spec. From `Migrating` the reconcile runs the new spec: H1's migrate Job for the new image runs, and `serve` stays on the old image until it succeeds, since the Deployment isn't touched before migration.
- **`status.image` changes only when an upgrade is done,** so that "every replica runs the new image and is available" (`rolledOut`: the Deployment observed, updated, available and no other replicas) decides the roll, not the first available pod.
- **Steps don't fail into a step of their own.** A failed Job leaves the upgrade at its step with `Upgrading=True`, reason `Failed`, naming the Job; deleting the Job runs it again. A Deployment past its progress deadline counts the same. Inside a window, nothing turns maintenance off until the roll is done.
- **`maintenance on` runs with the running image,** the release whose processes are up; **`maintenance off` with the new one,** the release that runs once the roll is done. An upgrade called off (the spec asking for what runs) turns off a window it turned on, with the running image.
- **Each check attempt is a Job of its own,** `<name>-upgrade-check-<target>-<attempt>`; a new attempt deletes the last one's. A blocked upgrade checks again after a change of generation or every 10 minutes; a `MaintenanceNeeded` one only after a change, or goes on when the annotation names the target.
- **`spec.upgrade.drainSeconds`,** an integer, not a Go duration (the API linter's rule); 600 by default.
- **`hagane maintenance status --json`** (on Hagane's `driver-h0` branch, not yet its main) isn't used: the `--wait` Job's success says the install is read-only.

## As built in H2

- **The search nodes are the API.** Hagane uses the index only in a process that is itself a node (`serve` with `HAGANE_SEARCH_DIR`); there is no client-only mode that asks nodes elsewhere. So `spec.search` runs `serve` as the StatefulSet `<name>-search`, `spec.search.nodes` pods (3 by default), and scales the Deployment to zero, rather than a StatefulSet beside the Deployment. The Services, the PDB and the network policy select every serving pod by `hyperspike.io/hagane-serve=true`, which both pod templates carry (a Deployment's selector can't change). Turning search on or off swaps one for the other, with the pods of one stopping while the other's start.
- **Node names and addresses from the pod.** `HAGANE_SEARCH_NODE` is the pod's name (stable in a StatefulSet), `HAGANE_SEARCH_LISTEN` is `:9500`, and `HAGANE_SEARCH_ADVERTISE` is `$(HAGANE_SEARCH_NODE).<name>-search.<ns>.svc:9500` through the headless Service, which publishes addresses before readiness, since a starting node claims shards and its peers dial it. Nodes find each other through Postgres, so the pods start in parallel.
- **One certificate for all nodes.** `<name>-search-ca` is self-signed and its Issuer signs only `<name>-search-tls`, for `*.<name>-search.<ns>.svc`, with both server and client auth, mounted by every node (`HAGANE_SEARCH_TLS_*`). It is never chained to `certIssuer`: Hagane takes any certificate the CA signs as a peer that may read every repo's issue ids.
- **Volumes from a claim template,** set when the StatefulSet is made and not changed after (Kubernetes refuses it). Removing `spec.search` deletes the StatefulSet and leaves its claims.
- **The registry's door is the server's pod running `hagane registry`,** without its authz listener and blob volume, as `<name>-registry`; serve has the same `HAGANE_REGISTRY_*` settings, since it answers `/v2/` too. The Ingress sends `/v2/` (prefix) and `/api/registry/token` (exact) on Hagane's host, and on `registry.host` when set, to the door; the HTTPRoute matches both paths on every hostname it has.
- **distribution's config is a Secret,** `<name>-distribution`, beside its generated `http.secret`, as JSON (which YAML reads), so the operator needs no ConfigMaps. Its image defaults to `registry:3.1.5`, the image Hagane's own registry tests run, on `--image-registry` when set.
- **The JWKS comes from the termination message.** The Job runs `hagane registry-jwks --out /dev/termination-log` (compact JSON, a few hundred bytes a key), and the operator reads it from the pod's status into `<name>-registry-jwks`, with when and by which image it was printed, and deletes the Job. It needs no `pods/log`. (First it read the pod's log, before Hagane had `--out`.) It prints again hourly and with each new image; distribution's pod template carries the hash of the JWKS and its config, so a change rolls it, in turn with a bucket and by replacement on a volume.
- **Bytes in the bucket or on a volume.** `registry.bucket` puts them in `spec.blobs`' bucket under `<prefix>/registry`, sets `HAGANE_REGISTRY_BUCKET_URL` so Hagane collects garbage while pushes go on, and disables redirects when `blobs.endpoint` is set; on a volume, distribution runs one replica and collecting is distribution's own `garbage-collect`, which isn't automated.
- **"Rolled after the API" means the upgrade waits for the nodes.** With search on, the nodes are the API, and their template changes with the Deployment's, so an upgrade's roll is done only when the Deployment (at zero) and then the StatefulSet have every replica on the new image and ready, with the StatefulSet's revisions equal, and then the registry's door.

## As built in H4

- **The graph's superuser steps are CloudNativePG's.** The `graph` extension is untrusted and `codeboard_graph_reader` must be BYPASSRLS, so neither can come from a migration that runs as an owner. The `codeboard` Database's `extensions` (vector, graph, pg_trgm) make the extensions, and the Cluster's managed roles make `codeboard_graph_reader` and the owner, `hagane_graph_owner` (LOGIN CREATEROLE, `inRoles: [codeboard_graph_reader]`, so the migrations may make it their functions' owner). Managed roles work on an existing Cluster, unlike `postInitSQL`. Turning the graph off drops them from the managed list, which leaves them in Postgres.
- **The graph's logins come from `setup-roles --graph-login`** in the migrate Job, which is named for the image and, with the graph on, `|graph` too, so turning the graph on migrates again. `--graph-login` is on Hagane's `driver-h0` branch, not yet its main. The embedding worker's login is left out: it needs a model.
- **The mail URL is a Secret of the operator's,** `<name>-smtp`, made from `smtp.user` and `smtp.password`, read through an optional reference, so Hagane starts without mail while they're missing. `skipVerify` is refused by CEL (Hagane has no such option); Gitea's mail fields aren't used.
- **The licence needed nothing new:** H1 already mounted it as `HAGANE_LICENCE_FILE`, which serve installs at start and hourly, and its Secret is in the pods' input hash.
- **The enterprise first, then the providers.** `spec.enterprise` (an immutable slug, needed with `identityProviders`) is made by `hagane enterprise create`, which changes nothing for one that exists; its slug goes to `status.enterprise`. The operator then keeps two hashes of each provider in `status.identityProviders`: of what Hagane keeps once added (issuer, Entra tenant, subject claim), and of what `idp set` changes (client id, name, auto-provisioning). A new slug runs `idp add`; an `idp add` that failed with SQLSTATE 23505 (from the termination message, its log's tail) counts as added, and `idp set` and `idp secret` then make it the spec's; changed settings run `idp set`, a changed secret `idp secret`; one gone from the spec is disabled with `idp set --disabled=true` and kept as disabled, and `--disabled=false` when it comes back; a changed issuer, tenant or claim is reported as `ChangedInSpec`. OIDC and Entra only: SAML needs its metadata as a file.

## Decided

Dan, 2026-12-27:
1. **forge-operator runs a gitdb-operator for each `Hagane`,** as gitdb's chart does, and applies the `NodeSet` CRD itself. (First proposed as installed by the user, as CNPG is; it can't be, because each gitdb-operator has its own database login.)
2. **One CNPG `Cluster` holds gitdb's database with Hagane's** by default; `gitdb.postgres` gives gitdb one of its own.
3. **The internal CA is one per `Hagane`,** chained to `certIssuer` when one is given (`trustCertIssuer` was dropped in H1).
4. **Every `Cluster` runs Hagane's own Postgres image** for CloudNativePG, so the code graph's extensions are there whenever `graph` is turned on.
