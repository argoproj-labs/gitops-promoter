package azuredevops_test

import (
	"context"
	"errors"
	"time"

	"github.com/microsoft/azure-devops-go-api/azuredevops/v7/git"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/argoproj-labs/gitops-promoter/internal/scms/azuredevops"
)

var _ azuredevops.AzdoPullRequestGetter = &fakePullRequestGetter{}

// fakePullRequestGetter answers GetPullRequestById with responses in order, repeating the last one.
type fakePullRequestGetter struct {
	err       error
	responses []git.GitPullRequest
	calls     int
}

func (f *fakePullRequestGetter) GetPullRequestById(context.Context, git.GetPullRequestByIdArgs) (*git.GitPullRequest, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	response := f.responses[min(f.calls, len(f.responses))-1]
	return &response, nil
}

func adoPullRequest(status git.PullRequestStatus, mergeStatus git.PullRequestAsyncStatus) git.GitPullRequest {
	return git.GitPullRequest{Status: &status, MergeStatus: &mergeStatus}
}

var _ = Describe("waiting for an Azure DevOps pull request to complete", func() {
	const (
		timeout  = 200 * time.Millisecond
		interval = 10 * time.Millisecond
	)

	It("returns the merge commit once the pull request is completed", func(ctx SpecContext) {
		completed := adoPullRequest(git.PullRequestStatusValues.Completed, git.PullRequestAsyncStatusValues.Succeeded)
		mergeCommit := testSHA
		completed.LastMergeCommit = &git.GitCommitRef{CommitId: &mergeCommit}
		getter := &fakePullRequestGetter{responses: []git.GitPullRequest{
			adoPullRequest(git.PullRequestStatusValues.Active, git.PullRequestAsyncStatusValues.Queued),
			adoPullRequest(git.PullRequestStatusValues.Active, git.PullRequestAsyncStatusValues.Queued),
			completed,
		}}

		sha, err := azuredevops.WaitForCompletion(ctx, getter, testGitRepository(), 7, timeout, interval)
		Expect(err).NotTo(HaveOccurred())
		Expect(sha).To(Equal(testSHA))
		Expect(getter.calls).To(Equal(3))
	})

	It("returns an error when Azure DevOps never acts on the completion request", func(ctx SpecContext) {
		getter := &fakePullRequestGetter{responses: []git.GitPullRequest{
			adoPullRequest(git.PullRequestStatusValues.Active, git.PullRequestAsyncStatusValues.Succeeded),
		}}

		_, err := azuredevops.WaitForCompletion(ctx, getter, testGitRepository(), 7, timeout, interval)
		Expect(err).To(MatchError(ContainSubstring(`pull request 7 was not completed within 200ms of the completion request (mergeStatus "succeeded")`)))
	})

	It("returns the merge failure Azure DevOps reports", func(ctx SpecContext) {
		failed := adoPullRequest(git.PullRequestStatusValues.Active, git.PullRequestAsyncStatusValues.RejectedByPolicy)
		message := "rejectedByPolicy: required statuses have not succeeded"
		failed.MergeFailureMessage = &message
		getter := &fakePullRequestGetter{responses: []git.GitPullRequest{failed}}

		_, err := azuredevops.WaitForCompletion(ctx, getter, testGitRepository(), 7, timeout, interval)
		Expect(err).To(MatchError(ContainSubstring("pull request 7 could not be completed: " + message)))
		Expect(getter.calls).To(Equal(1))
	})

	It("returns an error when the pull request is abandoned", func(ctx SpecContext) {
		getter := &fakePullRequestGetter{responses: []git.GitPullRequest{
			adoPullRequest(git.PullRequestStatusValues.Abandoned, git.PullRequestAsyncStatusValues.Succeeded),
		}}

		_, err := azuredevops.WaitForCompletion(ctx, getter, testGitRepository(), 7, timeout, interval)
		Expect(err).To(MatchError(ContainSubstring("pull request 7 was abandoned")))
	})

	It("returns an error when the pull request cannot be read", func(ctx SpecContext) {
		getter := &fakePullRequestGetter{err: errors.New("boom")}

		_, err := azuredevops.WaitForCompletion(ctx, getter, testGitRepository(), 7, timeout, interval)
		Expect(err).To(MatchError(ContainSubstring("failed to get pull request 7 after requesting completion: boom")))
	})
})
