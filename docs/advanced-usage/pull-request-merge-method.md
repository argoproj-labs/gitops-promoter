# Pull Request Merge Method

GitOps Promoter can merge promotion pull requests with a merge commit (`merge`) or as a single **squash commit**
(`squash`). Set `spec.pullRequest.merge.method` on the PromotionStrategy to choose; `merge` is the default when you set
`merge` without a method.

If you leave out `spec.pullRequest.merge` entirely, GitOps Promoter keeps its existing behavior: it does not ask for a
merge strategy on Bitbucket Cloud or Azure DevOps, so those SCMs may apply the repository's default merge strategy or
branch policy, which may be squash. Elsewhere it does not squash. Set `method: merge` to request a merge commit on
Bitbucket Cloud and Azure DevOps too.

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

The method applies to every environment in the strategy. It only affects pull requests that GitOps Promoter merges
itself (auto-merge). Pull requests merged by a person or an external bot (for example with `autoMerge: false`) use
whatever method that person or bot chooses.

## Merge methods

### `merge`

The pull request is merged with a merge commit, so the environment branch contains the proposed branch's history.

On GitLab, the project's merge method setting decides what a non-squash merge does: a project set to fast-forward
merges fast-forwards the environment branch instead of creating a merge commit. GitOps Promoter cannot override that
setting.

### `squash`

The pull request's changes land on the environment branch as a single new commit, so the environment branch does not
contain the proposed branch's history. On GitLab projects that use merge commits, GitLab wraps the squash commit in a
merge commit, so the environment branch tip is a merge commit whose second parent is the squash commit.

> [!IMPORTANT]
> The SCM repository must allow squash merges (for example GitHub's "Allow squash merging", GitLab's squash option, or
> the Bitbucket Data Center "Squash" merge strategy). If it does not, the merge fails and the PullRequest emits a
> merge failure event.

Because the environment branch does not contain the proposed branch's history after a squash, the next promotion's
proposed branch may conflict with the environment branch. GitOps Promoter resolves this the same way it resolves any
other divergence: it merges the environment branch into the proposed branch, keeping the proposed content, before
merging the next pull request. This pushes a merge commit directly to the proposed (`<environment>-next`) branch, so
the proposed branches must not require linear history.
