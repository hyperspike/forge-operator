# AI agents

This guide sets up an AI agent that picks up issues labelled `agent`,
writes the change in a sandbox, and opens a pull request as a bot. One
[`ForgeAgent`](../resources/agents.md) ties together:

- a [bot `User`](../resources/users.md#bots), whose tokens the forge's
  admin mints and which nobody can sign in to;
- an [agent `Runner`](../resources/runners.md#agent-runners), whose job
  pods get a RuntimeClass, a deadline and default-deny egress;
- an `Org` of its own, where the operator keeps the agent's home
  repository and a fork of each repository it works on;
- a model gateway, which holds the model provider's key so that job pods
  never see it.

A repository opts in by naming the agent in its `Repo`'s `spec.agents`.

When the forge runs an [MCP server](mcp.md) (`spec.mcp`), the agent's job
reads the issue and opens the pull request through it, with the bot's
token, and the agent can use the forge's tools too. Without it, the job
calls the forge's API.

## How it fits together

An agent runner limits what a job can reach. It doesn't limit what the bot
can make *other* runners do. A bot that can push to a repository can push a
workflow, or a change to a script that existing CI runs, and that code runs
on whatever runner serves the repository, with the repository's and its
org's Actions secrets. A job's automatic token can push to its own
repository, too. Both escapes were reproduced on Gitea and Forgejo
([details](../design/software-factory-agent.md#security-keeping-the-agent-in-its-sandbox)).

So the agent works across three repositories, and never has write access
to the one you care about:

| Repository | Example | Owner | The bot's access | Actions |
|---|---|---|---|---|
| **The main repository** | `platform/api` | your team | read | as you have it |
| **The fork** | `triage-agent/platform-api` | the agent's org | write | off |
| **The home repository** | `triage-agent/agent` | the agent's org | none | on, served only by the agent runner |

1. Someone with write access labels an issue `agent` on the main
   repository. Only people with write access can label issues.
2. The operator sees it within a minute, or at once through the
   repository's webhook when its webhook server is on. It claims the issue
   by creating the branch `agent-issue-<n>` in the fork, and starts the
   home repository's workflow with the repository and the issue's number.
3. The job, on the agent runner, clones the main repository and runs the
   agent, which reads the issue from a file and commits its change. The
   agent reaches the model through the gateway, and the policy stops it
   from reaching anything else.
4. The job pushes the branch to the fork and opens a pull request as the
   bot.
5. The bot is a restricted user, so the forge holds the pull request's CI
   until a person approves it, as it does for every fork pull request
   from a restricted user. Fork pull requests get no secrets.

Why these choices:

- **The job runs in the home repository.** The job's automatic token can
  write only to the repository the job runs in. In the home repository
  that's harmless, because only the operator can push to its default
  branch. In the main repository, it could push a branch whose workflows
  run with secrets.
- **The agent has an org of its own.** A job gets its owner's Actions
  secrets, so an org shared with other repositories would hand the agent
  theirs.
- **The operator owns the forks,** and turns Actions off in each, so
  pushes to a fork start no workflows there.
- **The issue's text never reaches a command line.** The operator passes
  only the repository and the issue's number, the workflow checks both,
  and the agent reads the issue from a file.

## Before you start

- **The forge.** Gitea 1.26.2 or later, or Forgejo 17 or later, which the
  operator's gitea-runner needs. On Forgejo, agent runners need
  `mode: Persistent`. On Forgejo 16 and later, a bot's
  tokens are minted with the admin token. Gitea uses the password in the
  `<forge>-admin` Secret instead, so a Gitea reached through
  `instance.connection` needs the connection's
  [`adminPasswordSecretRef`](../resources/external.md) for bots
  ([`AdminPasswordRequired`](../resources/users.md#bots)).
- **No forge-wide runner with the agent's label.** A runner registered to
  the whole forge (`spec.instance`, or one added by hand in the site
  administration) could take the agent's jobs outside the sandbox. The
  operator checks, and holds the agent with `UnsandboxedRunners` while one
  can; give the agent a label of its own.
- **The operator as the forge's site admin.** It lists the forge's
  runners, forks repositories into the agent's org, and writes the home
  repository's workflow as the admin. A forge reached through
  `instance.connection` with an org owner's token can't run agents.
- **Cilium**, ideally. Without it, the policy can't allow host names,
  such as package mirrors (`egress.fqdns`), or filter DNS, and a `Forge`
  behind a Gateway needs `networkPolicy.ingressFrom`. See
  [agent runners](../resources/runners.md#agent-runners).
- **A RuntimeClass** such as gVisor or Kata, ideally, so that a job that
  escapes its container doesn't land on the node.
- **An agent image** with the agent CLI, `bash`, `git`, `curl` and `jq`.
  The examples run [Claude Code](https://code.claude.com) (`claude`). Any
  CLI that takes a prompt and an API base URL works the same way.
- **A model provider key**, for the gateway.

The examples use three namespaces: `forge` holds a `Forge` named `forge`,
`agents` holds the agent's resources, and `ai` holds the gateway.

## The model gateway

The gateway runs in its own namespace. The Runner refuses a gateway in its
own namespace (`ModelGatewayInRunnerNamespace`), because the runner's
ServiceAccount can exec into pods there and read the key. Job pods call the
gateway without a credential of their own, so a NetworkPolicy on the
gateway decides who can call it. Without one, any pod in the cluster could
spend your model budget.

Both recipes start from the same key Secret and policy:

```yaml
apiVersion: v1
kind: Namespace
metadata:
  name: ai
---
apiVersion: v1
kind: Secret
metadata:
  name: anthropic
  namespace: ai
stringData:
  ANTHROPIC_API_KEY: sk-ant-...
---
# Only the agent runner's job pods may call the gateway.
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: gateway-from-agent-jobs
  namespace: ai
spec:
  podSelector:
    matchLabels: {app: model-gateway}
  policyTypes: [Ingress]
  ingress:
  - from:
    - namespaceSelector:
        matchLabels: {kubernetes.io/metadata.name: agents}
      podSelector:
        matchLabels: {hyperspike.io/runner-job: "true"}
    ports:
    - port: 4000
```

Agent runners label their job pods `hyperspike.io/runner-job: "true"` and
`hyperspike.io/runner: <runner>`. Anyone who can create pods in `agents`
can set those labels, so keep that namespace for the agent.

Any gateway that speaks the provider's API works, if it adds the key and
passes requests through. For Claude Code, it must serve the Anthropic
Messages API (`/v1/messages`), stream responses without buffering them,
and forward the `anthropic-version` and `anthropic-beta` headers.

### agentgateway

[agentgateway](https://agentgateway.dev) 1.8 in standalone mode, with its
LLM configuration:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: agentgateway
  namespace: ai
data:
  config.yaml: |
    llm:
      models:
      - name: "claude-*"
        provider: anthropic
        params:
          apiKey: "$ANTHROPIC_API_KEY"
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: agentgateway
  namespace: ai
spec:
  selector:
    matchLabels: {app: model-gateway}
  template:
    metadata:
      labels: {app: model-gateway}
    spec:
      containers:
      - name: agentgateway
        image: cr.agentgateway.dev/agentgateway:v1.8.1
        args: ["-f", "/config/config.yaml"]
        envFrom:
        - secretRef: {name: anthropic}
        ports:
        - containerPort: 4000
        volumeMounts:
        - {name: config, mountPath: /config}
      volumes:
      - name: config
        configMap: {name: agentgateway}
---
apiVersion: v1
kind: Service
metadata:
  name: agentgateway
  namespace: ai
spec:
  selector: {app: model-gateway}
  ports:
  - port: 4000
```

`name` matches the model the client asks for, so `claude-*` passes Claude
Code's model names through unchanged. agentgateway also has a Kubernetes
mode, configured through Gateway API resources (`AgentgatewayBackend` and
`HTTPRoute`) instead of a file. The Runner only needs a Service with a
selector, so either mode works.

#### Caller identity on Forgejo

agentgateway can tell callers apart by the job's Actions ID token. It
checks the token against Forgejo's keys, removes it before calling the
provider, and can log its claims:

```yaml
llm:
  policies:
    jwtAuth:
      mode: optional        # strict refuses requests without a token
      issuer: https://git.example.com/api/actions   # ROOT_URL plus api/actions
      audiences: [agentgateway]
      jwks:
        # The issuer is only matched as a string, so the keys can come
        # from the forge's Service when the gateway can't reach ROOT_URL.
        url: http://forge.forge.svc/api/actions/.well-known/keys
frontendPolicies:
  accessLog:
    add:
      forge.repository: jwt.repository
      forge.run_id: jwt.run_id
      forge.workflow_ref: jwt.workflow_ref
```

If the Forge has a NetworkPolicy, let the gateway's pods in through
`networkPolicy.ingressFrom`, or it can't fetch the keys.

The job turns ID tokens on with `enable-openid-connect: true` on the job
or workflow; Forgejo ignores `permissions: id-token: write`. A token lasts
an hour (`[actions] ID_TOKEN_EXPIRATION_TIME`), so a longer job must fetch
another.

gitea-runner 6.1 doesn't set `ACTIONS_ID_TOKEN_REQUEST_URL` or
`ACTIONS_ID_TOKEN_REQUEST_TOKEN` for Forgejo's jobs: it reads Gitea's
names for them, and Forgejo sends them under others
([#996](https://github.com/hyperspike/forge-operator/issues/996)). Until
gitea-runner reads Forgejo's names, the job builds the request itself. The
request token is the job's runtime token, `ACTIONS_RUNTIME_TOKEN`, and the
URL is `<server_url>/api/actions/_apis/pipelines/workflows/<run_id>/idtoken`:

```yaml
jobs:
  agent:
    runs-on: agent
    enable-openid-connect: true
    steps:
    - run: |
        url="$GITHUB_SERVER_URL/api/actions/_apis/pipelines/workflows/$GITHUB_RUN_ID/idtoken?audience=agentgateway"
        token=$(curl -sf -H "Authorization: Bearer $ACTIONS_RUNTIME_TOKEN" "$url" | jq -r .value)
        ANTHROPIC_AUTH_TOKEN="$token" ANTHROPIC_BASE_URL="$MODEL_GATEWAY_URL" claude -p "..."
```

This works only while Forgejo still sends the runtime token under its old
name, `gitea_runtime_token`, which Forgejo marks for removal after Forgejo
19. gitea-runner would then pass the job's automatic token as
`ACTIONS_RUNTIME_TOKEN`, and that token can't fetch ID tokens.

The ForgeAgent's workflow doesn't fetch a token, and the operator sets back
changes to it, so this is for workflows you write for an agent Runner.

### LiteLLM

[LiteLLM](https://docs.litellm.ai)'s proxy, sending every model name to
Anthropic:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: litellm
  namespace: ai
data:
  config.yaml: |
    model_list:
    - model_name: "*"
      litellm_params:
        model: "anthropic/*"
        api_key: os.environ/ANTHROPIC_API_KEY
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: litellm
  namespace: ai
spec:
  selector:
    matchLabels: {app: model-gateway}
  template:
    metadata:
      labels: {app: model-gateway}
    spec:
      containers:
      - name: litellm
        image: ghcr.io/berriai/litellm:<version>   # pin a release
        args: ["--config", "/config/config.yaml"]
        envFrom:
        - secretRef: {name: anthropic}
        ports:
        - containerPort: 4000
        volumeMounts:
        - {name: config, mountPath: /config}
      volumes:
      - name: config
        configMap: {name: litellm}
---
apiVersion: v1
kind: Service
metadata:
  name: litellm
  namespace: ai
spec:
  selector: {app: model-gateway}
  ports:
  - port: 4000
```

This config sets no `master_key`, so LiteLLM doesn't ask callers for a key,
and the NetworkPolicy above decides who can call it. With a `master_key`
set, every caller would need it, and job pods would hold a credential
again. To limit spending per agent, give each agent a gateway of its own,
or use LiteLLM's budgets, which need its database.

## The agent

### 1. The bot

```yaml
apiVersion: hyperspike.io/v1
kind: User
metadata:
  name: triage-bot
  namespace: agents
spec:
  instance: {name: forge, namespace: forge}
  bot: true
  email: triage-bot@noreply.forge.example.com   # an address nobody reads
  tokens:
  - name: agent
    scopes: ["write:repository", "read:issue"]
    rotateAfterHours: 24
    gracePeriodMinutes: 90         # longer than a job can run
```

The token is written to the Secret `triage-bot-agent-token`. It is the
agent's identity: whatever the agent runs can use it, so it gets only what
the job needs. `write:repository` lets the bot push to its fork and open
pull requests, and `read:issue` lets it read issues. A rotated token stays
valid for `gracePeriodMinutes`, longer than the Runner's
`maxDurationMinutes`, so a job that started before a rotation can still
push. Don't limit it to repositories: the forks are made after it.

The bot is a restricted user, so it sees only the repositories it is given,
even public ones. See [bots](../resources/users.md#bots).

### 2. The agent's org and runner

```yaml
apiVersion: hyperspike.io/v1
kind: Org
metadata:
  name: triage-agent
  namespace: agents
spec:
  instance: {name: forge, namespace: forge}
  visibility: private
---
apiVersion: hyperspike.io/v1
kind: Runner
metadata:
  name: triage
  namespace: agents
spec:
  org: {name: triage-agent}
  backend: Kubernetes
  mode: Ephemeral                  # Persistent on Forgejo
  labels: ["triage:kubernetes://ghcr.io/acme/agent-tools:1.0"]
  agent:
    runtimeClassName: gvisor
    maxDurationMinutes: 60
    egress:
      modelGateway: {name: agentgateway, namespace: ai, port: 4000}   # or litellm
      # fqdns:                     # Cilium only: what the agent may fetch
      # - {host: proxy.golang.org}
```

Don't give the org Actions secrets, other runners or other repositories:
its jobs would get them, and the operator holds the agent while another
runner is registered to the org. Job pods get `MODEL_GATEWAY_URL`
(`http://agentgateway.ai.svc:4000`), and can reach the forge, the gateway,
cluster DNS and the hosts you list. With `spec.mcp` on the forge they also
get `FORGE_MCP_URL` and can reach its MCP server; a forge with a private
CA puts it at `FORGE_CA_CERT` and in `NODE_EXTRA_CA_CERTS`.

Without `fqdns`, the agent can't download dependencies, so it can't run
tests that need them. Allow the mirrors it needs, or bake the dependencies
into the agent image.

### 3. The ForgeAgent

```yaml
apiVersion: hyperspike.io/v1
kind: ForgeAgent
metadata:
  name: triage
  namespace: agents
spec:
  orgRef: {name: triage-agent}
  userRef: {name: triage-bot}
  token: agent
  runnerRef: {name: triage}
  command: ["claude", "-p", "--dangerously-skip-permissions"]
  triggers:
  - issueLabel: agent
  # Repos in other namespaces may opt in when their namespace is selected.
  allowedRepos:
    from: Selector
    namespaceSelector: {matchLabels: {agents: triage}}
```

The operator makes the home repository `triage-agent/agent`, as a `Repo`
named `triage-home` that the ForgeAgent owns: private, with Actions on,
the bot's token as the `BOT_TOKEN` secret, the agent's settings as Actions
variables, and `main` writable only by the operator. It writes the
workflow there, `.gitea/workflows/forgeagent.yml`, and sets back any
change to it. The job runs on the Runner's first label (`triage`), or on
`spec.label`.

`command` runs in a clone of the repository, with the prompt as its last
argument. The default prompt asks the agent to resolve the issue in the
file `AGENT_ISSUE_FILE` names, run the tests and commit its work; set
`spec.prompt` for another. The command also gets `AGENT_REPO`,
`AGENT_ISSUE`, `FORGE_URL` and `FORGE_TOKEN` (the bot's token), and
`MODEL_GATEWAY_URL` and `FORGE_MCP_URL` from the Runner.

The ForgeAgent is `Ready` once the home repository, its workflow and the
forks are in place and no runner outside its sandbox can take its jobs
([conditions](../resources/agents.md#conditions)).

### 4. Opting a repository in

Name the agent in the repository's `Repo`, and add the label:

```yaml
apiVersion: hyperspike.io/v1
kind: Repo
metadata:
  name: api
  namespace: platform              # labelled agents: triage
spec:
  org: {name: platform}
  agents:
  - {name: triage, namespace: agents}
  labels:
  - name: agent
    color: "#5319e7"
    description: Ask the agent to work on this issue
```

The Repo's `AgentsAdmitted` condition says whether the agent admits it:
by default an agent admits only Repos in its own namespace. Once it does,
the operator gives the bot read access to the repository, beside
`spec.collaborators`, forks it into the agent's org as
`triage-agent/platform-api` (`<owner>-<name>`) with Actions off, and
gives the bot write access to the fork.

To opt out, remove the agent from `spec.agents`. The operator takes the
bot's access away and deletes the fork, unless a pull request from it is
still open: then it keeps the fork, with the reason `ForkHasOpenPRs`,
until the pull requests close.

### 5. Trying it

Label an issue `agent` in `platform/api`. Within a minute:

- The ForgeAgent's `status.dispatched` goes up, and an event says which
  issue it started on (`kubectl describe forgeagent -n agents triage`).
- A branch `agent-issue-<n>` appears in `triage-agent/platform-api`.
- The home repository's Actions show a run of `forgeagent`, on a pod in
  `agents` with the RuntimeClass you set.
- A pull request from `triage-agent:agent-issue-<n>` opens on
  `platform/api`, by `triage-bot`, and its CI waits for approval. Its
  description says whether it was opened through the MCP server.

An issue whose branch exists isn't started again, whether its run worked
or not. To run the agent on it again, delete the branch.

If nothing runs, check the ForgeAgent's `Ready` condition, and see
[troubleshooting](../resources/agents.md#troubleshooting). If the job
can't reach the gateway, check the gateway's NetworkPolicy and the
Runner's `modelGateway`.

## Reviewing an agent's pull requests

- **Read before you approve the CI run, not only before you merge.**
  Approving runs the pull request's workflows on your runners. Look at
  changes to workflow files, build files (`Makefile`, `package.json`,
  `go.mod`, scripts CI calls) and test fixtures first.
- **Fork pull requests get no secrets.** A check that needs one, such as a
  registry login, fails on an agent's pull request, as it does on any fork
  pull request.
- **Don't use `pull_request_target` workflows that check out the pull
  request's code.** They run from the base branch, with secrets, so they
  would run the agent's code with them.
- **Every push needs a new approval.** The forge doesn't remember approving
  a restricted user's earlier runs.

## Checklist

The agent is contained only while all of these hold:

- [ ] The bot is a `User` with `bot: true`. The operator gives it read
      access to the repositories that opt in; don't give it more.
- [ ] The agent's org holds only what the operator makes there, has no
      Actions secrets, and no runner but the agent `Runner`.
- [ ] No runner registered to the whole forge has the agent's label.
- [ ] The gateway is in its own namespace, and its NetworkPolicy admits
      only the agent's job pods.
- [ ] The `agents` namespace holds only the agent's resources, and only
      the people who run the agent can create pods in it or change the
      ForgeAgent.
- [ ] Nobody approves an agent pull request's CI without reading it.

## Limits

- **One token covers every repository that opts in.** An issue in one
  repository could steer the agent into reading another. Repositories
  that mustn't see each other need separate agents.
- **The gateway can't tell agents apart.** Job pods call it without a
  credential, so its logs show only their addresses. Run a gateway per
  agent to account for each one's spending. On Forgejo, a workflow you
  write can send the job's ID token instead
  ([caller identity](#caller-identity-on-forgejo)).
- **One task per issue.** The agent doesn't answer review comments or
  start again when the issue changes.
- **On Gitea, any runner with the agent's label counts.** Gitea's API
  doesn't say which org a runner belongs to, so a runner in another org
  with the same label holds the agent too. Give each agent a label of its
  own.
