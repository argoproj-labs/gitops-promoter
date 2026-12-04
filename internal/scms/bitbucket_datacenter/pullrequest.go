package bitbucket_datacenter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	k8sClient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	v1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/metrics"
	"github.com/argoproj-labs/gitops-promoter/internal/scms"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

// PullRequest implements the scms.PullRequestProvider interface for Bitbucket DataCenter/Server.
type PullRequest struct {
	client    *Client
	k8sClient k8sClient.Client
}

var _ scms.PullRequestProvider = &PullRequest{}

// NewBitbucketDataCenterPullRequestProvider creates a new PullRequest provider for Bitbucket DataCenter/Server.
func NewBitbucketDataCenterPullRequestProvider(k8sClient k8sClient.Client, scmProvider v1alpha1.GenericScmProvider, secret corev1.Secret) (*PullRequest, error) {
	client, err := GetClient(scmProvider.GetSpec().BitbucketDataCenter.Domain, secret)
	if err != nil {
		return nil, fmt.Errorf("failed to create Bitbucket DataCenter client: %w", err)
	}
	return &PullRequest{
		client:    client,
		k8sClient: k8sClient,
	}, nil
}

// prResponseRef holds the display ID, head commit and repository of a branch reference in a pull-request response.
type prResponseRef struct {
	Repository   pullRequestRefRepository `json:"repository"`
	DisplayID    string                   `json:"displayId"`
	LatestCommit string                   `json:"latestCommit"`
}

// prResponseLinks holds the self links from a pull-request response.
type prResponseLinks struct {
	Self []prResponseSelfLink `json:"self"`
}

// prResponseSelfLink is a single self-link href.
type prResponseSelfLink struct {
	Href string `json:"href"`
}

// prResponse represents the subset of fields returned by the Bitbucket DataCenter pull-request API.
type prResponse struct {
	Properties  prResponseProps `json:"properties"`
	Title       string          `json:"title"`
	Description string          `json:"description"`
	State       string          `json:"state"`
	FromRef     prResponseRef   `json:"fromRef"`
	ToRef       prResponseRef   `json:"toRef"`
	Links       prResponseLinks `json:"links"`
	CreatedDate int64           `json:"createdDate"` // milliseconds since epoch
	ClosedDate  int64           `json:"closedDate"`  // milliseconds since epoch
	ID          int             `json:"id"`
	Version     int             `json:"version"`
}

// prResponseProps holds optional pull-request properties from the Bitbucket DataCenter API.
type prResponseProps struct {
	MergeCommit *prResponseMergeCommit `json:"mergeCommit,omitempty"`
}

// prResponseMergeCommit identifies the merge commit for a merged pull request.
type prResponseMergeCommit struct {
	ID string `json:"id"`
}

// prListResponse is the paginated response for listing pull requests.
type prListResponse struct {
	Values        []prResponse `json:"values"`
	IsLastPage    bool         `json:"isLastPage"`
	NextPageStart int          `json:"nextPageStart"`
}

// prPath returns the base REST API path for pull requests in a given project/repo.
func prPath(projectKey, repoSlug string) string {
	return fmt.Sprintf("/rest/api/1.0/projects/%s/repos/%s/pull-requests", url.PathEscape(projectKey), url.PathEscape(repoSlug))
}

// Create creates a new pull request and returns its ID.
func (pr *PullRequest) Create(ctx context.Context, title, head, base, description string, prObj v1alpha1.PullRequest) (string, error) {
	logger := log.FromContext(ctx)

	repo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, k8sClient.ObjectKey{
		Namespace: prObj.Namespace,
		Name:      prObj.Spec.RepositoryReference.Name,
	})
	if err != nil {
		return "", fmt.Errorf("failed to get GitRepository: %w", err)
	}

	projectKey := repo.Spec.BitbucketDataCenter.Project
	repoSlug := repo.Spec.BitbucketDataCenter.Name

	payload := pullRequestPayload{
		Title:       title,
		Description: description,
		FromRef:     newPullRequestRef(head, projectKey, repoSlug),
		ToRef:       newPullRequestRef(base, projectKey, repoSlug),
		Reviewers:   []any{},
	}

	start := time.Now()
	statusCode, body, err := pr.client.do(ctx, http.MethodPost, prPath(projectKey, repoSlug), payload)
	if err != nil {
		statusCode = http.StatusInternalServerError
	}
	metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationCreate, statusCode, time.Since(start), nil)

	if err != nil {
		return "", fmt.Errorf("failed to create pull request: %w", err)
	}
	if statusCode != http.StatusCreated {
		return "", fmt.Errorf("unexpected status code %d when creating pull request: %s", statusCode, string(body))
	}

	var created prResponse
	if err := json.Unmarshal(body, &created); err != nil {
		return "", fmt.Errorf("failed to parse create pull request response: %w", err)
	}

	logger.V(4).Info("Bitbucket DataCenter pull request created", "id", created.ID)
	return strconv.Itoa(created.ID), nil
}

// Update updates the title and description of an existing pull request.
func (pr *PullRequest) Update(ctx context.Context, title, description string, prObj v1alpha1.PullRequest) error {
	logger := log.FromContext(ctx)

	repo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, k8sClient.ObjectKey{
		Namespace: prObj.Namespace,
		Name:      prObj.Spec.RepositoryReference.Name,
	})
	if err != nil {
		return fmt.Errorf("failed to get GitRepository: %w", err)
	}

	projectKey := repo.Spec.BitbucketDataCenter.Project
	repoSlug := repo.Spec.BitbucketDataCenter.Name

	prID, err := strconv.Atoi(prObj.Status.ID)
	if err != nil {
		return fmt.Errorf("failed to convert PR ID %q to int: %w", prObj.Status.ID, err)
	}

	// Fetch the current PR to get the version required by the API.
	_, current, err := pr.getPR(ctx, projectKey, repoSlug, prID)
	if err != nil {
		return fmt.Errorf("failed to get pull request %d for update: %w", prID, err)
	}

	payload := pullRequestPayload{
		ID:          prID,
		Version:     &current.Version,
		Title:       title,
		Description: description,
		FromRef:     newPullRequestRef(current.FromRef.DisplayID, projectKey, repoSlug),
		ToRef:       newPullRequestRef(current.ToRef.DisplayID, projectKey, repoSlug),
		Reviewers:   []any{},
	}

	path := fmt.Sprintf("%s/%d", prPath(projectKey, repoSlug), prID)

	start := time.Now()
	statusCode, body, err := pr.client.do(ctx, http.MethodPut, path, payload)
	if err != nil {
		statusCode = http.StatusInternalServerError
	}
	metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationUpdate, statusCode, time.Since(start), nil)

	if err != nil {
		return fmt.Errorf("failed to update pull request: %w", err)
	}
	if statusCode != http.StatusOK {
		return fmt.Errorf("unexpected status code %d when updating pull request: %s", statusCode, string(body))
	}

	logger.V(4).Info("Bitbucket DataCenter pull request updated", "id", prID)
	return nil
}

// Close declines (closes) an existing pull request.
//
//nolint:dupl // Close and Merge are intentionally structurally similar operations; they differ only in the path suffix, the merge request body and error messages.
func (pr *PullRequest) Close(ctx context.Context, prObj v1alpha1.PullRequest) error {
	logger := log.FromContext(ctx)

	repo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, k8sClient.ObjectKey{
		Namespace: prObj.Namespace,
		Name:      prObj.Spec.RepositoryReference.Name,
	})
	if err != nil {
		return fmt.Errorf("failed to get GitRepository: %w", err)
	}

	projectKey := repo.Spec.BitbucketDataCenter.Project
	repoSlug := repo.Spec.BitbucketDataCenter.Name

	prID, err := strconv.Atoi(prObj.Status.ID)
	if err != nil {
		return fmt.Errorf("failed to convert PR ID %q to int: %w", prObj.Status.ID, err)
	}

	_, current, err := pr.getPR(ctx, projectKey, repoSlug, prID)
	if err != nil {
		return fmt.Errorf("failed to get pull request %d before declining: %w", prID, err)
	}

	path := fmt.Sprintf("%s/%d/decline?version=%d", prPath(projectKey, repoSlug), prID, current.Version)

	start := time.Now()
	statusCode, body, err := pr.client.do(ctx, http.MethodPost, path, nil)
	if err != nil {
		statusCode = http.StatusInternalServerError
	}
	metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationClose, statusCode, time.Since(start), nil)

	if err != nil {
		return fmt.Errorf("failed to decline pull request: %w", err)
	}
	if statusCode != http.StatusOK {
		return fmt.Errorf("unexpected status code %d when declining pull request: %s", statusCode, string(body))
	}

	logger.V(4).Info("Bitbucket DataCenter pull request declined", "id", prID)
	return nil
}

// Merge merges an existing pull request.
//
//nolint:dupl // Merge and Close are intentionally structurally similar operations; they differ only in the path suffix, the merge request body and error messages.
func (pr *PullRequest) Merge(ctx context.Context, prObj v1alpha1.PullRequest) (scms.MergeResult, error) {
	logger := log.FromContext(ctx)

	repo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, k8sClient.ObjectKey{
		Namespace: prObj.Namespace,
		Name:      prObj.Spec.RepositoryReference.Name,
	})
	if err != nil {
		return scms.MergeResult{}, fmt.Errorf("failed to get GitRepository: %w", err)
	}

	projectKey := repo.Spec.BitbucketDataCenter.Project
	repoSlug := repo.Spec.BitbucketDataCenter.Name

	prID, err := strconv.Atoi(prObj.Status.ID)
	if err != nil {
		return scms.MergeResult{}, fmt.Errorf("failed to convert PR ID %q to int: %w", prObj.Status.ID, err)
	}

	_, current, err := pr.getPR(ctx, projectKey, repoSlug, prID)
	if err != nil {
		return scms.MergeResult{}, fmt.Errorf("failed to get pull request %d before merging: %w", prID, err)
	}
	// The merge API takes no expected head commit, so a merge would land whatever the source branch points to.
	if !strings.EqualFold(current.FromRef.LatestCommit, prObj.Spec.MergeSha) {
		return scms.MergeResult{}, fmt.Errorf("source branch head %q of pull request %d does not match the expected merge SHA %q",
			current.FromRef.LatestCommit, prID, prObj.Spec.MergeSha)
	}

	path := fmt.Sprintf("%s/%d/merge?version=%d", prPath(projectKey, repoSlug), prID, current.Version)

	strategyID := mergeStrategyNoFastForward
	if prObj.Spec.Commit.IsSquash() {
		strategyID = mergeStrategySquash
	}

	start := time.Now()
	statusCode, body, err := pr.client.do(ctx, http.MethodPost, path, mergeRequest{
		StrategyID: strategyID,
		Message:    prObj.Spec.Commit.Message,
	})
	if err != nil {
		statusCode = http.StatusInternalServerError
	}
	metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationMerge, statusCode, time.Since(start), nil)

	if err != nil {
		return scms.MergeResult{}, fmt.Errorf("failed to send the merge request: %w", err)
	}
	if statusCode != http.StatusOK {
		return scms.MergeResult{}, fmt.Errorf("unexpected status code %d when merging pull request: %s", statusCode, string(body))
	}

	logger.V(4).Info("Bitbucket DataCenter pull request merged", "id", prID)

	var merged prResponse
	if err := json.Unmarshal(body, &merged); err != nil {
		return scms.MergeResult{}, nil
	}
	if merged.Properties.MergeCommit != nil && merged.Properties.MergeCommit.ID != "" {
		return scms.MergeResult{CommitSHA: merged.Properties.MergeCommit.ID}, nil
	}
	return scms.MergeResult{}, nil
}

// FindOpen returns whether an open pull request exists for the given source and target branches.
func (pr *PullRequest) FindOpen(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.FindOpenResult, error) {
	logger := log.FromContext(ctx)

	repo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, k8sClient.ObjectKey{
		Namespace: pullRequest.Namespace,
		Name:      pullRequest.Spec.RepositoryReference.Name,
	})
	if err != nil {
		return scms.FindOpenResult{}, fmt.Errorf("failed to get GitRepository: %w", err)
	}

	projectKey := repo.Spec.BitbucketDataCenter.Project
	repoSlug := repo.Spec.BitbucketDataCenter.Name

	// List open PRs filtering by the source branch using the "at" query parameter.
	query := url.Values{
		"state":     {"OPEN"},
		"direction": {"OUTGOING"},
		"at":        {"refs/heads/" + pullRequest.Spec.SourceBranch},
	}
	query.Set("limit", "50")

	for range maxPages {
		path := prPath(projectKey, repoSlug) + "?" + query.Encode()

		start := time.Now()
		statusCode, body, err := pr.client.do(ctx, http.MethodGet, path, nil)
		if err != nil {
			statusCode = http.StatusInternalServerError
		}
		metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationList, statusCode, time.Since(start), nil)

		if err != nil {
			return scms.FindOpenResult{}, fmt.Errorf("failed to list pull requests: %w", err)
		}
		if statusCode != http.StatusOK {
			return scms.FindOpenResult{}, fmt.Errorf("unexpected status code %d when listing pull requests: %s", statusCode, string(body))
		}

		var list prListResponse
		if err := json.Unmarshal(body, &list); err != nil {
			return scms.FindOpenResult{}, fmt.Errorf("failed to parse pull request list response: %w", err)
		}

		logger.V(4).Info("Bitbucket DataCenter pull request list", "count", len(list.Values))

		for _, p := range list.Values {
			if p.FromRef.DisplayID != pullRequest.Spec.SourceBranch ||
				p.ToRef.DisplayID != pullRequest.Spec.TargetBranch ||
				!strings.EqualFold(p.ToRef.Repository.Project.Key, projectKey) ||
				!strings.EqualFold(p.ToRef.Repository.Slug, repoSlug) {
				continue
			}
			return scms.FindOpenResult{
				Found:        true,
				ID:           strconv.Itoa(p.ID),
				CreationTime: time.UnixMilli(p.CreatedDate),
			}, nil
		}

		if list.IsLastPage {
			return scms.FindOpenResult{}, nil
		}
		query.Set("start", strconv.Itoa(list.NextPageStart))
	}

	return scms.FindOpenResult{}, fmt.Errorf("no matching open pull request in the first %d pages of %s", maxPages, prPath(projectKey, repoSlug))
}

// Get fetches a pull request by status.id.
func (pr *PullRequest) Get(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.GetPullRequestResult, error) {
	repo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, k8sClient.ObjectKey{
		Namespace: pullRequest.Namespace,
		Name:      pullRequest.Spec.RepositoryReference.Name,
	})
	if err != nil {
		return scms.GetPullRequestResult{}, fmt.Errorf("failed to get GitRepository: %w", err)
	}

	prID, err := strconv.Atoi(pullRequest.Status.ID)
	if err != nil {
		return scms.GetPullRequestResult{}, fmt.Errorf("failed to convert PR ID %q to int: %w", pullRequest.Status.ID, err)
	}

	start := time.Now()
	statusCode, current, err := pr.getPR(ctx, repo.Spec.BitbucketDataCenter.Project, repo.Spec.BitbucketDataCenter.Name, prID)
	if err != nil && statusCode == 0 {
		statusCode = http.StatusInternalServerError
	}
	metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationGet, statusCode, time.Since(start), nil)
	if statusCode == http.StatusNotFound {
		return scms.GetPullRequestResult{}, nil
	}
	if err != nil {
		return scms.GetPullRequestResult{}, err
	}

	result := scms.GetPullRequestResult{Found: true}
	switch current.State {
	case "MERGED":
		result.State = v1alpha1.PullRequestMerged
		if current.ClosedDate > 0 {
			result.MergedAt = time.UnixMilli(current.ClosedDate)
		}
		if current.Properties.MergeCommit != nil {
			result.MergedTargetSHA = current.Properties.MergeCommit.ID
		}
		if result.MergedTargetSHA == "" {
			sha, err := pr.mergeCommitFromActivities(ctx, repo, prID)
			if err != nil {
				return scms.GetPullRequestResult{}, err
			}
			result.MergedTargetSHA = sha
		}
	case "DECLINED", "SUPERSEDED":
		result.State = v1alpha1.PullRequestClosed
	default:
		result.State = v1alpha1.PullRequestOpen
	}
	return result, nil
}

// GetUrl returns the web UI URL for the given pull request.
func (pr *PullRequest) GetUrl(ctx context.Context, prObj v1alpha1.PullRequest) (string, error) {
	repo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, k8sClient.ObjectKey{
		Namespace: prObj.Namespace,
		Name:      prObj.Spec.RepositoryReference.Name,
	})
	if err != nil {
		return "", fmt.Errorf("failed to get GitRepository: %w", err)
	}

	return fmt.Sprintf("%s/projects/%s/repos/%s/pull-requests/%s",
		pr.client.baseURL,
		url.PathEscape(repo.Spec.BitbucketDataCenter.Project),
		url.PathEscape(repo.Spec.BitbucketDataCenter.Name),
		url.PathEscape(prObj.Status.ID),
	), nil
}

// AddLabels is not supported on Bitbucket DataCenter/Server pull requests yet.
func (pr *PullRequest) AddLabels(_ context.Context, _ v1alpha1.PullRequest, _ []string) error {
	return errors.New("bitbucket datacenter does not support pull request labels")
}

// RemoveLabels is not supported on Bitbucket DataCenter/Server pull requests yet.
func (pr *PullRequest) RemoveLabels(_ context.Context, _ v1alpha1.PullRequest, _ []string) error {
	return errors.New("bitbucket datacenter does not support pull request labels")
}

// prActivitiesResponse is a page of pull-request activities, newest first.
type prActivitiesResponse struct {
	Values        []prActivity `json:"values"`
	IsLastPage    bool         `json:"isLastPage"`
	NextPageStart int          `json:"nextPageStart"`
}

// prActivity is the subset of a pull-request activity needed to find the merge commit.
type prActivity struct {
	Commit *prResponseMergeCommit `json:"commit,omitempty"`
	Action string                 `json:"action"`
}

// maxPages bounds the pages read from paginated Bitbucket DataCenter/Server list endpoints.
const maxPages = 10

// mergeCommitFromActivities returns the commit recorded on the pull request's MERGED activity. Bitbucket
// DataCenter/Server leaves properties.mergeCommit out of the pull request, at least for squash merges, but the
// activity always names the commit that landed on the target branch.
func (pr *PullRequest) mergeCommitFromActivities(ctx context.Context, repo *v1alpha1.GitRepository, prID int) (string, error) {
	basePath := fmt.Sprintf("%s/%d/activities", prPath(repo.Spec.BitbucketDataCenter.Project, repo.Spec.BitbucketDataCenter.Name), prID)
	start := 0
	for range maxPages {
		requestStart := time.Now()
		statusCode, body, err := pr.client.do(ctx, http.MethodGet, fmt.Sprintf("%s?start=%d&limit=50", basePath, start), nil)
		if err != nil {
			statusCode = http.StatusInternalServerError
		}
		metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationGet, statusCode, time.Since(requestStart), nil)
		if err != nil {
			return "", fmt.Errorf("failed to list pull request activities: %w", err)
		}
		if statusCode != http.StatusOK {
			return "", fmt.Errorf("unexpected status code %d when listing pull request activities: %s", statusCode, string(body))
		}

		var page prActivitiesResponse
		if err := json.Unmarshal(body, &page); err != nil {
			return "", fmt.Errorf("failed to parse pull request activities response: %w", err)
		}
		for _, activity := range page.Values {
			if activity.Action == "MERGED" && activity.Commit != nil {
				return activity.Commit.ID, nil
			}
		}
		if page.IsLastPage {
			return "", nil
		}
		start = page.NextPageStart
	}
	return "", nil
}

// getPR fetches the current state of a pull request including its version.
func (pr *PullRequest) getPR(ctx context.Context, projectKey, repoSlug string, prID int) (int, *prResponse, error) {
	path := fmt.Sprintf("%s/%d", prPath(projectKey, repoSlug), prID)
	statusCode, body, err := pr.client.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return statusCode, nil, fmt.Errorf("failed to get pull request: %w", err)
	}
	if statusCode != http.StatusOK {
		return statusCode, nil, fmt.Errorf("unexpected status code %d when getting pull request: %s", statusCode, string(body))
	}
	var result prResponse
	if err := json.Unmarshal(body, &result); err != nil {
		return statusCode, nil, fmt.Errorf("failed to parse pull request response: %w", err)
	}
	return statusCode, &result, nil
}
