//go:build unix

package git

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
)

// stopWholeCommandOnCancel runs the command in a process group of its own and, when its context
// ends, kills that whole group. A remote git command starts helpers such as git-remote-https, which
// hold the connection and share the command's output pipes. Killing git alone leaves them running,
// and Wait then waits for them until the remote hangs up.
func stopWholeCommandOnCancel(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		// A negative pid signals every process in the group. The group's id is git's pid.
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		if err != nil {
			return fmt.Errorf("failed to kill git's process group: %w", err)
		}
		return nil
	}
}
