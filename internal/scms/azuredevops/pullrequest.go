package azuredevops

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/microsoft/azure-devops-go-api/azuredevops/v7"
	"github.com/microsoft/azure-devops-go-api/azuredevops/v7/core"
	"github.com/microsoft/azure-devops-go-api/azuredevops/v7/git"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/metrics"
	"github.com/argoproj-labs/gitops-promoter/internal/scms"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

const (
	// completionTimeout bounds how long Merge waits for Azure DevOps to complete a pull request.
	completionTimeout      = 30 * time.Second
	completionPollInterval = time.Second
)

// azdoPullRequestGetter is the Azure DevOps git API surface used to wait for a pull request to complete.
type azdoPullRequestGetter interface {
	GetPullRequestById(context.Context, git.GetPullRequestByIdArgs) (*git.GitPullRequest, error)
}

// PullRequest implements the scms.PullRequestProvider interface for Azure DevOps.
type PullRequest struct {
	client      *azuredevops.Connection
	k8sClient   client.Client
	settingsMgr *settings.Manager
}

var _ scms.PullRequestProvider = &PullRequest{}

// NewAzdoPullRequestProvider creates a new instance of PullRequest for Azure DevOps.
func NewAzdoPullRequestProvider(k8sClient client.Client, settingsMgr *settings.Manager, secret v1.Secret, scmProvider v1alpha1.GenericScmProvider, org string) (*PullRequest, error) {
	prClient, _, err := GetClient(context.Background(), scmProvider, secret, org)
	if err != nil {
		return nil, err
	}

	return &PullRequest{
		client:      prClient,
		k8sClient:   k8sClient,
		settingsMgr: settingsMgr,
	}, nil
}

// Create creates a new pull request with the specified title, head, base, and description.
func (pr *PullRequest) Create(ctx context.Context, title, head, base, description string, pullRequest v1alpha1.PullRequest) (string, error) {
	logger := log.FromContext(ctx)
	logger.Info("Creating Pull Request in Azure DevOps")

	if title == "" {
		return "", errors.New("title is required for pull request creation")
	}

	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, client.ObjectKey{Namespace: pullRequest.Namespace, Name: pullRequest.Spec.RepositoryReference.Name})
	if err != nil {
		return "", fmt.Errorf("failed to get GitRepository: %w", err)
	}

	// Get Git client
	gitClient, err := git.NewClient(ctx, pr.client)
	if err != nil {
		return "", fmt.Errorf("failed to create Git client: %w", err)
	}

	sourceRef, targetRef, err := getFormattedRefs(head, base)
	if err != nil {
		return "", fmt.Errorf("failed to validate branch reference: %w", err)
	}

	// Create Git pull request
	gitPullRequest := git.GitPullRequest{
		Title:         &title,
		Description:   &description,
		SourceRefName: &sourceRef,
		TargetRefName: &targetRef,
	}

	start := time.Now()
	createdPR, err := gitClient.CreatePullRequest(ctx, git.CreatePullRequestArgs{
		GitPullRequestToCreate: &gitPullRequest,
		RepositoryId:           &gitRepo.Spec.AzureDevOps.Name,
		Project:                &gitRepo.Spec.AzureDevOps.Project,
	})

	// Record metrics and handle response
	statusCode := 201 // Created status as per Azure DevOps API
	if err != nil {
		statusCode = 500
		metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationCreate, statusCode, time.Since(start), nil)
		return "", fmt.Errorf("failed to create pull request: %w", err)
	}

	metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationCreate, statusCode, time.Since(start), nil)

	logger.Info("Azure DevOps pull request created successfully", "prId", *createdPR.PullRequestId)

	return strconv.Itoa(*createdPR.PullRequestId), nil
}

// Update updates an existing pull request with the specified title and description.
func (pr *PullRequest) Update(ctx context.Context, title, description string, pullRequest v1alpha1.PullRequest) error {
	logger := log.FromContext(ctx)
	logger.Info("Updating Pull Request in Azure DevOps")

	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, client.ObjectKey{Namespace: pullRequest.Namespace, Name: pullRequest.Spec.RepositoryReference.Name})
	if err != nil {
		return fmt.Errorf("failed to get GitRepository: %w", err)
	}

	prId, err := strconv.Atoi(pullRequest.Status.ID)
	if err != nil {
		return fmt.Errorf("failed to convert PR ID to int: %w", err)
	}

	// Get Git client
	gitClient, err := git.NewClient(ctx, pr.client)
	if err != nil {
		return fmt.Errorf("failed to create Git client: %w", err)
	}

	// Update Git pull request
	gitPullRequest := git.GitPullRequest{
		Title:       &title,
		Description: &description,
	}

	start := time.Now()
	_, err = gitClient.UpdatePullRequest(ctx, git.UpdatePullRequestArgs{
		GitPullRequestToUpdate: &gitPullRequest,
		RepositoryId:           &gitRepo.Spec.AzureDevOps.Name,
		PullRequestId:          &prId,
		Project:                &gitRepo.Spec.AzureDevOps.Project,
	})

	// Record metrics and handle response
	statusCode := 200
	if err != nil {
		statusCode = 500
		metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationUpdate, statusCode, time.Since(start), nil)
		return fmt.Errorf("failed to update pull request: %w", err)
	}

	metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationUpdate, statusCode, time.Since(start), nil)

	logger.V(4).Info("Azure DevOps pull request updated successfully", "prId", prId)

	return nil
}

// Close closes an existing pull request.
func (pr *PullRequest) Close(ctx context.Context, pullRequest v1alpha1.PullRequest) error {
	logger := log.FromContext(ctx)
	logger.Info("Closing Pull Request in Azure DevOps")

	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, client.ObjectKey{Namespace: pullRequest.Namespace, Name: pullRequest.Spec.RepositoryReference.Name})
	if err != nil {
		return fmt.Errorf("failed to get GitRepository: %w", err)
	}

	prId, err := strconv.Atoi(pullRequest.Status.ID)
	if err != nil {
		return fmt.Errorf("failed to convert PR ID to int: %w", err)
	}

	// Get Git client
	gitClient, err := git.NewClient(ctx, pr.client)
	if err != nil {
		return fmt.Errorf("failed to create Git client: %w", err)
	}

	// Close pull request by setting status to abandoned
	status := git.PullRequestStatusValues.Abandoned
	gitPullRequest := git.GitPullRequest{
		Status: &status,
	}

	start := time.Now()
	_, err = gitClient.UpdatePullRequest(ctx, git.UpdatePullRequestArgs{
		GitPullRequestToUpdate: &gitPullRequest,
		RepositoryId:           &gitRepo.Spec.AzureDevOps.Name,
		PullRequestId:          &prId,
		Project:                &gitRepo.Spec.AzureDevOps.Project,
	})

	// Record metrics and handle response
	statusCode := 200
	if err != nil {
		statusCode = 500
		metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationClose, statusCode, time.Since(start), nil)
		return fmt.Errorf("failed to close pull request: %w", err)
	}

	metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationClose, statusCode, time.Since(start), nil)

	logger.V(4).Info("Azure DevOps pull request closed successfully", "prId", prId)

	return nil
}

// Merge merges an existing pull request with the specified commit message.
func (pr *PullRequest) Merge(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.MergeResult, error) {
	logger := log.FromContext(ctx)
	logger.Info("Merging Pull Request in Azure DevOps")

	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, client.ObjectKey{Namespace: pullRequest.Namespace, Name: pullRequest.Spec.RepositoryReference.Name})
	if err != nil {
		return scms.MergeResult{}, fmt.Errorf("failed to get GitRepository: %w", err)
	}

	prId, err := strconv.Atoi(pullRequest.Status.ID)
	if err != nil {
		return scms.MergeResult{}, fmt.Errorf("failed to convert PR ID to int: %w", err)
	}

	// Get Git client
	gitClient, err := git.NewClient(ctx, pr.client)
	if err != nil {
		return scms.MergeResult{}, fmt.Errorf("failed to create Git client: %w", err)
	}

	// Complete the pull request (merge it) using Azure DevOps completion API
	completionOptions := git.GitPullRequestCompletionOptions{
		MergeCommitMessage: &pullRequest.Spec.Commit.Message,
		DeleteSourceBranch: &[]bool{false}[0], // Keep source branch by default
	}
	switch {
	case pullRequest.Spec.Merge.IsSquash():
		completionOptions.MergeStrategy = &git.GitPullRequestMergeStrategyValues.Squash
	case pullRequest.Spec.Merge.IsMerge():
		completionOptions.MergeStrategy = &git.GitPullRequestMergeStrategyValues.NoFastForward
	default:
		// Method unset: keep the repository's default merge strategy.
	}

	// Set merge status to completed
	status := git.PullRequestStatusValues.Completed
	gitPullRequest := git.GitPullRequest{
		Status:                &status,
		CompletionOptions:     &completionOptions,
		LastMergeSourceCommit: &git.GitCommitRef{CommitId: &pullRequest.Spec.MergeSha},
	}

	start := time.Now()
	_, err = gitClient.UpdatePullRequest(ctx, git.UpdatePullRequestArgs{
		GitPullRequestToUpdate: &gitPullRequest,
		RepositoryId:           &gitRepo.Spec.AzureDevOps.Name,
		PullRequestId:          &prId,
		Project:                &gitRepo.Spec.AzureDevOps.Project,
	})

	// Record metrics and handle response
	statusCode := 200
	if err != nil {
		statusCode = 500
		metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationMerge, statusCode, time.Since(start), nil)
		return scms.MergeResult{}, fmt.Errorf("failed to complete pull request: %w", err)
	}

	metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationMerge, statusCode, time.Since(start), nil)

	// Azure DevOps completes a pull request asynchronously, and silently drops a completion request that arrives
	// before the merge preview is ready. Wait for the merge to land; if it does not, the error makes the controller
	// retry and request completion again.
	mergedSha, err := waitForCompletion(ctx, gitClient, gitRepo, prId, completionTimeout, completionPollInterval)
	if err != nil {
		return scms.MergeResult{}, err
	}

	logger.V(4).Info("Azure DevOps pull request merged successfully", "prId", prId)

	return scms.MergeResult{CommitSHA: mergedSha}, nil
}

// waitForCompletion polls the pull request until Azure DevOps reports it completed, and returns the merge commit
// that landed on the target branch.
func waitForCompletion(ctx context.Context, gitClient azdoPullRequestGetter, gitRepo *v1alpha1.GitRepository, prID int, timeout, interval time.Duration) (string, error) {
	var last *git.GitPullRequest
	err := wait.PollUntilContextTimeout(ctx, interval, timeout, true, func(ctx context.Context) (bool, error) {
		start := time.Now()
		adoPR, err := gitClient.GetPullRequestById(ctx, git.GetPullRequestByIdArgs{
			PullRequestId: &prID,
			Project:       &gitRepo.Spec.AzureDevOps.Project,
		})
		statusCode := http.StatusOK
		if err != nil {
			statusCode = http.StatusInternalServerError
		}
		// A request cut off by the end of the wait is not an SCM failure.
		if ctx.Err() == nil {
			metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationGet, statusCode, time.Since(start), nil)
		}
		if err != nil {
			return false, fmt.Errorf("failed to get pull request %d after requesting completion: %w", prID, err)
		}
		if adoPR == nil || adoPR.Status == nil {
			return false, nil
		}
		last = adoPR
		switch *adoPR.Status {
		case git.PullRequestStatusValues.Completed:
			return true, nil
		case git.PullRequestStatusValues.Abandoned:
			return false, fmt.Errorf("pull request %d was abandoned while waiting for it to complete", prID)
		default:
		}
		if message := ptr.Deref(adoPR.MergeFailureMessage, ""); message != "" {
			return false, fmt.Errorf("pull request %d could not be completed: %s", prID, message)
		}
		return false, nil
	})
	if err != nil {
		if wait.Interrupted(err) && ctx.Err() == nil {
			mergeStatus := git.PullRequestAsyncStatus("")
			if last != nil {
				mergeStatus = ptr.Deref(last.MergeStatus, "")
			}
			return "", fmt.Errorf("pull request %d was not completed within %s of the completion request (mergeStatus %q)", prID, timeout, mergeStatus)
		}
		return "", err //nolint:wrapcheck // errors from the condition are already wrapped
	}
	if last == nil || last.LastMergeCommit == nil {
		return "", nil
	}
	return ptr.Deref(last.LastMergeCommit.CommitId, ""), nil
}

// FindOpen checks if a pull request is open and returns its status.
func (pr *PullRequest) FindOpen(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.FindOpenResult, error) {
	logger := log.FromContext(ctx)
	logger.V(4).Info("Finding Open Pull Request in Azure DevOps")

	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, client.ObjectKey{Namespace: pullRequest.Namespace, Name: pullRequest.Spec.RepositoryReference.Name})
	if err != nil {
		return scms.FindOpenResult{}, fmt.Errorf("failed to get GitRepository: %w", err)
	}

	// Get Git client
	gitClient, err := git.NewClient(ctx, pr.client)
	if err != nil {
		return scms.FindOpenResult{}, fmt.Errorf("failed to create Git client: %w", err)
	}

	// Ensure branch names are in correct format for Azure DevOps
	sourceRef := ensureRefsFormat(pullRequest.Spec.SourceBranch)
	targetRef := ensureRefsFormat(pullRequest.Spec.TargetBranch)

	// Search for open pull requests with matching source and target branches
	searchCriteria := git.GitPullRequestSearchCriteria{
		Status:        &git.PullRequestStatusValues.Active,
		SourceRefName: &sourceRef,
		TargetRefName: &targetRef,
	}

	start := time.Now()
	pullRequests, err := gitClient.GetPullRequests(ctx, git.GetPullRequestsArgs{
		RepositoryId:   &gitRepo.Spec.AzureDevOps.Name,
		Project:        &gitRepo.Spec.AzureDevOps.Project,
		SearchCriteria: &searchCriteria,
	})

	// Record metrics and handle response
	statusCode := 200
	if err != nil {
		statusCode = 500
		metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationList, statusCode, time.Since(start), nil)
		return scms.FindOpenResult{}, fmt.Errorf("failed to search pull requests: %w", err)
	}

	metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationList, statusCode, time.Since(start), nil)

	if len(*pullRequests) > 0 {
		firstPR := (*pullRequests)[0]

		// Generate URL directly since pullRequest.Status.ID is not set yet
		url, err := pr.generatePullRequestUrl(ctx, pullRequest, *firstPR.PullRequestId)
		if err != nil {
			return scms.FindOpenResult{}, fmt.Errorf("failed to generate pull request URL: %w", err)
		}

		prStatus := v1alpha1.PullRequestCommonStatus{
			ID:             strconv.Itoa(*firstPR.PullRequestId),
			State:          mapAzureDevOpsPRStatusToState(*firstPR.Status),
			PRCreationTime: metav1.Time{Time: firstPR.CreationDate.Time},
			Url:            url,
		}
		// GetPullRequests list responses do not include pull request labels, so drift
		// repair from FindOpen is not possible; label sync still uses AddLabels/RemoveLabels.
		return scms.FindOpenResult{
			Found:          true,
			ID:             prStatus.ID,
			CreationTime:   prStatus.PRCreationTime.Time,
			LabelsReported: false,
		}, nil
	}

	return scms.FindOpenResult{}, nil
}

// Get fetches a pull request by status.id.
func (pr *PullRequest) Get(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.GetPullRequestResult, error) {
	logger := log.FromContext(ctx)
	logger.V(4).Info("Getting pull request by ID in Azure DevOps")

	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, client.ObjectKey{Namespace: pullRequest.Namespace, Name: pullRequest.Spec.RepositoryReference.Name})
	if err != nil {
		return scms.GetPullRequestResult{}, fmt.Errorf("failed to get GitRepository: %w", err)
	}

	prID, err := strconv.Atoi(pullRequest.Status.ID)
	if err != nil {
		return scms.GetPullRequestResult{}, fmt.Errorf("failed to convert PR ID to int: %w", err)
	}

	gitClient, err := git.NewClient(ctx, pr.client)
	if err != nil {
		return scms.GetPullRequestResult{}, fmt.Errorf("failed to create Git client: %w", err)
	}

	start := time.Now()
	adoPR, err := gitClient.GetPullRequestById(ctx, git.GetPullRequestByIdArgs{
		PullRequestId: &prID,
		Project:       &gitRepo.Spec.AzureDevOps.Project,
	})
	statusCode := http.StatusOK
	if err != nil {
		if isAzureDevOpsNotFound(err) {
			metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationGet, http.StatusNotFound, time.Since(start), nil)
			return scms.GetPullRequestResult{}, nil
		}
		statusCode = http.StatusInternalServerError
		metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationGet, statusCode, time.Since(start), nil)
		return scms.GetPullRequestResult{}, fmt.Errorf("failed to get pull request: %w", err)
	}
	metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationGet, statusCode, time.Since(start), nil)

	if adoPR == nil {
		return scms.GetPullRequestResult{}, nil
	}

	result := scms.GetPullRequestResult{Found: true, State: mapAzureDevOpsPRStatusToState(*adoPR.Status)}
	if result.State == v1alpha1.PullRequestMerged && adoPR.LastMergeCommit != nil && adoPR.LastMergeCommit.CommitId != nil {
		result.MergedTargetSHA = *adoPR.LastMergeCommit.CommitId
	}
	if adoPR.ClosedDate != nil {
		result.MergedAt = adoPR.ClosedDate.Time
	}
	logger.V(4).Info("Azure DevOps pull request fetched", "prId", prID, "state", result.State)
	return result, nil
}

// GetUrl returns the URL of the pull request.
func (pr *PullRequest) GetUrl(ctx context.Context, pullRequest v1alpha1.PullRequest) (string, error) {
	prId, err := strconv.Atoi(pullRequest.Status.ID)
	if err != nil {
		return "", fmt.Errorf("failed to convert PR ID to int when generating pull request url: %w", err)
	}

	return pr.generatePullRequestUrl(ctx, pullRequest, prId)
}

// generatePullRequestUrl generates a pull request URL for the given repository and PR ID
func (pr *PullRequest) generatePullRequestUrl(ctx context.Context, prObj v1alpha1.PullRequest, prId int) (string, error) {
	// Get the SCM provider to determine the domain
	// Convert ScmProviderObjectReference to ObjectReference
	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, client.ObjectKey{Namespace: prObj.Namespace, Name: prObj.Spec.RepositoryReference.Name})
	if err != nil {
		return "", fmt.Errorf("failed to get GitRepository: %w", err)
	}
	// Only the provider's spec is needed. Resolving the Secret too would need the controller namespace, which a
	// ClusterScmProvider's Secret lives in and this provider doesn't know.
	scmProvider, err := utils.GetScmProviderFromGitRepository(ctx, pr.k8sClient, pr.settingsMgr, gitRepo, &prObj)
	if err != nil {
		return "", fmt.Errorf("failed to get SCM provider: %w", err)
	}

	var baseUrl string
	if scmProvider.GetSpec().AzureDevOps.Domain != "" {
		baseUrl = fmt.Sprintf("https://%s/%s/%s/_git/%s/pullrequest/%d",
			scmProvider.GetSpec().AzureDevOps.Domain,
			scmProvider.GetSpec().AzureDevOps.Organization,
			gitRepo.Spec.AzureDevOps.Project,
			gitRepo.Spec.AzureDevOps.Name,
			prId)
	} else {
		baseUrl = fmt.Sprintf("https://dev.azure.com/%s/%s/_git/%s/pullrequest/%d",
			scmProvider.GetSpec().AzureDevOps.Organization,
			gitRepo.Spec.AzureDevOps.Project,
			gitRepo.Spec.AzureDevOps.Name,
			prId)
	}

	return baseUrl, nil
}

// AddLabels adds labels to a pull request on Azure DevOps, creating missing pull request labels when needed.
func (pr *PullRequest) AddLabels(ctx context.Context, pullRequest v1alpha1.PullRequest, labelNames []string) error {
	prID, err := strconv.Atoi(pullRequest.Status.ID)
	if err != nil {
		return fmt.Errorf("failed to convert PR ID to int: %w", err)
	}

	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, client.ObjectKey{Namespace: pullRequest.Namespace, Name: pullRequest.Spec.RepositoryReference.Name})
	if err != nil {
		return fmt.Errorf("failed to get GitRepository: %w", err)
	}

	gitClient, err := git.NewClient(ctx, pr.client)
	if err != nil {
		return fmt.Errorf("failed to create Git client: %w", err)
	}

	pullRequestID := prID
	for _, name := range labelNames {
		start := time.Now()
		_, err := gitClient.CreatePullRequestLabel(ctx, git.CreatePullRequestLabelArgs{
			Label: &core.WebApiCreateTagRequestData{
				Name: &name,
			},
			PullRequestId: &pullRequestID,
			Project:       &gitRepo.Spec.AzureDevOps.Project,
			RepositoryId:  &gitRepo.Spec.AzureDevOps.Name,
		})
		statusCode := http.StatusOK
		if sc, ok := azureDevOpsHTTPStatusCode(err); ok {
			statusCode = sc
		} else if err != nil {
			statusCode = http.StatusInternalServerError
		}
		metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationAddLabels, statusCode, time.Since(start), nil)
		if err != nil {
			return fmt.Errorf("failed to add label %q to pull request: %w", name, err)
		}
	}

	return nil
}

// RemoveLabels removes labels from a pull request on Azure DevOps.
func (pr *PullRequest) RemoveLabels(ctx context.Context, pullRequest v1alpha1.PullRequest, labelNames []string) error {
	prID, err := strconv.Atoi(pullRequest.Status.ID)
	if err != nil {
		return fmt.Errorf("failed to convert PR ID to int: %w", err)
	}

	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, client.ObjectKey{Namespace: pullRequest.Namespace, Name: pullRequest.Spec.RepositoryReference.Name})
	if err != nil {
		return fmt.Errorf("failed to get GitRepository: %w", err)
	}

	gitClient, err := git.NewClient(ctx, pr.client)
	if err != nil {
		return fmt.Errorf("failed to create Git client: %w", err)
	}

	pullRequestID := prID
	for _, name := range labelNames {
		start := time.Now()
		err := gitClient.DeletePullRequestLabels(ctx, git.DeletePullRequestLabelsArgs{
			LabelIdOrName: &name,
			PullRequestId: &pullRequestID,
			Project:       &gitRepo.Spec.AzureDevOps.Project,
			RepositoryId:  &gitRepo.Spec.AzureDevOps.Name,
		})
		statusCode := http.StatusOK
		if sc, ok := azureDevOpsHTTPStatusCode(err); ok {
			statusCode = sc
		} else if err != nil {
			statusCode = http.StatusInternalServerError
		}
		metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationRemoveLabels, statusCode, time.Since(start), nil)
		if err != nil {
			if isAzureDevOpsNotFound(err) {
				continue
			}
			return fmt.Errorf("failed to remove label %q from pull request: %w", name, err)
		}
	}

	return nil
}

// mapAzureDevOpsPRStatusToState maps Azure DevOps PullRequestStatus to GitOps Promoter PullRequestState
func mapAzureDevOpsPRStatusToState(status git.PullRequestStatus) v1alpha1.PullRequestState {
	switch status { //revive:disable
	case git.PullRequestStatusValues.Active:
		return v1alpha1.PullRequestOpen
	case git.PullRequestStatusValues.Completed:
		return v1alpha1.PullRequestMerged
	case git.PullRequestStatusValues.Abandoned:
		return v1alpha1.PullRequestClosed
	default:
		return v1alpha1.PullRequestOpen
	}
}

// ensureRefsFormat ensures branch names are in the correct Azure DevOps refs format
func ensureRefsFormat(branchName string) string {
	if branchName == "" {
		return branchName
	}
	// If it already starts with refs/, use as-is
	if len(branchName) >= 5 && branchName[:5] == "refs/" {
		return branchName
	}
	// Otherwise, add refs/heads/ prefix
	return "refs/heads/" + branchName
}

// Get and validate required branch for pull request creation
func getFormattedRefs(head, base string) (string, string, error) {
	sourceRef := ensureRefsFormat(head)
	targetRef := ensureRefsFormat(base)

	if sourceRef == "" || targetRef == "" {
		return "", "", errors.New("source and target branches are required for pull request creation")
	}

	return sourceRef, targetRef, nil
}
