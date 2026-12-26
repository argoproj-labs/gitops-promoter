/*
Copyright 2026.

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

package controller

import (
	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
)

var _ = Describe("ValidatedCommitStatus composition", func() {
	var (
		ctx   context.Context
		graph vcsTestGraph
	)

	BeforeEach(func() {
		ctx = context.Background()
		graph = vcsMainGraph()
	})

	Describe("advanceWhen: commit statuses that a dry commit needs before a ref moves to it", func() {
		const waitingForCI = `Waiting for commit status "ci" to be reported on dry f`

		// planDev plans the ref of a root environment that is on tagSha, with the dry branch HEAD at f.
		planDev := func(tagSha string, candidates ...vcsCandidate) vcsTagPlan {
			GinkgoHelper()
			dev := vcsSettled(vcsDev, vcsTagDev, tagSha, tagSha)
			dev.AdvanceWhen = []string{"ci"}
			dev.Candidates = candidates
			plans, err := vcsPlanTags(ctx, graph, "f", []vcsEnvironment{dev}, vcsPlanTime)
			Expect(err).NotTo(HaveOccurred())
			return plans[0]
		}
		waiting := func(sha string) vcsCandidate {
			return vcsCandidate{Sha: sha, Waiting: fmt.Sprintf("Waiting for commit status %q to be reported on dry %s", "ci", sha)}
		}
		cleared := func(sha string) vcsCandidate {
			return vcsCandidate{Sha: sha, Cleared: true}
		}

		It("holds the ref, and says what the newest commit is waiting for, while no commit is cleared", func() {
			plan := planDev("c", waiting("f"), waiting("e"), waiting("d"))
			Expect(plan.moves()).To(BeFalse())
			Expect(plan.Held).To(Equal(&promoterv1alpha1.ValidatedCommitStatusHeld{
				Sha:     "f",
				Reason:  promoterv1alpha1.ValidatedHeldReasonCommitStatus,
				Message: waitingForCI,
			}))
		})

		It("moves the ref to its target once the target is cleared", func() {
			plan := planDev("c", cleared("f"))
			Expect(plan.To).To(Equal("f"))
			Expect(plan.MoveSource).To(Equal(promoterv1alpha1.ValidatedTagSourceAutomatic))
			Expect(plan.Rewind).To(BeFalse())
			Expect(plan.Held).To(BeNil())
		})

		It("moves the ref to the newest cleared commit short of its target, so that steady commits do not starve it", func() {
			plan := planDev("c", waiting("f"), cleared("e"), cleared("d"))
			Expect(plan.To).To(Equal("e"))
			Expect(plan.Held).To(BeNil())
		})

		It("never takes a cleared commit that is behind the ref, off the dry branch, or past the target", func() {
			By("b is behind the ref, x is on a feature branch")
			plan := planDev("c", cleared("x"), cleared("b"), cleared("c"))
			Expect(plan.moves()).To(BeFalse())
			Expect(plan.Held.Reason).To(Equal(promoterv1alpha1.ValidatedHeldReasonCommitStatus))

			By("f is past what the upstream environment has qualified")
			dev := vcsSettled(vcsDev, vcsTagDev, "f", "f")
			dev.Qualified = vcsWatermark("e")
			test := vcsSettled(vcsTest, vcsTagTest, "c", "c")
			test.DependsOn = []string{vcsDev}
			test.AdvanceWhen = []string{"ci"}
			test.Candidates = []vcsCandidate{cleared("f"), waiting("e"), cleared("d")}
			plans, err := vcsPlanTags(ctx, graph, "f", []vcsEnvironment{dev, test}, vcsPlanTime)
			Expect(err).NotTo(HaveOccurred())
			Expect(plans[1].Target).To(Equal("e"))
			Expect(plans[1].To).To(Equal("d"))
		})

		It("holds the ref when the commit statuses have not been read", func() {
			plan := planDev("c")
			Expect(plan.moves()).To(BeFalse())
			Expect(plan.Held.Message).To(Equal("Waiting for the commit statuses of f to be read"))
		})

		It("does not hold back a validation: a person's word applies at once", func() {
			dev := vcsSettled(vcsDev, vcsTagDev, "c", "c")
			dev.AdvanceWhen = []string{"ci"}
			dev.Candidates = []vcsCandidate{waiting("f")}
			dev.Validation = &vcsValidation{Sha: "e", By: "jane@example.com"}
			plans, err := vcsPlanTags(ctx, graph, "f", []vcsEnvironment{dev}, vcsPlanTime)
			Expect(err).NotTo(HaveOccurred())
			Expect(plans[0].To).To(Equal("e"))
		})

		It("waits for the environment to be idle first, with advance: WhenIdle", func() {
			dev := vcsSettled(vcsDev, vcsTagDev, "c", "b")
			dev.AdvanceWhen = []string{"ci"}
			dev.Candidates = []vcsCandidate{cleared("f")}
			dev.WhenIdle = true
			plans, err := vcsPlanTags(ctx, graph, "f", []vcsEnvironment{dev}, vcsPlanTime)
			Expect(err).NotTo(HaveOccurred())
			Expect(plans[0].moves()).To(BeFalse())
			Expect(plans[0].Held.Reason).To(Equal(promoterv1alpha1.ValidatedHeldReasonBusy))
		})

		It("creates a missing ref where the environment is, not at a commit nothing has cleared", func() {
			dev := vcsSettled(vcsDev, vcsTagDev, "", "c")
			dev.AdvanceWhen = []string{"ci"}
			plans, err := vcsPlanTags(ctx, graph, "f", []vcsEnvironment{dev}, vcsPlanTime)
			Expect(err).NotTo(HaveOccurred())
			Expect(plans[0].To).To(Equal("c"))

			By("Without advanceWhen it is created at its target")
			dev.AdvanceWhen = nil
			plans, err = vcsPlanTags(ctx, graph, "f", []vcsEnvironment{dev}, vcsPlanTime)
			Expect(err).NotTo(HaveOccurred())
			Expect(plans[0].To).To(Equal("f"))
		})

		It("is read from spec.environments, and not for an environment people validate for", func() {
			vcs := &promoterv1alpha1.ValidatedCommitStatus{}
			vcs.Spec.Environments = []promoterv1alpha1.ValidatedCommitStatusEnvironment{
				{Branch: vcsDev, AdvanceWhen: []promoterv1alpha1.CommitStatusSelector{{Key: "ci"}, {Key: "freeze"}}},
				{Branch: vcsProd, Validation: promoterv1alpha1.ValidationManual, AdvanceWhen: []promoterv1alpha1.CommitStatusSelector{{Key: "ci"}}},
			}
			ps := &promoterv1alpha1.PromotionStrategy{}
			ps.Spec.Environments = []promoterv1alpha1.Environment{{Branch: vcsDev}, {Branch: vcsProd}}
			settings := vcsEnvironmentSettings(vcs, ps)
			Expect(vcsAdvanceWhen(settings[vcsDev])).To(Equal([]string{"ci", "freeze"}))
			Expect(vcsAdvanceWhen(settings[vcsProd])).To(BeEmpty())

			Expect(vcsAdvancesWhen(vcs, "freeze")).To(BeTrue())
			Expect(vcsAdvancesWhen(vcs, "argocd-health")).To(BeFalse())
		})
	})

	Describe("which moves of a ref may rewind it", func() {
		It("plans the controller's own advance as a fast-forward", func() {
			dev := vcsSettled(vcsDev, vcsTagDev, "c", "c")
			plans, err := vcsPlanTags(ctx, graph, "f", []vcsEnvironment{dev}, vcsPlanTime)
			Expect(err).NotTo(HaveOccurred())
			Expect(plans[0].To).To(Equal("f"))
			Expect(plans[0].Rewind).To(BeFalse())
		})

		It("lets a validation rewind the ref", func() {
			dev := vcsSettled(vcsDev, vcsTagDev, "e", "e")
			dev.Validation = &vcsValidation{Sha: "b", By: "jane@example.com"}
			plans, err := vcsPlanTags(ctx, graph, "f", []vcsEnvironment{dev}, vcsPlanTime)
			Expect(err).NotTo(HaveOccurred())
			Expect(plans[0].To).To(Equal("b"))
			Expect(plans[0].Rewind).To(BeTrue())
		})

		It("lets a ref be put back on a dry branch that was rewritten", func() {
			dev := vcsSettled(vcsDev, vcsTagDev, "e", "e")
			plans, err := vcsPlanTags(ctx, graph, "q", []vcsEnvironment{dev}, vcsPlanTime)
			Expect(err).NotTo(HaveOccurred())
			Expect(plans[0].To).To(Equal("q"))
			Expect(plans[0].Rewind).To(BeTrue())
		})
	})

	// These specs put the question "is DependentsSuccessfulCommitStatus a special case of this gate?" to both
	// gates' own decision functions, over every state of a two-environment pipeline on a linear history.
	Describe("compared with DependentsSuccessfulCommitStatus", func() {
		const (
			upstream   = vcsDev
			downstream = vcsProd
		)
		// The dry branch is a ─ b ─ c ─ d ─ e ─ f, and the downstream environment runs a.
		commits := []string{"b", "c", "d", "e", "f"}
		commitTime := func(sha string) metav1.Time {
			return metav1.NewTime(time.Date(2026, 1, 1, 0, 0, int(sha[0]-'a'), 0, time.UTC))
		}

		type scenario struct {
			upActive, upProposed, upNote string
			target                       string
			upHealthy                    bool
		}
		describe := func(s scenario) string {
			return fmt.Sprintf("upstream active=%s proposed=%s note=%q healthy=%t, downstream proposes %s", s.upActive, s.upProposed, s.upNote, s.upHealthy, s.target)
		}

		upstreamStatus := func(s scenario) promoterv1alpha1.EnvironmentStatus {
			phase := promoterv1alpha1.CommitPhaseSuccess
			if !s.upHealthy {
				phase = promoterv1alpha1.CommitPhasePending
			}
			status := vcsStatus(upstream, s.upActive, s.upProposed, phase)
			status.Active.Dry.CommitTime = commitTime(s.upActive)
			if s.upNote != "" {
				status = vcsWithNote(status, s.upNote)
			}
			return status
		}
		downstreamStatus := func(s scenario) promoterv1alpha1.EnvironmentStatus {
			status := vcsStatus(downstream, "a", s.target)
			status.Active.Dry.CommitTime = commitTime("a")
			return status
		}

		// oldGate is DependentsSuccessfulCommitStatus's verdict on the downstream environment's proposal.
		oldGate := func(s scenario) bool {
			dependencies, err := buildDAG([]promoterv1alpha1.DependentEnvironment{
				{Branch: upstream},
				{Branch: downstream, DependsOn: []string{upstream}},
			})
			Expect(err).NotTo(HaveOccurred())
			byBranch := map[string]promoterv1alpha1.EnvironmentStatus{upstream: upstreamStatus(s), downstream: downstreamStatus(s)}
			_, pending, _ := evaluateUpstreams(dependencies, downstream, s.target, commitTime("a"), byBranch)
			return !pending
		}

		// newGate is this gate's verdict on the same proposal, with the downstream environment's ref on the
		// commit its hydrator hydrated, as it is when every environment hydrates the head of the dry branch.
		// The upstream environment starts with what it had qualified before, if anything.
		newGate := func(s scenario, qualifiedBefore string) bool {
			up := vcsEnvironment{Branch: upstream, Status: upstreamStatus(s)}
			live, err := vcsLiveDrySha(up.Status, func() (bool, error) { return true, nil })
			Expect(err).NotTo(HaveOccurred())
			up.LiveDrySha = live
			if qualifiedBefore != "" {
				up.Qualified = vcsWatermark(qualifiedBefore)
			}
			up.Qualified, err = vcsQualify(ctx, graph, "f", up, vcsPlanTime)
			Expect(err).NotTo(HaveOccurred())

			down := vcsEnvironment{
				Branch:    downstream,
				Tag:       vcsTagProd,
				TagSha:    s.target,
				TagSource: promoterv1alpha1.ValidatedTagSourceAutomatic,
				DependsOn: []string{upstream},
				Status:    downstreamStatus(s),
			}
			gate, err := vcsEvaluateGate(ctx, graph, "f", "main", down, vcsByBranch(up, down))
			Expect(err).NotTo(HaveOccurred())
			return gate.Phase == promoterv1alpha1.CommitPhaseSuccess
		}

		// scenarios is every state in which the upstream environment's proposed commit is its active commit
		// or newer, and its note, when it has one, is its proposed commit or newer.
		scenarios := func() []scenario {
			var all []scenario
			for ai, active := range commits {
				for pi := ai; pi < len(commits); pi++ {
					notes := []string{""}
					notes = append(notes, commits[pi+1:]...)
					for _, note := range notes {
						for _, target := range commits {
							for _, healthy := range []bool{true, false} {
								all = append(all, scenario{upActive: active, upProposed: commits[pi], upNote: note, target: target, upHealthy: healthy})
							}
						}
					}
				}
			}
			return all
		}

		It("passes everything the older gate passes", func() {
			for _, s := range scenarios() {
				if oldGate(s) {
					Expect(newGate(s, "")).To(BeTrue(), "the older gate passes and this one does not: %s", describe(s))
				}
			}
		})

		It("is not the older gate: it also passes a commit the upstream environment runs healthily, or has moved past, once the upstream hydrator has moved on", func() {
			var onlyNew []scenario
			for _, s := range scenarios() {
				if newGate(s, "") && !oldGate(s) {
					onlyNew = append(onlyNew, s)
				}
			}
			Expect(onlyNew).NotTo(BeEmpty())
			sameCommit, newerCommit := 0, 0
			for _, s := range onlyNew {
				status := upstreamStatus(s)
				Expect(s.upHealthy).To(BeTrue(), describe(s))

				By("The upstream environment runs the proposed commit, or one that contains it: " + describe(s))
				live, err := vcsLiveDrySha(status, func() (bool, error) { return true, nil })
				Expect(err).NotTo(HaveOccurred())
				contains, err := graph.Contains(ctx, live, s.target)
				Expect(err).NotTo(HaveOccurred())
				Expect(contains).To(BeTrue(), describe(s))

				By("The older gate holds it because the upstream hydrator is on another commit")
				Expect(getEffectiveHydratedDrySha(status)).NotTo(Equal(s.target), describe(s))

				if live == s.target {
					sameCommit++
				} else {
					newerCommit++
				}
			}
			Expect(sameCommit).To(BeNumerically(">", 0), "the upstream environment runs exactly the proposed commit, and has a newer one proposed")
			Expect(newerCommit).To(BeNumerically(">", 0), "the upstream environment runs a newer commit")
		})

		It("is not the older gate: it keeps passing a commit the upstream environment qualified, when that environment turns unhealthy", func() {
			s := scenario{upActive: "c", upProposed: "c", target: "c", upHealthy: false}
			Expect(oldGate(s)).To(BeFalse())
			Expect(newGate(s, "")).To(BeFalse(), "nothing was qualified before")
			Expect(newGate(s, "c")).To(BeTrue(), "the qualification is latched")
		})
	})
})
