# Runners for Hagane

A `HaganeRunnerScaleSet` runs Actions runners for an org (or one
repository) on Hagane, one pod per job. The operator
polls Hagane's demand for the scale set's labels, and starts a runner pod
for each job queued, up to `maxRunners`. Each pod runs a single job and
exits. Hagane makes each pod's runner just in time, so the pod gets only
that runner's own credential. No registration token reaches a pod.

The operator doesn't deploy Hagane: it reaches the instance at `url`.

```yaml
apiVersion: hyperspike.io/v1
kind: HaganeRunnerScaleSet
metadata:
  name: acme-linux
  namespace: ci
spec:
  url: https://hagane.example.com
  credentialsSecretRef:
    name: hagane-runners
    key: token
  org: acme
  # repository: widgets     # only this repository's jobs
  # class: Agent            # agent runners: only bots' and agents' runs
  labels:
  - ubuntu-latest:docker://node:24-bookworm
  - linux:docker://node:24-bookworm
  minRunners: 0             # runners kept waiting for a job; default 0
  maxRunners: 10            # default 10
  pollIntervalSeconds: 15   # default 15
  idleTimeoutMinutes: 5     # default 5
  template:                 # optional: the runner pods' template
    spec:
      nodeSelector:
        kubernetes.io/arch: amd64
      containers:
      - name: runner
        resources:
          requests: {cpu: "2", memory: 4Gi}
```

## The token

`credentialsSecretRef` names a Hagane token that can manage the org's
runners and nothing else:

1. In Hagane, make a bot in the org and give it `org.runners.write`.
2. Mint it a token with the scope `org:runners`, or `repo:runners` for a
   `repository` scale set.
3. Put the token in the Secret:

```sh
kubectl -n ci create secret generic hagane-runners --from-literal=token="$TOKEN"
```

Nobody rotates it after that. The operator does:

- When it finds a token it didn't make, such as the one you just put
  there, it rotates it at once, so the token a person handled stops
  working.
- Then it rotates it every day. Each new token lives 30 days, or less if
  the org's token policy says so.
- Each rotation writes the new token back to the same key of the Secret,
  then has Hagane revoke the old one. Hagane audits both
  (`runner.scaler.token.rotated` and `.revoked`). If the operator stops
  between the two, the old token expires within the hour anyway, and the
  operator finishes the revocation when it starts again: the Secret's
  `hyperspike.io/hagane-token-*` annotations record where it got to.

The rotation doesn't depend on the operator running. Beside each scale set
the operator makes a CronJob, `<name>-hagane-token-rotation`, that runs
once a day, at a minute of the day fixed by the scale set's name, with the
operator's own image (`/manager rotate-hagane-token`). Its ServiceAccount,
Role and RoleBinding, of the same name, may only read and update the one
Secret. It does what the operator does, so if the operator is stopped or
crashing, the token still rotates. When both are running, the operator
usually gets there first and the CronJob finds nothing due. They never both
rotate: a rotation first claims the Secret with the
`hyperspike.io/hagane-token-rotating` annotation, written against the
Secret's resourceVersion, and whoever loses backs off. A claim lapses after
10 minutes, so one whose holder died doesn't block the next. The operator
finds its image from its own pod; set `--operator-image` (or
`OPERATOR_IMAGE`) if it can't read the pod, or it logs that scale sets get
no CronJob, and then only the operator rotates.

The operator must be able to update the Secret. Don't let a GitOps tool or
an external secret store reset it, or the operator's tokens are replaced
by an old one.

If a rotation fails, the scale set keeps working on the token it has and
retries every 5 minutes. It shows the failure about 29 days before the
token expires:

- the `CredentialRotated` condition turns False, with the reason, the
  error and when the token expires (`kubectl get hrss -o wide` shows the
  expiry too);
- a `CredentialRotationFailed` warning event;
- `forge_operator_hagane_credential_rotation_failures_total` counts the
  failures, and `forge_operator_hagane_credential_expiry_timestamp_seconds`
  is the expiry. The alerts `HaganeCredentialRotationFailing` and
  `HaganeCredentialExpiringSoon` (7 days left) fire on them;
- a failed Job of the rotation CronJob, whose log says why.

Only a bot's token rotates. A person's token gives `NotRotatable`.

The runner pods never see this token.

If Hagane's certificate isn't publicly trusted, `caSecretRef` names a key
holding its PEM CA. Both the operator and the runner pods trust it.

## SPIFFE

In place of `credentialsSecretRef`, a scale set can authenticate with a
JWT-SVID from the operator's own Workload API. Then there is no Secret, no
rotation and no CronJob:

```yaml
spec:
  url: https://hg.forge.svc:8443
  haganeRef: {name: hg}     # a Hagane with spec.spiffe, in this namespace
  spiffe: {}
```

With `haganeRef`, the operator makes the scale set's bot,
`scaler-<namespace>-<name>`. The bot is an owner of the org, but Hagane
lets its SVIDs do only what `org:runners` gives (`repo:runners` with
`repository`). The operator binds the bot to
`spiffe://<td>/forge-operator/scaleset/<namespace>/<name>`, registers that
ID for its own pod, and deletes the bot with the scale set. Without a
`haganeRef`, set `spiffe.id` to an ID your issuer gives the operator's
pod, and make and bind the bot yourself. `spiffe.audience` defaults to
the Hagane's audience, or to `url`'s origin.

The operator refuses an ID that isn't the scale set's own: one under
`/forge-operator/` outside `/forge-operator/scaleset/<namespace>/`, any
Hagane's operator ID, or an ID its Workload API doesn't give it.
`status.credential` says `SPIFFE` or `Token`. Moving a scale set from a
token to `spiffe` deletes its CronJob. Moving it back deletes its bot.

## How it scales

On each poll, the operator:

1. asks Hagane how many of the scope's jobs a runner with the scale set's
   labels could take now (`queued`);
2. starts pods until `queued + minRunners` of them are starting or
   waiting, without passing `maxRunners`;
3. removes pods that have ended, with their runners;
4. removes waiting pods older than `idleTimeoutMinutes` that the demand
   no longer needs, oldest first.

Hagane removes a runner only while it's idle. A runner that took a job
just before the operator removes it keeps its pod and finishes the job.

Jobs that are queued but held, by a concurrency group or by a deployment
waiting for approval, start no pods. They're shown in `status.heldJobs`.

A pod still Pending after `idleTimeoutMinutes` (unschedulable, or unable
to pull its image) is replaced. `Ready` turns False with reason
`RunnerPodsNotStarting` until a pod starts.

### Registration, and scale sets whose labels overlap

Two scale sets can fit the same job, such as one with `linux` and one with
`linux` and `gpu` for a job that asks only for `linux`. So the operator
registers each scale set with Hagane, as `namespace/name` (or
`spec.scaleSetName`), with its class and labels, and asks for that scale
set's share of the demand. Hagane counts each job for one live registered
scale set of the org only, whichever operator or cluster runs it, the most
specific:

1. a repository's scale set before the org's;
2. then the one with the fewest labels, so the `gpu` scale set doesn't
   start a GPU pod for a job any runner could take;
3. then the lowest name, for scale sets just as specific.

`status.cededJobs` counts the jobs a scale set's labels fit that another
one is counted for. The split decides only which scale set starts a pod. A
runner still takes any job its labels fit, the oldest first.

The registration holds a lease, four polls long and at least two minutes,
which the operator renews at every poll (`status.leaseExpiresAt`). If the
operator stops, the lease runs out: Hagane then counts the scale set's
jobs for the others, and the scale set's own runners are left to finish.
The token rotation CronJob doesn't renew it. While Hagane is in
maintenance the lease holds without being renewed. Deleting the scale set
deregisters it at once.

`Registered` says how this went:

- `Registered` (True): the scale set is registered and its lease renewed.
- `NameTaken`: another scaler, such as another cluster's operator,
  registered the same name for the same org, and its lease is live. The
  scale set starts no pods, since it would count that one's jobs. Set
  `spec.scaleSetName` to register it under another name.
- `RegistrationFailed`: Hagane couldn't be asked. A scale set already
  registered goes on until its lease runs out, when Hagane counts it
  nothing.

## The runner pods

Each pod runs `data.forgejo.org/forgejo/runner:13.3.0` as
`forgejo-runner one-job --wait`, with the pod's runner credential and
labels. With `dockerInDocker` (the default), a privileged Docker daemon
runs beside it as a native sidecar, for jobs' containers. With
`dockerInDocker: false`, the template gives the runner a Docker host, or
the labels run jobs on the runner itself (`name:host`).

The runner uses Hagane's cache. Its own cache is off, and `ACTIONS_CACHE_URL`
points at `<url>/api/actions/`, so Hagane's cache scopes apply.

In `template`, a container named `runner` is the runner. The operator sets
its command, and also its image when the template gives none. It adds the
token, the configuration and the data volume. The template's other
containers, volumes, node selectors and resources are kept as they are.

## What the operator creates

| Object | Name | Purpose |
|--------|------|---------|
| Pod | `<name>-<5 characters>` | One runner, for one job |
| Secret | `<pod>-token` | The pod's runner credential; owned by the pod |
| ConfigMap | `<name>-hagane-runner-config` | forgejo-runner's `config.yaml` |

Deleting the scale set deregisters it and removes its runners from Hagane, and its pods with
it.

## Status

`status.queuedJobs`, `heldJobs` and `runningJobs` are Hagane's demand for
the labels as of the last poll, with the jobs another scale set is counted
for left out (`cededJobs`). `credentialExpiresAt` and `credentialRotatedAt`
are the token's. `activeRunners` and `idleRunners` count the
scale set's pods. `Ready` is False with reason:

- `CredentialsUnavailable` when the token's Secret can't be read;
- `HaganeRefused` when Hagane refuses the token (401, 403 or 404);
- `RunnerPodsNotStarting` as above.

`CredentialRotated` is True while the token rotates on time, and False
with reason:

- `RotationFailing` when Hagane, or writing the Secret, failed;
- `Superseded` when someone else rotated the token and is using the new
  one: put that token in the Secret;
- `NotRotatable` when the token isn't a bot's.
