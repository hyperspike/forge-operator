# Design: agent-scale defaults on `Forge`

Status: outline · Phase 3 of the [software factory plan](software-factory.md)

## Summary

`Forge.spec.profile: Agents` sets defaults for a forge that mostly serves agents: many small pushes, short-lived branches, many concurrent PRs and Actions runs. A preset only sets defaults that the spec doesn't already set. An explicit setting always wins, so the profile can be turned on for an existing Forge without losing anything.

## Candidate defaults

Each one is applied through fields the operator already has, or through `spec.config`. A change rolls the forge pod through the config hash, as any config change does.

| Area | Default under `Agents` | Through |
|---|---|---|
| Queues and cache | Valkey | `spec.valkey: true` |
| Issue indexer | Not bleve, which backs up under load ([Cloudron forum](https://forum.cloudron.io/topic/8423/issue-indexer-queue-not-getting-processed-8000-unfinished-jobs)) | `spec.indexer`. Pairs with the OpenSearch indexer design, which is in review. |
| Merged branches | Deleted after merge | `[repository.pull-request] DEFAULT_DELETE_BRANCH_AFTER_MERGE` |
| Actions runs | A retention period shorter than Gitea 28's default of 400 days | `[actions] RUN_RETENTION_DAYS` |
| Housekeeping | Scheduled `git gc` and archive cleanup | `[cron.git_gc_repos]`, `[cron.archive_cleanup]` |

## Entry criteria

- **A load test.** Many small pushes, short-lived branches and concurrent PRs from a set of bots, run on the minikube kvm2 environment against the default settings and then the preset. Each default stays only if the numbers show it helps. Without the test, the preset would encode guesses.
- **Bots.** [Bot users](software-factory-bot-users.md) exist, so the load test can use realistic identities and tokens.

## Open questions

- Is a named profile the right shape, or should these be documented defaults that users copy? A profile is easy to turn on, but it hides settings; a documented set is visible but drifts. Revisit once the load test shows which defaults matter.
