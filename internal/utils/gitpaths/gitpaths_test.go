package gitpaths_test

import (
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/argoproj-labs/gitops-promoter/internal/utils/gitpaths"
)

// uniqueKey returns a key no other spec uses, because the registry is process-wide.
func uniqueKey(name string) gitpaths.Key {
	return gitpaths.Key{
		RepoURL:           "https://example.com/" + name + "/" + strconv.FormatInt(GinkgoRandomSeed(), 10) + ".git",
		ProviderKind:      "ScmProvider",
		ProviderNamespace: "default",
		ProviderName:      "provider",
	}
}

var _ = Describe("GetOrCreate", func() {
	It("runs create once for concurrent callers of one key and gives them all its path", func() {
		key := uniqueKey("concurrent")
		DeferCleanup(gitpaths.Delete, key)

		var calls, entered, returned atomic.Int32
		release := make(chan struct{})
		const callers = 16
		paths := make([]string, callers)
		var wg sync.WaitGroup
		for i := range callers {
			wg.Add(1)
			go func() {
				defer GinkgoRecover()
				defer wg.Done()
				entered.Add(1)
				p, err := gitpaths.GetOrCreate(key, func() (string, error) {
					calls.Add(1)
					<-release
					return "/repo/concurrent", nil
				})
				returned.Add(1)
				Expect(err).NotTo(HaveOccurred())
				paths[i] = p
			}()
		}
		// Every caller is inside GetOrCreate while create runs, and none returns until create does: the others
		// wait for it rather than running their own or returning early.
		Eventually(calls.Load).Should(Equal(int32(1)))
		Eventually(entered.Load).Should(Equal(int32(callers)))
		Consistently(returned.Load, 100*time.Millisecond).Should(BeZero())
		close(release)
		wg.Wait()

		Expect(calls.Load()).To(Equal(int32(1)))
		for _, p := range paths {
			Expect(p).To(Equal("/repo/concurrent"))
		}
		Expect(gitpaths.Get(key)).To(Equal("/repo/concurrent"))
	})

	It("records nothing when create fails, and tries again on the next call", func() {
		key := uniqueKey("retry")
		DeferCleanup(gitpaths.Delete, key)

		_, err := gitpaths.GetOrCreate(key, func() (string, error) { return "", errors.New("boom") })
		Expect(err).To(MatchError("boom"))
		Expect(gitpaths.Get(key)).To(BeEmpty())
		Expect(gitpaths.GetValues()).NotTo(ContainElement(""))

		p, err := gitpaths.GetOrCreate(key, func() (string, error) { return "/repo/retry", nil })
		Expect(err).NotTo(HaveOccurred())
		Expect(p).To(Equal("/repo/retry"))
	})

	It("keeps keys that differ only in the provider apart", func() {
		a := uniqueKey("provider")
		b := a
		b.ProviderNamespace = "other"
		c := a
		c.ProviderKind, c.ProviderNamespace = "ClusterScmProvider", ""
		for _, k := range []gitpaths.Key{a, b, c} {
			DeferCleanup(gitpaths.Delete, k)
		}

		pa, err := gitpaths.GetOrCreate(a, func() (string, error) { return "/repo/a", nil })
		Expect(err).NotTo(HaveOccurred())
		pb, err := gitpaths.GetOrCreate(b, func() (string, error) { return "/repo/b", nil })
		Expect(err).NotTo(HaveOccurred())
		pc, err := gitpaths.GetOrCreate(c, func() (string, error) { return "/repo/c", nil })
		Expect(err).NotTo(HaveOccurred())
		Expect([]string{pa, pb, pc}).To(Equal([]string{"/repo/a", "/repo/b", "/repo/c"}))
		Expect(gitpaths.GetValues()).To(ContainElements("/repo/a", "/repo/b", "/repo/c"))
	})

	It("forgets a key on Delete", func() {
		key := uniqueKey("delete")
		_, err := gitpaths.GetOrCreate(key, func() (string, error) { return "/repo/delete", nil })
		Expect(err).NotTo(HaveOccurred())
		gitpaths.Delete(key)
		Expect(gitpaths.Get(key)).To(BeEmpty())
		Expect(gitpaths.GetValues()).NotTo(ContainElement("/repo/delete"))
	})
})
