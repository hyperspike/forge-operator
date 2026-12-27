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

The operator reads the Secret on every poll, so a rotated token is used at
once. Hagane's bot tokens expire within 30 days, so rotate it before then.
The runner pods never see this token.

If Hagane's certificate isn't publicly trusted, `caSecretRef` names a key
holding its PEM CA. Both the operator and the runner pods trust it.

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

Two scale sets whose labels both match a job each count it. Give each
scale set labels of its own.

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

Deleting the scale set removes its runners from Hagane, and its pods with
it.

## Status

`status.queuedJobs`, `heldJobs` and `runningJobs` are Hagane's demand for
the labels as of the last poll. `activeRunners` and `idleRunners` count the
scale set's pods. `Ready` is False with reason:

- `CredentialsUnavailable` when the token's Secret can't be read;
- `HaganeRefused` when Hagane refuses the token (401, 403 or 404);
- `RunnerPodsNotStarting` as above.
