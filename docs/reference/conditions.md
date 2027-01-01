# Status conditions

Every kind reports a `Ready` condition, and some report more. Read them with
`kubectl describe`, or:

```sh
kubectl get forge gitea -o jsonpath='{range .status.conditions[*]}{.type}={.status} {.reason}: {.message}{"\n"}{end}'
```

Each condition carries `observedGeneration`: if it's lower than the
resource's `metadata.generation`, the controller hasn't caught up with your
last edit yet. The status reports the same for the resource as a whole in
`status.observedGeneration`, the generation the controller last reconciled;
`kubectl wait`, kstatus, Argo CD and Flux read it to tell whether the
conditions describe the current spec:

```sh
kubectl wait forge/gitea --for=jsonpath='{.status.observedGeneration}'="$(kubectl get forge gitea -o jsonpath='{.metadata.generation}')"
kubectl wait forge/gitea --for=condition=Ready
```

A deprecated `Gitea` reports its `Forge`'s status, observed at the `Gitea`'s
generation once the `Forge` has caught up with its own. When the `Forge` is
managed directly (`Migrated` reason `ForgeManagedDirectly`), edits to the `Gitea`
are observed but not applied: change the `Forge` instead.

## Forge

`Ready` follows the instance's start-up: database, then cache, then pod,
then API. Its reason is the first step still waiting, and `kubectl get forge`
shows it in the `REASON` column. Before anything is provisioned, the operators
the spec needs are checked in the order below; the first one missing is the
reason, and the `Forge` carries on within a minute of it being installed. A
missing Postgres or Valkey operator is also shown on `DatabaseReady` or
`CacheReady`, which return to `Provisioning` once it's installed. The
Prometheus operator and the Gateway API don't hold the `Forge` up: they're
reported on `MonitoringReady` and `GatewayReady`.

| Condition | Status | Reason | Meaning |
|-----------|--------|--------|---------|
| `Ready` | True | `Available` | Gitea's API answers. |
| | False | `Migrating` | A deprecated `Gitea` of the same name is moving its objects to this `Forge`; see [Moving from `Gitea` to `Forge`](../gitea/upgrading.md#moving-from-gitea-to-forge). |
| | False | `PostgresOperatorMissing` | The CRD of `spec.postgres.provider`'s operator isn't installed. |
| | False | `ValkeyOperatorMissing` | `spec.valkey` is set but the Valkey operator's CRD isn't installed. |
| | False | `CertManagerMissing` | `spec.tls` or `spec.ingress.certificate` is set but cert-manager's Certificate CRD isn't installed. |
| | False | `DatabaseNotReady` | Waiting for Postgres. |
| | False | `CacheNotReady` | Waiting for Valkey. |
| | False | `ConfigInvalid` | `config` or `configFrom` can't be applied; see `ConfigReady`. |
| | False | `InstanceNotReady` | Waiting for the Gitea pod. |
| | False | `APIUnavailable` | The pod is up but the API doesn't answer yet. |
| | False | `Suspending` | `spec.suspend` is set and the pods are stopping; the message says what it waits for. See [Suspending a forge](../gitea/suspend.md). |
| | False | `Suspended` | `spec.suspend` is set and every pod has stopped. |
| `DatabaseReady` | True / False | `Running` / `Provisioning`, `PostgresOperatorMissing` | The Postgres cluster. |
| `CacheReady` | True / False | `Running` / `Provisioning`, `ValkeyOperatorMissing` | Valkey, with `spec.valkey`. |
| `InstanceReady` | True / False | `PodReady` / `PodNotReady` | The Gitea pod. |
| `Suspended` | True / False | `Suspended` / `Suspending` | `spec.suspend`. Removed when the forge resumes. `DatabaseReady`, `CacheReady`, `InstanceReady` and `MCPReady` are False with reason `Suspended` while it holds. |
| `ApiToken` | True | `Provisioned` | The admin API token is in `<name>-admin`. |
| `ConfigReady` | True / False | `Applied` / `ConfigInvalid` | `config`, `configFrom` and `indexer`. False names the missing Secret or key; the pod keeps its last good settings. |
| `MailerReady` | True / False | `Configured` / `InvalidCredentials` | `spec.smtp`. False runs Gitea without mail until the Secret is fixed. |
| `SigningReady` | True / False | `Configured` / `SigningKeyInvalid` | `spec.signing`. True names the identity and key the forge signs with. False names the problem; the pod keeps signing with the key it has, or doesn't sign until there is one. |
| `MonitoringReady` | True / False | `Configured` / `PrometheusOperatorMissing` | `spec.prometheus`. False runs the forge and serves its metrics without ServiceMonitors until the Prometheus operator's CRD is installed. |
| `GatewayReady` | True / False | `Accepted` / `Pending`, `GatewayAPIMissing`, … | `spec.gateway`: certificate issued, routes and BackendTLSPolicy accepted. Other reasons come from the Gateway's own route status. |
| `ForgeVersionSupported` | True / False / Unknown | `Supported` / `UnsupportedVersion` / `UnknownVersion` | Whether `spec.image`'s tag is a supported release. Unknown for tags without a version, such as `latest`. |
| `BackupScheduled` | True / False | `Scheduled` / `InvalidSchedule` | `spec.backup.schedule`. |
| `Restored` | True / False | `Restored` / `Restoring`, or the failure | `spec.restore`. |

## Gitea (deprecated)

A `Gitea` carries its `Forge`'s conditions, and one of its own:

| Condition | Status | Reason | Meaning |
|-----------|--------|--------|---------|
| `Migrated` | True | `Mirrored` | The `Forge` runs the instance, and the `Gitea`'s spec is copied to it. |
| | True | `ForgeManagedDirectly` | Something other than the operator writes the `Forge`'s spec, so the `Gitea` is no longer read. Delete it. |

## User, Repo, Runner, OAuthApp

| Reason | Meaning |
|--------|---------|
| `Synced` (True) | Exists in the forge and matches the spec. |
| `GiteaNotFound` | No `Forge` with the name in `spec.instance`. Created when it appears. |
| `GiteaNotReady` | The instance isn't `Ready` yet. |
| `HaganeNotFound` | `spec.instance` has `kind: Hagane` and no `Hagane` has its name. |
| `HaganeNotReady` | The Hagane hasn't given the operator its credential yet. |
| `OwnerNotFound`, `OwnerNotReady` | `Repo`, `MigrateRepo`: the `User` or `Org` doesn't exist or isn't ready. |
| `OrgNotFound` | `Runner`: the `Org` doesn't exist. |
| `SyncFailed` | The last attempt failed; the message has the forge's error. Retried with backoff. |

## Hagane

A `Hagane` reports `Ready`, and `DatabaseReady`, `CacheReady`, `GitdbReady`,
`Migrated`, `InstanceReady` and `SecretsReady` for its parts (see
[Hagane](../resources/hagane.md)). `SigningReady` says whether gitdb signs
the commits and tags Hagane's API writes; `Ready` doesn't wait on it.

| Condition | Status | Reason | Meaning |
|-----------|--------|--------|---------|
| `SigningReady` | True | `Configured` | gitdb's nodes sign merges, squashes and web edits, and its routers list the key. The message names the format, the key (the Secret `<name>-signing-key`, or the Transit key) and its OpenPGP fingerprints; the public key is in the ConfigMap `<name>-signing-key-public`. |
| | False | `Progressing` | gitdb is configured to sign; its pods haven't all restarted with it yet. |
| | False | `Disabled` | `spec.signing.disabled`: API writes are unsigned. |
| | False | `NeedsOpenBao` | A `Cell` install on gitdb before 0.2.4 without `spec.secrets.bao` can't sign in OpenPGP (each node would give the file key its own creation time, so its own fingerprint): upgrade gitdb to 0.2.4, set `spec.secrets.bao`, or set `spec.signing.format: ssh`. API writes are unsigned. |
| | False | `TransitKeyMissing` | OpenBao has no Transit key `gitdb-signing`, and gitdb's token may not create it. Create it, of type `ed25519`. API writes are unsigned. |
| | False | `TransitUnavailable` | OpenBao didn't answer, refused the token, or its token or CA Secret is missing. Before Transit has ever answered, API writes are unsigned; after, gitdb goes on signing with it. |
| | False | `SigningKeyInvalid` | `<name>-signing-key` holds no usable key. Delete it to make a new one; the old key's commits then no longer verify against the ConfigMap. |

## HaganeRunnerScaleSet

| Reason | Meaning |
|--------|---------|
| `Synced` (True) | Following Hagane's demand for the scale set's labels. |
| `CredentialsUnavailable` | The token's Secret, or the CA's, can't be read. Retried when it changes. |
| `HaganeRefused` | Hagane answered 401, 403 or 404: the token can't manage the org's runners, or the org doesn't exist. |
| `RunnerPodsNotStarting` | Runner pods didn't start within `idleTimeoutMinutes` and were replaced. |
| `NotRegistered` | The scale set isn't registered with Hagane (see `Registered`), so it starts no pods. |
| `SyncFailed` | The last attempt failed; the message has the error. Retried with backoff. |

`Registered` is about the scale set's registration with Hagane, which splits demand across every registered scale set of the org:

| Reason | Meaning |
|--------|---------|
| `Registered` (True) | Registered as `status.scaleSetName`, and its lease renewed at every poll. |
| `NameTaken` | Another scaler holds the name for the org, with a live lease. Set `spec.scaleSetName`. |
| `RegistrationFailed` | Registering or renewing failed; retried at every poll. Hagane counts the scale set nothing once its lease runs out. |

`CredentialRotated` is about the scale set's Hagane token, which the operator rotates daily:

| Reason | Meaning |
|--------|---------|
| `Rotated` (True) | The token is the operator's and is rotated on time; the message says when it expires. |
| `RotationFailing` | Rotating failed (Hagane, or writing the Secret); retried every 5 minutes on the token it has. The message says when that expires. |
| `Superseded` | Someone else rotated the token and uses the new one; put that token in the Secret. |
| `NotRotatable` | The token isn't a bot's, so it can't rotate itself. |

## Org

| Condition | Reason | Meaning |
|-----------|--------|---------|
| `Ready` | as above | The org exists and matches the spec. |
| `TeamsSynced` | `MemberNotFound` | A team member doesn't exist in the forge yet; applied once they do. |
| | `UnknownUnit` | A team's `unitsMap` names a unit the forge doesn't have; that team is left unchanged. |

## Repo

Besides `Ready` (as above):

| Condition | Reason | Meaning |
|-----------|--------|---------|
| `AgentsAdmitted` | `Admitted` / `AgentNotFound`, `AgentNotAllowed`, `AgentOnOtherForge`, `RepoNotReady` | Whether every agent in `spec.agents` serves the Repo. Removed when it lists none. See [AI agents](../resources/agents.md#opting-in). |

## ForgeAgent

| Condition | Reason | Meaning |
|-----------|--------|---------|
| `Ready` | `Synced` | The home repository, its workflow and the forks are in place, and only the agent's Runners can take its jobs. |
| | `UserNotFound`, `OrgNotFound`, `RunnerNotFound`, `UserNotBot`, `TokenNotFound`, `RunnerNotAgent`, `RunnerNotInOrg`, `LabelInvalid`, `UserOnOtherForge`, `NotReady`, `HomeRepoNotReady`, `UnsandboxedRunners`, `Failed` | No task starts. See [conditions](../resources/agents.md#conditions). |

## MigrateRepo

| Condition | Reason | Meaning |
|-----------|--------|---------|
| `Ready` | `Migrated` | The repository exists. |
| | `MigrationFailed`, `OwnerNotFound`, `OwnerNotReady`, `InvalidOwner` | |
| `Synced` | `Synced` / `ImmutableFieldChanged` | Whether the repository matches the spec. `url` and `mirror` can't change after a migration; a change is reported here, and recreating the `MigrateRepo` migrates again. |

## Auth

Written by anvil in the instance's pod.

| Condition | Reason | Meaning |
|-----------|--------|---------|
| `Ready` | `Synced` | The login source exists and matches. |
| | `SecretError` | The client ID or secret can't be read. |
| | `SourceConflict` | A login source with this name exists and isn't OAuth2. |
| | `Unsupported` | The spec sets something this forge doesn't have, such as `externalIDClaim` on Forgejo. |
| | `DatabaseError`, `SyncFailed`, `DeleteFailed` | Writing to the forge's database failed. |
| `RestartPending` | `ProviderChanged` | Provider settings changed; the forge is restarting to load them. Removed once it has. |

## Backup

`Backup` reports `status.phase` (`Pending`, `Running`, `Completed`,
`Failed`) and `status.message` rather than conditions.
