# Design: an agent resource

Status: outline · Phase 2 of the [software factory plan](software-factory.md)

The kind is called `ForgeAgent` here as a **working name**. See [Name](#name).

## Summary

`ForgeAgent` describes a standing agent: who it acts as, where it runs, what it runs and what starts it. Without it, an agent is spread over a bot `User`, an agent `Runner`, an Actions secret and a workflow file in every `Repo`, and nothing says that they belong together.

It relates to [`AgentRun`](software-factory-agentrun.md) as `CronJob` does to `Job`: one is the definition, the other is one execution. It doesn't need `AgentRun`, though. The first version runs each task as a CI job on an [agent runner](software-factory-agent-runners.md), so it doesn't wait for agent-sandbox.

```yaml
apiVersion: hyperspike.io/v1
kind: ForgeAgent
metadata:
  name: triage
  namespace: agents
spec:
  userRef: {name: triage-bot}          # a User with bot: true
  token: agent                         # one of that User's tokens
  runnerRef: {name: agents}            # a Runner with spec.agent
  label: agent                         # the Runner label its jobs run on
  command: ["claude", "-p"]            # the agent CLI in the runner image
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
  agents:
  - {name: triage, namespace: agents}
```

It replaces two planned pieces: `Repo.spec.agentWorkflows` ([agent workflows](software-factory-agent-workflows.md)) and `AgentTrigger` ([`AgentRun`](software-factory-agentrun.md)).

## Design outline

- **Both sides agree.** An agent works on a repository only when the `Repo` lists it in `spec.agents` and the agent's `allowedRepos` admits the `Repo`'s namespace. The `Repo`'s owner decides who works on their code. The agent's owner decides who may spend its model budget and use its identity. This follows Gateway API, where a route names its listener and the listener limits which namespaces may attach.
- **It references, it doesn't create.** The bot `User` and the `Runner` stay separate objects. The limits on a sandbox are often set by a different person than the one who writes the agent's command, and one Runner can serve several agents.
- **Running it.** For each repository, the operator renders a workflow from the agent's triggers and command, and commits it under the rules in [agent workflows](software-factory-agent-workflows.md#design-outline): a file someone has edited is never overwritten. The bot's token reaches the job as an Actions secret that the operator manages.
- **Issue text is data.** The rendered workflow passes the issue's title and body to the command through a file or an environment variable. It never interpolates them into a shell script.
- **Moving to `AgentRun`.** When `AgentRun` exists, a field selects it in place of a CI job. Identity, triggers and consent don't change.

### Conditions

| Reason | When |
|---|---|
| `UserNotBot` | `userRef` isn't a `User` with `bot: true`. |
| `RunnerNotAgent` | `runnerRef` isn't a `Runner` with `spec.agent`, so its jobs wouldn't be sandboxed. |
| `RunnerCannotServeRepo` | The Runner is registered to an org or forge that doesn't include the repository. |
| `AgentNotAllowed` | On the `Repo`: the agent's `allowedRepos` doesn't admit its namespace. |

Each one stops the agent on the repositories it affects. None falls back to a weaker setup.

## Security: keeping the agent in its sandbox

[Agent runners](software-factory-agent-runners.md) limit the job pod. They don't limit what the bot can make *other* runners do, and that is a way out.

### The problem

This comes from reading Forgejo v17.0.2 and Gitea v1.27.3. It hasn't been reproduced on a running forge yet.

- **A push runs the workflows in the pushed commit.** For a `push` event, the forge reads workflow files from the branch that was pushed, not from the default branch (`services/actions/notifier_helper.go` on both).
- **The workflow chooses its runner.** `runs-on` is matched against the labels of every runner that serves the repository, its owner or the instance.
- **Those jobs get secrets.** A run from within the repository gets all of the repository's and the owner's Actions secrets. Only fork PRs are excluded (`CanAccessSecrets` on Forgejo, `GetSecretsOfTask` on Gitea).

A bot with write access can therefore push a branch holding a workflow with `runs-on: ubuntu-latest`. It runs outside the sandbox, with open egress and every secret the repository can see.

Protecting the workflow files isn't enough. If `main` already has a workflow that runs `make test` on every push, the bot only needs to edit the `Makefile`.

### Options

| Option | Stops a new workflow | Stops changed code in existing CI | Cost |
|---|---|---|---|
| **A. Work from a fork.** The bot has read access to the repository and write access to a fork. It opens PRs from there. | Yes: a fork PR gets no secrets, and needs approval to run | Yes, the same way | The operator manages a fork for each repository |
| **B. Agent runners only.** Every runner that can serve the repository is an agent runner. | Yes: there is nowhere else to run | Egress yes, secrets no | Needs a separate org, and no instance-wide runners |
| **C. Protected files.** A branch rule stops the bot changing workflow files. | Yes, if it covers every branch | No | Also blocks people, unless Gitea's bypass list is used |

**Proposal: A.** It uses the boundary both forges already have for code they don't trust. C can be added on top, but isn't enough alone.

**The bot must be a restricted user.** Both forges then always ask for approval before they run a fork PR's workflows (`ifNeedApprovalWith` on Gitea, `userIsExplicitlyTrustedWithPullRequest` on Forgejo). An unrestricted user stops being asked once one of their PRs is merged on Gitea, or once someone chooses to always trust them on Forgejo. `User` has no field for this today, so `bot: true` should set it.

Details the spike has to settle:

- **Who owns the fork.** If the bot owns it, the bot can turn Actions on there, and instance-wide runners would take its jobs. A fork in a separate org, where the bot can write but isn't an admin and Actions is off, avoids that.
- **Permissions.** Can a restricted bot with read access open a PR, on both forges? Can a Forgejo repo-limited token cover both the fork and the repository?
- **`pull_request_target` workflows** run from the base branch with secrets. One that checks out the PR's code gives the sandbox away again. The docs must warn about it.
- **Approval is a person's judgement.** The reviewer has to look at workflow and build file changes *before* approving the run, not only before merging.

## Name

`Agent` would fit the other kinds (`User`, `Org`, `Repo`, `Runner`), but kagent already has an `Agent` kind. The plan treats kagent as a partner, so one cluster may well run both, and `kubectl get agents` would be ambiguous. The name has to be settled before the API is implemented. The kind used for one execution, `AgentRun`, should follow it.

## Open questions

- **Image per agent.** A Runner's label picks the job's image. Can a workflow's `container.image` override it on gitea-runner's Kubernetes backend? If so, the agent could carry its own `image`, and one Runner could serve agents with different tools.
- **Scoped workflows.** Gitea 1.27 can run a workflow from one source repository in others. That would avoid committing a file to every repository. Forgejo 17 has nothing like it, so check whether two mechanisms are worth it.
- **Loops.** A bot with `write:issue` can add the label that starts it. Ignore triggers caused by the agent's own user, and consider a limit on runs per issue.
- **Instructions.** Should the prompt live in the resource, or in the repository, where changes to it are reviewed? The repository looks better, and most agent CLIs already read a file from it.
- **Budgets.** Limits on concurrent runs belong here. Limits on model spending belong to the gateway.

## Entry criteria

- [Bot users](software-factory-bot-users.md) and [agent runners](software-factory-agent-runners.md) have shipped.
- The sandbox escape spike has picked an option.
- The name is settled.
