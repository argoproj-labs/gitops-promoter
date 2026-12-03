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

Status values:

- **Holds**: no violation is known.
- **Violated**: a failing spec reproduces it. See [Known violations](#known-violations).
- **Not checked**: this is the intended behavior, but nobody has reviewed the code for it yet.

Last review: 2026-12-03, at commit `559b254`, covering the ChangeTransferPolicy controller only.
Entries marked Holds rest on reading the code in that review. The existing specs named beside them
were not re-run, apart from the mergeSha spec under G5.

## Terms

- **Proposed commit**: the tip of the proposed branch (`<branch>-next`), written by the hydrator.
- **Active commit**: the tip of the active branch, the one Argo CD deploys.
- **Dry SHA**: the source commit a hydrated commit was built from, read from `hydrator.metadata`.
- **Gate**: a commit status key listed in `proposedCommitStatuses` or `activeCommitStatuses`.
- **Merge request**: the controller setting `spec.state: merged` on a PullRequest, which tells the
  PullRequest controller to merge it on the SCM.

## Gating

| ID | Invariant | Status | Where to look |
|---|---|---|---|
| G1 | A proposed commit is merged only if every proposed gate was `success` for that exact commit when the merge was requested. A merge request does not outlive the commit it was made for. | **Violated** | [V1](#v1-a-merge-request-carries-over-to-newer-commits) |
| G2 | A CommitStatus counts for a gate only if its key matches and its `spec.sha` equals the commit being evaluated. The phase is read from `spec`, not `status`. | Holds | `setCommitStatusState`; spec "should read phase from spec instead of status to avoid stale reads" |
| G3 | No matching CommitStatus, or more than one, evaluates to `pending`. | Holds | `setCommitStatusState` |
| G4 | A CommitStatus outside the ChangeTransferPolicy's namespace can block a promotion but cannot release one. This is the safety claim in `docs/advanced-usage/multi-tenancy.md`. | **Violated** | [V2](#v2-a-commitstatus-in-another-namespace-releases-a-gate) |
| G5 | `spec.mergeSha` on the PullRequest is the proposed commit evaluated in the same reconcile, and the SCM merge call requires the source branch head to equal it. | Holds, except on Bitbucket Cloud | `createOrUpdatePullRequest`; each provider's `Merge`; spec "should set mergeSha to proposed hydrated SHA". Bitbucket Cloud's merge API has no head guard (`docs/contributing/test-scm-server.md`). |
| G6 | With `autoMerge: false` the controller never requests a merge. | Holds for new requests | `mergePullRequests`. A request made before `autoMerge` was turned off is not withdrawn. Same cause as V1; not tested. |
| G7 | Environment N is promoted only after environment N-1's active gates are `success` for the same dry SHA. | Not checked | Enforced by the PromotionStrategy controller through a proposed gate, so V1 applies to it too. |

## Pull request lifecycle

| ID | Invariant | Status | Where to look |
|---|---|---|---|
| L1 | A ChangeTransferPolicy has at most one PullRequest. Finding more than one is an error. The controller never picks one. | Holds | callers of `tooManyPRsError` |
| L2 | No pull request is opened while proposed and active have the same dry SHA. | Holds | `createOrUpdatePullRequest` |
| L3 | Once a PullRequest's status is merged, closed or merged-or-closed, or the object is being deleted, the ChangeTransferPolicy controller no longer changes its spec. | Holds | `pullRequestStatusFreezesSpec`; the spec-immutability rule on the PullRequest CRD |
| L4 | The controller releases its finalizer on a PullRequest only after copying the final ID, state and merged target SHA into its own status. | Holds | `handlePRFinalizerRemoval`; spec "should remove CTP finalizer from PR when PR is externally closed and status is synced" |
| L5 | Deleting a ChangeTransferPolicy only removes its finalizer from its PullRequests. It does not request a merge. | Holds | `handleCTPCleanupOnDelete`; spec "should remove PullRequest finalizers when ChangeTransferPolicy is deleted" |
| L6 | Derived object names are unique: one ChangeTransferPolicy name per PromotionStrategy and branch, one PullRequest name per repository and branch pair. | **Violated** | [V3](#v3-derived-names-collide) |

## Restore and rollback

| ID | Invariant | Status | Where to look |
|---|---|---|---|
| R1 | While a RestoreActiveCommit has not recorded its restore, no pull request is opened and no merge is requested. | Holds for new requests | `evaluateRevertGate`, `skipPullRequestAfterRevert`, `mergePullRequests`. A merge requested earlier is not withdrawn. Same cause as V1; not tested. |
| R2 | While the active tip is a restore commit without `Promoter-restore-unblocked-at`, nothing is auto-merged, and no pull request is opened for the dry SHA the restore moved off of. | Holds | `skipPullRequestAfterRevert`, `mergePullRequests`; spec "does not open a pull request for the dry SHA that was blocked" |
| R3 | Only setting `spec.blockEnvironment: false` stamps `Promoter-restore-unblocked-at`. Deleting the RestoreActiveCommit does not. | Holds | `handleFinalizer` in the RestoreActiveCommit controller |
| R4 | `Promoter-restore-unblocked-at` is read from the promotion-history note only, never from a commit message. | Holds | `RestoreBlockState` in `internal/git` |
| R5 | A RestoreActiveCommit is deleted as superseded only when its restore commit is a strict ancestor of the active tip. A commit missing from the clone is not treated as superseded. | Holds | `deleteSupersededRestoreActiveCommits`; spec "deletes a RestoreActiveCommit whose restore is behind a newer restore" |

## Hydrator metadata and history

| ID | Invariant | Status | Where to look |
|---|---|---|---|
| H1 | The dry SHA is read from `<activePath>/hydrator.metadata` on the commit itself. A proposed commit that differs from active and has no readable dry SHA fails the reconcile. | Holds | `validateProposedDryMetadata`; spec "fails reconciliation when the hydrator writes metadata outside activePath" |
| H2 | A hydrator note from an earlier proposed commit is never reported for the current one. | Holds | `setCommitMetadata`; spec "should clear Status.Proposed.Note when the new proposed hydrated commit has no git note" |
| H3 | The promotion-history note records the commit that actually merged. When that differs from the pull request's snapshot, the merge commit wins and the note is flagged. | Holds | `reconcileProposedTrailersWithMergeCommit`; spec "rewrites the proposed trailers from the merge commit and flags mergeCommitSnapshotMismatch" |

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

Each one has a failing spec in `internal/controller/changetransferpolicy_gating_invariants_test.go`.

### V1: a merge request carries over to newer commits

Breaks G1, and through it G6, G7 and R1.

Once the controller sets a PullRequest to `spec.state: merged`, nothing sets it back to `open`. On
later reconciles `createOrUpdatePullRequest` keeps the existing state and updates `spec.mergeSha` to
the new proposed commit, without checking that commit's gates. The PullRequest controller then
merges it.

This needs a delay between the merge request and the SCM merge: a required review or check on the
SCM, an SCM outage, or a hydrator push that lands in that window. In the last case the head guard
rejects the first attempt, the next reconcile rewrites `spec.mergeSha`, and the retry succeeds.

Specs: "does not carry a merge request over to a newer proposed commit whose gate is pending" and
"does not promote a proposed commit whose gate reports failure".

Fix direction: decide the PullRequest state on every reconcile, or reset it to `open` whenever
`spec.mergeSha` changes. No CRD rule prevents `merged` going back to `open` while the pull request
is still open on the SCM.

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
