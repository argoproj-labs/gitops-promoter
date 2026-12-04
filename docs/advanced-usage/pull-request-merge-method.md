# Pull Request Merge Method

By default, GitOps Promoter merges promotion pull requests with a **merge commit**. To land each promotion as a
single **squash commit** on the environment branch, set `spec.pullRequest.merge.method` to `squash` on the
PromotionStrategy.

## Configure on PromotionStrategy

```yaml
apiVersion: promoter.argoproj.io/v1alpha1
kind: PromotionStrategy
metadata:
  name: my-app
spec:
  gitRepositoryRef:
    name: my-repo
  pullRequest:
    merge:
      method: squash   # merge (default) | squash
  environments:
    - branch: environment/dev
    - branch: environment/prod
```

The method applies to every environment in the strategy.

## How it works

1. **PromotionStrategy → ChangeTransferPolicy**: `spec.pullRequest` (including `merge`) is copied to each CTP.
2. **ChangeTransferPolicy → PullRequest**: The CTP controller writes the method to `PullRequest.spec.commit.mergeMethod`.
   An unset method leaves the field empty, which means `merge`.
3. **PullRequest → SCM**: When the promoter merges the pull request (auto-merge), the SCM provider uses the method:

| SCM | `merge` | `squash` |
|-----|---------|----------|
| GitHub | `merge_method: merge` | `merge_method: squash` |
| GitLab | `squash: false` | `squash: true` (with `squash_commit_message`) |
| Gitea / Forgejo | `Do: merge` | `Do: squash` |
| Bitbucket Cloud | repository default | `merge_strategy: squash` |
| Bitbucket Data Center | `no-ff` strategy | `squash` strategy |
| Azure DevOps | repository default (no-fast-forward) | `mergeStrategy: squash` |

The method only affects merges the promoter performs. Pull requests merged by a person or an external bot (for example
with `autoMerge: false`) use whatever method that person or bot chooses.

> [!IMPORTANT]
> The SCM repository must allow squash merges (for example GitHub's "Allow squash merging", GitLab's squash option, or
> the Bitbucket Data Center "Squash" merge strategy). If it does not, the merge fails and the PullRequest emits a
> merge failure event.

## What changes on the branches

A squash commit has a single parent: the previous environment branch tip. The proposed (`<environment>-next`) branch's
history is therefore not part of the environment branch after a squash. On the next promotion, the ChangeTransferPolicy
controller detects that the proposed and active branches have diverged and merges the active branch back into the
proposed branch with the "ours" strategy (keeping the proposed content) before the pull request is merged. Expect one
such `Merge ... (ours)` commit on each proposed branch per promotion.

Promotion history is unaffected: the history note is written on the squash commit that landed on the environment branch,
and the commit message (with the promoter's trailers) becomes the squash commit's message.
