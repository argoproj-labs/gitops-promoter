package forgejo

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"

	forgejo "codeberg.org/mvdkleijn/forgejo-sdk/forgejo/v2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

var _ = Describe("CommitStatus", func() {
	var server *httptest.Server

	AfterEach(func() {
		if server != nil {
			server.Close()
		}
	})

	Context("when Set creates a commit status", func() {
		It("records the SCM's status ID in decimal", func() {
			server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer GinkgoRecover()
				Expect(r.Method).To(Equal(http.MethodPost))
				Expect(r.URL.Path).To(Equal("/api/v1/repos/owner/repo/statuses/abc123"))
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusCreated)
				_, _ = io.WriteString(w, `{"id":31,"status":"success","context":"ci"}`)
			}))

			client, err := forgejo.NewClient(server.URL, forgejo.SetForgejoVersion(""))
			Expect(err).NotTo(HaveOccurred())
			gitRepo := &promoterv1alpha1.GitRepository{
				ObjectMeta: metav1.ObjectMeta{Name: "repo", Namespace: "default"},
				Spec: promoterv1alpha1.GitRepositorySpec{
					Forgejo: &promoterv1alpha1.ForgejoRepo{Owner: "owner", Name: "repo"},
				},
			}
			provider := CommitStatus{
				foregejoClient: client,
				k8sClient:      fake.NewClientBuilder().WithScheme(utils.GetScheme()).WithObjects(gitRepo).Build(),
			}
			csObj := &promoterv1alpha1.CommitStatus{
				ObjectMeta: metav1.ObjectMeta{Name: "cs", Namespace: "default"},
				Spec: promoterv1alpha1.CommitStatusSpec{
					RepositoryReference: promoterv1alpha1.ObjectReference{Name: "repo"},
					Sha:                 "abc123",
					Name:                "ci",
					Phase:               promoterv1alpha1.CommitPhaseSuccess,
				},
			}

			got, err := provider.Set(context.Background(), csObj)
			Expect(err).NotTo(HaveOccurred())
			// The SCM reports the ID in decimal, as the other providers record it.
			Expect(got.Status.Id).To(Equal("31"))
		})
	})
})
