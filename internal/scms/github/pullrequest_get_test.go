package github

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

var _ = Describe("Get", func() {
	DescribeTable("reports an unmerged pull request in an archived repository as closed",
		func(pullRequest string, state v1alpha1.PullRequestState, mergedTargetSHA string) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer GinkgoRecover()
				Expect(r.URL.Path).To(Equal("/api/v3/repos/acme/widgets/pulls/7"))
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, pullRequest)
			}))
			DeferCleanup(srv.Close)

			gitRepo := labelListGitRepo("get-gr", "get-scm")
			pr := newLabelListPullRequest(srv.URL)
			pr.k8sClient = fake.NewClientBuilder().WithScheme(utils.GetScheme()).WithObjects(gitRepo).Build()
			result, err := pr.Get(context.Background(), v1alpha1.PullRequest{
				Namespace: "default",
				Spec:      v1alpha1.PullRequestSpec{RepositoryReference: v1alpha1.ObjectReference{Name: gitRepo.Name}},
				Status:    v1alpha1.PullRequestStatus{ID: "7"},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.Found).To(BeTrue())
			Expect(result.State).To(Equal(state))
			Expect(result.MergedTargetSHA).To(Equal(mergedTargetSHA))
		},
		Entry("open, archived", `{"number":7,"state":"open","base":{"repo":{"archived":true}}}`, v1alpha1.PullRequestClosed, ""),
		Entry("open, not archived", `{"number":7,"state":"open","base":{"repo":{"archived":false}}}`, v1alpha1.PullRequestOpen, ""),
		Entry("open, field missing", `{"number":7,"state":"open","base":{"repo":{}}}`, v1alpha1.PullRequestOpen, ""),
		Entry("merged, archived", `{"number":7,"state":"closed","merged":true,"merge_commit_sha":"abc123","base":{"repo":{"archived":true}}}`, v1alpha1.PullRequestMerged, "abc123"),
	)
})
