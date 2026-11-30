package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/go-github/v93/github"
	v1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/metrics"
	"github.com/argoproj-labs/gitops-promoter/internal/scms"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

// PullRequest implements the scms.PullRequestProvider interface for GitHub.
type PullRequest struct {
	client    *github.Client
	k8sClient client.Client
}

var _ scms.PullRequestProvider = &PullRequest{}

// NewGithubPullRequestProvider creates a new instance of PullRequest for GitHub.
func NewGithubPullRequestProvider(ctx context.Context, k8sClient client.Client, scmProvider v1alpha1.GenericScmProvider, secret v1.Secret, org string) (*PullRequest, error) {
	client, _, err := GetClient(ctx, scmProvider, secret, org)
	if err != nil {
		return nil, err
	}

	return &PullRequest{
		client:    client,
		k8sClient: k8sClient,
	}, nil
}

// Create creates a new pull request with the specified title, head, base, and description.
func (pr *PullRequest) Create(ctx context.Context, title, head, base, description string, pullRequest v1alpha1.PullRequest) (string, error) {
	logger := log.FromContext(ctx)

	newPR := github.CreatePullRequest{
		Title: new(title),
		Head:  head,
		Base:  base,
		Body:  new(description),
	}

	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, client.ObjectKey{Namespace: pullRequest.Namespace, Name: pullRequest.Spec.RepositoryReference.Name})
	if err != nil {
		return "", fmt.Errorf("failed to get GitRepository: %w", err)
	}

	start := time.Now()
	githubPullRequest, response, err := pr.client.PullRequests.Create(ctx, gitRepo.Spec.GitHub.Owner, gitRepo.Spec.GitHub.Name, newPR)
	if response != nil {
		metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationCreate, response.StatusCode, time.Since(start), getRateLimitMetrics(response.Rate))
	}
	if err != nil {
		return "", err //nolint:wrapcheck // Error wrapping handled at top level
	}
	if githubPullRequest == nil || githubPullRequest.Number == nil {
		return "", errors.New("GitHub returned empty pull request response")
	}
	logger.Info("github rate limit",
		"limit", response.Rate.Limit,
		"remaining", response.Rate.Remaining,
		"reset", response.Rate.Reset,
		"url", response.Request.URL)
	logger.Info("github response status", "status", response.Status)

	return strconv.Itoa(*githubPullRequest.Number), nil
}

// Update updates an existing pull request with the specified title and description.
func (pr *PullRequest) Update(ctx context.Context, title, description string, pullRequest v1alpha1.PullRequest) error {
	logger := log.FromContext(ctx)

	newPR := &github.PullRequest{
		Title: new(title),
		Body:  new(description),
	}

	prNumber, err := strconv.Atoi(pullRequest.Status.ID)
	if err != nil {
		return fmt.Errorf("failed to convert PR number to int: %w", err)
	}

	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, client.ObjectKey{Namespace: pullRequest.Namespace, Name: pullRequest.Spec.RepositoryReference.Name})
	if err != nil || gitRepo == nil {
		return fmt.Errorf("failed to get GitRepository: %w", err)
	}

	start := time.Now()
	_, response, err := pr.client.PullRequests.Edit(ctx, gitRepo.Spec.GitHub.Owner, gitRepo.Spec.GitHub.Name, prNumber, newPR)
	if response != nil {
		metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationUpdate, response.StatusCode, time.Since(start), getRateLimitMetrics(response.Rate))
	}
	if err != nil {
		return fmt.Errorf("failed to edit pull request: %w", err)
	}
	logger.Info("github rate limit",
		"limit", response.Rate.Limit,
		"remaining", response.Rate.Remaining,
		"reset", response.Rate.Reset,
		"url", response.Request.URL)
	logger.V(4).Info("github response status",
		"status", response.Status)

	return nil
}

// Close closes an existing pull request.
func (pr *PullRequest) Close(ctx context.Context, pullRequest v1alpha1.PullRequest) error {
	logger := log.FromContext(ctx)

	newPR := &github.PullRequest{
		State: new("closed"),
	}

	prNumber, err := strconv.Atoi(pullRequest.Status.ID)
	if err != nil {
		return fmt.Errorf("failed to convert PR number to int: %w", err)
	}

	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, client.ObjectKey{Namespace: pullRequest.Namespace, Name: pullRequest.Spec.RepositoryReference.Name})
	if err != nil {
		return fmt.Errorf("failed to get GitRepository: %w", err)
	}

	start := time.Now()
	_, response, err := pr.client.PullRequests.Edit(ctx, gitRepo.Spec.GitHub.Owner, gitRepo.Spec.GitHub.Name, prNumber, newPR)
	if response != nil {
		metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationClose, response.StatusCode, time.Since(start), getRateLimitMetrics(response.Rate))
	}
	if err != nil {
		return err //nolint:wrapcheck // Error wrapping handled at top level
	}
	logger.Info("github rate limit",
		"limit", response.Rate.Limit,
		"remaining", response.Rate.Remaining,
		"reset", response.Rate.Reset,
		"url", response.Request.URL)
	logger.V(4).Info("github response status",
		"status", response.Status)

	return nil
}

// Merge merges an existing pull request with the specified commit message.
func (pr *PullRequest) Merge(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.MergeResult, error) {
	logger := log.FromContext(ctx)

	prNumber, err := strconv.Atoi(pullRequest.Status.ID)
	if err != nil {
		return scms.MergeResult{}, fmt.Errorf("failed to convert PR number to int: %w", err)
	}
	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, client.ObjectKey{Namespace: pullRequest.Namespace, Name: pullRequest.Spec.RepositoryReference.Name})
	if err != nil || gitRepo == nil {
		return scms.MergeResult{}, fmt.Errorf("failed to get GitRepository: %w", err)
	}

	start := time.Now()
	mergeResult, response, err := pr.client.PullRequests.Merge(
		ctx,
		gitRepo.Spec.GitHub.Owner,
		gitRepo.Spec.GitHub.Name,
		prNumber,
		pullRequest.Spec.Commit.Message,
		&github.PullRequestOptions{
			MergeMethod:        "merge",
			DontDefaultIfBlank: false,
			SHA:                pullRequest.Spec.MergeSha,
		})
	if response != nil {
		metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationMerge, response.StatusCode, time.Since(start), getRateLimitMetrics(response.Rate))
	}
	if err != nil {
		return scms.MergeResult{}, err //nolint:wrapcheck // Error wrapping handled at top level
	}
	logger.Info("github rate limit",
		"limit", response.Rate.Limit,
		"remaining", response.Rate.Remaining,
		"reset", response.Rate.Reset,
		"url", response.Request.URL)
	logger.V(4).Info("github response status",
		"status", response.Status)

	return scms.MergeResult{CommitSHA: mergeResult.GetSHA()}, nil
}

// pullRequestStateOpen is the state GitHub reports for an open pull request.
const pullRequestStateOpen = "open"

// FindOpen checks if a pull request is open and returns its status.
//
// GitHub's API head filter cannot be trusted on its own, so every candidate it returns is verified here by repository
// and branch:
//   - "owner:branch" names the head by owner, not repository. When the owner has more than one repository in a fork
//     network, GitHub picks one of them: on a fork owned by its parent's owner it matched the parent's branch and never
//     the fork's own pull request (issue #2371). GitHub does not document this; the closest public account is
//     https://github.com/cli/cli/issues/6462, where the filter returns nothing for same-organization forks, a GitHub CLI
//     maintainer calls it a known API problem "tracked internally", and GitHub's fix (head_repo) exists only for
//     creating pull requests, not for listing them.
//   - A head without an owner is silently ignored, and every pull request on the base branch is returned (#1417).
//
// To keep the common case cheap, FindOpen first lists with the owner:branch head filter and verifies the results. Only
// when nothing verifies does it scan every open pull request on the target branch. Page-number pagination is not a
// snapshot, so a pull request can shift across a page boundary and be skipped when another one closes mid-scan. A miss
// is therefore confirmed with Get when the PullRequest already knows its ID.
//
// The head repository is compared by ID against the base repository, not by name: GitHub redirects a renamed or
// transferred repository but reports the new name in the payload, which would no longer equal the configured one.
func (pr *PullRequest) FindOpen(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.FindOpenResult, error) {
	logger := log.FromContext(ctx)
	logger.V(4).Info("Finding Open Pull Request")

	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, client.ObjectKey{Namespace: pullRequest.Namespace, Name: pullRequest.Spec.RepositoryReference.Name})
	if err != nil || gitRepo == nil {
		return scms.FindOpenResult{}, fmt.Errorf("failed to get GitRepository: %w", err)
	}
	owner, name := gitRepo.Spec.GitHub.Owner, gitRepo.Spec.GitHub.Name
	fullName := owner + "/" + name
	isOurs := func(candidate *github.PullRequest) bool {
		return isSameRepositoryHead(candidate, pullRequest.Spec.SourceBranch, fullName)
	}

	// Narrow first. The result may be empty or hold another repository's pull request, so it is verified below.
	narrowed, found, err := pr.listOpenMatching(ctx, gitRepo, &github.PullRequestListOptions{
		Base:        pullRequest.Spec.TargetBranch,
		Head:        fmt.Sprintf("%s:%s", owner, pullRequest.Spec.SourceBranch),
		State:       pullRequestStateOpen,
		ListOptions: github.ListOptions{PerPage: 100},
	}, isOurs)
	if err != nil {
		return scms.FindOpenResult{}, err
	}
	if found {
		return toFindOpenResult(narrowed), nil
	}

	scanned, found, err := pr.listOpenMatching(ctx, gitRepo, &github.PullRequestListOptions{
		Base:        pullRequest.Spec.TargetBranch,
		State:       pullRequestStateOpen,
		ListOptions: github.ListOptions{PerPage: 100},
	}, isOurs)
	if err != nil {
		return scms.FindOpenResult{}, err
	}
	if found {
		return toFindOpenResult(scanned), nil
	}

	// A pull request skipped by pagination drift is permanent damage downstream, so confirm the miss by ID.
	prNumber, convErr := strconv.Atoi(pullRequest.Status.ID)
	if convErr != nil {
		return scms.FindOpenResult{}, nil
	}
	start := time.Now()
	known, response, err := pr.client.PullRequests.Get(ctx, owner, name, prNumber)
	if response != nil {
		metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationGet, response.StatusCode, time.Since(start), getRateLimitMetrics(response.Rate))
	}
	if err != nil {
		if response != nil && response.StatusCode == http.StatusNotFound {
			return scms.FindOpenResult{}, nil
		}
		return scms.FindOpenResult{}, fmt.Errorf("failed to confirm missing pull request %d: %w", prNumber, err)
	}
	if known != nil && known.GetState() == pullRequestStateOpen && known.GetBase().GetRef() == pullRequest.Spec.TargetBranch && isOurs(known) {
		return toFindOpenResult(known), nil
	}
	return scms.FindOpenResult{}, nil
}

// listOpenMatching pages through the pull request list for opts and returns the first one for which match is true.
func (pr *PullRequest) listOpenMatching(ctx context.Context, gitRepo *v1alpha1.GitRepository, opts *github.PullRequestListOptions, match func(*github.PullRequest) bool) (*github.PullRequest, bool, error) {
	logger := log.FromContext(ctx)
	for {
		start := time.Now()
		pullRequests, response, err := pr.client.PullRequests.List(ctx, gitRepo.Spec.GitHub.Owner, gitRepo.Spec.GitHub.Name, opts)
		if response != nil {
			metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationList, response.StatusCode, time.Since(start), getRateLimitMetrics(response.Rate))
		}
		if err != nil {
			return nil, false, fmt.Errorf("failed to list pull requests: %w", err)
		}
		logger.Info("github rate limit",
			"limit", response.Rate.Limit,
			"remaining", response.Rate.Remaining,
			"reset", response.Rate.Reset,
			"url", response.Request.URL)
		logger.V(4).Info("github response status",
			"status", response.Status)

		for _, candidate := range pullRequests {
			if match(candidate) {
				return candidate, true, nil
			}
		}
		if response.NextPage == 0 {
			return nil, false, nil
		}
		opts.Page = response.NextPage
	}
}

// isSameRepositoryHead reports whether candidate comes from branch source of the repository it targets, as opposed to
// a same-named branch on another fork. Repositories are compared by ID, which survives a rename or transfer; the full
// name is only a fallback for payloads without IDs.
func isSameRepositoryHead(candidate *github.PullRequest, source, fullName string) bool {
	head := candidate.GetHead()
	if head.GetRef() != source {
		return false
	}
	headRepo := head.GetRepo() // nil when the head fork was deleted
	if headRepo == nil {
		return false
	}
	baseRepo := candidate.GetBase().GetRepo()
	if headRepo.GetID() != 0 && baseRepo.GetID() != 0 {
		return headRepo.GetID() == baseRepo.GetID()
	}
	return strings.EqualFold(headRepo.GetFullName(), fullName)
}

func toFindOpenResult(candidate *github.PullRequest) scms.FindOpenResult {
	if candidate == nil {
		return scms.FindOpenResult{}
	}
	scmLabels := make([]string, 0, len(candidate.Labels))
	for _, label := range candidate.Labels {
		if label != nil && label.Name != "" {
			scmLabels = append(scmLabels, label.Name)
		}
	}
	return scms.FindOpenResult{
		Found:          true,
		ID:             strconv.Itoa(candidate.GetNumber()),
		CreationTime:   candidate.GetCreatedAt().Time,
		SCMLabels:      scmLabels,
		LabelsReported: true,
	}
}

// Get fetches a pull request by status.id.
func (pr *PullRequest) Get(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.GetPullRequestResult, error) {
	logger := log.FromContext(ctx)
	logger.V(4).Info("Getting pull request by ID")

	prNumber, err := strconv.Atoi(pullRequest.Status.ID)
	if err != nil {
		return scms.GetPullRequestResult{}, fmt.Errorf("failed to convert PR number to int: %w", err)
	}

	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, client.ObjectKey{Namespace: pullRequest.Namespace, Name: pullRequest.Spec.RepositoryReference.Name})
	if err != nil || gitRepo == nil {
		return scms.GetPullRequestResult{}, fmt.Errorf("failed to get GitRepository: %w", err)
	}

	start := time.Now()
	githubPR, response, err := pr.client.PullRequests.Get(ctx, gitRepo.Spec.GitHub.Owner, gitRepo.Spec.GitHub.Name, prNumber)
	if response != nil {
		metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationGet, response.StatusCode, time.Since(start), getRateLimitMetrics(response.Rate))
	}
	if err != nil {
		if response != nil && response.StatusCode == http.StatusNotFound {
			return scms.GetPullRequestResult{}, nil
		}
		return scms.GetPullRequestResult{}, fmt.Errorf("failed to get pull request: %w", err)
	}
	if githubPR == nil {
		return scms.GetPullRequestResult{}, nil
	}

	result := scms.GetPullRequestResult{Found: true}
	if githubPR.GetMerged() {
		result.State = v1alpha1.PullRequestMerged
		result.MergedTargetSHA = githubPR.GetMergeCommitSHA()
		if githubPR.MergedAt != nil {
			result.MergedAt = githubPR.MergedAt.Time
		}
		return result, nil
	}
	if githubPR.GetState() == "closed" {
		result.State = v1alpha1.PullRequestClosed
		return result, nil
	}
	result.State = v1alpha1.PullRequestOpen
	return result, nil
}

// GetUrl returns the URL of the pull request.
func (pr *PullRequest) GetUrl(ctx context.Context, pullRequest v1alpha1.PullRequest) (string, error) {
	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, client.ObjectKey{Namespace: pullRequest.Namespace, Name: pullRequest.Spec.RepositoryReference.Name})
	if err != nil || gitRepo == nil {
		return "", fmt.Errorf("failed to get GitRepository: %w", err)
	}

	prNumber, err := strconv.Atoi(pullRequest.Status.ID)
	if err != nil {
		return "", fmt.Errorf("failed to convert PR number to int when generating pull request url: %w", err)
	}

	baseURL, err := url.Parse(pr.client.BaseURL())
	if err != nil {
		return "", fmt.Errorf("failed to parse GitHub base URL: %w", err)
	}

	if baseURL.Host == "api.github.com" {
		return fmt.Sprintf("%s/%s/%s/pull/%d", "https://github.com", gitRepo.Spec.GitHub.Owner, gitRepo.Spec.GitHub.Name, prNumber), nil
	}

	return fmt.Sprintf("https://%s/%s/%s/pull/%d", baseURL.Host, gitRepo.Spec.GitHub.Owner, gitRepo.Spec.GitHub.Name, prNumber), nil
}

// AddLabels adds labels to a pull request on GitHub, creating missing repository labels first.
func (pr *PullRequest) AddLabels(ctx context.Context, pullRequest v1alpha1.PullRequest, labels []string) error {
	logger := log.FromContext(ctx)

	prNumber, err := strconv.Atoi(pullRequest.Status.ID)
	if err != nil {
		return fmt.Errorf("failed to convert PR number to int: %w", err)
	}

	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, client.ObjectKey{Namespace: pullRequest.Namespace, Name: pullRequest.Spec.RepositoryReference.Name})
	if err != nil {
		return fmt.Errorf("failed to get GitRepository: %w", err)
	}

	if err := pr.ensureRepositoryLabels(ctx, gitRepo, labels); err != nil {
		return err
	}

	start := time.Now()
	_, response, err := pr.client.Issues.AddLabelsToIssue(ctx, gitRepo.Spec.GitHub.Owner, gitRepo.Spec.GitHub.Name, prNumber, labels)
	if response != nil {
		metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationAddLabels, response.StatusCode, time.Since(start), getRateLimitMetrics(response.Rate))
	}
	if err != nil {
		return fmt.Errorf("failed to add labels to pull request: %w", err)
	}
	logger.V(4).Info("added labels to github pull request", "labels", labels)

	return nil
}

func (pr *PullRequest) ensureRepositoryLabels(ctx context.Context, gitRepo *v1alpha1.GitRepository, labelNames []string) error {
	owner := gitRepo.Spec.GitHub.Owner
	repo := gitRepo.Spec.GitHub.Name

	existing := make(map[string]struct{}, len(labelNames))
	err := pr.eachRepositoryLabel(ctx, gitRepo, owner, repo, func(label *github.Label) bool {
		existing[label.GetName()] = struct{}{}
		return false
	})
	if err != nil {
		return err
	}

	for _, name := range labelNames {
		if _, ok := existing[name]; ok {
			continue
		}

		if err := pr.createRepositoryLabel(ctx, gitRepo, owner, repo, name); err != nil {
			return err
		}
		existing[name] = struct{}{}
	}

	return nil
}

func (pr *PullRequest) createRepositoryLabel(ctx context.Context, gitRepo *v1alpha1.GitRepository, owner, repo, name string) error {
	start := time.Now()
	_, response, err := pr.client.Issues.CreateLabel(ctx, owner, repo, github.CreateIssueLabelRequest{
		Name:  name,
		Color: new(scms.AutoCreatedLabelColor),
	})
	if response != nil {
		metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationCreateLabel, response.StatusCode, time.Since(start), getRateLimitMetrics(response.Rate))
	}
	if err == nil {
		return nil
	}
	// GitHub returns 422 for "label already exists" (create race) and for real validation
	// failures. Re-list and only treat 422 as success when the label is actually present.
	if response != nil && response.StatusCode == http.StatusUnprocessableEntity {
		exists, err := pr.repositoryHasLabel(ctx, gitRepo, owner, repo, name)
		if err != nil {
			return err
		}
		if exists {
			return nil
		}
	}
	return fmt.Errorf("failed to create repository label %q: %w", name, err)
}

func (pr *PullRequest) repositoryHasLabel(ctx context.Context, gitRepo *v1alpha1.GitRepository, owner, repo, name string) (bool, error) {
	found := false
	err := pr.eachRepositoryLabel(ctx, gitRepo, owner, repo, func(label *github.Label) bool {
		if label.GetName() == name {
			found = true
			return true
		}
		return false
	})
	return found, err
}

// eachRepositoryLabel pages through repository labels. visit returning true stops before the next page.
// Every HTTP response, including failures, is recorded so list traffic updates scm_calls_total and the rate-limit gauges.
func (pr *PullRequest) eachRepositoryLabel(ctx context.Context, gitRepo *v1alpha1.GitRepository, owner, repo string, visit func(*github.Label) bool) error {
	opts := &github.ListOptions{PerPage: 100}
	for {
		start := time.Now()
		labels, response, err := pr.client.Issues.ListLabels(ctx, owner, repo, opts)
		if response != nil {
			metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationListLabels, response.StatusCode, time.Since(start), getRateLimitMetrics(response.Rate))
		}
		if err != nil {
			return fmt.Errorf("failed to list repository labels: %w", err)
		}
		if slices.ContainsFunc(labels, visit) {
			return nil
		}
		if response == nil || response.NextPage == 0 {
			return nil
		}
		opts.Page = response.NextPage
	}
}

// RemoveLabels removes labels from a pull request on GitHub.
func (pr *PullRequest) RemoveLabels(ctx context.Context, pullRequest v1alpha1.PullRequest, labels []string) error {
	logger := log.FromContext(ctx)

	prNumber, err := strconv.Atoi(pullRequest.Status.ID)
	if err != nil {
		return fmt.Errorf("failed to convert PR number to int: %w", err)
	}

	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, client.ObjectKey{Namespace: pullRequest.Namespace, Name: pullRequest.Spec.RepositoryReference.Name})
	if err != nil {
		return fmt.Errorf("failed to get GitRepository: %w", err)
	}

	for _, label := range labels {
		start := time.Now()
		response, err := pr.client.Issues.RemoveLabelForIssue(ctx, gitRepo.Spec.GitHub.Owner, gitRepo.Spec.GitHub.Name, prNumber, label)
		if response != nil {
			metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationRemoveLabels, response.StatusCode, time.Since(start), getRateLimitMetrics(response.Rate))
		}
		if err != nil {
			if response != nil && response.StatusCode == http.StatusNotFound {
				continue
			}
			return fmt.Errorf("failed to remove label %q from pull request: %w", label, err)
		}
	}
	logger.V(4).Info("removed labels from github pull request", "labels", labels)

	return nil
}
