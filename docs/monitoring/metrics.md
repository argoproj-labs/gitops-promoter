# Metrics

GitOps Promoter produces metrics counter and histogram metrics for all network-bound operations.

> [!IMPORTANT]
> The metrics produced by GitOps Promoter are subject to change as the project evolves until the 1.0 release. 
> Please refer to this document for the latest metrics.

## Reducing cardinality

`git_operations_total`, `git_operations_duration_seconds`, `scm_calls_total`, and `scm_calls_duration_seconds` carry
`git_repository` and `git_repository_namespace` labels, so their series count grows with the number of GitRepositories.
The `_duration_seconds` histograms multiply that again by their bucket count. Use `spec.metrics.labels.gitRepository`
in the ControllerConfiguration to choose which of these four metrics set those labels:

```yaml
spec:
  metrics:
    labels:
      gitRepository: Counters
```

* `All` (default): all four metrics set the GitRepository labels.
* `Counters`: only `git_operations_total` and `scm_calls_total` set them. The `_duration_seconds` histograms are
  aggregated across repositories, so per-repository rates and errors and overall latency percentiles stay available.
* `None`: none of the four metrics set them.

Where a metric doesn't set the GitRepository labels, the label names remain but their values are empty, so a selector
such as `git_repository=""` matches the aggregated series. The `scm_calls_rate_limit_*` gauges never carry these labels.
Changing the setting resets the metrics whose labels change.

## git_operations_total

A counter of git operations.

Labels:

* `git_repository`: The name of the GitRepository resource associated with the operation.
* `git_repository_namespace`: Namespace of that GitRepository.
* `scm_provider`: The name of the referenced SCM provider resource (`spec.scmProviderRef.name`).
* `scm_provider_namespace`: Namespace of that SCM provider. Empty when `scm_provider_kind` is `ClusterScmProvider`. A namespaced provider is in the same namespace as the GitRepository.
* `scm_provider_kind`: The kind of that reference: `ScmProvider` (namespaced) or `ClusterScmProvider` (cluster-scoped).
* `operation`: The type of git operation: `clone` (creating the local copy of a repository, once per repository and SCM provider; it uses no network), `fetch`, `fetch-notes`, `push` (a branch push: conflict resolution or a restore), `push-notes`, or `ls-remote`.
* `result`: Whether the operation succeeded (success, failure).

## git_operations_duration_seconds

A histogram of the duration of git operations.

Labels:

* `git_repository`: The name of the GitRepository resource associated with the operation.
* `git_repository_namespace`: Namespace of that GitRepository.
* `scm_provider`: The name of the referenced SCM provider resource (`spec.scmProviderRef.name`).
* `scm_provider_namespace`: Namespace of that SCM provider. Empty when `scm_provider_kind` is `ClusterScmProvider`. A namespaced provider is in the same namespace as the GitRepository.
* `scm_provider_kind`: The kind of that reference: `ScmProvider` or `ClusterScmProvider`.
* `operation`: The type of git operation: `clone` (creating the local copy of a repository, once per repository and SCM provider; it uses no network), `fetch`, `fetch-notes`, `push` (a branch push: conflict resolution or a restore), `push-notes`, or `ls-remote`.
* `result`: Whether the operation succeeded (success, failure).

## git_subprocesses_total

A counter of the git subprocesses the controller runs. One `git_operations_total` operation such as a fetch is one
subprocess, but most git work (reading refs, objects and notes, updating local refs) runs local subprocesses that
`git_operations_total` doesn't count. These metrics have no repository labels, so their series count doesn't grow with
the number of GitRepositories.

Labels:

* `subcommand`: The git subcommand, for example `fetch`, `push`, `rev-parse`, `cat-file`, `update-ref` or `notes`.
* `result`: Whether the subprocess succeeded (success, failure). A subprocess that exits non-zero or fails to start is
  a failure. Some failures are expected, for example looking up a ref that doesn't exist.

## git_subprocess_seconds_total

A counter of the total wall-clock seconds git subprocesses ran, from start to exit. Divide its rate by the rate of
`git_subprocesses_total` for the average duration of a subcommand.

Labels:

* `subcommand`: The git subcommand.

## git_subprocess_cpu_seconds_total

A counter of the total CPU seconds used by git subprocesses, including the helpers each one started and waited for (for
example `git-remote-https` and `index-pack` under `git fetch`). Its rate is the number of CPU cores git is using.

Labels:

* `subcommand`: The git subcommand.
* `mode`: `user` or `system` CPU time.

## scm_calls_total

A counter of SCM API calls.

Labels:

* `git_repository`: The name of the GitRepository resource associated with the operation. Empty when the call is scoped to the SCM provider only (for example GitHub App installation lookup).
* `git_repository_namespace`: Namespace of that GitRepository. Empty when the call is scoped to the SCM provider only.
* `scm_provider`: The name of the SCM provider in scope. For GitRepository-scoped calls, this is `spec.scmProviderRef.name`.
* `scm_provider_namespace`: Namespace of that SCM provider. Empty when `scm_provider_kind` is `ClusterScmProvider`. For a GitRepository, a namespaced provider is in the same namespace as the repository. Provider-only calls use the `ScmProvider` namespace.
* `scm_provider_kind`: The kind of the SCM provider in scope. For GitRepository-scoped calls, this is the kind in `spec.scmProviderRef`. Provider-only calls use the resource kind (`ScmProvider` or `ClusterScmProvider`).
* `api`: The SCM API being called (`CommitStatus`, `PullRequest`, or `Provider` for provider-specific calls outside those Promoter APIs, such as GitHub App installation lookup).
* `operation`: The type of SCM operation.
  * For CommitStatus, this is always create.
  * For PullRequest, this is create, update, merge, close, list, get, create-label, list-labels, add-labels, or remove-labels. GitHub records `list-labels` once per page when listing repository labels.
  * `get-org-installation` and `get-user-installation` are `GitHubSCMProviderOperation`s, recorded with `api` `Provider` when resolving a GitHub App installation ID for a repository owner. `get-user-installation` is only called when the owner is not an organization. They do not update the rate-limit gauges.
* `response_code`: The HTTP response code.

## scm_calls_duration_seconds

A histogram of the duration of SCM API calls.

Labels:

* `git_repository`: The name of the GitRepository resource associated with the operation. Empty when the call is scoped to the SCM provider only (for example GitHub App installation lookup).
* `git_repository_namespace`: Namespace of that GitRepository. Empty when the call is scoped to the SCM provider only.
* `scm_provider`: The name of the SCM provider in scope. For GitRepository-scoped calls, this is `spec.scmProviderRef.name`.
* `scm_provider_namespace`: Namespace of that SCM provider. Empty when `scm_provider_kind` is `ClusterScmProvider`. For a GitRepository, a namespaced provider is in the same namespace as the repository. Provider-only calls use the `ScmProvider` namespace.
* `scm_provider_kind`: The kind of the SCM provider in scope. For GitRepository-scoped calls, this is the kind in `spec.scmProviderRef`. Provider-only calls use the resource kind (`ScmProvider` or `ClusterScmProvider`).
* `api`: The SCM API being called (`CommitStatus`, `PullRequest`, or `Provider` for provider-specific calls outside those Promoter APIs, such as GitHub App installation lookup).
* `operation`: The type of SCM operation.
  * For CommitStatus, this is always create.
  * For PullRequest, this is create, update, merge, close, list, get, create-label, list-labels, add-labels, or remove-labels. GitHub records `list-labels` once per page when listing repository labels.
  * `get-org-installation` and `get-user-installation` are `GitHubSCMProviderOperation`s, recorded with `api` `Provider` when resolving a GitHub App installation ID for a repository owner. `get-user-installation` is only called when the owner is not an organization. They do not update the rate-limit gauges.
* `response_code`: The HTTP response code.

## webrequest_commit_status_http_requests_total

A counter of completed outbound HTTP round-trips from `WebRequestCommitStatus` reconciliation. It increments once after `http.Client.Do` succeeds. There is no increment when `Do` fails, the response is nil, the body read fails, or reconciliation fails before `Do` (for example during template rendering or authentication setup).

Labels:

* `namespace`: Namespace of the `WebRequestCommitStatus` resource.
* `name`: Name of the `WebRequestCommitStatus` resource.
* `response_code`: The HTTP status code on the response (for example `200`, `404`, `500`).

Each distinct combination of labels is its own Prometheus time series. Clusters with very many `WebRequestCommitStatus` objects or many different status codes should expect proportionally more series.

## webrequest_commit_status_http_request_duration_seconds

A histogram of elapsed time from `http.Client.Do` through finishing `io.ReadAll` on the response body, for the same successful round-trips counted by `webrequest_commit_status_http_requests_total`.

Labels:

* `namespace`: Namespace of the `WebRequestCommitStatus` resource.
* `name`: Name of the `WebRequestCommitStatus` resource.
* `response_code`: Same semantics as for `webrequest_commit_status_http_requests_total`.

## scm_calls_rate_limit_limit

A gauge for the rate limit of SCM API calls.

This metric is currently only produced for GitHub calls authenticated with an installation token. GitHub App installation listing does not update it.

Labels:

* `scm_provider`: The name of the referenced SCM provider resource (`spec.scmProviderRef.name`).
* `scm_provider_namespace`: Namespace of that SCM provider. Empty when `scm_provider_kind` is `ClusterScmProvider`. For a GitRepository, a namespaced provider is in the same namespace as the repository.
* `scm_provider_kind`: The kind of that reference: `ScmProvider` or `ClusterScmProvider`.
* `scm_account`: The account whose rate-limit bucket this sample belongs to, when that account is finer than the provider credential. For GitHub this is `spec.github.owner` (the org or user the App is installed on), lowercased because GitHub treats that login as case-insensitive. Other providers leave this empty because the credential is the whole bucket.

## scm_calls_rate_limit_remaining

A gauge for the remaining rate limit of SCM API calls.

This metric is currently only produced for GitHub calls authenticated with an installation token. GitHub App installation listing does not update it.

Labels:

* `scm_provider`: The name of the referenced SCM provider resource (`spec.scmProviderRef.name`).
* `scm_provider_namespace`: Namespace of that SCM provider. Empty when `scm_provider_kind` is `ClusterScmProvider`. For a GitRepository, a namespaced provider is in the same namespace as the repository.
* `scm_provider_kind`: The kind of that reference: `ScmProvider` or `ClusterScmProvider`.
* `scm_account`: The account whose rate-limit bucket this sample belongs to, when that account is finer than the provider credential. For GitHub this is `spec.github.owner` (the org or user the App is installed on), lowercased because GitHub treats that login as case-insensitive. Other providers leave this empty because the credential is the whole bucket.

## scm_calls_rate_limit_reset_remaining_seconds

A gauge for the remaining seconds until the SCM API rate limit resets.

This metric is currently only produced for GitHub calls authenticated with an installation token. GitHub App installation listing does not update it.

Labels:

* `scm_provider`: The name of the referenced SCM provider resource (`spec.scmProviderRef.name`).
* `scm_provider_namespace`: Namespace of that SCM provider. Empty when `scm_provider_kind` is `ClusterScmProvider`. For a GitRepository, a namespaced provider is in the same namespace as the repository.
* `scm_provider_kind`: The kind of that reference: `ScmProvider` or `ClusterScmProvider`.
* `scm_account`: The account whose rate-limit bucket this sample belongs to, when that account is finer than the provider credential. For GitHub this is `spec.github.owner` (the org or user the App is installed on), lowercased because GitHub treats that login as case-insensitive. Other providers leave this empty because the credential is the whole bucket.

## webhook_processing_duration_seconds

A histogram of the duration of webhook processing.

"Processing" refers to the time taken to handle a webhook request, including any logic to find a ChangeTransferPolicy.
It excludes the time taken to call the k8s API to set the reconcile annotation on the ChangeTransferPolicy, since that
isn't in the webhook server's control.

Labels:

* `ctp_found`: Whether a ChangeTransferPolicy was found for the webhook (true, false). May be false for error conditions, so check the response code.
* `response_code`: The HTTP response code of the webhook processing. 204 is the success code, which may be returned even if no ChangeTransferPolicy was found.

## webhook_miss_retry_pending

A gauge of the current number of in-flight async webhook miss-retry goroutines.

When a push webhook does not match any ChangeTransferPolicy on the first lookup, the receiver returns `204` immediately
and may retry the field-index lookup in the background (bounded concurrency, exponential backoff, overall deadline).
This gauge is the occupancy of that retry queue (0 when idle, up to the maximum of 256 pending retries; further
misses are dropped while at capacity).

No labels.

## promoter_finalizer_dependent_resources

A gauge of the current number of dependent resources preventing deletion of a resource.

This metric is set when a deletion is blocked and shows how many dependent resources are preventing the deletion. The gauge is automatically cleared (deleted) when the finalizer is successfully removed.

Labels:

* `resource_type`: The type of resource being deleted (GitRepository, ScmProvider, ClusterScmProvider).
* `resource_name`: The name of the resource being deleted.
* `namespace`: The namespace of the resource being deleted (empty for cluster-scoped resources).

## application_watch_events_handled_total

A counter for the number of times the ArgoCD application watch event handler is called. This metric increments each time the controller processes an Argo CD application event.

No labels.

## promoter_kubernetes_resources

A gauge of how many `promoter.argoproj.io` custom resources currently exist in the **local** Kubernetes cluster, broken out by API kind and readiness (for example `PromotionStrategy`, `GitRepository`).

The controller refreshes this metric on a fixed interval (30 seconds) by reading from the controller informer stores (no per-tick API list calls). It does **not** count resources on remote clusters that are reconciled only through multicluster configuration. `ControllerConfiguration` is omitted (it is a singleton). When the controller runs with [namespace scope](../advanced-usage/multi-tenancy.md) (`ControllerConfiguration.spec.scope: Namespace`), the cache is limited to the controller install namespace, so namespaced kinds are counted only in that namespace; cluster-scoped kinds such as `ClusterScmProvider` are still counted cluster-wide. `ClusterScmProvider` is not counted when `spec.clusterScmProvider.mode` is `Disabled`.

If reading from the informer store fails for a kind, that kind's gauge is set to `0` for all readiness values and an error is logged.

Labels:

* `kind`: Kubernetes API kind of the custom resource (matches the root CRDs reconciled by GitOps Promoter except `ControllerConfiguration`, such as `ArgoCDCommitStatus`, `ChangeTransferPolicy`, `ClusterScmProvider`, `CommitStatus`, `GitCommitStatus`, `GitRepository`, `PromotionStrategy`, `PullRequest`, `RestoreActiveCommit`, `ScmProvider`, `TimedCommitStatus`, `WebRequestCommitStatus`).
* `readiness`: Status of the `Ready` condition on the resource. One of `True`, `False`, `Unknown`, or `""` (empty string, when the `Ready` condition is not present on the resource).
