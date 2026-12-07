package git

import (
	"context"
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

	ErrHistoryNoteWriterBusy = errHistoryNoteWriterBusy
)

// LockHistoryNotes takes the history-note lock of g's clone, as SetHistoryNote does, waiting at most
// wait, and returns the function that releases it.
func (g *EnvironmentOperations) LockHistoryNotes(ctx context.Context, wait time.Duration) (func(), error) {
	return historyNoteLocks.lock(ctx, g.cloneKey(), wait)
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
	if err := os.RemoveAll(path); err != nil {
		return fmt.Errorf("failed to remove clone %q: %w", path, err)
	}
	return nil
}

// Trailers exposes the parsed trailers of a commitObject to package git_test.
func (c commitObject) Trailers() map[string][]string { return c.trailers }
