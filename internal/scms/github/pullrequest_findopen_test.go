package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

// listedPull is a pull request as the stub endpoints return it.
type listedPull struct {
	headRepo   string // full name of the head repository; empty renders a deleted fork (null repo)
	headRef    string
	number     int
	headRepoID int64  // 0 omits the ID
	state      string // defaults to open
}

// stubRepo is the repository the stub serves (the base of every pull request).
type stubRepo struct {
	fullName string // as reported in payloads, which differs from the configured name after a rename
	id       int64  // 0 omits the ID
}

var _ = Describe("FindOpen", func() {
	const (
		source = "environment/development-next"
		target = "environment/development"
	)

	// stub serves acme/widgets: the unfiltered pull list from pages, the list for requests carrying a head filter from
	// filtered, and single pull requests from byNumber.
	type stub struct {
		repo     stubRepo
		pages    [][]listedPull
		filtered []listedPull
		byNumber map[int]listedPull
	}

	pullJSON := func(s stub, p listedPull) map[string]any {
		var headRepo any
		if p.headRepo != "" {
			r := map[string]any{"full_name": p.headRepo}
			if p.headRepoID != 0 {
				r["id"] = p.headRepoID
			}
			headRepo = r
		}
		baseRepo := map[string]any{"full_name": s.repo.fullName}
		if s.repo.id != 0 {
			baseRepo["id"] = s.repo.id
		}
		state := p.state
		if state == "" {
			state = "open"
		}
		return map[string]any{
			"number":     p.number,
			"state":      state,
			"created_at": "2026-11-02T00:00:00Z",
			"head":       map[string]any{"ref": p.headRef, "repo": headRepo},
			"base":       map[string]any{"ref": target, "repo": baseRepo},
		}
	}

	// findOpenServer serves s and records each list request's query.
	findOpenServer := func(s stub) (*httptest.Server, func() []url.Values) {
		var (
			mu      sync.Mutex
			queries []url.Values
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer GinkgoRecover()
			w.Header().Set("Content-Type", "application/json")

			const listPath = "/api/v3/repos/acme/widgets/pulls"
			if number, ok := strings.CutPrefix(r.URL.Path, listPath+"/"); ok {
				n, err := strconv.Atoi(number)
				Expect(err).NotTo(HaveOccurred())
				p, found := s.byNumber[n]
				if !found {
					w.WriteHeader(http.StatusNotFound)
					_, err := w.Write([]byte(`{"message":"Not Found"}`))
					Expect(err).NotTo(HaveOccurred())
					return
				}
				Expect(json.NewEncoder(w).Encode(pullJSON(s, p))).To(Succeed())
				return
			}

			Expect(r.URL.Path).To(Equal(listPath))
			mu.Lock()
			queries = append(queries, r.URL.Query())
			mu.Unlock()

			pages := s.pages
			if r.URL.Query().Has("head") {
				pages = [][]listedPull{s.filtered}
			}
			page := 1
			if p := r.URL.Query().Get("page"); p != "" {
				var err error
				page, err = strconv.Atoi(p)
				Expect(err).NotTo(HaveOccurred())
			}
			if page < len(pages) {
				next := *r.URL
				q := next.Query()
				q.Set("page", strconv.Itoa(page+1))
				next.RawQuery = q.Encode()
				w.Header().Set("Link", fmt.Sprintf(`<http://%s%s>; rel="next"`, r.Host, next.RequestURI()))
			}
			out := make([]map[string]any, 0)
			if page-1 < len(pages) {
				for _, p := range pages[page-1] {
					out = append(out, pullJSON(s, p))
				}
			}
			Expect(json.NewEncoder(w).Encode(out)).To(Succeed())
		}))
		DeferCleanup(srv.Close)
		return srv, func() []url.Values {
			mu.Lock()
			defer mu.Unlock()
			return queries
		}
	}

	findOpenByID := func(serverURL, statusID string) (string, bool) {
		GinkgoHelper()
		gitRepo := labelListGitRepo("find-open-gr", "find-open-scm")
		pr := newLabelListPullRequest(serverURL)
		pr.k8sClient = fake.NewClientBuilder().WithScheme(utils.GetScheme()).WithObjects(gitRepo).Build()
		res, err := pr.FindOpen(context.Background(), v1alpha1.PullRequest{
			Namespace: "default",
			Spec: v1alpha1.PullRequestSpec{
				RepositoryReference: v1alpha1.ObjectReference{Name: gitRepo.Name},
				SourceBranch:        source,
				TargetBranch:        target,
			},
			Status: v1alpha1.PullRequestStatus{ID: statusID},
		})
		Expect(err).NotTo(HaveOccurred())
		return res.ID, res.Found
	}

	findOpen := func(serverURL string) (string, bool) {
		GinkgoHelper()
		return findOpenByID(serverURL, "")
	}

	withHead := func(qs []url.Values) (with, without []url.Values) {
		for _, q := range qs {
			if q.Has("head") {
				with = append(with, q)
			} else {
				without = append(without, q)
			}
		}
		return with, without
	}

	It("uses the owner:branch head filter alone when it finds the pull request", func() {
		srv, queries := findOpenServer(stub{
			repo:     stubRepo{fullName: "acme/widgets"},
			filtered: []listedPull{{number: 5, headRepo: "acme/widgets", headRef: source}},
		})

		id, found := findOpen(srv.URL)
		Expect(found).To(BeTrue())
		Expect(id).To(Equal("5"))

		Expect(queries()).To(HaveLen(1), "one narrow call, not a scan of every open pull request")
		Expect(queries()[0].Get("head")).To(Equal("acme:" + source))
		Expect(queries()[0].Get("base")).To(Equal(target))
		Expect(queries()[0].Get("state")).To(Equal("open"))
	})

	It("scans every open pull request when the head filter resolves to another repository in the fork network", func() {
		srv, queries := findOpenServer(stub{
			repo: stubRepo{fullName: "acme/widgets"},
			// GitHub resolves acme:branch to the parent's pull request: non-empty, but not ours.
			filtered: []listedPull{{number: 3, headRepo: "acme/widgets-parent", headRef: source}},
			pages: [][]listedPull{
				{
					{number: 7, headRepo: "someone/widgets", headRef: source}, // same branch name on another fork
					{number: 8, headRepo: "acme/widgets", headRef: "environment/staging-next"},
					{number: 6, headRef: source}, // head fork deleted
				},
				{
					{number: 9, headRepo: "ACME/Widgets", headRef: source},
				},
			},
		})

		id, found := findOpen(srv.URL)
		Expect(found).To(BeTrue())
		Expect(id).To(Equal("9"))

		filtered, scan := withHead(queries())
		Expect(filtered).To(HaveLen(1))
		Expect(scan).To(HaveLen(2), "the scan follows pagination")
		for _, q := range scan {
			Expect(q.Get("base")).To(Equal(target))
			Expect(q.Get("state")).To(Equal("open"))
		}
	})

	It("reports not found when only other repositories have an open pull request from the branch", func() {
		srv, _ := findOpenServer(stub{
			repo: stubRepo{fullName: "acme/widgets"},
			pages: [][]listedPull{{
				{number: 7, headRepo: "someone/widgets", headRef: source},
				{number: 8, headRepo: "acme/widgets-fork", headRef: source},
			}},
		})

		_, found := findOpen(srv.URL)
		Expect(found).To(BeFalse())
	})

	It("matches the head by repository ID after the repository was renamed", func() {
		// The configured name is acme/widgets, but GitHub redirects and reports the new name in the payload.
		srv, _ := findOpenServer(stub{
			repo: stubRepo{fullName: "acme/widgets-renamed", id: 42},
			pages: [][]listedPull{{
				{number: 7, headRepo: "someone/widgets", headRepoID: 99, headRef: source},
				{number: 8, headRepo: "acme/widgets-renamed", headRepoID: 42, headRef: source},
			}},
		})

		id, found := findOpen(srv.URL)
		Expect(found).To(BeTrue())
		Expect(id).To(Equal("8"))
	})

	It("does not match a same-named fork whose name equals the configured repository when the IDs differ", func() {
		srv, _ := findOpenServer(stub{
			repo: stubRepo{fullName: "acme/widgets", id: 42},
			pages: [][]listedPull{{
				{number: 7, headRepo: "acme/widgets", headRepoID: 99, headRef: source},
			}},
		})

		_, found := findOpen(srv.URL)
		Expect(found).To(BeFalse())
	})

	Context("when the scan misses a pull request that moved across a page boundary", func() {
		repo := stubRepo{fullName: "acme/widgets", id: 42}

		It("finds the open pull request by ID", func() {
			ours := listedPull{number: 12, headRepo: "acme/widgets", headRepoID: 42, headRef: source}
			srv, _ := findOpenServer(stub{
				repo:     repo,
				pages:    [][]listedPull{{{number: 20, headRepo: "someone/widgets", headRef: source}}},
				byNumber: map[int]listedPull{12: ours},
			})

			id, found := findOpenByID(srv.URL, "12")
			Expect(found).To(BeTrue())
			Expect(id).To(Equal("12"))
		})

		It("reports not found when the pull request with that ID is closed", func() {
			closed := listedPull{number: 12, headRepo: "acme/widgets", headRepoID: 42, headRef: source, state: "closed"}
			srv, _ := findOpenServer(stub{repo: repo, byNumber: map[int]listedPull{12: closed}})

			_, found := findOpenByID(srv.URL, "12")
			Expect(found).To(BeFalse())
		})

		It("reports not found when the pull request with that ID is gone", func() {
			srv, _ := findOpenServer(stub{repo: repo})

			_, found := findOpenByID(srv.URL, "12")
			Expect(found).To(BeFalse())
		})

		It("does not adopt a pull request with that ID from another repository", func() {
			other := listedPull{number: 12, headRepo: "someone/widgets", headRepoID: 99, headRef: source}
			srv, _ := findOpenServer(stub{repo: repo, byNumber: map[int]listedPull{12: other}})

			_, found := findOpenByID(srv.URL, "12")
			Expect(found).To(BeFalse())
		})
	})
})
