package git_test

import (
	"context"
	"errors"
	"io"
	"net"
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
		// The default limit is a minute. Each spec that relies on it sets a shorter one.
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
