//go:build !unix

package git

import "os/exec"

// stopWholeCommandOnCancel keeps exec's default on platforms without process groups: git itself is
// killed when the context ends, and gitWaitDelay closes the output pipes its helpers still hold.
func stopWholeCommandOnCancel(*exec.Cmd) func() { return func() {} }
