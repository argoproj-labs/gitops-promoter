package git

import (
	"fmt"
	"os"
	"time"

	"github.com/argoproj-labs/gitops-promoter/internal/utils/gitpaths"
)

// Test-only aliases for unexported helpers. Visible to package git_test in this directory,
// not to other packages that import git.
var (
	GitChildEnv          = gitChildEnv
	GitHTTPHeaderEnv     = gitHTTPHeaderEnv
	GitBin               = gitBin
	ParseCommitLogOutput = parseCommitLogOutput
	ParseCatFileBatch    = parseCatFileBatch
	ParseNotesLogOutput  = parseNotesLogOutput
	FullObjectID         = fullObjectID
	RunCmdWithEnv        = runCmdWithEnv
	RemoveStaleLock      = removeStaleLock
	ObjectDirVanished    = objectDirVanished
)

// HoldHistoryNoteWriter makes g's clone look as if a history-note batch were in flight, so SetHistoryNote
// calls on that clone queue behind it. The returned function ends the pretend batch and chooses the first
// queued writer to write the next one. It returns false when a batch is really in flight.
func (g *EnvironmentOperations) HoldHistoryNoteWriter() (func(), bool) {
	w := historyNoteWriters.get(g.cloneKey())
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.busy {
		return nil, false
	}
	w.busy = true
	return w.handOff, true
}

// QueuedHistoryNotes returns the number of notes waiting for a batch on g's clone.
func (g *EnvironmentOperations) QueuedHistoryNotes() int {
	w := historyNoteWriters.get(g.cloneKey())
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.queue)
}

// SetHistoryNoteMaxWait changes how long SetHistoryNote waits for its batch, and returns the function that
// restores the previous value.
func SetHistoryNoteMaxWait(d time.Duration) func() {
	previous := historyNoteMaxWait
	historyNoteMaxWait = d
	return func() { historyNoteMaxWait = previous }
}

// LocalNotesRef exposes localNotesRef to package git_test.
func (g *EnvironmentOperations) LocalNotesRef(notesRef string) string {
	return g.localNotesRef(notesRef)
}

// RemoveClone deletes the repository's shared clone and forgets it, so a later CloneRepo starts
// afresh. Every identity of the repository loses its refs. Tests use it to clean up.
func (g *EnvironmentOperations) RemoveClone() error {
	path := g.ClonePath()
	if path == "" {
		return nil
	}
	gitpaths.Delete(g.cloneKey())
	forgetCloneTips(path)
	if err := os.RemoveAll(path); err != nil {
		return fmt.Errorf("failed to remove clone %q: %w", path, err)
	}
	return nil
}

// Trailers exposes the parsed trailers of a commitObject to package git_test.
func (c commitObject) Trailers() map[string][]string { return c.trailers }
