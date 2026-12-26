# Design: `ForgeAgent`

Status: ready for review · Phase 2 of the [software factory plan](software-factory.md)

## Summary

`ForgeAgent` describes a standing agent: who it acts as, where it runs, what it runs and what starts it. Without it, an agent is spread over a bot `User`, an agent `Runner`, an Actions secret, a home repository, a fork per repository and a workflow file, and nothing says that they belong together. [AI agents](../gitea/agents.md) wires those by hand; `ForgeAgent` does it from one object.

It relates to [`AgentRun`](software-factory-agentrun.md) as `CronJob` does to `Job`: one is the definition, the other is one execution. It doesn't need `AgentRun`, though. This version runs each task as a CI job on an [agent runner](software-factory-agent-runners.md), so it doesn't wait for agent-sandbox.

```yaml
apiVersion: hyperspike.io/v1
kind: ForgeAgent
metadata:
  name: triage
  namespace: agents
spec:
  orgRef: {name: triage-agent}         # an Org used by this agent only
  userRef: {name: triage-bot}          # a User with bot: true
  token: agent                         # one of that User's tokens
  runnerRef: {name: triage}            # a Runner with spec.agent, registered to that Org
  command: ["claude", "-p", "--dangerously-skip-permissions"]
  triggers:
  - issueLabel: agent
  allowedRepos:
    from: Selector                     # Same (default), All or Selector
    namespaceSelector: {matchLabels: {agents: "true"}}
---
apiVersion: hyperspike.io/v1
kind: Repo
metadata:
  name: api
  namespace: platform
spec:
  agents:                              # the opt-in
  - {name: triage, namespace: agents}
```

It replaces two planned pieces: `Repo.spec.agentWorkflows` ([agent workflows](software-factory-agent-workflows.md)) and `AgentTrigger` ([`AgentRun`](software-factory-agentrun.md)).

## Goals

- One object for one agent, built from the Phase 1 pieces: a [bot](software-factory-bot-users.md) and an [agent runner](software-factory-agent-runners.md).
- [Option A](#options) of the sandbox spike, set up and kept up by the operator: the job runs in a home repository, the bot pushes to forks, and nothing the agent holds can write to a main repository.
- Consent on both sides: a repository opts in, and the agent admits it.
- An issue label starts the agent within seconds when the operator's webhook is on, and within a minute when it isn't.
- Both forges, with the same objects and the same workflow.

## Non-goals

- **Shipping an agent.** The agent CLI comes from the runner image. The operator ships the workflow around it.
- **Mention and comment triggers.** Only people with write access can label an issue; anyone who can read it can comment. Comments wait until there is a way to check who wrote them ([agent workflows](software-factory-agent-workflows.md#security)).
- **Review bots and PR follow-ups.** v1 goes from an issue to a PR. Answering review comments is a later trigger.
- **A per-run token.** One bot token serves every run. [`AgentRun`](software-factory-agentrun.md) mints one per run.

## Background

The Phase 0 spike ([#857](https://github.com/hyperspike/forge-operator/issues/857)) chose option A, and the Phase 1 e2e spec (`test/e2e/agent_test.go`) runs it by hand on both forges: a restricted bot, a home repository on an agent runner started by `workflow_dispatch`, a fork with Actions off, and the main repository's CI waiting for approval. While writing this design, the API calls the operator needs were checked on Gitea 28.5.0 and Forgejo 17.0.5, as the site admin:

| Call | Gitea 28.5.0 | Forgejo 17.0.5 |
|---|---|---|
| Fork a private repository into another org: `POST /repos/{o}/{r}/forks` with `organization` and `name` | Yes; the fork has Actions off | The same |
| Add the bot as a collaborator on the fork with `write`, and on the main repository with `read` | Yes | Yes |
| The restricted bot pushes a branch to the org's fork and opens a PR with `head: <org>:<branch>`, over the API and through gitea-mcp 1.14.0's `pull_request_write` | Yes | Yes |
| Create a branch in the fork as the admin (`POST /repos/{o}/{r}/branches`) | Yes | Yes |
| Protect the home repository's `main` with a push allowlist of the admin alone, then write a workflow file there as the admin (`POST /repos/{o}/{r}/contents/{path}`) | Yes | Yes |
| `POST /repos/{o}/{r}/actions/workflows/{file}/dispatches` with `ref` and `inputs` | 204, run queued | 204, run waiting |
| List open issues by label (`?state=open&type=issues&labels=agent`) | Yes | Yes |
| A repository webhook for `issue_label` events | Yes | Yes |
| List runners: `GET /orgs/{org}/actions/runners`, `GET /admin/actions/runners` | Pages of `{runners, total_count}` | A bare list |

Gitea 28's audit log recorded every step under the account that took it: `repository:fork:create` and `repository:collaborator:add` under the admin, and `pr:create` under the bot, with `actor_credential: access-token:<id>`.

## API

### `ForgeAgent`

```go
type ForgeAgentSpec struct {
	// orgRef is the agent's Org, in the ForgeAgent's namespace. It holds
	// the home repository and the forks, and only this agent should use
	// it: two agents sharing an org share each fork. The Org's Actions
	// secrets reach every job of the agent.
	OrgRef LocalRef `json:"orgRef"`

	// userRef is the bot the agent acts as: a User with bot: true, in the
	// ForgeAgent's namespace.
	UserRef LocalRef `json:"userRef"`

	// token names one of the User's tokens (spec.tokens[].name). The
	// agent pushes and opens PRs with it, so it needs write:repository
	// and write:issue. It isn't limited to repositories: the forks are
	// created later than the token.
	Token string `json:"token"`

	// runnerRef is the Runner the agent's jobs run on, in the ForgeAgent's
	// namespace: one with spec.agent, registered to orgRef's Org.
	RunnerRef LocalRef `json:"runnerRef"`

	// label is the runner label the job runs on. Defaults to the name of
	// the Runner's first label.
	Label string `json:"label,omitempty"`

	// command is the agent CLI and its arguments, as in a container's
	// command. It runs in a clone of the repository, with the task as its
	// last argument.
	Command []string `json:"command"`

	// prompt is the task given to command. It is the agent owner's, not
	// the issue's: the issue reaches the agent as a file. Defaults to a
	// prompt that asks the agent to resolve the issue in that file, run
	// the tests and commit.
	Prompt string `json:"prompt,omitempty"`

	// triggers start the agent. Each is an issue label; an open issue
	// that carries one is worked on once.
	Triggers []ForgeAgentTrigger `json:"triggers"`

	// allowedRepos says which namespaces' Repos may opt in to the agent.
	AllowedRepos *AllowedRepos `json:"allowedRepos,omitempty"`

	// homeRepo is the name of the home repository in orgRef's Org.
	// Defaults to agent.
	HomeRepo string `json:"homeRepo,omitempty"`
}

type ForgeAgentTrigger struct {
	// issueLabel is the label that starts the agent on an issue.
	IssueLabel string `json:"issueLabel"`
}

type AllowedRepos struct {
	// from is Same (the ForgeAgent's namespace, the default), All, or
	// Selector.
	From string `json:"from,omitempty"`
	// namespaceSelector picks the namespaces when from is Selector.
	NamespaceSelector *metav1.LabelSelector `json:"namespaceSelector,omitempty"`
}

type ForgeAgentStatus struct {
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// homeRepo is the home repository, as owner/name.
	HomeRepo string `json:"homeRepo,omitempty"`
	// workflow is the path of the workflow the operator wrote, and
	// workflowSHA its blob, so a changed file is set back.
	Workflow    string `json:"workflow,omitempty"`
	WorkflowSHA string `json:"workflowSHA,omitempty"`
	// repos are the Repos that opted in, admitted or not.
	Repos []ForgeAgentRepoStatus `json:"repos,omitempty"`
	// dispatched counts the tasks the operator started.
	Dispatched int64 `json:"dispatched,omitempty"`
	// lastDispatchTime is when it last started one.
	LastDispatchTime *metav1.Time `json:"lastDispatchTime,omitempty"`
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

type ForgeAgentRepoStatus struct {
	// namespace and name are the Repo's.
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	// repository is the forge's owner/name.
	Repository string `json:"repository,omitempty"`
	// fork is the agent's fork, as owner/name.
	Fork string `json:"fork,omitempty"`
	// webhookID is the repository webhook that reports labelled issues.
	WebhookID int64 `json:"webhookID,omitempty"`
	// reason is Admitted, or why the Repo isn't served.
	Reason string `json:"reason,omitempty"`
	// message says more.
	Message string `json:"message,omitempty"`
}
```

Validation (CEL):

- `command` has 1 to 32 items. `prompt` is at most 8 KiB.
- `triggers` has 1 to 8 entries, and labels are unique.
- `namespaceSelector` is set exactly when `from` is `Selector`.
- `homeRepo` follows the forge's repository name rules, and can't change once set: the home repository would be left behind.
- `orgRef`, `userRef` and `runnerRef` are names in the ForgeAgent's namespace. A reference to another namespace's bot would let anyone who can create a ForgeAgent spend that bot's token.

### `Repo.spec.agents`

```go
// agents opts the repository in to ForgeAgents. Each must also admit
// the Repo's namespace in its allowedRepos.
Agents []ForgeAgentRef `json:"agents,omitempty"`

type ForgeAgentRef struct {
	Name      string `json:"name"`
	// namespace defaults to the Repo's.
	Namespace string `json:"namespace,omitempty"`
}
```

At most 16 entries. A Repo owned by a `User` can opt in as well as one owned by an `Org`.

## Design

### Where things live

| Repository | Owner | What it's for | The bot's access | Actions |
|---|---|---|---|---|
| The main repository, such as `platform/api` | The team | The issue, and the PR | Read, as a collaborator | As the team has it |
| `<agent org>/<owner>-<repo>`, a fork of each admitted repository | The agent's org | The agent's branches | Write, not admin, so it can't turn Actions on | Off |
| The home repository, `<agent org>/agent` | The agent's org | The agent's one workflow, the bot's token as a secret, and the run logs | None | On, served only by the agent's Runner |

The agent's job runs in the **home repository**, not in the main repository or the fork. [The reasons](#security-keeping-the-agent-in-its-sandbox) are below.

The forks are in the agent's org, not the bot's own namespace as in the hand-built setup. The operator forks as the admin, so the bot needs no right to create repositories, and with write access rather than ownership it can't turn the fork's Actions back on.

### Who does what

Two controllers share the work, so that each repository's collaborators still have one owner:

- **The Repo controller** handles the opt-in on the main repository. For each entry in `spec.agents` that the agent admits, it adds the agent's bot as a `read` collaborator, alongside `spec.collaborators`. It records the bot among the collaborators it manages, so the bot is removed when the entry goes, the agent stops admitting the Repo, or the ForgeAgent is deleted. It reports the `AgentsAdmitted` condition.
- **The ForgeAgent controller** handles everything else: the home repository, its workflow, the forks, the webhooks and the dispatches.

Both use the same function to decide whether an agent admits a Repo, so they can't disagree, and each watches the other's objects (an index on `spec.agents`).

### The home repository

The operator creates it as a `Repo`, `<agent>-home`, owned by the ForgeAgent, so the existing Repo controller keeps its settings, secrets and branch protection:

- private, auto-initialised, default branch `main`, Actions on;
- Actions secret `BOT_TOKEN`, from the User's token Secret;
- Actions variables `FORGE` (the forge's URL as the Runner reaches it, from `Runner.status.url`), `BOT`, `AGENT_REPOS` (the admitted repositories, space separated), `AGENT_COMMAND` (`command` as JSON) and `AGENT_PROMPT`;
- `main` protected, with pushes allowed only to the forge's admin account, which the operator writes the workflow as. The job's automatic token can't push to `main`, so a job can't change the workflow later jobs run.

Variables carry the configuration, rather than text in the workflow, because the forge evaluates `${{ }}` in a workflow file but not in a variable's value. The one exception is the runner label, which `runs-on` must name before variables are read: the API limits it to letters, digits, `.`, `_` and `-`, and a Runner label that doesn't fit is refused with `LabelInvalid`.

### The workflow

The operator writes one workflow, `.gitea/workflows/forgeagent.yml` (both forges read `.gitea/workflows`), through the contents API as the admin. It is embedded in the operator, the same for every agent but for its `runs-on` label. When the file is missing or differs from it, the operator writes it again, records the blob in `status.workflowSHA`, and emits an event. Nobody else has a reason to edit it, unlike the [seeded templates](software-factory-agent-workflows.md).

It runs on `workflow_dispatch` with two inputs, `repo` and `issue`. Its one job runs on `label` and:

1. **Checks its inputs.** `repo` must be in `AGENT_REPOS`, and `issue` a number. The inputs come from the operator, but anyone with write access to the home repository can dispatch it too.
2. **Reads the issue** through the forge's MCP server when the job has `FORGE_MCP_URL` (the forge has `spec.mcp`), and through the API otherwise, and writes its title and body to a file, `$AGENT_ISSUE_FILE`. The issue's text is never substituted into a command line or a script.
3. **Clones the main repository** with the bot's token, and checks out `agent-issue-<n>`. The clone's remote holds no token afterwards.
4. **Runs the agent:** `command`, then the prompt as its last argument, in the clone. It gets `AGENT_ISSUE_FILE`, `AGENT_REPO`, `AGENT_ISSUE`, `FORGE_URL`, `FORGE_TOKEN` (the bot's token, which MCP clients send as their bearer token), and the variables the agent runner sets: `MODEL_GATEWAY_URL`, `FORGE_MCP_URL` and the forge's CA. The command array is read from `AGENT_COMMAND` with `jq`, so an argument can hold any character.
5. **Pushes** the branch to the fork if the agent made commits, committing what it left uncommitted first. If it made no change, the job fails with that message, and no PR opens.
6. **Opens the PR** as the bot, from `<agent org>:agent-issue-<n>` to the repository's default branch, unless one is open from that branch already: through MCP's `pull_request_write` when the forge has MCP, otherwise through the API. Its body says `Closes #<n>` and that an AI agent wrote it.

The job's image must have `bash`, `git`, `curl` and `jq`, and the agent CLI.

### From label to PR

1. Someone with write access labels an issue on an admitted repository.
2. **The operator notices.** It lists each admitted repository's open issues with a trigger label on every reconcile of the ForgeAgent, and at least once a minute: a forge has no watch. When the operator's webhook server is on (`--runner-webhook-url`, which the Runner webhook already uses), it also adds a repository webhook for `issue_label` events to each admitted repository, delivered to `/agents/<namespace>/<name>` and signed with a secret of the ForgeAgent's own (`<agent>-webhook`). A delivery only has the ForgeAgent reconciled, as a Runner's does, so the payload isn't trusted, and a lost delivery costs at most a minute.
3. **It claims the issue** by creating the branch `agent-issue-<n>` in the fork, as the admin. An issue whose branch exists is skipped: that is the record that it was taken, whether the run worked or not. It survives operator restarts and leader changes, so an issue is never dispatched twice. To run the agent on it again, delete the branch.
4. **It starts the workflow** with `workflow_dispatch`, the repository and the issue as inputs. If the dispatch fails, it deletes the branch again, so the next reconcile retries.
5. The job runs on the agent's Runner, pushes the branch and opens the PR as the bot.
6. The bot is a restricted user, so the PR's CI waits for a person to approve it. Who reviews it then depends on its [blast radius](software-factory-review-tiers.md).

The operator starts at most 5 tasks per ForgeAgent per reconcile, oldest issue first, so labelling fifty issues at once doesn't start fifty pods. The Runner's own limits still apply.

### Opting in and out

- **Both sides agree.** A Repo lists the agent in `spec.agents`, and the agent's `allowedRepos` must admit the Repo's namespace: `Same` (the default) admits only its own, `All` every namespace, `Selector` those whose labels match. The Repo's owner decides who works on their code; the agent's owner decides who may spend its model budget and use its identity. This follows Gateway API, where a route names its listener and the listener limits which namespaces may attach.
- **Same forge.** The Repo, the Org and the User must be on the same forge. A Repo on another one is reported as `AgentOnOtherForge`.
- **Opting in** gives the bot read access (the Repo controller), forks the repository as `<owner>-<repo>`, gives the bot write access to the fork, turns the fork's Actions off and adds the webhook (the ForgeAgent controller). Forks aren't `Repo` objects; `status.repos` names each one.
- **Fork names.** An org can hold one fork of a repository, and two repositories can share a name, so forks are named `<owner>-<repo>`. A repository of that name that isn't a fork of the main repository is reported as `ForkNameTaken`, and the Repo isn't served.
- **Opting out** removes the webhook and the bot's access. The fork is deleted once no PR from it is open; until then it stays, with the reason `ForkHasOpenPRs`, because a PR can't be updated once its fork is gone.
- **Deleting the ForgeAgent** does the same for every Repo, then deletes the home repository, through its `Repo`. Forks with open PRs are left in the forge, and an event names them.

### Detecting other runners

An agent doesn't start while another runner could take the home repository's jobs. The home repository runs one job, on the agent's label, and the forks have Actions off, so what matters is the agent's org and any instance-wide runner with that label. On each reconcile the operator lists both:

- **The agent's org.** Every runner registered to it must belong to one of the namespace's Runners with `spec.agent`. The operator knows those by name: a Runner's pods register as `<pod>.<namespace>`, so `<runner>-<ordinal>` for a StatefulSet and `<runner>-e-<id>` for an Ephemeral Runner. Any other runner in the org gives `UnsandboxedRunners`, whatever its labels: the org is the agent's alone. Both forges list an org's runners exactly.
- **The whole forge.** An instance-wide runner with the agent's label gives `UnsandboxedRunners` too. Forgejo's admin list holds only instance-wide runners. Gitea's holds every runner on the forge and doesn't say which scope each is in, so on Gitea a runner in another org that carries the agent's label counts as well, unless an agent Runner registered it. The fix in both cases is a label of the agent's own.
- If the operator can't list them, as with a `connection` whose token isn't a site admin's, the agent doesn't start either, with the same reason and the error. The operator can't tell that no such runner is there.

The reason's message names up to five runners. Gitea returns pages of `{runners, total_count}` with labels as objects, and Forgejo a bare list with labels as strings and each runner's owner.

### Both forges

The design uses only calls both forges have. Where they differ, `newForgeInfo` picks the behaviour from the version the API reports:

| | Gitea | Forgejo |
|---|---|---|
| Runner listing | Paged; the admin list has every runner, without its scope | A bare list; the admin list has only instance-wide runners |
| Webhook type | `gitea` | `forgejo` |
| Runs in the home repository | `event: workflow_dispatch` | `trigger_event`, and the run waits for a runner |
| The Runner | `Ephemeral` or `Persistent` | `Persistent` for the Kubernetes backend |
| Audit log | `pr:create` and the rest under the bot, with `spec.audit` (Gitea 28) | The [derived log](anvil-forgejo-audit.md), once it ships |

### Conditions

`ForgeAgent` reports `Ready`:

| Reason | When |
|---|---|
| `Synced` | Everything is in place, and the agent is taking issues. |
| `UserNotFound`, `OrgNotFound`, `RunnerNotFound` | A reference doesn't exist. These are watched. |
| `UserNotBot` | `userRef` isn't a `User` with `bot: true`. |
| `TokenNotFound` | `token` isn't one of the User's tokens, or its Secret doesn't exist yet. |
| `RunnerNotAgent` | `runnerRef` isn't a `Runner` with `spec.agent`, so its jobs wouldn't be sandboxed. |
| `RunnerNotInOrg` | The Runner isn't registered to `orgRef`. |
| `LabelInvalid` | `label` is unset and the Runner's first label has characters a workflow's `runs-on` can't safely hold. |
| `UserOnOtherForge` | The User isn't on the Org's forge. |
| `NotReady` | The Org, User or Runner isn't Ready yet. These are watched. |
| `UnsandboxedRunners` | Another runner can take the home repository's jobs: one registered to the agent's org by something else, or one registered to the whole forge. |
| `HomeRepoNotReady` | The home repository's `Repo` isn't Ready. |
| `Failed` | A forge call failed; the message has the error. |

`Ready=False` stops dispatches, and nothing falls back to a weaker setup. Each Repo's own state is in `status.repos[].reason`: `Admitted`, `AgentNotAllowed`, `AgentOnOtherForge`, `ForkNameTaken` or `ForkHasOpenPRs`.

`Repo` reports `AgentsAdmitted`, True when every agent it lists admits it, and otherwise False with `AgentNotFound` or `AgentNotAllowed` naming them. It doesn't change the Repo's `Ready`: the repository itself is fine.

### What this costs the team

- **An approval for every push.** CI on an agent's PR waits for a person each time the bot pushes. Agents should run the tests in their own sandbox first, and not rely on CI to find their mistakes.
- **No secrets in that CI.** A check that logs in to a registry, for example, fails on an agent's PR, as it does on any fork PR.
- **Review sorted by risk, not size.** Without [review tiers](software-factory-review-tiers.md), every agent PR takes the same human review, and the queue grows faster than people can clear it.

## Security: keeping the agent in its sandbox

[Agent runners](software-factory-agent-runners.md) limit the job pod. They don't limit what the agent can make *other* runners do, and that is a way out.

This comes from reading Forgejo v17.0.2 and Gitea v1.27.3, and the Phase 0 spike ([#857](https://github.com/hyperspike/forge-operator/issues/857)) reproduced it on both. `hack/spikes/sandbox-escape.sh gitea|forgejo` runs it again. It starts the forge and two org runners in Docker, `agents` and `ordinary`, and each job writes down which runner ran it and which secrets it got. Both forges gave the same results:

| What the agent tried | Result on Gitea 1.27.3 and Forgejo 17.0.2 |
|---|---|
| Bot with write access pushes a branch that adds a workflow with `runs-on: ubuntu-latest` | Ran on `ordinary`, with the org's and the repository's secrets |
| Bot with write access pushes a branch that changes only the script existing CI runs | The bot's script ran on `ordinary`, with both secrets |
| A job in the main repository, on `agents`, pushes a branch with its automatic token | Pushed, on Gitea as well: its default permissions allow it |
| The bot opens a PR from that branch | CI ran on `ordinary` with both secrets, without approval |
| Restricted bot with read access pushes to its fork and opens a PR | The PR's run waited for approval and nothing ran |
| Option A: job in a home repository, bot token as a home secret | The home job's token couldn't push to the main repository or the fork, and the bot's token couldn't push to the main repository. The bot pushed to its fork and opened a PR, whose run waited for approval |

### Two ways out

**1. The bot's write access.**

- **A push runs the workflows in the pushed commit.** For a `push` event, the forge reads workflow files from the branch that was pushed, not from the default branch (`services/actions/notifier_helper.go` on both).
- **The workflow chooses its runner.** `runs-on` is matched against the labels of every runner that serves the repository, its owner or the instance.
- **Those jobs get secrets.** A run from within the repository gets all of the repository's and the owner's Actions secrets. Only fork PRs are excluded (`CanAccessSecrets` on Forgejo, `GetSecretsOfTask` on Gitea).

A bot with write access can therefore push a branch holding a workflow with `runs-on: ubuntu-latest`. It runs outside the sandbox, with open egress and every secret the repository can see. Protecting the workflow files isn't enough: if `main` already has a workflow that runs `make test` on every push, the bot only needs to edit the `Makefile`.

**2. The job's automatic token.** The forge gives every job a token for the repository it runs in.

- **On Forgejo it can always write**, unless the run is for a fork PR (`GetActionRepoPermission`). A workflow's `permissions` key only produces a warning.
- **On Gitea its permissions can be limited**, by the workflow, the repository or the owner. By default it can write, as the spike showed.
- **Its pushes don't start workflows** on either forge, but a PR can. The agent could push a branch to the main repository with this token, then open a PR from that branch as the bot. Both forges trust every PR that isn't from a fork (`userIsImplicitlyTrustedWithPullRequest` on Forgejo), so the branch's workflows run with secrets and without approval.

So a bot that works from a fork, but whose job runs in the main repository, still has a way out: on Forgejo always, and on Gitea unless the token's permissions are limited.

### Options

| Option | Closes the bot's access | Closes the job token | Cost |
|---|---|---|---|
| **A. Fork for branches, home repository for jobs** | Yes | Yes: the token can write only to the home repository | The operator starts the jobs, and manages forks |
| **B. Fork for branches, jobs in the main repository** | Yes | On Gitea only, with `permissions` (not tried by the spike) | The operator manages forks |
| **C. Jobs in the fork** | Yes | Yes: the token can write only to the fork | Actions must be on in the fork. The main repository's own workflows come with it, and syncing the fork overwrites the agent's workflow |
| **D. Only agent runners serve the main repository** | Egress yes, secrets no | Egress yes, secrets no | The team's own CI has to run in the sandbox too |
| **E. Protected files.** A branch rule stops changes to workflow files | New workflows only, not the scripts that CI runs | The same | Also blocks people, unless Gitea's bypass list is used |

**Decision: A.** It uses the boundary both forges already have for code they don't trust, and leaves the agent no token that can write to the main repository. The spike ran it end to end on both forges.

**The bot must be a restricted user.** Both forges then always ask for approval before they run a fork PR's workflows (`ifNeedApprovalWith` on Gitea, `userIsExplicitlyTrustedWithPullRequest` on Forgejo). An unrestricted user stops being asked once one of their PRs is merged on Gitea, or once someone chooses to always trust them on Forgejo. `User` has no field for this today, so `bot: true` sets it. A restricted user sees only what it is given, so the bot needs read access to each main repository (as a collaborator or through a team) to fork it and open PRs. With that, the spike's restricted bot forked and opened PRs on both forges.

### What remains

- **An agent's repositories aren't separated from each other.** One bot token covers every repository that opted in to the agent, so text in one repository's issue could steer it into reading another. Repositories that must not see each other need separate agents. `AgentRun`'s token per run would fix this on Forgejo.
- **The owner's secrets reach the home repository.** In the spike, the home job got the org's Actions secret. A home repository in the main repositories' org therefore gives the agent every org-level secret. Home repositories need an owner whose Actions secrets the agent may see, such as an org of their own that the agent runner serves.
- **The home repository's default branch must be protected**, so that a job can't use its automatic token to change the workflow that later jobs run.
- **Forge-wide runners take jobs from every org.** Pushes to the bot's fork start runs in the fork, too: in the spike they waited, because no runner served the bot's namespace. A forge-wide runner would run them outside the sandbox. An agent doesn't start while one exists. That rules out agents on forges that use them, so the docs have to show how to move those runners to orgs.
- **`pull_request_target` workflows** run from the base branch with secrets. One that checks out the PR's code gives the sandbox away again. The docs must warn about it.
- **Approval is a person's judgement.** The reviewer has to look at workflow and build file changes *before* approving the run, not only before merging.


## Name

`Agent` would fit the other kinds (`User`, `Org`, `Repo`, `Runner`), but kagent already has an `Agent` kind. The plan treats kagent as a partner, so one cluster may well run both, and `kubectl get agents` would be ambiguous. `ForgeAgent` avoids that and says what it belongs to.

## Decisions on the outline's open questions

- **Image per agent.** Deferred. One Runner per agent already gives each agent its image through the Runner's label, and whether gitea-runner's Kubernetes backend honours a workflow's `container.image` hasn't been checked. A later `image` field can follow if it does.
- **Permissions.** The bot has read access to each main repository and write access to each fork. A repo-limited token isn't used: the forks are created after the token, and a token can't be widened. `AgentRun`'s per-run tokens will be limited to the one repository.
- **Finding other runners.** Yes, through the org and admin runner APIs, as above: exactly on Forgejo, and on Gitea counting any runner with the agent's label that an agent Runner didn't register, since Gitea's API doesn't give a runner's scope. A forge the operator reaches with an org owner's token can't list instance-wide runners, so agents don't start there.
- **Missed webhooks.** Yes: the operator lists labelled issues at least once a minute whether or not the webhook is on, and the webhook only makes it sooner. A forge has nothing to watch, so this is the one place the ForgeAgent controller requeues.
- **Runs per issue.** Once. The claim branch records that an issue was taken, and the agent isn't started on it again until someone deletes the branch. With read access the bot can't add labels, so it can't start itself.
- **Instructions.** In the repository, read by the agent CLI from its usual file (`CLAUDE.md`, `AGENTS.md`), where changes are reviewed. `prompt` holds only the task, and the issue comes as a file.
- **MicroVMs outside the cluster.** Still open, as [#850](https://github.com/hyperspike/forge-operator/discussions/850) asks; nothing here depends on it. A Kata RuntimeClass on the agent's Runner runs each job in a VM on the cluster.
- **Budgets.** Concurrency is bounded by the Runner (its `maxRunners`) and by the 5 dispatches per reconcile. Model spending belongs to the gateway.

## Testing

- **envtest (`internal/controller`).** CEL rules. Each `Ready` reason, with a fake forge. Admission for `Same`, `All` and `Selector`, and the Repo's `AgentsAdmitted`. The bot added to and removed from the collaborators beside `spec.collaborators`, and nothing removed that the spec or a person added. The home `Repo`'s spec. Runner registration names matched to Runners. The webhook endpoint: a bad signature is refused and a good one stamps the ForgeAgent.
- **Unit.** The workflow renders the same for both forges and holds nothing from the spec. Dispatch planning: claimed issues skipped, oldest first, the per-reconcile cap.
- **Integration (`test/integration`, Gitea and Forgejo containers).** A ForgeAgent with a home repository, a bot and a main repository opted in: the home repository, its variables, protection and workflow; the org fork with Actions off and the bot's access; a labelled issue claimed by a branch and dispatched as a `workflow_dispatch` run; no second dispatch; opting out removes the bot and the webhook, and deletes the fork once its PR is closed.
- **e2e (`test/e2e`, label `forgeagent`).** On each forge, with `spec.mcp`, and `spec.audit` on Gitea: a ForgeAgent and a Repo that opts in. A labelled issue becomes a PR from the bot, opened through the MCP server (the job says which path it took in the PR's body), with no workflow file in the main repository. On Gitea, the audit log has `pr:create` under the bot. On Forgejo the audit check waits for the [derived log](anvil-forgejo-audit.md), and is skipped until the Forge reports `AuditReady`.

## Rollout

1. **The API.** `ForgeAgent` and `Repo.spec.agents`, CEL rules, the CRD in `internal/crds` and the CSV, generated docs.
2. **The controller.** References and conditions, the home `Repo`, the workflow, admission, forks and the bot's access, runner detection, the claim and the dispatch on a one-minute poll. Docs: `docs/resources/agents.md`, and `docs/gitea/agents.md` rewritten around `ForgeAgent`, keeping the hand-built setup as what it does underneath.
3. **The webhook.** `/agents/<namespace>/<name>` on the runner webhook server, and the repository webhooks.
4. **The e2e spec**, which shows Phase 2 done.
