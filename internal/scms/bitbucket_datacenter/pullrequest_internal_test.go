package bitbucket_datacenter

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sClient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
)

var _ = Describe("PullRequest version handling", func() {
	var (
		server    *httptest.Server
		requests  map[string]map[string]any
		prJSON    string
		listURL   string
		listPages map[string]string
		provider  *PullRequest
		prObj     v1alpha1.PullRequest
	)

	BeforeEach(func() {
		requests = map[string]map[string]any{}
		prJSON = `{"id":1,"version":0,"fromRef":{"displayId":"env-next"},"toRef":{"displayId":"env"}}`
		listPages = map[string]string{"": `{"values":[],"isLastPage":true}`}
		server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/activities") {
				if r.URL.Query().Get("start") == "0" {
					_, _ = io.WriteString(w, `{"values":[{"action":"APPROVED"}],"isLastPage":false,"nextPageStart":1}`)
					return
				}
				_, _ = io.WriteString(w, `{"values":[{"action":"MERGED","commit":{"id":"faff7dec56951c180943ac6861860e51a98eb313"}},{"action":"OPENED"}],"isLastPage":true}`)
				return
			}
			if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pull-requests") {
				listURL = r.URL.RequestURI()
				_, _ = io.WriteString(w, listPages[r.URL.Query().Get("start")])
				return
			}
			if r.Method == http.MethodGet {
				_, _ = io.WriteString(w, prJSON)
				return
			}
			var body map[string]any
			Expect(json.NewDecoder(r.Body).Decode(&body)).To(Succeed())
			requests[r.Method] = body
			if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/pull-requests") {
				w.WriteHeader(http.StatusCreated)
			}
			_, _ = io.WriteString(w, `{"id":1,"version":1}`)
		}))
		DeferCleanup(server.Close)

		scheme := runtime.NewScheme()
		Expect(v1alpha1.AddToScheme(scheme)).To(Succeed())
		gitRepo := &v1alpha1.GitRepository{
			ObjectMeta: metav1.ObjectMeta{Name: "repo", Namespace: "default"},
			Spec: v1alpha1.GitRepositorySpec{
				BitbucketDataCenter: &v1alpha1.BitbucketDataCenterRepo{Project: "PROJ", Name: "repo"},
			},
		}
		provider = &PullRequest{
			client:    &Client{httpClient: server.Client(), baseURL: server.URL, authHeader: "Bearer token"},
			k8sClient: fake.NewClientBuilder().WithScheme(scheme).WithObjects(gitRepo).Build(),
		}
		prObj = v1alpha1.PullRequest{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
			Spec: v1alpha1.PullRequestSpec{
				RepositoryReference: v1alpha1.ObjectReference{Name: "repo"},
				Commit:              v1alpha1.CommitConfiguration{Message: "Promote\n\nPull-request-id: 1"},
			},
			Status: v1alpha1.PullRequestStatus{ID: "1"},
		}
	})

	It("omits the version when creating a pull request", func() {
		_, err := provider.Create(context.Background(), "title", "env-next", "env", "description", prObj)
		Expect(err).NotTo(HaveOccurred())
		Expect(requests[http.MethodPost]).NotTo(HaveKey("version"))
	})

	It("sends version 0 when updating a freshly created pull request", func() {
		Expect(provider.Update(context.Background(), "title", "description", prObj)).To(Succeed())
		Expect(requests[http.MethodPut]).To(HaveKeyWithValue("version", BeNumerically("==", 0)))
	})

	It("merges with a merge commit and the promoter's commit message", func() {
		prJSON = `{"id":1,"version":0,"fromRef":{"displayId":"env-next","latestCommit":"1111111111111111111111111111111111111111"},"toRef":{"displayId":"env"}}`
		prObj.Spec.MergeSha = "1111111111111111111111111111111111111111"
		_, err := provider.Merge(context.Background(), prObj)
		Expect(err).NotTo(HaveOccurred())
		Expect(requests[http.MethodPost]).To(HaveKeyWithValue("strategyId", "no-ff"))
		Expect(requests[http.MethodPost]).To(HaveKeyWithValue("message", "Promote\n\nPull-request-id: 1"))
	})

	It("merges with the squash strategy when the pull request's merge method is squash", func() {
		prJSON = `{"id":1,"version":0,"fromRef":{"displayId":"env-next","latestCommit":"1111111111111111111111111111111111111111"},"toRef":{"displayId":"env"}}`
		prObj.Spec.MergeSha = "1111111111111111111111111111111111111111"
		prObj.Spec.Merge = &v1alpha1.PullRequestMergeSpec{Method: v1alpha1.PullRequestMergeMethodSquash}
		_, err := provider.Merge(context.Background(), prObj)
		Expect(err).NotTo(HaveOccurred())
		Expect(requests[http.MethodPost]).To(HaveKeyWithValue("strategyId", "squash"))
		Expect(requests[http.MethodPost]).To(HaveKeyWithValue("message", "Promote\n\nPull-request-id: 1"))
	})

	It("refuses to merge when the source branch moved past the expected merge SHA", func() {
		prJSON = `{"id":1,"version":0,"fromRef":{"displayId":"env-next","latestCommit":"2222222222222222222222222222222222222222"},"toRef":{"displayId":"env"}}`
		prObj.Spec.MergeSha = "1111111111111111111111111111111111111111"
		_, err := provider.Merge(context.Background(), prObj)
		Expect(err).To(MatchError(ContainSubstring("does not match the expected merge SHA")))
		Expect(requests).NotTo(HaveKey(http.MethodPost), "no merge request is sent")
	})

	It("takes the merge commit from the MERGED activity when the pull request has no mergeCommit property", func() {
		prJSON = `{"id":1,"version":3,"state":"MERGED","closedDate":1791237666432,"properties":null}`
		result, err := provider.Get(context.Background(), prObj)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.State).To(Equal(v1alpha1.PullRequestMerged))
		Expect(result.MergedTargetSHA).To(Equal("faff7dec56951c180943ac6861860e51a98eb313"))
	})

	It("prefers the mergeCommit property when the pull request has one", func() {
		prJSON = `{"id":1,"version":3,"state":"MERGED","properties":{"mergeCommit":{"id":"0123456789abcdef0123456789abcdef01234567"}}}`
		result, err := provider.Get(context.Background(), prObj)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.MergedTargetSHA).To(Equal("0123456789abcdef0123456789abcdef01234567"))
	})

	It("escapes the source branch in the FindOpen query", func() {
		prObj.Spec.SourceBranch = "env-next&state=MERGED"
		_, err := provider.FindOpen(context.Background(), prObj)
		Expect(err).NotTo(HaveOccurred())
		Expect(listURL).To(ContainSubstring("at=refs%2Fheads%2Fenv-next%26state%3DMERGED"))
		Expect(listURL).To(ContainSubstring("state=OPEN"))
	})

	It("escapes the project and repository in pull request links", func() {
		repo := &v1alpha1.GitRepository{}
		Expect(provider.k8sClient.Get(context.Background(), k8sClient.ObjectKey{Namespace: "default", Name: "repo"}, repo)).To(Succeed())
		repo.Spec.BitbucketDataCenter.Name = "../other"
		Expect(provider.k8sClient.Update(context.Background(), repo)).To(Succeed())

		link, err := provider.GetUrl(context.Background(), prObj)
		Expect(err).NotTo(HaveOccurred())
		Expect(link).To(Equal(server.URL + "/projects/PROJ/repos/..%2Fother/pull-requests/1"))
	})

	Describe("FindOpen", func() {
		const otherTarget = `{"id":2,"fromRef":{"displayId":"env-next","repository":{"slug":"repo","project":{"key":"PROJ"}}},"toRef":{"displayId":"other","repository":{"slug":"repo","project":{"key":"PROJ"}}}}`
		const forkTarget = `{"id":3,"fromRef":{"displayId":"env-next","repository":{"slug":"repo","project":{"key":"PROJ"}}},"toRef":{"displayId":"env","repository":{"slug":"repo","project":{"key":"~FORK"}}}}`
		const managed = `{"id":4,"fromRef":{"displayId":"env-next","repository":{"slug":"repo","project":{"key":"PROJ"}}},"toRef":{"displayId":"env","repository":{"slug":"repo","project":{"key":"PROJ"}}}}`

		BeforeEach(func() {
			prObj.Spec.SourceBranch = "env-next"
			prObj.Spec.TargetBranch = "env"
		})

		It("follows the pages until it finds the pull request", func() {
			listPages = map[string]string{
				"":  `{"values":[` + otherTarget + `],"isLastPage":false,"nextPageStart":1}`,
				"1": `{"values":[` + managed + `],"isLastPage":true}`,
			}
			result, err := provider.FindOpen(context.Background(), prObj)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.Found).To(BeTrue())
			Expect(result.ID).To(Equal("4"))
		})

		It("ignores pull requests into another repository", func() {
			listPages = map[string]string{"": `{"values":[` + forkTarget + `],"isLastPage":true}`}
			result, err := provider.FindOpen(context.Background(), prObj)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.Found).To(BeFalse())
		})

		It("matches the project key case-insensitively", func() {
			repo := &v1alpha1.GitRepository{}
			Expect(provider.k8sClient.Get(context.Background(), k8sClient.ObjectKey{Namespace: "default", Name: "repo"}, repo)).To(Succeed())
			repo.Spec.BitbucketDataCenter.Project = "proj"
			Expect(provider.k8sClient.Update(context.Background(), repo)).To(Succeed())

			listPages = map[string]string{"": `{"values":[` + managed + `],"isLastPage":true}`}
			result, err := provider.FindOpen(context.Background(), prObj)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.ID).To(Equal("4"))
		})

		It("fails instead of reporting no pull request when the page limit is reached", func() {
			listPages = map[string]string{}
			for i := range maxPages {
				start := ""
				if i > 0 {
					start = strconv.Itoa(i)
				}
				listPages[start] = `{"values":[` + otherTarget + `],"isLastPage":false,"nextPageStart":` + strconv.Itoa(i+1) + `}`
			}
			_, err := provider.FindOpen(context.Background(), prObj)
			Expect(err).To(HaveOccurred())
		})
	})
})
