# forge-operator documentation

forge-operator runs [Gitea](https://about.gitea.com) and
[Forgejo](https://forgejo.org) on Kubernetes, and manages the users,
organizations, repositories, runners and login sources inside them as
Kubernetes resources.

![How the kinds refer to each other](img/resources.png)

## Start here

- [Getting started](getting-started.md): a working Gitea on a local cluster,
  with a user, an org and a repository, in about fifteen minutes.
- [Installation](installation.md): installing the operator with Helm or the
  release bundle, its prerequisites, the manager's flags, upgrading and
  uninstalling.
- [Verifying releases](signing.md): what each release signs or attests, and
  how to check images, the chart and `install.yaml`.
- [How it works](architecture.md): the operator, the anvil sidecar, what a
  `Forge` creates, and how status is reported.

## Running an instance

| Guide | Covers |
|-------|--------|
| [Exposing Gitea](gitea/exposing.md) | Ingress, Gateway API, TLS, SSH, OpenShift Routes |
| [Database and cache](gitea/database.md) | Zalando or CloudNativePG Postgres, Valkey, volume sizes |
| [Forge settings](gitea/configuration.md) | `app.ini` passthrough, settings from Secrets, mail, search indexers |
| [Pods and scheduling](gitea/pods.md) | Resources, node placement, image pull secrets, ServiceAccount annotations |
| [Security](gitea/security.md) | Rootless pods, NetworkPolicies, credentials and their rotation |
| [Bot protection](gitea/bot-protection.md) | `spec.botProtection.anubis`: a proof-of-work challenge in front of the web UI, for AI scrapers |
| [Web application firewall](gitea/waf.md) | `spec.waf`: Coraza and the OWASP Core Rule Set in front of the forge, tuned for git, the API and code in issues |
| [Object storage](object-storage/README.md) | S3, GCS, Azure, Rook (Ceph RGW) and Backblaze B2 buckets, and the cloud permissions the operator needs |
| [Backup and restore](gitea/backup-restore.md) | Scheduled and on-demand backups, restoring into a new instance |
| [Monitoring](gitea/monitoring.md) | ServiceMonitors for Gitea, anvil, Postgres and Valkey, the operator's own metrics, Grafana dashboards and alerts |
| [Forgejo](gitea/forgejo.md) | Running Forgejo, and where it differs from Gitea |
| [MCP server](gitea/mcp.md) | `spec.mcp`: gitea-mcp next to the forge, for agents' tools, with no stored token |
| [AI agents](gitea/agents.md) | A `ForgeAgent`, its bot, an agent runner and a model gateway (agentgateway or LiteLLM) that turn labelled issues into pull requests |
| [Suspending](gitea/suspend.md) | `spec.suspend`: stopping every pod and keeping the data, and resuming |
| [Upgrading](gitea/upgrading.md) | Upgrading the forge and the operator, and moving from `Gitea` to `Forge` |

## Managing what's inside

| Guide | Kinds |
|-------|-------|
| [Users and access tokens](resources/users.md) | `User` |
| [Organizations and teams](resources/orgs.md) | `Org` |
| [Repositories](resources/repos.md) | `Repo`, `MigrateRepo` |
| [Actions secrets and variables](resources/actions.md) | `Repo`, `Org` and `User` `spec.actions` |
| [Actions runners](resources/runners.md) | `Runner` |
| [AI agents](resources/agents.md) | `ForgeAgent`, `Repo` `spec.agents` |
| [Runners for Hagane](resources/hagane-runner-scale-set.md) | `HaganeRunnerScaleSet` |
| [Single sign-on](resources/auth.md): Keycloak, authentik, Zitadel, Entra ID, Google, Okta, Auth0, GitLab, GitHub and other OIDC/OAuth2 providers | `Auth` |
| [Woodpecker CI](resources/woodpecker.md) | `Woodpecker`, `WoodpeckerAgent` |
| [Hagane](resources/hagane.md) | `Hagane`: the forge with its gitdb, Postgres and Valkey |
| [OAuth2 applications](resources/oauthapps.md) | `OAuthApp` |
| [External instances](resources/external.md) | `instance.connection` on `User`, `Org`, `Runner` and `OAuthApp` |

## Reference

- [API reference](reference/api.md): every field of every kind, generated
  from `api/v1`.
- [Status conditions](reference/conditions.md): what each condition and
  reason means.
- [Troubleshooting](troubleshooting.md): finding out why something isn't
  ready.
- [Development](development.md): building, testing and running the operator
  from source.

Diagrams are in [`img/`](img), generated as draw.io files and PNGs by
[`hack/diagrams/generate.py`](../hack/diagrams/generate.py) (`make docs-diagrams`).

Examples of every kind are in [`config/samples`](../config/samples).
