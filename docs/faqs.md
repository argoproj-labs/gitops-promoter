# Frequently Asked Questions

## Does GitOps Promoter use branches for environments?

You've probably read that [using branches for environments is an anti-pattern](https://medium.com/containers-101/stop-using-branches-for-deploying-to-different-gitops-environments-7111d0632402).
GitOps Promoter does not use branches for environments in the way that causes problems. In fact, GitOps Promoter 
_requires_ that all environments are represented in a single DRY branch.

The problems with using branches for environments are all related to the user experience of managing those branches.
When using GitOps promoter, the user only pushes to a single branch. Hydrated manifests are automatically managed in
environment-specific branches, but the user never has to interact with them directly.

## Does GitOps Promoter support multi Argo CD instances?
Yes, It works with multiple Argo CD instances, whether they are running on the same machine or on different machines.
Promotion is managed through Git, so each Argo CD instance (single or multiple) simply syncs from the relevant Git 
repository as usual.

## How should I bump image tags?

However you want! GitOps Promoter doesn't know how you structure your manifests, so it can't bump image tags, change 
resource limits, or anything else. It's up to you to decide how to manage your manifests.

What GitOps Promoter _does_ do is make sure that your changes are applied to all environments in a consistent way. So if
you bump an image tag in a Kustomize base or in a global Helm values file, GitOps Promoter will make sure that change is
applied to all environments.

By focusing on the promotion part and leaving manifest manipulation to other tools, GitOps Promoter is able to reliably
handle whatever manifest structure your organization prefers.

## Do I need Argo CD to use GitOps Promoter?
No, GitOps Promoter works with any tools that can provide hydrated manifests in Git.
Check the [Custom Hydration](advanced-usage/custom-hydrator.md) documentation for more details.

## Why weren't my re-hydrated manifests promoted?

Some hydrators, including the Argo CD Source Hydrator starting in Argo CD 3.7, can push new manifests without a new DRY
commit, for example after a hydrator upgrade or a remote chart change. GitOps Promoter promotes DRY commits, so these
re-hydrated manifests stay on the proposed branch until a DRY commit changes that environment's manifests. To release
them sooner, push a DRY commit that changes the manifests, such as bumping a Kustomize label. See
[Re-hydrating a DRY Commit](advanced-usage/custom-hydrator.md#6-re-hydrating-a-dry-commit-allowed-not-promoted).

## Why Should I use Webhooks?

Webhooks allow GitOps Promoter to react to events from your Git repository in real-time. This means that when you push
a new commit, GitOps Promoter can start the promotion process immediately, rather than waiting for a scheduled poll.
Using webhooks can lead to faster deployments and a more responsive development process. Additionally, webhooks can
reduce the load on your Git server by eliminating the need for frequent polling.

## How does GitOps Promoter handle concurrent releases?

GitOps Promoter always works on releasing the latest DRY commit. If a new commit is pushed while another commit is still
moving through environments, GitOps Promoter stops working on the old commit and waits for the new commit to work its
way through the environments.

This model has some major advantages.

1. **Simplicity**: The user never has to think about the progress of commits other than the most recent one. After 
   pushing a commit, they know that higher environments will hold their current state while the new change works its way
   through the environments.

2. **Ease of use**: The pending change is always represented as a simple PR from the HEAD of the proposed branch to the 
   HEAD of the active branch. Hotfixes require simply clicking "Merge" on the PR to promote the change to a given 
   environment.

3. **Reliability**: Concurrent releases would require somehow queueing commits (in a series of PRs or some other state
   store). The implementation would be far more complex and error-prone.

The "release latest" model has some drawbacks.

1. **Delays in high-churn applications**: Frequent changes could delay releases to higher environments. An environment
   must wait the sum of all previous environments' delays before receiving a change. If commits arrive faster than that
   sum, the environment will wait at an old state until a change can clear all prior environments.

2. **Skipped commits**: There's no guarantee that every change will be released to every environment. For example, if 
   the second environment is running commit A, and active commit statuses never pass for commits B and C, then the 
   second environment will never see commits B and C. It will skip straight to D. This could confuse for users who are
   used to a queue-based deployment. It may make it more difficult to diagnose which commit caused a problem in a given
   environment.

For most use cases, these tradeoffs are worth it.

To mitigate the downsides, try to speed up active commit statuses (maybe by shifting more of those validations left) or
adopting a "slower" release model, such as by batching multiple changes in a single DRY commit.

Once the "release latest" model is validated in production environments, we may consider adding a queue-based model for
users who need it.

## Why does a git command fail with "Operation too slow"?

GitOps Promoter tells git to give up on an HTTP request that receives less than 1 byte per second for 300 seconds.
Without that limit, a git server that accepts the connection and then stops answering would hold one of the
controller's workers until the server hung up.

A git server that is still preparing a large fetch sends only a few bytes every 5 seconds, which can measure as less
than 1 byte per second. A healthy server that needs more than 5 minutes to prepare a fetch can therefore be cut off too.

If a proxy between the controller and your git server holds back the whole response before passing it on, a large
fetch can also stay silent for longer than that.

In either case, set `GIT_HTTP_LOW_SPEED_TIME` (seconds) and `GIT_HTTP_LOW_SPEED_LIMIT`
(bytes per second) in the controller's environment to change the limit. `GIT_HTTP_LOW_SPEED_LIMIT=0` turns it off.
