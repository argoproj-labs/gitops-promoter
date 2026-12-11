package git

import (
	"fmt"
	"os"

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

// Trailers exposes the parsed trailers of a commitObject to package git_test.
func (c commitObject) Trailers() map[string][]string { return c.trailers }

// RemoveClone deletes the repository's shared clone and forgets it, so a later CloneRepo clones afresh. Tests
// use it to clean up; production code never removes a clone, because other callers may be working in it.
func (g *EnvironmentOperations) RemoveClone() error {
	unlock := g.lock()
	defer unlock()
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
