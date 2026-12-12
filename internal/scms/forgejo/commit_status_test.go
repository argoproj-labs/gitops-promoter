package forgejo

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	forgejo "codeberg.org/mvdkleijn/forgejo-sdk/forgejo/v2"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

func TestSetRecordsCommitStatusIDInDecimal(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/repos/owner/repo/statuses/abc123" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"id":31,"status":"success","context":"ci"}`)
	}))
	defer server.Close()

	client, err := forgejo.NewClient(server.URL, forgejo.SetForgejoVersion(""))
	if err != nil {
		t.Fatalf("create client: %v", err)
	}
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
	if err != nil {
		t.Fatalf("Set: %v", err)
	}
	// The SCM reports the ID in decimal, as the other providers record it.
	if got.Status.Id != "31" {
		t.Fatalf("Status.Id = %q, want %q", got.Status.Id, "31")
	}
}
