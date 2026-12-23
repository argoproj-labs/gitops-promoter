# GitHub required checks gate

This gate holds a promotion until every required check on the proposed commit has passed in GitHub. You choose what
"required" means:

- **GitHub's list (default):** the checks required by branch protection or rulesets on the environment branch.
- **Your own list:** written in the gate, for repositories that don't use GitHub's required checks.
- **Both.**

The result is an ordinary promoter commit status, for example `Waiting for 1 of 3 required checks: e2e`.

## How it works

```mermaid
flowchart TD
    A[Once a minute, or when the PromotionStrategy changes] --> B{Time to ask GitHub?}
    B -- No --> C[Keep the last result]
    B -- Yes --> D[One GraphQL request for all environments with an open pull request]
    D --> E{Did GitHub answer?}
    E -- No --> F[Keep the last result for this commit, retry later]
    E -- Yes --> G[Compare the required checks with the results]
    G --> H[Set success, pending or failure per environment]
    H --> I[Save the result and when to ask again]
```

| Situation | Phase |
| --- | --- |
| Every required check passed. Skipped and neutral count as passed, as they do in GitHub | `success` |
| Nothing is required for the branch | `success` |
| A required check failed, was cancelled or timed out | `failure` |
| A required check is running, or hasn't reported at all | `pending` |
| GitHub returned an error | The last result for this commit, or `pending` if there is none |
| There is no open pull request | The last result for this commit, or `pending` if there is none |

A `failure` isn't final. When someone re-runs the check, the gate picks up the new result.

## Set it up

1. **Give the GitHub App access.** The gate uses the App from your `ScmProvider`. The promoter already needs `Checks`
   permission. If any of your checks are commit statuses rather than check runs, also give the App read access to
   `Commit statuses`.
2. **Edit [`webrequestcommitstatus.yaml`](webrequestcommitstatus.yaml).** Change the lines marked `<-- EDIT`: the
   PromotionStrategy name, the repository owner, and the repository name.
3. **Add the gate to your PromotionStrategy.** List the key `github-required-checks` under `proposedCommitStatuses`,
   as in [`promotionstrategy.yaml`](promotionstrategy.yaml).
4. **Apply both, then [check that the App can see your rules](#check-that-the-app-can-see-your-rules).** Don't skip
   this. If GitHub reports no required checks, the gate passes.

For GitHub Enterprise Server, also change `urlTemplate` to `https://<domain>/api/graphql`, with the same domain as in
your `ScmProvider`.

### Check that the App can see your rules

Open a promotion pull request on a branch that has required checks, and look at the gate:

```bash
kubectl get webrequestcommitstatus github-required-checks \
  -o jsonpath='{.status.promotionStrategyContext.successOutput.environments}' | jq
```

The `summary` should count your required checks. If it says `No checks are required for this branch`, GitHub isn't
showing the App any required checks. Run this query with a token for the same App to see what it gets:

```graphql
query {
  repository(owner: "my-org", name: "my-repo") {
    ref(qualifiedName: "refs/heads/environment/production") {
      refUpdateRule { requiredStatusCheckContexts }
      rules(first: 100) { nodes { type } }
    }
  }
}
```

If your rules are missing from the answer, use [your own list](#use-your-own-list) instead. It doesn't depend on what
the App can see.

## Use your own list

Edit `requiredChecks` in the `SETTINGS` block. Use the name that GitHub shows on the commit. For GitHub Actions, that is
the job name.

```js
let requiredChecks = {
  "*": ["build"],                              // every branch without its own entry
  "environment/production": ["build", "e2e"],  // only this branch
};
```

A branch with no entry uses GitHub's list. So does a branch with an empty entry (`[]`), which lets one branch opt out of
`"*"`.

`requiredChecksMode` decides what happens on branches where you do have a list:

| Mode | Required checks |
| --- | --- |
| `"replace"` (default) | Only your list |
| `"merge"` | GitHub's list and yours |

Any other value works like `"merge"`, so a typo makes the gate stricter, never looser.

GitHub still applies its own rules when the promoter merges the pull request. With `"replace"`, a check that GitHub
requires but you left out can still block the merge there.

## A walk through the YAML

[`webrequestcommitstatus.yaml`](webrequestcommitstatus.yaml) is commented from top to bottom. These are its parts, in the
order they run:

1. **`mode.trigger`** decides whether to ask GitHub. It looks for environments with an open pull request, then checks
   whether one of them is due. The success step saved that time earlier, so the trigger only compares it with the clock.
2. **`httpRequest`** builds the GraphQL query, with two lookups per environment: the branch, for its rules, and the
   proposed commit, for its results.
3. **`success.when.variables`** does the real work, in three steps: did GitHub answer, how much request budget is left,
   and what is the result for each environment.
4. **`success.when.expression`** and **`output`** hand the phases to the promoter and save the rest for next time.
5. **`descriptionTemplate`** shows the summary, and the error if there is one.

The expressions use the [expr language](https://expr-lang.org/docs/language-definition). `?.` and `??` handle missing
values: `a?.b ?? "x"` means "`b` of `a`, or `x` if either is missing".

### One promotion, step by step

Production requires `build` and `e2e`, and staging has to be healthy first.

| Time | What happens | Request? | Status on production |
| --- | --- | --- | --- |
| 14:00 | The pull request opens | Yes | `Waiting for 2 of 2 required checks: build, e2e` |
| 14:03 | `build` passes, but staging isn't healthy yet | No, production can't merge anyway | Unchanged |
| 14:06 | Staging turns healthy, so only this gate is left | Yes, right away | `Waiting for 1 of 2 required checks: e2e` |
| 14:07 | `e2e` is still running | Yes, now once a minute | Unchanged |
| 14:08 | `e2e` has passed | Yes | `2 of 2 required checks passed`, and the promoter merges |
| Later | No open pull request | No | Unchanged |

## GitHub API usage

By [GitHub's formula](https://docs.github.com/en/graphql/overview/rate-limits-and-query-limits-for-the-graphql-api), one
request costs 1 point for up to about 50 environments. An App installation gets at least 5,000 points an hour, separate
from the REST limit that the promoter's own calls use.

| Situation | Asks GitHub |
| --- | --- |
| No open pull request | Never |
| Pull request opened, new commit, or the gate was edited | Right away |
| The last other gate turned green | Right away |
| Only this gate is left, and checks are running | Every minute, every 2 minutes after 15 minutes, every 5 minutes after an hour |
| Only this gate is left, and a required check failed | Every 2 minutes |
| Passed, or other promoter gates still hold the promotion, even if a check failed | Every 10 minutes |

When one environment is due, all open ones are refreshed in the same request.

The gate also watches the budget that GitHub reports with each response. With under 20% left, it waits 5 times longer
between requests. With under 5% left, it stops until the limit resets.

**Many strategies, one App?** The busiest case is 60 requests an hour for each strategy that is waiting only for checks.
If 100 strategies can be in that state at the same time, that is 6,000 an hour, which is over the lowest limit. The slow
down above protects you, but promotions then react later. Raise `minutesWhileWaiting` instead.

## When something goes wrong

A failed request never opens the gate for a commit that hasn't passed. A commit that already passed stays passed.

| Problem | What the gate does |
| --- | --- |
| HTTP errors, GraphQL errors, unreadable answers | Tries again after 1, 2, 4, 8, and then every 10 minutes. The status shows the reason |
| Rate limited | Waits as long as GitHub asks, whatever else changes |
| An error for one environment | The other environments carry on |
| Timeout or no connection | The controller tries again by itself: 3 quick tries, then every 5 minutes. The gate keeps its last status |

A timeout or connection failure shows in the `Ready` condition of the gate, not in the commit status. To change how it is
retried, set `spec.webRequestCommitStatus.workQueue.rateLimiter` in the `ControllerConfiguration`.

To see what the gate knows:

```bash
kubectl get webrequestcommitstatus github-required-checks -o yaml
```

- `status.conditions`: a wrong name, a missing permission in Kubernetes, or a connection failure.
- `status.promotionStrategyContext.lastRequest`: when the last request was sent, and GitHub's HTTP status.
- `status.promotionStrategyContext.successOutput`: the results, errors and next request time per environment. The comment
  at the top of the YAML explains each field.

| Status text | What to do |
| --- | --- |
| `No checks are required for this branch` | If that is wrong, [check what the App can see](#check-that-the-app-can-see-your-rules) |
| `Waiting for ... required checks` that never ends | The check never reported on this commit. Compare the name with the one GitHub shows, and check that the workflow runs for this branch |
| `Resource not accessible by integration` | The App lacks a permission, most likely `Commit statuses` |
| `Could not resolve to a Repository` | Check `owner` and `repository`, and that the App is installed on the repository |
| `Too many checks or rules in GitHub to read them all` | See the limits below |

## Limits

- **A pass isn't checked again right before the merge.** While other gates hold a promotion, the gate normally asks every
  10 minutes. If a check fails in between and the last other gate then turns green, the promoter can merge before the gate
  notices. Lower `minutesWhileNotUrgent` to shorten this, at the cost of more requests. There is no maximum age: with
  little request budget left the wait is 5 times longer (50 minutes), and while GitHub is rate limiting or failing, a pass
  stays until GitHub answers again.
- **An edit has no effect while GitHub can't be reached.** An edited check list normally replaces the old result right
  away. If the connection fails or times out, the gate keeps its last status, so a pass based on the old list can still
  release a promotion. After an edit, check that the gate's `Ready` condition is `True`.
- **It reads up to 200 check results per commit and 100 rules per branch.** With more, it stays pending rather than pass
  on part of the data. The rule limit doesn't apply when your own list replaces GitHub's.
- **All results with the same name have to pass.** If two workflows have a job with the same name, give them different
  names.
- **Apps are only verified for check runs.** A ruleset can accept a check from one App only. Commit statuses don't say
  which App sent them, so the gate accepts them by name.
- **The gate ignores its own check.** You can mark `github-required-checks/<branch>` as required in GitHub without the
  gate waiting for itself.

## Tests

[`github_required_checks_test.go`](github_required_checks_test.go) runs the YAML above through the simulator:

```bash
go test ./wrcs-examples/github-required-checks/
```

The answers from GitHub are mocked. Run the check in [Set it up](#check-that-the-app-can-see-your-rules) once against your
own repository.
