# Suspending a forge

`spec.suspend` stops every pod of a `Forge` and keeps its data. A forge that
isn't needed for a while, such as a trial, an idle team's forge, or one whose
bill is unpaid, then costs only its storage. Setting it back to `false`
brings the forge back as it was: the same repositories, database, users,
tokens and SSH host keys.

```sh
kubectl patch forge gitea --type merge -p '{"spec":{"suspend":true}}'
kubectl wait forge/gitea --for=condition=Suspended

kubectl patch forge gitea --type merge -p '{"spec":{"suspend":false}}'
kubectl wait forge/gitea --for=condition=Ready
```

## What stops, and in what order

The operator stops the forge before what it depends on, one step at a time:

1. **Work in the forge pod.** Backups and restores run in the pod's anvil
   sidecar, so the operator waits for a `Running` Backup, a `Pending` one
   while the pod is up to take it, and a restore that hasn't finished.
2. **The forge.** Its StatefulSet is scaled to no pods, and so are the
   Deployments of [the MCP server](mcp.md), [Anubis](bot-protection.md) and
   [the WAF](waf.md) with `placement: Deployment`. The WAF sidecar stops
   with the forge pod.
3. **Valkey**, with `spec.valkey`. The `Valkey` is annotated
   `hyperspike.io/hibernation: "on"`, and the Valkey operator stops its pods
   and keeps their volumes. It refuses when the data wouldn't survive (for
   example, persistence `none`); the forge is then suspended with Valkey
   still running, and the `Suspended` condition says why.
4. **Postgres.** A CloudNativePG `Cluster` is annotated
   `cnpg.io/hibernation: "on"`
   ([declarative hibernation](https://cloudnative-pg.io/documentation/current/declarative_hibernation/)).
   A Zalando `postgresql` is scaled to `numberOfInstances: 0`; its
   StatefulSet keeps the claims under the operator's default
   `persistent_volume_claim_retention_policy` (`when_scaled: retain`). If the
   Zalando operator sets `min_instances`, it won't scale below that, and the
   suspension waits on Postgres.

Resuming runs in the opposite order: the ordinary reconcile wakes Postgres and
Valkey and waits for both to be ready before it scales the forge back up, so
the forge doesn't start against a database that isn't there. `Ready` reports
each step as it would for a new forge (`DatabaseNotReady`, `CacheNotReady`,
`InstanceNotReady`), and changes made to the spec while suspended are applied
then.

## What's kept

- Every volume: the forge's `/data` claim and the database's and Valkey's.
- Every Secret: the admin credentials and API token, generated keys, the SSH
  host keys, the object storage keys.
- The Services, Ingress or HTTPRoute and TCPRoute, NetworkPolicies and
  certificates. DNS and TLS stay valid; requests get an error from the ingress
  controller or Gateway while nothing serves them.
- The object storage bucket and the backups in it.

Suspension saves compute, not storage: the claims keep their size.

## While suspended

- `Ready` is False with reason `Suspended`, and `kubectl get forge` shows it.
  `DatabaseReady`, `CacheReady`, `InstanceReady` and `MCPReady` are False
  with the same reason.
- `User`, `Org`, `Repo`, `MigrateRepo`, `OAuthApp` and the other kinds that
  live in the forge wait, as for any forge that isn't ready, with reason
  `GiteaNotReady`, and catch up once it resumes.
- Scheduled backups don't run. When the forge resumes, the latest run it
  missed is taken once. A Backup created while suspended stays `Pending`
  until then.
- **Runners and Woodpecker aren't stopped.** They use the forge through its
  API and keep their own pods; scale a `Runner` with `spec.replicas: 0` (or
  `kubectl scale runner`), and delete or scale a `Woodpecker` yourself.
