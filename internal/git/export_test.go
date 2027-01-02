package git

import "context"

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
	RollbackFromHistory  = rollbackFromHistory
)

// DetectRollback exposes detectRollback to package git_test.
func (g *EnvironmentOperations) DetectRollback(ctx context.Context, tip, activePath string) (rollback, bool, error) {
	return g.detectRollback(ctx, tip, activePath)
}

// Trailers exposes the parsed trailers of a commitObject to package git_test.
func (c commitObject) Trailers() map[string][]string { return c.trailers }

// RestoresInWindow exposes restoresInWindow to package git_test as (commit, restoredFrom) pairs.
func RestoresInWindow(commits, contents []string) ([][2]string, error) {
	found, err := restoresInWindow(commits, contents)
	if err != nil {
		return nil, err
	}
	pairs := make([][2]string, len(found))
	for i, f := range found {
		pairs[i] = [2]string{f.commit, f.restoredFrom}
	}
	return pairs, nil
}

// RollbackWalk exposes rollbackWalk to package git_test.
func (g *EnvironmentOperations) RollbackWalk(ctx context.Context, tip, activePath string) ([]string, []string, error) {
	return g.rollbackWalk(ctx, tip, activePath)
}
