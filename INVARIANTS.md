# Promotion invariants

These are the properties the promotion controllers must keep true however reconciles, webhooks, SCM
calls and git pushes interleave. Breaking one does not crash anything. It promotes the wrong commit,
promotes too early, or loses the record of what was promoted.

Read this file before changing `internal/controller/`, `internal/git/` or `internal/scms/`.

## Using this file

- A change that touches an invariant needs a spec that fails when the invariant is broken. Name the
  invariant ID in a comment on the spec.
- If you find a new way to break an invariant, write the failing spec first, then set its status
  here to Violated and add an entry under [Known violations](#known-violations).
- When a fix lands, set the status back to Holds and delete the entry under Known violations.
- A new invariant takes the next free ID in its section. IDs are not reused.
- Sections are by property, not by controller. When you review another controller, add its row to
  [Review coverage](#review-coverage) and put each invariant in the section for the property it
  protects. Add a section only for a new kind of property.

Status values:

- **Holds**: no violation is known.
- **Violated**: a failing spec reproduces it. See [Known violations](#known-violations).
- **Not checked**: this is the intended behavior, but nobody has reviewed the code for it yet.

## Review coverage

Entries marked Holds rest on reading the code in the review listed here. The reviews read the code at
`559b254` and then the changes to the same files up to `77c7309`. After the last review the suites in
`internal/controller` and `test/scmserver` were run, and the only failing specs were the ones under
[Known violations](#known-violations). An invariant is listed under each controller whose code it
depends on.

| Controller or package | Reviewed | At commit | Invariants |
|---|---|---|---|
| ChangeTransferPolicy controller | 2026-12-03 | `77c7309` | G1–G6, L1–L6, R1, R2, R5, H1–H4, T1, T2, N1 |
| PullRequest controller | 2026-12-03 | `77c7309` | P1–P6 |
| PromotionStrategy controller | 2026-12-03 | `77c7309` | O1, O5, O6, L6 |
| DependentsSuccessfulCommitStatus controller | 2026-12-03 | `77c7309` | G7, O2–O4 |
| SCM providers in `internal/scms` | 2026-12-03, `FindOpen` and `Merge` only | `77c7309` | G5, S1 |
| RestoreActiveCommit controller | 2026-12-03, finalizer handling only | `77c7309` | R3 |
| `internal/git` | 2026-12-03, `RestoreBlockState` only | `77c7309` | R4 |
| CommitStatus controller, and the Argo CD, Timed, Git, WebRequest and Scheduled gate controllers | Not reviewed | | |
| ChangeTransferPolicyHistory controller, webhook receiver | Not reviewed | | |

## Terms

- **Proposed commit**: the tip of the proposed branch (`<branch>-next`), written by the hydrator.
- **Active commit**: the tip of the active branch, the one Argo CD deploys.
- **Dry SHA**: the source commit a hydrated commit was built from, read from `hydrator.metadata`.
- **Gate**: a commit status key listed in `proposedCommitStatuses` or `activeCommitStatuses`.
- **Merge request**: the controller setting `spec.state: merged` on a PullRequest, which tells the
  PullRequest controller to merge it on the SCM. Setting it back to `open` before the SCM has merged
  withdraws the request.

## Gating

| ID | Invariant | Status | Where to look |
|---|---|---|---|
| G1 | A proposed commit is merged only if every proposed gate was `success` for that exact commit when the merge was requested. A merge request stands only while that is still true: it does not carry over to a newer commit, and it is withdrawn when a gate stops passing. | Holds | `mergeBlocker`, `pullRequestSpecState`; specs "does not carry a merge request over to a newer proposed commit whose gate is pending" and "withdraws the merge request when the gate stops passing for the same commit, and makes it again when the gate passes". A merge call the PullRequest controller has already sent to the SCM is not recalled. |
| G2 | A CommitStatus counts for a gate only if its key matches and its `spec.sha` equals the commit being evaluated. The phase is read from `spec`, not `status`. | Holds | `setCommitStatusState`; spec "should read phase from spec instead of status to avoid stale reads" |
| G3 | No matching CommitStatus, or more than one, evaluates to `pending`. | Holds | `setCommitStatusState` |
| G4 | A CommitStatus outside the ChangeTransferPolicy's namespace can block a promotion but cannot release one. This is the safety claim in `docs/advanced-usage/multi-tenancy.md`. | **Violated** | [V2](#v2-a-commitstatus-in-another-namespace-releases-a-gate) |
| G5 | `spec.mergeSha` on the PullRequest is the proposed commit evaluated in the same reconcile, and the SCM merge call requires the source branch head to equal it. | Holds, except on Bitbucket Cloud | `createOrUpdatePullRequest`; each provider's `Merge`; spec "should set mergeSha to proposed hydrated SHA". Bitbucket Cloud's merge API has no head guard (`docs/contributing/test-scm-server.md`). |
| G6 | With `autoMerge: false` the controller never requests a merge, and withdraws one it requested before `autoMerge` was turned off. | Holds | `mergeBlocker`, `pullRequestSpecState`; spec "withdraws the merge request when autoMerge is turned off" |
| G7 | Environment N is promoted only after environment N-1's active gates are `success` for the same dry SHA. | Holds, given G4 and H4 | The rule is [O2](#promotion-ordering). O1 puts it on every environment and G1 enforces it. A CommitStatus from another namespace (G4) releases it like any other gate, and stale active phases (H4) make an upstream look healthy on a commit nobody has checked. |

## Promotion ordering

The ordering gate is the object named by `orderCommitStatusRef`, in tree a
DependentsSuccessfulCommitStatus. It reads the PromotionStrategy's status and writes one CommitStatus
per environment.

| ID | Invariant | Status | Where to look |
|---|---|---|---|
| O1 | Every ChangeTransferPolicy a PromotionStrategy applies has the ordering gate's key in `proposedCommitStatuses`. If the gate is missing, has no key, or names another PromotionStrategy, the reconcile fails before any ChangeTransferPolicy is created or changed. | Holds | `ordercommitstatusgate.Resolve`, `upsertChangeTransferPolicy`; specs "injects the ordering gate key onto CTP proposedCommitStatuses without declaring it on the PS" and "hard-fails the reconcile when orderCommitStatusRef points to a missing DependentsSuccessfulCommitStatus" |
| O2 | The ordering gate reports `success` for an environment only if every environment it depends on has hydrated the dry SHA being promoted, and either has that dry SHA active with every active gate `success`, or has nothing to promote for it, is healthy, and has upstreams that pass the same check. | Holds | `isUpstreamPending`; the specs under "upstreamsPending"; spec "should block staging promotion when dev hasn't been hydrated for the same dry commit" |
| O3 | The ordering gate's CommitStatus names the proposed hydrated commit it was evaluated for. A result computed from an out-of-date PromotionStrategy status therefore cannot release a newer proposed commit. | Holds | `updateDependentsSuccessfulCommitStatus`; rests on G2 and G3 |
| O4 | Each environment depends on the one before it in `spec.environments`. If any environment declares `dependsOn`, only declared dependencies count and an environment without `dependsOn` waits for nothing. An unknown branch or a cycle fails the gate's reconcile before it writes any CommitStatus. | Holds | `resolveDependentEnvironments`, `validateDAG`; specs "infers a linear chain when no environment declares dependsOn" and "should set Ready=False when the dependency graph contains a cycle" |
| O5 | A PromotionStrategy has one ChangeTransferPolicy per environment. It deletes a ChangeTransferPolicy only if it controls it and no environment matches it. | Holds | `upsertChangeTransferPolicy`, `cleanupOrphanedChangeTransferPolicies`; spec "should cleanup orphaned ChangeTransferPolicies". The names are L6. |
| O6 | `status.environments` on a PromotionStrategy follows the order of `spec.environments`, and each entry is copied from that environment's ChangeTransferPolicy as the API server returned it in the same reconcile. | Holds | `calculateStatus` in the PromotionStrategy controller |

Two limits that O2 does not cover:

- The gate answers for the moment it last reconciled. While the PromotionStrategy or the gate fails to
  reconcile, a `success` already reported for a proposed commit stays in place, even if an upstream
  environment turns unhealthy.
- An environment with no `activeCommitStatuses` counts as healthy as soon as the commit is active.

## Pull request lifecycle

| ID | Invariant | Status | Where to look |
|---|---|---|---|
| L1 | A ChangeTransferPolicy has at most one PullRequest. Finding more than one is an error. The controller never picks one. | Holds | callers of `tooManyPRsError` |
| L2 | No pull request is opened while proposed and active have the same dry SHA. | Holds | `createOrUpdatePullRequest` |
| L3 | Once a PullRequest's status is merged, closed or merged-or-closed, or the object is being deleted, the ChangeTransferPolicy controller no longer changes its spec. | Holds | `pullRequestStatusFreezesSpec`; the spec-immutability rule on the PullRequest CRD |
| L4 | The controller releases its finalizer on a PullRequest only after copying the final ID, state and merged target SHA into its own status. | Holds | `handlePRFinalizerRemoval`; spec "should remove CTP finalizer from PR when PR is externally closed and status is synced" |
| L5 | Deleting a ChangeTransferPolicy only removes its finalizer from its PullRequests. It does not request a merge. | Holds | `handleCTPCleanupOnDelete`; spec "should remove PullRequest finalizers when ChangeTransferPolicy is deleted" |
| L6 | Derived object names are unique: one ChangeTransferPolicy name per PromotionStrategy and branch, one PullRequest name per repository and branch pair. | **Violated** | [V3](#v3-derived-names-collide) |

## PullRequest resource and the SCM

| ID | Invariant | Status | Where to look |
|---|---|---|---|
| P1 | The PullRequest controller asks the SCM to merge only while `spec.state` is `merged`, the resource is not being deleted, and its status is not `merged`, `closed` or `merged-or-closed`. It merges the pull request `FindOpen` returned in that reconcile. Deleting a PullRequest never merges it. A pull request still open on the SCM is closed, except as P4 and P6 say. | Holds | `Reconcile` in the PullRequest controller; specs "calls each SCM provider method from exactly one path in Reconcile" and "should close the SCM PR, set status closed when status syncs, and not spam FindOpen while terminating" |
| P2 | The controller deletes a PullRequest only when `spec.state` is `closed` or the status is `merged`, `closed` or `merged-or-closed`. It releases its finalizer only once the outcome on the SCM is recorded: no pull request was created, `closed`, `unknown`, or `merged` with `mergedTargetSha`. | Holds | `pullRequestStatusIsTerminal`, `pullRequestStatusIsFinalized` and their table specs; spec "should recover mergedTargetSha via Get-by-ID before deleting when the merge response omitted it" |
| P3 | A recorded outcome does not change. `status.state` is fixed once it is `merged`, `closed` or `unknown`. `mergedTargetSha` is written once, and only with `merged`. The spec is fixed once the status is `merged`, `closed` or `merged-or-closed`. The API server enforces this against every writer. | Holds | validation rules on the PullRequest type; specs "rejects status.state changes", "should reject replacing it with a different SHA", "rejects spec changes" |
| P4 | The controller does not close a pull request it has merged. If the SCM still reports it open, the controller waits. | Holds | terminating lane of `Reconcile`; spec "should not close the PR while the SCM still reports it open after the merge" |
| P5 | `status.observedGeneration` is the generation of the spec the status was computed from, so a reader can tell whether the controller has seen a spec change. | Holds | `HandleReconciliationResult` |
| P6 | The controller does not close an open pull request because `FindOpen` missed it. When the status is `merged-or-closed` and the SCM still reports the pull request open, it reports an error and leaves the pull request alone. | Holds | terminating lane of `Reconcile`; spec "should report an error instead of closing a PR that Get reports open after FindOpen missed it" |

How the controller treats what `FindOpen` says:

- It adopts the open pull request `FindOpen` returns for the branch pair, including one it did not
  create.
- A miss while `status.id` is set is read as merged or closed outside the controller, and the resource
  is deleted. If the pull request turns out to be open, the controller holds the resource with an error
  until someone closes the pull request on the SCM (P6). S1 is what keeps that from happening to a
  healthy pull request.
- While only `mergeSha` or the commit message changes on an open pull request, the controller makes no
  SCM call (`shouldSkipSCMSync`). A pull request closed by hand is noticed on the next reconcile that
  does.

## SCM providers

| ID | Invariant | Status | Where to look |
|---|---|---|---|
| S1 | `FindOpen` returns the open pull request for the branch pair however many other pull requests are open in the repository. | **Violated** on Gitea and Forgejo | [V5](#v5-gitea-and-forgejo-look-at-one-page-of-pull-requests) |

The merge head guard is G5.

## Restore and rollback

| ID | Invariant | Status | Where to look |
|---|---|---|---|
| R1 | While a RestoreActiveCommit has not recorded its restore, no pull request is opened, no merge is requested, and a merge requested earlier is withdrawn. | Holds | `evaluateRevertGate`, `skipPullRequestAfterRevert`, `withdrawMergeRequest`; spec "withdraws a merge request the SCM has not completed when a RestoreActiveCommit is created" |
| R2 | While the active tip is a restore commit without `Promoter-restore-unblocked-at`, nothing is auto-merged, a merge requested earlier is withdrawn, and no pull request is opened for the dry SHA the restore moved off of. | Holds | `skipPullRequestAfterRevert`, `mergeBlocker`; spec "does not open a pull request for the dry SHA that was blocked". The withdrawal is covered by the `pullRequestSpecState` table only, not by a spec against a real restore. |
| R3 | Only setting `spec.blockEnvironment: false` stamps `Promoter-restore-unblocked-at`. Deleting the RestoreActiveCommit does not. | Holds | `handleFinalizer` in the RestoreActiveCommit controller |
| R4 | `Promoter-restore-unblocked-at` is read from the promotion-history note only, never from a commit message. | Holds | `RestoreBlockState` in `internal/git` |
| R5 | A RestoreActiveCommit is deleted as superseded only when its restore commit is a strict ancestor of the active tip. A commit missing from the clone is not treated as superseded. | Holds | `deleteSupersededRestoreActiveCommits`; spec "deletes a RestoreActiveCommit whose restore is behind a newer restore" |

## Hydrator metadata and history

| ID | Invariant | Status | Where to look |
|---|---|---|---|
| H1 | The dry SHA is read from `<activePath>/hydrator.metadata` on the commit itself. A proposed commit that differs from active and has no readable dry SHA fails the reconcile. | Holds | `validateProposedDryMetadata`; spec "fails reconciliation when the hydrator writes metadata outside activePath" |
| H2 | A hydrator note from an earlier proposed commit is never reported for the current one. | Holds | `setCommitMetadata`; spec "should clear Status.Proposed.Note when the new proposed hydrated commit has no git note" |
| H3 | The promotion-history note records the commit that actually merged. When that differs from the pull request's snapshot, the merge commit wins and the note is flagged. | Holds | `reconcileProposedTrailersWithMergeCommit`; spec "rewrites the proposed trailers from the merge commit and flags mergeCommitSnapshotMismatch" |
| H4 | `status.active.commitStatuses` and `status.proposed.commitStatuses` on a ChangeTransferPolicy hold the phases evaluated for the hydrated commit recorded in the same status. | **Violated** | [V6](#v6-a-failed-reconcile-keeps-the-previous-commits-gate-phases) |

## Trailers

| ID | Invariant | Status | Where to look |
|---|---|---|---|
| T1 | Promoter trailers are the final paragraph of the merge commit message, so `git interpret-trailers` parses them. | Holds | `assembleCommitMessageWithTrailers`; spec "keeps the trailer block as the final paragraph after a non-empty base" |
| T2 | No value a user controls can add a trailer line. | **Violated** for gate keys | CommitStatus URLs (CRD pattern and `isURL`) and descriptions (JSON-encoded) hold. Keys: [V4](#v4-gate-keys-accept-any-characters) |

## Tenancy

| ID | Invariant | Status | Where to look |
|---|---|---|---|
| N1 | PullRequest and RestoreActiveCommit lookups are limited to the ChangeTransferPolicy's namespace. | Holds | `ctpPullRequestListOptions`, `restoreActiveCommitsForPolicy` |
| N2 | GitRepository, ScmProvider and Secret references resolve in the namespace of the object that references them. | Not checked | Described in `docs/advanced-usage/multi-tenancy.md` |

CommitStatus lookups are cluster-wide on purpose. G4 is the limit that is supposed to make that safe.

## Known violations

Each one has a failing spec. The spec for V5 is in `test/scmserver/invariants_test.go`. The others are
in `internal/controller/changetransferpolicy_gating_invariants_test.go`.

### V2: a CommitStatus in another namespace releases a gate

Breaks G4.

`setCommitStatusState` lists CommitStatuses in every namespace. If exactly one matches the key and
SHA, its phase is used, wherever it lives. A `success` status in an unrelated namespace releases the
gate whenever no other status with that key exists for that commit yet. It does not need a valid
repository reference, because the phase is read from `spec`. Once the legitimate status appears, two
match and the gate returns to `pending`.

Spec: "is not promoted by a CommitStatus that only another namespace reports".

Fix direction: decide which namespaces a ChangeTransferPolicy trusts for a gate, for example its own
namespace plus an explicit allow list, or correct the claim in the multi-tenancy documentation.

### V3: derived names collide

Breaks L6.

`ChangeTransferPolicyNameForEnvironment` and `GetPullRequestName` join their parts with `-`, and
`KubeSafeUniqueName` hashes the result after replacing punctuation with `-`. Different inputs can
therefore give the same name:

- PromotionStrategy `payments` with branch `api-prod`, and `payments-api` with branch `prod`
- Branches `env/prod` and `env-prod` in one PromotionStrategy
- Repositories `acme/web-config` and `acme-web/config` with the same branch pair

Both owners apply the object with forced ownership, so each would overwrite the other's. The name
collisions are tested. Running two colliding PromotionStrategies together is not.

Specs: the three "gives two ..." specs under "ChangeTransferPolicy derived names and validation".

Fix direction: hash the parts with a separator that cannot appear in them, before sanitizing. This
changes existing object names, so it needs a migration.

### V4: gate keys accept any characters

Breaks T2.

The pattern on `CommitStatusSelector.Key` has no `^` and `$` anchors, so the API server accepts any
string of up to 63 characters that contains one letter or digit, including newlines. Keys are
written into commit message trailers and passed through `KubeSafeLabel` for lookups, which also
makes keys such as `a.b` and `a-b` select the same CommitStatuses. Only the PromotionStrategy author
sets keys, so this is hardening.

Spec: "rejects a commit status key that is not a plain label-style key".

Fix direction: anchor the pattern.

### V5: Gitea and Forgejo look at one page of pull requests

Breaks S1.

`FindOpen` in `internal/scms/gitea` and `internal/scms/forgejo` lists the repository's open pull
requests once, without paging, and looks for the branch pair in that list. Both servers return 30 pull
requests a page by default, newest first. Once 30 newer pull requests are open in the repository, the
promoter's own is no longer found.

The PullRequest controller reads the miss as merged or closed outside the controller and deletes the
resource. The SCM still reports the pull request open, so the controller holds the resource with an
error (P6), and that environment's promotion waits until someone closes the pull request on the SCM.
A repository that holds many applications or environments can get there with its own promotion pull
requests.

Spec: "finds the open pull request for a branch pair when more than a page of newer pull requests are
open", entries Gitea and Forgejo. It runs against `test/scmserver`, which models the page size and
order. It has not been run against a real server.

Fix direction: page through the list, as `listAllRepoLabels` does for labels.

### V6: a failed reconcile keeps the previous commit's gate phases

Breaks H4.

`calculateStatus` in the ChangeTransferPolicy controller records the new active and proposed commits
before it evaluates their gates, and the status is written even when the reconcile fails. A failure
between the two steps stores the new active commit with the phases evaluated for the previous one.
A proposed commit with no readable dry SHA fails there, and so does a git error while reading the
proposed commit or its hydrator note. If the old phases were `success`, the environment reports a
commit nobody has checked as healthy for as long as reconciles keep failing.

The ordering gate reads these phases (O2). For it to release a downstream environment early, the
upstream's status must also still show the promoted dry SHA as hydrated, through its proposed commit
or its hydrator note. An early release was not reproduced.

Spec: "does not report the previous active commit's gate phases for a new active commit when the
reconcile fails".

Fix direction: evaluate a commit's gates before anything else in the reconcile can fail, or clear the
phases whenever the hydrated SHA beside them changes.
