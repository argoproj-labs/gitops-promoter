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
	DescribeTable("reports whether the repository is archived",
		func(baseRepo string, archived bool) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer GinkgoRecover()
				Expect(r.URL.Path).To(Equal("/api/v3/repos/acme/widgets/pulls/7"))
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"number":7,"state":"open","base":{"repo":%s}}`, baseRepo)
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
			Expect(result.State).To(Equal(v1alpha1.PullRequestOpen))
			Expect(result.RepositoryArchived).To(Equal(archived))
		},
		Entry("archived", `{"archived":true}`, true),
		Entry("not archived", `{"archived":false}`, false),
		Entry("field missing", `{}`, false),
	)
})
