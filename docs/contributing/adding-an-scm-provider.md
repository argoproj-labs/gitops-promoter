# Adding an SCM provider

GitOps Promoter talks to source control systems through small Go packages under `internal/scms/`. Each integration typically implements:

- `scms.CommitStatusProvider` (`internal/scms/commitstatus.go`) — create or update commit statuses / checks for promotion gates.
- `scms.PullRequestProvider` (`internal/scms/pullrequest.go`) — open, update, merge, close, and list pull requests for change transfer.

You also wire the provider into the controller layer (constructor selection from `ScmProvider` / `ClusterScmProvider` spec, RBAC, and tests). Follow existing providers (for example `internal/scms/github/`) as a template for structure and error handling.

## Honor the pull request merge method

`Merge` must merge with the method in `PullRequest.spec.merge` (see
[Pull Request Merge Method](../advanced-usage/pull-request-merge-method.md)). Use `pullRequest.Spec.Merge.IsSquash()`
to pick the provider's squash option, and otherwise create a merge commit. If the provider's merge API falls back to the
repository's default strategy, request a merge commit when `pullRequest.Spec.Merge.IsMerge()` is true. Either way,
return the merged target SHA in `scms.MergeResult.CommitSHA`, or leave it for `Get` to recover.

## Record every SCM API call with `metrics.RecordSCMCall`

Any code path that performs an **SCM HTTP API** request that should show up in operator metrics and optional debug logs **must** call `metrics.RecordSCMCall` in `internal/metrics/metrics.go` once per logical request, after the call completes (success or failure), with the HTTP status code and elapsed time. That keeps [`scm_calls_total`](../monitoring/metrics.md#scm_calls_total) / [`scm_calls_duration_seconds`](../monitoring/metrics.md#scm_calls_duration_seconds) accurate and emits the structured **`SCM API call`** debug line described in [SCM API call logs](../monitoring/logs.md#scm-api-call-logs).

Do **not** skip this for “small” calls: if it hits the provider’s REST API and counts toward rate limits, record it.

- Use the `context.Context` passed into your provider method so logging inherits reconcile fields where applicable.
- Pass the resolved [`GitRepository`](../crd-specs.md) object (same as other providers: load via `utils.GetGitRepositoryFromObjectKey` in `internal/utils/utils.go` or equivalent).
- Set `api` to `metrics.SCMAPICommitStatus`, `metrics.SCMAPIPullRequest`, or `metrics.SCMAPIProvider` (provider-specific calls outside those Promoter APIs), and `operation` to the closest `metrics.SCMOperation` value in `internal/metrics/metrics.go` (`create`, `update`, `merge`, `close`, `list`, `get`). GitHub-specific provider calls use `metrics.GitHubSCMProviderOperation` instead, for example `get-org-installation`.
- If the client returns no response on error, map to a sensible status code (existing providers often use `500`) so the metric still has a code label.
- **GitHub only:** you can pass non-nil `rateLimit` built from the GitHub client’s rate object (see `internal/scms/github/utils.go`); other providers usually pass `nil`.

### Example: call the SCM API, record metrics, then handle errors

Structure each operation like this: start a timer, invoke the provider SDK, choose an HTTP status code for the metric (from the response or a safe default on failure), call **`RecordSCMCall` once** for that round trip, then return or wrap **`err`**.

**Pattern when the SDK returns a response with `StatusCode`** (most common: record the real code when you have it; still handle `err` after):

```go
start := time.Now()
pullRequest, resp, err := giteaClient.CreatePullRequest(owner, repo, opts)
if resp != nil {
    metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationCreate,
        resp.StatusCode, time.Since(start), nil)
}
if err != nil {
    return "", err
}
// use pullRequest…
```

See `internal/scms/gitea/pullrequest.go` (`Create`) for this shape. If `err != nil` and `resp == nil`, add a fallback `RecordSCMCall` with a synthetic status code so failures still appear in metrics (several providers use `500` or parse errors as in Bitbucket Cloud’s `parseErrorStatusCode`).

**Pattern when the SDK does not expose an HTTP response** (single `RecordSCMCall`, same code path for success and failure):

```go
start := time.Now()
createdPR, err := gitClient.CreatePullRequest(ctx, createArgs)

statusCode := 201 // success status for this RPC; pick what matches the API
if err != nil {
    statusCode = 500 // or map from err / provider-specific helpers
}
metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationCreate,
    statusCode, time.Since(start), nil)
if err != nil {
    return "", fmt.Errorf("failed to create pull request: %w", err)
}
// use createdPR…
```

This matches `internal/scms/azuredevops/pullrequest.go` (`Create`) and `internal/scms/bitbucket_cloud/commit_status.go` (`Set`).

Pick `metrics.SCMAPICommitStatus`, `SCMAPIPullRequest`, or `SCMAPIProvider` and the right `metrics.SCMOperation` for each method. GitHub-specific provider calls pass a `metrics.GitHubSCMProviderOperation` instead. For GitHub, pass `getRateLimitMetrics(response.Rate)` as the last argument instead of `nil` where the client exposes rate metadata. Those gauges include `scm_account` from `GitRepository.spec.github.owner`, lowercased, so each App installation keeps its own series. Provider-scoped calls that use a different token budget, such as GitHub App installation listing, pass `nil` so they do not overwrite the installation-token gauges. Other providers pass `nil` until they record a rate limit; their `scm_account` stays empty because the provider credential is the bucket.

## User-facing metrics and docs

If you introduce **new** Prometheus metrics (unusual for a new provider), register them in `internal/metrics/metrics.go` and document them in [Metrics](../monitoring/metrics.md). For `RecordSCMCall`, the existing `scm_calls_*` metrics already cover new providers.

## Testing against the test SCM server

Teach the [test SCM server](test-scm-server.md) the new provider's API and webhook format. Then add the provider to its
contract, webhook and e2e tables, so the real implementation is exercised end to end in CI.
