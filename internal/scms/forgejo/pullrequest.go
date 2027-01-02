package forgejo

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"time"

	forgejo "codeberg.org/mvdkleijn/forgejo-sdk/forgejo/v2"
	k8sV1 "k8s.io/api/core/v1"
	k8sClient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/metrics"
	"github.com/argoproj-labs/gitops-promoter/internal/scms"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

// PullRequest implements the scms.PullRequestProvider interface for Forgejo.
type PullRequest struct {
	foregejoClient *forgejo.Client
	k8sClient      k8sClient.Client
	domain         string
}

var _ scms.PullRequestProvider = &PullRequest{}

// NewForgejoPullRequestProvider creates a new instance of PullRequest for Forgejo.
func NewForgejoPullRequestProvider(k8sClient k8sClient.Client, secret k8sV1.Secret, domain string) (*PullRequest, error) {
	client, err := GetClient(domain, secret)
	if err != nil {
		return nil, err
	}

	return &PullRequest{
		foregejoClient: client,
		k8sClient:      k8sClient,
		domain:         domain,
	}, nil
}

// Create creates a new pull request with the specified title, head branch, base branch, and description.
func (pr *PullRequest) Create(ctx context.Context, title, head, base, description string, prObj promoterv1alpha1.PullRequest) (string, error) {
	logger := log.FromContext(ctx)

	repo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, k8sClient.ObjectKey{
		Namespace: prObj.Namespace,
		Name:      prObj.Spec.RepositoryReference.Name,
	})
	if err != nil {
		return "", fmt.Errorf("failed to get git repository from object: %w", err)
	}

	options := forgejo.CreatePullRequestOption{
		Head:  head,
		Base:  base,
		Title: title,
		Body:  description,
	}

	start := time.Now()
	pullRequest, resp, err := pr.foregejoClient.CreatePullRequest(repo.Spec.Forgejo.Owner, repo.Spec.Forgejo.Name, options)
	if resp != nil {
		metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationCreate, resp.StatusCode, time.Since(start), nil)
	}
	if err != nil {
		return "", err //nolint:wrapcheck // Error wrapping handled at top level
	}

	if resp != nil {
		logger.V(4).Info("forgejo response status", "status", resp.Status)
	}
	return strconv.FormatInt(pullRequest.Index, 10), nil
}

// Update updates the title and description of an existing pull request.
func (pr *PullRequest) Update(ctx context.Context, title, description string, prObj promoterv1alpha1.PullRequest) error {
	logger := log.FromContext(ctx)

	prID, err := strconv.ParseInt(prObj.Status.ID, 10, 64)
	if err != nil {
		return fmt.Errorf("failed to convert PR ID %q to int: %w", prObj.Status.ID, err)
	}

	repo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, k8sClient.ObjectKey{
		Namespace: prObj.Namespace,
		Name:      prObj.Spec.RepositoryReference.Name,
	})
	if err != nil {
		return fmt.Errorf("failed to get git repository from object: %w", err)
	}

	options := forgejo.EditPullRequestOption{
		Title: title,
		Body:  description,
	}

	start := time.Now()
	_, resp, err := pr.foregejoClient.EditPullRequest(repo.Spec.Forgejo.Owner, repo.Spec.Forgejo.Name, prID, options)
	if resp != nil {
		metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationUpdate, resp.StatusCode, time.Since(start), nil)
	}
	if err != nil {
		return err //nolint:wrapcheck // Error wrapping handled at top level
	}

	if resp != nil {
		logger.V(4).Info("forgejo response status", "status", resp.Status)
	}
	return nil
}

// Close closes a pull request by changing its state to closed.
func (pr *PullRequest) Close(ctx context.Context, prObj promoterv1alpha1.PullRequest) error {
	logger := log.FromContext(ctx)

	prID, err := strconv.ParseInt(prObj.Status.ID, 10, 64)
	if err != nil {
		return fmt.Errorf("failed to convert PR ID %q to int: %w", prObj.Status.ID, err)
	}

	repo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, k8sClient.ObjectKey{
		Namespace: prObj.Namespace,
		Name:      prObj.Spec.RepositoryReference.Name,
	})
	if err != nil {
		return fmt.Errorf("failed to get git repository from object: %w", err)
	}

	shouldReturn, err := checkOpenPR(ctx, *pr, repo, prID)
	if shouldReturn {
		return err
	}

	state := forgejo.StateClosed
	options := forgejo.EditPullRequestOption{
		State: &state,
	}

	start := time.Now()
	_, resp, err := pr.foregejoClient.EditPullRequest(repo.Spec.Forgejo.Owner, repo.Spec.Forgejo.Name, prID, options)
	if resp != nil {
		metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationClose, resp.StatusCode, time.Since(start), nil)
	}
	if err != nil {
		return err //nolint:wrapcheck // Error wrapping handled at top level
	}

	if resp != nil {
		logger.V(4).Info("forgejo response status", "status", resp.Status)
	}
	return nil
}

// Merge merges a pull request with the specified commit message.
func (pr *PullRequest) Merge(ctx context.Context, prObj promoterv1alpha1.PullRequest) (scms.MergeResult, error) {
	logger := log.FromContext(ctx)

	prID, err := strconv.ParseInt(prObj.Status.ID, 10, 64)
	if err != nil {
		return scms.MergeResult{}, fmt.Errorf("failed to convert PR ID %q to int: %w", prObj.Status.ID, err)
	}

	repo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, k8sClient.ObjectKey{
		Namespace: prObj.Namespace,
		Name:      prObj.Spec.RepositoryReference.Name,
	})
	if err != nil {
		return scms.MergeResult{}, fmt.Errorf("failed to get git repository from object: %w", err)
	}

	shouldReturn, err := checkOpenPR(ctx, *pr, repo, prID)
	if shouldReturn {
		return scms.MergeResult{}, err
	}

	style := forgejo.MergeStyleMerge
	if prObj.Spec.Merge.IsSquash() {
		style = forgejo.MergeStyleSquash
	}

	options := forgejo.MergePullRequestOption{
		Style:        style,
		Message:      prObj.Spec.Commit.Message,
		HeadCommitId: prObj.Spec.MergeSha,
	}

	start := time.Now()
	merged, resp, err := pr.foregejoClient.MergePullRequest(repo.Spec.Forgejo.Owner, repo.Spec.Forgejo.Name, prID, options)
	if resp != nil {
		metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationMerge, resp.StatusCode, time.Since(start), nil)
	}
	if err != nil {
		return scms.MergeResult{}, err //nolint:wrapcheck // Error wrapping handled at top level
	}
	if !merged {
		return scms.MergeResult{}, fmt.Errorf("forgejo refused to merge pull request %d: %s", prID, resp.Status)
	}
	if resp != nil {
		logger.V(4).Info("forgejo response status", "status", resp.Status)
	}
	// Forgejo's merge endpoint returns no body, so the merge commit SHA is left to a Get-by-ID lookup.
	return scms.MergeResult{}, nil
}

// FindOpen checks if a pull request with the specified source and target branches exists and is open.
func (pr *PullRequest) FindOpen(ctx context.Context, pullRequest promoterv1alpha1.PullRequest) (scms.FindOpenResult, error) {
	logger := log.FromContext(ctx)

	repo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, k8sClient.ObjectKey{
		Namespace: pullRequest.Namespace,
		Name:      pullRequest.Spec.RepositoryReference.Name,
	})
	if err != nil {
		return scms.FindOpenResult{}, fmt.Errorf("failed to get git repository from object: %w", err)
	}

	// The list endpoint returns one page, 30 pull requests by default and newest first. Read every page
	// until the branch pair turns up: a repository with many open pull requests (other applications,
	// other environments) would otherwise push this one off the first page, and a miss here is read as
	// merged or closed outside the controller.
	for page := 1; ; page++ {
		options := forgejo.ListPullRequestsOptions{
			ListOptions: forgejo.ListOptions{Page: page, PageSize: pullRequestPageSize},
			State:       forgejo.StateOpen,
		}

		start := time.Now()
		prs, resp, err := pr.foregejoClient.ListRepoPullRequests(repo.Spec.Forgejo.Owner, repo.Spec.Forgejo.Name, options)
		if resp != nil {
			metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationList, resp.StatusCode, time.Since(start), nil)
		}
		if err != nil {
			return scms.FindOpenResult{}, fmt.Errorf("failed to list pull requests (page %d): %w", page, err)
		}
		if resp != nil {
			logger.V(4).Info("forgejo response status", "status", resp.Status, "page", page)
		}

		for _, prItem := range prs {
			if prItem.Head.Name != pullRequest.Spec.SourceBranch ||
				prItem.Base.Name != pullRequest.Spec.TargetBranch {
				continue
			}
			scmLabels := make([]string, 0, len(prItem.Labels))
			for _, label := range prItem.Labels {
				if label != nil {
					scmLabels = append(scmLabels, label.Name)
				}
			}
			return scms.FindOpenResult{
				Found:          true,
				ID:             strconv.FormatInt(prItem.Index, 10),
				CreationTime:   *prItem.Created,
				SCMLabels:      scmLabels,
				LabelsReported: true,
			}, nil
		}

		if !hasNextPullRequestPage(resp, len(prs)) {
			return scms.FindOpenResult{}, nil
		}
		if page >= maxPullRequestPages {
			return scms.FindOpenResult{}, fmt.Errorf("no open pull request from %q to %q in the first %d pages of open pull requests",
				pullRequest.Spec.SourceBranch, pullRequest.Spec.TargetBranch, maxPullRequestPages)
		}
	}
}

const (
	// pullRequestPageSize is the largest page the pull request list endpoint serves by default.
	pullRequestPageSize = 50
	// maxPullRequestPages bounds FindOpen's walk, in case a server keeps reporting a next page. Hitting
	// it is an error, not a miss, because a miss would be read as the pull request having been closed.
	maxPullRequestPages = 200
)

// hasNextPullRequestPage reports whether the list has another page after this one. The pulls endpoint
// sends a Link header when there is more than one page, and the SDK parses it into resp.NextPage; that
// stays right on a server configured to serve smaller pages than pullRequestPageSize. Without a Link
// header, a full page may still be followed by another.
func hasNextPullRequestPage(resp *forgejo.Response, count int) bool {
	if count == 0 {
		return false
	}
	if resp != nil && (resp.FirstPage > 0 || resp.PrevPage > 0 || resp.NextPage > 0 || resp.LastPage > 0) {
		return resp.NextPage > 0
	}
	return count >= pullRequestPageSize
}

// Get fetches a pull request by status.id.
func (pr *PullRequest) Get(ctx context.Context, pullRequest promoterv1alpha1.PullRequest) (scms.GetPullRequestResult, error) {
	logger := log.FromContext(ctx)
	logger.V(4).Info("Getting pull request by ID")

	repo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, k8sClient.ObjectKey{Namespace: pullRequest.Namespace, Name: pullRequest.Spec.RepositoryReference.Name})
	if err != nil {
		return scms.GetPullRequestResult{}, fmt.Errorf("failed to get GitRepository: %w", err)
	}

	prIndex, err := strconv.ParseInt(pullRequest.Status.ID, 10, 64)
	if err != nil {
		return scms.GetPullRequestResult{}, fmt.Errorf("failed to convert PR ID to int: %w", err)
	}

	start := time.Now()
	existingPR, resp, err := pr.foregejoClient.GetPullRequest(repo.Spec.Forgejo.Owner, repo.Spec.Forgejo.Name, prIndex)
	if resp != nil {
		metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationGet, resp.StatusCode, time.Since(start), nil)
	}
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusNotFound {
			return scms.GetPullRequestResult{}, nil
		}
		return scms.GetPullRequestResult{}, fmt.Errorf("failed to get pull request: %w", err)
	}
	return mapForgejoPullRequestToGetResult(existingPR), nil
}

func mapForgejoPullRequestToGetResult(existingPR *forgejo.PullRequest) scms.GetPullRequestResult {
	result := scms.GetPullRequestResult{Found: true}
	if existingPR.HasMerged {
		result.State = promoterv1alpha1.PullRequestMerged
		if existingPR.MergedCommitID != nil {
			result.MergedTargetSHA = *existingPR.MergedCommitID
		}
		if existingPR.Merged != nil {
			result.MergedAt = *existingPR.Merged
		}
		return result
	}
	if existingPR.State == forgejo.StateClosed {
		result.State = promoterv1alpha1.PullRequestClosed
		return result
	}
	result.State = promoterv1alpha1.PullRequestOpen
	return result
}

func checkOpenPR(ctx context.Context, pr PullRequest, repo *promoterv1alpha1.GitRepository, prID int64) (bool, error) {
	logger := log.FromContext(ctx)

	start := time.Now()
	existingPr, resp, err := pr.foregejoClient.GetPullRequest(repo.Spec.Forgejo.Owner, repo.Spec.Forgejo.Name, prID)
	if resp != nil {
		metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationGet, resp.StatusCode, time.Since(start), nil)
	}
	if err != nil {
		return true, fmt.Errorf("failed to get pull request: %w", err)
	}
	if resp != nil {
		logger.V(4).Info("forgejo response status", "status", resp.Status)
	}

	return existingPr.State != forgejo.StateOpen, nil
}

// GetUrl constructs the URL for a pull request based on the provided PullRequest object.
func (pr *PullRequest) GetUrl(ctx context.Context, pullRequest promoterv1alpha1.PullRequest) (string, error) {
	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, k8sClient.ObjectKey{Namespace: pullRequest.Namespace, Name: pullRequest.Spec.RepositoryReference.Name})
	if err != nil {
		return "", fmt.Errorf("failed to get GitRepository: %w", err)
	}

	return fmt.Sprintf("https://%s/%s/%s/pulls/%s", pr.domain, gitRepo.Spec.Forgejo.Owner, gitRepo.Spec.Forgejo.Name, pullRequest.Status.ID), nil
}

// AddLabels adds labels to a pull request on Forgejo, creating missing repository labels first.
func (pr *PullRequest) AddLabels(ctx context.Context, pullRequest promoterv1alpha1.PullRequest, labelNames []string) error {
	repo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, k8sClient.ObjectKey{Namespace: pullRequest.Namespace, Name: pullRequest.Spec.RepositoryReference.Name})
	if err != nil {
		return fmt.Errorf("failed to get GitRepository: %w", err)
	}

	prIndex, err := strconv.ParseInt(pullRequest.Status.ID, 10, 64)
	if err != nil {
		return fmt.Errorf("failed to convert PR ID to int: %w", err)
	}

	labelIDs, err := pr.labelIDsForNames(ctx, repo, repo.Spec.Forgejo.Owner, repo.Spec.Forgejo.Name, labelNames, true)
	if err != nil {
		return err
	}

	start := time.Now()
	_, resp, err := pr.foregejoClient.AddIssueLabels(repo.Spec.Forgejo.Owner, repo.Spec.Forgejo.Name, prIndex, forgejo.IssueLabelsOption{Labels: labelIDs})
	if resp != nil {
		metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationAddLabels, resp.StatusCode, time.Since(start), nil)
	}
	if err != nil {
		return fmt.Errorf("failed to add labels to pull request: %w", err)
	}

	return nil
}

// RemoveLabels removes labels from a pull request on Forgejo.
func (pr *PullRequest) RemoveLabels(ctx context.Context, pullRequest promoterv1alpha1.PullRequest, labelNames []string) error {
	repo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, k8sClient.ObjectKey{Namespace: pullRequest.Namespace, Name: pullRequest.Spec.RepositoryReference.Name})
	if err != nil {
		return fmt.Errorf("failed to get GitRepository: %w", err)
	}

	prIndex, err := strconv.ParseInt(pullRequest.Status.ID, 10, 64)
	if err != nil {
		return fmt.Errorf("failed to convert PR ID to int: %w", err)
	}

	labelIDs, err := pr.labelIDsForNames(ctx, repo, repo.Spec.Forgejo.Owner, repo.Spec.Forgejo.Name, labelNames, false)
	if err != nil {
		return err
	}

	for _, labelID := range labelIDs {
		start := time.Now()
		resp, err := pr.foregejoClient.DeleteIssueLabel(repo.Spec.Forgejo.Owner, repo.Spec.Forgejo.Name, prIndex, labelID)
		if resp != nil {
			metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationRemoveLabels, resp.StatusCode, time.Since(start), nil)
		}
		if err != nil {
			if resp != nil && resp.StatusCode == http.StatusNotFound {
				continue
			}
			return fmt.Errorf("failed to remove label from pull request: %w", err)
		}
	}

	return nil
}

func (pr *PullRequest) labelIDsForNames(ctx context.Context, gitRepo *promoterv1alpha1.GitRepository, owner, repo string, labelNames []string, createMissing bool) ([]int64, error) {
	nameToID, err := pr.repoLabelNameToID(owner, repo)
	if err != nil {
		return nil, err
	}

	ids := make([]int64, 0, len(labelNames))
	for _, name := range labelNames {
		id, ok := nameToID[name]
		if !ok {
			if !createMissing {
				continue
			}
			var createErr error
			id, createErr = pr.createRepoLabelID(ctx, gitRepo, owner, repo, name)
			if createErr != nil {
				return nil, createErr
			}
			nameToID[name] = id
		}
		ids = append(ids, id)
	}

	return ids, nil
}

func (pr *PullRequest) createRepoLabelID(ctx context.Context, gitRepo *promoterv1alpha1.GitRepository, owner, repo, name string) (int64, error) {
	start := time.Now()
	created, resp, err := pr.foregejoClient.CreateLabel(owner, repo, forgejo.CreateLabelOption{
		Name:  name,
		Color: scms.AutoCreatedLabelColor,
	})
	if resp != nil {
		metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationCreateLabel, resp.StatusCode, time.Since(start), nil)
	}
	if err == nil {
		return created.ID, nil
	}
	if resp != nil && resp.StatusCode == http.StatusUnprocessableEntity {
		nameToID, listErr := pr.repoLabelNameToID(owner, repo)
		if listErr != nil {
			return 0, listErr
		}
		if id, ok := nameToID[name]; ok {
			return id, nil
		}
	}
	return 0, fmt.Errorf("failed to create repository label %q: %w", name, err)
}

func (pr *PullRequest) repoLabelNameToID(owner, repo string) (map[string]int64, error) {
	repoLabels, err := pr.listAllRepoLabels(owner, repo)
	if err != nil {
		return nil, err
	}

	nameToID := make(map[string]int64, len(repoLabels))
	for _, label := range repoLabels {
		nameToID[label.Name] = label.ID
	}
	return nameToID, nil
}

// labelPageSize is the largest page the labels endpoint serves.
const labelPageSize = 50

func (pr *PullRequest) listAllRepoLabels(owner, repo string) ([]*forgejo.Label, error) {
	var allLabels []*forgejo.Label
	page := 1
	for {
		repoLabels, resp, err := pr.foregejoClient.ListRepoLabels(owner, repo, forgejo.ListLabelsOptions{
			Page: page, PageSize: labelPageSize,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to list repository labels: %w", err)
		}
		allLabels = append(allLabels, repoLabels...)
		// The labels endpoint sends X-Total-Count but no Link header, so the SDK never learns the last page
		// (resp.LastPage stays 0). A page shorter than the page size is the last one; a Link header, when a
		// server does send one, ends the loop too.
		if len(repoLabels) < labelPageSize || (resp != nil && resp.LastPage > 0 && page >= resp.LastPage) {
			break
		}
		page++
	}
	return allLabels, nil
}
