/*
Copyright 2024.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package webrequest

import (
	"context"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
)

// Specs for the gate controller invariants in INVARIANTS.md. Each one names the invariant it covers.
// The ones for invariants INVARIANTS.md still lists as Violated fail until that violation is fixed.

// knownViolationLabel marks a spec that reproduces an open violation. See the constant of the same
// name in internal/controller.
const knownViolationLabel = "known-violation"

// approvingExecutor answers 200 for a URL that names approvedSha and 404 for every other URL.
type approvingExecutor struct {
	approvedSha string
	requests    []string
}

func (e *approvingExecutor) Execute(_ context.Context, _ *promoterv1alpha1.WebRequestCommitStatus, req RenderedHTTPRequest) (HTTPResponse, error) {
	e.requests = append(e.requests, req.URL)
	if strings.HasSuffix(req.URL, "/"+e.approvedSha) {
		return HTTPResponse{StatusCode: 200}, nil
	}
	return HTTPResponse{StatusCode: 404}, nil
}

// reportedStatus is one CommitStatus the reconciler asked for.
type reportedStatus struct {
	sha   string
	phase promoterv1alpha1.CommitStatusPhase
}

type shaRecordingEmitter struct {
	reported []reportedStatus
}

func (e *shaRecordingEmitter) EmitCommitStatus(_ context.Context, _ *promoterv1alpha1.WebRequestCommitStatus, _, _, sha string, phase promoterv1alpha1.CommitStatusPhase, _ TemplateData) (*promoterv1alpha1.CommitStatus, error) {
	e.reported = append(e.reported, reportedStatus{sha: sha, phase: phase})
	return &promoterv1alpha1.CommitStatus{}, nil
}

var _ = Describe("Polling mode gate invariants", func() {
	const (
		branch      = "environment/development"
		approvedSha = "abc123"
		newSha      = "def456"
	)

	// INVARIANTS.md C5. The success expression is the carry-forward pattern the documentation
	// recommends for polling mode: with no response in this reconcile, keep the previous phase. The
	// previous phase belongs to the previous commit.
	DescribeTable("does not report success for a commit that arrives within the polling interval of the last approval", Label(knownViolationLabel),
		func(ctx SpecContext, contextMode promoterv1alpha1.ContextMode) {
			wrcs := &promoterv1alpha1.WebRequestCommitStatus{
				Spec: promoterv1alpha1.WebRequestCommitStatusSpec{
					Key:      "external-approval",
					ReportOn: constants.CommitRefProposed,
					HTTPRequest: promoterv1alpha1.HTTPRequestSpec{
						MethodTemplate: "GET",
						URLTemplate:    "https://example.com/approvals/{{ (index .PromotionStrategy.Status.Environments 0).Proposed.Hydrated.Sha }}",
					},
					Success: promoterv1alpha1.SuccessSpec{
						When: promoterv1alpha1.WhenWithOutputSpec{
							Expression: `Response != nil ? Response.StatusCode == 200 : Phase == "success"`,
						},
					},
					Mode: promoterv1alpha1.ModeSpec{
						Context: contextMode,
						Polling: &promoterv1alpha1.PollingModeSpec{Interval: metav1.Duration{Duration: 10 * time.Minute}},
					},
				},
			}
			ps := &promoterv1alpha1.PromotionStrategy{
				Spec: promoterv1alpha1.PromotionStrategySpec{
					RepositoryReference:    promoterv1alpha1.ObjectReference{Name: "repo"},
					ProposedCommitStatuses: []promoterv1alpha1.CommitStatusSelector{{Key: "external-approval"}},
					Environments:           []promoterv1alpha1.Environment{{Branch: branch}},
				},
				Status: promoterv1alpha1.PromotionStrategyStatus{
					Environments: []promoterv1alpha1.EnvironmentStatus{{
						Branch:   branch,
						Proposed: promoterv1alpha1.CommitBranchState{Hydrated: promoterv1alpha1.CommitShaState{Sha: approvedSha}},
					}},
				},
			}

			exec := &approvingExecutor{approvedSha: approvedSha}
			emitter := &shaRecordingEmitter{}
			r := NewReconciler(exec, emitter)
			reconcile := r.ReconcileWebRequestCommitStatusEnvironments
			if contextMode == promoterv1alpha1.ContextPromotionStrategy {
				reconcile = r.ReconcileWebRequestCommitStatusPromotionStrategy
			}

			By("approving the first proposed commit")
			_, _, err := reconcile(ctx, wrcs, ps, NamespaceMetadata{})
			Expect(err).NotTo(HaveOccurred())
			Expect(emitter.reported).To(Equal([]reportedStatus{{sha: approvedSha, phase: promoterv1alpha1.CommitPhaseSuccess}}))

			By("hydrating a new proposed commit before the polling interval has passed")
			ps.Status.Environments[0].Proposed.Hydrated.Sha = newSha
			_, _, err = reconcile(ctx, wrcs, ps, NamespaceMetadata{})
			Expect(err).NotTo(HaveOccurred())

			Expect(emitter.reported).To(HaveLen(2))
			Expect(emitter.reported[1].sha).To(Equal(newSha))
			Expect(emitter.reported[1].phase).NotTo(Equal(promoterv1alpha1.CommitPhaseSuccess),
				"the endpoint has not approved %s; requests sent: %v", newSha, exec.requests)
		},
		Entry("environments context", promoterv1alpha1.ContextEnvironments),
		Entry("promotionstrategy context", promoterv1alpha1.ContextPromotionStrategy),
	)
})
