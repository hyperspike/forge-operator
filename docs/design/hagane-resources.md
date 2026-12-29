# Users, Orgs, Repos and the rest on Hagane

Status: decided 2026-12-29 (Dan). Part of the Hagane PR (`feat/hagane`).

Today every kind but `Hagane` and `HaganeRunnerScaleSet` reaches its forge
through `spec.instance` (`api/v1/refs.go`): a `Gitea` by name, or a
`connection` to a Gitea or Forgejo API. Their controllers call Gitea's SDK
(about 60 methods, plus some raw `/api/v1` calls). Hagane's API is its own
(879 operations, `hagane/dist/openapi.yaml`); its Gitea-compatible API
(`/compat/gitea/api/v1`) covers only what Renovate, Argo CD, Flux and
Forgejo's release action call, so a `connection` to Hagane doesn't work.

This design maps the kinds onto Hagane where Hagane has the same thing,
and says so plainly where it doesn't.

## Choosing Hagane

`InstanceType` gets `kind`, `Gitea` (the default, as today) or `Hagane`:

```yaml
spec:
  instance:
    kind: Hagane
    name: hg
```

CEL refuses `kind: Hagane` with `connection` (a Hagane the operator doesn't
deploy is later). `OrgRef` and `UserRef` are unchanged: a Repo, Runner or
MigrateRepo follows its Org's or User's instance, as now.

## The operator's credential

Hagane has no site administrator and no sudo. Everything here is an
enterprise's: orgs are made in one (`POST /enterprises/{e}/orgs`), and its
owners may manage its orgs. So the operator acts as an **enterprise bot
that is an owner of `spec.enterprise`**, `forge-operator`.

- **Hagane change:** `hagane operator-token <enterprise> [--rotate]`, run
  as the schema owner like `hagane enterprise create`. It makes the bot
  (once), makes it an owner, mints a token (scoped to the enterprise, 30
  days), revokes the bot's earlier tokens after an overlap, audits it, and
  prints the token as the termination message.
- The operator runs it as a Job after `enterprise create`, keeps the token
  in `<name>-operator-token` (read only by the operator) and rotates it at
  20 days, as the runner scale sets' tokens rotate.
- A `Hagane` without `spec.enterprise` gets one made for it, with the
  Hagane's name as its slug (`hagane enterprise create <name>`), recorded
  in `status.enterprise` as a set one is. Setting `spec.enterprise` later
  to another slug is refused once Orgs exist on it: they live in the first.

## Code shape

- The controllers use Hagane's generated client,
  `github.com/hyperspike/hagane/client`, a module of its own in Hagane's
  repository (Dan, 2026-12-29: Hagane may be open-sourced). Until it is
  published, `go.mod` replaces it with a local checkout, as Hagane does
  gitdb. `internal/hagane.API` names it; the scale set's small hand-written
  client stays until it is moved over.
- Each controller resolves its instance first. On a `Hagane` it calls
  `reconcileOnHagane`, a path of its own in `<kind>_hagane.go`. The Gitea
  path isn't touched. They share the Kubernetes side (Secrets, conditions,
  finalizers, watches). An interface over both forges is not worth it now:
  the APIs differ in shape (teams' units against Hagane's roles, Gitea's
  sudo against Hagane's bots), and a common interface would be Gitea's.
- Tests run the controllers against a fake Hagane (`httptest`,
  `hagane_fake_test.go`) that answers with the status codes of Hagane's
  OpenAPI document. The token Secret's `url` points the client at it.

## Kind by kind

| Kind | On Hagane | Notes |
| --- | --- | --- |
| **Org** | Yes | `createOrganization` in the enterprise; `fullname` → its name, the only other field a Hagane org has. `description`, `website`, `location`, non-public `visibility` and `actions` (Hagane has secrets per repo only) are ignored, and the Ready message lists them. `teams` → teams by slug (the name lowered, other runs a hyphen), with their description and members under `memberPolicy`; units are ignored. A team's `idpGroup` (Hagane only) links it to a group an identity provider sent (`linkTeamIdpGroup`), whose members are then the team's; `members` must be left out, and a name two providers share needs `idpGroup.provider`. An `Owners` team isn't made: on Hagane only a person makes owners, with a passkey. `webhooks` → org webhooks in Gitea's format, Gitea's events mapped to Hagane's (`push` → `push.*`, `pull_request*` → `pull_request.*`, ...), matched through `status.webhooks[].haganeID`; a branch filter, a content type other than JSON, or an event Hagane lacks is an error. |
| **Repo** | Yes, an Org's | `createOrgRepository` (`auto_init`); `description`, `private`, `archived`, `default_branch`, `template`; `topics` → `replaceTopics`, keeping topics people added; `collaborators` → `setCollaborator` (Gitea's permissions are Hagane's roles); `teams` → `setTeamRepository` with the role of the Org team's permission (`owner` → `admin`); `deployKeys`, matched by title; `labels`; `webhooks` as the Org's; `push_mirror` → a push mirror; `actions` → repo secrets and variables. `branchProtections` → one repo ruleset each, named for the rule: deletion always, `non_fast_forward` unless force pushes are on, `pull_request` with the approval count unless pushes are on, `required_status_checks`, `required_signatures`, and the bypass lists as bypass actors; allowlists, the `blockOn...` flags and file patterns have no ruleset rule and are listed in the Ready message. `issue_labels`, `gitignores`, `license`, `readme`, `trust_model`, `settings` and `agents` are ignored, and listed. A User's Repo is `NotSupported`: Hagane's repositories belong to orgs. |
| **User** | Yes | `bot: true` → an enterprise bot (`createEnterpriseBot`), and `tokens` → its tokens, in Secrets as today. Gitea's scopes map to Hagane's (`write:repository` → `repo:read`, `repo:write`, `pulls:read`, `pulls:write`; `all` → every scope the bot has); one Hagane lacks is an error, and a Hagane scope (`actions:read`) passes as it is. A token lives at most 30 days, so it is replaced at 20 days at the latest, or `rotateAfterHours`, and the old one revoked after `gracePeriodMinutes`. A person (`bot: false`) is provisioned through SCIM (below). `admin`, `password`, `sourceId`, `sshkeys` and a person's `tokens` are ignored (owners are set with `hagane enterprise-owner`; a person's keys and tokens are their own). |
| **MigrateRepo** | Yes, into an Org | Hagane's org imports from GitHub, GitLab or Gitea/Forgejo when `service` names one and `authToken` is set: an import connection named for the MigrateRepo, `createImport` for the one repository, `startImport` and `finishImport` as its state moves, then the connection is deleted. Without a token, or for plain Git: a pull mirror, which a one-time migration deletes once its first sync is `ok`, and `mirror: true` keeps. A failed import is `MigrationFailed` and isn't retried. Deleting the MigrateRepo cancels an import and deletes the repository. Into a User: `NotSupported`. |
| **Runner** | No | `HaganeRunnerScaleSet` is Hagane's. A Runner on a Hagane is `NotSupported`, naming it. Its `agent` sandbox moved to the scale set: `spec.agent` (a RuntimeClass, `maxDurationMinutes`, egress to the Hagane, cluster DNS, the model gateway, `cidrs` and, on Cilium, `fqdns`), with `dockerInDocker: false`. The pod's deadline counts its idle wait, so an agent scale set recycles idle pods past `idleTimeout` even when `minRunners` needs them. |
| **Auth** | No | Login sources are the Hagane's `spec.identityProviders`, and a group sync is a team's `idpGroup`. `NotSupported`, naming them. |
| **OAuthApp** | No | Hagane has no OAuth apps for other services. `NotSupported`. |
| **Backup** | No | Hagane's backups are its own (`hagane backup`, base backups and drills). A `Backup` has no conditions, so one of a Hagane goes to phase `Failed` with a `NotSupported:` message, until a design maps them. |
| **ForgeAgent** | No | Hagane has agents of its own (agent tasks, WAG), which people create in Hagane. `NotSupported`. Hagane lets only users create agents, since an agent holds a role only as far as its human does, and the operator is a bot. |

`NotSupported` is `Ready=False` with reason `NotSupported` and a message
saying what to use instead. The resource is left alone, and its finalizer
is removed, so deleting it doesn't wait on a Gitea.

## People, through SCIM

Hagane's people come from the enterprise's identity providers; there are
no local accounts. The operator provisions a person as an identity
provider would, through `/scim/v2/Users`, with that provider's SCIM token:

- The provider is the Hagane's `spec.scimProvider` (a slug among
  `spec.identityProviders`), defaulting to the first of them. Without
  one, a person reports `Ready=False/NoIdentityProvider`.
- The operator mints its own token with a Job, `hagane scim-token <slug>
  --holder forge-operator`, once the provider is in, and keeps it in
  `<name>-scim-token` (`ScimTokenReady`). A SCIM token has a holder
  (Hagane migration 00731): minting retires only the same holder's earlier
  tokens, so the IdP's own token keeps working. SCIM tokens don't expire,
  so it isn't rotated; deleting the Secret mints another.
- The User becomes a SCIM user: `userName` the User's name, `externalId`
  its `loginName`, which is required (`LoginNameRequired`) and must be the
  person's subject at the provider, or their sign-in won't find the
  account; `emails` from `email`, `displayName` from `fullName`, `active`
  true. Its id is kept in `status.scimID`. Deleting the User deactivates it
  (`active: false`), as an IdP's deprovisioning does, rather than erasing
  a person.
- A person the operator didn't make (found by `externalId`, without the
  User's `status.scimID`) is never adopted or deactivated:
  `Ready=False/ManagedByIdentityProvider`.
- The person signs in through that provider; the User only makes the
  account exist first, so Orgs and teams can name them before their first
  sign-in.

## Adoption and deletion

As on Gitea: a resource adopts an org, repo or bot of its name that exists,
and deleting the resource deletes it unless the kind's existing deletion
policy says to keep it. The enterprise and its owners are never deleted.

## Phases

| Phase | Repo | What |
| --- | --- | --- |
| **R1** | Hagane | `hagane operator-token`, migration 00730 (an enterprise bot may create orgs), and the `client` module. Built on branch `operator-token`. |
| **R2** | forge-operator | `instance.kind`; the default enterprise; the token Job and rotation; `NotSupported` for Runner, Auth, OAuthApp, Backup and ForgeAgent. Built. |
| **R3** | forge-operator | Org, with teams and webhooks. Built. |
| **R4** | forge-operator | Repo. Built. |
| **R5** | forge-operator, Hagane | Users: bots and their tokens, people through SCIM (Hagane 00731, holder tokens, `scim-token --holder --out`); MigrateRepo; teams' `idpGroup`; the agent sandbox on `HaganeRunnerScaleSet`. Built. |

## Decided (Dan, 2026-12-29)

1. The operator's credential is an enterprise-owner bot, not a narrower
   role.
2. People are provisioned through SCIM, not refused.
3. A Hagane without `spec.enterprise` gets one named after it.
4. A person's User needs `loginName`, the IdP subject, sent as the SCIM
   `externalId`; SCIM tokens get a holder, and the operator manages only
   the people it made.
5. Runner and Auth stay `NotSupported`; Runner's agent sandbox moves to
   `HaganeRunnerScaleSet`, and a team's `idpGroup` covers Auth's group
   sync.
6. ForgeAgent stays `NotSupported` on a Hagane: an agent acts for the
   person who made it, and the operator isn't one.
