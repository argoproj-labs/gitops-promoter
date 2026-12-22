//go:build unix

package git

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// gitStopGrace is how long git and its helpers have to exit after SIGTERM before they are killed. It
// is shorter than gitWaitDelay, so the kill comes before exec gives up on the output pipes.
const gitStopGrace = 5 * time.Second

// stopWholeCommandOnCancel runs the command in a process group of its own and, when its context
// ends, stops that whole group. A remote git command starts helpers such as git-remote-https, which
// hold the connection and share the command's output pipes. Stopping git alone leaves them running,
// and Wait then waits for them until the remote hangs up.
//
// The group gets SIGTERM first, because git removes its lock files on SIGTERM and cannot on SIGKILL.
// A lock left behind breaks every later command that needs it in that clone. What is still running
// after gitStopGrace is killed.
//
// The caller must call the returned function once Wait has returned. It cancels a pending kill, which
// could otherwise reach an unrelated process group that has been given the same id.
func stopWholeCommandOnCancel(cmd *exec.Cmd) func() {
	var (
		mu       sync.Mutex
		finished bool
		kill     *time.Timer
	)

	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		// The group's id is git's pid.
		group := cmd.Process.Pid
		if err := signalGroup(group, syscall.SIGTERM); err != nil {
			return err
		}
		mu.Lock()
		defer mu.Unlock()
		kill = time.AfterFunc(gitStopGrace, func() {
			mu.Lock()
			defer mu.Unlock()
			if !finished {
				_ = signalGroup(group, syscall.SIGKILL)
			}
		})
		return nil
	}

	return func() {
		mu.Lock()
		defer mu.Unlock()
		finished = true
		if kill != nil {
			kill.Stop()
		}
	}
}

// signalGroup signals every process in the group.
func signalGroup(group int, signal syscall.Signal) error {
	err := syscall.Kill(-group, signal)
	if errors.Is(err, syscall.ESRCH) {
		return os.ErrProcessDone
	}
	if err != nil {
		return fmt.Errorf("failed to send %s to git's process group: %w", signal, err)
	}
	return nil
}
