# Design: managed Keycloak and authentik clients, and deprovisioning

Status: proposed ([#909](https://github.com/hyperspike/forge-operator/issues/909), [#910](https://github.com/hyperspike/forge-operator/issues/910), [#911](https://github.com/hyperspike/forge-operator/issues/911); spike [#908](https://github.com/hyperspike/forge-operator/issues/908))

## Summary

An `IdentityProvider` holds an admin connection to a Keycloak realm or an authentik instance. An `Auth` that references one needs no hand-made client: the operator registers the OIDC client at the provider, with the forge's redirect URI, the groups claim and the scopes, and keeps the client in step with the `Auth`. With the same connection, anvil checks the source's users against the provider between sign-ins. It disables people the provider has removed or disabled, revokes their credentials, and applies group changes to teams without waiting for their next sign-in.

```yaml
apiVersion: hyperspike.io/v1
kind: IdentityProvider
metadata:
  name: corp
  namespace: git
spec:
  keycloak:
    url: https://sso.example.com
    realm: corp
    credentials: {name: keycloak-forge-admin}   # client-id, client-secret
---
apiVersion: hyperspike.io/v1
kind: Auth
metadata:
  name: corp-sso
  namespace: git
spec:
  instance: {name: gitea}
  provider: openidConnect
  identityProviderRef: {name: corp}             # no clientID, clientSecret or autoDiscoveryURL
  groupClaimName: groups
  groupTeamMap:
    platform-eng: {platform: [Developers]}
  lifecycle:
    deprovision: Disable
    syncGroups: true
```

## Background

- **Today an `Auth` is generic OIDC.** The guides in `docs/resources/sso/` have the user create the client by hand, copy its ID and secret into a Secret, and add the groups mapper. Anvil then writes the login source into the forge's database (`docs/resources/auth.md`, "How it's applied").
- **The forge syncs a user only when they sign in.** Someone removed or disabled at the provider keeps their account, access tokens, SSH keys, OAuth2 grants and sessions, and stays in every team group sync put them in. The auth guide already documents the team half of this: "a person removed from a group at the provider stays in the team until their next sign-in". For a code forge this is the bigger security gap. Git over SSH and PATs never touch the provider.
- **Keycloak.** The official operator's `KeycloakRealmImport` creates a realm once and never updates it, so it can't manage a client over time. The Admin REST API can, authenticated as a service-account client that holds realm-management roles. By default the `sub` claim is the user's ID, so a user can be looked up from the ID the forge stored at sign-in.
- **authentik.** It has no CRDs, and blueprints are files mounted into authentik's own pods, so the operator can't ship one. The REST API (`/api/v3/`) with a service account's token can manage everything. By default an OAuth2 provider's `sub` is a *hash* of the user's ID, which can't be looked up. The provider's subject mode must be `user_uuid` (or `user_username`) for deprovisioning to work.
- **Dynamic client registration** (RFC 7591) isn't a common path. authentik doesn't implement it, and Keycloak's version needs an initial access token per registration and can't add protocol mappers. Each provider gets its own API client instead, as object storage does (`internal/client/object_*.go`).
- **The forge records the link.** Gitea and Forgejo keep each OAuth2 sign-in in `external_login_user` (`external_id` is the `sub`, plus `login_source_id` and `user_id`). Anvil already reads and writes the forge's database. The Gitea admin API can set `prohibit_login`, but it can't delete another user's access tokens or OAuth2 grants.
- **LDAP stays out.** This builds on the OIDC-only `Auth`.

## Goals

1. Creating an `Auth` with an `identityProviderRef` gives a working login source with no steps at the provider.
2. A person disabled or deleted at the provider loses all access to the forge within one sync interval: web, API, git over HTTP and SSH, Actions secrets they could read through a PAT.
3. Group membership changes at the provider reach teams, admin and restricted status within one sync interval.
4. Nothing is ever disabled because the provider was unreachable, slow or misconfigured.

## Non-goals

- Deleting forge users. Repositories, issues and history stay; deleting is a human decision.
- Managing the realm or the authentik instance itself (flows, users, password policies). The operator registers its client and reads users and groups, nothing more.
- Creating provider groups from `Org` teams. That's a possible later phase (see "Later").
- SCIM. authentik can push users and groups to a SCIM endpoint, and Keycloak can't without an extension. Polling covers both providers with one design. A SCIM receiver in anvil could come later for authentik, to cut the latency to seconds.
- Other providers. Zitadel, Okta and Entra ID have admin APIs too. The interface below leaves room for them, but this design covers two.

## Design

### `IdentityProvider`

A namespaced kind, in the forge's namespace like `Auth`. It holds the admin connection, so `Auth`s don't each repeat a powerful credential, and so the people who may create `Auth`s don't need to read it.

```go
type IdentityProviderSpec struct {
    // Exactly one of keycloak, authentik (CEL).
    Keycloak  *KeycloakProvider
    Authentik *AuthentikProvider
    // caBundle verifies the provider's certificate, for a private CA.
    CABundle *corev1.SecretKeySelector
}

type KeycloakProvider struct {
    URL   string // base URL, e.g. https://sso.example.com (no /realms/...)
    Realm string
    // credentials is a Secret with client-id and client-secret of a
    // confidential client with service accounts enabled, in the same realm.
    Credentials corev1.LocalObjectReference
}

type AuthentikProvider struct {
    URL string
    // token is a service account's API token.
    Token corev1.SecretKeySelector
    // authorizationFlow and invalidationFlow are flow slugs. Defaults are
    // authentik's default-provider-authorization-implicit-consent and
    // default-provider-invalidation-flow.
    AuthorizationFlow string
    InvalidationFlow  string
    // signingKey is the name of the certificate-key pair that signs tokens.
    // Defaults to "authentik Self-signed Certificate".
    SigningKey string
}
```

**Status:** `Ready`, plus `issuer` (the discovery document's issuer). The reconciler checks Ready by authenticating and making one call per permission it needs. A missing permission is reported by name, e.g. `Ready=False, reason=MissingPermission, message="view-users"`, so a half-working credential fails at setup and not at the first sync.

**Least privilege.** The docs give the exact grants:

- **Keycloak:** a confidential client with *Service accounts roles* only, and from `realm-management`: `manage-clients` (to create and update its clients), `view-users` and `query-groups` (for sync). It doesn't get `manage-users`: anvil disables people in the forge, not in Keycloak. `manage-clients` covers every client in the realm, which is Keycloak's granularity. Fine-grained admin permissions (Keycloak 26.2+) can narrow it to clients the service account created; the guide shows both.
- **authentik:** a service account with RBAC permissions to add, change and delete OAuth2 providers and applications, plus view users and groups. Object permissions can narrow change and delete to the objects it created.

A Secret change triggers a reconcile through `secret_refs.go`, like every other reference. As a new CRD, `IdentityProvider` goes in `internal/crds/apply.go`'s `resourceNames` and in `owned` in the CSV base.

### `Auth` with a provider reference

New fields:

- `identityProviderRef` (`LocalObjectReference`). With it set, `clientID`, `clientSecret`, `autoDiscoveryURL`, `customURLs` and `externalIDClaim` must be unset (CEL), and `clientID` and `clientSecret` become optional. `externalIDClaim` is excluded because the sync looks users up by `external_id`, which must then be the `sub` the operator configured at the provider.
- `access.groups` (optional) limits who may sign in **at the provider**: a Keycloak client policy, or an authentik policy binding on the application. Unlike `requiredClaimValue` it stops the user before they reach the forge, and the provider shows the denial.
- `lifecycle` (see [Sync](#sync-deprovisioning-and-groups)).

The operator's `AuthReconciler`, a stub today, gets the provisioning work. Anvil still writes the login source.

1. Read the `IdentityProvider` and the `Forge`, and compute the redirect URI `https://<host>/user/oauth2/<Auth name>/callback`. The host comes from `spec.ingress.host` or `spec.gateway.host`. A Forge with neither gets `Auth` condition `ClientRegistered=False, reason=NoExternalHost`.
2. Find the client by its marker. Each client created is tagged with the Auth's UID: a Keycloak client attribute `forge-operator.hyperspike.io/auth-uid`, and an authentik application's `meta_description` plus an operator-owned slug `forge-<namespace>-<name>`. A client or slug that exists without the marker is never adopted, changed or deleted. Instead it's `ClientRegistered=False, reason=ClientConflict`, like `SourceConflict` for login sources.
3. Create or update the client so that it matches the spec:
   - **Keycloak:** a confidential `openid-connect` client, standard flow on, and direct grants, implicit and device flows off. Exact `redirectUris`, `webOrigins` set to the host, and `post.logout.redirect.uris`. A `oidc-group-membership-mapper` on the claim `groupClaimName` (full path off). If `sshPublicKeyClaim` is set, a user-attribute mapper. Optional scopes match `scopes`.
   - **authentik:** an OAuth2 provider (confidential, strict redirect URI, signing key, `sub_mode: user_uuid`, scope mappings for `scopes`) and an application bound to it. authentik's `profile` mapping already carries `groups`. A different `groupClaimName` gets an operator-owned scope mapping.
4. Write the client ID and secret to a Secret `<auth>-oidc`, owned by the `Auth`. Status records `clientSecretRef` and `discoveryURL`. Anvil reads them from status when the spec has none. It watches that Secret as it does a user's, so the existing restart-on-change path applies.
5. On deletion, a finalizer deletes the client (Keycloak) or the application and provider (authentik), and only ones carrying this Auth's marker. If the provider is unreachable, deletion waits and reports it. An annotation `hyperspike.io/orphan-client: "true"` skips deletion of the client.

The redirect URI and mappers are owned by the `Auth`, as login-source fields are today: a change made by hand at the provider is put back at the next reconcile. The reconciler watches the `Forge` (`instance_watch.go`) so that a host change updates the redirect URI. There's no polling of the provider for drift. It's re-checked on each reconcile and on the controller's resync.

**Client secret rotation** is on demand, not on a schedule. The forge reads provider settings only at start, so every rotation restarts the forge pod (anvil's `RestartPending`), and a weekly restart is a poor trade. Setting the annotation `hyperspike.io/rotate-client-secret` to a new value regenerates the secret at the provider, updates the Secret and clears nothing else. Keycloak's secret-rotation policy keeps the old secret valid for a grace period, which covers the restart. With authentik the old secret stops working at once, so the forge is briefly unable to complete sign-ins until it restarts. The docs say so.

### Sync: deprovisioning and groups

```yaml
lifecycle:
  deprovision: Report     # Off | Report | Disable
  syncGroups: true
  interval: 15m           # 5m to 24h
  maxDisablePerSync: 10   # or a percentage, "5%"
  revokeOwned: false      # also delete deploy keys, webhooks and push mirrors on the user's own repositories
  exclude: [breakglass]   # usernames the sync never touches
```

Defaults: `deprovision: Report` and `syncGroups: false` when `identityProviderRef` is set. Nothing changes in the forge until someone asks for it, but the report shows what would.

Anvil runs the sync, because it already has the forge's database and the `Auth` watch, and revoking credentials needs the database (see Background). It reads the `IdentityProvider` and its Secret through the API server, as it reads client Secrets today. A forge with `replicas > 1` runs several anvils, and anvil runs without leader election today. The sync takes a `coordination.k8s.io` Lease named `<forge>-anvil-idp-sync`, so one anvil runs each pass. The rest of anvil stays as it is.

Each pass, per `Auth`:

1. List the source's users from the forge: rows of `external_login_user` with this `login_source_id`, joined to `user`. Skip forge admins whose admin status didn't come from `adminGroup`, and skip anyone the `Auth`'s `lifecycle.exclude` usernames list names (break-glass accounts).
2. Look each `external_id` up at the provider. This is a batch where the API allows it: Keycloak `GET /admin/realms/{realm}/users?briefRepresentation=true` paged, and authentik `GET /api/v3/core/users/?include_groups=true` paged, both matched by ID locally. For realms of tens of thousands, pages are fetched until every forge user is matched.
3. Classify each user:
   - **Active:** found and enabled.
   - **Gone:** a definite answer that the user doesn't exist (absent from a complete listing, or a 404 on a direct lookup).
   - **Disabled:** found with `enabled: false` (Keycloak) or `is_active: false` (authentik).
   - **Unknown:** anything else, such as a timeout, a 5xx, a partial page or a 401. This aborts the pass. Unknown never leads to an action.
4. **Circuit breaker.** If Gone plus Disabled exceeds `maxDisablePerSync`, nobody is disabled. The pass sets `Auth` condition `DeprovisionHeld=True` with the count and emits one event. An admin raises the limit or fixes the provider, and the next pass acts. This is what stops a wrong realm, a wiped test instance or a changed subject mode from locking everyone out.
5. **Disable** (when `deprovision: Disable`), per user, in one transaction:
   - set `prohibit_login`. The [spike](#spike-what-prohibit_login-stops-908) showed this stops every path that authenticates *as the user*, including existing web sessions;
   - delete the user's access tokens and OAuth2 grants. On Gitea 1.27 and Forgejo 17 a refresh token still mints access tokens after `prohibit_login`. Those tokens are refused while the user is prohibited, but they would work again after a re-enable;
   - reset the runner registration tokens of every scope where the user could read them: their own, each org they own or administer, each repository they administer, and the instance's if they were a site admin. Registration tokens can be reused, and `prohibit_login` doesn't stop them from registering new runners. The operator's `Runner`s request a fresh token on every registration, so a reset doesn't affect them;
   - disable the user's own runners (`owner_id` is the user), which keep fetching jobs, with the secrets of the user's repositories, until something stops them. Gitea has `is_disabled`. Forgejo 17 has no such flag, so there anvil soft-deletes them (`deleted`), and a re-enabled user registers them again;
   - remove the user from the teams `groupTeamMap` maps, if `groupTeamMapRemoval` is set;
   - leave SSH and GPG keys in place, because `prohibit_login` also refuses SSH with the user's keys. That way an admin who re-enables the user doesn't have to collect keys again.

   Some access the user set up isn't tied to the user in the forge's database: deploy keys, org- and repository-level runners, webhooks and push mirrors. The spike showed deploy keys keep read and write access, and runners keep taking jobs. Anvil doesn't delete these from shared scopes, because it can't tell who created them and they may be the team's automation. Instead it lists them in `status.lifecycle.review`, per disabled user: those in the user's own repositories, and those in scopes the user administered. On Gitea 28 it narrows the list with the audit log, which records who added a deploy key, webhook or push mirror (runners have no audit event). On Forgejo it lists everything in those scopes. With `lifecycle.revokeOwned: true`, anvil also deletes the deploy keys, webhooks and push mirrors of repositories the user owns, and disables their runners.

   Anvil records each user it disabled, with the reason, in a ConfigMap `<auth>-deprovisioned` owned by the `Auth`. It doesn't modify the forge's schema.
6. **Re-enable.** A user anvil disabled who is Active again has `prohibit_login` cleared, and is dropped from the record. Tokens, registration tokens and runners aren't restored. Users disabled by hand in the forge aren't in the record, so anvil never re-enables them.
7. **Groups** (when `syncGroups`). For Active users, read their groups from the same listing (or `GET users/{id}/groups` on Keycloak) and apply `groupTeamMap`, `adminGroup` and `restrictedGroup` exactly as a sign-in would. The forge's own group sync code is what anvil calls (the backend interface gets a method for it), so the rules can't drift from what sign-in does.

**Report mode** runs steps 1 to 4 and writes the would-be actions to `status.lifecycle`: counts plus the first 20 usernames, `lastSyncTime`, `nextSyncTime`. One event is emitted when the set changes. Metrics: `anvil_idp_sync_users{state}`, `anvil_idp_sync_duration_seconds`, `anvil_idp_sync_errors_total{reason}`.

**Network.** The forge pod already reaches the provider for OIDC discovery and token exchange. Today's forge NetworkPolicy has no egress rules, and if one is added later it must admit the provider. The operator needs egress to the provider too, for client registration. The installation docs list it with the cloud APIs.

### Docs

- `docs/resources/identity-providers.md`: the `IdentityProvider` kind, the exact Keycloak and authentik grants, and the conditions.
- `docs/resources/auth.md`: `identityProviderRef`, `access`, `lifecycle`, and the deprovisioning safety rules. The "Teams and group sync" section changes, since `syncGroups` lifts its limitation.
- `docs/resources/sso/keycloak.md` and `authentik.md`: each starts with "Managed client (recommended)" and keeps the manual steps below it. The authentik guide warns that manual clients need subject mode `user_uuid` for `lifecycle`.

## Testing

- **Unit:** each provider client against recorded HTTP fixtures, and the classifier and circuit breaker as table tests. The Unknown→abort rule gets its own cases: timeouts, 5xx on page 3 of 5, 401.
- **Integration** (`test/integration`, testcontainers): Keycloak (`quay.io/keycloak/keycloak`, `start-dev`, which publishes arm64) and authentik (server, worker, Postgres) bootstrapped with a service account holding only the documented grants. The suite registers a client, signs a user in through the forge, disables them at the provider, and checks that anvil's pass sets `prohibit_login` and removes the user's tokens. It also re-enables them, and deletes the `Auth` to check that only the marked client is deleted. Running it with the least-privilege service account is what checks the docs' grants.
- **Anvil integration** for the database half on both backends, as the Auth tests do today, with schemas from the Gitea and Forgejo images.
- **e2e:** one Keycloak flow on minikube, sign-in through the browser-less OIDC test helper.

## Spike: what `prohibit_login` stops ([#908](https://github.com/hyperspike/forge-operator/issues/908))

On 2026-12-19 a script ran against `gitea/gitea:28.5.0-rootless`, `gitea/gitea:1.27.3-rootless` and `codeberg.org/forgejo/forgejo:17.0.4-rootless` (sqlite, built-in SSH). It gave a user every kind of access, then set `prohibit_login` through the admin API (`PATCH /admin/users/{name}`, as an admin) and tried each access again. The access was: a web session, a password, a PAT, an OAuth2 grant, an SSH key, a private repository with an LFS object, a package, a user- and an org-level runner, and a write deploy key.

**Stopped on all three**, with no restart, for everything that authenticates as the user:

| Path | Response after `prohibit_login` |
|---|---|
| Existing web session (settings, repo pages, raw files, archives) | the "prohibited" or "suspended" page, status 200 |
| New password sign-in | refused |
| API with a PAT (header or basic), password or OAuth2 access token | 403, or 401 for the password |
| Git over HTTP with a PAT or password: clone, fetch, push | refused |
| LFS batch API with a PAT | refused |
| Git over SSH with the user's key | refused |
| Package upload, container registry push | 401 |

`is_active=false` isn't needed. Every path that `is_active` guards also checks `prohibit_login`.

**Differences between forges:**

- **OAuth2 refresh.** On Gitea 1.27.3 and Forgejo 17.0.4 a refresh token still returns new tokens, though the API refuses them while the user is prohibited. Gitea 28 refuses the refresh (`invalid_grant`, "user is not allowed to sign in"). Deleting grants, as the Disable step does, covers all three.
- **Registry token.** On Gitea 1.27.3 and Forgejo 17.0.4, `/v2/token` still issues a registry token for a PAT, and `/v2/` accepts it. Every registry operation is refused (`reqPackageAccess`), so it grants nothing. Gitea 28 refuses the token.
- **Forgejo 17** requires password basic auth to add SSH keys (`reqBasicOrRevProxyAuth`). This doesn't affect anvil, which writes to the database.

**Not stopped on any of the three**, because none of these authenticate as the user:

| Path | After `prohibit_login` |
|---|---|
| Runners the user registered (user- and org-level) | keep fetching jobs |
| Registration tokens the user saw | still register new runners (tokens can be reused, and registration checks only that the owner exists) |
| Deploy keys the user added | still read and push over SSH |

From the source, not tested: the user's webhooks and push mirrors keep sending repository events and content to wherever they point.

The forge records no creator for deploy keys, runners, registration tokens or webhooks: `owner_id` is the scope, not the person. Gitea 28's audit log does record who added a deploy key, webhook or push mirror, but has no event for runners. Forgejo has no audit log (see [anvil and Forgejo audit](anvil-forgejo-audit.md)). The Disable step above is shaped by these results.

## Phases

1. `IdentityProvider` for Keycloak, and client provisioning in `AuthReconciler`, with docs.
2. Sync in anvil for Keycloak: `Report`, then `Disable`, then `syncGroups`.
3. authentik for both.
4. Later: `Org` teams creating provider groups (`Org.spec.teams[].identityProviderGroup`), so `groupTeamMap` can be derived instead of written. Also a SCIM receiver in anvil for authentik's push.

## Open questions

- **Cluster-scoped connections.** Should `IdentityProvider` also exist as a cluster-scoped `ClusterIdentityProvider`, for one realm shared by forges in many namespaces? It's useful, but the credential then lives in the operator's namespace and any namespace can use it. Start namespaced, and add the cluster kind if it's asked for.
- **Back-channel logout.** Keycloak can call a client's back-channel logout URL when a session ends. Neither forge implements one. Anvil could, and end the user's forge sessions at once, but that needs a route to anvil from the provider. Leave it out unless the polling interval proves too slow.
