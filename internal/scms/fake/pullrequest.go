package fake

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/argoproj-labs/gitops-promoter/internal/utils"

	ginkgov2 "github.com/onsi/ginkgo/v2"

	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/scms"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var (
	pullRequests map[string]pullRequestProviderState
	mutexPR      sync.RWMutex

	// prCallCounts records SCM calls per PullRequest UID (for tests). Every spec in a ginkgo
	// process shares this package state, and a PullRequest left behind by an earlier spec keeps
	// reconciling on its periodic requeue, so counts are only meaningful per object instance.
	prCallCounts   = map[types.UID]pullRequestCallCounts{}
	prCallCountsMu sync.Mutex
)

// pullRequestCallCounts holds the per-resource SCM call counts tests assert on.
type pullRequestCallCounts struct {
	findOpen         uint64
	update           uint64
	label            uint64
	mergeShaMismatch uint64
}

func recordPullRequestCall(pullRequest v1alpha1.PullRequest, record func(*pullRequestCallCounts)) {
	uid := pullRequest.UID
	if uid == "" {
		return
	}

	prCallCountsMu.Lock()
	defer prCallCountsMu.Unlock()
	counts := prCallCounts[uid]
	record(&counts)
	prCallCounts[uid] = counts
}

func readPullRequestCallCount(uid types.UID, read func(pullRequestCallCounts) uint64) uint64 {
	prCallCountsMu.Lock()
	defer prCallCountsMu.Unlock()
	return read(prCallCounts[uid])
}

type pullRequestProviderState struct {
	createdAt        time.Time
	id               string
	title            string
	state            v1alpha1.PullRequestState
	mergedTargetSha  string
	labels           []string
	hideFromFindOpen bool
}

// PullRequest implements the scms.PullRequestProvider interface for testing purposes.
type PullRequest struct {
	k8sClient client.Client
}

var _ scms.PullRequestProvider = &PullRequest{}

// NewFakePullRequestProvider creates a new instance of PullRequest for testing purposes.
func NewFakePullRequestProvider(k8sClient client.Client) *PullRequest {
	return &PullRequest{k8sClient: k8sClient}
}

// Create creates a new pull request with the specified title, head, base, and description.
func (pr *PullRequest) Create(ctx context.Context, title, head, base, description string, pullRequest v1alpha1.PullRequest) (id string, err error) {
	logger := log.FromContext(ctx)

	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, client.ObjectKey{Namespace: pullRequest.Namespace, Name: pullRequest.Spec.RepositoryReference.Name})
	if err != nil {
		return "", fmt.Errorf("failed to get GitRepository: %w", err)
	}

	hasCommits, err := pr.hasCommitsBetween(ctx, gitRepo.Spec.Fake.Owner, gitRepo.Spec.Fake.Name, base, head)
	if err != nil {
		return "", fmt.Errorf("failed to compare %s and %s: %w", base, head, err)
	}
	if !hasCommits {
		return "", fmt.Errorf("no commits between %s and %s", base, head)
	}

	mutexPR.Lock()
	defer mutexPR.Unlock()
	if pullRequests == nil {
		pullRequests = make(map[string]pullRequestProviderState)
	}

	pullRequestCopy := pullRequest.DeepCopy()
	if p, ok := pullRequests[pr.getMapKey(pullRequest, gitRepo.Spec.Fake.Owner, gitRepo.Spec.Fake.Name)]; ok {
		logger.Info("Pull request already exists", "id", p.id, "pullRequestSpec", pullRequest.Spec, "pullRequestStatus", pullRequest.Status)
		if p.state == v1alpha1.PullRequestOpen {
			return id, errors.New("pull request already exists and is open")
		}
	}
	if pullRequestCopy == nil {
		return "", errors.New("pull request is nil")
	}

	id = strconv.Itoa(len(pullRequests) + 1)
	pullRequests[pr.getMapKey(*pullRequestCopy, gitRepo.Spec.Fake.Owner, gitRepo.Spec.Fake.Name)] = pullRequestProviderState{
		id:        id,
		title:     title,
		state:     v1alpha1.PullRequestOpen,
		createdAt: time.Now(),
	}

	return id, nil
}

// hasCommitsBetween reports whether head has commits that base lacks, mirroring the check real SCMs
// apply before opening a pull request. Missing branches are not this check's concern and report true.
func (pr *PullRequest) hasCommitsBetween(ctx context.Context, owner, name, base, head string) (bool, error) {
	repoURL := fmt.Sprintf("http://localhost:%d/%s/%s", 5000+ginkgov2.GinkgoParallelProcess(), owner, name)
	baseRef, headRef := "refs/heads/"+base, "refs/heads/"+head

	out, err := pr.runGitCmd(ctx, "", "ls-remote", repoURL, baseRef, headRef)
	if err != nil {
		return false, err
	}
	shas := map[string]string{}
	for line := range strings.Lines(out) {
		if sha, ref, ok := strings.Cut(strings.TrimSpace(line), "\t"); ok {
			shas[ref] = sha
		}
	}
	baseSha, headSha := shas[baseRef], shas[headRef]
	if baseSha == "" || headSha == "" {
		return true, nil
	}
	if baseSha == headSha {
		return false, nil
	}

	gitPath, err := os.MkdirTemp("", "*")
	if err != nil {
		return false, fmt.Errorf("failed to create temp dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(gitPath) }()
	if _, err := pr.runGitCmd(ctx, gitPath, "init", "--bare", "."); err != nil {
		return false, err
	}
	if _, err := pr.runGitCmd(ctx, gitPath, "fetch", "--filter=blob:none", repoURL, "+"+baseRef+":refs/base", "+"+headRef+":refs/head"); err != nil {
		return false, err
	}
	count, err := pr.runGitCmd(ctx, gitPath, "rev-list", "--count", "refs/base..refs/head")
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(count) != "0", nil
}

// Update updates an existing pull request with the specified title and description.
func (pr *PullRequest) Update(ctx context.Context, title, description string, pullRequest v1alpha1.PullRequest) error {
	recordPullRequestCall(pullRequest, func(c *pullRequestCallCounts) { c.update++ })

	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, client.ObjectKey{Namespace: pullRequest.Namespace, Name: pullRequest.Spec.RepositoryReference.Name})
	if err != nil {
		return fmt.Errorf("failed to get GitRepository: %w", err)
	}

	mutexPR.Lock()
	defer mutexPR.Unlock()
	prKey := pr.getMapKey(pullRequest, gitRepo.Spec.Fake.Owner, gitRepo.Spec.Fake.Name)
	st, ok := pullRequests[prKey]
	if !ok {
		return errors.New("pull request not found")
	}
	st.title = title
	pullRequests[prKey] = st
	return nil
}

// Close closes an existing pull request.
func (pr *PullRequest) Close(ctx context.Context, pullRequest v1alpha1.PullRequest) error {
	// Simulate real SCM provider behavior: require status.id to close a PR
	if pullRequest.Status.ID == "" {
		return errors.New("cannot close pull request: status.id is empty")
	}

	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, client.ObjectKey{Namespace: pullRequest.Namespace, Name: pullRequest.Spec.RepositoryReference.Name})
	if err != nil {
		return fmt.Errorf("failed to get GitRepository: %w", err)
	}

	mutexPR.Lock()
	defer mutexPR.Unlock()
	prKey := pr.getMapKey(pullRequest, gitRepo.Spec.Fake.Owner, gitRepo.Spec.Fake.Name)
	if _, ok := pullRequests[prKey]; !ok {
		return errors.New("pull request not found")
	}
	prev := pullRequests[prKey]
	pullRequests[prKey] = pullRequestProviderState{
		id:        prev.id,
		title:     prev.title,
		state:     v1alpha1.PullRequestClosed,
		createdAt: prev.createdAt,
		labels:    prev.labels,
	}
	return nil
}

// Merge merges an existing pull request with the specified commit message.
func (pr *PullRequest) Merge(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.MergeResult, error) {
	logger := log.FromContext(ctx)

	if pullRequest.Status.ID == "" {
		return scms.MergeResult{}, errors.New("pull request ID is empty, cannot merge")
	}

	gitPath, err := os.MkdirTemp("", "*")
	defer func() {
		err := os.RemoveAll(gitPath)
		if err != nil {
			logger.Error(err, "failed to remove temp dir")
		}
	}()
	if err != nil {
		panic("could not make temp dir for repo server")
	}

	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, client.ObjectKey{Namespace: pullRequest.Namespace, Name: pullRequest.Spec.RepositoryReference.Name})
	if err != nil {
		return scms.MergeResult{}, fmt.Errorf("failed to get GitRepository: %w", err)
	}

	gitServerPort := 5000 + ginkgov2.GinkgoParallelProcess()
	gitServerPortStr := strconv.Itoa(gitServerPort)
	_, err = pr.runGitCmd(ctx, gitPath, "clone", "--verbose", "--progress", "--filter=blob:none", "-b", pullRequest.Spec.TargetBranch, fmt.Sprintf("http://localhost:%s/%s/%s", gitServerPortStr, gitRepo.Spec.Fake.Owner, gitRepo.Spec.Fake.Name), ".")
	if err != nil {
		return scms.MergeResult{}, err
	}

	_, err = pr.runGitCmd(ctx, gitPath, "config", "user.name", "GitOps Promoter")
	if err != nil {
		logger.Error(err, "could not set git config")
		return scms.MergeResult{}, err
	}

	_, err = pr.runGitCmd(ctx, gitPath, "config", "user.email", "GitOpsPromoter@argoproj.io")
	if err != nil {
		logger.Error(err, "could not set git config")
		return scms.MergeResult{}, err
	}

	_, err = pr.runGitCmd(ctx, gitPath, "config", "pull.rebase", "false")
	if err != nil {
		return scms.MergeResult{}, err
	}

	_, err = pr.runGitCmd(ctx, gitPath, "fetch", "--all")
	if err != nil {
		return scms.MergeResult{}, fmt.Errorf("failed to fetch all: %w", err)
	}

	// Verify that the source branch HEAD matches the expected merge SHA
	actualSha, err := pr.runGitCmd(ctx, gitPath, "rev-parse", "origin/"+pullRequest.Spec.SourceBranch)
	if err != nil {
		return scms.MergeResult{}, fmt.Errorf("failed to get SHA of source branch: %w", err)
	}
	actualSha = strings.TrimSpace(actualSha)
	if actualSha != pullRequest.Spec.MergeSha {
		recordPullRequestCall(pullRequest, func(c *pullRequestCallCounts) { c.mergeShaMismatch++ })
		return scms.MergeResult{}, fmt.Errorf("source branch HEAD SHA %q does not match expected merge SHA %q", actualSha, pullRequest.Spec.MergeSha)
	}

	// Get the SHA of the target branch before merging - this is the "before" SHA for the webhook
	beforeSha, err := pr.runGitCmd(ctx, gitPath, "rev-parse", "origin/"+pullRequest.Spec.TargetBranch)
	if err != nil {
		return scms.MergeResult{}, fmt.Errorf("failed to get SHA of target branch before merge: %w", err)
	}
	beforeSha = strings.TrimSpace(beforeSha)

	_, err = pr.runGitCmd(ctx, gitPath, "merge", "--no-ff", "origin/"+pullRequest.Spec.SourceBranch, "-m", pullRequest.Spec.Commit.Message)
	if err != nil {
		return scms.MergeResult{}, err
	}

	mergedTargetSha, err := pr.runGitCmd(ctx, gitPath, "rev-parse", "HEAD")
	if err != nil {
		return scms.MergeResult{}, fmt.Errorf("failed to get merged target SHA: %w", err)
	}
	mergedTargetSha = strings.TrimSpace(mergedTargetSha)

	_, err = pr.runGitCmd(ctx, gitPath, "push")
	if err != nil {
		return scms.MergeResult{}, err
	}

	// Send webhook after merge to simulate SCM provider webhook behavior
	// The webhook uses the "before" SHA (target branch SHA before the merge)
	// The webhook receiver lookup searches by active.hydrated.sha as fallback
	pr.sendWebhook(ctx, pullRequest, beforeSha)

	mutexPR.Lock()
	defer mutexPR.Unlock()
	prKey := pr.getMapKey(pullRequest, gitRepo.Spec.Fake.Owner, gitRepo.Spec.Fake.Name)

	if _, ok := pullRequests[prKey]; !ok {
		return scms.MergeResult{}, errors.New("pull request not found")
	}
	prev := pullRequests[prKey]
	pullRequests[prKey] = pullRequestProviderState{
		id:              prev.id,
		title:           prev.title,
		state:           v1alpha1.PullRequestMerged,
		createdAt:       prev.createdAt,
		labels:          prev.labels,
		mergedTargetSha: mergedTargetSha,
	}
	return scms.MergeResult{CommitSHA: mergedTargetSha}, nil
}

// ResetPullRequestCallCounts clears every test-only SCM call count recorded for one PullRequest
// UID. Counts are tracked per object instance, so a spec only ever needs to reset its own.
func ResetPullRequestCallCounts(uid types.UID) {
	prCallCountsMu.Lock()
	defer prCallCountsMu.Unlock()
	delete(prCallCounts, uid)
}

// FindOpenCallCount returns how many times FindOpen has been invoked for one PullRequest UID
// since the last reset.
func FindOpenCallCount(uid types.UID) uint64 {
	return readPullRequestCallCount(uid, func(c pullRequestCallCounts) uint64 { return c.findOpen })
}

// UpdateCallCount returns how many times Update has been invoked for one PullRequest UID
// since the last reset.
func UpdateCallCount(uid types.UID) uint64 {
	return readPullRequestCallCount(uid, func(c pullRequestCallCounts) uint64 { return c.update })
}

// PullRequestSCMCallCount returns FindOpen plus Update invocations for one PullRequest UID
// since the last reset.
func PullRequestSCMCallCount(uid types.UID) uint64 {
	return readPullRequestCallCount(uid, func(c pullRequestCallCounts) uint64 { return c.findOpen + c.update })
}

// LabelCallCount returns how many times AddLabels or RemoveLabels has been invoked for one
// PullRequest UID since the last reset.
func LabelCallCount(uid types.UID) uint64 {
	return readPullRequestCallCount(uid, func(c pullRequestCallCounts) uint64 { return c.label })
}

// MergeShaMismatchCount returns how many times Merge has been called for one PullRequest UID
// whose Spec.MergeSha did not match origin/<sourceBranch> since the last reset. A non-zero value
// means the controller asked the SCM to merge a sha the SCM no longer has on the source
// branch, typically because the controller pushed a fresh commit to the proposed branch
// (for example via MergeWithOursStrategy) without updating PR.Spec.MergeSha to match.
func MergeShaMismatchCount(uid types.UID) uint64 {
	return readPullRequestCallCount(uid, func(c pullRequestCallCounts) uint64 { return c.mergeShaMismatch })
}

// GetRecordedState returns the PR entry stored in the fake provider for the given resource, if any.
func (pr *PullRequest) GetRecordedState(ctx context.Context, pullRequest v1alpha1.PullRequest) (exists bool, state v1alpha1.PullRequestState, id string, err error) {
	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, client.ObjectKey{Namespace: pullRequest.Namespace, Name: pullRequest.Spec.RepositoryReference.Name})
	if err != nil {
		return false, "", "", fmt.Errorf("failed to get GitRepository: %w", err)
	}

	mutexPR.RLock()
	defer mutexPR.RUnlock()
	if pullRequests == nil {
		return false, "", "", nil
	}
	st, ok := pullRequests[pr.getMapKey(pullRequest, gitRepo.Spec.Fake.Owner, gitRepo.Spec.Fake.Name)]
	if !ok {
		return false, "", "", nil
	}
	return true, st.state, st.id, nil
}

// FindOpen checks if a pull request is open and returns its status.
func (pr *PullRequest) FindOpen(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.FindOpenResult, error) {
	recordPullRequestCall(pullRequest, func(c *pullRequestCallCounts) { c.findOpen++ })

	mutexPR.RLock()
	found, id, createdAt, scmLabels := pr.findOpen(ctx, pullRequest)
	mutexPR.RUnlock()

	if !found {
		return scms.FindOpenResult{}, nil
	}

	return scms.FindOpenResult{
		Found:          true,
		ID:             id,
		CreationTime:   createdAt,
		SCMLabels:      scmLabels,
		LabelsReported: true,
	}, nil
}

// Get fetches a pull request by status.id.
func (pr *PullRequest) Get(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.GetPullRequestResult, error) {
	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, client.ObjectKey{Namespace: pullRequest.Namespace, Name: pullRequest.Spec.RepositoryReference.Name})
	if err != nil {
		return scms.GetPullRequestResult{}, fmt.Errorf("failed to get GitRepository: %w", err)
	}

	mutexPR.RLock()
	defer mutexPR.RUnlock()
	if pullRequests == nil {
		return scms.GetPullRequestResult{}, nil
	}

	st, ok := pullRequests[pr.getMapKey(pullRequest, gitRepo.Spec.Fake.Owner, gitRepo.Spec.Fake.Name)]
	if !ok || st.id != pullRequest.Status.ID {
		return scms.GetPullRequestResult{}, nil
	}

	result := scms.GetPullRequestResult{
		Found: true,
		State: st.state,
	}
	if st.state == v1alpha1.PullRequestMerged {
		result.MergedTargetSHA = st.mergedTargetSha
	}
	return result, nil
}

func (pr *PullRequest) findOpen(ctx context.Context, pullRequest v1alpha1.PullRequest) (bool, string, time.Time, []string) {
	log.FromContext(ctx).Info("Finding open pull request", "pullRequest", pullRequest)
	if pullRequests == nil {
		return false, "", time.Time{}, nil
	}

	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, client.ObjectKey{Namespace: pullRequest.Namespace, Name: pullRequest.Spec.RepositoryReference.Name})
	if err != nil {
		log.FromContext(ctx).Error(err, "failed to get GitRepository")
		return false, "", time.Time{}, nil
	}

	pullRequestState, ok := pullRequests[pr.getMapKey(pullRequest, gitRepo.Spec.Fake.Owner, gitRepo.Spec.Fake.Name)]
	if !ok || pullRequestState.state != v1alpha1.PullRequestOpen {
		return false, "", time.Time{}, nil
	}
	if pullRequestState.hideFromFindOpen {
		return false, "", time.Time{}, nil
	}
	return true, pullRequestState.id, pullRequestState.createdAt, slices.Clone(pullRequestState.labels)
}

func (pr *PullRequest) getMapKey(pullRequest v1alpha1.PullRequest, owner, name string) string {
	return fmt.Sprintf("%s/%s/%s/%s", owner, name, pullRequest.Spec.SourceBranch, pullRequest.Spec.TargetBranch)
}

// SetHideFromFindOpen makes FindOpen miss an open PR while Get still returns it (simulates SCM list lag).
func (pr *PullRequest) SetHideFromFindOpen(ctx context.Context, pullRequest v1alpha1.PullRequest, hide bool) error {
	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, client.ObjectKey{Namespace: pullRequest.Namespace, Name: pullRequest.Spec.RepositoryReference.Name})
	if err != nil {
		return fmt.Errorf("failed to get GitRepository: %w", err)
	}

	mutexPR.Lock()
	defer mutexPR.Unlock()
	if pullRequests == nil {
		return errors.New("pull request not found")
	}
	prKey := pr.getMapKey(pullRequest, gitRepo.Spec.Fake.Owner, gitRepo.Spec.Fake.Name)
	prev, ok := pullRequests[prKey]
	if !ok {
		return errors.New("pull request not found")
	}
	prev.hideFromFindOpen = hide
	pullRequests[prKey] = prev
	return nil
}

// MarkMergedExternally marks a pull request as merged on the fake SCM without going through Merge.
func (pr *PullRequest) MarkMergedExternally(ctx context.Context, pullRequest v1alpha1.PullRequest, mergedTargetSha string) error {
	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, client.ObjectKey{Namespace: pullRequest.Namespace, Name: pullRequest.Spec.RepositoryReference.Name})
	if err != nil {
		return fmt.Errorf("failed to get GitRepository: %w", err)
	}

	mutexPR.Lock()
	defer mutexPR.Unlock()
	if pullRequests == nil {
		return errors.New("pull request not found")
	}
	prKey := pr.getMapKey(pullRequest, gitRepo.Spec.Fake.Owner, gitRepo.Spec.Fake.Name)
	prev, ok := pullRequests[prKey]
	if !ok {
		return errors.New("pull request not found")
	}
	pullRequests[prKey] = pullRequestProviderState{
		id:              prev.id,
		title:           prev.title,
		state:           v1alpha1.PullRequestMerged,
		createdAt:       prev.createdAt,
		labels:          prev.labels,
		mergedTargetSha: mergedTargetSha,
	}
	return nil
}

// DeletePullRequest deletes a pull request from the fake provider's internal map.
// This is used for testing to simulate a PR no longer open on the SCM (externally merged/closed, or fully removed).
func (pr *PullRequest) DeletePullRequest(ctx context.Context, pullRequest v1alpha1.PullRequest) error {
	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, client.ObjectKey{Namespace: pullRequest.Namespace, Name: pullRequest.Spec.RepositoryReference.Name})
	if err != nil {
		return fmt.Errorf("failed to get GitRepository: %w", err)
	}

	mutexPR.Lock()
	defer mutexPR.Unlock()
	if pullRequests == nil {
		return nil
	}
	prKey := pr.getMapKey(pullRequest, gitRepo.Spec.Fake.Owner, gitRepo.Spec.Fake.Name)
	delete(pullRequests, prKey)
	return nil
}

// sendWebhook sends a webhook after a PR merge to simulate SCM provider webhook behavior
func (pr *PullRequest) sendWebhook(ctx context.Context, pullRequest v1alpha1.PullRequest, beforeSha string) {
	// Get the webhook receiver port from the test environment.
	// This matches the port calculation in suite_test.go.
	webhookReceiverPort := constants.WebhookReceiverPort + ginkgov2.GinkgoParallelProcess()

	// Build GitHub-style webhook payload with the beforeSha (SHA before the merge)
	payload := pr.buildGitHubWebhookPayload(beforeSha, "refs/heads/"+pullRequest.Spec.TargetBranch)

	// Send the webhook request
	webhookURL := fmt.Sprintf("http://localhost:%d/", webhookReceiverPort)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, webhookURL, bytes.NewBufferString(payload))
	if err != nil {
		// Don't fail the merge if webhook fails - log it instead
		fmt.Printf("Failed to create webhook request after PR merge: %v\n", err)
		return
	}

	// Set GitHub webhook headers
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Github-Event", "push")
	req.Header.Set("X-Github-Delivery", fmt.Sprintf("pr-merge-delivery-%d", time.Now().Unix()))

	// Send the request
	httpClient := &http.Client{Timeout: 5 * time.Second}
	resp, err := httpClient.Do(req)
	if err != nil {
		// Don't fail the merge if webhook fails - log it instead
		fmt.Printf("Failed to send webhook request after PR merge: %v\n", err)
		return
	}
	if resp == nil {
		fmt.Println("Webhook receiver returned nil response after PR merge")
		return
	}

	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusNoContent {
		fmt.Printf("Webhook receiver returned unexpected status code after PR merge: %d\n", resp.StatusCode)
	}
}

// buildGitHubWebhookPayload builds a GitHub-style push webhook payload
func (pr *PullRequest) buildGitHubWebhookPayload(beforeSha, ref string) string {
	payload := map[string]any{
		"before": beforeSha,
		"ref":    ref,
		"pusher": map[string]any{
			"name": "fake-scm",
		},
	}
	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		fmt.Printf("Failed to marshal webhook payload: %v\n", err)
		return "{}"
	}
	return string(payloadBytes)
}

func (pr *PullRequest) runGitCmd(ctx context.Context, gitPath string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	var stdoutBuf bytes.Buffer
	var stderrBuf bytes.Buffer
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf
	cmd.Dir = gitPath

	cmd.Env = []string{
		"GIT_TERMINAL_PROMPT=0",
	}

	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("failed to start git command: %w", err)
	}

	if err := cmd.Wait(); err != nil {
		if strings.Contains(stderrBuf.String(), "already exists and is not an empty directory") ||
			strings.Contains(stdoutBuf.String(), "nothing to commit, working tree clean") {
			return stdoutBuf.String(), nil
		}
		return "", fmt.Errorf("failed to run git command: %s", stderrBuf.String())
	}

	return stdoutBuf.String(), nil
}

// GetUrl retrieves the URL of the pull request.
func (pr *PullRequest) GetUrl(ctx context.Context, pullRequest v1alpha1.PullRequest) (string, error) {
	logger := log.FromContext(ctx)

	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, client.ObjectKey{Namespace: pullRequest.Namespace, Name: pullRequest.Spec.RepositoryReference.Name})
	if err != nil {
		return "", fmt.Errorf("failed to get GitRepository: %w", err)
	}

	prKey := pr.getMapKey(pullRequest, gitRepo.Spec.Fake.Owner, gitRepo.Spec.Fake.Name)
	if prState, ok := pullRequests[prKey]; ok {
		return fmt.Sprintf("http://localhost:5000/%s/%s/pull/%s", gitRepo.Spec.Fake.Owner, gitRepo.Spec.Fake.Name, prState.id), nil
	}

	logger.Info("Pull request not found", "pullRequest", pullRequest)
	return "", errors.New("pull request not found")
}

// AddLabels adds labels to a pull request in the fake provider.
func (pr *PullRequest) AddLabels(ctx context.Context, pullRequest v1alpha1.PullRequest, labelNames []string) error {
	recordPullRequestCall(pullRequest, func(c *pullRequestCallCounts) { c.label++ })

	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, client.ObjectKey{Namespace: pullRequest.Namespace, Name: pullRequest.Spec.RepositoryReference.Name})
	if err != nil {
		return fmt.Errorf("failed to get GitRepository: %w", err)
	}

	mutexPR.Lock()
	defer mutexPR.Unlock()
	prKey := pr.getMapKey(pullRequest, gitRepo.Spec.Fake.Owner, gitRepo.Spec.Fake.Name)
	st, ok := pullRequests[prKey]
	if !ok {
		return errors.New("pull request not found")
	}
	for _, name := range labelNames {
		if !slices.Contains(st.labels, name) {
			st.labels = append(st.labels, name)
		}
	}
	pullRequests[prKey] = st
	return nil
}

// RemoveLabels removes labels from a pull request in the fake provider.
func (pr *PullRequest) RemoveLabels(ctx context.Context, pullRequest v1alpha1.PullRequest, labelNames []string) error {
	recordPullRequestCall(pullRequest, func(c *pullRequestCallCounts) { c.label++ })

	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, client.ObjectKey{Namespace: pullRequest.Namespace, Name: pullRequest.Spec.RepositoryReference.Name})
	if err != nil {
		return fmt.Errorf("failed to get GitRepository: %w", err)
	}

	mutexPR.Lock()
	defer mutexPR.Unlock()
	prKey := pr.getMapKey(pullRequest, gitRepo.Spec.Fake.Owner, gitRepo.Spec.Fake.Name)
	st, ok := pullRequests[prKey]
	if !ok {
		return nil
	}
	remove := make(map[string]struct{}, len(labelNames))
	for _, name := range labelNames {
		remove[name] = struct{}{}
	}
	filtered := st.labels[:0]
	for _, existing := range st.labels {
		if _, drop := remove[existing]; !drop {
			filtered = append(filtered, existing)
		}
	}
	st.labels = filtered
	pullRequests[prKey] = st
	return nil
}

// SetScmLabels sets SCM-side labels on an open pull request without going through RemoveLabels (for tests).
func SetScmLabels(ctx context.Context, k8sClient client.Client, pullRequest v1alpha1.PullRequest, labelNames []string) error {
	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, k8sClient, client.ObjectKey{Namespace: pullRequest.Namespace, Name: pullRequest.Spec.RepositoryReference.Name})
	if err != nil {
		return fmt.Errorf("failed to get GitRepository: %w", err)
	}

	pr := &PullRequest{k8sClient: k8sClient}
	prKey := pr.getMapKey(pullRequest, gitRepo.Spec.Fake.Owner, gitRepo.Spec.Fake.Name)

	mutexPR.Lock()
	defer mutexPR.Unlock()
	if pullRequests == nil {
		return errors.New("pull request not found")
	}
	st, ok := pullRequests[prKey]
	if !ok {
		return errors.New("pull request not found")
	}
	st.labels = slices.Clone(labelNames)
	pullRequests[prKey] = st
	return nil
}

// GetTitle returns the title stored on the fake provider for testing.
func (pr *PullRequest) GetTitle(ctx context.Context, pullRequest v1alpha1.PullRequest) (string, error) {
	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, client.ObjectKey{Namespace: pullRequest.Namespace, Name: pullRequest.Spec.RepositoryReference.Name})
	if err != nil {
		return "", fmt.Errorf("failed to get GitRepository: %w", err)
	}

	mutexPR.RLock()
	defer mutexPR.RUnlock()
	return pullRequests[pr.getMapKey(pullRequest, gitRepo.Spec.Fake.Owner, gitRepo.Spec.Fake.Name)].title, nil
}

// GetAppliedLabels returns labels stored on the fake provider for testing.
func (pr *PullRequest) GetAppliedLabels(ctx context.Context, pullRequest v1alpha1.PullRequest) ([]string, error) {
	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, client.ObjectKey{Namespace: pullRequest.Namespace, Name: pullRequest.Spec.RepositoryReference.Name})
	if err != nil {
		return nil, fmt.Errorf("failed to get GitRepository: %w", err)
	}

	mutexPR.RLock()
	defer mutexPR.RUnlock()
	if pullRequests == nil {
		return nil, nil
	}
	st, ok := pullRequests[pr.getMapKey(pullRequest, gitRepo.Spec.Fake.Owner, gitRepo.Spec.Fake.Name)]
	if !ok {
		return nil, nil
	}
	return slices.Clone(st.labels), nil
}
