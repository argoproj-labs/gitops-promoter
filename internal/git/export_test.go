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
