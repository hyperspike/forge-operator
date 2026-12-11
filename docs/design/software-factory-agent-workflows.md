# Design: agent workflows seeded into repos

Status: outline · Phase 2 of the [software factory plan](software-factory.md)

> `Repo.spec.agentWorkflows` is replaced by the [agent resource](software-factory-agent.md), which runs one workflow from the agent's own repository and commits nothing to the repositories it works on. The notes on forge access, model access, prompt order and security below still apply. The committing rules don't.

## Summary

`Repo.spec.agentWorkflows` commits versioned workflow templates into a repository. A template is the cheapest working issue-to-PR loop: a writer labels an issue, a job on an [agent runner](software-factory-agent-runners.md) runs the user's agent CLI as a [bot](software-factory-bot-users.md), and the bot opens a PR. The operator ships the templates, but never the agent CLI, which comes from the runner image.

```yaml
apiVersion: hyperspike.io/v1
kind: Repo
spec:
  agentWorkflows:
  - template: issue-to-pr        # or: pr-review
    version: 1
    runsOn: agent
    tokenSecret: AGENT_TOKEN     # an Actions secret on this repo
    command: ["claude", "-p"]    # the agent CLI in the runner image
```

## Design outline

- **Templates.**
  - `issue-to-pr` triggers on `issues: labeled` with the label `agent`. Forgejo's name for that event may be `label_updated`; see the open questions.
  - `pr-review` triggers on `pull_request` and runs PR-Agent's Gitea provider.
  - Templates are embedded in the operator, versioned, and rendered per forge: `.gitea/workflows/` on Gitea, `.forgejo/workflows/` on Forgejo.
- **Forge access.** The templates use `tea`, or the forge's [MCP server](software-factory-mcp.md) when there is one, never GraphQL, which Forgejo lacks. The bot token comes from `secrets.<tokenSecret>`.
- **Model access.** The template maps `MODEL_GATEWAY_URL` onto the variable its agent CLI reads, such as `ANTHROPIC_BASE_URL` or `OPENAI_BASE_URL`.
- **Prompt prefix order.** The template assembles the context in a fixed order: system prompt, tool definitions, repository context pinned to the commit, then the task. That keeps runs on the same commit cacheable, both for self-hosted prefix caching and for hosted providers' prompt caches. See the [report](../reports/Code%20factories%20for%20forge%20operator.md#kv-cache-aware-routing-makes-self-hosted-models-pay-for-agents).
- **Committing.** The operator writes the file through the contents API as the admin, on the default branch, but only when the file is missing or still matches the last version the operator wrote. It records that version's hash in `status`. A file someone has edited is never overwritten: the Repo reports `AgentWorkflowModified`. If branch protection blocks the admin's push, the Repo reports `AgentWorkflowBlocked`. The operator doesn't bypass protection.

## Security

- **The issue body is untrusted input.** Whoever can write an issue can try to steer an agent that holds a write token. The trigger is therefore a label, which only users with write access can apply, not a mention or a comment anyone can post. Mention triggers are out of scope until there is a way to check who mentioned the bot.
- **Fork PRs.** Neither forge passes secrets to workflows triggered by PRs from forks. `pr-review` must therefore not depend on the bot token for fork PRs, or it must run on `pull_request_target`, with the usual risks. Decide when the template is written.
- **The bot can change what CI runs.** A pushed branch runs its own workflows, on any runner that serves the repository. See [keeping the agent in its sandbox](software-factory-agent.md#security-keeping-the-agent-in-its-sandbox).
- **Branch protection is the backstop.** The bot pushes a branch and opens a PR. It never pushes to protected branches. The docs pair each template with a `Repo.spec.branchProtections` example that requires a human approval.

## Open questions

- **Forgejo's event names.** The report took `label_updated` and `pull_request_comment` from an issue thread. Check them against a live Forgejo 17 before writing the templates.
- **Upgrading templates.** Should a new template version be committed automatically, or only when `version` is raised in the spec? Raising `version` makes upgrades explicit and fits the "never overwrite" rule.
