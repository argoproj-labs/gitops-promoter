package git

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/argoproj-labs/gitops-promoter/internal/metrics"
	"github.com/argoproj-labs/gitops-promoter/internal/utils/gitpaths"
)

// setHistoryNoteMaxAttempts bounds the fetch/add/push retry loop of a history-note batch. Writers in this
// process share one batch at a time (see noteWriter), but the remote notes ref can still move under a writer
// outside it; each retry re-fetches the ref and re-applies the batch's notes on top of the latest remote state.
const setHistoryNoteMaxAttempts = 3

// setHistoryNoteRetryBaseDelay is the base delay before each in-loop retry after a rejected notes push.
// Actual sleep is Jitter(base*attempt, 1.0): ~50–100ms before attempt 2, ~100–200ms before attempt 3
// (~150–300ms total sleep when all three push attempts are rejected).
const setHistoryNoteRetryBaseDelay = 50 * time.Millisecond

// historyNoteMaxWait bounds how long SetHistoryNote waits for the batch that carries its note to start. A
// batch is one fetch, one notes add per note and one push, so a writer normally waits for the batch in
// flight and then writes its own. It is a variable so tests can shorten it.
var historyNoteMaxWait = 30 * time.Second

// ErrHistoryNoteBusy is returned by SetHistoryNote when no batch took its note within historyNoteMaxWait,
// because the batches of other identities writing to the same repository were still running. Nothing was
// written for the note. The caller should try again later; a controller requeues.
var ErrHistoryNoteBusy = errors.New("other history note writes to the same repository are still in progress")

// historyNoteWriters holds one noteWriter per shared clone. Entries are never removed: there is one per
// repository and SCM provider, like the clone registry.
var historyNoteWriters = &noteWriters{writers: make(map[gitpaths.Key]*noteWriter)}

type noteWriters struct {
	writers map[gitpaths.Key]*noteWriter
	mu      sync.Mutex
}

func (n *noteWriters) get(key gitpaths.Key) *noteWriter {
	n.mu.Lock()
	defer n.mu.Unlock()
	w, ok := n.writers[key]
	if !ok {
		w = &noteWriter{}
		n.writers[key] = w
	}
	return w
}

// noteWriter batches the history-note writes of every identity of one shared clone. Every identity pushes the
// same remote notes ref, so concurrent pushes would reject each other. Instead, at most one batch is in flight.
// A writer that arrives meanwhile queues its note. When the batch ends, the first queued writer takes every
// note queued by then and writes them with one fetch and one push.
type noteWriter struct {
	// queue holds the notes no batch has taken yet, oldest first.
	queue []*queuedNote
	mu    sync.Mutex
	// busy is set while a batch is in flight, and from the moment the next writer is chosen until it takes
	// its batch.
	busy bool
}

// queuedNote is one SetHistoryNote call waiting for its note to be written.
type queuedNote struct {
	// result receives the outcome once the batch that took the note ends. It is buffered, so a batch never
	// waits for a writer that stopped waiting.
	result chan noteResult
	// turn is closed when this writer is chosen to write the next batch.
	turn    chan struct{}
	sha     string
	payload string
	// chosen records that turn was closed. Guarded by noteWriter.mu.
	chosen bool
}

// noteResult is the outcome of one note's batch: the notes commit that was pushed, or why the note was not
// written.
type noteResult struct {
	err      error
	notesSha string
}

// enqueue queues n. When no batch is in flight, n's writer is chosen to write the next one at once.
func (w *noteWriter) enqueue(n *queuedNote) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.queue = append(w.queue, n)
	if !w.busy {
		w.busy = true
		w.chooseLocked(n)
	}
}

// take removes and returns every queued note. The chosen writer calls it when it starts its batch.
func (w *noteWriter) take() []*queuedNote {
	w.mu.Lock()
	defer w.mu.Unlock()
	batch := w.queue
	w.queue = nil
	return batch
}

// handOff ends a batch: the first queued writer is chosen to write the next one, or the writer goes idle.
func (w *noteWriter) handOff() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.handOffLocked()
}

func (w *noteWriter) handOffLocked() {
	if len(w.queue) == 0 {
		w.busy = false
		return
	}
	w.chooseLocked(w.queue[0])
}

func (w *noteWriter) chooseLocked(n *queuedNote) {
	n.chosen = true
	close(n.turn)
}

// withdraw takes n off the queue for a writer that stops waiting. It returns false when a batch has already
// taken n, so its result is still to come. A chosen writer that withdraws hands its turn on.
func (w *noteWriter) withdraw(n *queuedNote) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	i := slices.Index(w.queue, n)
	if i < 0 {
		return false
	}
	w.queue = slices.Delete(w.queue, i, i+1)
	if n.chosen {
		w.handOffLocked()
	}
	return true
}

// SetHistoryNote attaches (or overwrites) the promotion-history note on the given commit SHA and pushes
// PromoterHistoryNotesRef to origin. The payload is JSON-encoded; GetHistoryNote is the reader.
//
// Every identity of the repository pushes the same remote notes ref, so the identities in this process write
// their notes in batches: while one batch is in flight, a writer waits, and then one of the waiting writers
// writes every waiting note with one fetch and one push. A writer therefore waits for at most the batch in
// flight and its own. If no batch takes the note within historyNoteMaxWait, SetHistoryNote gives up without
// writing it and returns an error wrapping ErrHistoryNoteBusy. A push can still be rejected because a writer
// outside the process moved the ref; it is retried on top of the new remote state.
//
// Once the note is pushed, this identity's copy of the notes ref is the pushed notes commit, so
// GetHistoryNote reads the note without another fetch. SetHistoryNote returns nil once the note is pushed,
// even if moving that ref fails; the failure is logged and the next read fetches the notes ref instead.
//
// Writes only the notes ref and its objects; never mutates the clone's index/worktree/HEAD.
func (g *EnvironmentOperations) SetHistoryNote(ctx context.Context, sha string, payload map[string][]string) error {
	gitPath := g.ClonePath()
	if gitPath == "" {
		return fmt.Errorf("no repo path found for repo %q", g.gitRepo.Name)
	}

	payloadJSON, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("failed to marshal history note payload: %w", err)
	}

	w := historyNoteWriters.get(g.cloneKey())
	n := &queuedNote{
		sha:     sha,
		payload: string(payloadJSON),
		result:  make(chan noteResult, 1),
		turn:    make(chan struct{}),
	}
	w.enqueue(n)

	timer := time.NewTimer(historyNoteMaxWait)
	defer timer.Stop()
	var res noteResult
	select {
	case <-n.turn:
		// This writer was chosen while its note was still queued, so the batch it writes carries it.
		g.writeHistoryNoteBatch(ctx, w.take(), n)
		w.handOff()
		res = <-n.result
	case res = <-n.result:
		// Another identity's batch carried the note.
	case <-timer.C:
		if w.withdraw(n) {
			return fmt.Errorf("history note for sha %q not written within %s: %w", sha, historyNoteMaxWait, ErrHistoryNoteBusy)
		}
		// A batch took the note just now; its outcome is on the way.
		select {
		case res = <-n.result:
		case <-ctx.Done():
			return fmt.Errorf("history note for sha %q: %w", sha, ctx.Err())
		}
	case <-ctx.Done():
		if w.withdraw(n) {
			return fmt.Errorf("history note for sha %q not written: %w", sha, ctx.Err())
		}
		return fmt.Errorf("history note for sha %q: %w", sha, ctx.Err())
	}
	if res.err != nil {
		return res.err
	}

	g.forgetRemoteRef(PromoterHistoryNotesRef)
	// The pushed notes commit can carry other identities' notes too, and LoadHistoryNotes may have cached the
	// previous text of any of them. Drop the whole cache so a later GetHistoryNote reads the pushed notes.
	clear(g.historyNotes)
	// The note is on the remote, so the write succeeded even if this identity's copy of the notes ref cannot be
	// moved to it. Failing here would make the caller treat a published note as unwritten. The ref stays where it
	// was, and the next read fetches the notes ref because the remote tip differs from it.
	if err := g.adoptNotesCommit(ctx, res.notesSha); err != nil {
		log.FromContext(ctx).Error(err, "History note pushed, but this identity's notes ref was not moved to it", "sha", sha)
	}
	return nil
}

// adoptNotesCommit points this identity's copy of PromoterHistoryNotesRef at notesSha, the notes commit a
// batch pushed. The commit was made in this clone on top of fetched notes, so all its objects are present. For
// the identity that wrote the batch the ref is there already.
func (g *EnvironmentOperations) adoptNotesCommit(ctx context.Context, notesSha string) error {
	if notesSha == "" {
		return nil
	}
	localRef := g.localNotesRef(PromoterHistoryNotesRef)
	// Only this identity moves its own refs, so the cached value can be trusted here.
	local, err := g.localRefShas(ctx, localRef)
	if err != nil {
		return err
	}
	if local[localRef] != notesSha {
		_, stderr, err := g.runCmd(ctx, g.ClonePath(), "update-ref", localRef, notesSha)
		g.forgetLocalRef(localRef)
		if err != nil {
			return fmt.Errorf("failed to update %q to the pushed notes commit %q: %w (stderr: %s)", localRef, notesSha, err, stderr)
		}
	}
	// Other identities see notesSha as the remote tip next, and can take it from this ref instead of fetching.
	rememberTip(g.ClonePath(), localRef, notesSha)
	return nil
}

// writeHistoryNoteBatch writes every note of batch with one fetch and one push, through this identity's copy of
// the notes ref, and sends each note its outcome. A note that git cannot add fails alone; the rest are still
// pushed. own is the note of the writer running the batch.
//
// The batch runs under that writer's ctx. When ctx ends first, the other writers' notes were not written for a
// reason that is not theirs, so they get ErrHistoryNoteBusy: their callers try again later instead of failing.
func (g *EnvironmentOperations) writeHistoryNoteBatch(ctx context.Context, batch []*queuedNote, own *queuedNote) {
	addErrs := make([]error, len(batch))
	notesSha, err := g.pushHistoryNotes(ctx, batch, addErrs)
	for i, n := range batch {
		switch {
		case addErrs[i] != nil:
			n.result <- noteResult{err: addErrs[i]}
		case err != nil && n != own && ctx.Err() != nil:
			n.result <- noteResult{err: fmt.Errorf("history note for sha %q: the batch carrying it stopped: %w: %w", n.sha, ErrHistoryNoteBusy, err)}
		case err != nil:
			n.result <- noteResult{err: err}
		default:
			n.result <- noteResult{notesSha: notesSha}
		}
	}
}

// pushHistoryNotes adds the notes of batch to this identity's copy of the notes ref, on top of the remote's,
// and pushes it. It returns the pushed notes commit. A note git cannot add gets its error in addErrs and is
// left out. A rejected push is retried on top of the new remote state.
func (g *EnvironmentOperations) pushHistoryNotes(ctx context.Context, batch []*queuedNote, addErrs []error) (string, error) {
	logger := log.FromContext(ctx)
	gitPath := g.ClonePath()
	localRef := g.localNotesRef(PromoterHistoryNotesRef)

	var lastErr error
	for attempt := 1; attempt <= setHistoryNoteMaxAttempts; attempt++ {
		// Force-fetch deliberately discards any local note state so the adds below re-apply on top of the
		// latest remote state.
		if _, err := g.fetchNotesRef(ctx, PromoterHistoryNotesRef); err != nil {
			return "", err
		}

		added := 0
		for i, n := range batch {
			if addErrs[i] != nil {
				continue
			}
			// -f overwrites an existing note, which keeps retried reconciles idempotent.
			_, stderr, err := g.runCmd(ctx, gitPath, "notes", "--ref="+localRef, "add", "-f", "-m", n.payload, n.sha)
			delete(g.historyNotes, strings.ToLower(n.sha))
			if err != nil {
				logger.Error(err, "Failed to add history note", "sha", n.sha, "stderr", stderr)
				addErrs[i] = fmt.Errorf("failed to add history note for sha %q: %w", n.sha, err)
				continue
			}
			added++
		}
		g.forgetLocalRef(localRef)
		if added == 0 {
			return "", nil
		}

		start := time.Now()
		_, stderr, err := g.runCmd(ctx, gitPath, "push", "origin", localRef+":"+PromoterHistoryNotesRef)
		metrics.RecordGitOperation(g.gitRepo, metrics.GitOperationPushNotes, metrics.GitOperationResultFromError(err), time.Since(start))
		if err == nil {
			g.forgetRemoteRef(PromoterHistoryNotesRef)
			logger.V(4).Info("Pushed history notes", "notes", added, "attempt", attempt)
			// The notes are on the remote, so a failure to read the pushed commit back must not fail the batch.
			// Without it the other identities in the batch keep their notes refs, and fetch on their next read.
			local, err := g.localRefShas(ctx, localRef)
			if err != nil {
				logger.Error(err, "History notes pushed, but the pushed notes commit could not be read", "ref", localRef)
				return "", nil
			}
			return local[localRef], nil
		}

		lastErr = fmt.Errorf("failed to push history notes: %w", err)
		if !isRetryableHistoryNotePushStderr(stderr) {
			logger.Error(err, "Failed to push history notes", "stderr", stderr)
			return "", lastErr
		}
		logger.V(4).Info("History notes push rejected, retrying", "attempt", attempt, "stderr", stderr)
		if attempt < setHistoryNoteMaxAttempts {
			delay := wait.Jitter(time.Duration(attempt)*setHistoryNoteRetryBaseDelay, 1.0)
			select {
			case <-ctx.Done():
				return "", fmt.Errorf("failed to push history notes: %w", ctx.Err())
			case <-time.After(delay):
			}
		}
	}

	return "", fmt.Errorf("failed to push history notes after %d attempts: %w", setHistoryNoteMaxAttempts, lastErr)
}

func isRetryableHistoryNotePushStderr(stderr string) bool {
	return strings.Contains(stderr, "non-fast-forward") ||
		strings.Contains(stderr, "fetch first") ||
		strings.Contains(stderr, "[rejected]") ||
		strings.Contains(stderr, "cannot lock ref") ||
		strings.Contains(stderr, "remote rejected")
}
