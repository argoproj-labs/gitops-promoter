# Promotion invariants

These are the properties the promotion controllers must keep true however reconciles, webhooks, SCM
calls and git pushes interleave. Breaking one does not crash anything. It promotes the wrong commit,
promotes too early, or loses the record of what was promoted.

Read this file before changing `internal/controller/`, `internal/git/`, `internal/scms/`,
`internal/webrequest/` or `internal/webhookreceiver/`.

## Using this file

- A change that touches an invariant needs a spec that fails when the invariant is broken. Name the
  invariant ID in a comment on the spec.
- If you find a new way to break an invariant, write the failing spec first, then set its status
  here to Violated and add an entry under [Known violations](#known-violations). Give the spec the
  Ginkgo label `known-violation` (`Label(knownViolationLabel)`), on the `It` or on the failing
  `Entry` only.
- When a fix lands, remove the label from its specs, set the status back to Holds, and delete the
  entry under Known violations.

The required test run (`make test-parallel`, the "Continuous Integration" check) leaves out specs
labelled `known-violation`. `make test-known-violations` runs only those, and so does the "Known
invariant violations" check, which is not required. That check stays green: the specs are expected
to fail, so the result is in its job summary. The summary lists the violations that still reproduce,
and any labelled spec that has started to pass, which means its label is due to come off.
- A new invariant takes the next free ID in its section. IDs are not reused.
- Sections are by property, not by controller. When you review another controller, add its row to
  [Review coverage](#review-coverage) and put each invariant in the section for the property it
  protects. Add a section only for a new kind of property.

Status values:

- **Holds**: no violation is known.
- **Violated**: a failing spec reproduces it. See [Known violations](#known-violations).
- **Suspected**: reading the code shows a way to break it, but no spec reproduces it yet. See
  [Security](#security). Writing the spec turns it into Violated, or shows it holds.
- **Not checked**: this is the intended behavior, but nobody has reviewed the code for it yet.

## Review coverage

Entries marked Holds rest on reading the code in the review listed here. The reviews read the code at
`559b254` and then the changes to the same files up to `77c7309`. After the last review the suites in
`internal/controller`, `internal/git`, `internal/metrics`, `internal/webrequest` and `test/scmserver`
were run, and the only failing specs were the ones under [Known violations](#known-violations), each
labelled `known-violation`. An invariant is listed under each controller whose code it depends on.

| Controller or package | Reviewed | At commit | Invariants |
|---|---|---|---|
| ChangeTransferPolicy controller | 2026-12-03 | `77c7309` | G1–G6, L1–L6, R1, R2, R5, R9, R10, H1–H4, T1, T2, N1 |
| PullRequest controller | 2026-12-03 | `77c7309` | P1–P6 |
| PromotionStrategy controller | 2026-12-03 | `77c7309` | O1, O5, O6, L6, A1 |
| DependentsSuccessfulCommitStatus controller | 2026-12-03 | `77c7309` | G7, O2–O4 |
| CommitStatus controller | 2026-12-03 | `77c7309` | C1, C2 |
| Argo CD gate controller | 2026-12-03 | `77c7309` | C3, C4, C6, C7, F2, X2 |
| Git gate controller | 2026-12-03 | `77c7309` | C3, C4, C7, C8 |
| Timed gate controller | 2026-12-03 | `77c7309` | C3, C4, C10, A2 |
| Scheduled gate controller | 2026-12-03 | `77c7309` | C3, C4, C9 |
| Web request gate controller and `internal/webrequest` | 2026-12-03 | `77c7309` | C3, C4, C5, X3, X4 |
| RestoreActiveCommit controller | 2026-12-03 | `77c7309` | R3, R6–R9 |
| ChangeTransferPolicyHistory controller | 2026-12-03 | `77c7309` | H5, T1 |
| Webhook receiver in `internal/webhookreceiver` | 2026-12-03 | `77c7309` | W1, W2, X5 |
| SCM providers in `internal/scms` | 2026-12-03, `FindOpen`, `Merge` and commit status `Set` only | `77c7309` | G5, S1, C2, X1 |
| `internal/git` | 2026-12-03, the restore functions and trailer parsing only. 2026-12-04, every function that takes an `activePath`, then the whole package | `77c7309` | R4, R6, R8–R10, T1, A1, A3, A5, F1–F9 |
| `internal/utils` | 2026-12-03, repository and SCM provider lookups only | `77c7309` | N2 |
| `activePath` (shared active branches), wherever the code above uses it | 2026-12-04 | `77c7309` | A1–A5, R9, R10, and L6, H1, H5 and R8 again |
| Git access: every call into `internal/git` from the controllers above | 2026-12-04 | `77c7309` | F1–F9, X6, X7, and R8 again |
| SCM call metrics: `internal/metrics`, every `RecordSCMCall` in the SCM providers in `internal/scms`, and the web request gate's SCM authentication | 2026-12-04 | `77c7309` | M1–M8, X8 |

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
| G6 | With `autoMerge: false` the controller never requests a merge. | Holds for new requests | `mergePullRequests`. A request made before `autoMerge` was turned off is not withdrawn. Same cause as [V1](#v1-a-merge-request-carries-over-to-newer-commits). |
| G7 | Environment N is promoted only after environment N-1's active gates are `success` for the same dry SHA. | Holds, given G1, G4 and H4 | The rule is [O2](#promotion-ordering). O1 puts it on every environment and G1 enforces it, so V1 applies to it too. A CommitStatus from another namespace (G4) releases it like any other gate, and stale active phases (H4) make an upstream look healthy on a commit nobody has checked. |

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
- "Has hydrated the dry SHA" is read from the hydrator's note on the proposed commit when there is
  one, and that note also names the dry SHA the gate checks the upstreams for. Whoever can push
  `refs/notes/hydrator.metadata` can therefore release the gate. See
  [X6](#x6-the-notes-refs-decide-gates-and-branch-protection-does-not-cover-them).

## Commit statuses and built-in gates

A built-in gate is a controller that writes one CommitStatus per environment for a PromotionStrategy:
the Argo CD, Git, Timed, Scheduled and web request gates. The ordering gate has its own section above.
The CommitStatus controller publishes CommitStatuses to the SCM.

| ID | Invariant | Status | Where to look |
|---|---|---|---|
| C1 | The CommitStatus controller posts to the SCM only when `spec.publishTo` includes `scm`. | Holds | `Reconcile` in the CommitStatus controller, `PublishesToSCM` |
| C2 | `status.sha` and `status.phase` on a CommitStatus are what was last published. A failed publish leaves them as they were and sets Ready to false. No promotion decision reads them (G2). | Holds | `Set` in each `internal/scms/*/commit_status.go`, `commitStatusAlreadyPublished` |
| C3 | A built-in gate writes the commit and the phase in one apply, so a reader never sees a new commit beside the phase from an earlier write. | Holds | `UpsertCommitStatus` |
| C4 | A built-in gate deletes only CommitStatuses it controls. | Holds | `CleanupOrphanedCommitStatuses` |
| C5 | The web request gate's phase for a commit comes from a request made while that commit was the one reported on. A new commit does not inherit the previous commit's phase. | **Violated** in polling mode | [V7](#v7-the-web-request-gate-passes-a-commit-it-never-asked-about) |
| C6 | The Argo CD gate reports `success` for an environment only if every Application the selector matches for it, on every cluster the gate is configured to read, is synced to the active commit and healthy. | **Violated** | [V8](#v8-the-argo-cd-gate-reports-success-from-the-clusters-it-can-reach) |
| C7 | A gate whose own configuration stops it from evaluating a commit does not go on reporting `success` for that commit. | **Violated** for the Argo CD and Git gates | [V9](#v9-a-gate-that-cannot-evaluate-keeps-its-earlier-success) |
| C8 | `Commit.Trailers` in a Git gate expression holds the trailers git reads from the commit's message. | **Violated** | [V10](#v10-the-git-gate-misses-trailers-that-directly-follow-the-subject) |
| C9 | A Scheduled gate exclusion window holds promotions every time its schedule comes round in its time zone, including on the day clocks go forward. | **Violated** | [V11](#v11-the-scheduled-gate-skips-an-exclusion-that-starts-in-the-skipped-hour) |
| C10 | The Timed gate counts from when the commit became the active commit. | **Violated** for fast-forward merges | [V12](#v12-the-timed-gate-counts-from-the-commit-date) |

Limits these do not cover:

- A gate answers for the moment it last reconciled. A reconcile that fails before the CommitStatus is
  written leaves the previous one in place. Because the CommitStatus names its commit (C3), that
  cannot release another commit (G2). It can keep an earlier `success` for the same commit. The
  Scheduled gate documentation calls this by design. C7 is the case where the failure is not
  transient.
- The Argo CD gate reconciles on Application health, sync and revision changes. A change to an
  Application's labels alone is picked up at the next requeue, five minutes at most.
- The Argo CD gate's requests carry a cluster name when an Application triggers them and none
  otherwise, so two reconciles of one ArgoCDCommitStatus can run at once and the older view can be
  written last. This was not reproduced.
- The Argo CD gate checks that the Applications it selects agree on a repository URL. It does not
  compare that URL with the PromotionStrategy's GitRepository.
- When the web request gate reports on the proposed commit, a `success` is final for that commit. A
  later change to the gate's spec does not make it ask again.
- In trigger mode the user's `trigger.when` expression decides whether a request is sent, so C5 is the
  expression author's to keep.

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
| R1 | While a RestoreActiveCommit has not recorded its restore, no pull request is opened and no merge is requested. | Holds for new requests | `evaluateRevertGate`, `skipPullRequestAfterRevert`, `mergePullRequests`. A merge requested earlier is not withdrawn. Same cause as [V1](#v1-a-merge-request-carries-over-to-newer-commits). |
| R2 | While the active tip is a restore commit without `Promoter-restore-unblocked-at`, nothing is auto-merged, and no pull request is opened for the dry SHA the restore moved off of. | Holds for new requests | `skipPullRequestAfterRevert`, `mergePullRequests`; spec "does not open a pull request for the dry SHA that was blocked". A merge requested earlier is not withdrawn. Same cause as [V1](#v1-a-merge-request-carries-over-to-newer-commits). |
| R3 | Only setting `spec.blockEnvironment: false` stamps `Promoter-restore-unblocked-at`. Deleting the RestoreActiveCommit does not. | Holds | `handleFinalizer` in the RestoreActiveCommit controller |
| R4 | `Promoter-restore-unblocked-at` is read from the promotion-history note only, never from a commit message. | Holds | `RestoreBlockState` in `internal/git` |
| R5 | A RestoreActiveCommit is deleted as superseded only when its restore commit is a strict ancestor of the active tip. A commit missing from the clone is not treated as superseded. | Holds | `deleteSupersededRestoreActiveCommits`; spec "deletes a RestoreActiveCommit whose restore is behind a newer restore" |
| R6 | A restore target is a commit already in the active branch's history, and is not itself a restore commit. | Holds | `ensureInHistory`, `refuseRestoreTarget`; specs "refuses a target that was never on the active branch" and "refuses a commit that carries Promoter-restored-from" |
| R7 | A RestoreActiveCommit restores once. `spec.sha`, `spec.branch` and `spec.promotionStrategyRef` cannot change, and once `status.restoredFrom` equals `spec.sha` the controller writes nothing more to git for it except the unblock stamp (R3). | Holds | `Reconcile` in the RestoreActiveCommit controller; spec "rejects changes to spec.sha, spec.promotionStrategyRef, and spec.branch" |
| R8 | A restore is a new commit on top of the active tip. The push is leased on the tip it was built on, so it never rewrites the branch. With an `activePath`, only that path changes. The restore's history note is pushed before the branch. | Holds | `RestoreActiveBranch`, `createRestoreCommit`, `restoreTree`; spec "replaces only activePath and keeps the rest of the active tree" |
| R9 | On a [shared active branch](#shared-active-branches), a restore made for one PromotionStrategy does not restore or hold any other PromotionStrategy on the branch. | **Violated** | [V15](#v15-a-restore-on-a-shared-active-branch-restores-every-promotionstrategy-on-it) |
| R10 | On a shared active branch, a restore holds its own PromotionStrategy until `spec.blockEnvironment` is set to `false` (R3). A commit another PromotionStrategy puts on the branch does not lift it. | **Violated** | [V16](#v16-another-promotionstrategys-commit-lifts-a-restores-hold) |

Limits:

- A restore made by hand is adopted only if its `Promoter-restored-from` is a full commit SHA. For
  any other value the API server rejects the RestoreActiveCommit the ChangeTransferPolicy controller
  creates for the restore (`ensureRestoreActiveCommitForRestoreTip`), and that ChangeTransferPolicy's
  reconcile fails until the active tip changes.
- With an `activePath`, restoring to a commit made before the directory existed removes the directory
  (`overlayPathTree`).
- On a shared active branch, R6 refuses another PromotionStrategy's restore commit as a target too.
  The commit before it holds the same content for this PromotionStrategy and is accepted.
- A restore commit copies the target commit's trailers and history note. On a shared active branch the
  target can be another PromotionStrategy's promotion, so the restore then carries that one's pull
  request details.

## Hydrator metadata and history

| ID | Invariant | Status | Where to look |
|---|---|---|---|
| H1 | The dry SHA is read from `<activePath>/hydrator.metadata` on the commit itself. A proposed commit that differs from active and has no readable dry SHA fails the reconcile. | Holds | `validateProposedDryMetadata`; spec "fails reconciliation when the hydrator writes metadata outside activePath" |
| H2 | A hydrator note from an earlier proposed commit is never reported for the current one. | Holds | `setCommitMetadata`; spec "should clear Status.Proposed.Note when the new proposed hydrated commit has no git note" |
| H3 | The promotion-history note records the commit that actually merged. When that differs from the pull request's snapshot, the merge commit wins and the note is flagged. | Holds | `reconcileProposedTrailersWithMergeCommit`; spec "rewrites the proposed trailers from the merge commit and flags mergeCommitSnapshotMismatch" |
| H4 | `status.active.commitStatuses` and `status.proposed.commitStatuses` on a ChangeTransferPolicy hold the phases evaluated for the hydrated commit recorded in the same status. | **Violated** | [V6](#v6-a-failed-reconcile-keeps-the-previous-commits-gate-phases) |
| H5 | A ChangeTransferPolicyHistory lists only the promotions of its own ChangeTransferPolicy. | **Violated** when PromotionStrategies share an active branch | [V14](#v14-history-on-a-shared-active-branch-lists-every-promotion-strategys-promotions) |

Two limits on history:

- The promotion-history notes are the record. Anyone who can push `refs/notes/promoter.history` can
  change what history shows and can lift a restore block. `docs/advanced-usage/rolling-back.md`
  documents doing the second by hand.
- A commit whose entry cannot be built is left out of history, and the reconcile still succeeds
  (`calculateHistory`). A change to `spec.activePath` is picked up at the next promotion
  (`shouldSkipHistoryRecalculation`).

## Trailers

| ID | Invariant | Status | Where to look |
|---|---|---|---|
| T1 | Promoter trailers are the final paragraph of the merge commit message, and `git interpret-trailers` parses that paragraph. | **Violated** for gate keys with `_` or `.` | `assembleCommitMessageWithTrailers`; spec "keeps the trailer block as the final paragraph after a non-empty base". Keys: [V13](#v13-a-gate-key-with-an-underscore-or-a-dot-makes-git-drop-every-trailer) |
| T2 | No value a user controls can add a trailer line. | **Violated** for gate keys | CommitStatus URLs (CRD pattern and `isURL`) and descriptions (JSON-encoded) hold. Keys: [V4](#v4-gate-keys-accept-any-characters) |

## Shared active branches

`docs/structuring-your-repos.md` recommends one active branch per environment for large monorepos.
Each PromotionStrategy sets `activePath` to its own directory. Its proposed branch is then
`<environment branch>-next/<activePath>`, its dry SHA is read from `<activePath>/hydrator.metadata`,
and conflict resolution and restore replace only that directory. The property this section protects
is that PromotionStrategies on one branch do not affect each other. Restores are R9 and R10, history
is H5, and PullRequest names are L6.

| ID | Invariant | Status | Where to look |
|---|---|---|---|
| A1 | Every use of an `activePath` names the same directory: the proposed branch, the `hydrator.metadata` read, conflict resolution and restore. | **Violated** for a path with a trailing slash or a leading `./` | [V17](#v17-an-activepath-with-a-trailing-slash-promotes-but-cannot-resolve-a-conflict-or-restore) |
| A2 | The time a PromotionStrategy's version has been active is not reset when another PromotionStrategy promotes on the same branch. | **Violated** | [V18](#v18-another-promotionstrategys-promotion-restarts-the-timed-gate) |
| A3 | Conflict resolution for a PromotionStrategy with an `activePath` takes the proposed branch's content inside that directory and the active branch's content everywhere else. The result is a commit on top of the proposed tip, pushed to the proposed branch without force. | Holds | `MergeWithOursStrategyForPath`, `overlayPathTree`; specs "path-scoped merge: proposed wins inside activePath, active wins outside on conflict" and "removes files deleted in the proposed branch from activePath during conflict resolution" |
| A4 | A PromotionStrategy with nothing new to promote opens no pull request, and its directory on the active branch does not change, while another one promotes. Two that are hydrated at the same time both promote. | Holds | specs "should keep an unchanged app at steady state while the other app receives a change" and "should hydrate and promote each app independently without cross-path interference" |
| A5 | A proposed commit's hydrator note is never reported for another PromotionStrategy's proposed commit. | Holds | `FindMatchingHydratorNote` reads the proposed tip, then that branch's first-parent ancestors, and takes an ancestor's note only if it names the dry SHA already read from `hydrator.metadata`; spec "should not cross-contaminate proposed note dry SHAs while git notes propagate" |

Limits on a shared active branch. All of these come from reading the code. None was run.

- `activePath` is only required to be non-empty. Nothing checks that the PromotionStrategies on a
  branch all set one, or that their paths are distinct and not nested.
  `docs/structuring-your-repos.md` lists these as authoring rules and describes what breaks. The
  proposed branch is built with `path.Join`, which resolves `.` and `..`: `apps/a/../b` proposes on
  the same branch as `apps/b`, `.` proposes on `<branch>-next`, and `../x` proposes on a branch
  outside `<branch>-next/`.
- Nothing checks that a proposed commit changes only its `activePath`. The hydrator is expected to
  keep to its directory (`docs/advanced-usage/custom-hydrator.md`). A proposed commit that also
  changes another directory merges as it is when there is no conflict. Only conflict resolution
  (A3) drops the changes outside `activePath`.
- The active commit of every PromotionStrategy on the branch is the branch tip. When one promotes,
  the active gates of all the others are evaluated again for the new tip and read `pending` until
  each gate has reported for it (G3). The Argo CD gate reports `success` only once that
  PromotionStrategy's Applications show the new tip as their synced revision, and a Git gate that
  targets the active commit evaluates a commit that may be another PromotionStrategy's promotion.
  A2 is the case where the wait starts over.
- Gate keys must differ between PromotionStrategies on the branch. The documentation asks for this
  and nothing enforces it. A CommitStatus is matched by key and commit only (G2), and here every
  PromotionStrategy's active gates name the same commit. With one key, a PromotionStrategy reads the
  other's phase until its own gate has reported for the new tip, and reads `pending` from then on
  (G3). The first half is the unsafe direction and has the same cause as
  [V2](#v2-a-commitstatus-in-another-namespace-releases-a-gate).
- Changing a PromotionStrategy's `activePath` renames its proposed branch and so its PullRequest. A
  PullRequest still open under the old name keeps the ChangeTransferPolicy's labels, so the
  ChangeTransferPolicy then finds two and fails (L1) until the old one is closed or deleted.
- Webhooks for pushes to a shared active branch wake no ChangeTransferPolicy. See
  [Webhooks](#webhooks).

## Git access

How the controllers reach git. Each ChangeTransferPolicy, each ChangeTransferPolicyHistory and each
RestoreActiveCommit has its own bare clone in the controller's temporary directory. A clone holds
commits and trees only. File contents and note texts are downloaded when something reads them. A
reconcile asks the remote once for the tips of its branches and of the two notes refs
(`SnapshotRemoteRefs`), fetches only what moved, and reads everything else from the clone. Writes are
commits built in the clone and pushed: conflict resolution to the proposed branch, a restore to the
active branch, and promotion-history notes. The Argo CD gate has no clone and only asks the remote
for branch tips.

| ID | Invariant | Status | Where to look |
|---|---|---|---|
| F1 | A clone is used by the reconciles of one object and by nothing else, so two git commands never run in one clone at the same time. | Holds | The clone key is the repository URL and an identity (`cloneKey`): `<namespace>/<name>` for a ChangeTransferPolicy and for its history, whose name ends in `-history`, and `<namespace>/<name>-revert` for a RestoreActiveCommit. One object is reconciled by one worker at a time. Specs "keeps each CTP's clone healthy under concurrent merges" and "does not produce mixed-version reads while the remote advances" |
| F2 | A branch is read by its exact name. No other branch, tag or ref changes the answer or makes the read fail. | **Violated** | [V19](#v19-a-branch-name-that-ends-with-an-environment-branch-name-stops-the-argo-cd-gate), [V20](#v20-a-tag-named-originbranch-is-read-instead-of-the-branch) |
| F3 | A branch tip that a reconcile acts on was read from the remote during that reconcile, and its commit is in the clone. A tip from status or from an earlier reconcile only decides whether to fetch. | Holds, apart from F2 | `SnapshotRemoteRefs`, `GetBranchSha`; specs "skips the fetch only when the clone's origin ref already matches the live remote tip" and "uses the SnapshotRemoteRefs snapshot instead of probing, and fetches when the snapshot shows a newer tip" |
| F4 | A push never removes a commit or a note the controller did not read. Conflict resolution and note writes are plain pushes of a commit built on the fetched tip. A restore is leased on the tip it read (R8). Nothing is pushed with an unconditional force. | Holds | `MergeWithOursStrategy`, `MergeWithOursStrategyForPath`, `SetHistoryNote`, `pushCommitWithLease`; specs "leaves a proposed branch that moved after it was read", "leaves an active branch that was rewound after it was read" and "writes from a clone with a stale notes ref without losing the other clone's note" |
| F5 | A read that fails is an error. A commit, a `hydrator.metadata` file or a note that could not be fetched is never reported as absent. | Holds | `GetShaMetadataFromFile`, `GetHistoryNote`, `GetHydratorNote`; specs "reports hydrator metadata it could not download as an error", "reports a promotion-history note it could not download as an error" and "GetShaMetadataFromFile returns an error for an unknown commit sha" |
| F6 | A value from the API reaches git as one argument or one request line. It is never read as an option, as a second request, or as a revision other than the one named. | **Violated** for an `activePath` with a line break | Branches (the CRD refuses a leading `-`, `:` and `..`), commit SHAs (CRD pattern, and `fullObjectID` before a batch; spec "keeps an option-like revision out of the batch and still resolves the others") and the remote URL (spec "stores a remote URL without letting it change other config") hold. `activePath`: [V21](#v21-a-line-break-in-activepath-makes-a-metadata-read-answer-for-another-object) |
| F7 | A git command returns when its context ends, and a reconcile's git commands have a deadline. A remote that stops answering cannot hold a reconcile worker. | **Violated** | [V22](#v22-a-git-command-outlives-its-context-and-nothing-gives-it-a-deadline) |
| F8 | What is kept for the whole process cannot go stale: where each clone is, and conflict results keyed by repository URL and the two commit SHAs. Everything else read from git is kept for one reconcile. | Holds | `gitpaths`, `conflictCache`, and the maps on `EnvironmentOperations`, which each reconcile builds anew. [#2486](https://github.com/argoproj-labs/gitops-promoter/pull/2486) adds one more of the first kind, keyed by repository URL, commit and path. |
| F9 | Credentials reach git only through the environment of the git process. They are not in the command line, the remote URL, the clone's config, a log line, an error, an event or status. | Holds | `gitChildEnv`, `gitHTTPHeaderEnv`, `GetGitHttpsRepoUrl` in each provider; specs "includes auth vars and PATH and omits unset proxy keys" and "sets a URL-scoped extraHeader through env-based git config" |

Limits. All of these come from reading the code. None was run.

- F1 rests on names. A generated ChangeTransferPolicy name ends in a hash of hex digits, so none ends
  in `-history` or `-revert`. A ChangeTransferPolicy created by hand with such a name can share a
  clone with another one's history, or with a RestoreActiveCommit, which deletes its clone when its
  reconcile ends.
- A clone is made once and never repaired (`CloneRepo` returns the registered path). If its directory
  is damaged or removed, that object's reconciles fail until the controller restarts.
- F5 rests on git: it must fail when it cannot download an object the remote is known to have. git
  2.43 does. The image installs the git of its Debian base, which is newer. Three cases are read as
  absent on purpose: a path that is not in a commit that exists, a note that is not valid JSON, and a
  batched read (`LoadCommits`, `LoadHistoryNotes`) that fails, after which each item is read on its own.
- A note is replaced whole (`SetHistoryNote`). A writer that read a commit's note before another
  writer changed it writes its older copy back. Today two writers share a commit only when two
  RestoreActiveCommits were adopted from one restore made by hand.
- The askpass helper (`hack/git/promoter_askpass.sh`) answers every credential prompt with the same
  token, whichever host asks. git follows a redirect on the first request of a fetch or push, so the
  SCM host decides where the token can go.
- Disk and memory are not bounded. See
  [X7](#x7-clones-and-objects-read-from-git-are-not-bounded).

## Tenancy

| ID | Invariant | Status | Where to look |
|---|---|---|---|
| N1 | PullRequest and RestoreActiveCommit lookups are limited to the ChangeTransferPolicy's namespace. | Holds | `ctpPullRequestListOptions`, `restoreActiveCommitsForPolicy` |
| N2 | GitRepository, ScmProvider and Secret references resolve in the namespace of the object that references them. A ClusterScmProvider is the one exception: it is cluster-scoped and its Secret is read from the controller's namespace. | Holds | `GetScmProviderAndSecretFromRepositoryReference` in `internal/utils`; `docs/advanced-usage/multi-tenancy.md` |

CommitStatus lookups are cluster-wide on purpose. G4 is the limit that is supposed to make that safe.

## Webhooks

| ID | Invariant | Status | Where to look |
|---|---|---|---|
| W1 | A webhook delivery only makes a ChangeTransferPolicy reconcile sooner. The payload supplies a SHA and a ref, used to find which one. No promotion decision reads the payload. | Holds | `postRoot`, `lookupCTPByHydratedSHA` |
| W2 | No promotion depends on a webhook arriving. Every ChangeTransferPolicy is reconciled again after the configured requeue duration. | Holds | `Reconcile` in the ChangeTransferPolicy controller |

Deliveries that have no effect, so the promotion waits for the requeue:

- The receiver runs on every replica, but only the leader's ChangeTransferPolicy controller reads the
  queue it fills. A delivery that reaches another replica is acknowledged and goes nowhere.
- A push whose previous SHA matches more than one ChangeTransferPolicy wakes none of them (spec "does
  not enqueue or async-retry when multiple CTPs match the same sha"). ChangeTransferPolicies that
  share an active branch match together on every push to it.
- For Bitbucket Cloud, Bitbucket Data Center and Azure DevOps only the first ref change in a payload
  is read.

## SCM call metrics

What the controller reports about its calls to an SCM's REST API. Each provider in `internal/scms`
records its own calls with `metrics.RecordSCMCall`, next to the call. One record adds one to
`scm_calls_total` and one observation to `scm_calls_duration_seconds`, labelled with the
GitRepository, the ScmProvider, the API, the operation and the response code. For GitHub it also sets
the three `scm_calls_rate_limit_*` gauges from the rate limit headers of the response.
`docs/monitoring/metrics.md` is the contract: there are "counter and histogram metrics for all
network-bound operations", and `response_code` is the HTTP response code. git traffic is counted by
`git_operations_total` and is not covered here.

Two things are asked of these metrics. `scm_calls_total` counts every request the providers send
(M1). The rate limit gauges show what is left of the limit those requests use up (M5). The gauges
report GitHub's limit for each installation and nothing else, as `docs/monitoring/metrics.md` says.
What lowers each SCM's limit, from its documentation, read on 2026-12-04:

| SCM | What lowers its rate limit | In the gauges |
|---|---|---|
| GitHub | Each REST request made with an installation token lowers that installation's limit, whatever the answer. The docs name two exceptions: a conditional request answered with 304, and `GET /rate_limit`. No provider sends either. Requests made as the App with a JWT, which are the installation lookup and the installation token, do not use the installation's limit. GitHub documents no limit for them. | Yes, one series for each installation |
| GitLab | Each authenticated API request, for each user. Every response carries `RateLimit-Limit` and `RateLimit-Remaining`. On a self-managed instance the limit is off until an administrator sets it. | No |
| Bitbucket Cloud | Each request under `/2.0/repositories`, for each user, in a rolling hour. Responses carry the limit and whether it is nearly used up, not what remains. | No |
| Bitbucket Data Center | One token for each authenticated HTTP request, git over HTTP included. An administrator turns it on. No rate limit headers are documented. | No |
| Azure DevOps | Not a number of requests. Each identity's resource consumption is limited, in a sliding five-minute window. `X-RateLimit-*` headers are sent once usage nears the limit. | No |
| Gitea, Forgejo | Neither has a rate limit of its own for API requests. | No |

| ID | Invariant | Status | Where to look |
|---|---|---|---|
| M1 | Every request that an SCM's API answers is counted once in `scm_calls_total` and observed once in `scm_calls_duration_seconds`, whatever the answer. | **Violated** | [V23](#v23-github-does-not-count-a-check-run-call-that-fails), [V25](#v25-gitlab-counts-one-call-for-several-requests-when-its-client-retries), [V26](#v26-some-requests-are-never-counted). Spec table "counts every request the SCM answered": 40 of its 52 entries hold |
| M2 | `response_code` is the status code the SCM sent for that request. | **Violated** on Azure DevOps and Bitbucket Cloud | [V24](#v24-azure-devops-and-bitbucket-cloud-record-a-status-code-the-scm-did-not-send). The other five record the code of the response: spec table "records the status code the SCM answered a failed call with" |
| M3 | A request that gets no response is counted, and not under a status code. Every provider records it the same way. | **Violated** | [V27](#v27-a-call-that-gets-no-response-is-not-counted-or-is-counted-as-a-500) |
| M4 | A counted call is a request that was sent. | **Violated** on GitHub | [V29](#v29-github-counts-calls-that-were-not-sent-while-a-rate-limit-lasts) |
| M5 | The rate limit gauges show what the SCM last reported for the limit they track. Every request that lowers that limit updates them from its response, and nothing else changes them. | **Violated** | [V23](#v23-github-does-not-count-a-check-run-call-that-fails), [V32](#v32-the-web-request-gates-github-requests-do-not-update-the-rate-limit-gauges), [V28](#v28-a-github-response-without-rate-limit-headers-sets-the-rate-limit-gauges-to-zero). The provider's pull request and check run calls that succeed hold: spec table "updates the rate limit gauges from every request that lowers GitHub's rate limit". The installation lookup leaves them alone, as it should: it uses the App's budget, and `findInstallation` passes no rate |
| M6 | A call is labelled with the GitRepository and the ScmProvider it was made for. Where `spec.metrics.labels.gitRepository` hides the repository, its labels are blank. | Holds | `SCMCallScope` in `api/v1alpha1`, `RecordSCMCall` and `withRepositoryLabels` in `internal/metrics`; spec table "labels a call with the GitRepository and the ScmProvider it was made for", and in `internal/metrics` the specs "keeps same-named namespaced resources on separate series" and "aggregates counters and histograms with None" |
| M7 | The `api` and `operation` labels have the values `docs/monitoring/metrics.md` lists. | **Violated** on GitHub | [V30](#v30-github-records-commit-status-updates-under-an-operation-the-docs-do-not-list) |
| M8 | Every metric the controller records is registered, so that it is exposed, and is listed in `docs/monitoring/metrics.md`. | **Violated** | [V31](#v31-webhook_calls_total-is-recorded-but-never-exposed). Every other metric in `internal/metrics` is registered and listed |

Limits.

- Everything here was run against the test SCM server in `test/scmserver`, not against a real SCM.
  Each spec compares that server's request log with the metric. Where a result rests on what the
  test server answers, the entry says so.
- M1 covers the requests the providers in `internal/scms` send. The web request gate also sends
  requests to the SCM with `authentication.scm`. It counts them in
  `webrequest_commit_status_http_requests_total`, by WebRequestCommitStatus, not by ScmProvider.
- What lowers a rate limit was read from each SCM's documentation and tried against no SCM. The M5
  specs rest on the test server, which charges every request made with the installation token
  against the installation's limit and reports what remains on each response.
- The gauges track GitHub only. GitLab reports what remains of its limit on every response, and
  Azure DevOps reports it as usage nears the limit. The gauges read neither, as documented.
- Whether git over HTTPS with the installation token lowers GitHub's REST API limit was not
  checked.
- Only the first page of a list was run. GitHub and Bitbucket Data Center record each page of a
  pull request list, which was read. Whether Bitbucket Cloud's client library fetches further pages
  on its own was not checked.
- The duration is measured around the client library's call. It includes whatever the library does
  inside: see [V25](#v25-gitlab-counts-one-call-for-several-requests-when-its-client-retries).
- Some requests are counted under a label that names another operation. Azure DevOps reads a pull
  request's iterations as `PullRequest` `list` and posts a pull request status as `CommitStatus`
  `create`. Bitbucket Cloud reads the merge commit after a merge as `PullRequest` `get`. The docs do
  not say either way, so these are not listed as violations.
- A gauge is what the last response said. `scm_calls_rate_limit_reset_remaining_seconds` is the time
  to the reset as of that response, and does not count down between calls.
- Series are never removed. See [X8](#x8-metric-series-are-never-removed).

## Security

Who can do what to a promotion through objects or input they control. The others in a tenant's
namespace are N1, N2 and G4. Everything below was found by reading the code. None has a spec yet, and
none was tried against a real SCM or cluster.

| ID | Invariant | Status | Where to look |
|---|---|---|---|
| X1 | The controller adopts and merges only pull requests whose source branch is in the GitRepository itself, never one opened from a fork. | Holds on GitHub. **Suspected** on GitLab, Bitbucket Cloud, Azure DevOps, Gitea and Forgejo. Not checked on Bitbucket Data Center. | `FindOpen` in each provider; [X1 below](#x1-a-pull-request-from-a-fork-can-be-adopted) |
| X2 | An ArgoCDCommitStatus reads, reports and is affected only by Applications its author is allowed to see. | **Suspected** | `Reconcile` in the Argo CD gate controller; [X2 below](#x2-the-argo-cd-gate-reads-applications-in-every-namespace) |
| X3 | The web request gate attaches an SCM credential only to a request whose host is that credential's SCM. | **Suspected** | `validateURLHostAgainstScmProvider`, `applySCMAuthentication`; [X3 below](#x3-the-scm-credential-host-check-and-the-credential-come-from-two-lookups) |
| X4 | Nothing a gate author controls makes the controller read or wait without bound. | **Suspected** for the web request gate | `makeHTTPRequest`, `applyAuthentication`; [X4 below](#x4-web-request-gate-responses-and-token-fetches-are-not-bounded) |
| X5 | The webhook receiver acts only on deliveries from the SCM, and a delivery cannot exhaust the controller's memory or goroutines. | **Suspected** | `postRoot`, the enqueue function in the ChangeTransferPolicy controller; [X5 below](#x5-the-webhook-receiver-accepts-any-delivery-of-any-size) |
| X6 | A gate is decided only by refs that the SCM's branch protection can cover. | **Suspected** | `setCommitMetadata`, `getEffectiveHydratedDrySha`, `RestoreBlockState`; [X6 below](#x6-the-notes-refs-decide-gates-and-branch-protection-does-not-cover-them) |
| X7 | Nothing a tenant or a pusher controls makes the controller's clones or its reads from git grow without bound. | **Suspected** | `CloneRepo`, `RemoveClone`, `fetchBlobs`; [X7 below](#x7-clones-and-objects-read-from-git-are-not-bounded). A remote that stops answering is [V22](#v22-a-git-command-outlives-its-context-and-nothing-gives-it-a-deadline). |
| X8 | Nothing a tenant controls makes the controller's metric series grow without bound. | **Suspected** | `RecordSCMCall`, `RecordGitOperation`, `SetGitRepositoryLabels`; [X8 below](#x8-metric-series-are-never-removed) |

A design point that is not a bug: with `authentication.scm` on a GitRepository that uses a
ClusterScmProvider, any tenant who can create a WebRequestCommitStatus can send requests with any
method to the SCM host under the cluster's credential, and read the responses through
`status.successOutput`. The host check limits where the credential goes, not what it is used for.

### X1: a pull request from a fork can be adopted

`FindOpen` on GitLab, Bitbucket Cloud, Azure DevOps, Gitea and Forgejo looks for an open pull request
by source and target branch name. None of them checks that the source branch is in the repository
itself. Anyone who can open a pull request from a fork whose branch has the same name as the proposed
branch (`<env>-next`) can have the controller adopt it (see [How the controller treats what `FindOpen`
says](#pullrequest-resource-and-the-scm)). GitHub checks the head repository (`isSameRepositoryHead`).

What follows differs by provider:

- On Bitbucket Cloud the merge has no head guard (G5), so the fork's branch is merged into the
  environment branch, whatever it contains. That content has passed none of the gates.
- On the others the merge requires the head to be `spec.mergeSha`. A fork can reach that only by
  pushing the proposed commit itself, so what merges is what the gates passed. The fork owner can
  instead push something else to hold the environment's promotions.

Fix direction: on every provider, keep only pull requests whose source repository is the
GitRepository's, as the GitHub provider does.

### X2: the Argo CD gate reads Applications in every namespace

The gate lists Applications by its label selector in all namespaces of every connected cluster, with
the controller's own access. `status.applicationsSelected` then names each one it matched: cluster,
namespace, name, health, sync status and synced revision. A tenant who can create an
ArgoCDCommitStatus can therefore read that much about Applications in namespaces they cannot read.
The reverse also holds: a labelled Application in another namespace is counted in the tenant's gate.
It can hold the environment (unhealthy), or stop the gate from evaluating with a different repository
URL, which freezes an earlier `success` ([V9](#v9-a-gate-that-cannot-evaluate-keeps-its-earlier-success)).

Fix direction: limit the list to namespaces the ArgoCDCommitStatus is allowed to use, for example
Argo CD's own `sourceNamespaces` rules or an allow list on the gate.

### X3: the SCM credential host check and the credential come from two lookups

With `authentication.scm`, `validateURLHostAgainstScmProvider` resolves PromotionStrategy, then
GitRepository, then ScmProvider, and checks the request's host against that provider. Later in the
same reconcile, `applySCMAuthentication` resolves the chain again and attaches the credential of
whatever provider it finds then. A tenant who can edit the GitRepository can switch
`spec.scmProviderRef` between their own ScmProvider, whose host they choose, and a ClusterScmProvider.
If the switch lands between the two lookups, the cluster's credential is sent to the tenant's host.
The window is short, but the tenant can retry as often as the gate reconciles.

Fix direction: resolve the provider and secret once, check the host against that, and attach that
same credential.

### X4: web request gate responses and token fetches are not bounded

`makeHTTPRequest` reads the whole response body into memory with no limit. The OAuth2 token fetch in
`applyAuthentication` runs outside the request's timeout. A gate pointed at a server that sends an
endless body, or a token endpoint that never answers, can use up the controller's memory or hold a
reconcile worker.

Fix direction: read through `io.LimitReader`, and give the token fetch the request's context.

### X5: the webhook receiver accepts any delivery of any size

`postRoot` checks no signature or token, and reads the whole request body (`io.ReadAll`, marked TODO
in the code). Anyone who can reach the receiver can make the controller reconcile ChangeTransferPolicies
(W1 limits that to reconciles), or send a body large enough to exhaust memory. The receiver runs on
every replica, and on a replica that is not the leader nothing drains the queue it fills. After 1024
deliveries that matched a ChangeTransferPolicy, each further handler blocks for good, so goroutines
and connections pile up.

Fix direction: verify each provider's webhook secret or signature, cap the body size, and run the
receiver only on the leader or make the enqueue non-blocking.

### X6: the notes refs decide gates, and branch protection does not cover them

The controllers read two notes refs and trust them as much as the environment branches:

- `refs/notes/hydrator.metadata`. The note on a proposed commit says which dry SHA that environment is
  hydrated for, and it is preferred over the commit's own `hydrator.metadata` (`setCommitMetadata`,
  `getEffectiveHydratedDrySha`). The ordering gate uses it twice: as the dry SHA it checks the
  upstreams for, and as each upstream's "hydrated for" (O2).
- `refs/notes/promoter.history`. A note with `Promoter-restore-unblocked-at` lifts a restore's hold
  (R4), and the notes are the record history is built from. The limits under
  [Hydrator metadata and history](#hydrator-metadata-and-history) already say so.

Branch protection and rulesets on the SCM cover branches and tags. Whoever has write access to the
repository can usually push `refs/notes/*`, including people who cannot push to an environment branch
or its `-next` branch.

What a writer of the hydrator notes can do: take a dry SHA that the downstream environment has
proposed and its upstream has not promoted. Put a note on both proposed tips that names the dry SHA
the upstream runs now. The gate then checks the upstream for that older dry SHA, finds it active and
healthy, and reports `success` for the downstream's proposed commit, which carries the new change.
The downstream merges ahead of its upstream. The gate's answer was checked by calling
`evaluateUpstreams` with those statuses: pending with the hydrator's own notes, not pending with the
rewritten ones. Pushing such notes past an SCM's permissions was not tried, and that check was not
kept as a spec.

Fix direction: none that is small. The note and `hydrator.metadata` disagree on purpose when a new dry
commit changes nothing for an environment, and the controller cannot tell a newer dry SHA from an
older one without the dry branch. Short of a redesign, document that the notes refs need the same
protection as the environment branches, where the SCM offers it.

### X7: clones and objects read from git are not bounded

Two things grow with input a tenant or a pusher controls:

- Clones. Only the RestoreActiveCommit controller removes its clone. The clone of a
  ChangeTransferPolicy and the clone of its history stay on disk after the objects are deleted, until
  the controller stops (`cmd/main.go` removes them on shutdown). Each holds the full commit and tree
  history of its branches. A tenant who creates and deletes PromotionStrategies under new names
  leaves two clones per environment each time.
- Reads. `hydrator.metadata`, commit messages and notes are read whole into memory
  (`runCmdWithEnvAndStdin` buffers all of a command's output). Whoever can push to a proposed branch
  can commit a `hydrator.metadata` of any size, and the next reconcile downloads and buffers it.

Fix direction: remove the clones when the ChangeTransferPolicy is deleted, and refuse a
`hydrator.metadata` or a note above a size limit (`git cat-file --batch-check` gives the size before
the content is read).

### X8: metric series are never removed

`scm_calls_total` has a series for each combination of GitRepository, ScmProvider, API, operation
and response code that was ever recorded. `scm_calls_duration_seconds` has fourteen for each, and
the two `git_operations_*` metrics are labelled the same way. Nothing removes a series when its
GitRepository or ScmProvider is deleted. Only `SetGitRepositoryLabels` resets them, when the setting
changes. `docs/monitoring/metrics.md` says the series count grows with the number of
GitRepositories. It grows with the number that ever existed.

A tenant who creates GitRepositories under new names and deletes them again, each used by one
PullRequest or CommitStatus, adds series that stay until the controller restarts: in the
controller's memory and in every scrape. The call does not have to succeed, because a failed call
is recorded too. `spec.metrics.labels.gitRepository: None` blanks the repository labels, which ends
this for GitRepositories. The ScmProvider labels remain, and a tenant can create ScmProviders too.

The rate limit gauges of a deleted ScmProvider keep their last values as well. An alert on a low
`scm_calls_rate_limit_remaining` keeps firing for a provider that is gone.

Direction: delete the series of a GitRepository and of a ScmProvider when the object is deleted
(`DeletePartialMatch`).

## Known violations

Each one has a failing spec. The specs for V1, V2, V3, V4 and V6 are in
`internal/controller/changetransferpolicy_gating_invariants_test.go`, and the spec for V5 is in
`test/scmserver/invariants_test.go`. From V7 on, each entry names its file. V15 to V18 are about
[shared active branches](#shared-active-branches), V19 to V22 about [git access](#git-access), and
V23 to V32 about [SCM call metrics](#scm-call-metrics).

### V1: a merge request carries over to newer commits

Breaks G1, and through it G6, G7, R1 and R2.

Once the controller sets a PullRequest to `spec.state: merged`, nothing sets it back to `open`. On
later reconciles `createOrUpdatePullRequest` keeps the existing state and updates `spec.mergeSha` to
the new proposed commit, without checking that commit's gates. The PullRequest controller then
merges it.

This needs a delay between the merge request and the SCM merge: a required review or check on the
SCM, an SCM outage, or a hydrator push that lands in that window. In the last case the head guard
rejects the first attempt, the next reconcile rewrites `spec.mergeSha`, and the retry succeeds.

Specs: "does not carry a merge request over to a newer proposed commit whose gate is pending" and
"does not promote a proposed commit whose gate reports failure".

Fix: [#2480](https://github.com/argoproj-labs/gitops-promoter/pull/2480) decides the PullRequest state
on every reconcile and keeps a merge request only while a new one would still be made: every proposed
gate `success` for the proposed commit, `autoMerge` on, and no restore hold. When it
merges, remove the `known-violation` label from the two specs, set G1, G6, R1 and R2 back to Holds,
and delete this entry.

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
- `activePath` values `apps/payments-api` and `apps/payments/api` on one
  [shared active branch](#shared-active-branches), which give two proposed branches and one
  PullRequest name

Both owners apply the object with forced ownership, so each would overwrite the other's. In the
`activePath` case the two source branches differ and `spec.sourceBranch` on a PullRequest cannot
change, so the second ChangeTransferPolicy's apply is rejected and it cannot open a pull request while
the first one's exists. The name collisions are tested. Running two colliding PromotionStrategies
together is not.

Specs: the four "gives two ..." specs under "ChangeTransferPolicy derived names and validation".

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

Fix: [#2485](https://github.com/argoproj-labs/gitops-promoter/pull/2485) pages through the open pull
requests, following the Link header, and adds the same spec for every provider as
`test/scmserver/findopen_test.go`. When it merges, delete this spec from
`test/scmserver/invariants_test.go` (the new file covers it), set S1 back to Holds, and delete this
entry.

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

### V7: the web request gate passes a commit it never asked about

Breaks C5.

In polling mode the gate decides whether to send a request from the time of the last request alone
(`resolveHTTPExecutionDecision`). When a new commit arrives within the polling interval of the last
request, no request is sent, and `success.when` is evaluated with `Response` nil and `Phase` set to
the phase reported for the previous commit. The expression the documentation gives for polling mode,
`Response != nil ? Response.StatusCode == 200 : Phase == "success"`, then returns `success` for the
new commit. When the gate reports on the proposed commit, that `success` is final, so the new commit
is never requested at all.

Spec: "does not report success for a commit that arrives within the polling interval of the last
approval", both entries, in `internal/webrequest/invariants_test.go`.

Fix direction: send a request whenever the commit reported on differs from the one the last request
was made for, whatever the interval says, and do not pass the previous commit's phase as `Phase`.

### V8: the Argo CD gate reports success from the clusters it can reach

Breaks C6.

The gate lists Applications on the clusters the kubeconfig provider has connected at that moment. A
cluster is missing from that list until its cache has synced after a controller start, and from the
moment its kubeconfig Secret is deleted or changed. The gate does not know which clusters an
environment's Applications are expected on, so it reports from the rest: `success` if the Applications
it can still see are healthy.

Spec: "does not report success for an environment while one of its clusters is not connected", in
`internal/controller/gate_controller_invariants_test.go`. It deletes the kubeconfig Secret of a cluster
that holds a degraded Application. The controller start case rests on reading the code.

Fix direction: record the clusters an environment's Applications were last seen on, and report
`pending` while one of them is not connected. Wait for every configured cluster before the first
evaluation after a start.

### V9: a gate that cannot evaluate keeps its earlier success

Breaks C7.

Both gates return an error before they write any CommitStatus, so the ones already written stay.

- The Argo CD gate stops for every environment when the Applications it selects do not share one
  repository URL, or when it selects none. One Application with the selector's labels and another
  repository is enough. An environment that was `success` stays `success` while its Applications
  degrade.
- The Git gate stops when its expression does not compile. The API documentation of
  `status.environments[].phase` says that case is reported as `failure`.

The stale `success` is for a commit that did pass. It matters when that commit should stop passing:
an environment that degrades while a Timed gate is still counting is promoted from anyway.

Specs: "does not keep reporting success for an environment it can no longer evaluate" and "does not
keep reporting success once its expression no longer compiles", in
`internal/controller/gate_controller_invariants_test.go`.

Fix direction: when the gate's own configuration is what stops it, write `pending` or `failure` for
each environment before returning the error. In the Argo CD gate, evaluate each environment on its
own so one environment's fault does not stop the others.

### V10: the Git gate misses trailers that directly follow the subject

Breaks C8.

`getCommitData` parses trailers from the commit body alone. For a message that is a subject line and
a trailer block, the body is only the trailer block, and git does not read trailers from a message
with no paragraph before them. `Commit.Trailers` is empty. An expression that requires a trailer, such
as the documented `"Approved-for-production" in Commit.Trailers`, holds a commit that carries it. An
expression that forbids one, such as `!("Do-not-promote" in Commit.Trailers)`, passes a commit that
carries it.

Spec: "gives the expression the trailers of a commit whose message is a subject and a trailer block",
in `internal/controller/gate_controller_invariants_test.go`.

Fix direction: parse the trailers from the subject and body together.

### V11: the Scheduled gate skips an exclusion that starts in the skipped hour

Breaks C9.

`isInsideCronWindow` asks the cron library for the window starts between `now - duration` and `now`.
The library returns no start for a time that does not exist on the wall clock, so on the day clocks
go forward an exclusion that starts in the skipped hour does not happen at all, for its whole
duration. `0 2 * * 0` for four hours in `America/New_York` does not hold promotions on the second
Sunday of March. An allow window is missed the same way, which holds promotions rather than releasing
them.

Spec: "holds an exclusion that starts in the hour a daylight-saving change skips", in
`internal/controller/gate_controller_invariants_test.go`.

Fix direction: when a start falls in the skipped hour, start the window at the first instant after
it.

### V12: the Timed gate counts from the commit date

Breaks C10.

The gate measures from `Active.Hydrated.CommitTime`, the committer date of the active branch's tip.
The documentation says this is when the commit was deployed. That is true when the merge creates a
commit. A fast-forward merge makes the hydrator's own commit the tip, and its date is when it was
hydrated. Later environments are hydrated at the same time as the first and merged after the earlier
ones have waited, so their wait is already over when the commit becomes active.

Spec: "does not count the time before a commit became active", in
`internal/controller/gate_controller_invariants_test.go`.

Fix direction: count from the time the controller first saw the commit as active, for example a
timestamp the ChangeTransferPolicy records when `status.active.hydrated.sha` changes. The merge time
in the promotion-history note falls back to the same commit date, so it does not help here.

### V13: a gate key with an underscore or a dot makes git drop every trailer

Breaks T1.

Each gate adds a trailer whose token contains the gate's key. Git accepts only letters, digits and
`-` in a trailer token, and one line it does not accept makes it read the whole paragraph as text.
The CRD pattern for a key allows `_` and `.`. With such a key, git finds no trailers in the pull
request's commit message, `writePromotionHistoryNote` records nothing for that promotion, and history
shows it without its pull request or commit statuses. Anchoring the pattern (V4) does not fix this.

Spec: "keeps the trailer block parseable for a commit status key the CRD accepts", entries "with an
underscore" and "with a dot", in `internal/controller/history_invariants_test.go`.

Fix direction: encode the key in the trailer token, or read the promoter's trailers with the
controller's own parser instead of git's.

### V14: history on a shared active branch lists every promotion strategy's promotions

Breaks H5.

`calculateHistory` walks the active branch's first-parent commits and makes an entry from each. It
does not check that the commit promoted this ChangeTransferPolicy's `activePath`.
`docs/structuring-your-repos.md` recommends one active branch per environment for large monorepos,
with a PromotionStrategy per directory. There every ChangeTransferPolicyHistory for the branch lists
the pull requests of all of them, and the twenty-commit limit is shared, so a busy neighbour pushes a
policy's own promotions out of its history.

Spec: "lists only its own promotions when PromotionStrategies share an active branch", in
`internal/controller/history_invariants_test.go`.

Fix direction: keep a commit only if its note's `Pull-request-source-branch` is this policy's proposed
branch, or if the commit changed `activePath`.

### V15: a restore on a shared active branch restores every PromotionStrategy on it

Breaks R9.

A restore commit is marked by its `Promoter-restored-from` trailer. `RestoreBlockState` reads that
marker from the active tip and does not ask which directory the restore changed. R8 holds: the commit
itself changes only the `activePath` of the PromotionStrategy it was made for. But every
ChangeTransferPolicy on the branch then treats the tip as its own restore:

- `evaluateRevertGate` holds auto-merge for all of them (R2).
- `ensureRestoreActiveCommitForRestoreTip` adopts the tip for each ChangeTransferPolicy that has no
  RestoreActiveCommit. It creates one for that PromotionStrategy with the same target SHA, and the
  RestoreActiveCommit controller runs it. That PromotionStrategy's directory is rolled back to what
  it held at the first restore's target, in a second restore commit.

In the spec two applications are each promoted twice and application one is restored to the first
version. A moment later application two is back on its first version too. Running the spec also
showed what follows, which it does not assert: the second restore commit is now the tip, so the
RestoreActiveCommit the user created is deleted as superseded (R5) and replaced by an adopted one,
whose `status.blockedDrySha` is the version it restored to, not the one it moved off of.

Read, not run: `spec.blockEnvironment: false` on any of these RestoreActiveCommits stamps the note of
the tip they share, which releases every PromotionStrategy on the branch.

Specs: "restores one PromotionStrategy and leaves the other one's directory alone" and "does not hold
application two", in `internal/controller/activepath_invariants_test.go`.

Fix: [#2486](https://github.com/argoproj-labs/gitops-promoter/pull/2486) fixes this and V16. With an
`activePath`, the restore state is read from the most recent commit at or before the tip that changed
that path, not from the tip. A restore then holds, and is adopted, only for the path it changed. That
also covers restores made by hand, with no new trailer. When it merges, remove the `known-violation`
label from the two specs, set R9 back to Holds, and delete this entry.

### V16: another PromotionStrategy's commit lifts a restore's hold

Breaks R10.

The hold is read from the active tip alone. On a shared active branch the next commit from any other
PromotionStrategy is a tip without the restore marker. `evaluateRevertGate` then reports no hold for
the restored PromotionStrategy, so its next hydrated commit is auto-merged, and nobody set
`blockEnvironment` to `false`. `deleteSupersededRestoreActiveCommits` also deletes its
RestoreActiveCommit, because the restore is now behind the tip (R5), and deleting does not stamp the
note (R3).

Today the other commit has to be a pull request merged by hand, because V15 holds auto-merge for
every PromotionStrategy on the branch. Once V15 is fixed, any promotion by a neighbour does it.

The spec builds the branch in a local repository, restores application one with
`RestoreActiveBranch`, adds a commit for application two, and asks `evaluateRevertGate` for
application one's hold. The deletion of the RestoreActiveCommit was read, not run.

Spec: "still holds application one after application two is promoted", in
`internal/controller/activepath_invariants_test.go`.

Fix: the same pull request as V15,
[#2486](https://github.com/argoproj-labs/gitops-promoter/pull/2486). The hold is read from the most
recent commit that changed `activePath`, so other paths' commits leave it in force, and a
RestoreActiveCommit is superseded only once a later commit changes its `activePath`. When it merges,
remove the `known-violation` label from the spec, set R10 back to Holds, and delete this entry.

### V17: an activePath with a trailing slash promotes but cannot resolve a conflict or restore

Breaks A1.

`activePath` is only required to be non-empty. The PromotionStrategy controller builds the proposed
branch with `path.Join`, and `GetShaMetadataFromFile` builds the `hydrator.metadata` path the same
way, so `apps/payments/` and `./apps/payments` promote exactly like `apps/payments`.
`overlayPathTree` passes the value to git as written, and `git read-tree --prefix` rejects both
spellings. A RestoreActiveCommit for such a PromotionStrategy fails on every reconcile. Conflict
resolution uses the same function, so the first conflict between the proposed and active branches
also fails on every reconcile and the promotion stops there. On a shared active branch conflicts are
routine when each hydrated commit also rewrites the root `hydrator.metadata` (spec "returns true when
disjoint app paths share modifications to root hydrator.metadata").

Nothing wrong is promoted. Both operations fail before they write anything.

Specs: the "with a trailing slash" and "with a leading ./" entries of "restores the directory an
activePath names, however the path is spelled", in
`internal/controller/activepath_invariants_test.go`. They run the restore. Conflict resolution with
these spellings was not run.

Fix direction: validate `activePath` on the PromotionStrategy, its environments, the
ChangeTransferPolicy and the ChangeTransferPolicyHistory: no leading or trailing slash, and no empty,
`.` or `..` segment. That also closes the `path.Join` cases listed under
[Shared active branches](#shared-active-branches). The specs then become checks that the API rejects
these values.

### V18: another PromotionStrategy's promotion restarts the Timed gate

Breaks A2.

The Timed gate counts from the commit time of `status.active.hydrated`, which is the tip of the
active branch. On a shared active branch the tip changes whenever any PromotionStrategy promotes, so
each promotion sets the timer of every other PromotionStrategy in that environment back to zero.
It follows that when the PromotionStrategies on a branch promote more often than the gate's duration,
none of them gets past that environment.

This holds promotions longer than asked, never shorter.

Spec: "keeps one PromotionStrategy's Timed gate running while the other one promotes", in
`internal/controller/activepath_invariants_test.go`.

Fix direction: the same as [V12](#v12-the-timed-gate-counts-from-the-commit-date), counted for the
PromotionStrategy and not for the branch: record when this PromotionStrategy's active dry SHA last
changed and count from that.

### V19: a branch name that ends with an environment branch name stops the Argo CD gate

F2. `LsRemote` passes the branch names to `git ls-remote --heads <url>` as patterns, and git matches a
pattern against the end of each ref name. `environment/development` therefore also selects
`refs/heads/team/environment/development`. `LsRemote` expects one line per branch it asked for. With
an extra line it fails with `missing branches: []`, for every branch in the call.

The Argo CD gate resolves all the environment branches of an ArgoCDCommitStatus in one call
(`getHeadShasForBranches`). While such a branch exists, the gate's reconcile fails before it writes
any CommitStatus, for every environment. Phases it reported earlier stay
([V9](#v9-a-gate-that-cannot-evaluate-keeps-its-earlier-success)). A new active commit gets no
report, so every promotion that waits on the gate waits until the branch is deleted. Anyone who can
push a branch of any name can cause this, and so can an ordinary name: with an environment branch
`production`, a branch `hotfix/production` is enough. The gate's side was read, not run. The spec
calls `LsRemote`.

`GetBranchSha` uses `LsRemote` only to decide whether to fetch, and fetches when it fails.
`SnapshotRemoteRefs` asks for full ref names and keeps exact matches, so it is not affected.

Spec: "finds a branch when another branch's name ends with it", in
`internal/git/access_invariants_test.go`.

Fix: [#2488](https://github.com/argoproj-labs/gitops-promoter/pull/2488) asks for
`refs/heads/<branch>` through `lsRemoteRefs` and keeps the exact matches only. A branch that exists
only as the end of a longer name is then reported missing. When it merges, remove the
`known-violation` label from the spec and delete this entry. F2 holds again once V20 is fixed too.

### V20: a tag named `origin/<branch>` is read instead of the branch

F2. `FetchBranch` fetches a branch into `refs/remotes/origin/<branch>` without `--no-tags`, so git
also fetches every tag that points into that branch's history. The code then names the branch
`origin/<branch>`, and git reads that name as the tag `refs/tags/origin/<branch>` before it reads the
fetched branch.

In the spec, a tag `origin/environment/development` points at the branch's first commit. After the
branch moves, `GetBranchSha` returns the tag's commit as the tip. The other reads by that name were
read, not run:

- The ChangeTransferPolicy reports the tag's commit as its active or proposed commit in each
  reconcile that fetches. The next reconcile skips the fetch and returns the real tip (F3).
- History is listed from the tag's commit every time (`calculateHistory` walks `origin/<active>`).
- A restore reads the tag's commit as the active tip. It refuses a target newer than the tag as not
  in the branch's history. For an older target its lease names a commit the branch is not at. No
  restore succeeds while the tag exists.
- With such a tag for the proposed branch, conflict resolution builds on the tag's commit, and the
  push is rejected.

Anyone who can push a tag can cause it. Tags are protected separately from branches.

Spec: "reads a branch, not a tag named origin/\<branch>", in `internal/git/access_invariants_test.go`.
It uses a lightweight tag.

Fix: [#2489](https://github.com/argoproj-labs/gitops-promoter/pull/2489) fetches with `--no-tags`
and reads every branch as `refs/remotes/origin/<branch>`, through the now exported `TrackingRef`:
`GetBranchSha`, `HasConflict`, both conflict resolutions, the restore and `calculateHistory`. When it
merges, remove the `known-violation` label from the spec and delete this entry. F2 holds again once
V19 is fixed too.

### V21: a line break in activePath makes a metadata read answer for another object

F6. `spec.activePath` only has to be non-empty. `LoadCommitAndMetadataBlobs` writes one request per
commit, `<sha>:<activePath>/hydrator.metadata`, on its own line to `git cat-file --batch`, and
`parseCatFileBatch` pairs answers with requests by position. With a line break in the path each
request is two lines, and the answer to the second line of the first request is recorded for the
second request.

The ChangeTransferPolicy controller makes this call on every reconcile, for the active and the
proposed commit. In the spec the path is `apps/one/hydrator.metadata`, a line break, then
`<active commit>:apps/two`. The proposed commit is then reported with the dry SHA of `apps/two` on the
active commit. Any commit in the clone and any directory can be named that way.

This gives nobody access they lack: whoever sets `activePath` already chooses the repository, the
branches and the directory, and it is their own promotion that reads the wrong dry SHA. It is listed
because a request is built from a value nothing validates, which is also the cause of
[V17](#v17-an-activepath-with-a-trailing-slash-promotes-but-cannot-resolve-a-conflict-or-restore).

Spec: "reads the commit it was asked about when activePath has a line break", in
`internal/git/access_invariants_test.go`.

Fix direction: validate `activePath` in the CRD as a clean relative path without control characters.
That also fixes V17 and the `.` and `..` limit under
[Shared active branches](#shared-active-branches).

### V22: a git command outlives its context, and nothing gives it a deadline

F7. There are two parts.

No deadline. A reconcile's context has none (controller-runtime's `ReconciliationTimeout` is not
set), no call into `internal/git` adds one, and git is given no low-speed limit. A remote that
accepts the connection and then stops answering holds the git command, and with it the reconcile
worker. The object is not reconciled again while that reconcile runs. This part was read.

No stop. `runCmdWithEnvAndStdin` starts git with `exec.CommandContext` and collects its output
through pipes. When the context ends, Go kills the git process. For a remote command git has started
a helper (`git-remote-https`) that holds the connection and the same pipes, and the call waits for
the pipes to close. It returns when the remote hangs up. In the spec the context ends after 2
seconds, the remote never answers, and `LsRemote` has not returned 13 seconds later. So a deadline
alone would not free the worker, and a reconcile stuck this way does not end on shutdown either.

The ScmProvider names the host. A tenant with their own ScmProvider can point it at a server that
stalls. Each of their ChangeTransferPolicies then holds one of the workers every tenant shares.

Spec: "stops when its context ends while the remote does not answer", in
`internal/git/access_invariants_test.go`.

Fix: [#2490](https://github.com/argoproj-labs/gitops-promoter/pull/2490) runs git in a process group
of its own on Unix and kills the whole group when the context ends, with a 10-second `WaitDelay` as a
backstop, which is the only stop on Windows. git also gives up on an HTTP request that receives less
than 1 byte per second for 60 seconds. The operator can change that with `GIT_HTTP_LOW_SPEED_LIMIT`
and `GIT_HTTP_LOW_SPEED_TIME`. No deadline is added for a whole reconcile, so a slow transfer that
keeps moving still runs to completion. When it merges, remove the `known-violation` label from the
spec, set F7 back to Holds with its deadline described as that stall limit, and delete this entry.

### V23: GitHub does not count a check run call that fails

M1, M5. `createCheckRun` and `updateCheckRun` return on an error before they reach
`handleCheckRunResponse`, which is the only place that records the call. A check run request that
GitHub answers with a 4xx or a 5xx is not counted, its duration is not observed, and the rate limit
gauges are not updated from it. That includes the 403 that says the rate limit is used up, and the
404 on an update that makes the controller create the check run again. Each of these requests
lowers the installation's limit like any other, so the gauges miss them. GitHub's pull request calls
record before they look at the error, so they are not affected.

Every gate reports through a CommitStatus, and on GitHub each of those is a check run call. While
GitHub rejects them, `scm_calls_total` shows no failed `CommitStatus` call. The successes just stop.

Specs: "counts a GitHub check run call that fails" and "updates the rate limit gauges from a GitHub
check run call that fails", in `test/scmserver/metrics_invariants_test.go`, as are the specs of
every entry down to V30.

Fix direction: record in both functions before the error check, when there is a response, as the
pull request calls do.

### V24: Azure DevOps and Bitbucket Cloud record a status code the SCM did not send

M2. Neither client library hands back the HTTP response, so the providers work the code out.

- Azure DevOps. `Create`, `Update`, `Close`, `Merge` and `FindOpen` record 201 or 200 when the call
  returned no error and 500 when it returned any error. `Get` tells a 404 apart. Creating a commit
  status records 201 or 500. The label calls and the pull request status calls read the code from
  the error (`azureDevOpsHTTPStatusCode`), and record 200 or 201 for a success.
- Bitbucket Cloud. `parseErrorStatusCode` reads the code from the start of the error text and knows
  400, 401, 404 and 409. Everything else is 500. A success is recorded as the code the call expects.

In the specs a 403, a 429 and a 503 are each recorded as 500 on both. So rate limiting, and a
credential that lost its access, look like server errors. An alert on `response_code=~"5.."` fires
for them, and one on 429 never does.

Two successes differ too. Azure DevOps records 200 for a label removal that the test SCM server
answered with 204, and 201 for a pull request status that it answered with 200. Whether Azure DevOps
itself answers so was not checked. The recorded code is assumed either way.

Specs: the Azure DevOps and Bitbucket Cloud entries of "records the status code the SCM answered a
failed call with", and the two Azure DevOps entries of "records the status code the SCM answered a
successful call with".

Fix direction: for failures, read the code from the error in every Azure DevOps call, as the label
calls do, and from any Bitbucket Cloud error that carries one. For successes, and for M1 to M4
together, count in the HTTP transport of each client: a `RoundTripper` sees every request that is
sent and the status code of its response. The operation label has to reach it, for example through
the request context, which not every client library passes along.

### V25: GitLab counts one call for several requests when its client retries

M1. The GitLab client library sends a request again after a 429 or a 5xx, up to five more times,
and waits between the attempts. The provider records once, when the library returns, with the last
answer. A 429 or a 503 followed by a success is recorded as one call with `response_code="200"`.

So GitLab's rate limiting and its server errors do not show in `scm_calls_total` until they outlast
the retries. The count is low by the number of retries, and `scm_calls_duration_seconds` includes
the waits. In a run that is not kept as a spec, every attempt was answered with 503: six requests
and 11 seconds became one call with `response_code="503"` and a duration of 11 seconds. The
reconcile worker waits for that long as well.

Specs: the three entries of "counts a request the GitLab client retries".

Fix direction: build the client with `gitlab.WithoutRetries()` and leave retrying to the reconcile's
backoff, or count in the transport (V24).

### V26: some requests are never counted

M1. No code records these.

| Provider | Request | When |
|---|---|---|
| Gitea, Forgejo | `GET /api/v1/version` | Each time a client is built: `NewClient` checks the server version. The PullRequest and CommitStatus controllers build a provider in every reconcile. `NewGiteaGitAuthenticationProvider` and its Forgejo twin build one too, which was read, not run. |
| Gitea, Forgejo | List the repository's labels (`listAllRepoLabels`), every page | Adding and removing labels |
| GitLab | List the project's labels (`ensureProjectLabels`) | Adding labels. The label creations that follow are counted. |
| Bitbucket Data Center | Read the pull request (`getPR`) | Before every update, merge and close, for its version number |
| Azure DevOps | `GET _apis/ResourceAreas`, and `OPTIONS _apis` | The client library looks up where the API lives: the first for each connection, and a connection is built in every reconcile. The second once for each organization while the process runs. |
| GitHub | `POST app/installations/<id>/access_tokens` | The installation token, about once an hour for each installation. `ghinstallation` sends it, as the App, from inside the transport. It does not use the installation's limit, so the gauges are not concerned. |

On Gitea and Forgejo a reconcile that makes one counted call sends two requests. Whoever compares
`scm_calls_total` with the SCM's own request log or rate limit finds more requests than calls. On
GitLab and Bitbucket Data Center each of these requests uses up the rate limit. A failure of one of
these requests is not counted either: in a run that is not kept as a spec, Bitbucket Data Center
answered the read before an update with 403, the update failed, and nothing was recorded.

Specs: the 12 labelled entries of "counts every request the SCM answered".

Fix direction: record the label lists and Bitbucket Data Center's read where they are called. Give
Gitea and Forgejo the server version (`SetGiteaVersion`) or keep their clients between reconciles.
The requests a library sends on its own need the transport (V24).

### V27: a call that gets no response is not counted, or is counted as a 500

M3. When the connection fails there is no status code. What is recorded depends on the provider.

| Provider | Recorded |
|---|---|
| GitHub pull request and check run calls, GitLab apart from `FindOpen`, Gitea, Forgejo | Nothing. The record is inside `if resp != nil`. |
| GitLab `FindOpen` | One call with `response_code="-1"` |
| Azure DevOps, Bitbucket Cloud, Bitbucket Data Center, GitHub's installation lookup | One call with `response_code="500"` |

An SCM that cannot be reached is invisible in the metric on four providers, and on three it looks
like the SCM answering with server errors. GitHub's installation lookup was read, not run.

Specs: the seven entries of "counts a call that gets no response, and not as a status code". The
spec "counts a GitLab pull request list that gets no response" passes: it is the one call that
already does it.

Fix direction: choose one value for "no response", record it in every provider, and name it in
`docs/monitoring/metrics.md`. GitLab's `FindOpen` uses -1.

### V28: a GitHub response without rate limit headers sets the rate limit gauges to zero

M5. `getRateLimitMetrics` always returns a value, built from `response.Rate`. For a response that
carried no `X-RateLimit-*` headers that is the zero value: a limit of 0, 0 remaining, and a reset
time in the year 1, which comes out as −9.2e9 seconds. The gauges read "limit used up" until the
next response that has the headers.

- A response from something in front of GitHub, such as a 502 from a gateway. This is the first
  spec.
- A call that go-github holds back for a secondary rate limit
  ([V29](#v29-github-counts-calls-that-were-not-sent-while-a-rate-limit-lasts)). The 403 it makes up
  carries no rate, so every attempt writes the zeros again while the limit lasts. This is the second
  spec.
- GitHub Enterprise Server with rate limiting off, which GitHub's docs give as its default. If it
  then sends no such headers, the gauges are zero all the time. This was not checked against one.

An alert on a low `scm_calls_rate_limit_remaining` fires in each of these cases.

Specs: "keeps the rate limit gauges when a GitHub response has no rate limit headers" and "keeps the
rate limit gauges while GitHub's client holds calls back for a secondary rate limit".

Fix direction: return nil from `getRateLimitMetrics` when the rate has no reset time.

### V29: GitHub counts calls that were not sent while a rate limit lasts

M4. go-github remembers the rate of the last response. When nothing remains and the reset is still
ahead, it answers the next calls itself with a 403 ("not making remote request"). It does the same
until the `Retry-After` of a secondary rate limit has passed. The pull request calls record whenever
there is a response object, so each of these is counted as a call with `response_code="403"` and a
duration near zero.

While GitHub limits an installation, the count of 403s grows with every reconcile attempt. None of
these calls draws on the limit. The count shows how often the controller tried, not how many
requests GitHub refused, and the near-zero durations pull the latency percentiles down. Check run calls are not counted in this state
([V23](#v23-github-does-not-count-a-check-run-call-that-fails)). This is the least serious entry
here: the attempts are worth seeing, but not as responses from GitHub.

Spec: "does not count a call GitHub's client did not send".

Fix direction: count in the transport (V24), which a call that is not sent never reaches, or record
these under a value of their own.

### V30: GitHub records commit status updates under an operation the docs do not list

M7. `docs/monitoring/metrics.md` says of `operation`: "For CommitStatus, this is always create."
GitHub's `updateCheckRun` records `update` when it changes an existing check run, which is every
change of a status after its first report. A query for `api="CommitStatus", operation="create"`
misses those calls. The other six providers always record `create`.

Spec: the GitHub entry of "records commit status calls under the operation the docs name".

Fix direction: change the sentence in the docs. The label says what the call did.

### V31: `webhook_calls_total` is recorded but never exposed

M8. `RecordWebhookCall` adds to `webhookCallsTotal` and observes
`webhookProcessingDurationSeconds`. `init` in `internal/metrics` registers the histogram and not the
counter, so `webhook_calls_total` is never served, and `docs/monitoring/metrics.md` does not list
it. Nothing is lost: the histogram's `_count` series has the same labels and the same numbers. This
is not an SCM call metric. It was found while reading the file.

Spec: "exposes every metric a webhook delivery is recorded in", in
`internal/metrics/registration_invariants_test.go`.

Fix direction: delete the counter, or register it and list it.

### V32: the web request gate's GitHub requests do not update the rate limit gauges

M5. A WebRequestCommitStatus with `authentication.scm` on a GitHub repository sends its requests
through the installation transport (`httpauth.ApplySCMAuth`, then `ApplyHTTPAuth` in the GitHub
provider). They lower the same installation's limit as the provider's calls. `makeHTTPRequest`
records them only in `webrequest_commit_status_http_requests_total`, so the gauges do not move.

The gauges then show more remaining than GitHub has, until the provider's next call for that
installation. A gate that polls an API every few seconds can use up the installation's limit while
the gauges show plenty left, and an alert on a low `scm_calls_rate_limit_remaining` stays quiet
until a pull request or check run call fails. The gate's author picks the URL and how often it is
polled, and can be any tenant who may create a WebRequestCommitStatus (see the design point under
[Security](#security)).

The spec sends three requests through the gate's transport. GitHub reports 3 fewer remaining, and
the gauge keeps the value from before. That `makeHTTPRequest` records nothing else was read, not
run.

Spec: "updates the rate limit gauges from a GitHub request the web request gate sends", in
`test/scmserver/metrics_invariants_test.go`.

Fix direction: update the gauges from the gate's responses when it used the SCM credential, under
the same `scm_account` as the provider's calls. Counting in the transport (V24) would cover the
gate as well.
