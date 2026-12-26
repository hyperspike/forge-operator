# AI agents (`ForgeAgent`)

A `ForgeAgent` is a standing AI agent: a bot, the Org and agent Runner it
runs in, the command it runs, and the issue labels that start it.
Repositories opt in through their `Repo`'s `spec.agents`. When an issue in
one of them gets a trigger's label, the operator starts the agent on it,
and the agent opens a pull request from its fork as the bot.

[AI agents](../gitea/agents.md) walks through a whole setup, the model
gateway included, and why it's built the way it is. This page is the
reference. The design is in
[software-factory-agent.md](../design/software-factory-agent.md).

```yaml
apiVersion: hyperspike.io/v1
kind: ForgeAgent
metadata:
  name: triage
  namespace: agents
spec:
  orgRef: {name: triage-agent}      # an Org of the agent's own
  userRef: {name: triage-bot}       # a User with bot: true
  token: agent                      # one of the User's spec.tokens
  runnerRef: {name: triage}         # a Runner with spec.agent, in orgRef's Org
  command: ["claude", "-p", "--dangerously-skip-permissions"]
  triggers:
  - issueLabel: agent
```

## Fields

| Field | Meaning |
|---|---|
| `orgRef`, `userRef`, `runnerRef` | The agent's Org, bot and Runner, in the ForgeAgent's namespace. |
| `token` | The bot's token the job uses: `write:repository` and `read:issue`, not limited to repositories. |
| `label` | The runner label the job runs on: letters, digits, `.`, `_` and `-`. Defaults to the name of the Runner's first label. |
| `command` | The agent CLI and its arguments, from the runner's image. It runs in a clone of the repository with `prompt` as its last argument. |
| `prompt` | The task, at most 8 KiB. Defaults to resolving the issue in `AGENT_ISSUE_FILE`, running the tests and committing. The issue's text is never part of it. |
| `triggers[].issueLabel` | A label that starts the agent on an open issue. Up to eight. |
| `allowedRepos` | Which namespaces' Repos may opt in: `from: Same` (the default), `All`, or `Selector` with a `namespaceSelector`. |
| `homeRepo` | The home repository's name in the agent's Org. Defaults to `agent`; it can't change. |

## What the operator makes

- **The home repository**, `<org>/<homeRepo>`, as a `Repo` named
  `<agent>-home` that the ForgeAgent owns. It is private, with Actions on;
  `main` is protected so that only the operator's account can push. Its
  Actions secret `BOT_TOKEN` is the bot's token, and its variables are the
  agent's settings: `FORGE` (the Runner's `status.url`), `BOT`,
  `AGENT_ORG`, `AGENT_REPOS`, `AGENT_COMMAND` and `AGENT_PROMPT`.
- **The workflow**, `.gitea/workflows/forgeagent.yml` in the home
  repository. It is the same for every agent but for its `runs-on` label,
  takes everything else from the variables, and starts only on
  `workflow_dispatch`. A file that differs from the operator's is written
  again, with a `WorkflowRestored` event. `status.workflowSHA` is its blob.
- **A fork** of each admitted repository, `<org>/<owner>-<name>`, with
  Actions off. The bot gets write access to the fork, and read access to
  the repository, beside its `spec.collaborators`.
- **A webhook** on each admitted repository, for `issue_label` events,
  when the operator's webhook server is on (see below).

## Opting in

```yaml
apiVersion: hyperspike.io/v1
kind: Repo
metadata:
  name: api
  namespace: platform
spec:
  org: {name: platform}
  agents:
  - {name: triage, namespace: agents}   # namespace defaults to the Repo's
```

The agent serves the Repo when:

- the ForgeAgent exists and its `allowedRepos` admits the Repo's namespace;
- the repository is on the same forge as the bot;
- the Repo's repository exists;
- no other repository holds the fork's name.

The Repo's `AgentsAdmitted` condition is True when every agent in
`spec.agents` admits it, and False with the reason and each agent's message
otherwise (`AgentNotFound`, `AgentNotAllowed`, `AgentOnOtherForge`,
`RepoNotReady`). The agent's `status.repos` lists the same Repos with its
side of it, and the fork's state.

Removing the agent from `spec.agents`, or deleting the Repo, removes the
bot's access, the webhook and the fork. A fork with an open pull request
into the repository stays, with the reason `ForkHasOpenPRs`, until the
pull requests close.

## Starting tasks

Every minute, and at once when a webhook reports a labelled issue, the
operator lists each admitted repository's open issues that carry a
trigger's label, oldest first. For each one:

1. It **claims** the issue by creating the branch `agent-issue-<n>` in the
   fork. An issue whose branch exists is skipped, so an issue is started
   once, across restarts and replicas. Delete the branch to start it again.
2. It **starts** the home repository's workflow with the repository and
   the issue's number as inputs. If that fails, it deletes the branch, so
   the next reconcile tries again.

It starts at most five tasks a reconcile. `status.dispatched` counts the
tasks started and `status.lastDispatchTime` is the latest, and a
`TaskStarted` event names each issue.

The job checks its inputs against `AGENT_REPOS`, reads the issue through
the forge's MCP server when the Runner gives it `FORGE_MCP_URL`
([`spec.mcp`](../gitea/mcp.md)), or the API otherwise, and writes it to
`AGENT_ISSUE_FILE`. It clones the repository, runs `command`, pushes the
commits to `agent-issue-<n>` in the fork with `--force`, and opens the
pull request, through MCP when it can. The command gets `AGENT_REPO`,
`AGENT_ISSUE`, `AGENT_ISSUE_FILE`, `FORGE_URL` and `FORGE_TOKEN`, and not
`BOT_TOKEN`.

### The webhook

The operator's webhook server, which also serves
[Ephemeral Runners](runners.md#ephemeral-runners), receives labelled
issues too. Set `--runner-webhook-url` as described there, and each
admitted repository gets a webhook to `<url>/agents/<namespace>/<name>`,
signed with a secret in the Secret `<agent>-webhook`. The forge's webhook
allowlist is the one the operator already writes for that URL. A failure
to create a webhook is a `WebhookFailed` event, and the repository is
polled. A delivery only has the agent reconciled: the operator
reads the issues itself, so a lost delivery delays a task by at most a
minute. Without the server, the operator only polls.

## Conditions

`Ready` is True, with reason `Synced`, once everything is in place and no
runner outside the agent's sandbox can take its jobs. While it is False,
no task starts.

| Reason | Meaning |
|---|---|
| `UserNotFound`, `OrgNotFound`, `RunnerNotFound` | The named object doesn't exist. |
| `UserNotBot` | The User doesn't have `bot: true`. `bot` can't change, so name another User. |
| `TokenNotFound` | The User has no such token, or its Secret isn't written yet. |
| `RunnerNotAgent` | The Runner has no `spec.agent`, so its jobs wouldn't be sandboxed. |
| `RunnerNotInOrg` | The Runner isn't registered to `orgRef`'s Org. |
| `LabelInvalid` | The runner label can't be written into the workflow; set `spec.label`. |
| `UserOnOtherForge` | The bot and the Org are on different forges. |
| `NotReady` | The Org, User or Runner isn't ready yet. |
| `HomeRepoNotReady` | The home repository's `Repo` isn't Ready, or hasn't caught up with a change to the agent. |
| `UnsandboxedRunners` | A runner outside the sandbox could take the agent's jobs, or the operator couldn't list the runners. The message names them. |
| `Failed` | A forge call failed; the message has the error. Retried with backoff. |

`UnsandboxedRunners` means one of:

- a runner registered to the agent's Org that none of the namespace's
  agent Runners registered (the Org is the agent's alone, whatever the
  runner's labels);
- a runner registered to the whole forge that has the agent's label (on
  Gitea, whose API doesn't give a runner's scope, any runner with the
  label that no agent Runner registered);
- runners the operator can't list, as with a connection whose token isn't
  a site admin's.

It is checked every minute, since runners come and go without an event.

## Deleting

Deleting a ForgeAgent removes its webhooks and forks, keeping forks with
open pull requests (a `ForkKept` event names them), and its home
repository with its `Repo`. The bot's access to the repositories goes as
each Repo is reconciled.

## Troubleshooting

- **Nothing starts.** Check `Ready`, then the Repo's `AgentsAdmitted`
  and the agent's `status.repos`. An issue whose `agent-issue-<n>` branch
  exists in the fork was already taken.
- **A run starts but fails.** The run is in the home repository's
  Actions. `the agent made no change` means `command` committed nothing
  and left no change behind; `isn't one of the agent's repositories` means
  the run was started by hand with other inputs.
- **The pull request's CI doesn't run.** It waits for approval: the bot is
  a restricted user. See
  [reviewing an agent's pull requests](../gitea/agents.md#reviewing-an-agents-pull-requests).
