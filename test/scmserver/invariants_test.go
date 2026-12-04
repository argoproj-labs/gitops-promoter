package scmserver_test

import (
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/argoproj-labs/gitops-promoter/test/scmserver"
)

// Specs for the SCM provider invariants in INVARIANTS.md. Each one names the invariant it covers.

// knownViolationLabel marks a spec that reproduces an open violation. See the constant of the same
// name in internal/controller.
const knownViolationLabel = "known-violation"

var _ = Describe("provider invariants", func() {
	// INVARIANTS.md S1. A miss here is not harmless: the PullRequest controller reads it as "merged or closed outside
	// the controller", deletes the PullRequest resource, and then holds it with an error because the pull request is
	// still open. The promotion waits until someone closes that pull request on the SCM.
	DescribeTable("finds the open pull request for a branch pair when more than a page of newer pull requests are open",
		func(ctx SpecContext, p scmserver.Provider) {
			f := newFixture(ctx, p)
			prObj := f.createPR(ctx, "oldest")

			// More than any provider's default page. Gitea and Forgejo list 30 a page, newest first.
			const newerPullRequests = 35
			for i := range newerPullRequests {
				other := f.pullRequest(fmt.Sprintf("newer-%02d", i))
				other.Spec.SourceBranch = fmt.Sprintf("environment/other-%02d-next", i)
				_, err := srv.Commit(ctx, f.repo.ID, scmserver.CommitRequest{
					Branch: other.Spec.SourceBranch, Parent: f.baseSHA,
					Files: map[string]string{"manifest.yaml": fmt.Sprintf("replicas: %d\n", i+10)},
				})
				Expect(err).NotTo(HaveOccurred())
				_, err = f.prs.Create(ctx, other.Spec.Title, other.Spec.SourceBranch, other.Spec.TargetBranch, other.Spec.Description, other)
				Expect(err).NotTo(HaveOccurred())
			}
			Expect(srv.PullRequests(f.repo.ID)).To(HaveLen(newerPullRequests + 1))

			res, err := f.prs.FindOpen(ctx, prObj)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.Found).To(BeTrue(), "pull request %s is still open on the server", prObj.Status.ID)
			Expect(res.ID).To(Equal(prObj.Status.ID))
		},
		Entry("GitHub", scmserver.GitHub),
		Entry("GitLab", scmserver.GitLab),
		Entry("Azure DevOps", scmserver.AzureDevOps),
		Entry("Bitbucket Cloud", scmserver.BitbucketCloud),
		Entry("Gitea", Label(knownViolationLabel), scmserver.Gitea),
		Entry("Forgejo", Label(knownViolationLabel), scmserver.Forgejo),
		Entry("Bitbucket Data Center", scmserver.BitbucketDataCenter),
	)
})
