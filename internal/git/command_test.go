package git_test

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/git"
)

// httpGitProvider points git at a URL instead of a local directory.
type httpGitProvider struct{ url string }

func (p *httpGitProvider) GetGitHttpsRepoUrl(v1alpha1.GitRepository) string { return p.url }
func (p *httpGitProvider) GetUser(context.Context) (string, error)          { return "user", nil }
func (p *httpGitProvider) GetToken(context.Context) (string, error)         { return "token", nil }

// silentRemote accepts connections and never answers, as a remote that has stopped responding does.
type silentRemote struct {
	listener net.Listener
	// hungUp receives once for each connection the client closed.
	hungUp chan struct{}

	mu          sync.Mutex
	connections []net.Conn
}

func newSilentRemote() *silentRemote {
	GinkgoHelper()
	var listenConfig net.ListenConfig
	listener, err := listenConfig.Listen(context.Background(), "tcp", "127.0.0.1:0")
	Expect(err).NotTo(HaveOccurred())
	remote := &silentRemote{listener: listener, hungUp: make(chan struct{}, 16)}
	go func() {
		for {
			connection, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			remote.mu.Lock()
			remote.connections = append(remote.connections, connection)
			remote.mu.Unlock()
			go func() {
				// The request arrives and is ignored. Read returns once the client closes.
				_, _ = io.Copy(io.Discard, connection)
				remote.hungUp <- struct{}{}
			}()
		}
	}()
	return remote
}

func (r *silentRemote) url() string {
	return "http://" + r.listener.Addr().String() + "/owner/repo.git"
}

// close hangs up, which lets a git command that is still waiting return.
func (r *silentRemote) close() {
	_ = r.listener.Close()
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, connection := range r.connections {
		_ = connection.Close()
	}
}

var _ = Describe("A git command against a remote that does not answer", func() {
	var remote *silentRemote

	// lsRemote runs LsRemote in the background and returns a channel that receives its error.
	lsRemote := func(ctx context.Context) chan error {
		returned := make(chan error, 1)
		go func() {
			_, err := git.LsRemote(ctx, &httpGitProvider{url: remote.url()}, newTestGitRepository(), "environment/development")
			returned <- err
		}()
		DeferCleanup(func() {
			remote.close()
			Eventually(returned, time.Minute).Should(Receive())
		})
		return returned
	}

	BeforeEach(func() {
		remote = newSilentRemote()
		// The default limit is five minutes. Each spec that relies on it sets a shorter one.
		GinkgoT().Setenv("GIT_HTTP_LOW_SPEED_LIMIT", "")
		GinkgoT().Setenv("GIT_HTTP_LOW_SPEED_TIME", "")
	})

	It("returns when its context ends", func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		returned := lsRemote(ctx)

		var err error
		Eventually(returned, 10*time.Second).Should(Receive(&err), "git ls-remote was still running 8 seconds after its context ended")
		Expect(err).To(HaveOccurred())
		returned <- err // for the cleanup
	})

	It("closes its connection to the remote when its context ends", func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		returned := lsRemote(ctx)

		var err error
		Eventually(returned, 10*time.Second).Should(Receive(&err))
		returned <- err
		// git's HTTP helper holds the connection. It must not outlive the command.
		Eventually(remote.hungUp, 5*time.Second).Should(Receive(), "the connection to the remote was still open after git returned")
	})

	It("gives up on the remote when its context has no deadline", func() {
		GinkgoT().Setenv("GIT_HTTP_LOW_SPEED_TIME", "2")
		returned := lsRemote(context.Background())

		var err error
		Eventually(returned, 15*time.Second).Should(Receive(&err), "git ls-remote was still waiting for a remote that stopped answering")
		Expect(err).To(MatchError(ContainSubstring("Operation too slow")))
		returned <- err
		Expect(errors.Is(err, context.DeadlineExceeded)).To(BeFalse())
	})
})

var _ = Describe("A git command whose context ends while it holds a ref lock", func() {
	var (
		remoteDir     string
		defaultBranch string
		remoteSha     string
		g             *git.EnvironmentOperations
		// stall, when it exists, makes the next ref transaction in the clone wait with its locks held.
		stall string
		// hookPid receives the pid of the hook process that is holding the transaction open.
		hookPid string
	)

	BeforeEach(func() {
		if runtime.GOOS == "windows" {
			Skip("uses a shell hook and process groups")
		}
		remoteDir = GinkgoT().TempDir()
		mustGit(remoteDir, "init", "--bare")
		workDir := GinkgoT().TempDir()
		mustGit(workDir, "clone", remoteDir, ".")
		mustGit(workDir, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "first")
		defaultBranch = strings.TrimSpace(mustGit(workDir, "rev-parse", "--abbrev-ref", "HEAD"))
		remoteSha = strings.TrimSpace(mustGit(workDir, "rev-parse", "HEAD"))
		mustGit(workDir, "push", "origin", defaultBranch)

		g = git.NewEnvironmentOperations(newTestGitRepository(), &fakeGitProvider{tempDirPath: remoteDir}, "default/locks")
		Expect(g.CloneRepo(GinkgoT().Context())).To(Succeed())
		DeferCleanup(func() { Expect(g.RemoveClone()).To(Succeed()) })

		hookDir := GinkgoT().TempDir()
		stall = filepath.Join(hookDir, "stall")
		hookPid = filepath.Join(hookDir, "hook.pid")
	})

	// installHook makes the clone's next ref transaction wait, with its ref locks held, until it is
	// stopped. git runs reference-transaction with "prepared" once every ref in the transaction is
	// locked. With ignoreTerm, the hook ignores SIGTERM, as a hung helper might.
	installHook := func(ignoreTerm bool) {
		trap := ""
		if ignoreTerm {
			trap = "trap '' TERM\n"
		}
		script := "#!/bin/sh\n" +
			"cat >/dev/null\n" +
			"[ \"$1\" = prepared ] && [ -e '" + stall + "' ] || exit 0\n" +
			"rm -f '" + stall + "'\n" +
			trap +
			"echo $$ > '" + hookPid + "'\n" +
			"exec sleep 120\n"
		hooks := filepath.Join(g.ClonePath(), "hooks")
		Expect(os.MkdirAll(hooks, 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(hooks, "reference-transaction"), []byte(script), 0o755)).To(Succeed())
		Expect(os.WriteFile(stall, nil, 0o644)).To(Succeed())
	}

	// fetchUntilLocked starts FetchBranch, waits until it holds its ref locks, and returns a channel
	// that receives FetchBranch's error and a function that ends its context.
	fetchUntilLocked := func() (chan error, context.CancelFunc) {
		ctx, cancel := context.WithCancel(GinkgoT().Context())
		returned := make(chan error, 1)
		go func() { returned <- g.FetchBranch(ctx, defaultBranch) }()
		Eventually(hookPid, 10*time.Second).Should(BeAnExistingFile(), "the fetch never reached its ref transaction")
		Expect(lockFiles(g.ClonePath())).NotTo(BeEmpty(), "the fetch does not hold a ref lock")
		return returned, cancel
	}

	It("lets git remove its ref locks, so the next fetch succeeds", func() {
		installHook(false)
		returned, cancel := fetchUntilLocked()
		cancel()
		Eventually(returned, 15*time.Second).Should(Receive(HaveOccurred()))

		// git removes its lock files when it gets a signal it can handle. SIGKILL is not one.
		locks := lockFiles(g.ClonePath())
		Expect(g.FetchBranch(GinkgoT().Context(), defaultBranch)).To(Succeed(),
			"the clone is unusable after a cancelled fetch; lock files left behind: %v", locks)
		Expect(locks).To(BeEmpty(), "the cancelled fetch left lock files in the clone")
		Expect(strings.TrimSpace(mustGit(g.ClonePath(), "rev-parse", "refs/remotes/origin/"+defaultBranch))).To(Equal(remoteSha))
	})

	It("still stops a helper that ignores SIGTERM", func() {
		installHook(true)
		returned, cancel := fetchUntilLocked()
		cancel()
		Eventually(returned, 30*time.Second).Should(Receive(HaveOccurred()))

		content, err := os.ReadFile(hookPid)
		Expect(err).NotTo(HaveOccurred())
		pid, err := strconv.Atoi(strings.TrimSpace(string(content)))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() bool { return processExists(pid) }, 30*time.Second).Should(BeFalse(),
			"the hook was still running after the command returned")
	})
})

// lockFiles lists the git lock files in a clone.
func lockFiles(dir string) []string {
	GinkgoHelper()
	var locks []string
	Expect(filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if strings.HasSuffix(entry.Name(), ".lock") {
			locks = append(locks, strings.TrimPrefix(path, dir+string(filepath.Separator)))
		}
		return nil
	})).To(Succeed())
	return locks
}

// processExists reports whether a process with this pid is still running (and not a zombie). It asks
// ps, because macOS and the BSDs have no /proc.
func processExists(pid int) bool {
	GinkgoHelper()
	output, err := exec.CommandContext(context.Background(), "ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && len(exitErr.Stderr) == 0 {
		return false // ps found no such process
	}
	Expect(err).NotTo(HaveOccurred(), "could not ask ps about the process")
	// Z is a zombie, X is dead.
	state := strings.TrimSpace(string(output))
	return state != "" && !strings.HasPrefix(state, "Z") && !strings.HasPrefix(state, "X")
}
