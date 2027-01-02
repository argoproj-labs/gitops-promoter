# Rolling Back an Environment

A [RestoreActiveCommit](../crd-specs.md#restoreactivecommit) puts one environment's active branch back to a version that
was promoted earlier. A [ReleaseRestoredCommit](../crd-specs.md#releaserestoredcommit) lets promotion resume afterwards.
Use them when a change is already live and you need the previous version back now, before a fix can go through the
normal promotion flow.

Both resources run once and then delete themselves. The rollback and its release are recorded in git, so the
environment stays held after the RestoreActiveCommit is gone, and a rollback written without Promoter (for example a
`git revert`) is held the same way.

## How it works

1. **Restore.** A RestoreActiveCommit writes a new commit on top of the active branch whose content is the chosen
   hydrated commit: the whole tree, or only `activePath` when the ChangeTransferPolicy sets one. It is an ordinary
   commit, not a force-push, so the branch history stays intact. The proposed branch is not touched. The restore commit
   copies the chosen version's [git trailers](../debugging/git-trailers.md) into its own commit message and its
   promotion-history note into its own note, each with `Promoter-restored-from` added. When the chosen version has no
   note, the note is built from its commit-message trailers instead. The copied pull request details, including
   `Pull-request-merge-time`, still describe that version's original promotion. The RestoreActiveCommit records the
   commit in `status.activeSha`, then deletes itself.
2. **Hold.** From the moment the RestoreActiveCommit is created until the environment's status shows the restore, no
   pull request opens and nothing is auto-merged in that environment. After that the rollback itself holds the
   environment, for as long as it is in force:
    - Nothing is auto-merged until the rollback is [released](#resuming-promotion).
    - The dry SHAs the rollback moved off of never open a pull request, and a pull request already open for one of them
      is never auto-merged, even after the release.
    - A pull request for a newer dry SHA can still open and run its checks, and you can merge it by hand.
3. **Release.** A ReleaseRestoredCommit stamps `Promoter-restore-unblocked-at` on the rollback's promotion-history
   note, then deletes itself. Auto-merge resumes for new dry SHAs.

The environment's ChangeTransferPolicy reports the rollback in `status.restore`, and its PromotionStrategy copies it
to `status.environments[].restore`:

```yaml
status:
  restore:
    restoreSha: 3f1c...       # the rollback commit on the active branch
    restoredFrom: 9ab2...     # the earlier version it put back
    blockedDryShas:           # dry SHAs that stay blocked while the rollback is in force, most recently active first
      - c0ffee...
    state: released           # restoring, restored, or released; nothing auto-merges until released
    releasedAt: "2026-12-14T18:03:00Z"
```

`status.restore` only has `state: restoring` while a RestoreActiveCommit is still being processed, and is absent when
no rollback is in force. It is rebuilt from git on every reconcile, so it can lag behind git briefly after a failed
reconcile.

> [!IMPORTANT]
> The restore commit, and the notes a release or a detected rollback writes, are pushed directly with the controller's
> git credentials; they do not go through a pull request. If the active branch is protected against direct pushes, the
> push is rejected and the RestoreActiveCommit stays `Ready=False`. Allow the controller's identity (for example the
> GitHub App or deploy key) to bypass that protection. You can also make the same git writes yourself; see
> [Restoring by hand (no activePath)](#restoring-by-hand-no-activepath) and [Lift the block](#lift-the-block).

### On a shared active branch

A rollback is in force while it is the active tip. When the ChangeTransferPolicy sets `activePath`, it is in force
while it is the latest commit that changed `activePath`, wherever that commit is in the branch's history. This matters
when several PromotionStrategies share one active branch, each with its own `activePath` (see
[Structuring your repos](../structuring-your-repos.md)):

- A restore changes only the `activePath` of the PromotionStrategy it was made for, so it restores and holds only that
  PromotionStrategy. The others keep promoting.
- Their promotions land on top of the restore commit without changing its `activePath`, so they do not end the hold.
  The hold ends when the rollback is released, or when a commit changes that `activePath` again, such as a promotion
  merged by hand.
- The same holds for any commit that leaves `activePath` alone, such as a change to a file outside it. A rollback that
  was released stays released under those commits, and a ReleaseRestoredCommit releases the rollback underneath them.
- A restore that puts back the content `activePath` already has (for example one written by hand as an empty commit)
  is in force from that commit on, even though it does not change `activePath`. It holds auto-merge, but it replaced
  no version, so it adds no dry SHA to `blockedDryShas`.
- A restore commit that changes other files but not an `activePath` is not a restore of that `activePath`, even when
  its content there matches the commit it restores. A restore written as an empty commit names no path, so it is in
  force for every `activePath` whose content matches the commit it restores.
- A release applies to the rollback commit, not to one PromotionStrategy. When a single commit rolls back several
  `activePath`s (a commit written by hand that changes more than one of them, or an empty restore that is in force
  for several), releasing it for one PromotionStrategy releases it for all of them. To release them one at a time,
  roll each back in a commit of its own, for example with a RestoreActiveCommit per PromotionStrategy.

## Rolling back

In the dashboard's promotion explorer, select an earlier version in the environment's column. The detail drawer shows a
**Restore this version** command you can copy. Or write the resource yourself:

```yaml
apiVersion: promoter.argoproj.io/v1alpha1
kind: RestoreActiveCommit
metadata:
  name: restore-production
  namespace: <namespace of the PromotionStrategy>
  # With multiple controller installs, copy the ChangeTransferPolicy's instance-id label:
  # labels:
  #   promoter.argoproj.io/instance-id: "<id>"
spec:
  promotionStrategyRef:
    name: <PromotionStrategy>
  # The environment branch to restore, matching spec.environments[].branch.
  branch: <environment branch>
  # The hydrated commit to restore: a previous commit on the environment's active branch.
  sha: <40- or 64-character hydrated SHA>
```

The spec is immutable. To restore a different version, create another RestoreActiveCommit.

The RestoreActiveCommit deletes itself once the restore is pushed and the environment's ChangeTransferPolicy has
recorded it, which normally takes a few seconds. Its `Restored` event names the restore commit. Then check
`status.restore` on the ChangeTransferPolicy, or the environment's promotion history, where the restore is marked by
`restoredFrom`. Confirm that Argo CD has synced the restore commit and that the workloads are healthy before you
release the hold. With auto-sync disabled, a sync window blocking deployment, or a failed rollout, the git restore can
succeed while the previous workload is still serving.

When the restore cannot be written, the RestoreActiveCommit stays with `Ready=False` and the reason, and keeps the
environment held. For example:

- A `sha` that is not in the active branch's history (a commit from another environment's branch, or an unmerged pull
  request) is refused.
- A commit that carries `Promoter-restored-from` is itself a restore and is refused. That trailer is written on the
  restore commit only. The commit the restore moved off of does not carry it, so that commit can be restored again.

Delete a RestoreActiveCommit that is stuck to cancel it. The restore is cancelled, and its hold lifted, only when the
controller sees the deletion before it starts a pass over the RestoreActiveCommit. A pass that is already running when
you delete it, even one that has not written anything yet, is not stopped and can still push the restore, so check the
active branch afterwards. Deleting it never releases a rollback that is already in git.

Some requests need no new commit. The RestoreActiveCommit then writes nothing and deletes itself the same way:

- The active branch already has the chosen version's content (`AlreadyRestored` event).
- The rollback in force already restores `sha` and is released (`RestoreAlreadyReleased` event). The release is kept.

> [!NOTE]
> Creating a RestoreActiveCommit or a ReleaseRestoredCommit is the authorization boundary: anyone who can create one in
> the PromotionStrategy's namespace can restore or release that environment, and the push uses the controller's git
> credentials. Grant `create` on `restoreactivecommits` and `releaserestoredcommits` accordingly.

## Resuming promotion

> [!WARNING]
> Releasing a rollback does **not** put the blocked dry SHAs back. While the rollback is in force, no pull request
> opens for them, whether promotions use merge commits, squash merges, or fast forwards. Plan to fix forward: the
> environment resumes when a newer commit lands on the proposed branch. If the rolled-back version turns out to be fine,
> [put it back](#putting-the-rolled-back-version-back) instead.

1. Fix forward: get a new dry commit hydrated onto the environment's proposed branch.
2. Release the rollback. In the dashboard, the environment's detail drawer shows a **Release** command while it is held.
   Or create a ReleaseRestoredCommit:

    ```yaml
    apiVersion: promoter.argoproj.io/v1alpha1
    kind: ReleaseRestoredCommit
    metadata:
      name: release-production
      namespace: <namespace of the PromotionStrategy>
      # With multiple controller installs, copy the ChangeTransferPolicy's instance-id label:
      # labels:
      #   promoter.argoproj.io/instance-id: "<id>"
    spec:
      promotionStrategyRef:
        name: <PromotionStrategy>
      # The environment branch to release, matching spec.environments[].branch.
      branch: <environment branch>
    ```

    The controller stamps `Promoter-restore-unblocked-at: <RFC3339>` on the promotion-history note of the rollback in
    force, emits a `RestoreReleased` event, and deletes the ReleaseRestoredCommit. Auto-merge is allowed again, and the
    new commit promotes as usual. The release time shows up as `status.restore.releasedAt` and on the restore's history
    entry as `restoreUnblockedAt`. When nothing is in force, or the rollback is already released, the
    ReleaseRestoredCommit writes nothing and deletes itself (`NothingToRelease` or `RestoreAlreadyReleased` event). If
    the git repository is unreachable, it stays with `Ready=False` and is retried.

A ReleaseRestoredCommit names only the environment. It releases the rollback in force when it first reads the branch, so
create it after the restore it is meant for. It records that rollback in `status.restoreSha`, and if another one replaces
it before the release finishes, the new one stays held (`ReleaseSuperseded` event). How the request ended is recorded in
`status.state` before the object is deleted, so one that could not be deleted does not release a later rollback either.
The release is the note write, not the resource: you can also stamp the note yourself with the script under
[Lift the block](#lift-the-block).

## Putting the rolled-back version back

If the version you rolled back from turns out to be fine, create a RestoreActiveCommit whose `sha` is the hydrated
commit the restore moved off of. For example, after going from A to B and restoring A, restore B. This is a restore
like any other: it holds the environment and blocks A until you release it.

When you rolled back over more than one version, the versions newer than the one you put back stay blocked instead.
For example, going from A to B to C, rolling back to A, and then restoring B blocks C, exactly like a rollback from C
to B.

## A RestoreActiveCommit stuck in deletion

The ChangeTransferPolicy keeps its finalizer on a RestoreActiveCommit until its own status has recorded the restore
commit in the RestoreActiveCommit's `status.activeSha`, or a commit on top of it. If someone resets or force-pushes the
active branch so that it no longer contains that commit before it is recorded, that never happens. The
RestoreActiveCommit then stays in deletion, `status.restore.state` stays `restoring`, and no pull request opens or
auto-merges in the environment.

First check that the ChangeTransferPolicy is reconciling without errors: a policy that is failing or behind has the same
symptoms, and releases the object by itself once it recovers. Then check that the active branch really no longer
contains the restore commit:

```bash
git fetch origin "+refs/heads/<environment branch>:refs/remotes/origin/<environment branch>"
git branch -r --contains <status.activeSha> --list "origin/<environment branch>"
```

If the second command prints nothing, or fails with `no such commit`, the restore is gone from the branch. Remove the
finalizers by hand to let the object go:

```bash
kubectl patch restoreactivecommit -n <namespace> <name> --type=merge -p '{"metadata":{"finalizers":null}}'
```

The environment then follows whatever is on the active branch. If you still want the restore, create a new
RestoreActiveCommit.

## Rollbacks written outside Promoter

A rollback does not have to come from a RestoreActiveCommit. When the active branch moves back to content it had
before, for example after `git revert`, a pull request merged in the SCM without Promoter, or a push, the environment
is held the same way:

- Nothing is auto-merged until you release it with a ReleaseRestoredCommit or the [Lift the block](#lift-the-block)
  script.
- The dry SHAs the rollback moved off of cannot open a pull request while it is in force.
- The ChangeTransferPolicy writes the rollback's promotion-history note, with `Promoter-restored-from` naming the
  earlier commit whose content is back (`RollbackMarked` event), so history and the dashboard show it as a restore.
  A rollback you release before the ChangeTransferPolicy has marked it is left as you stamped it: it is released, and
  history shows the release time without the commit it restored.

A rollback is recognized by content, not by who wrote it: the environment's content (the `activePath` directory, or the
whole branch when `activePath` is empty) matches a version that was on the active branch before the version it
replaced. Putting a newer version back is not a rollback: going from A to B, back to A, then to B again holds the
environment only while A is live. When an environment is rolled back twice in a row, every version rolled back over
stays blocked.

Earlier commits on the active branch that put a version back are recorded too. When the ChangeTransferPolicy finds an
earlier commit that put back content the environment had before, and nothing has marked it yet, it writes that commit's
promotion-history note with `Promoter-restored-from` the same way. That covers rollbacks and also a newer version put
back after one: in A, B, A, B both the second A and the second B are recorded. The environment's promotion history then
shows each of them as a restore, whoever wrote it. Those commits are no longer live, so they do not hold the
environment. A commit that already has a promotion-history note, or that Promoter promoted (see below), is left alone.

A recorded commit holds the environment only if it becomes the live commit again, for example when the active branch
is force-pushed back to it or another environment's active branch has it as its tip. The marker then counts like any
other restore, including on a newer version that was put back, and is released the same way.

Limitations:

- Only the last 100 commits of the active branch are compared; with an `activePath`, the last 100 commits that
  changed that path. A rollback to a version older than that is not recognized unless it was written with a
  RestoreActiveCommit or the script below.
- The content has to match exactly. A rollback that only partly undoes a change, or that edits other files in
  `activePath` at the same time, is an ordinary change.
- A pull request that Promoter merged is never treated as a rollback, even when it moves the environment to older
  content (for example after the DRY branch was reset). Those promotions went through the environment's gates.
  Promoter recognizes them from the trailers it writes on the merge commit (or its promotion-history note): they must
  name this environment's branch and the dry SHA the commit actually deploys, and must come from a different pull
  request than the one that first promoted that version. A commit whose message was copied from an earlier promotion
  (for example with `git cherry-pick` or `git commit -C`) is therefore still recognized as a rollback.
  The exception is a promotion whose promotion-history note was never written and whose commit message lost
  Promoter's trailers (for example a squash merge that rewrites the message). Nothing in git tells it apart from a
  hand-written rollback, so it is held like one. Release it with a ReleaseRestoredCommit.
- A rollback whose content matches the version waiting on the proposed branch is treated as that promotion, not as a
  rollback, and does not hold the environment.

## Restoring by hand (no activePath)

When the environment's ChangeTransferPolicy leaves `activePath` empty, the restore commit's tree is the whole tree of
the hydrated commit you are putting back. The scripts below perform that restore, and lift the block afterwards, with
git. Run them from a clone that can push the active branch and `refs/notes/promoter.history`. `jq` is required. The
target commit has to be the active tip or one of its ancestors. The script fetches that branch; a shallow clone that
does not contain the target fails at `git cat-file`.

The commit is parented on the current tip (`git commit-tree`) and pushed with `--force-with-lease`. A branch that moved
after the fetch is rejected; fetch and run the script again. The note is pushed first. If the branch push is then
rejected, that note sits on a commit that never became the tip, and the retry writes a new commit and a new note. The
proposed branch is left where it is. The author of the new commit is your `user.name` / `user.email`.

Once the restore is on the active branch, the environment is held exactly as after a RestoreActiveCommit: nothing is
auto-merged until the rollback is released, and the dry SHA in `hydrator.metadata` on the parent commit (the tip this
restore moved off of) cannot open a pull request. Release it with a ReleaseRestoredCommit or the script under
[Lift the block](#lift-the-block).

The new commit message copies the target commit's [message trailers](../debugging/git-trailers.md). The new note copies
the target's promotion-history note, with `Promoter-restored-from` set to the target SHA and any
`Promoter-restore-unblocked-at` left out, so the new restore starts held. When the target's note is missing,
empty, or not JSON, the note is built from the message trailers instead. `Promoter-restored-from` is the last line of
the commit message. In the note it is one more key in the JSON object.

> [!WARNING]
> A ChangeTransferPolicy that sets `activePath` restores only that directory onto the current active tree. This script
> replaces the whole tree, so on a branch shared by several PromotionStrategies it overwrites every other application.

### Restore

```bash
#!/bin/bash
# Whole-tree restore. The ChangeTransferPolicy's activePath must be empty.
set -euo pipefail

ACTIVE_BRANCH="environment/production"
TARGET_SHA="<40- or 64-character hydrated SHA>"

command -v jq >/dev/null || { echo "jq is required" >&2; exit 1; }
# Promoter-restored-from has to be a full SHA; an abbreviated one is not supported.
[[ "$TARGET_SHA" =~ ^([a-f0-9]{40}|[a-f0-9]{64})$ ]] || { echo "TARGET_SHA must be a full lowercase commit SHA" >&2; exit 1; }

NOTES_REF="refs/notes/promoter.history"

# Commit-message trailers as JSON. Keys are sorted; values keep their original order.
# drop_key omits one key so the restore marker can be appended last on the message.
trailer_json() {
  local sha="$1" drop_key="${2:-}"
  git log -1 --format=%B "$sha" | git interpret-trailers --only-trailers | jq -Rs --arg drop "$drop_key" '
    split("\n")
    | map(select(length > 0))
    | map(capture("^(?<k>[^:]+):[ \\t]*(?<v>.*)$"))
    | map(select(.k != $drop))
    | group_by(.k)
    | map({key: .[0].k, value: map(.v)})
    | from_entries
  '
}

# Promotion-history note when it is a non-empty JSON object; otherwise the commit trailers.
promotion_json() {
  local sha="$1" raw
  raw=$(git notes --ref="$NOTES_REF" show "$sha" 2>/dev/null || true)
  if printf '%s' "$raw" | jq -e 'type == "object" and length > 0' >/dev/null 2>&1; then
    printf '%s' "$raw"
    return
  fi
  trailer_json "$sha"
}

git fetch origin "$ACTIVE_BRANCH"
# Work from the remote's notes only: exit 2 means the remote has none, anything else means it could not be read.
probe=0
git ls-remote --exit-code origin "$NOTES_REF" >/dev/null || probe=$?
case "$probe" in
  0) git fetch origin "+${NOTES_REF}:${NOTES_REF}" ;;
  2) git update-ref -d "$NOTES_REF" ;;
  *) echo "cannot read ${NOTES_REF} from origin" >&2; exit 1 ;;
esac

ACTIVE_TIP=$(git rev-parse "origin/${ACTIVE_BRANCH}")
git cat-file -e "${TARGET_SHA}^{commit}"
if ! git merge-base --is-ancestor "$TARGET_SHA" "$ACTIVE_TIP"; then
  echo "commit ${TARGET_SHA} is not in the history of ${ACTIVE_BRANCH}" >&2
  exit 1
fi

WANT_TREE=$(git rev-parse --verify "${TARGET_SHA}^{tree}")
TIP_TREE=$(git rev-parse --verify "${ACTIVE_TIP}^{tree}")
if [[ "$WANT_TREE" == "$TIP_TREE" ]]; then
  marker=$(promotion_json "$ACTIVE_TIP" | jq -r '."Promoter-restored-from"[0] // empty')
  if [[ "$marker" == "$TARGET_SHA" ]]; then
    if git notes --ref="$NOTES_REF" show "$ACTIVE_TIP" 2>/dev/null \
      | jq -e '."Promoter-restore-unblocked-at" | length > 0' >/dev/null 2>&1; then
      echo "active tip ${ACTIVE_TIP} already restores ${TARGET_SHA} and carries Promoter-restore-unblocked-at; it cannot be restored again until the active branch moves" >&2
      exit 1
    fi
    echo "active tip ${ACTIVE_TIP} already restores ${TARGET_SHA}; nothing to write"
    exit 0
  fi
  echo "active branch already matches ${TARGET_SHA} at ${ACTIVE_TIP}; nothing to write"
  exit 0
fi

if promotion_json "$TARGET_SHA" | jq -e '."Promoter-restored-from" | length > 0' >/dev/null; then
  echo "commit ${TARGET_SHA} carries Promoter-restored-from and cannot be restored to" >&2
  exit 1
fi

short=${TARGET_SHA:0:7}
lines=$(trailer_json "$TARGET_SHA" "Promoter-restored-from" \
  | jq -r 'to_entries[] | .key as $k | .value[] | "\($k): \(.)"')
msg_file=$(mktemp "${TMPDIR:-/tmp}/promoter-restore.XXXXXX")
{
  printf 'Restore %s to %s\n\n' "$ACTIVE_BRANCH" "$short"
  if [[ -n "$lines" ]]; then
    printf '%s\n' "$lines"
  fi
  printf 'Promoter-restored-from: %s\n' "$TARGET_SHA"
} >"$msg_file"
RESTORE_SHA=$(git commit-tree "$WANT_TREE" -p "$ACTIVE_TIP" -F "$msg_file")
rm -f "$msg_file"

# A release stamp on the target's note must not carry over: this restore starts held.
note=$(promotion_json "$TARGET_SHA" | jq -c --arg sha "$TARGET_SHA" '
  del(."Promoter-restore-unblocked-at") + {"Promoter-restored-from": [$sha]} | to_entries | sort_by(.key) | from_entries
')
git notes --ref="$NOTES_REF" add -f -m "$note" "$RESTORE_SHA"
git push origin "${NOTES_REF}:${NOTES_REF}"
git push --force-with-lease="refs/heads/${ACTIVE_BRANCH}:${ACTIVE_TIP}" \
  origin "${RESTORE_SHA}:refs/heads/${ACTIVE_BRANCH}"

echo "restored ${ACTIVE_BRANCH} to ${TARGET_SHA} as ${RESTORE_SHA}"
```

The script prints the new commit SHA. Its subject is `Restore <branch> to <short sha>`, the trailer block ends with
`Promoter-restored-from: <target>`, and the note on that SHA is the copied history JSON.

```bash
git log -1 --format=%B <restore-sha>
git notes --ref=refs/notes/promoter.history show <restore-sha>
```

Running it again, while that commit is still the tip and the note has no `Promoter-restore-unblocked-at`, prints
`nothing to write`. After the note has been unblocked, another run for the same target is refused until the active
branch moves. A target that already carries `Promoter-restored-from` is refused. A commit that is not in the active
branch's history is refused.

### Lift the block

This stamps `Promoter-restore-unblocked-at` on the rollback's promotion-history note, which is the write a
ReleaseRestoredCommit makes. The commit message stays as it is. The trailer is note-only.

[Resuming promotion](#resuming-promotion) still applies: the stamp allows auto-merge again, and the blocked dry SHAs
are not proposed again while the rollback is in force.

Set `ACTIVE_PATH` to the ChangeTransferPolicy's `activePath`, or leave it empty when it has none. `RESTORE_SHA` is the
commit the environment's hold is read from. The ChangeTransferPolicy reports it as `status.restore.restoreSha`:

```bash
kubectl get changetransferpolicy <name> -n <namespace> -o jsonpath='{.status.restore.restoreSha}'
```

When `ACTIVE_PATH` is empty, `RESTORE_SHA` defaults to the active tip, which is that commit. With an `ACTIVE_PATH`
you must set it: the rollback in force is not always the latest commit that changed the path (it can be the second
parent of a merge, or a restore that changed nothing), and a stamp on any other commit releases nothing.

The commit does not need `Promoter-restored-from`: a rollback written outside Promoter is released by the stamp alone.
The script adds the stamp to the commit's existing note, or, when it has none Promoter can read, writes a note built
from the commit's trailers plus the stamp. Stamping a commit that is not a rollback has no effect on promotion.

```bash
#!/bin/bash
set -euo pipefail

ACTIVE_BRANCH="environment/production"
ACTIVE_PATH=""
RESTORE_SHA=""

command -v jq >/dev/null || { echo "jq is required" >&2; exit 1; }

NOTES_REF="refs/notes/promoter.history"

trailer_json() {
  local sha="$1"
  git log -1 --format=%B "$sha" | git interpret-trailers --only-trailers | jq -Rs '
    split("\n")
    | map(select(length > 0))
    | map(capture("^(?<k>[^:]+):[ \\t]*(?<v>.*)$"))
    | group_by(.k)
    | map({key: .[0].k, value: map(.v)})
    | from_entries
  '
}

git fetch origin "$ACTIVE_BRANCH"
# Work from the remote's notes only: exit 2 means the remote has none, anything else means it could not be read.
probe=0
git ls-remote --exit-code origin "$NOTES_REF" >/dev/null || probe=$?
case "$probe" in
  0) git fetch origin "+${NOTES_REF}:${NOTES_REF}" ;;
  2) git update-ref -d "$NOTES_REF" ;;
  *) echo "cannot read ${NOTES_REF} from origin" >&2; exit 1 ;;
esac

if [[ -z "$RESTORE_SHA" ]]; then
  if [[ -n "$ACTIVE_PATH" ]]; then
    echo "set RESTORE_SHA to the ChangeTransferPolicy's status.restore.restoreSha when ACTIVE_PATH is set" >&2
    exit 1
  fi
  RESTORE_SHA=$(git rev-parse "origin/${ACTIVE_BRANCH}")
fi
RESTORE_SHA=$(git rev-parse --verify "${RESTORE_SHA}^{commit}")

raw=$(git notes --ref="$NOTES_REF" show "$RESTORE_SHA" 2>/dev/null || true)
# Promoter reads a note only as a JSON object of string arrays and ignores any other note.
if printf '%s' "$raw" | jq -e 'type == "object" and length > 0 and all(.[]; type == "array" and all(.[]; type == "string"))' >/dev/null 2>&1; then
  note=$raw
else
  # No note Promoter can read: keep the commit's own trailers (none for a git revert) alongside the stamp.
  note=$(trailer_json "$RESTORE_SHA")
fi

if printf '%s' "$note" | jq -e '."Promoter-restore-unblocked-at" | length > 0' >/dev/null; then
  echo "${RESTORE_SHA} already carries Promoter-restore-unblocked-at"
  exit 0
fi

now=$(date -u +"%Y-%m-%dT%H:%M:%SZ")
updated=$(printf '%s' "$note" | jq -c --arg t "$now" '
  . + {"Promoter-restore-unblocked-at": [$t]} | to_entries | sort_by(.key) | from_entries
')
git notes --ref="$NOTES_REF" add -f -m "$updated" "$RESTORE_SHA"
git push origin "${NOTES_REF}:${NOTES_REF}"
echo "stamped Promoter-restore-unblocked-at ${now} on ${RESTORE_SHA}"
```
