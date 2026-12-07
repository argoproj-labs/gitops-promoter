package forgejo

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	forgejo "codeberg.org/mvdkleijn/forgejo-sdk/forgejo/v2"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
)

// paging describes how openPullsServer pages its pull requests.
type paging struct {
	openCount  int
	maxPage    int
	noLink     bool
	ignorePage bool
}

// openPullsServer serves openCount open pull requests numbered 1..openCount, with head branch pr-N-next and base
// branch pr-N, the way Forgejo pages them: a limit above maxPage is lowered to it, and a Link header names the next
// page unless noLink is set. With ignorePage set it sends the first page whatever page is asked for.
type openPullsServer struct {
	paging
	requests atomic.Int32
}

func (s *openPullsServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.requests.Add(1)
	if r.URL.Path != "/api/v1/repos/owner/repo/pulls" || r.URL.Query().Get("state") != "open" {
		http.NotFound(w, r)
		return
	}
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if page < 1 || s.ignorePage {
		page = 1
	}
	if limit < 1 || limit > s.maxPage {
		limit = s.maxPage
	}
	first := (page-1)*limit + 1
	last := min(first+limit-1, s.openCount)
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	out := []map[string]any{}
	for n := first; n <= last; n++ {
		out = append(out, map[string]any{
			"number":     n,
			"state":      "open",
			"created_at": created,
			"head":       map[string]any{"label": fmt.Sprintf("pr-%d-next", n), "ref": fmt.Sprintf("pr-%d-next", n)},
			"base":       map[string]any{"label": fmt.Sprintf("pr-%d", n), "ref": fmt.Sprintf("pr-%d", n)},
			"labels":     []map[string]any{{"name": "promoter"}},
		})
	}
	if !s.noLink && last < s.openCount {
		w.Header().Set("Link", fmt.Sprintf(`<http://%s%s?page=%d>; rel="next"`, r.Host, r.URL.Path, page+1))
	}
	w.Header().Set("X-Total-Count", strconv.Itoa(s.openCount))
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(out); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func newFindOpenProvider(t *testing.T, srv *openPullsServer) *PullRequest {
	t.Helper()
	httpServer := httptest.NewServer(srv)
	t.Cleanup(httpServer.Close)
	client, err := forgejo.NewClient(httpServer.URL, forgejo.SetForgejoVersion(""))
	if err != nil {
		t.Fatal(err)
	}
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	gitRepo := &v1alpha1.GitRepository{
		ObjectMeta: metav1.ObjectMeta{Name: "repo", Namespace: "default"},
		Spec: v1alpha1.GitRepositorySpec{
			Forgejo:        &v1alpha1.ForgejoRepo{Owner: "owner", Name: "repo"},
			ScmProviderRef: v1alpha1.ScmProviderObjectReference{Name: "scm"},
		},
	}
	return &PullRequest{
		foregejoClient: client,
		k8sClient:      fake.NewClientBuilder().WithScheme(scheme).WithObjects(gitRepo).Build(),
	}
}

func pullRequestFor(n int) v1alpha1.PullRequest {
	return v1alpha1.PullRequest{
		ObjectMeta: metav1.ObjectMeta{Name: "pr", Namespace: "default"},
		Spec: v1alpha1.PullRequestSpec{
			RepositoryReference: v1alpha1.ObjectReference{Name: "repo"},
			SourceBranch:        fmt.Sprintf("pr-%d-next", n),
			TargetBranch:        fmt.Sprintf("pr-%d", n),
		},
	}
}

func TestFindOpenReadsEveryPage(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		paging       paging
		find         int
		wantFound    bool
		wantRequests int32
	}{
		{name: "first page", paging: paging{openCount: 120, maxPage: 50}, find: 3, wantFound: true, wantRequests: 1},
		{name: "last page", paging: paging{openCount: 120, maxPage: 50}, find: 117, wantFound: true, wantRequests: 3},
		{name: "absent", paging: paging{openCount: 120, maxPage: 50}, find: 500, wantRequests: 3},
		{name: "absent, full last page", paging: paging{openCount: 100, maxPage: 50}, find: 500, wantRequests: 3},
		{name: "server pages smaller than asked", paging: paging{openCount: 70, maxPage: 30}, find: 65, wantFound: true, wantRequests: 3},
		{name: "absent, no Link header", paging: paging{openCount: 120, maxPage: 50, noLink: true}, find: 500, wantRequests: 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv := &openPullsServer{paging: tt.paging}
			provider := newFindOpenProvider(t, srv)

			result, err := provider.FindOpen(context.Background(), pullRequestFor(tt.find))
			if err != nil {
				t.Fatalf("FindOpen: %v", err)
			}
			if result.Found != tt.wantFound {
				t.Fatalf("Found = %v, want %v", result.Found, tt.wantFound)
			}
			if tt.wantFound && result.ID != strconv.Itoa(tt.find) {
				t.Errorf("ID = %q, want %q", result.ID, strconv.Itoa(tt.find))
			}
			if got := srv.requests.Load(); got != tt.wantRequests {
				t.Errorf("list requests = %d, want %d", got, tt.wantRequests)
			}
		})
	}
}

func TestFindOpenFailsInsteadOfReportingClosedWhenPagesNeverEnd(t *testing.T) {
	t.Parallel()
	srv := &openPullsServer{paging: paging{openCount: 120, maxPage: 50, ignorePage: true}}
	provider := newFindOpenProvider(t, srv)

	result, err := provider.FindOpen(context.Background(), pullRequestFor(500))
	if err == nil {
		t.Fatalf("FindOpen returned %+v and no error; a server that ignores the page parameter must not look like a closed PR", result)
	}
	if got := srv.requests.Load(); got != maxPullRequestPages {
		t.Errorf("list requests = %d, want %d", got, maxPullRequestPages)
	}
}
