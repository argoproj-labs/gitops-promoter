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

package controller

import (
	"context"
	_ "embed"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/argoproj-labs/gitops-promoter/internal/types/argocd"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
	"k8s.io/apimachinery/pkg/api/errors"

	promoterConditions "github.com/argoproj-labs/gitops-promoter/internal/types/conditions"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"gopkg.in/yaml.v3"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
)

//go:embed testdata/PromotionStrategy.yaml
var testPromotionStrategyYAML string

var _ = Describe("PromotionStrategy Controller", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	Context("When unmarshalling the test data", func() {
		It("should unmarshal the PromotionStrategy resource", func() {
			err := unmarshalYamlStrict(testPromotionStrategyYAML, &promoterv1alpha1.PromotionStrategy{})
			Expect(err).ToNot(HaveOccurred())
		})
	})

	Context("When reconciling a resource with only the ordering gate configured", func() {
		Context("When git repo is not initialized", func() {
			var name string
			var promotionStrategy *promoterv1alpha1.PromotionStrategy

			BeforeEach(func() {
				By("Creating the resources")
				var scmSecret *v1.Secret
				var scmProvider *promoterv1alpha1.ScmProvider
				var gitRepo *promoterv1alpha1.GitRepository
				name, scmSecret, scmProvider, gitRepo, _, _, promotionStrategy = promotionStrategyResource(ctx, "promotion-strategy-no-commit-status", "default")

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				declareDependentsSuccessfulGate(promotionStrategy)
				Expect(k8sClient.Create(ctx, promotionStrategy)).To(Succeed())
				createDependentsSuccessfulCommitStatus(ctx, promotionStrategy)
			})

			AfterEach(func() {
				By("Cleaning up resources")
				_ = k8sClient.Delete(ctx, promotionStrategy)
			})

			It("should fail if we don't set up the git repo", func() {
				typeNamespacedName := types.NamespacedName{
					Name:      name,
					Namespace: "default",
				}

				By("Checking that the PromotionStrategy is in an error state due to missing git repo")
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, promotionStrategy)
					g.Expect(err).To(Succeed())
					cond := meta.FindStatusCondition(promotionStrategy.Status.Conditions, string(promoterConditions.Ready))
					g.Expect(cond).ToNot(BeNil())
					g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
					g.Expect(cond.Reason).To(Equal(string(promoterConditions.ChangeTransferPolicyNotReady)))
					g.Expect(cond.Message).To(ContainSubstring("failed to get SHAs"))
				}, constants.EventuallyTimeout).Should(Succeed())
			})
		})

		Context("When git repo is initialized", func() {
			var name string
			var gitRepo *promoterv1alpha1.GitRepository
			var promotionStrategy *promoterv1alpha1.PromotionStrategy
			var typeNamespacedName types.NamespacedName
			var ctpDev, ctpStaging, ctpProd promoterv1alpha1.ChangeTransferPolicy
			var pullRequestDev, pullRequestStaging, pullRequestProd promoterv1alpha1.PullRequest

			BeforeEach(func() {
				By("Creating the resources")
				var scmSecret *v1.Secret
				var scmProvider *promoterv1alpha1.ScmProvider
				name, scmSecret, scmProvider, gitRepo, _, _, promotionStrategy = promotionStrategyResource(ctx, "promotion-strategy-no-commit-status", "default")
				setupInitialTestGitRepoOnServer(ctx, gitRepo)

				typeNamespacedName = types.NamespacedName{
					Name:      name,
					Namespace: "default",
				}
				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				declareDependentsSuccessfulGate(promotionStrategy)
				Expect(k8sClient.Create(ctx, promotionStrategy)).To(Succeed())
				createDependentsSuccessfulCommitStatus(ctx, promotionStrategy)

				// Initialize empty structs for use in tests
				ctpDev = promoterv1alpha1.ChangeTransferPolicy{}
				ctpStaging = promoterv1alpha1.ChangeTransferPolicy{}
				ctpProd = promoterv1alpha1.ChangeTransferPolicy{}
				pullRequestDev = promoterv1alpha1.PullRequest{}
				pullRequestStaging = promoterv1alpha1.PullRequest{}
				pullRequestProd = promoterv1alpha1.PullRequest{}
			})

			AfterEach(func() {
				By("Cleaning up resources")
				_ = k8sClient.Delete(ctx, promotionStrategy)
			})

			It("should successfully reconcile the resource", func() {
				By("Checking that all the ChangeTransferPolicies are created and PRs are created and in their proper state with updated statuses and proper sha's")
				Eventually(func(g Gomega) {
					_ = k8sClient.Get(ctx, typeNamespacedName, promotionStrategy)

					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[0].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpDev)
					g.Expect(err).To(Succeed())

					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[1].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpStaging)
					g.Expect(err).To(Succeed())

					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[2].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpProd)
					g.Expect(err).To(Succeed())

					prName := scmTarget.prName(gitRepo, ctpDev.Spec.ProposedBranch, ctpDev.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestDev)
					g.Expect(err).To(HaveOccurred())
					g.Expect(errors.IsNotFound(err)).To(BeTrue())

					prName = scmTarget.prName(gitRepo, ctpStaging.Spec.ProposedBranch, ctpStaging.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestStaging)
					g.Expect(err).To(HaveOccurred())
					g.Expect(errors.IsNotFound(err)).To(BeTrue())

					prName = scmTarget.prName(gitRepo, ctpProd.Spec.ProposedBranch, ctpProd.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestProd)
					g.Expect(err).To(HaveOccurred())
					g.Expect(errors.IsNotFound(err)).To(BeTrue())

					g.Expect(promotionStrategy.Status.Environments).To(HaveLen(3))

					// By("Checking that the ChangeTransferPolicy for development has shas that are not empty, meaning we have reconciled the resource")
					g.Expect(ctpDev.Status.Proposed.Dry.Sha).To(Not(BeEmpty()))
					g.Expect(ctpDev.Status.Active.Dry.Sha).To(Not(BeEmpty()))
					g.Expect(ctpDev.Status.Proposed.Hydrated.Sha).To(Not(BeEmpty()))
					g.Expect(ctpDev.Status.Active.Hydrated.Sha).To(Not(BeEmpty()))

					// By("Checking that the ChangeTransferPolicy for staging has shas that are not empty, meaning we have reconciled the resource")
					g.Expect(ctpStaging.Status.Proposed.Dry.Sha).To(Not(BeEmpty()))
					g.Expect(ctpStaging.Status.Active.Dry.Sha).To(Not(BeEmpty()))
					g.Expect(ctpStaging.Status.Proposed.Hydrated.Sha).To(Not(BeEmpty()))
					g.Expect(ctpStaging.Status.Active.Hydrated.Sha).To(Not(BeEmpty()))

					// By("Checking that the ChangeTransferPolicy for production has shas that are not empty, meaning we have reconciled the resource")
					g.Expect(ctpProd.Status.Proposed.Dry.Sha).To(Not(BeEmpty()))
					g.Expect(ctpProd.Status.Active.Dry.Sha).To(Not(BeEmpty()))
					g.Expect(ctpProd.Status.Proposed.Hydrated.Sha).To(Not(BeEmpty()))
					g.Expect(ctpProd.Status.Active.Hydrated.Sha).To(Not(BeEmpty()))

					// By("Checking that the PromotionStrategy for development environment has the correct sha values from the ChangeTransferPolicy")
					g.Expect(ctpDev.Spec.ActiveBranch).To(Equal(testBranchDevelopment))
					g.Expect(ctpDev.Spec.ProposedBranch).To(Equal(testBranchDevelopmentNext))
					g.Expect(promotionStrategy.Status.Environments[0].Active.Dry.Sha).To(Equal(ctpDev.Status.Active.Dry.Sha))
					g.Expect(promotionStrategy.Status.Environments[0].Active.Hydrated.Sha).To(Equal(ctpDev.Status.Active.Hydrated.Sha))
					g.Expect(utils.AreCommitStatusesPassing(promotionStrategy.Status.Environments[0].Active.CommitStatuses)).To(BeTrue())
					g.Expect(promotionStrategy.Status.Environments[0].Proposed.Dry.Sha).To(Equal(ctpDev.Status.Proposed.Dry.Sha))
					g.Expect(promotionStrategy.Status.Environments[0].Proposed.Hydrated.Sha).To(Equal(ctpDev.Status.Proposed.Hydrated.Sha))
					// The proposed environment has no in-flight change (active and proposed dry SHAs match),
					// so the DAG ordering gate was never evaluated by the DAG controller; the
					// ChangeTransferPolicy reports the placeholder pending status for the unreported CommitStatus.
					g.Expect(promotionStrategy.Status.Environments[0].Proposed.CommitStatuses).To(Equal(
						[]promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{
							{
								Key:         promoterv1alpha1.DependentsSuccessfulCommitStatusKey,
								Phase:       string(promoterv1alpha1.CommitPhasePending),
								Description: "Waiting for status to be reported",
							},
						},
					))

					// By("Checking that the PromotionStrategy for staging environment has the correct sha values from the ChangeTransferPolicy")
					g.Expect(ctpStaging.Spec.ActiveBranch).To(Equal(testBranchStaging))
					g.Expect(ctpStaging.Spec.ProposedBranch).To(Equal("environment/staging-next"))
					g.Expect(promotionStrategy.Status.Environments[1].Active.Dry.Sha).To(Equal(ctpStaging.Status.Active.Dry.Sha))
					g.Expect(promotionStrategy.Status.Environments[1].Active.Hydrated.Sha).To(Equal(ctpStaging.Status.Active.Hydrated.Sha))
					g.Expect(utils.AreCommitStatusesPassing(promotionStrategy.Status.Environments[1].Active.CommitStatuses)).To(BeTrue())
					g.Expect(promotionStrategy.Status.Environments[1].Proposed.Dry.Sha).To(Equal(ctpStaging.Status.Proposed.Dry.Sha))
					g.Expect(promotionStrategy.Status.Environments[1].Proposed.Hydrated.Sha).To(Equal(ctpStaging.Status.Proposed.Hydrated.Sha))
					// The proposed environment has no in-flight change (active and proposed dry SHAs match),
					// so the DAG ordering gate was never evaluated by the DAG controller; the
					// ChangeTransferPolicy reports the placeholder pending status for the unreported CommitStatus.
					g.Expect(promotionStrategy.Status.Environments[1].Proposed.CommitStatuses).To(Equal(
						[]promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{
							{
								Key:         promoterv1alpha1.DependentsSuccessfulCommitStatusKey,
								Phase:       string(promoterv1alpha1.CommitPhasePending),
								Description: "Waiting for status to be reported",
							},
						},
					))

					// By("Checking that the PromotionStrategy for production environment has the correct sha values from the ChangeTransferPolicy")
					g.Expect(ctpProd.Spec.ActiveBranch).To(Equal(testBranchProduction))
					g.Expect(ctpProd.Spec.ProposedBranch).To(Equal("environment/production-next"))
					g.Expect(promotionStrategy.Status.Environments[2].Active.Dry.Sha).To(Equal(ctpProd.Status.Active.Dry.Sha))
					g.Expect(promotionStrategy.Status.Environments[2].Active.Hydrated.Sha).To(Equal(ctpProd.Status.Active.Hydrated.Sha))
					g.Expect(utils.AreCommitStatusesPassing(promotionStrategy.Status.Environments[2].Active.CommitStatuses)).To(BeTrue())
					g.Expect(promotionStrategy.Status.Environments[2].Proposed.Dry.Sha).To(Equal(ctpProd.Status.Proposed.Dry.Sha))
					g.Expect(promotionStrategy.Status.Environments[2].Proposed.Hydrated.Sha).To(Equal(ctpProd.Status.Proposed.Hydrated.Sha))
					// The proposed environment has no in-flight change (active and proposed dry SHAs match),
					// so the DAG ordering gate was never evaluated by the DAG controller; the
					// ChangeTransferPolicy reports the placeholder pending status for the unreported CommitStatus.
					g.Expect(promotionStrategy.Status.Environments[2].Proposed.CommitStatuses).To(Equal(
						[]promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{
							{
								Key:         promoterv1alpha1.DependentsSuccessfulCommitStatusKey,
								Phase:       string(promoterv1alpha1.CommitPhasePending),
								Description: "Waiting for status to be reported",
							},
						},
					))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Adding a pending commit")
				gitPath, err := os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())
				makeChangeAndHydrateRepo(gitPath, gitRepo, "this is a change to bump image\n\nThis is the body\nThis is a newline", "added pending commit from dry sha")

				By("Checking that the CTPs have reconciled and picked up the new commits")
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[0].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpDev)
					g.Expect(err).To(Succeed())

					g.Expect(ctpDev.Status.Proposed.Dry.Subject).To(Equal("this is a change to bump image"))
					g.Expect(ctpDev.Status.Proposed.Dry.Body).To(Equal("This is the body\nThis is a newline"))
					g.Expect(ctpDev.Status.Proposed.Dry.References[0].Commit.Subject).To(Equal("This is a fix for an upstream issue"))
					g.Expect(ctpDev.Status.Proposed.Dry.References[0].Commit.Body).To(Equal("This is a body of the commit"))
					g.Expect(ctpDev.Status.Proposed.Dry.References[0].Commit.Sha).To(Equal("c4c862564afe56abf8cc8ac683eee3dc8bf96108"))

					g.Expect(ctpDev.Status.Proposed.Hydrated.Subject).To(Equal("added pending commit from dry sha"))
					g.Expect(ctpDev.Status.Proposed.Hydrated.Body).To(ContainSubstring(""))

					scmTarget.expectPromotionMergeCommit(g, ctpDev.Status.Active.Hydrated)
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Checking that the pull request for the development, staging, and production environments are closed")
				Eventually(func(g Gomega) {
					// The PRs should eventually close because of no commit status checks configured
					prName := scmTarget.prName(gitRepo, ctpDev.Spec.ProposedBranch, ctpDev.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestDev)
					g.Expect(err).To(HaveOccurred())
					g.Expect(errors.IsNotFound(err)).To(BeTrue())

					prName = scmTarget.prName(gitRepo, ctpStaging.Spec.ProposedBranch, ctpStaging.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestStaging)
					g.Expect(err).To(HaveOccurred())
					g.Expect(errors.IsNotFound(err)).To(BeTrue())

					prName = scmTarget.prName(gitRepo, ctpProd.Spec.ProposedBranch, ctpProd.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestProd)
					g.Expect(err).To(HaveOccurred())
					g.Expect(errors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())

				// We shouldn't check for non-nil PRs, because promotion may just happen too fast for us to catch them
				// before they're merged. We should improve this test to check something more useful, like whether the
				// commits were updated on the active branches.
				// Eventually(func(g Gomega) {
				// 	err := k8sClient.Get(ctx, types.NamespacedName{
				// 		Name:      promotionStrategy.Name,
				// 		Namespace: promotionStrategy.Namespace,
				// 	}, promotionStrategy)
				// 	g.Expect(err).To(Succeed())
				// 	g.Expect(promotionStrategy.Status.Environments[0].PullRequest).To(Not(BeNil()))
				// 	g.Expect(promotionStrategy.Status.Environments[0].PullRequest.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				// 	g.Expect(promotionStrategy.Status.Environments[1].PullRequest).To(Not(BeNil()))
				// 	g.Expect(promotionStrategy.Status.Environments[1].PullRequest.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				// 	g.Expect(promotionStrategy.Status.Environments[2].PullRequest).To(Not(BeNil()))
				// 	g.Expect(promotionStrategy.Status.Environments[2].PullRequest.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				// }, constants.EventuallyTimeout).Should(Succeed())

				By("Checking that the pull request for the development, staging, and production environments are closed and their statuses preserved")
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[0].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpDev)
					g.Expect(err).To(Succeed())
					g.Expect(ctpDev.Status.PullRequest).ToNot(BeNil(), "CTP should preserve PR status after PR is merged/deleted")
					g.Expect(ctpDev.Status.PullRequest.State).To(Equal(promoterv1alpha1.PullRequestMerged), "PR state should be 'merged'")
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[1].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpStaging)
					g.Expect(err).To(Succeed())
					g.Expect(ctpStaging.Status.PullRequest).ToNot(BeNil(), "CTP should preserve PR status after PR is merged/deleted")
					g.Expect(ctpStaging.Status.PullRequest.State).To(Equal(promoterv1alpha1.PullRequestMerged), "PR state should be 'merged'")
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[2].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpProd)
					g.Expect(err).To(Succeed())
					g.Expect(ctpProd.Status.PullRequest).ToNot(BeNil(), "CTP should preserve PR status after PR is merged/deleted")
					g.Expect(ctpProd.Status.PullRequest.State).To(Equal(promoterv1alpha1.PullRequestMerged), "PR state should be 'merged'")
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      promotionStrategy.Name,
						Namespace: promotionStrategy.Namespace,
					}, promotionStrategy)
					g.Expect(err).To(Succeed())
					g.Expect(promotionStrategy.Status.Environments[0].PullRequest).ToNot(BeNil(), "PromotionStrategy should preserve PR status")
					g.Expect(promotionStrategy.Status.Environments[0].PullRequest.State).To(Equal(promoterv1alpha1.PullRequestMerged), "PR state should be merged")
					g.Expect(promotionStrategy.Status.Environments[1].PullRequest).ToNot(BeNil(), "PromotionStrategy should preserve PR status")
					g.Expect(promotionStrategy.Status.Environments[1].PullRequest.State).To(Equal(promoterv1alpha1.PullRequestMerged), "PR state should be merged")
					g.Expect(promotionStrategy.Status.Environments[2].PullRequest).ToNot(BeNil(), "PromotionStrategy should preserve PR status")
					g.Expect(promotionStrategy.Status.Environments[2].PullRequest.State).To(Equal(promoterv1alpha1.PullRequestMerged), "PR state should be merged")
				}, constants.EventuallyTimeout).Should(Succeed())
			})
		})

		Context("When using ClusterScmProvider", func() {
			var name string
			var gitRepo *promoterv1alpha1.GitRepository
			var promotionStrategy *promoterv1alpha1.PromotionStrategy
			var clusterScmProvider *promoterv1alpha1.ClusterScmProvider
			var typeNamespacedName types.NamespacedName
			var ctpDev, ctpStaging, ctpProd promoterv1alpha1.ChangeTransferPolicy
			var pullRequestDev, pullRequestStaging, pullRequestProd promoterv1alpha1.PullRequest

			BeforeEach(func() {
				By("Creating the resources")
				var scmSecret *v1.Secret
				var scmProvider *promoterv1alpha1.ScmProvider
				name, scmSecret, scmProvider, gitRepo, _, _, promotionStrategy = promotionStrategyResource(ctx, "promotion-strategy-no-commit-status", "default")
				setupInitialTestGitRepoOnServer(ctx, gitRepo)

				// Reuse the provider-specific Spec the factory built for ScmProvider so ClusterScmProvider
				// points at the same SCM target (fake or scmserver).
				clusterScmProvider = &promoterv1alpha1.ClusterScmProvider{
					TypeMeta:  metav1.TypeMeta{},
					Name:      name,
					Namespace: "default",
					Spec:      *scmProvider.GetSpec(),
					Status:    promoterv1alpha1.ScmProviderStatus{},
				}
				gitRepo.Spec.ScmProviderRef = promoterv1alpha1.ScmProviderObjectReference{
					Kind: promoterv1alpha1.ClusterScmProviderKind,
					Name: name,
				}

				typeNamespacedName = types.NamespacedName{
					Name:      name,
					Namespace: "default",
				}
				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, clusterScmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				declareDependentsSuccessfulGate(promotionStrategy)
				Expect(k8sClient.Create(ctx, promotionStrategy)).To(Succeed())
				createDependentsSuccessfulCommitStatus(ctx, promotionStrategy)

				// Initialize empty structs for use in tests
				ctpDev = promoterv1alpha1.ChangeTransferPolicy{}
				ctpStaging = promoterv1alpha1.ChangeTransferPolicy{}
				ctpProd = promoterv1alpha1.ChangeTransferPolicy{}
				pullRequestDev = promoterv1alpha1.PullRequest{}
				pullRequestStaging = promoterv1alpha1.PullRequest{}
				pullRequestProd = promoterv1alpha1.PullRequest{}
			})

			AfterEach(func() {
				By("Cleaning up resources")
				_ = k8sClient.Delete(ctx, promotionStrategy)
			})

			It("should successfully reconcile the resource using a ClusterScmProvider", func() {
				By("Checking that all the ChangeTransferPolicies are created and PRs are created and in their proper state with updated statuses and proper sha's")
				Eventually(func(g Gomega) {
					_ = k8sClient.Get(ctx, typeNamespacedName, promotionStrategy)

					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[0].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpDev)
					g.Expect(err).To(Succeed())

					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[1].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpStaging)
					g.Expect(err).To(Succeed())

					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[2].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpProd)
					g.Expect(err).To(Succeed())

					prName := scmTarget.prName(gitRepo, ctpDev.Spec.ProposedBranch, ctpDev.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestDev)
					g.Expect(err).To(HaveOccurred())
					g.Expect(errors.IsNotFound(err)).To(BeTrue())

					prName = scmTarget.prName(gitRepo, ctpStaging.Spec.ProposedBranch, ctpStaging.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestStaging)
					g.Expect(err).To(HaveOccurred())
					g.Expect(errors.IsNotFound(err)).To(BeTrue())

					prName = scmTarget.prName(gitRepo, ctpProd.Spec.ProposedBranch, ctpProd.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestProd)
					g.Expect(err).To(HaveOccurred())
					g.Expect(errors.IsNotFound(err)).To(BeTrue())

					g.Expect(promotionStrategy.Status.Environments).To(HaveLen(3))

					// By("Checking that the ChangeTransferPolicy for development has shas that are not empty, meaning we have reconciled the resource")
					g.Expect(ctpDev.Status.Proposed.Dry.Sha).To(Not(BeEmpty()))
					g.Expect(ctpDev.Status.Active.Dry.Sha).To(Not(BeEmpty()))
					g.Expect(ctpDev.Status.Proposed.Hydrated.Sha).To(Not(BeEmpty()))
					g.Expect(ctpDev.Status.Active.Hydrated.Sha).To(Not(BeEmpty()))

					// By("Checking that the ChangeTransferPolicy for staging has shas that are not empty, meaning we have reconciled the resource")
					g.Expect(ctpStaging.Status.Proposed.Dry.Sha).To(Not(BeEmpty()))
					g.Expect(ctpStaging.Status.Active.Dry.Sha).To(Not(BeEmpty()))
					g.Expect(ctpStaging.Status.Proposed.Hydrated.Sha).To(Not(BeEmpty()))
					g.Expect(ctpStaging.Status.Active.Hydrated.Sha).To(Not(BeEmpty()))

					// By("Checking that the ChangeTransferPolicy for production has shas that are not empty, meaning we have reconciled the resource")
					g.Expect(ctpProd.Status.Proposed.Dry.Sha).To(Not(BeEmpty()))
					g.Expect(ctpProd.Status.Active.Dry.Sha).To(Not(BeEmpty()))
					g.Expect(ctpProd.Status.Proposed.Hydrated.Sha).To(Not(BeEmpty()))
					g.Expect(ctpProd.Status.Active.Hydrated.Sha).To(Not(BeEmpty()))

					// By("Checking that the PromotionStrategy for development environment has the correct sha values from the ChangeTransferPolicy")
					g.Expect(ctpDev.Spec.ActiveBranch).To(Equal(testBranchDevelopment))
					g.Expect(ctpDev.Spec.ProposedBranch).To(Equal(testBranchDevelopmentNext))
					g.Expect(promotionStrategy.Status.Environments[0].Active.Dry.Sha).To(Equal(ctpDev.Status.Active.Dry.Sha))
					g.Expect(promotionStrategy.Status.Environments[0].Active.Hydrated.Sha).To(Equal(ctpDev.Status.Active.Hydrated.Sha))
					g.Expect(utils.AreCommitStatusesPassing(promotionStrategy.Status.Environments[0].Active.CommitStatuses)).To(BeTrue())
					g.Expect(promotionStrategy.Status.Environments[0].Proposed.Dry.Sha).To(Equal(ctpDev.Status.Proposed.Dry.Sha))
					g.Expect(promotionStrategy.Status.Environments[0].Proposed.Hydrated.Sha).To(Equal(ctpDev.Status.Proposed.Hydrated.Sha))
					// The proposed environment has no in-flight change (active and proposed dry SHAs match),
					// so the DAG ordering gate was never evaluated by the DAG controller; the
					// ChangeTransferPolicy reports the placeholder pending status for the unreported CommitStatus.
					g.Expect(promotionStrategy.Status.Environments[0].Proposed.CommitStatuses).To(Equal(
						[]promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{
							{
								Key:         promoterv1alpha1.DependentsSuccessfulCommitStatusKey,
								Phase:       string(promoterv1alpha1.CommitPhasePending),
								Description: "Waiting for status to be reported",
							},
						},
					))

					// By("Checking that the PromotionStrategy for staging environment has the correct sha values from the ChangeTransferPolicy")
					g.Expect(ctpStaging.Spec.ActiveBranch).To(Equal(testBranchStaging))
					g.Expect(ctpStaging.Spec.ProposedBranch).To(Equal("environment/staging-next"))
					g.Expect(promotionStrategy.Status.Environments[1].Active.Dry.Sha).To(Equal(ctpStaging.Status.Active.Dry.Sha))
					g.Expect(promotionStrategy.Status.Environments[1].Active.Hydrated.Sha).To(Equal(ctpStaging.Status.Active.Hydrated.Sha))
					g.Expect(utils.AreCommitStatusesPassing(promotionStrategy.Status.Environments[1].Active.CommitStatuses)).To(BeTrue())
					g.Expect(promotionStrategy.Status.Environments[1].Proposed.Dry.Sha).To(Equal(ctpStaging.Status.Proposed.Dry.Sha))
					g.Expect(promotionStrategy.Status.Environments[1].Proposed.Hydrated.Sha).To(Equal(ctpStaging.Status.Proposed.Hydrated.Sha))
					// The proposed environment has no in-flight change (active and proposed dry SHAs match),
					// so the DAG ordering gate was never evaluated by the DAG controller; the
					// ChangeTransferPolicy reports the placeholder pending status for the unreported CommitStatus.
					g.Expect(promotionStrategy.Status.Environments[1].Proposed.CommitStatuses).To(Equal(
						[]promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{
							{
								Key:         promoterv1alpha1.DependentsSuccessfulCommitStatusKey,
								Phase:       string(promoterv1alpha1.CommitPhasePending),
								Description: "Waiting for status to be reported",
							},
						},
					))

					// By("Checking that the PromotionStrategy for production environment has the correct sha values from the ChangeTransferPolicy")
					g.Expect(ctpProd.Spec.ActiveBranch).To(Equal(testBranchProduction))
					g.Expect(ctpProd.Spec.ProposedBranch).To(Equal("environment/production-next"))
					g.Expect(promotionStrategy.Status.Environments[2].Active.Dry.Sha).To(Equal(ctpProd.Status.Active.Dry.Sha))
					g.Expect(promotionStrategy.Status.Environments[2].Active.Hydrated.Sha).To(Equal(ctpProd.Status.Active.Hydrated.Sha))
					g.Expect(utils.AreCommitStatusesPassing(promotionStrategy.Status.Environments[2].Active.CommitStatuses)).To(BeTrue())
					g.Expect(promotionStrategy.Status.Environments[2].Proposed.Dry.Sha).To(Equal(ctpProd.Status.Proposed.Dry.Sha))
					g.Expect(promotionStrategy.Status.Environments[2].Proposed.Hydrated.Sha).To(Equal(ctpProd.Status.Proposed.Hydrated.Sha))
					// The proposed environment has no in-flight change (active and proposed dry SHAs match),
					// so the DAG ordering gate was never evaluated by the DAG controller; the
					// ChangeTransferPolicy reports the placeholder pending status for the unreported CommitStatus.
					g.Expect(promotionStrategy.Status.Environments[2].Proposed.CommitStatuses).To(Equal(
						[]promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{
							{
								Key:         promoterv1alpha1.DependentsSuccessfulCommitStatusKey,
								Phase:       string(promoterv1alpha1.CommitPhasePending),
								Description: "Waiting for status to be reported",
							},
						},
					))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Adding a pending commit")
				gitPath, err := os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())
				makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")

				By("Checking that the pull requests were created and merged (they may auto-merge too fast to observe in open state)")
				// With automatic webhooks, PRs may be created and auto-merged before we can observe them in the open state.
				// Instead, we verify the final outcome: promotions completed and PRs are deleted.

				By("Checking that the pull request for the development, staging, and production environments are closed")
				Eventually(func(g Gomega) {
					// The PRs should eventually close because of no commit status checks configured
					prName := scmTarget.prName(gitRepo, ctpDev.Spec.ProposedBranch, ctpDev.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestDev)
					g.Expect(err).To(HaveOccurred())
					g.Expect(errors.IsNotFound(err)).To(BeTrue())

					prName = scmTarget.prName(gitRepo, ctpStaging.Spec.ProposedBranch, ctpStaging.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestStaging)
					g.Expect(err).To(HaveOccurred())
					g.Expect(errors.IsNotFound(err)).To(BeTrue())

					prName = scmTarget.prName(gitRepo, ctpProd.Spec.ProposedBranch, ctpProd.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestProd)
					g.Expect(err).To(HaveOccurred())
					g.Expect(errors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())
			})
		})

		// Happens when there is no hydrator.metadata on the active branch such as when the branch was just initialized and is empty
		Context("When active branch has no hydrator metadata", func() {
			var name string
			var gitRepo *promoterv1alpha1.GitRepository
			var promotionStrategy *promoterv1alpha1.PromotionStrategy
			var typeNamespacedName types.NamespacedName
			var ctpDev, ctpStaging, ctpProd promoterv1alpha1.ChangeTransferPolicy
			var pullRequestDev, pullRequestStaging, pullRequestProd promoterv1alpha1.PullRequest

			BeforeEach(func() {
				By("Creating the resources")
				var scmSecret *v1.Secret
				var scmProvider *promoterv1alpha1.ScmProvider
				name, scmSecret, scmProvider, gitRepo, _, _, promotionStrategy = promotionStrategyResource(ctx, "promotion-strategy-no-commit-status", "default")
				setupInitialTestGitRepoWithoutActiveMetadata(gitRepo)

				typeNamespacedName = types.NamespacedName{
					Name:      name,
					Namespace: "default",
				}
				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				declareDependentsSuccessfulGate(promotionStrategy)
				Expect(k8sClient.Create(ctx, promotionStrategy)).To(Succeed())
				createDependentsSuccessfulCommitStatus(ctx, promotionStrategy)

				// Initialize empty structs for use in tests
				ctpDev = promoterv1alpha1.ChangeTransferPolicy{}
				ctpStaging = promoterv1alpha1.ChangeTransferPolicy{}
				ctpProd = promoterv1alpha1.ChangeTransferPolicy{}
				pullRequestDev = promoterv1alpha1.PullRequest{}
				pullRequestStaging = promoterv1alpha1.PullRequest{}
				pullRequestProd = promoterv1alpha1.PullRequest{}
			})

			AfterEach(func() {
				By("Cleaning up resources")
				_ = k8sClient.Delete(ctx, promotionStrategy)
			})

			It("should successfully reconcile the resource with no active dry sha", func() {
				By("Checking that all the ChangeTransferPolicies are created and PRs are created and in their proper state with updated statuses and proper sha's")
				Eventually(func(g Gomega) {
					_ = k8sClient.Get(ctx, typeNamespacedName, promotionStrategy)

					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[0].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpDev)
					g.Expect(err).To(Succeed())

					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[1].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpStaging)
					g.Expect(err).To(Succeed())

					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[2].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpProd)
					g.Expect(err).To(Succeed())

					prName := scmTarget.prName(gitRepo, ctpDev.Spec.ProposedBranch, ctpDev.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestDev)
					g.Expect(err).To(HaveOccurred())
					g.Expect(errors.IsNotFound(err)).To(BeTrue())

					prName = scmTarget.prName(gitRepo, ctpStaging.Spec.ProposedBranch, ctpStaging.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestStaging)
					g.Expect(err).To(HaveOccurred())
					g.Expect(errors.IsNotFound(err)).To(BeTrue())

					prName = scmTarget.prName(gitRepo, ctpProd.Spec.ProposedBranch, ctpProd.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestProd)
					g.Expect(err).To(HaveOccurred())
					g.Expect(errors.IsNotFound(err)).To(BeTrue())

					g.Expect(promotionStrategy.Status.Environments).To(HaveLen(3))

					// By("Checking that the ChangeTransferPolicy for development has shas that are not empty, meaning we have reconciled the resource")
					// Active dry sha should be the same as proposed dry sha because we should have merged the branch with hydrator.metadata.
					g.Expect(ctpDev.Status.Proposed.Dry.Sha).To(Not(BeEmpty()))
					g.Expect(ctpDev.Status.Active.Dry.Sha).To(Equal(ctpDev.Status.Proposed.Dry.Sha))
					g.Expect(ctpDev.Status.Proposed.Hydrated.Sha).To(Not(BeEmpty()))
					g.Expect(ctpDev.Status.Active.Hydrated.Sha).To(Not(BeEmpty()))

					// By("Checking that the ChangeTransferPolicy for staging has shas that are not empty, meaning we have reconciled the resource")
					// Active dry sha should be the same as proposed dry sha because we should have merged the branch with hydrator.metadata.
					g.Expect(ctpStaging.Status.Proposed.Dry.Sha).To(Not(BeEmpty()))
					g.Expect(ctpStaging.Status.Active.Dry.Sha).To(Equal(ctpStaging.Status.Proposed.Dry.Sha))
					g.Expect(ctpStaging.Status.Proposed.Hydrated.Sha).To(Not(BeEmpty()))
					g.Expect(ctpStaging.Status.Active.Hydrated.Sha).To(Not(BeEmpty()))

					// By("Checking that the ChangeTransferPolicy for production has shas that are not empty, meaning we have reconciled the resource")
					// Active dry sha should be the same as proposed dry sha because we should have merged the branch with hydrator.metadata.
					g.Expect(ctpProd.Status.Proposed.Dry.Sha).To(Not(BeEmpty()))
					g.Expect(ctpProd.Status.Active.Dry.Sha).To(Equal(ctpProd.Status.Proposed.Dry.Sha))
					g.Expect(ctpProd.Status.Proposed.Hydrated.Sha).To(Not(BeEmpty()))
					g.Expect(ctpProd.Status.Active.Hydrated.Sha).To(Not(BeEmpty()))

					// By("Checking that the PromotionStrategy for development environment has the correct sha values from the ChangeTransferPolicy")
					g.Expect(ctpDev.Spec.ActiveBranch).To(Equal(testBranchDevelopment))
					g.Expect(ctpDev.Spec.ProposedBranch).To(Equal(testBranchDevelopmentNext))
					g.Expect(promotionStrategy.Status.Environments[0].Active.Dry.Sha).To(Equal(promotionStrategy.Status.Environments[0].Proposed.Dry.Sha))
					g.Expect(promotionStrategy.Status.Environments[0].Active.Hydrated.Sha).To(Equal(ctpDev.Status.Active.Hydrated.Sha))
					g.Expect(utils.AreCommitStatusesPassing(promotionStrategy.Status.Environments[0].Active.CommitStatuses)).To(BeTrue())
					g.Expect(promotionStrategy.Status.Environments[0].Proposed.Dry.Sha).To(Equal(ctpDev.Status.Proposed.Dry.Sha))
					g.Expect(promotionStrategy.Status.Environments[0].Proposed.Hydrated.Sha).To(Equal(ctpDev.Status.Proposed.Hydrated.Sha))
					// The DAG ordering gate reflects the last time it was evaluated: environment/development once had an
					// in-flight change, and the DAG controller recorded success for all upstreams before active caught
					// up to proposed. The controller no longer re-evaluates a no-op environment, so this stale-but-real
					// success record is what the ChangeTransferPolicy reports.
					g.Expect(promotionStrategy.Status.Environments[0].Proposed.CommitStatuses).To(Equal(
						[]promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{
							{
								Key:         promoterv1alpha1.DependentsSuccessfulCommitStatusKey,
								Phase:       string(promoterv1alpha1.CommitPhaseSuccess),
								Description: "environment/development - all dependent environments promoted and successful",
							},
						},
					))

					// By("Checking that the PromotionStrategy for staging environment has the correct sha values from the ChangeTransferPolicy")
					g.Expect(ctpStaging.Spec.ActiveBranch).To(Equal(testBranchStaging))
					g.Expect(ctpStaging.Spec.ProposedBranch).To(Equal("environment/staging-next"))
					g.Expect(promotionStrategy.Status.Environments[1].Active.Dry.Sha).To(Equal(promotionStrategy.Status.Environments[1].Proposed.Dry.Sha))
					g.Expect(promotionStrategy.Status.Environments[1].Active.Hydrated.Sha).To(Equal(ctpStaging.Status.Active.Hydrated.Sha))
					g.Expect(utils.AreCommitStatusesPassing(promotionStrategy.Status.Environments[1].Active.CommitStatuses)).To(BeTrue())
					g.Expect(promotionStrategy.Status.Environments[1].Proposed.Dry.Sha).To(Equal(ctpStaging.Status.Proposed.Dry.Sha))
					g.Expect(promotionStrategy.Status.Environments[1].Proposed.Hydrated.Sha).To(Equal(ctpStaging.Status.Proposed.Hydrated.Sha))
					// The DAG ordering gate reflects the last time it was evaluated: environment/staging once had an
					// in-flight change, and the DAG controller recorded success for all upstreams before active caught
					// up to proposed. The controller no longer re-evaluates a no-op environment, so this stale-but-real
					// success record is what the ChangeTransferPolicy reports.
					g.Expect(promotionStrategy.Status.Environments[1].Proposed.CommitStatuses).To(Equal(
						[]promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{
							{
								Key:         promoterv1alpha1.DependentsSuccessfulCommitStatusKey,
								Phase:       string(promoterv1alpha1.CommitPhaseSuccess),
								Description: "environment/staging - all dependent environments promoted and successful",
							},
						},
					))

					// By("Checking that the PromotionStrategy for production environment has the correct sha values from the ChangeTransferPolicy")
					g.Expect(ctpProd.Spec.ActiveBranch).To(Equal(testBranchProduction))
					g.Expect(ctpProd.Spec.ProposedBranch).To(Equal("environment/production-next"))
					g.Expect(promotionStrategy.Status.Environments[2].Active.Dry.Sha).To(Equal(promotionStrategy.Status.Environments[2].Proposed.Dry.Sha))
					g.Expect(promotionStrategy.Status.Environments[2].Active.Hydrated.Sha).To(Equal(ctpProd.Status.Active.Hydrated.Sha))
					g.Expect(utils.AreCommitStatusesPassing(promotionStrategy.Status.Environments[2].Active.CommitStatuses)).To(BeTrue())
					g.Expect(promotionStrategy.Status.Environments[2].Proposed.Dry.Sha).To(Equal(ctpProd.Status.Proposed.Dry.Sha))
					g.Expect(promotionStrategy.Status.Environments[2].Proposed.Hydrated.Sha).To(Equal(ctpProd.Status.Proposed.Hydrated.Sha))
					// The DAG ordering gate reflects the last time it was evaluated: environment/production once had an
					// in-flight change, and the DAG controller recorded success for all upstreams before active caught
					// up to proposed. The controller no longer re-evaluates a no-op environment, so this stale-but-real
					// success record is what the ChangeTransferPolicy reports.
					g.Expect(promotionStrategy.Status.Environments[2].Proposed.CommitStatuses).To(Equal(
						[]promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{
							{
								Key:         promoterv1alpha1.DependentsSuccessfulCommitStatusKey,
								Phase:       string(promoterv1alpha1.CommitPhaseSuccess),
								Description: "environment/production - all dependent environments promoted and successful",
							},
						},
					))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Adding a pending commit")
				gitPath, err := os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())
				makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")

				By("Checking that the pull request for the development, staging, and production environments are closed")
				// With automatic webhooks, PRs may be created and auto-merged too fast to observe in open state
				Eventually(func(g Gomega) {
					// The PRs should eventually close because of no commit status checks configured
					prName := scmTarget.prName(gitRepo, ctpDev.Spec.ProposedBranch, ctpDev.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestDev)
					g.Expect(err).To(HaveOccurred())
					g.Expect(errors.IsNotFound(err)).To(BeTrue())

					prName = scmTarget.prName(gitRepo, ctpStaging.Spec.ProposedBranch, ctpStaging.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestStaging)
					g.Expect(err).To(HaveOccurred())
					g.Expect(errors.IsNotFound(err)).To(BeTrue())

					prName = scmTarget.prName(gitRepo, ctpProd.Spec.ProposedBranch, ctpProd.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestProd)
					g.Expect(err).To(HaveOccurred())
					g.Expect(errors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Checking that the PromotionStrategy's Ready condition is True")
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      promotionStrategy.Name,
						Namespace: promotionStrategy.Namespace,
					}, promotionStrategy)
					g.Expect(err).To(Succeed())
					readyCondition := meta.FindStatusCondition(promotionStrategy.Status.Conditions, string(promoterConditions.Ready))
					g.Expect(readyCondition).ToNot(BeNil())
					g.Expect(readyCondition.Status).To(Equal(metav1.ConditionTrue))
				}, constants.EventuallyTimeout).Should(Succeed())
			})
		})

		// This test validates the conflict resolution flow:
		// 1. Creates initial changes via makeChangeAndHydrateRepo (adds manifests-fake.yaml with {"time": ...} to proposed branches)
		// 2. Creates a conflicting commit on the development active branch (adds manifests-fake.yaml with {"conflict": ...})
		// 3. Verifies that the CTP detects the merge conflict between proposed and active branches
		// 4. Verifies that the CTP auto-resolves the conflict using 'git merge -s ours' strategy (keeping active branch content)
		// 5. Verifies that PRs are created for environments with auto-merge disabled
		// 6. Re-enables auto-merge and verifies all PRs get merged and deleted
		Context("When git conflict occurs", func() {
			var name string
			var gitRepo *promoterv1alpha1.GitRepository
			var promotionStrategy *promoterv1alpha1.PromotionStrategy
			var typeNamespacedName types.NamespacedName
			var ctpDev, ctpStaging, ctpProd promoterv1alpha1.ChangeTransferPolicy
			var pullRequestDev, pullRequestStaging, pullRequestProd promoterv1alpha1.PullRequest

			BeforeEach(func() {
				By("Creating the resources")
				var scmSecret *v1.Secret
				var scmProvider *promoterv1alpha1.ScmProvider
				name, scmSecret, scmProvider, gitRepo, _, _, promotionStrategy = promotionStrategyResource(ctx, "promotion-strategy-no-commit-status-conflict", "default")

				// Disable auto-merge for all environments to prevent them from auto-merging
				// while we're asserting on their PR states. We'll re-enable it after assertions.
				promotionStrategy.Spec.Environments[0].AutoMerge = new(false) // development
				promotionStrategy.Spec.Environments[1].AutoMerge = new(false) // staging
				promotionStrategy.Spec.Environments[2].AutoMerge = new(false) // production

				setupInitialTestGitRepoOnServer(ctx, gitRepo)

				typeNamespacedName = types.NamespacedName{
					Name:      name,
					Namespace: "default",
				}
				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				declareDependentsSuccessfulGate(promotionStrategy)
				Expect(k8sClient.Create(ctx, promotionStrategy)).To(Succeed())
				createDependentsSuccessfulCommitStatus(ctx, promotionStrategy)

				// Initialize empty structs for use in tests
				ctpDev = promoterv1alpha1.ChangeTransferPolicy{}
				ctpStaging = promoterv1alpha1.ChangeTransferPolicy{}
				ctpProd = promoterv1alpha1.ChangeTransferPolicy{}
				pullRequestDev = promoterv1alpha1.PullRequest{}
				pullRequestStaging = promoterv1alpha1.PullRequest{}
				pullRequestProd = promoterv1alpha1.PullRequest{}
			})

			AfterEach(func() {
				By("Cleaning up resources")
				_ = k8sClient.Delete(ctx, promotionStrategy)
			})

			It("should successfully reconcile the resource with a git conflict", func() {
				By("Checking that all the ChangeTransferPolicies are created and PRs are created and in their proper state with updated statuses and proper sha's")
				Eventually(func(g Gomega) {
					_ = k8sClient.Get(ctx, typeNamespacedName, promotionStrategy)

					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[0].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpDev)
					g.Expect(err).To(Succeed())

					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[1].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpStaging)
					g.Expect(err).To(Succeed())

					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[2].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpProd)
					g.Expect(err).To(Succeed())

					prName := scmTarget.prName(gitRepo, ctpDev.Spec.ProposedBranch, ctpDev.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestDev)
					g.Expect(err).To(HaveOccurred())
					g.Expect(errors.IsNotFound(err)).To(BeTrue())

					prName = scmTarget.prName(gitRepo, ctpStaging.Spec.ProposedBranch, ctpStaging.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestStaging)
					g.Expect(err).To(HaveOccurred())
					g.Expect(errors.IsNotFound(err)).To(BeTrue())

					prName = scmTarget.prName(gitRepo, ctpProd.Spec.ProposedBranch, ctpProd.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestProd)
					g.Expect(err).To(HaveOccurred())
					g.Expect(errors.IsNotFound(err)).To(BeTrue())

					g.Expect(promotionStrategy.Status.Environments).To(HaveLen(3))

					// By("Checking that the ChangeTransferPolicy for development has shas that are not empty, meaning we have reconciled the resource")
					g.Expect(ctpDev.Status.Proposed.Dry.Sha).To(Not(BeEmpty()))
					g.Expect(ctpDev.Status.Active.Dry.Sha).To(Not(BeEmpty()))
					g.Expect(ctpDev.Status.Proposed.Hydrated.Sha).To(Not(BeEmpty()))
					g.Expect(ctpDev.Status.Active.Hydrated.Sha).To(Not(BeEmpty()))

					// By("Checking that the ChangeTransferPolicy for staging has shas that are not empty, meaning we have reconciled the resource")
					g.Expect(ctpStaging.Status.Proposed.Dry.Sha).To(Not(BeEmpty()))
					g.Expect(ctpStaging.Status.Active.Dry.Sha).To(Not(BeEmpty()))
					g.Expect(ctpStaging.Status.Proposed.Hydrated.Sha).To(Not(BeEmpty()))
					g.Expect(ctpStaging.Status.Active.Hydrated.Sha).To(Not(BeEmpty()))

					// By("Checking that the ChangeTransferPolicy for production has shas that are not empty, meaning we have reconciled the resource")
					g.Expect(ctpProd.Status.Proposed.Dry.Sha).To(Not(BeEmpty()))
					g.Expect(ctpProd.Status.Active.Dry.Sha).To(Not(BeEmpty()))
					g.Expect(ctpProd.Status.Proposed.Hydrated.Sha).To(Not(BeEmpty()))
					g.Expect(ctpProd.Status.Active.Hydrated.Sha).To(Not(BeEmpty()))

					// By("Checking that the PromotionStrategy for development environment has the correct sha values from the ChangeTransferPolicy")
					g.Expect(ctpDev.Spec.ActiveBranch).To(Equal(testBranchDevelopment))
					g.Expect(ctpDev.Spec.ProposedBranch).To(Equal(testBranchDevelopmentNext))
					g.Expect(promotionStrategy.Status.Environments[0].Active.Dry.Sha).To(Equal(ctpDev.Status.Active.Dry.Sha))
					g.Expect(promotionStrategy.Status.Environments[0].Active.Hydrated.Sha).To(Equal(ctpDev.Status.Active.Hydrated.Sha))
					g.Expect(utils.AreCommitStatusesPassing(promotionStrategy.Status.Environments[0].Active.CommitStatuses)).To(BeTrue())
					g.Expect(promotionStrategy.Status.Environments[0].Proposed.Dry.Sha).To(Equal(ctpDev.Status.Proposed.Dry.Sha))
					g.Expect(promotionStrategy.Status.Environments[0].Proposed.Hydrated.Sha).To(Equal(ctpDev.Status.Proposed.Hydrated.Sha))
					// The proposed environment has no in-flight change (active and proposed dry SHAs match),
					// so the DAG ordering gate was never evaluated by the DAG controller; the
					// ChangeTransferPolicy reports the placeholder pending status for the unreported CommitStatus.
					g.Expect(promotionStrategy.Status.Environments[0].Proposed.CommitStatuses).To(Equal(
						[]promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{
							{
								Key:         promoterv1alpha1.DependentsSuccessfulCommitStatusKey,
								Phase:       string(promoterv1alpha1.CommitPhasePending),
								Description: "Waiting for status to be reported",
							},
						},
					))

					// By("Checking that the PromotionStrategy for staging environment has the correct sha values from the ChangeTransferPolicy")
					g.Expect(ctpStaging.Spec.ActiveBranch).To(Equal(testBranchStaging))
					g.Expect(ctpStaging.Spec.ProposedBranch).To(Equal("environment/staging-next"))
					g.Expect(promotionStrategy.Status.Environments[1].Active.Dry.Sha).To(Equal(ctpStaging.Status.Active.Dry.Sha))
					g.Expect(promotionStrategy.Status.Environments[1].Active.Hydrated.Sha).To(Equal(ctpStaging.Status.Active.Hydrated.Sha))
					g.Expect(utils.AreCommitStatusesPassing(promotionStrategy.Status.Environments[1].Active.CommitStatuses)).To(BeTrue())
					g.Expect(promotionStrategy.Status.Environments[1].Proposed.Dry.Sha).To(Equal(ctpStaging.Status.Proposed.Dry.Sha))
					g.Expect(promotionStrategy.Status.Environments[1].Proposed.Hydrated.Sha).To(Equal(ctpStaging.Status.Proposed.Hydrated.Sha))
					// The proposed environment has no in-flight change (active and proposed dry SHAs match),
					// so the DAG ordering gate was never evaluated by the DAG controller; the
					// ChangeTransferPolicy reports the placeholder pending status for the unreported CommitStatus.
					g.Expect(promotionStrategy.Status.Environments[1].Proposed.CommitStatuses).To(Equal(
						[]promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{
							{
								Key:         promoterv1alpha1.DependentsSuccessfulCommitStatusKey,
								Phase:       string(promoterv1alpha1.CommitPhasePending),
								Description: "Waiting for status to be reported",
							},
						},
					))

					// By("Checking that the PromotionStrategy for production environment has the correct sha values from the ChangeTransferPolicy")
					g.Expect(ctpProd.Spec.ActiveBranch).To(Equal(testBranchProduction))
					g.Expect(ctpProd.Spec.ProposedBranch).To(Equal("environment/production-next"))
					g.Expect(promotionStrategy.Status.Environments[2].Active.Dry.Sha).To(Equal(ctpProd.Status.Active.Dry.Sha))
					g.Expect(promotionStrategy.Status.Environments[2].Active.Hydrated.Sha).To(Equal(ctpProd.Status.Active.Hydrated.Sha))
					g.Expect(utils.AreCommitStatusesPassing(promotionStrategy.Status.Environments[2].Active.CommitStatuses)).To(BeTrue())
					g.Expect(promotionStrategy.Status.Environments[2].Proposed.Dry.Sha).To(Equal(ctpProd.Status.Proposed.Dry.Sha))
					g.Expect(promotionStrategy.Status.Environments[2].Proposed.Hydrated.Sha).To(Equal(ctpProd.Status.Proposed.Hydrated.Sha))
					// The proposed environment has no in-flight change (active and proposed dry SHAs match),
					// so the DAG ordering gate was never evaluated by the DAG controller; the
					// ChangeTransferPolicy reports the placeholder pending status for the unreported CommitStatus.
					g.Expect(promotionStrategy.Status.Environments[2].Proposed.CommitStatuses).To(Equal(
						[]promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{
							{
								Key:         promoterv1alpha1.DependentsSuccessfulCommitStatusKey,
								Phase:       string(promoterv1alpha1.CommitPhasePending),
								Description: "Waiting for status to be reported",
							},
						},
					))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Adding a pending commit")
				gitPath, err := os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())
				makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")

				_, err = runGitCmd(ctx, gitPath, "checkout", ctpDev.Spec.ActiveBranch)
				Expect(err).NotTo(HaveOccurred())
				_, err = runGitCmd(ctx, gitPath, "pull", "origin", ctpDev.Spec.ActiveBranch)
				Expect(err).NotTo(HaveOccurred())
				f, err := os.Create(path.Join(gitPath, "manifests-fake.yaml"))
				Expect(err).NotTo(HaveOccurred())
				str := fmt.Sprintf("{\"conflict\": \"%s\"}", time.Now().Format(time.RFC3339Nano))
				_, err = f.WriteString(str)
				Expect(err).NotTo(HaveOccurred())
				err = f.Close()
				Expect(err).NotTo(HaveOccurred())
				_, err = runGitCmd(ctx, gitPath, "add", "manifests-fake.yaml")
				Expect(err).NotTo(HaveOccurred())
				_, err = runGitCmd(ctx, gitPath, "commit", "-m", "added fake manifests commit with timestamp")
				Expect(err).NotTo(HaveOccurred())
				_, err = runGitCmd(ctx, gitPath, "push", "-u", "origin", ctpDev.Spec.ActiveBranch)
				Expect(err).NotTo(HaveOccurred())

				By("Verifying the conflicting commit was pushed to the active branch")
				// Get the SHA of the conflicting commit we just pushed
				conflictingSha, err := runGitCmd(ctx, gitPath, "rev-parse", "HEAD")
				Expect(err).NotTo(HaveOccurred())
				conflictingSha = strings.TrimSpace(conflictingSha)
				Expect(conflictingSha).NotTo(BeEmpty())

				By("Waiting for CTPs to reconcile after the conflict and verifying conflict resolution")
				Eventually(func(g Gomega) {
					// Get the latest CTP states
					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[0].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpDev)
					g.Expect(err).To(Succeed())

					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[1].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpStaging)
					g.Expect(err).To(Succeed())

					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[2].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpProd)
					g.Expect(err).To(Succeed())

					// Dev should have reconciled with conflict resolution
					// The conflict resolution:
					// 1. Checks out the PROPOSED branch (environment/development-next)
					// 2. Merges the ACTIVE branch into it using 'git merge -s ours'
					// 3. Pushes the PROPOSED branch with the merge commit
					// The 'ours' strategy keeps the PROPOSED branch content and discards conflicting changes from active.
					// This creates a merge commit on the proposed branch that acknowledges both histories.
					g.Expect(ctpDev.Status.Active.Dry.Sha).To(Not(BeEmpty()))
					g.Expect(ctpDev.Status.Active.Dry.Sha).To(Not(Equal(ctpDev.Status.Proposed.Dry.Sha)), "Dev active should have been updated by conflict resolution merge")

					// Verify the proposed branch has a new merge commit from conflict resolution
					// The merge commit will be on the proposed branch (development-next), not the active branch
					g.Expect(ctpDev.Status.Proposed.Hydrated.Sha).To(Not(BeEmpty()))

					// Verify reconciliation completed (both active and proposed have valid SHAs)
					g.Expect(ctpDev.Status.Active.Hydrated.Sha).To(Not(BeEmpty()))

					// Staging should have different proposed vs active (ready for PR)
					g.Expect(ctpStaging.Status.Proposed.Dry.Sha).To(Not(BeEmpty()))
					g.Expect(ctpStaging.Status.Active.Dry.Sha).To(Not(BeEmpty()))
					g.Expect(ctpStaging.Status.Proposed.Dry.Sha).To(Not(Equal(ctpStaging.Status.Active.Dry.Sha)), "Staging should have different commits")

					// Production should have different proposed vs active (ready for PR)
					g.Expect(ctpProd.Status.Proposed.Dry.Sha).To(Not(BeEmpty()))
					g.Expect(ctpProd.Status.Active.Dry.Sha).To(Not(BeEmpty()))
					g.Expect(ctpProd.Status.Proposed.Dry.Sha).To(Not(Equal(ctpProd.Status.Active.Dry.Sha)), "Production should have different commits")

					// Now check PR states based on CTP reconciliation state
					// Dev PR should exist (auto-merge is disabled)
					prName := scmTarget.prName(gitRepo, ctpDev.Spec.ProposedBranch, ctpDev.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestDev)
					g.Expect(err).To(Succeed(), "Dev PR should exist before auto-merge is re-enabled")

					// Staging PR should exist (yaml changes require PR)
					prName = scmTarget.prName(gitRepo, ctpStaging.Spec.ProposedBranch, ctpStaging.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestStaging)
					g.Expect(err).To(Succeed(), "Staging PR should exist")

					// Production PR should exist (yaml changes require PR)
					prName = scmTarget.prName(gitRepo, ctpProd.Spec.ProposedBranch, ctpProd.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestProd)
					g.Expect(err).To(Succeed(), "Production PR should exist")
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Re-enabling auto-merge for all environments to allow PRs to merge")
				// Now that we've asserted on PR states, re-enable auto-merge so PRs can merge
				Eventually(func(g Gomega) {
					var ps promoterv1alpha1.PromotionStrategy
					err := k8sClient.Get(ctx, typeNamespacedName, &ps)
					g.Expect(err).To(Succeed())

					ps.Spec.Environments[0].AutoMerge = new(true) // development
					ps.Spec.Environments[1].AutoMerge = new(true) // staging
					ps.Spec.Environments[2].AutoMerge = new(true) // production

					err = k8sClient.Update(ctx, &ps)
					g.Expect(err).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Checking that the pull request for the development, staging, and production environments are closed")
				Eventually(func(g Gomega) {
					// The PRs should eventually close because of no commit status checks configured
					prName := scmTarget.prName(gitRepo, ctpDev.Spec.ProposedBranch, ctpDev.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestDev)
					g.Expect(err).To(HaveOccurred())
					g.Expect(errors.IsNotFound(err)).To(BeTrue())

					prName = scmTarget.prName(gitRepo, ctpStaging.Spec.ProposedBranch, ctpStaging.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestStaging)
					g.Expect(err).To(HaveOccurred())
					g.Expect(errors.IsNotFound(err)).To(BeTrue())

					prName = scmTarget.prName(gitRepo, ctpProd.Spec.ProposedBranch, ctpProd.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestProd)
					g.Expect(err).To(HaveOccurred())
					g.Expect(errors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())
			})
		})
	})

	Context("When hydrator notes land without a webhook", func() {
		var gitRepo *promoterv1alpha1.GitRepository
		var promotionStrategy *promoterv1alpha1.PromotionStrategy

		getCTP := func(g Gomega, branch string) promoterv1alpha1.ChangeTransferPolicy {
			var ctp promoterv1alpha1.ChangeTransferPolicy
			err := k8sClient.Get(ctx, types.NamespacedName{
				Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, branch),
				Namespace: promotionStrategy.Namespace,
			}, &ctp)
			g.Expect(err).To(Succeed())
			return ctp
		}

		BeforeEach(func() {
			By("Creating the resources")
			var scmSecret *v1.Secret
			var scmProvider *promoterv1alpha1.ScmProvider
			_, scmSecret, scmProvider, gitRepo, _, _, promotionStrategy = promotionStrategyResource(ctx, "promotion-strategy-note-enqueue", "default")
			for i := range promotionStrategy.Spec.Environments {
				promotionStrategy.Spec.Environments[i].AutoMerge = new(false)
			}
			setupInitialTestGitRepoOnServer(ctx, gitRepo)

			Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
			Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
			Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
			declareDependentsSuccessfulGate(promotionStrategy)
			Expect(k8sClient.Create(ctx, promotionStrategy)).To(Succeed())
			createDependentsSuccessfulCommitStatus(ctx, promotionStrategy)
		})

		AfterEach(func() {
			By("Cleaning up resources")
			_ = k8sClient.Delete(ctx, promotionStrategy)
		})

		It("should enqueue a noteless sibling CTP after another environment records the note", func() {
			By("Waiting for ChangeTransferPolicies to exist")
			Eventually(func(g Gomega) {
				g.Expect(getCTP(g, testBranchDevelopment).Status.Proposed.Dry.Sha).To(Not(BeEmpty()))
				g.Expect(getCTP(g, testBranchStaging).Status.Proposed.Dry.Sha).To(Not(BeEmpty()))
				g.Expect(getCTP(g, testBranchProduction).Status.Proposed.Dry.Sha).To(Not(BeEmpty()))
			}, constants.EventuallyTimeout).Should(Succeed())

			gitPath, err := cloneTestRepo(ctx, gitRepo)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { _ = os.RemoveAll(gitPath) })

			drySha, err := makeDryCommit(ctx, gitPath, "dry commit for missing-note enqueue")
			Expect(err).NotTo(HaveOccurred())

			By("Pushing hydrated commits and firing branch-push webhooks without git notes")
			type hydratedBranch struct {
				gitPath     string
				hydratedSha string
			}
			hydrated := make([]hydratedBranch, 0, 3)
			for _, branch := range []string{testBranchDevelopmentNext, testBranchStagingNext, testBranchProductionNext} {
				gp, cloneErr := cloneTestRepo(ctx, gitRepo)
				Expect(cloneErr).NotTo(HaveOccurred())
				DeferCleanup(func() { _ = os.RemoveAll(gp) })
				beforeSha, hydratedSha, pushErr := pushHydratedBranch(ctx, gp, branch, drySha, "hydrate for missing-note enqueue")
				Expect(pushErr).NotTo(HaveOccurred())
				sendWebhookForPush(ctx, beforeSha, branch)
				hydrated = append(hydrated, hydratedBranch{gitPath: gp, hydratedSha: hydratedSha})
			}

			By("Waiting until proposed dry SHAs catch the hydration and no environment has a note yet")
			Eventually(func(g Gomega) {
				dev := getCTP(g, testBranchDevelopment)
				staging := getCTP(g, testBranchStaging)
				prod := getCTP(g, testBranchProduction)
				g.Expect(dev.Status.Proposed.Dry.Sha).To(Equal(drySha))
				g.Expect(staging.Status.Proposed.Dry.Sha).To(Equal(drySha))
				g.Expect(prod.Status.Proposed.Dry.Sha).To(Equal(drySha))
				g.Expect(dev.Status.Proposed.Note).To(BeNil())
				g.Expect(staging.Status.Proposed.Note).To(BeNil())
				g.Expect(prod.Status.Proposed.Note).To(BeNil())
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Pushing hydrator notes with no webhook")
			for _, h := range hydrated {
				Expect(pushGitNoteWithRetry(ctx, h.gitPath, h.hydratedSha, drySha)).To(Succeed())
			}

			By("Nudging only development so it records the hydrator note and wakes the PromotionStrategy")
			devName := utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, testBranchDevelopment)
			enqueueCTP(promotionStrategy.Namespace, devName)

			By("Expecting the PromotionStrategy to enqueue the noteless siblings")
			Eventually(func(g Gomega) {
				dev := getCTP(g, testBranchDevelopment)
				staging := getCTP(g, testBranchStaging)
				prod := getCTP(g, testBranchProduction)
				g.Expect(dev.Status.Proposed.Note).NotTo(BeNil())
				g.Expect(dev.Status.Proposed.Note.DrySha).To(Equal(drySha))
				g.Expect(staging.Status.Proposed.Note).NotTo(BeNil(), "staging should be nudged by enqueueOutOfSyncCTPs")
				g.Expect(staging.Status.Proposed.Note.DrySha).To(Equal(drySha))
				g.Expect(prod.Status.Proposed.Note).NotTo(BeNil(), "production should be nudged by enqueueOutOfSyncCTPs")
				g.Expect(prod.Status.Proposed.Note.DrySha).To(Equal(drySha))
			}, constants.EventuallyTimeout).Should(Succeed())
		})
	})

	Context("When reconciling a resource with activePath configured", func() {
		var name string
		var gitRepo *promoterv1alpha1.GitRepository
		var promotionStrategy *promoterv1alpha1.PromotionStrategy
		var typeNamespacedName types.NamespacedName
		var ctpDev, ctpStaging, ctpProd promoterv1alpha1.ChangeTransferPolicy

		BeforeEach(func() {
			By("Creating the resources")
			var scmSecret *v1.Secret
			var scmProvider *promoterv1alpha1.ScmProvider
			name, scmSecret, scmProvider, gitRepo, _, _, promotionStrategy = promotionStrategyResource(ctx, "promotion-strategy-active-path", "default")
			setupInitialTestGitRepoOnServer(ctx, gitRepo)
			promotionStrategy.Spec.ActivePath = "apps/app-one"

			typeNamespacedName = types.NamespacedName{
				Name:      name,
				Namespace: "default",
			}
			Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
			Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
			Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
			declareDependentsSuccessfulGate(promotionStrategy)
			Expect(k8sClient.Create(ctx, promotionStrategy)).To(Succeed())
			createDependentsSuccessfulCommitStatus(ctx, promotionStrategy)
		})

		AfterEach(func() {
			By("Cleaning up resources")
			_ = k8sClient.Delete(ctx, promotionStrategy)
		})

		It("should build CTP branches using activePath convention", func() {
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[0].Branch),
					Namespace: typeNamespacedName.Namespace,
				}, &ctpDev)
				g.Expect(err).To(Succeed())

				err = k8sClient.Get(ctx, types.NamespacedName{
					Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[1].Branch),
					Namespace: typeNamespacedName.Namespace,
				}, &ctpStaging)
				g.Expect(err).To(Succeed())

				err = k8sClient.Get(ctx, types.NamespacedName{
					Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[2].Branch),
					Namespace: typeNamespacedName.Namespace,
				}, &ctpProd)
				g.Expect(err).To(Succeed())

				g.Expect(ctpDev.Spec.ActiveBranch).To(Equal(testBranchDevelopment))
				g.Expect(ctpDev.Spec.ActivePath).To(Equal("apps/app-one"))
				g.Expect(ctpDev.Spec.ProposedBranch).To(Equal("environment/development-next/apps/app-one"))

				g.Expect(ctpStaging.Spec.ActiveBranch).To(Equal(testBranchStaging))
				g.Expect(ctpStaging.Spec.ActivePath).To(Equal("apps/app-one"))
				g.Expect(ctpStaging.Spec.ProposedBranch).To(Equal("environment/staging-next/apps/app-one"))

				g.Expect(ctpProd.Spec.ActiveBranch).To(Equal(testBranchProduction))
				g.Expect(ctpProd.Spec.ActivePath).To(Equal("apps/app-one"))
				g.Expect(ctpProd.Spec.ProposedBranch).To(Equal("environment/production-next/apps/app-one"))
			}, constants.EventuallyTimeout).Should(Succeed())
		})
	})

	Context("When reconciling a resource with per-environment activePath override", func() {
		var name string
		var gitRepo *promoterv1alpha1.GitRepository
		var promotionStrategy *promoterv1alpha1.PromotionStrategy
		var typeNamespacedName types.NamespacedName
		var ctpDev, ctpStaging, ctpProd promoterv1alpha1.ChangeTransferPolicy

		BeforeEach(func() {
			By("Creating the resources")
			var scmSecret *v1.Secret
			var scmProvider *promoterv1alpha1.ScmProvider
			name, scmSecret, scmProvider, gitRepo, _, _, promotionStrategy = promotionStrategyResource(ctx, "ps-active-path-per-env", "default")
			setupInitialTestGitRepoOnServer(ctx, gitRepo)
			promotionStrategy.Spec.ActivePath = "apps/default-app"
			promotionStrategy.Spec.Environments[1].ActivePath = "apps/staging-special"

			typeNamespacedName = types.NamespacedName{
				Name:      name,
				Namespace: "default",
			}
			Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
			Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
			Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
			declareDependentsSuccessfulGate(promotionStrategy)
			Expect(k8sClient.Create(ctx, promotionStrategy)).To(Succeed())
			createDependentsSuccessfulCommitStatus(ctx, promotionStrategy)
		})

		AfterEach(func() {
			By("Cleaning up resources")
			_ = k8sClient.Delete(ctx, promotionStrategy)
		})

		It("should use per-environment activePath override for staging and global default for dev and prod", func() {
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[0].Branch),
					Namespace: typeNamespacedName.Namespace,
				}, &ctpDev)
				g.Expect(err).To(Succeed())

				err = k8sClient.Get(ctx, types.NamespacedName{
					Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[1].Branch),
					Namespace: typeNamespacedName.Namespace,
				}, &ctpStaging)
				g.Expect(err).To(Succeed())

				err = k8sClient.Get(ctx, types.NamespacedName{
					Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[2].Branch),
					Namespace: typeNamespacedName.Namespace,
				}, &ctpProd)
				g.Expect(err).To(Succeed())

				g.Expect(ctpDev.Spec.ActiveBranch).To(Equal(testBranchDevelopment))
				g.Expect(ctpDev.Spec.ActivePath).To(Equal("apps/default-app"))
				g.Expect(ctpDev.Spec.ProposedBranch).To(Equal("environment/development-next/apps/default-app"))

				g.Expect(ctpStaging.Spec.ActiveBranch).To(Equal(testBranchStaging))
				g.Expect(ctpStaging.Spec.ActivePath).To(Equal("apps/staging-special"))
				g.Expect(ctpStaging.Spec.ProposedBranch).To(Equal("environment/staging-next/apps/staging-special"))

				g.Expect(ctpProd.Spec.ActiveBranch).To(Equal(testBranchProduction))
				g.Expect(ctpProd.Spec.ActivePath).To(Equal("apps/default-app"))
				g.Expect(ctpProd.Spec.ProposedBranch).To(Equal("environment/production-next/apps/default-app"))
			}, constants.EventuallyTimeout).Should(Succeed())
		})
	})

	Context("When reconciling multiple PromotionStrategies sharing one active branch with different activePath", func() {
		type appConfig struct {
			nameSuffix string
			activePath string
		}

		var gitRepo *promoterv1alpha1.GitRepository
		var scmSecret *v1.Secret
		var scmProvider *promoterv1alpha1.ScmProvider
		var promotionStrategies []promoterv1alpha1.PromotionStrategy
		var appConfigs []appConfig

		BeforeEach(func() {
			By("Creating shared SCM and GitRepository resources")
			var baseStrategy *promoterv1alpha1.PromotionStrategy
			_, scmSecret, scmProvider, gitRepo, _, _, baseStrategy = promotionStrategyResource(ctx, "promotion-strategy-shared-active-path", "default")
			setupInitialTestGitRepoOnServer(ctx, gitRepo)

			Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
			Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
			Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())

			appConfigs = []appConfig{
				{nameSuffix: "app-one", activePath: "apps/app-one"},
				{nameSuffix: "app-two", activePath: "apps/app-two"},
				{nameSuffix: "app-three", activePath: "apps/app-three"},
			}

			By("Creating three PromotionStrategies that share one active branch and differ by activePath")
			for _, cfg := range appConfigs {
				ps := baseStrategy.DeepCopy()
				ps.Name = fmt.Sprintf("%s-%s", baseStrategy.Name, cfg.nameSuffix)
				ps.Spec.ActivePath = cfg.activePath
				ps.Spec.Environments = []promoterv1alpha1.Environment{
					{Branch: testBranchDevelopment, AutoMerge: new(true)},
				}
				declareDependentsSuccessfulGate(ps)
				Expect(k8sClient.Create(ctx, ps)).To(Succeed())
				createDependentsSuccessfulCommitStatus(ctx, ps)
				promotionStrategies = append(promotionStrategies, *ps)
			}
		})

		AfterEach(func() {
			By("Cleaning up resources")
			for i := range promotionStrategies {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &promotionStrategies[i]))).To(Succeed())
			}
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, gitRepo))).To(Succeed())
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, scmProvider))).To(Succeed())
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, scmSecret))).To(Succeed())
		})

		It("should track three app-specific dry commits independently on a shared active branch", func() {
			By("Preparing a git workspace for dry commits and shared active-branch hydration commits")
			gitPath, err := cloneTestRepo(ctx, gitRepo)
			Expect(err).ToNot(HaveOccurred())
			defer func() {
				_ = os.RemoveAll(gitPath)
			}()

			makeDryCommitForPath := func(activePath, commitMessage string) string {
				_, err = runGitCmd(ctx, gitPath, "fetch", "origin")
				Expect(err).ToNot(HaveOccurred())

				defaultBranch, err := runGitCmd(ctx, gitPath, "rev-parse", "--abbrev-ref", "origin/HEAD")
				Expect(err).ToNot(HaveOccurred())
				defaultBranch = strings.TrimSpace(strings.TrimPrefix(defaultBranch, "origin/"))

				_, err = runGitCmd(ctx, gitPath, "checkout", defaultBranch)
				Expect(err).ToNot(HaveOccurred())
				_, err = runGitCmd(ctx, gitPath, "pull", "origin", defaultBranch)
				Expect(err).ToNot(HaveOccurred())

				beforeSha, err := runGitCmd(ctx, gitPath, "rev-parse", defaultBranch)
				Expect(err).ToNot(HaveOccurred())
				beforeSha = strings.TrimSpace(beforeSha)

				err = os.MkdirAll(path.Join(gitPath, activePath), 0o755)
				Expect(err).ToNot(HaveOccurred())
				err = os.WriteFile(path.Join(gitPath, activePath, "manifests-fake.yaml"), fmt.Appendf(nil, "app: %s\ntime: %s\n", activePath, time.Now().Format(time.RFC3339Nano)), 0o644)
				Expect(err).ToNot(HaveOccurred())

				_, err = runGitCmd(ctx, gitPath, "add", path.Join(activePath, "manifests-fake.yaml"))
				Expect(err).ToNot(HaveOccurred())
				_, err = runGitCmd(ctx, gitPath, "commit", "-m", commitMessage)
				Expect(err).ToNot(HaveOccurred())
				_, err = runGitCmd(ctx, gitPath, "push", "-u", "origin", defaultBranch)
				Expect(err).ToNot(HaveOccurred())

				drySha, err := runGitCmd(ctx, gitPath, "rev-parse", defaultBranch)
				Expect(err).ToNot(HaveOccurred())
				drySha = strings.TrimSpace(drySha)
				sendWebhookForPush(ctx, beforeSha, defaultBranch)
				return drySha
			}

			promotePathOnSharedActiveBranch := func(activePath, activeBranch, drySha, commitMessage string) {
				_, err = runGitCmd(ctx, gitPath, "fetch", "origin")
				Expect(err).ToNot(HaveOccurred())
				_, err = runGitCmd(ctx, gitPath, "checkout", "-B", activeBranch, "origin/"+activeBranch)
				Expect(err).ToNot(HaveOccurred())

				beforeSha, err := runGitCmd(ctx, gitPath, "rev-parse", activeBranch)
				Expect(err).ToNot(HaveOccurred())
				beforeSha = strings.TrimSpace(beforeSha)

				err = os.MkdirAll(path.Join(gitPath, activePath), 0o755)
				Expect(err).ToNot(HaveOccurred())
				metadata := fmt.Sprintf("{\"drySha\": \"%s\"}", drySha)
				Expect(os.WriteFile(path.Join(gitPath, "hydrator.metadata"), []byte(metadata), 0o644)).To(Succeed())
				err = os.WriteFile(path.Join(gitPath, activePath, "hydrator.metadata"), []byte(metadata), 0o644)
				Expect(err).ToNot(HaveOccurred())
				err = os.WriteFile(path.Join(gitPath, activePath, "manifests-fake.yaml"), fmt.Appendf(nil, "hydrated: %s\ntime: %s\n", drySha, time.Now().Format(time.RFC3339Nano)), 0o644)
				Expect(err).ToNot(HaveOccurred())

				_, err = runGitCmd(ctx, gitPath, "add", "hydrator.metadata", path.Join(activePath, "hydrator.metadata"), path.Join(activePath, "manifests-fake.yaml"))
				Expect(err).ToNot(HaveOccurred())
				_, err = runGitCmd(ctx, gitPath, "commit", "-m", commitMessage)
				Expect(err).ToNot(HaveOccurred())
				_, err = runGitCmd(ctx, gitPath, "push", "-u", "origin", activeBranch)
				Expect(err).ToNot(HaveOccurred())

				sendWebhookForPush(ctx, beforeSha, activeBranch)
			}

			By("Applying three independent dry commits and app-path promotions on the shared active branch")
			expectedDryByPath := map[string]string{}
			for i, cfg := range appConfigs {
				var strategy promoterv1alpha1.PromotionStrategy
				Expect(k8sClient.Get(ctx, types.NamespacedName{
					Name:      promotionStrategies[i].Name,
					Namespace: promotionStrategies[i].Namespace,
				}, &strategy)).To(Succeed())

				drySha := makeDryCommitForPath(cfg.activePath, "dry commit for "+cfg.nameSuffix)
				promotePathOnSharedActiveBranch(cfg.activePath, testBranchDevelopment, drySha, "hydrated commit for "+cfg.nameSuffix)
				expectedDryByPath[cfg.activePath] = drySha

				By(fmt.Sprintf("Verifying app %q promoted while previously promoted apps stayed stable", cfg.nameSuffix))
				Eventually(func(g Gomega) {
					_, err = runGitCmd(ctx, gitPath, "fetch", "origin")
					g.Expect(err).ToNot(HaveOccurred())
					_, err = runGitCmd(ctx, gitPath, "checkout", "-B", testBranchDevelopment, "origin/"+testBranchDevelopment)
					g.Expect(err).ToNot(HaveOccurred())

					for idx, promoted := range appConfigs[:i+1] {
						var promotedPS promoterv1alpha1.PromotionStrategy
						getErr := k8sClient.Get(ctx, types.NamespacedName{
							Name:      promotionStrategies[idx].Name,
							Namespace: promotionStrategies[idx].Namespace,
						}, &promotedPS)
						g.Expect(getErr).To(Succeed())

						var ctp promoterv1alpha1.ChangeTransferPolicy
						getErr = k8sClient.Get(ctx, types.NamespacedName{
							Name:      utils.ChangeTransferPolicyNameForEnvironment(promotedPS.Name, testBranchDevelopment),
							Namespace: promotedPS.Namespace,
						}, &ctp)
						g.Expect(getErr).To(Succeed())
						g.Expect(ctp.Spec.ActiveBranch).To(Equal(testBranchDevelopment))
						g.Expect(ctp.Spec.ActivePath).To(Equal(promoted.activePath))

						content, readErr := os.ReadFile(path.Join(gitPath, promoted.activePath, "manifests-fake.yaml"))
						g.Expect(readErr).ToNot(HaveOccurred())
						g.Expect(string(content)).To(ContainSubstring(expectedDryByPath[promoted.activePath]))
					}

					for _, notYetPromoted := range appConfigs[i+1:] {
						_, readErr := os.ReadFile(path.Join(gitPath, notYetPromoted.activePath, "manifests-fake.yaml"))
						g.Expect(readErr).To(HaveOccurred())
						g.Expect(os.IsNotExist(readErr)).To(BeTrue())
					}
				}, constants.EventuallyTimeout).Should(Succeed())
			}
		})
	})

	Context("When two PromotionStrategies share an active branch with activePath (notes hydrator)", func() {
		const (
			activePathOne = "apps/app-one"
			activePathTwo = "apps/app-two"
		)

		var gitRepo *promoterv1alpha1.GitRepository
		var scmSecret *v1.Secret
		var scmProvider *promoterv1alpha1.ScmProvider
		var promotionStrategyOne, promotionStrategyTwo promoterv1alpha1.PromotionStrategy

		getCTP := func(g Gomega, ps *promoterv1alpha1.PromotionStrategy) promoterv1alpha1.ChangeTransferPolicy {
			var ctp promoterv1alpha1.ChangeTransferPolicy
			err := k8sClient.Get(ctx, types.NamespacedName{
				Name:      utils.ChangeTransferPolicyNameForEnvironment(ps.Name, testBranchDevelopment),
				Namespace: ps.Namespace,
			}, &ctp)
			g.Expect(err).To(Succeed())
			return ctp
		}

		BeforeEach(func() {
			By("Creating shared SCM and GitRepository resources")
			var baseStrategy *promoterv1alpha1.PromotionStrategy
			_, scmSecret, scmProvider, gitRepo, _, _, baseStrategy = promotionStrategyResource(ctx, "promotion-strategy-shared-active-path-notes", "default")
			setupInitialTestGitRepoForActivePath(ctx, gitRepo)

			Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
			Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
			Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())

			psOne := baseStrategy.DeepCopy()
			psOne.Name = baseStrategy.Name + "-app-one"
			psOne.Spec.ActivePath = activePathOne
			psOne.Spec.Environments = []promoterv1alpha1.Environment{
				// AutoMerge stays on for the whole spec, matching how real users run: each
				// app's PromotionStrategy auto-merges its own path-scoped PR onto the shared
				// active branch. Independence is achieved by hydrating one app at a time, not
				// by toggling AutoMerge (an unrealistic operator step).
				{Branch: testBranchDevelopment, AutoMerge: new(true)},
			}
			declareDependentsSuccessfulGate(psOne)
			Expect(k8sClient.Create(ctx, psOne)).To(Succeed())
			createDependentsSuccessfulCommitStatus(ctx, psOne)
			promotionStrategyOne = *psOne

			psTwo := baseStrategy.DeepCopy()
			psTwo.Name = baseStrategy.Name + "-app-two"
			psTwo.Spec.ActivePath = activePathTwo
			psTwo.Spec.Environments = []promoterv1alpha1.Environment{
				{Branch: testBranchDevelopment, AutoMerge: new(true)},
			}
			declareDependentsSuccessfulGate(psTwo)
			Expect(k8sClient.Create(ctx, psTwo)).To(Succeed())
			createDependentsSuccessfulCommitStatus(ctx, psTwo)
			promotionStrategyTwo = *psTwo

			Eventually(func(g Gomega) {
				g.Expect(getCTP(g, &promotionStrategyOne).Spec.ProposedBranch).To(Equal(path.Join(testBranchDevelopmentNext, activePathOne)))
				g.Expect(getCTP(g, &promotionStrategyTwo).Spec.ProposedBranch).To(Equal(path.Join(testBranchDevelopmentNext, activePathTwo)))
			}, constants.EventuallyTimeout).Should(Succeed())
		})

		AfterEach(func() {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &promotionStrategyOne))).To(Succeed())
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &promotionStrategyTwo))).To(Succeed())
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, gitRepo))).To(Succeed())
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, scmProvider))).To(Succeed())
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, scmSecret))).To(Succeed())
		})

		It("should not cross-contaminate proposed note dry SHAs while git notes propagate", func() {
			// This spec is about git-note loading and cross-contamination during the
			// propagation window — not promotion. Disable AutoMerge for both apps so the
			// proposed branches are not promoted/rewritten: under AutoMerge, path-scoped
			// conflict resolution rewrites a proposed branch to a merge commit that has no
			// git note, and setCommitMetadata then (correctly) clears Status.Proposed.Note.
			// That clearing would make Proposed.Note legitimately nil and defeat a positive
			// "note loaded and carries its own dry SHA" assertion. With AutoMerge off and an
			// empty bootstrap active branch (no root hydrator.metadata to conflict with), the
			// notes load and persist, so we can assert them deterministically.
			By("Disabling AutoMerge for both apps so proposed notes persist")
			for _, ps := range []*promoterv1alpha1.PromotionStrategy{&promotionStrategyOne, &promotionStrategyTwo} {
				Eventually(func(g Gomega) {
					var latest promoterv1alpha1.PromotionStrategy
					g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: ps.Name, Namespace: ps.Namespace}, &latest)).To(Succeed())
					latest.Spec.Environments[0].AutoMerge = new(false)
					g.Expect(k8sClient.Update(ctx, &latest)).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())
			}

			gitPath, err := cloneTestRepo(ctx, gitRepo)
			Expect(err).NotTo(HaveOccurred())

			dryShaOne, err := makeDryCommit(ctx, gitPath, "dry commit app-one (note race)")
			Expect(err).NotTo(HaveOccurred())
			dryShaTwo, err := makeDryCommit(ctx, gitPath, "dry commit app-two (note race)")
			Expect(err).NotTo(HaveOccurred())

			// Phase 1 pushes branches and fires branch-push webhooks; phase 2 pushes the
			// git notes after a deliberate gap. No webhook is sent for the notes (SCMs
			// don't emit them), so we drive reconciliation in-process via enqueueCTP below
			// to actually load the notes — otherwise the controller would only refresh on
			// its 5m periodic requeue and never observe the notes within this spec.
			Expect(hydrateEnvironmentsBatchedTargets(ctx, gitRepo, []BatchedHydrationTarget{
				{
					Branch:          path.Join(testBranchDevelopmentNext, activePathOne),
					ActivePath:      activePathOne,
					BootstrapBranch: testBranchDevelopment,
					DrySha:          dryShaOne,
				},
				{
					Branch:          path.Join(testBranchDevelopmentNext, activePathTwo),
					ActivePath:      activePathTwo,
					BootstrapBranch: testBranchDevelopment,
					DrySha:          dryShaTwo,
				},
			}, "hydrate for note race", 2*time.Second)).To(Succeed())

			// SCMs don't emit webhooks for git notes, so drive reconciliation in-process
			// via enqueueCTP (the same trigger PromotionStrategy.enqueueOutOfSyncCTPs uses).
			nudge := func() {
				enqueueCTP(promotionStrategyOne.Namespace, utils.ChangeTransferPolicyNameForEnvironment(promotionStrategyOne.Name, testBranchDevelopment))
				enqueueCTP(promotionStrategyTwo.Namespace, utils.ChangeTransferPolicyNameForEnvironment(promotionStrategyTwo.Name, testBranchDevelopment))
			}

			// First PROVE both notes actually load and carry their OWN app's dry SHA. This
			// guards against a false positive: if we only checked "note != sibling's dry SHA"
			// while the note could remain nil, the spec would pass trivially and hide a
			// regression in note loading / reconcile nudging.
			Eventually(func(g Gomega) {
				nudge()
				ctpOne := getCTP(g, &promotionStrategyOne)
				ctpTwo := getCTP(g, &promotionStrategyTwo)
				g.Expect(ctpOne.Status.Proposed.Note).NotTo(BeNil(), "app-one proposed note should load")
				g.Expect(ctpTwo.Status.Proposed.Note).NotTo(BeNil(), "app-two proposed note should load")
				g.Expect(ctpOne.Status.Proposed.Note.DrySha).To(Equal(dryShaOne), "app-one note must carry its own dry SHA")
				g.Expect(ctpTwo.Status.Proposed.Note.DrySha).To(Equal(dryShaTwo), "app-two note must carry its own dry SHA")
			}, constants.EventuallyTimeout).Should(Succeed())

			// Then PROVE the notes stay correct and never cross-contaminate as both CTPs keep
			// reconciling on the shared active branch.
			Consistently(func(g Gomega) {
				nudge()
				ctpOne := getCTP(g, &promotionStrategyOne)
				ctpTwo := getCTP(g, &promotionStrategyTwo)
				g.Expect(ctpOne.Status.Proposed.Note).NotTo(BeNil())
				g.Expect(ctpOne.Status.Proposed.Note.DrySha).To(Equal(dryShaOne), "app-one note must not adopt app-two's dry SHA")
				g.Expect(ctpTwo.Status.Proposed.Note).NotTo(BeNil())
				g.Expect(ctpTwo.Status.Proposed.Note.DrySha).To(Equal(dryShaTwo), "app-two note must not adopt app-one's dry SHA")
			}, time.Second*3, time.Millisecond*250).Should(Succeed())

			_ = os.RemoveAll(gitPath)
		})

		It("should hydrate and promote each app independently without cross-path interference", func() {
			activeRef := "origin/" + testBranchDevelopment

			By("Creating independent dry commits per app")
			gitPath, err := cloneTestRepo(ctx, gitRepo)
			Expect(err).NotTo(HaveOccurred())

			dryShaOne, err := makeDryCommit(ctx, gitPath, "dry commit app-one")
			Expect(err).NotTo(HaveOccurred())
			dryShaTwo, err := makeDryCommit(ctx, gitPath, "dry commit app-two")
			Expect(err).NotTo(HaveOccurred())
			Expect(dryShaOne).NotTo(Equal(dryShaTwo))

			// Hydrate BOTH paths concurrently with AutoMerge on for both PromotionStrategies.
			// This is the core promise of activePath: independent teams hydrate their own
			// paths at the same time and each app must promote onto the shared active branch
			// without the other interfering. We do NOT serialize hydration or toggle
			// AutoMerge — that would defeat the feature. Both apps must converge.
			By("Hydrating both paths concurrently via git notes (independent teams)")
			Expect(hydrateEnvironmentsBatchedTargets(ctx, gitRepo, []BatchedHydrationTarget{
				{
					Branch:          path.Join(testBranchDevelopmentNext, activePathOne),
					ActivePath:      activePathOne,
					BootstrapBranch: testBranchDevelopment,
					DrySha:          dryShaOne,
				},
				{
					Branch:          path.Join(testBranchDevelopmentNext, activePathTwo),
					ActivePath:      activePathTwo,
					BootstrapBranch: testBranchDevelopment,
					DrySha:          dryShaTwo,
				},
			}, "hydrate shared active-path apps concurrently", 0)).To(Succeed())

			By("Verifying both apps promote onto the shared active branch independently")
			Eventually(func(g Gomega) {
				// Nudge both CTPs: SCMs don't webhook git notes, so production relies on
				// enqueueOutOfSyncCTPs / periodic requeue; we drive that in-process here.
				ctpOne := getCTP(g, &promotionStrategyOne)
				ctpTwo := getCTP(g, &promotionStrategyTwo)
				enqueueCTP(ctpOne.Namespace, ctpOne.Name)
				enqueueCTP(ctpTwo.Namespace, ctpTwo.Name)

				g.Expect(ctpOne.Status.Active.Dry.Sha).To(Equal(dryShaOne), "app-one should promote onto the shared active branch")
				g.Expect(ctpTwo.Status.Active.Dry.Sha).To(Equal(dryShaTwo), "app-two should promote onto the shared active branch")

				_, readErr := runGitCmd(ctx, gitPath, "fetch", "origin", testBranchDevelopment)
				g.Expect(readErr).NotTo(HaveOccurred())

				manifestOne, readErr := gitShowPathAtRef(ctx, gitPath, activeRef, path.Join(activePathOne, "manifests-fake.yaml"))
				g.Expect(readErr).NotTo(HaveOccurred())
				g.Expect(manifestOne).To(ContainSubstring(dryShaOne))
				g.Expect(manifestOne).To(ContainSubstring(activePathOne))

				manifestTwo, readErr := gitShowPathAtRef(ctx, gitPath, activeRef, path.Join(activePathTwo, "manifests-fake.yaml"))
				g.Expect(readErr).NotTo(HaveOccurred())
				g.Expect(manifestTwo).To(ContainSubstring(dryShaTwo))
				g.Expect(manifestTwo).To(ContainSubstring(activePathTwo))

				rootMetadata, readErr := gitShowPathAtRef(ctx, gitPath, activeRef, "hydrator.metadata")
				g.Expect(readErr).NotTo(HaveOccurred())
				// Both PromotionStrategies have AutoMerge=true with no commit-status gate, so the
				// order in which the two CTPs promote (and therefore which one's root
				// hydrator.metadata wins via path-scoped merge) is racey. The cross-contamination
				// invariant we actually want to assert is that root metadata holds one of the two
				// promoted dry SHAs (not a stale base value, not the wrong app's stale value); the
				// per-path manifest assertions above already verify per-app isolation.
				g.Expect(rootMetadata).To(SatisfyAny(
					ContainSubstring(dryShaOne),
					ContainSubstring(dryShaTwo),
				), "shared root hydrator.metadata should reflect one of the promoted apps' dry SHAs")
			}, constants.EventuallyTimeout).Should(Succeed())

			_ = os.RemoveAll(gitPath)
		})

		It("should keep an unchanged app at steady state while the other app receives a change", func() {
			activeRef := "origin/" + testBranchDevelopment
			ctpOneName := utils.ChangeTransferPolicyNameForEnvironment(promotionStrategyOne.Name, testBranchDevelopment)

			gitPath, err := cloneTestRepo(ctx, gitRepo)
			Expect(err).NotTo(HaveOccurred())
			defer func() { _ = os.RemoveAll(gitPath) }()

			By("Establishing a baseline: both apps hydrate and promote onto the shared active branch")
			dryShaOne, err := makeDryCommit(ctx, gitPath, "dry app-one baseline")
			Expect(err).NotTo(HaveOccurred())
			dryShaTwo, err := makeDryCommit(ctx, gitPath, "dry app-two baseline")
			Expect(err).NotTo(HaveOccurred())
			Expect(hydrateEnvironmentsBatchedTargets(ctx, gitRepo, []BatchedHydrationTarget{
				{Branch: path.Join(testBranchDevelopmentNext, activePathOne), ActivePath: activePathOne, BootstrapBranch: testBranchDevelopment, DrySha: dryShaOne},
				{Branch: path.Join(testBranchDevelopmentNext, activePathTwo), ActivePath: activePathTwo, BootstrapBranch: testBranchDevelopment, DrySha: dryShaTwo},
			}, "hydrate baseline for steady-state test", 0)).To(Succeed())

			var appOneBaselineManifest string
			Eventually(func(g Gomega) {
				ctpOne := getCTP(g, &promotionStrategyOne)
				ctpTwo := getCTP(g, &promotionStrategyTwo)
				enqueueCTP(ctpOne.Namespace, ctpOne.Name)
				enqueueCTP(ctpTwo.Namespace, ctpTwo.Name)
				g.Expect(ctpOne.Status.Active.Dry.Sha).To(Equal(dryShaOne))
				g.Expect(ctpTwo.Status.Active.Dry.Sha).To(Equal(dryShaTwo))

				_, readErr := runGitCmd(ctx, gitPath, "fetch", "origin", testBranchDevelopment)
				g.Expect(readErr).NotTo(HaveOccurred())
				manifestOne, readErr := gitShowPathAtRef(ctx, gitPath, activeRef, path.Join(activePathOne, "manifests-fake.yaml"))
				g.Expect(readErr).NotTo(HaveOccurred())
				g.Expect(manifestOne).To(ContainSubstring(dryShaOne))
				appOneBaselineManifest = manifestOne
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Pushing a change for app-two ONLY (app-one receives no new hydration)")
			dryShaTwoNext, err := makeDryCommit(ctx, gitPath, "dry app-two follow-up change")
			Expect(err).NotTo(HaveOccurred())
			Expect(dryShaTwoNext).NotTo(Equal(dryShaTwo))
			Expect(hydrateEnvironmentsBatchedTargets(ctx, gitRepo, []BatchedHydrationTarget{
				{Branch: path.Join(testBranchDevelopmentNext, activePathTwo), ActivePath: activePathTwo, BootstrapBranch: testBranchDevelopment, DrySha: dryShaTwoNext},
			}, "hydrate app-two follow-up", 0)).To(Succeed())

			By("Verifying app-two promotes the new change like any app would")
			Eventually(func(g Gomega) {
				ctpTwo := getCTP(g, &promotionStrategyTwo)
				enqueueCTP(ctpTwo.Namespace, ctpTwo.Name)
				g.Expect(ctpTwo.Status.Active.Dry.Sha).To(Equal(dryShaTwoNext), "app-two should promote its new change")

				_, readErr := runGitCmd(ctx, gitPath, "fetch", "origin", testBranchDevelopment)
				g.Expect(readErr).NotTo(HaveOccurred())
				manifestTwo, readErr := gitShowPathAtRef(ctx, gitPath, activeRef, path.Join(activePathTwo, "manifests-fake.yaml"))
				g.Expect(readErr).NotTo(HaveOccurred())
				g.Expect(manifestTwo).To(ContainSubstring(dryShaTwoNext))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Verifying app-one sits at steady state: no promotion, no new proposed change, no open PR, content untouched")
			appOnePRName := scmTarget.prName(gitRepo, path.Join(testBranchDevelopmentNext, activePathOne), testBranchDevelopment)
			Consistently(func(g Gomega) {
				// Keep app-one reconciling; a well-behaved unchanged app must stay put even when nudged.
				enqueueCTP(promotionStrategyOne.Namespace, ctpOneName)

				ctpOne := getCTP(g, &promotionStrategyOne)
				g.Expect(ctpOne.Status.Active.Dry.Sha).To(Equal(dryShaOne), "app-one active dry sha must not move")
				g.Expect(ctpOne.Status.Proposed.Dry.Sha).To(Equal(dryShaOne), "app-one must not acquire a new proposed change")

				// No open promotion PR should exist for app-one (it has nothing to promote).
				var pr promoterv1alpha1.PullRequest
				prErr := k8sClient.Get(ctx, types.NamespacedName{Name: appOnePRName, Namespace: promotionStrategyOne.Namespace}, &pr)
				g.Expect(errors.IsNotFound(prErr)).To(BeTrue(), "app-one should have no open promotion PR")

				// app-one's content on the shared active branch is byte-for-byte preserved.
				_, readErr := runGitCmd(ctx, gitPath, "fetch", "origin", testBranchDevelopment)
				g.Expect(readErr).NotTo(HaveOccurred())
				manifestOne, readErr := gitShowPathAtRef(ctx, gitPath, activeRef, path.Join(activePathOne, "manifests-fake.yaml"))
				g.Expect(readErr).NotTo(HaveOccurred())
				g.Expect(manifestOne).To(Equal(appOneBaselineManifest), "app-one manifest on active must be unchanged")
			}, time.Second*5, time.Second*1).Should(Succeed())
		})
	})

	Context("When reconciling a resource with active commit statuses", func() {
		Context("When git repo is initialized with active commit statuses", func() {
			var name string
			var gitRepo *promoterv1alpha1.GitRepository
			var promotionStrategy *promoterv1alpha1.PromotionStrategy
			var activeCommitStatusDevelopment, activeCommitStatusStaging *promoterv1alpha1.CommitStatus
			var typeNamespacedName types.NamespacedName
			var ctpDev, ctpStaging, ctpProd promoterv1alpha1.ChangeTransferPolicy
			var pullRequestDev, pullRequestStaging, pullRequestProd promoterv1alpha1.PullRequest

			BeforeEach(func() {
				By("Creating the resource")
				var scmSecret *v1.Secret
				var scmProvider *promoterv1alpha1.ScmProvider
				name, scmSecret, scmProvider, gitRepo, activeCommitStatusDevelopment, activeCommitStatusStaging, promotionStrategy = promotionStrategyResource(ctx, "promotion-strategy-with-active-commit-status", "default")
				setupInitialTestGitRepoOnServer(ctx, gitRepo)

				typeNamespacedName = types.NamespacedName{
					Name:      name,
					Namespace: "default",
				}

				promotionStrategy.Spec.ActiveCommitStatuses = []promoterv1alpha1.CommitStatusSelector{
					{
						Key: healthCheckCSKey,
					},
				}
				activeCommitStatusDevelopment.Spec.Name = healthCheckCSKey
				activeCommitStatusDevelopment.Labels = map[string]string{
					promoterv1alpha1.CommitStatusLabel: healthCheckCSKey,
				}
				activeCommitStatusStaging.Spec.Name = healthCheckCSKey
				activeCommitStatusStaging.Labels = map[string]string{
					promoterv1alpha1.CommitStatusLabel: healthCheckCSKey,
				}

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				declareDependentsSuccessfulGate(promotionStrategy)
				Expect(k8sClient.Create(ctx, promotionStrategy)).To(Succeed())
				createDependentsSuccessfulCommitStatus(ctx, promotionStrategy)

				// Initialize empty structs for use in tests
				ctpDev = promoterv1alpha1.ChangeTransferPolicy{}
				ctpStaging = promoterv1alpha1.ChangeTransferPolicy{}
				ctpProd = promoterv1alpha1.ChangeTransferPolicy{}
				pullRequestDev = promoterv1alpha1.PullRequest{}
				pullRequestStaging = promoterv1alpha1.PullRequest{}
				pullRequestProd = promoterv1alpha1.PullRequest{}
			})

			AfterEach(func() {
				By("Cleaning up resources")
				_ = k8sClient.Delete(ctx, promotionStrategy)
			})

			It("should successfully reconcile the resource", func() {
				// Skip("Skipping test because of flakiness")
				By("Checking that all the ChangeTransferPolicies and PRs are created and in their proper state")
				Eventually(func(g Gomega) {
					// Make sure ctp's are created and the associated PRs
					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[0].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpDev)
					g.Expect(err).To(Succeed())
					g.Expect(ctpDev.Name).To(Equal(utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[0].Branch)))

					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[1].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpStaging)
					g.Expect(err).To(Succeed())
					g.Expect(ctpStaging.Name).To(Equal(utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[1].Branch)))

					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[2].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpProd)
					g.Expect(err).To(Succeed())
					g.Expect(ctpProd.Name).To(Equal(utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[2].Branch)))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Adding a pending commit")
				gitPath, err := os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())
				drySha, _ := makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")

				Eventually(func(g Gomega) {
					// Dev PR should be closed because it is the lowest level environment
					prName := scmTarget.prName(gitRepo, ctpDev.Spec.ProposedBranch, ctpDev.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestDev)
					g.Expect(err).To(HaveOccurred())
					g.Expect(errors.IsNotFound(err)).To(BeTrue())

					prName = scmTarget.prName(gitRepo, ctpStaging.Spec.ProposedBranch, ctpStaging.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestStaging)
					g.Expect(err).To(Succeed())

					prName = scmTarget.prName(gitRepo, ctpProd.Spec.ProposedBranch, ctpProd.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestProd)
					g.Expect(err).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					// Check that the ChangeTransferPolicy for development has an active dry shas that match the expected dry sha meaning the git merge/push succeeded
					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      ctpDev.Name,
						Namespace: ctpDev.Namespace,
					}, &ctpDev)
					g.Expect(err).To(Succeed())
					g.Expect(ctpDev.Status.Active.Dry.Sha).To(Equal(drySha))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Updating the commit status for the development environment to success")
				Eventually(func(g Gomega) {
					_, err = runGitCmd(ctx, gitPath, "fetch")
					Expect(err).NotTo(HaveOccurred())
					sha, err := runGitCmd(ctx, gitPath, "rev-parse", "origin/"+ctpDev.Spec.ActiveBranch)
					Expect(err).NotTo(HaveOccurred())
					sha = strings.TrimSpace(sha)

					g.Expect(sha).To(Not(BeEmpty()))
					_, err = controllerutil.CreateOrUpdate(ctx, k8sClient, activeCommitStatusDevelopment, func() error {
						activeCommitStatusDevelopment.Spec.Sha = sha
						activeCommitStatusDevelopment.Spec.Phase = promoterv1alpha1.CommitPhaseSuccess
						return nil
					})
					GinkgoLogr.Info("Updated commit status for development to sha: " + sha + " for branch " + ctpDev.Spec.ActiveBranch)
					g.Expect(err).To(Succeed())

					// Check that the proposed commit has the correct sha, aka it has reconciled at least once since adding new commits
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[0].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpDev)
					g.Expect(err).To(Succeed())
					g.Expect(ctpDev.Status.Active.Hydrated.Sha).To(Equal(sha))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("By checking that the staging pull request has been merged and the production pull request is still open")
				Eventually(func(g Gomega) {
					prName := scmTarget.prName(gitRepo, ctpStaging.Spec.ProposedBranch, ctpStaging.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestStaging)
					g.Expect(err).To(HaveOccurred())
					g.Expect(errors.IsNotFound(err)).To(BeTrue())

					prName = scmTarget.prName(gitRepo, ctpProd.Spec.ProposedBranch, ctpProd.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestProd)
					g.Expect(err).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Updating the commit status for the staging environment to success")
				Eventually(func(g Gomega) {
					_, err = runGitCmd(ctx, gitPath, "fetch")
					Expect(err).NotTo(HaveOccurred())
					sha, err := runGitCmd(ctx, gitPath, "rev-parse", "origin/"+ctpStaging.Spec.ActiveBranch)
					Expect(err).NotTo(HaveOccurred())
					sha = strings.TrimSpace(sha)

					// Check that the proposed commit has the correct sha, aka it has reconciled at least once since adding new commits
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[1].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpStaging)
					g.Expect(err).To(Succeed())
					g.Expect(ctpStaging.Status.Active.Hydrated.Sha).To(Equal(sha))

					// Get an updated proposed commit for prod so that we can use save the sha before we update the commit status letting it merge
					_, err = runGitCmd(ctx, gitPath, "fetch")
					Expect(err).NotTo(HaveOccurred())
					shaProdProposed, err := runGitCmd(ctx, gitPath, "rev-parse", "origin/"+ctpProd.Spec.ProposedBranch)
					Expect(err).NotTo(HaveOccurred())
					shaProdProposed = strings.TrimSpace(shaProdProposed)

					// Check that the proposed commit has the correct sha, aka it has reconciled at least once since adding new commits
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[2].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpProd)
					g.Expect(err).To(Succeed())
					g.Expect(ctpProd.Status.Proposed.Hydrated.Sha).To(Equal(shaProdProposed))

					// Only create if it doesn't exist yet (to handle Eventually retries)
					_, err = controllerutil.CreateOrUpdate(ctx, k8sClient, activeCommitStatusDevelopment, func() error {
						activeCommitStatusDevelopment.Spec.Sha = sha
						activeCommitStatusDevelopment.Spec.Phase = promoterv1alpha1.CommitPhaseSuccess
						return nil
					})
					GinkgoLogr.Info("Updated commit status for staging to sha: " + sha)
					g.Expect(err).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("By checking that the production pull request has been merged")
				Eventually(func(g Gomega) {
					prName := scmTarget.prName(gitRepo, ctpProd.Spec.ProposedBranch, ctpProd.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestProd)
					g.Expect(err).To(HaveOccurred())
					g.Expect(errors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())
			})

			It("should successfully reconcile the resource through two promotion sequences (notes hydrator)", func() {
				// This is the notes-based equivalent of the legacy happy-path spec above. It runs
				// the same dev → staging → prod promotion sequence (twice) but drives hydration via
				// makeDryCommit + hydrateEnvironmentsBatched, which pushes hydrated commits AND
				// git notes for every environment in two phases with a configurable note-propagation
				// delay between them. Use this spec to exercise the git-notes code path end-to-end —
				// in particular, any timing window between the hydrated commit push and the note push
				// will surface here as an out-of-order promotion via the look-ahead Consistently
				// blocks below.
				By("Checking that all the ChangeTransferPolicies and PRs are created and in their proper state")
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[0].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpDev)
					g.Expect(err).To(Succeed())

					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[1].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpStaging)
					g.Expect(err).To(Succeed())

					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[2].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpProd)
					g.Expect(err).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				const promotionIterations = 2
				for iter := 1; iter <= promotionIterations; iter++ {
					iterLabel := fmt.Sprintf("(iteration %d/%d)", iter, promotionIterations)

					By("Adding a pending commit and hydrating each environment via git notes " + iterLabel)
					gitPath, err := cloneTestRepo(ctx, gitRepo)
					Expect(err).NotTo(HaveOccurred())
					drySha, err := makeDryCommit(ctx, gitPath, fmt.Sprintf("dry commit %d", iter))
					Expect(err).NotTo(HaveOccurred())
					// Iter 1 has no prior Note state to be stale against, so we use a 0
					// note delay (just batches webhooks before notes; same effective
					// behaviour as per-env hydration). Iter 2 sets up the bug-window the
					// PR #1428 fix targets: every CTP gets a webhook for the new
					// hydrated branch while its Status.Proposed.Note is still pointing
					// at iter 1's drySha, and the controller has 5s to evaluate the
					// DAG ordering gate against that stale Note.DrySha before
					// the new notes land.
					noteDelay := time.Duration(0)
					if iter == 2 {
						noteDelay = 5 * time.Second
					}
					Expect(hydrateEnvironmentsBatched(
						ctx,
						gitRepo,
						[]string{testBranchDevelopmentNext, testBranchStagingNext, testBranchProductionNext},
						drySha,
						"hydrate for dry sha "+drySha,
						noteDelay,
					)).To(Succeed())

					Eventually(func(g Gomega) {
						prName := scmTarget.prName(gitRepo, ctpDev.Spec.ProposedBranch, ctpDev.Spec.ActiveBranch)
						err = k8sClient.Get(ctx, types.NamespacedName{
							Name:      prName,
							Namespace: typeNamespacedName.Namespace,
						}, &pullRequestDev)
						g.Expect(err).To(HaveOccurred())
						g.Expect(errors.IsNotFound(err)).To(BeTrue())

						prName = scmTarget.prName(gitRepo, ctpStaging.Spec.ProposedBranch, ctpStaging.Spec.ActiveBranch)
						err = k8sClient.Get(ctx, types.NamespacedName{
							Name:      prName,
							Namespace: typeNamespacedName.Namespace,
						}, &pullRequestStaging)
						g.Expect(err).To(Succeed())

						prName = scmTarget.prName(gitRepo, ctpProd.Spec.ProposedBranch, ctpProd.Spec.ActiveBranch)
						err = k8sClient.Get(ctx, types.NamespacedName{
							Name:      prName,
							Namespace: typeNamespacedName.Namespace,
						}, &pullRequestProd)
						g.Expect(err).To(Succeed())
					}, constants.EventuallyTimeout).Should(Succeed())

					Eventually(func(g Gomega) {
						err := k8sClient.Get(ctx, types.NamespacedName{
							Name:      ctpDev.Name,
							Namespace: ctpDev.Namespace,
						}, &ctpDev)
						g.Expect(err).To(Succeed())
						g.Expect(ctpDev.Status.Active.Dry.Sha).To(Equal(drySha))
					}, constants.EventuallyTimeout).Should(Succeed())

					By("Enqueuing staging and production CTPs to give them a chance to reconcile while dev is unhealthy " + iterLabel)
					enqueueCTP(ctpStaging.Namespace, ctpStaging.Name)
					enqueueCTP(ctpProd.Namespace, ctpProd.Name)

					By("Verifying staging and production stay open and unpromoted while dev's commit status is not yet success " + iterLabel)
					Consistently(func(g Gomega) {
						stagingPRName := scmTarget.prName(gitRepo, ctpStaging.Spec.ProposedBranch, ctpStaging.Spec.ActiveBranch)
						err = k8sClient.Get(ctx, types.NamespacedName{
							Name:      stagingPRName,
							Namespace: typeNamespacedName.Namespace,
						}, &pullRequestStaging)
						g.Expect(err).To(Succeed(), "staging PR should still exist while dev is not yet healthy")

						prodPRName := scmTarget.prName(gitRepo, ctpProd.Spec.ProposedBranch, ctpProd.Spec.ActiveBranch)
						err = k8sClient.Get(ctx, types.NamespacedName{
							Name:      prodPRName,
							Namespace: typeNamespacedName.Namespace,
						}, &pullRequestProd)
						g.Expect(err).To(Succeed(), "production PR should still exist while dev is not yet healthy")

						err = k8sClient.Get(ctx, types.NamespacedName{
							Name:      ctpStaging.Name,
							Namespace: ctpStaging.Namespace,
						}, &ctpStaging)
						g.Expect(err).To(Succeed())
						g.Expect(ctpStaging.Status.Active.Dry.Sha).NotTo(Equal(drySha),
							"staging promoted to %s before dev was observed healthy", drySha)

						err = k8sClient.Get(ctx, types.NamespacedName{
							Name:      ctpProd.Name,
							Namespace: ctpProd.Namespace,
						}, &ctpProd)
						g.Expect(err).To(Succeed())
						g.Expect(ctpProd.Status.Active.Dry.Sha).NotTo(Equal(drySha),
							"production promoted to %s before dev was observed healthy", drySha)
					}, time.Second*3, time.Millisecond*500).Should(Succeed())

					By("Updating the commit status for the development environment to success " + iterLabel)
					Eventually(func(g Gomega) {
						_, err = runGitCmd(ctx, gitPath, "fetch")
						Expect(err).NotTo(HaveOccurred())
						sha, err := runGitCmd(ctx, gitPath, "rev-parse", "origin/"+ctpDev.Spec.ActiveBranch)
						Expect(err).NotTo(HaveOccurred())
						sha = strings.TrimSpace(sha)

						g.Expect(sha).To(Not(BeEmpty()))
						_, err = controllerutil.CreateOrUpdate(ctx, k8sClient, activeCommitStatusDevelopment, func() error {
							activeCommitStatusDevelopment.Spec.Sha = sha
							activeCommitStatusDevelopment.Spec.Phase = promoterv1alpha1.CommitPhaseSuccess
							return nil
						})
						GinkgoLogr.Info("Updated commit status for development to sha: " + sha + " for branch " + ctpDev.Spec.ActiveBranch)
						g.Expect(err).To(Succeed())

						err = k8sClient.Get(ctx, types.NamespacedName{
							Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[0].Branch),
							Namespace: typeNamespacedName.Namespace,
						}, &ctpDev)
						g.Expect(err).To(Succeed())
						g.Expect(ctpDev.Status.Active.Hydrated.Sha).To(Equal(sha))
					}, constants.EventuallyTimeout).Should(Succeed())

					By("By checking that the staging pull request has been merged and the production pull request is still open " + iterLabel)
					Eventually(func(g Gomega) {
						prName := scmTarget.prName(gitRepo, ctpStaging.Spec.ProposedBranch, ctpStaging.Spec.ActiveBranch)
						err = k8sClient.Get(ctx, types.NamespacedName{
							Name:      prName,
							Namespace: typeNamespacedName.Namespace,
						}, &pullRequestStaging)
						g.Expect(err).To(HaveOccurred())
						g.Expect(errors.IsNotFound(err)).To(BeTrue())

						prName = scmTarget.prName(gitRepo, ctpProd.Spec.ProposedBranch, ctpProd.Spec.ActiveBranch)
						err = k8sClient.Get(ctx, types.NamespacedName{
							Name:      prName,
							Namespace: typeNamespacedName.Namespace,
						}, &pullRequestProd)
						g.Expect(err).To(Succeed())
					}, constants.EventuallyTimeout).Should(Succeed())

					By("Enqueuing production CTP to give it a chance to reconcile while staging is unhealthy " + iterLabel)
					enqueueCTP(ctpProd.Namespace, ctpProd.Name)

					By("Verifying production stays open and unpromoted while staging's commit status is not yet success " + iterLabel)
					Consistently(func(g Gomega) {
						prodPRName := scmTarget.prName(gitRepo, ctpProd.Spec.ProposedBranch, ctpProd.Spec.ActiveBranch)
						err = k8sClient.Get(ctx, types.NamespacedName{
							Name:      prodPRName,
							Namespace: typeNamespacedName.Namespace,
						}, &pullRequestProd)
						g.Expect(err).To(Succeed(), "production PR should still exist while staging is not yet healthy")

						err = k8sClient.Get(ctx, types.NamespacedName{
							Name:      ctpProd.Name,
							Namespace: ctpProd.Namespace,
						}, &ctpProd)
						g.Expect(err).To(Succeed())
						g.Expect(ctpProd.Status.Active.Dry.Sha).NotTo(Equal(drySha),
							"production promoted to %s before staging was observed healthy", drySha)
					}, time.Second*3, time.Millisecond*500).Should(Succeed())

					By("Updating the commit status for the staging environment to success " + iterLabel)
					Eventually(func(g Gomega) {
						_, err = runGitCmd(ctx, gitPath, "fetch")
						Expect(err).NotTo(HaveOccurred())
						sha, err := runGitCmd(ctx, gitPath, "rev-parse", "origin/"+ctpStaging.Spec.ActiveBranch)
						Expect(err).NotTo(HaveOccurred())
						sha = strings.TrimSpace(sha)

						err = k8sClient.Get(ctx, types.NamespacedName{
							Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[1].Branch),
							Namespace: typeNamespacedName.Namespace,
						}, &ctpStaging)
						g.Expect(err).To(Succeed())
						g.Expect(ctpStaging.Status.Active.Hydrated.Sha).To(Equal(sha))

						_, err = controllerutil.CreateOrUpdate(ctx, k8sClient, activeCommitStatusDevelopment, func() error {
							activeCommitStatusDevelopment.Spec.Sha = sha
							activeCommitStatusDevelopment.Spec.Phase = promoterv1alpha1.CommitPhaseSuccess
							return nil
						})
						GinkgoLogr.Info("Updated commit status for staging to sha: " + sha)
						g.Expect(err).To(Succeed())
					}, constants.EventuallyTimeout).Should(Succeed())

					By("By checking that the production pull request has been merged " + iterLabel)
					Eventually(func(g Gomega) {
						prName := scmTarget.prName(gitRepo, ctpProd.Spec.ProposedBranch, ctpProd.Spec.ActiveBranch)
						err = k8sClient.Get(ctx, types.NamespacedName{
							Name:      prName,
							Namespace: typeNamespacedName.Namespace,
						}, &pullRequestProd)
						g.Expect(err).To(HaveOccurred())
						g.Expect(errors.IsNotFound(err)).To(BeTrue())
					}, constants.EventuallyTimeout).Should(Succeed())

					By("Verifying production reached the new dry SHA " + iterLabel)
					Eventually(func(g Gomega) {
						err := k8sClient.Get(ctx, types.NamespacedName{
							Name:      ctpProd.Name,
							Namespace: ctpProd.Namespace,
						}, &ctpProd)
						g.Expect(err).To(Succeed())
						g.Expect(ctpProd.Status.Active.Dry.Sha).To(Equal(drySha))
					}, constants.EventuallyTimeout).Should(Succeed())
				}
			})
		})

		Context("When active branch has no hydrator metadata with active commit statuses", func() {
			var name string
			var gitRepo *promoterv1alpha1.GitRepository
			var promotionStrategy *promoterv1alpha1.PromotionStrategy
			var activeCommitStatusDevelopment, activeCommitStatusStaging *promoterv1alpha1.CommitStatus
			var typeNamespacedName types.NamespacedName
			var ctpDev, ctpStaging, ctpProd promoterv1alpha1.ChangeTransferPolicy
			var pullRequestDev, pullRequestStaging, pullRequestProd promoterv1alpha1.PullRequest

			BeforeEach(func() {
				By("Creating the resource")
				var scmSecret *v1.Secret
				var scmProvider *promoterv1alpha1.ScmProvider
				name, scmSecret, scmProvider, gitRepo, activeCommitStatusDevelopment, activeCommitStatusStaging, promotionStrategy = promotionStrategyResource(ctx, "promotion-strategy-with-active-commit-status", "default")
				setupInitialTestGitRepoWithoutActiveMetadata(gitRepo)

				typeNamespacedName = types.NamespacedName{
					Name:      name,
					Namespace: "default",
				}

				promotionStrategy.Spec.ActiveCommitStatuses = []promoterv1alpha1.CommitStatusSelector{
					{
						Key: healthCheckCSKey,
					},
				}

				activeCommitStatusDevelopment.Spec.Name = healthCheckCSKey
				activeCommitStatusDevelopment.Labels = map[string]string{
					promoterv1alpha1.CommitStatusLabel: healthCheckCSKey,
				}
				activeCommitStatusStaging.Spec.Name = healthCheckCSKey
				activeCommitStatusStaging.Labels = map[string]string{
					promoterv1alpha1.CommitStatusLabel: healthCheckCSKey,
				}

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				declareDependentsSuccessfulGate(promotionStrategy)
				Expect(k8sClient.Create(ctx, promotionStrategy)).To(Succeed())
				createDependentsSuccessfulCommitStatus(ctx, promotionStrategy)

				// Initialize empty structs for use in tests
				ctpDev = promoterv1alpha1.ChangeTransferPolicy{}
				ctpStaging = promoterv1alpha1.ChangeTransferPolicy{}
				ctpProd = promoterv1alpha1.ChangeTransferPolicy{}
				pullRequestDev = promoterv1alpha1.PullRequest{}
				pullRequestStaging = promoterv1alpha1.PullRequest{}
				pullRequestProd = promoterv1alpha1.PullRequest{}
			})

			AfterEach(func() {
				By("Cleaning up resources")
				_ = k8sClient.Delete(ctx, promotionStrategy)
			})

			It("should successfully reconcile the resource with no active dry sha", func() {
				By("Checking that all the ChangeTransferPolicies and PRs are created and in their proper state")
				Eventually(func(g Gomega) {
					// Make sure ctp's are created and the associated PRs
					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[0].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpDev)
					g.Expect(err).To(Succeed())
					g.Expect(ctpDev.Name).To(Equal(utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[0].Branch)))

					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[1].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpStaging)
					g.Expect(err).To(Succeed())
					g.Expect(ctpStaging.Name).To(Equal(utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[1].Branch)))

					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[2].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpProd)
					g.Expect(err).To(Succeed())
					g.Expect(ctpProd.Name).To(Equal(utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[2].Branch)))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Adding a pending commit")
				gitPath, err := os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())
				drySha, _ := makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")

				Eventually(func(g Gomega) {
					// Dev PR should be closed because it is the lowest level environment
					prName := scmTarget.prName(gitRepo, ctpDev.Spec.ProposedBranch, ctpDev.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestDev)
					g.Expect(err).To(HaveOccurred())
					g.Expect(errors.IsNotFound(err)).To(BeTrue())

					// Dev CTP's active dry sha should be the one we committed.
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[0].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpDev)
					g.Expect(err).To(Succeed())
					g.Expect(ctpDev.Status.Active.Dry.Sha).To(Equal(drySha))

					prName = scmTarget.prName(gitRepo, ctpStaging.Spec.ProposedBranch, ctpStaging.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestStaging)
					g.Expect(err).To(Succeed())

					prName = scmTarget.prName(gitRepo, ctpProd.Spec.ProposedBranch, ctpProd.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestProd)
					g.Expect(err).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Updating the commit status for the development environment to success")
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[0].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpDev)
					g.Expect(err).To(Succeed())

					sha := ctpDev.Status.Active.Hydrated.Sha
					// Only create if it doesn't exist yet (to handle Eventually retries)
					_, err = controllerutil.CreateOrUpdate(ctx, k8sClient, activeCommitStatusDevelopment, func() error {
						activeCommitStatusDevelopment.Spec.Sha = sha
						activeCommitStatusDevelopment.Spec.Phase = promoterv1alpha1.CommitPhaseSuccess
						return nil
					})
					GinkgoLogr.Info("Updated commit status for development to sha: " + sha + " for branch " + ctpDev.Spec.ActiveBranch)
					g.Expect(err).To(Succeed())

					g.Expect(ctpDev.Status.Active.Hydrated.Sha).To(Equal(sha))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("By checking that the staging pull request has been merged and the production pull request is still open")
				Eventually(func(g Gomega) {
					prName := scmTarget.prName(gitRepo, ctpStaging.Spec.ProposedBranch, ctpStaging.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestStaging)
					g.Expect(err).To(HaveOccurred())
					g.Expect(errors.IsNotFound(err)).To(BeTrue())

					prName = scmTarget.prName(gitRepo, ctpProd.Spec.ProposedBranch, ctpProd.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestProd)
					g.Expect(err).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Updating the commit status for the staging environment to success")
				Eventually(func(g Gomega) {
					_, err = runGitCmd(ctx, gitPath, "fetch")
					Expect(err).NotTo(HaveOccurred())
					sha, err := runGitCmd(ctx, gitPath, "rev-parse", "origin/"+ctpStaging.Spec.ActiveBranch)
					Expect(err).NotTo(HaveOccurred())
					sha = strings.TrimSpace(sha)

					// Check that the proposed commit has the correct sha, aka it has reconciled at least once since adding new commits
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[1].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpStaging)
					g.Expect(err).To(Succeed())
					g.Expect(ctpStaging.Status.Active.Hydrated.Sha).To(Equal(sha))

					// Get an updated proposed commit for prod so that we can use save the sha before we update the commit status letting it merge
					_, err = runGitCmd(ctx, gitPath, "fetch")
					Expect(err).NotTo(HaveOccurred())
					shaProdProposed, err := runGitCmd(ctx, gitPath, "rev-parse", "origin/"+ctpProd.Spec.ProposedBranch)
					Expect(err).NotTo(HaveOccurred())
					shaProdProposed = strings.TrimSpace(shaProdProposed)

					// Check that the proposed commit has the correct sha, aka it has reconciled at least once since adding new commits
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[2].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpProd)
					g.Expect(err).To(Succeed())
					g.Expect(ctpProd.Status.Proposed.Hydrated.Sha).To(Equal(shaProdProposed))

					// Only create if it doesn't exist yet (to handle Eventually retries)
					_, err = controllerutil.CreateOrUpdate(ctx, k8sClient, activeCommitStatusStaging, func() error {
						activeCommitStatusStaging.Spec.Sha = sha
						activeCommitStatusStaging.Spec.Phase = promoterv1alpha1.CommitPhaseSuccess
						return nil
					})
					GinkgoLogr.Info("Updated commit status for staging to sha: " + sha)
					g.Expect(err).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("By checking that the production pull request has been merged")
				Eventually(func(g Gomega) {
					prName := scmTarget.prName(gitRepo, ctpProd.Spec.ProposedBranch, ctpProd.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestProd)
					g.Expect(err).To(HaveOccurred())
					g.Expect(errors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())
			})
		})
	})

	Context("When reconciling a resource with a proposed commit status", func() {
		Context("When git repo is initialized with proposed commit statuses", func() {
			var name string
			var gitRepo *promoterv1alpha1.GitRepository
			var promotionStrategy *promoterv1alpha1.PromotionStrategy
			var proposedCommitStatusDevelopment, proposedCommitStatusStaging *promoterv1alpha1.CommitStatus
			var typeNamespacedName types.NamespacedName

			BeforeEach(func() {
				By("Creating the resource")
				var scmSecret *v1.Secret
				var scmProvider *promoterv1alpha1.ScmProvider
				name, scmSecret, scmProvider, gitRepo, proposedCommitStatusDevelopment, proposedCommitStatusStaging, promotionStrategy = promotionStrategyResource(ctx, "promotion-strategy-with-proposed-commit-status", "default")
				setupInitialTestGitRepoOnServer(ctx, gitRepo)

				typeNamespacedName = types.NamespacedName{
					Name:      name,
					Namespace: "default",
				}

				promotionStrategy.Spec.ProposedCommitStatuses = []promoterv1alpha1.CommitStatusSelector{
					{
						Key: "no-deployments-allowed",
					},
				}
				proposedCommitStatusDevelopment.Spec.Name = "no-deployments-allowed" //nolint:goconst // test value used only in this context
				proposedCommitStatusDevelopment.Labels = map[string]string{
					promoterv1alpha1.CommitStatusLabel: "no-deployments-allowed",
				}
				proposedCommitStatusDevelopment.Spec.Url = "https://example.com/dev"

				proposedCommitStatusStaging.Spec.Name = "no-deployments-allowed"
				proposedCommitStatusStaging.Labels = map[string]string{
					promoterv1alpha1.CommitStatusLabel: "no-deployments-allowed",
				}

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
			})

			AfterEach(func() {
				By("Cleaning up resources")
				_ = k8sClient.Delete(ctx, promotionStrategy)
			})

			It("should successfully reconcile the resource", func() {
				// Skip("Skipping test because of flakiness")
				By("Adding a pending commit")
				gitPath, err := os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())
				makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")
				declareDependentsSuccessfulGate(promotionStrategy)
				Expect(k8sClient.Create(ctx, promotionStrategy)).To(Succeed())
				createDependentsSuccessfulCommitStatus(ctx, promotionStrategy)

				// We should now get PRs created for the ProposedCommits
				// Check that ChangeTransferPolicy are created
				ctpDev := promoterv1alpha1.ChangeTransferPolicy{}
				ctpStaging := promoterv1alpha1.ChangeTransferPolicy{}
				ctpProd := promoterv1alpha1.ChangeTransferPolicy{}

				pullRequestDev := promoterv1alpha1.PullRequest{}
				pullRequestStaging := promoterv1alpha1.PullRequest{}
				pullRequestProd := promoterv1alpha1.PullRequest{}
				By("Checking that all the ChangeTransferPolicies and PRs are created and in their proper state")
				Eventually(func(g Gomega) {
					// Make sure proposed commits are created and the associated PRs
					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[0].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpDev)
					g.Expect(err).To(Succeed())
					g.Expect(ctpDev.Status.PullRequest).To(Not(BeNil()))
					g.Expect(ctpDev.Status.PullRequest.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(ctpDev.Status.PullRequest.ID).To(Not(BeZero()))
					g.Expect(ctpDev.Status.PullRequest.Url).To(ContainSubstring("localhost"))

					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[1].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpStaging)
					g.Expect(err).To(Succeed())
					g.Expect(ctpStaging.Status.PullRequest).To(Not(BeNil()))
					g.Expect(ctpStaging.Status.PullRequest.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(ctpStaging.Status.PullRequest.ID).To(Not(BeZero()))
					g.Expect(ctpStaging.Status.PullRequest.Url).To(ContainSubstring("localhost"))

					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[2].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpProd)
					g.Expect(err).To(Succeed())
					g.Expect(ctpProd.Status.PullRequest).To(Not(BeNil()))
					g.Expect(ctpProd.Status.PullRequest.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(ctpProd.Status.PullRequest.ID).To(Not(BeZero()))
					g.Expect(ctpProd.Status.PullRequest.Url).To(ContainSubstring("localhost"))

					// Dev PR should stay open because it has a proposed commit
					prName := scmTarget.prName(gitRepo, ctpDev.Spec.ProposedBranch, ctpDev.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestDev)
					g.Expect(err).To(Succeed())

					prName = scmTarget.prName(gitRepo, ctpStaging.Spec.ProposedBranch, ctpStaging.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestStaging)
					g.Expect(err).To(Succeed())

					prName = scmTarget.prName(gitRepo, ctpProd.Spec.ProposedBranch, ctpProd.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestProd)
					g.Expect(err).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Updating the commit status for the development environment to success")
				Eventually(func(g Gomega) {
					_, err = runGitCmd(ctx, gitPath, "fetch")
					Expect(err).NotTo(HaveOccurred())
					sha, err := runGitCmd(ctx, gitPath, "rev-parse", "origin/"+ctpDev.Spec.ProposedBranch)
					Expect(err).NotTo(HaveOccurred())
					sha = strings.TrimSpace(sha)

					// Check that the proposed commit has the correct sha, aka it has reconciled at least once since adding new commits
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[0].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpDev)
					g.Expect(err).To(Succeed())
					g.Expect(ctpDev.Status.Proposed.Hydrated.Sha).To(Equal(sha))

					g.Expect(sha).To(Not(BeEmpty()))
					// Only create if it doesn't exist yet (to handle Eventually retries)
					_, err = controllerutil.CreateOrUpdate(ctx, k8sClient, proposedCommitStatusDevelopment, func() error {
						proposedCommitStatusDevelopment.Spec.Sha = sha
						proposedCommitStatusDevelopment.Spec.Phase = promoterv1alpha1.CommitPhaseSuccess
						return nil
					})
					GinkgoLogr.Info("Updated commit status for development to sha: " + sha)
					g.Expect(err).To(Succeed())

					g.Expect(ctpDev.Status.Proposed.CommitStatuses).ToNot(BeEmpty())
					g.Expect(ctpDev.Status.Proposed.CommitStatuses[0].Url).To(Equal(proposedCommitStatusDevelopment.Spec.Url))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("By checking that the development pull request has been merged and that staging, production pull request are still open")
				Eventually(func(g Gomega) {
					prName := scmTarget.prName(gitRepo, ctpDev.Spec.ProposedBranch, ctpDev.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestDev)
					g.Expect(err).To(HaveOccurred())
					g.Expect(errors.IsNotFound(err)).To(BeTrue())

					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[0].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpDev)
					g.Expect(err).To(Succeed())
					g.Expect(ctpDev.Status.PullRequest).ToNot(BeNil(), "CTP should preserve PR status")
					g.Expect(ctpDev.Status.PullRequest.State).To(Equal(promoterv1alpha1.PullRequestMerged), "PR state should be merged")

					prName = scmTarget.prName(gitRepo, ctpStaging.Spec.ProposedBranch, ctpStaging.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestStaging)
					g.Expect(err).To(Succeed())

					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[1].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpStaging)
					g.Expect(err).To(Succeed())
					g.Expect(ctpStaging.Status.PullRequest).To(Not(BeNil()))

					prName = scmTarget.prName(gitRepo, ctpProd.Spec.ProposedBranch, ctpProd.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestProd)
					g.Expect(err).To(Succeed())

					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[2].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpProd)
					g.Expect(err).To(Succeed())
					g.Expect(ctpProd.Status.PullRequest).To(Not(BeNil()))
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      promotionStrategy.Name,
						Namespace: promotionStrategy.Namespace,
					}, promotionStrategy)
					g.Expect(err).To(Succeed())

					g.Expect(promotionStrategy.Status.Environments[0].PullRequest).ToNot(BeNil(), "PromotionStrategy should preserve PR status after PR is merged/deleted")
					g.Expect(promotionStrategy.Status.Environments[0].PullRequest.State).To(Equal(promoterv1alpha1.PullRequestMerged), "PR state should be 'merged'")
					g.Expect(promotionStrategy.Status.Environments[1].PullRequest).To(Not(BeNil()))
					g.Expect(promotionStrategy.Status.Environments[1].PullRequest.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(promotionStrategy.Status.Environments[1].PullRequest.ID).To(Not(BeZero()))
					g.Expect(promotionStrategy.Status.Environments[1].PullRequest.Url).To(ContainSubstring("localhost"))
					g.Expect(promotionStrategy.Status.Environments[2].PullRequest).To(Not(BeNil()))
					g.Expect(promotionStrategy.Status.Environments[2].PullRequest.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(promotionStrategy.Status.Environments[2].PullRequest.ID).To(Not(BeZero()))
					g.Expect(promotionStrategy.Status.Environments[2].PullRequest.Url).To(ContainSubstring("localhost"))

					g.Expect(promotionStrategy.Status.Environments).ToNot(BeEmpty())
					g.Expect(promotionStrategy.Status.Environments[0].Proposed.CommitStatuses).ToNot(BeEmpty())
					g.Expect(promotionStrategy.Status.Environments[0].Proposed.CommitStatuses[0].Url).To(Equal(proposedCommitStatusDevelopment.Spec.Url))

					for _, environment := range promotionStrategy.Status.Environments {
						g.Expect(environment.Proposed.Dry.Author).To(Equal("testuser <testmail@test.com>"))
						g.Expect(environment.Proposed.Dry.Subject).To(Equal("added fake manifests commit with timestamp"))
						g.Expect(environment.Proposed.Dry.Body).To(Equal(""))

						g.Expect(environment.Proposed.Hydrated.Author).To(Equal("testuser"))
						g.Expect(environment.Proposed.Hydrated.Subject).To(ContainSubstring("added pending commit from dry sha"))
						g.Expect(environment.Proposed.Hydrated.Body).To(Equal(""))

						g.Expect(environment.Proposed.Dry.References).To(HaveLen(1))
						g.Expect(environment.Proposed.Dry.References[0].Commit.Subject).To(Equal("This is a fix for an upstream issue"))
						g.Expect(environment.Proposed.Dry.References[0].Commit.Body).To(Equal("This is a body of the commit"))
						g.Expect(environment.Proposed.Dry.References[0].Commit.RepoURL).To(Equal("https://github.com/upstream/repo"))
						g.Expect(environment.Proposed.Dry.References[0].Commit.Sha).To(Equal("c4c862564afe56abf8cc8ac683eee3dc8bf96108"))
					}

					g.Expect(promotionStrategy.Status.Environments[0].Active.Dry.Author).To(Equal("testuser <testmail@test.com>"))
					g.Expect(promotionStrategy.Status.Environments[0].Active.Dry.Subject).To(Equal("added fake manifests commit with timestamp"))
					g.Expect(promotionStrategy.Status.Environments[0].Active.Dry.Body).To(Equal(""))

					scmTarget.expectPromotionMergeCommit(g, promotionStrategy.Status.Environments[0].Active.Hydrated)

					g.Expect(promotionStrategy.Status.Environments[0].Active.Dry.References).To(HaveLen(1))
					g.Expect(promotionStrategy.Status.Environments[0].Active.Dry.References[0].Commit.Subject).To(Equal("This is a fix for an upstream issue"))
					g.Expect(promotionStrategy.Status.Environments[0].Active.Dry.References[0].Commit.Body).To(Equal("This is a body of the commit"))
					g.Expect(promotionStrategy.Status.Environments[0].Active.Dry.References[0].Commit.RepoURL).To(Equal("https://github.com/upstream/repo"))
					g.Expect(promotionStrategy.Status.Environments[0].Active.Dry.References[0].Commit.Sha).To(Equal("c4c862564afe56abf8cc8ac683eee3dc8bf96108"))

					g.Expect(promotionStrategy.Status.Environments[1].Active.Dry.Author).To(Equal(""))
					g.Expect(promotionStrategy.Status.Environments[1].Active.Dry.Subject).To(Equal(""))
					g.Expect(promotionStrategy.Status.Environments[1].Active.Dry.Body).To(Equal(""))
					g.Expect(promotionStrategy.Status.Environments[1].Active.Hydrated.Author).To(Equal("testuser"))
					g.Expect(promotionStrategy.Status.Environments[1].Active.Hydrated.Subject).To(ContainSubstring("initial empty commit"))
					g.Expect(promotionStrategy.Status.Environments[1].Active.Hydrated.Body).To(Equal(""))
				}, constants.EventuallyTimeout).Should(Succeed())
			})
		})

		Context("When active branch has no hydrator metadata with proposed commit statuses", func() {
			var name string
			var gitRepo *promoterv1alpha1.GitRepository
			var promotionStrategy *promoterv1alpha1.PromotionStrategy
			var proposedCommitStatusDevelopment, proposedCommitStatusStaging *promoterv1alpha1.CommitStatus
			var typeNamespacedName types.NamespacedName
			var ctpDev, ctpStaging, ctpProd promoterv1alpha1.ChangeTransferPolicy

			BeforeEach(func() {
				By("Creating the resource")
				var scmSecret *v1.Secret
				var scmProvider *promoterv1alpha1.ScmProvider
				name, scmSecret, scmProvider, gitRepo, proposedCommitStatusDevelopment, proposedCommitStatusStaging, promotionStrategy = promotionStrategyResource(ctx, "promotion-strategy-with-proposed-commit-status", "default")
				setupInitialTestGitRepoWithoutActiveMetadata(gitRepo)

				typeNamespacedName = types.NamespacedName{
					Name:      name,
					Namespace: "default",
				}

				promotionStrategy.Spec.ProposedCommitStatuses = []promoterv1alpha1.CommitStatusSelector{
					{
						Key: "no-deployments-allowed",
					},
				}
				proposedCommitStatusDevelopment.Spec.Name = "no-deployments-allowed"
				proposedCommitStatusDevelopment.Labels = map[string]string{
					promoterv1alpha1.CommitStatusLabel: "no-deployments-allowed",
				}
				proposedCommitStatusStaging.Spec.Name = "no-deployments-allowed"
				proposedCommitStatusStaging.Labels = map[string]string{
					promoterv1alpha1.CommitStatusLabel: "no-deployments-allowed",
				}

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				declareDependentsSuccessfulGate(promotionStrategy)
				Expect(k8sClient.Create(ctx, promotionStrategy)).To(Succeed())
				createDependentsSuccessfulCommitStatus(ctx, promotionStrategy)

				// Initialize empty structs for use in tests
				ctpDev = promoterv1alpha1.ChangeTransferPolicy{}
				ctpStaging = promoterv1alpha1.ChangeTransferPolicy{}
				ctpProd = promoterv1alpha1.ChangeTransferPolicy{}
			})

			AfterEach(func() {
				By("Cleaning up resources")
				_ = k8sClient.Delete(ctx, promotionStrategy)
			})

			It("should successfully reconcile the resource", func() {
				// Skip("Skipping test because of flakiness")
				By("Adding a pending commit")
				gitPath, err := os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())
				makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")

				pullRequestDev := promoterv1alpha1.PullRequest{}
				pullRequestStaging := promoterv1alpha1.PullRequest{}
				pullRequestProd := promoterv1alpha1.PullRequest{}
				By("Checking that all the ChangeTransferPolicies and PRs are created and in their proper state")
				Eventually(func(g Gomega) {
					// Make sure proposed commits are created and the associated PRs
					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[0].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpDev)
					g.Expect(err).To(Succeed())

					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[1].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpStaging)
					g.Expect(err).To(Succeed())

					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[2].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpProd)
					g.Expect(err).To(Succeed())

					// Dev PR should stay open because it has a proposed commit
					prName := scmTarget.prName(gitRepo, ctpDev.Spec.ProposedBranch, ctpDev.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestDev)
					g.Expect(err).To(Succeed())

					prName = scmTarget.prName(gitRepo, ctpStaging.Spec.ProposedBranch, ctpStaging.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestStaging)
					g.Expect(err).To(Succeed())

					prName = scmTarget.prName(gitRepo, ctpProd.Spec.ProposedBranch, ctpProd.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestProd)
					g.Expect(err).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Updating the commit status for the development environment to success")
				Eventually(func(g Gomega) {
					_, err = runGitCmd(ctx, gitPath, "fetch")
					Expect(err).NotTo(HaveOccurred())
					sha, err := runGitCmd(ctx, gitPath, "rev-parse", "origin/"+ctpDev.Spec.ProposedBranch)
					Expect(err).NotTo(HaveOccurred())
					sha = strings.TrimSpace(sha)

					// Check that the proposed commit has the correct sha, aka it has reconciled at least once since adding new commits
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[0].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpDev)
					g.Expect(err).To(Succeed())
					g.Expect(ctpDev.Status.Proposed.Hydrated.Sha).To(Equal(sha))

					g.Expect(sha).To(Not(BeEmpty()))
					// Only create if it doesn't exist yet (to handle Eventually retries)
					_, err = controllerutil.CreateOrUpdate(ctx, k8sClient, proposedCommitStatusDevelopment, func() error {
						proposedCommitStatusDevelopment.Spec.Sha = sha
						proposedCommitStatusDevelopment.Spec.Phase = promoterv1alpha1.CommitPhaseSuccess
						return nil
					})
					GinkgoLogr.Info("Updated commit status for development to sha: " + sha)
					g.Expect(err).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("By checking that the development pull request has been merged and that staging, production pull request are still open")
				Eventually(func(g Gomega) {
					prName := scmTarget.prName(gitRepo, ctpDev.Spec.ProposedBranch, ctpDev.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestDev)
					g.Expect(err).To(HaveOccurred())
					g.Expect(errors.IsNotFound(err)).To(BeTrue())

					prName = scmTarget.prName(gitRepo, ctpStaging.Spec.ProposedBranch, ctpStaging.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestStaging)
					g.Expect(err).To(Succeed())

					prName = scmTarget.prName(gitRepo, ctpProd.Spec.ProposedBranch, ctpProd.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestProd)
					g.Expect(err).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())
			})
		})
	})

	Context("When reconciling a resource with active commit status using ArgoCDCommitStatus", Label("argocdcommitstatus"), func() {
		const argocdCSLabel = "argocd-health"
		const namespace = "default"

		Context("When git repo is initialized with ArgoCD commit statuses", func() {
			var plainName, name string
			var gitRepo *promoterv1alpha1.GitRepository
			var promotionStrategy *promoterv1alpha1.PromotionStrategy
			var argocdCommitStatus promoterv1alpha1.ArgoCDCommitStatus
			var argoCDAppDev, argoCDAppStaging, argoCDAppProduction argocd.Application
			var typeNamespacedName types.NamespacedName

			BeforeEach(func() {
				By("Creating the resource")
				var scmSecret *v1.Secret
				var scmProvider *promoterv1alpha1.ScmProvider
				plainName = "promotion-strategy-with-active-commit-status-argocdcommitstatus"
				name, scmSecret, scmProvider, gitRepo, _, _, promotionStrategy = promotionStrategyResource(ctx, plainName, "default")
				setupInitialTestGitRepoOnServer(ctx, gitRepo)

				typeNamespacedName = types.NamespacedName{
					Name:      name,
					Namespace: "default",
				}

				promotionStrategy.Spec.ActiveCommitStatuses = []promoterv1alpha1.CommitStatusSelector{
					{
						Key: argocdCSLabel,
					},
				}

				declareDependentsSuccessfulGate(promotionStrategy)

				argocdCommitStatus = promoterv1alpha1.ArgoCDCommitStatus{
					Name:      name,
					Namespace: namespace,
					Spec: promoterv1alpha1.ArgoCDCommitStatusSpec{
						PromotionStrategyRef: promoterv1alpha1.ObjectReference{
							Name: promotionStrategy.Name,
						},
						ApplicationSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{"app": plainName},
						},
					},
				}

				argoOwner, argoName := scmTarget.repoOwnerName(gitRepo)
				argoCDAppDev, argoCDAppStaging, argoCDAppProduction = argocdApplications(namespace, plainName, argoOwner, argoName)

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Create(ctx, promotionStrategy)).To(Succeed())
				createDependentsSuccessfulCommitStatus(ctx, promotionStrategy)
				Expect(k8sClient.Create(ctx, &argocdCommitStatus)).To(Succeed())
				Expect(k8sClient.Create(ctx, &argoCDAppDev)).To(Succeed())
				Expect(k8sClient.Create(ctx, &argoCDAppStaging)).To(Succeed())
				Expect(k8sClient.Create(ctx, &argoCDAppProduction)).To(Succeed())
			})

			AfterEach(func() {
				By("Cleaning up resources")
				_ = k8sClient.Delete(ctx, promotionStrategy)
				_ = k8sClient.Delete(ctx, &argocdCommitStatus)
				_ = k8sClient.Delete(ctx, &argoCDAppDev)
				_ = k8sClient.Delete(ctx, &argoCDAppStaging)
				_ = k8sClient.Delete(ctx, &argoCDAppProduction)
			})

			It("should successfully reconcile the resource", func() {
				// Skip("Skipping test because of flakiness")

				By("Checking that the ArgoCDCommitStatus applicationsSelected field is correct")

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, types.NamespacedName{
						Namespace: argocdCommitStatus.Namespace,
						Name:      argocdCommitStatus.Name,
					}, &argocdCommitStatus)).To(Succeed())
					g.Expect(argocdCommitStatus.Status.ApplicationsSelected).To(HaveLen(3))
					// Check that it's sorted by dev, stage, prod.
					g.Expect(argocdCommitStatus.Status.ApplicationsSelected[0].Name).To(Equal(argoCDAppDev.Name))
					g.Expect(argocdCommitStatus.Status.ApplicationsSelected[1].Name).To(Equal(argoCDAppStaging.Name))
					g.Expect(argocdCommitStatus.Status.ApplicationsSelected[2].Name).To(Equal(argoCDAppProduction.Name))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Checking that the CommitStatus for each environment is created from ArgoCDCommitStatus")

				// Expect(err).To(Succeed())
				for _, environment := range promotionStrategy.Spec.Environments {
					commitStatus := promoterv1alpha1.CommitStatus{}
					commitStatusName := promoterv1alpha1.ArgoCDCommitStatusDefaultKey + "/" + environment.Branch
					resourceName := utils.CommitStatusResourceName(ctx, &argocdCommitStatus, environment.Branch)
					Eventually(func(g Gomega) {
						err := k8sClient.Get(ctx, types.NamespacedName{
							Name:      resourceName,
							Namespace: argoCDAppDev.GetNamespace(),
						}, &commitStatus)
						g.Expect(err).To(Succeed())
						g.Expect(commitStatus.Spec.Name).To(Equal(commitStatusName))
						g.Expect(commitStatus.Labels[promoterv1alpha1.CommitStatusLabel]).To(Equal(promoterv1alpha1.ArgoCDCommitStatusDefaultKey))
					}, constants.EventuallyTimeout).Should(Succeed())
				}

				// We should now get PRs created for the ChangeTransferPolicies
				// Check that ProposedCommit are created
				ctpDev := promoterv1alpha1.ChangeTransferPolicy{}
				ctpStaging := promoterv1alpha1.ChangeTransferPolicy{}
				ctpProd := promoterv1alpha1.ChangeTransferPolicy{}

				By("Checking that all the ChangeTransferPolicies and PRs are created and in their proper state")
				Eventually(func(g Gomega) {
					// Make sure CTP's are created
					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[0].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpDev)
					g.Expect(err).To(Succeed())
					g.Expect(ctpDev.Name).To(Equal(utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[0].Branch)))

					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[1].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpStaging)
					g.Expect(err).To(Succeed())
					g.Expect(ctpStaging.Name).To(Equal(utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[1].Branch)))

					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[2].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpProd)
					g.Expect(err).To(Succeed())
					g.Expect(ctpProd.Name).To(Equal(utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[2].Branch)))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Adding a pending commit")
				gitPath, err := os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())
				drySha, _ := makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")

				pullRequestDev := promoterv1alpha1.PullRequest{}
				pullRequestStaging := promoterv1alpha1.PullRequest{}
				pullRequestProd := promoterv1alpha1.PullRequest{}
				Eventually(func(g Gomega) {
					// Dev PR should be closed because it is the lowest level environment
					prName := scmTarget.prName(gitRepo, ctpDev.Spec.ProposedBranch, ctpDev.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestDev)
					g.Expect(err).To(HaveOccurred())
					g.Expect(errors.IsNotFound(err)).To(BeTrue())

					prName = scmTarget.prName(gitRepo, ctpStaging.Spec.ProposedBranch, ctpStaging.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestStaging)
					g.Expect(err).To(Succeed())

					prName = scmTarget.prName(gitRepo, ctpProd.Spec.ProposedBranch, ctpProd.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestProd)
					g.Expect(err).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					// Check that the ChangeTransferPolicy for development has an active dry shas that match the expected dry sha meaning the git merge/push succeeded
					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      ctpDev.Name,
						Namespace: ctpDev.Namespace,
					}, &ctpDev)
					g.Expect(err).To(Succeed())
					g.Expect(ctpDev.Status.Active.Dry.Sha).To(Equal(drySha))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Updating the development Argo CD application to synced and health we should close staging PR")
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[0].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpDev)
					g.Expect(err).To(Succeed())

					if argoCDAppDev.Status.Sync.Status != argocd.SyncStatusCodeSynced ||
						argoCDAppDev.Status.Health.Status != argocd.HealthStatusHealthy ||
						argoCDAppDev.Status.Sync.Revision != ctpDev.Status.Active.Hydrated.Sha {
						// Most likely the CTP sha changed. Update the app to simulate the app having been synced to the new commit.
						argoCDAppDev.Status.Sync.Status = argocd.SyncStatusCodeSynced
						argoCDAppDev.Status.Health.Status = argocd.HealthStatusHealthy
						argoCDAppDev.Status.Sync.Revision = ctpDev.Status.Active.Hydrated.Sha
						lastTransitionTime := metav1.Now()
						argoCDAppDev.Status.Health.LastTransitionTime = &lastTransitionTime
						err = k8sClient.Update(ctx, &argoCDAppDev)
						Expect(err).To(Succeed())
					}

					prName := scmTarget.prName(gitRepo, ctpStaging.Spec.ProposedBranch, ctpStaging.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestStaging)
					g.Expect(err).To(HaveOccurred(), "Staging PR should be closed since the dev app is healthy")
					g.Expect(errors.IsNotFound(err)).To(BeTrue())

					prName = scmTarget.prName(gitRepo, ctpProd.Spec.ProposedBranch, ctpProd.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestProd)
					g.Expect(err).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					// Check that the ChangeTransferPolicy for staging has an active dry shas that match the expected dry sha meaning the git merge/push succeeded
					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      ctpStaging.Name,
						Namespace: ctpStaging.Namespace,
					}, &ctpStaging)
					g.Expect(err).To(Succeed())
					g.Expect(ctpStaging.Status.Active.Dry.Sha).To(Equal(drySha))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Updating the staging Argo CD application to synced and health we should close production PR")

				lastTransitionTime := metav1.Now()
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[1].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpStaging)
					g.Expect(err).To(Succeed())

					if argoCDAppStaging.Status.Sync.Status != argocd.SyncStatusCodeSynced ||
						argoCDAppStaging.Status.Health.Status != argocd.HealthStatusHealthy ||
						argoCDAppStaging.Status.Sync.Revision != ctpStaging.Status.Active.Hydrated.Sha {
						// Most likely the CTP sha changed. Update the app to simulate the app having been synced to the new commit.
						argoCDAppStaging.Status.Sync.Status = argocd.SyncStatusCodeSynced
						argoCDAppStaging.Status.Health.Status = argocd.HealthStatusHealthy
						argoCDAppStaging.Status.Sync.Revision = ctpStaging.Status.Active.Hydrated.Sha
						lastTransitionTime = metav1.Now()
						argoCDAppStaging.Status.Health.LastTransitionTime = &lastTransitionTime
						err = k8sClient.Update(ctx, &argoCDAppStaging)
						Expect(err).To(Succeed())
					}

					prName := scmTarget.prName(gitRepo, ctpProd.Spec.ProposedBranch, ctpProd.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestProd)
					g.Expect(err).To(HaveOccurred())
					g.Expect(errors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())
				Expect(time.Since(lastTransitionTime.Time)).To(BeNumerically(">=", lastTransitionTimeThreshold))
			})
		})

		Context("When apps are deployed across multiple clusters", Label("multicluster"), func() {
			var plainName, name string
			var gitRepo *promoterv1alpha1.GitRepository
			var promotionStrategy *promoterv1alpha1.PromotionStrategy
			var argocdCommitStatus promoterv1alpha1.ArgoCDCommitStatus
			var argoCDAppDev, argoCDAppStaging, argoCDAppProduction argocd.Application
			var typeNamespacedName types.NamespacedName

			BeforeEach(func() {
				By("Creating the resource")
				var scmSecret *v1.Secret
				var scmProvider *promoterv1alpha1.ScmProvider
				plainName = "mc-promo-strategy-with-active-commit-status-argocdcommitstatus"
				name, scmSecret, scmProvider, gitRepo, _, _, promotionStrategy = promotionStrategyResource(ctx, plainName, "default")
				setupInitialTestGitRepoOnServer(ctx, gitRepo)

				typeNamespacedName = types.NamespacedName{
					Name:      name,
					Namespace: "default",
				}

				promotionStrategy.Spec.ActiveCommitStatuses = []promoterv1alpha1.CommitStatusSelector{
					{
						Key: argocdCSLabel,
					},
				}

				declareDependentsSuccessfulGate(promotionStrategy)

				testArgoCDCommitStatus := promoterv1alpha1.ArgoCDCommitStatus{}
				//nolint:musttag // Not bothering adding yaml tags since it's just for a test.
				err := yaml.Unmarshal([]byte(testArgoCDCommitStatusYAML), &testArgoCDCommitStatus)
				Expect(err).To(Succeed())

				argocdCommitStatus = promoterv1alpha1.ArgoCDCommitStatus{
					Name:      name,
					Namespace: namespace,
					Spec: promoterv1alpha1.ArgoCDCommitStatusSpec{
						PromotionStrategyRef: promoterv1alpha1.ObjectReference{
							Name: promotionStrategy.Name,
						},
						ApplicationSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{"app": plainName},
						},
						URL: promoterv1alpha1.URLConfig{
							Template: testArgoCDCommitStatus.Spec.URL.Template,
						},
					},
				}

				argoOwner, argoName := scmTarget.repoOwnerName(gitRepo)
				argoCDAppDev, argoCDAppStaging, argoCDAppProduction = argocdApplications(namespace, plainName, argoOwner, argoName)

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Create(ctx, promotionStrategy)).To(Succeed())
				createDependentsSuccessfulCommitStatus(ctx, promotionStrategy)
				Expect(k8sClient.Create(ctx, &argocdCommitStatus)).To(Succeed())
				Expect(k8sClientDev.Create(ctx, &argoCDAppDev)).To(Succeed())
				Expect(k8sClientStaging.Create(ctx, &argoCDAppStaging)).To(Succeed())
				Expect(k8sClient.Create(ctx, &argoCDAppProduction)).To(Succeed())
			})

			AfterEach(func() {
				By("Cleaning up resources")
				_ = k8sClient.Delete(ctx, promotionStrategy)
				_ = k8sClient.Delete(ctx, &argocdCommitStatus)
				_ = k8sClientDev.Delete(ctx, &argoCDAppDev)
				_ = k8sClientStaging.Delete(ctx, &argoCDAppStaging)
				_ = k8sClient.Delete(ctx, &argoCDAppProduction)
			})

			It("should successfully reconcile the resource across clusters", func() {
				By("Checking that the CommitStatus for each environment is created from ArgoCDCommitStatus")

				// Expect(err).To(Succeed())
				for _, environment := range promotionStrategy.Spec.Environments {
					commitStatus := promoterv1alpha1.CommitStatus{}
					commitStatusName := promoterv1alpha1.ArgoCDCommitStatusDefaultKey + "/" + environment.Branch
					resourceName := utils.CommitStatusResourceName(ctx, &argocdCommitStatus, environment.Branch)
					Eventually(func(g Gomega) {
						err := k8sClient.Get(ctx, types.NamespacedName{
							Name:      resourceName,
							Namespace: argoCDAppDev.GetNamespace(),
						}, &commitStatus)
						g.Expect(err).To(Succeed())
						g.Expect(commitStatus.Spec.Name).To(Equal(commitStatusName))
						g.Expect(commitStatus.Labels[promoterv1alpha1.CommitStatusLabel]).To(Equal(promoterv1alpha1.ArgoCDCommitStatusDefaultKey))
						switch environment.Branch {
						case testBranchDevelopment:
							g.Expect(commitStatus.Spec.Url).To(Equal("https://dev.argocd.local/applications?labels=app%3Dmc-promo-strategy-with-active-commit-status-argocdcommitstatus%2C"))
						case testBranchStaging:
							g.Expect(commitStatus.Spec.Url).To(Equal("https://staging.argocd.local/applications?labels=app%3Dmc-promo-strategy-with-active-commit-status-argocdcommitstatus%2C"))
						case testBranchProduction:
							g.Expect(commitStatus.Spec.Url).To(Equal("https://prod.argocd.local/applications?labels=app%3Dmc-promo-strategy-with-active-commit-status-argocdcommitstatus%2C"))
						default:
							Fail("Unexpected environment branch: " + environment.Branch)
						}
					}, constants.EventuallyTimeout).Should(Succeed())
				}

				// We should now get PRs created for the ChangeTransferPolicies
				// Check that ProposedCommit are created
				ctpDev := promoterv1alpha1.ChangeTransferPolicy{}
				ctpStaging := promoterv1alpha1.ChangeTransferPolicy{}
				ctpProd := promoterv1alpha1.ChangeTransferPolicy{}

				By("Checking that all the ChangeTransferPolicies and PRs are created and in their proper state")
				Eventually(func(g Gomega) {
					// Make sure CTP's are created
					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[0].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpDev)
					g.Expect(err).To(Succeed())
					g.Expect(ctpDev.Name).To(Equal(utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[0].Branch)))

					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[1].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpStaging)
					g.Expect(err).To(Succeed())
					g.Expect(ctpStaging.Name).To(Equal(utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[1].Branch)))

					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[2].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpProd)
					g.Expect(err).To(Succeed())
					g.Expect(ctpProd.Name).To(Equal(utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[2].Branch)))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Adding a pending commit")
				gitPath, err := os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())
				drySha, _ := makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")

				pullRequestDev := promoterv1alpha1.PullRequest{}
				pullRequestStaging := promoterv1alpha1.PullRequest{}
				pullRequestProd := promoterv1alpha1.PullRequest{}
				Eventually(func(g Gomega) {
					// Dev PR should be closed because it is the lowest level environment
					prName := scmTarget.prName(gitRepo, ctpDev.Spec.ProposedBranch, ctpDev.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestDev)
					g.Expect(err).To(HaveOccurred())
					g.Expect(errors.IsNotFound(err)).To(BeTrue())

					prName = scmTarget.prName(gitRepo, ctpStaging.Spec.ProposedBranch, ctpStaging.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestStaging)
					g.Expect(err).To(Succeed())

					prName = scmTarget.prName(gitRepo, ctpProd.Spec.ProposedBranch, ctpProd.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestProd)
					g.Expect(err).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					// Check that the ChangeTransferPolicy for development has an active dry shas that match the expected dry sha meaning the git merge/push succeeded
					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      ctpDev.Name,
						Namespace: ctpDev.Namespace,
					}, &ctpDev)
					g.Expect(err).To(Succeed())
					g.Expect(ctpDev.Status.Active.Dry.Sha).To(Equal(drySha))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Updating the development Argo CD application to synced and health we should close staging PR")
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[0].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpDev)
					g.Expect(err).To(Succeed())

					if argoCDAppDev.Status.Sync.Status != argocd.SyncStatusCodeSynced ||
						argoCDAppDev.Status.Health.Status != argocd.HealthStatusHealthy ||
						argoCDAppDev.Status.Sync.Revision != ctpDev.Status.Active.Hydrated.Sha {
						// Most likely the CTP sha changed. Update the app to simulate the app having been synced to the new commit.
						argoCDAppDev.Status.Sync.Status = argocd.SyncStatusCodeSynced
						argoCDAppDev.Status.Health.Status = argocd.HealthStatusHealthy
						argoCDAppDev.Status.Sync.Revision = ctpDev.Status.Active.Hydrated.Sha
						lastTransitionTime := metav1.Now()
						argoCDAppDev.Status.Health.LastTransitionTime = &lastTransitionTime
						err = k8sClientDev.Update(ctx, &argoCDAppDev)
						Expect(err).To(Succeed())
					}

					prName := scmTarget.prName(gitRepo, ctpStaging.Spec.ProposedBranch, ctpStaging.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestStaging)
					g.Expect(err).To(HaveOccurred())
					g.Expect(errors.IsNotFound(err)).To(BeTrue())

					prName = scmTarget.prName(gitRepo, ctpProd.Spec.ProposedBranch, ctpProd.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestProd)
					g.Expect(err).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					// Check that the ChangeTransferPolicy for staging has an active dry shas that match the expected dry sha meaning the git merge/push succeeded
					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      ctpStaging.Name,
						Namespace: ctpStaging.Namespace,
					}, &ctpStaging)
					g.Expect(err).To(Succeed())
					g.Expect(ctpStaging.Status.Active.Dry.Sha).To(Equal(drySha))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Updating the staging Argo CD application to synced and health we should close production PR")

				lastTransitionTime := metav1.Now()
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[1].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpStaging)
					g.Expect(err).To(Succeed())

					if argoCDAppStaging.Status.Sync.Status != argocd.SyncStatusCodeSynced ||
						argoCDAppStaging.Status.Health.Status != argocd.HealthStatusHealthy ||
						argoCDAppStaging.Status.Sync.Revision != ctpStaging.Status.Active.Hydrated.Sha {
						// Most likely the CTP sha changed. Update the app to simulate the app having been synced to the new commit.
						argoCDAppStaging.Status.Sync.Status = argocd.SyncStatusCodeSynced
						argoCDAppStaging.Status.Health.Status = argocd.HealthStatusHealthy
						argoCDAppStaging.Status.Sync.Revision = ctpStaging.Status.Active.Hydrated.Sha
						lastTransitionTime = metav1.Now()
						argoCDAppStaging.Status.Health.LastTransitionTime = &lastTransitionTime
						err = k8sClientStaging.Update(ctx, &argoCDAppStaging)
						Expect(err).To(Succeed())
					}

					prName := scmTarget.prName(gitRepo, ctpProd.Spec.ProposedBranch, ctpProd.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestProd)
					g.Expect(err).To(HaveOccurred())
					g.Expect(errors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())
				Expect(time.Since(lastTransitionTime.Time)).To(BeNumerically(">=", lastTransitionTimeThreshold), fmt.Sprintf("Last transition time should be at least %s ago, but was %s ago", lastTransitionTimeThreshold, time.Since(lastTransitionTime.Time)))
			})
		})
	})

	Context("When reconciling a resource with a proposed commit status we should have history", func() {
		Context("When tracking proposed commit history", func() {
			var name string
			var gitRepo *promoterv1alpha1.GitRepository
			var promotionStrategy *promoterv1alpha1.PromotionStrategy
			var proposedCommitStatusDevelopment, proposedCommitStatusStaging *promoterv1alpha1.CommitStatus
			var typeNamespacedName types.NamespacedName
			var ctpDev, ctpStaging, ctpProd promoterv1alpha1.ChangeTransferPolicy
			var pullRequestDev, pullRequestStaging, pullRequestProd promoterv1alpha1.PullRequest

			BeforeEach(func() {
				By("Creating the resource")
				var scmSecret *v1.Secret
				var scmProvider *promoterv1alpha1.ScmProvider
				name, scmSecret, scmProvider, gitRepo, proposedCommitStatusDevelopment, proposedCommitStatusStaging, promotionStrategy = promotionStrategyResource(ctx, "promotion-strategy-with-proposed-commit-status", "default")
				setupInitialTestGitRepoOnServer(ctx, gitRepo)

				typeNamespacedName = types.NamespacedName{
					Name:      name,
					Namespace: "default",
				}

				promotionStrategy.Spec.ProposedCommitStatuses = []promoterv1alpha1.CommitStatusSelector{
					{
						Key: "no-deployments-allowed",
					},
				}
				proposedCommitStatusDevelopment.Spec.Name = "no-deployments-allowed"
				proposedCommitStatusDevelopment.Labels = map[string]string{
					promoterv1alpha1.CommitStatusLabel: "no-deployments-allowed",
				}
				proposedCommitStatusDevelopment.Spec.Url = "https://example.com/dev"

				proposedCommitStatusStaging.Spec.Name = "no-deployments-allowed"
				proposedCommitStatusStaging.Labels = map[string]string{
					promoterv1alpha1.CommitStatusLabel: "no-deployments-allowed",
				}

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())

				// Initialize empty structs for use in tests
				ctpDev = promoterv1alpha1.ChangeTransferPolicy{}
				ctpStaging = promoterv1alpha1.ChangeTransferPolicy{}
				ctpProd = promoterv1alpha1.ChangeTransferPolicy{}
				pullRequestDev = promoterv1alpha1.PullRequest{}
				pullRequestStaging = promoterv1alpha1.PullRequest{}
				pullRequestProd = promoterv1alpha1.PullRequest{}
			})

			AfterEach(func() {
				By("Cleaning up resources")
				_ = k8sClient.Delete(ctx, promotionStrategy)
			})

			It("should successfully reconcile the resource", func() {
				// Skip("Skipping test because of flakiness")
				By("Adding a pending commit")
				gitPath, err := os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())
				drySha, _ := makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")

				declareDependentsSuccessfulGate(promotionStrategy)
				Expect(k8sClient.Create(ctx, promotionStrategy)).To(Succeed())
				createDependentsSuccessfulCommitStatus(ctx, promotionStrategy)

				By("Checking that all the ChangeTransferPolicies and PRs are created and in their proper state")
				Eventually(func(g Gomega) {
					// Make sure proposed commits are created and the associated PRs
					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[0].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpDev)
					g.Expect(err).To(Succeed())
					g.Expect(ctpDev.Status.PullRequest).To(Not(BeNil()))
					g.Expect(ctpDev.Status.PullRequest.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(ctpDev.Status.PullRequest.ID).To(Not(BeZero()))
					g.Expect(ctpDev.Status.PullRequest.Url).To(ContainSubstring("localhost"))

					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[1].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpStaging)
					g.Expect(err).To(Succeed())
					g.Expect(ctpStaging.Status.PullRequest).To(Not(BeNil()))
					g.Expect(ctpStaging.Status.PullRequest.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(ctpStaging.Status.PullRequest.ID).To(Not(BeZero()))
					g.Expect(ctpStaging.Status.PullRequest.Url).To(ContainSubstring("localhost"))

					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[2].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpProd)
					g.Expect(err).To(Succeed())
					g.Expect(ctpProd.Status.PullRequest).To(Not(BeNil()))
					g.Expect(ctpProd.Status.PullRequest.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(ctpProd.Status.PullRequest.ID).To(Not(BeZero()))
					g.Expect(ctpProd.Status.PullRequest.Url).To(ContainSubstring("localhost"))

					// Dev PR should stay open because it has a proposed commit
					prName := scmTarget.prName(gitRepo, ctpDev.Spec.ProposedBranch, ctpDev.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestDev)
					g.Expect(err).To(Succeed())

					prName = scmTarget.prName(gitRepo, ctpStaging.Spec.ProposedBranch, ctpStaging.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestStaging)
					g.Expect(err).To(Succeed())

					prName = scmTarget.prName(gitRepo, ctpProd.Spec.ProposedBranch, ctpProd.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestProd)
					g.Expect(err).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[0].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpDev)
					g.Expect(err).To(Succeed())
					g.Expect(ctpDev.Status.Proposed.Dry.Sha).To(Equal(drySha))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Updating the commit status for the development environment to success")
				Eventually(func(g Gomega) {
					_, err = runGitCmd(ctx, gitPath, "fetch")
					Expect(err).NotTo(HaveOccurred())
					sha, err := runGitCmd(ctx, gitPath, "rev-parse", "origin/"+ctpDev.Spec.ProposedBranch)
					Expect(err).NotTo(HaveOccurred())
					sha = strings.TrimSpace(sha)

					// Check that the proposed commit has the correct sha, aka it has reconciled at least once since adding new commits
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[0].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpDev)
					g.Expect(err).To(Succeed())
					g.Expect(ctpDev.Status.Proposed.Hydrated.Sha).To(Equal(sha))

					g.Expect(sha).To(Not(BeEmpty()))
					// Only create if it doesn't exist yet (to handle Eventually retries)
					_, err = controllerutil.CreateOrUpdate(ctx, k8sClient, proposedCommitStatusDevelopment, func() error {
						proposedCommitStatusDevelopment.Spec.Sha = sha
						proposedCommitStatusDevelopment.Spec.Phase = promoterv1alpha1.CommitPhaseSuccess
						return nil
					})
					GinkgoLogr.Info("Updated commit status for development to sha: " + sha)
					g.Expect(err).To(Succeed())

					g.Expect(ctpDev.Status.Proposed.CommitStatuses).ToNot(BeEmpty())
					g.Expect(ctpDev.Status.Proposed.CommitStatuses[0].Url).To(Equal(proposedCommitStatusDevelopment.Spec.Url))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("By checking that the development pull request has been merged and that staging, production pull request are still open")
				Eventually(func(g Gomega) {
					prName := scmTarget.prName(gitRepo, ctpDev.Spec.ProposedBranch, ctpDev.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestDev)
					g.Expect(err).To(HaveOccurred())
					g.Expect(errors.IsNotFound(err)).To(BeTrue())

					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[0].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpDev)
					g.Expect(err).To(Succeed())
					g.Expect(ctpDev.Status.PullRequest).ToNot(BeNil(), "CTP should preserve PR status")
					g.Expect(ctpDev.Status.PullRequest.State).To(Equal(promoterv1alpha1.PullRequestMerged), "PR state should be merged")

					prName = scmTarget.prName(gitRepo, ctpStaging.Spec.ProposedBranch, ctpStaging.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestStaging)
					g.Expect(err).To(Succeed())

					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[1].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpStaging)
					g.Expect(err).To(Succeed())
					g.Expect(ctpStaging.Status.PullRequest).To(Not(BeNil()))

					prName = scmTarget.prName(gitRepo, ctpProd.Spec.ProposedBranch, ctpProd.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestProd)
					g.Expect(err).To(Succeed())

					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[2].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpProd)
					g.Expect(err).To(Succeed())
					g.Expect(ctpProd.Status.PullRequest).To(Not(BeNil()))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Updating the commit status for the staging environment to success")
				Eventually(func(g Gomega) {
					_, err = runGitCmd(ctx, gitPath, "fetch")
					Expect(err).NotTo(HaveOccurred())
					sha, err := runGitCmd(ctx, gitPath, "rev-parse", "origin/"+ctpStaging.Spec.ProposedBranch)
					Expect(err).NotTo(HaveOccurred())
					sha = strings.TrimSpace(sha)

					// Check that the proposed commit has the correct sha, aka it has reconciled at least once since adding new commits
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[1].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpStaging)
					g.Expect(err).To(Succeed())
					g.Expect(ctpStaging.Status.Proposed.Hydrated.Sha).To(Equal(sha))

					g.Expect(sha).To(Not(BeEmpty()))
					_, err = controllerutil.CreateOrUpdate(ctx, k8sClient, proposedCommitStatusStaging, func() error {
						proposedCommitStatusStaging.Spec.Sha = sha
						proposedCommitStatusStaging.Spec.Phase = promoterv1alpha1.CommitPhaseSuccess
						return nil
					})
					GinkgoLogr.Info("Updated commit status for staging to sha: " + sha)
					g.Expect(err).To(Succeed())

					g.Expect(ctpStaging.Status.Proposed.CommitStatuses).ToNot(BeEmpty())
					g.Expect(ctpStaging.Status.Proposed.CommitStatuses[0].Url).To(Equal(proposedCommitStatusStaging.Spec.Url))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("By checking that the development and staging pull requests are closed and production pull request are still open")
				Eventually(func(g Gomega) {
					prName := scmTarget.prName(gitRepo, ctpDev.Spec.ProposedBranch, ctpDev.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestDev)
					g.Expect(err).To(HaveOccurred())
					g.Expect(errors.IsNotFound(err)).To(BeTrue())

					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[0].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpDev)
					g.Expect(err).To(Succeed())
					g.Expect(ctpDev.Status.PullRequest).ToNot(BeNil(), "CTP should preserve PR status")
					g.Expect(ctpDev.Status.PullRequest.State).To(Equal(promoterv1alpha1.PullRequestMerged), "PR state should be merged")

					prName = scmTarget.prName(gitRepo, ctpStaging.Spec.ProposedBranch, ctpStaging.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestStaging)
					g.Expect(err).To(HaveOccurred())
					g.Expect(errors.IsNotFound(err)).To(BeTrue())

					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[1].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpStaging)
					g.Expect(err).To(Succeed())
					g.Expect(ctpStaging.Status.PullRequest).ToNot(BeNil(), "CTP should preserve PR status")
					g.Expect(ctpStaging.Status.PullRequest.State).To(Equal(promoterv1alpha1.PullRequestMerged), "PR state should be merged")

					prName = scmTarget.prName(gitRepo, ctpProd.Spec.ProposedBranch, ctpProd.Spec.ActiveBranch)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: typeNamespacedName.Namespace,
					}, &pullRequestProd)
					g.Expect(err).To(Succeed())

					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[2].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpProd)
					g.Expect(err).To(Succeed())
					g.Expect(ctpProd.Status.PullRequest).To(Not(BeNil()))
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      promotionStrategy.Name,
						Namespace: promotionStrategy.Namespace,
					}, promotionStrategy)
					g.Expect(err).To(Succeed())

					g.Expect(promotionStrategy.Status.Environments[0].PullRequest).ToNot(BeNil(), "PromotionStrategy should preserve PR status")
					g.Expect(promotionStrategy.Status.Environments[0].PullRequest.State).To(Equal(promoterv1alpha1.PullRequestMerged), "PR state should be merged")
					g.Expect(promotionStrategy.Status.Environments[1].PullRequest).ToNot(BeNil(), "PromotionStrategy should preserve PR status")
					g.Expect(promotionStrategy.Status.Environments[1].PullRequest.State).To(Equal(promoterv1alpha1.PullRequestMerged), "PR state should be merged")
					g.Expect(promotionStrategy.Status.Environments[2].PullRequest).To(Not(BeNil()))
					g.Expect(promotionStrategy.Status.Environments[2].PullRequest.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(promotionStrategy.Status.Environments[2].PullRequest.ID).To(Not(BeZero()))
					g.Expect(promotionStrategy.Status.Environments[2].PullRequest.Url).To(ContainSubstring("localhost"))

					g.Expect(promotionStrategy.Status.Environments).ToNot(BeEmpty())
					g.Expect(promotionStrategy.Status.Environments[0].Proposed.CommitStatuses).ToNot(BeEmpty())
					g.Expect(promotionStrategy.Status.Environments[0].Proposed.CommitStatuses[0].Url).To(Equal(proposedCommitStatusDevelopment.Spec.Url))

					for _, environment := range promotionStrategy.Status.Environments {
						g.Expect(environment.Proposed.Dry.Author).To(Equal("testuser <testmail@test.com>"))
						g.Expect(environment.Proposed.Dry.Subject).To(Equal("added fake manifests commit with timestamp"))
						g.Expect(environment.Proposed.Dry.Body).To(Equal(""))

						g.Expect(environment.Proposed.Hydrated.Author).To(Equal("testuser"))
						g.Expect(environment.Proposed.Hydrated.Subject).To(ContainSubstring("added pending commit from dry sha"))
						g.Expect(environment.Proposed.Hydrated.Body).To(Equal(""))

						g.Expect(environment.Proposed.Dry.References).To(HaveLen(1))
						g.Expect(environment.Proposed.Dry.References[0].Commit.Subject).To(Equal("This is a fix for an upstream issue"))
						g.Expect(environment.Proposed.Dry.References[0].Commit.Body).To(Equal("This is a body of the commit"))
						g.Expect(environment.Proposed.Dry.References[0].Commit.RepoURL).To(Equal("https://github.com/upstream/repo"))
						g.Expect(environment.Proposed.Dry.References[0].Commit.Sha).To(Equal("c4c862564afe56abf8cc8ac683eee3dc8bf96108"))
					}

					g.Expect(promotionStrategy.Status.Environments[0].Active.Dry.Author).To(Equal("testuser <testmail@test.com>"))
					g.Expect(promotionStrategy.Status.Environments[0].Active.Dry.Subject).To(Equal("added fake manifests commit with timestamp"))
					g.Expect(promotionStrategy.Status.Environments[0].Active.Dry.Body).To(Equal(""))

					scmTarget.expectPromotionMergeCommit(g, promotionStrategy.Status.Environments[0].Active.Hydrated)

					g.Expect(promotionStrategy.Status.Environments[0].Active.Dry.References).To(HaveLen(1))
					g.Expect(promotionStrategy.Status.Environments[0].Active.Dry.References[0].Commit.Subject).To(Equal("This is a fix for an upstream issue"))
					g.Expect(promotionStrategy.Status.Environments[0].Active.Dry.References[0].Commit.Body).To(Equal("This is a body of the commit"))
					g.Expect(promotionStrategy.Status.Environments[0].Active.Dry.References[0].Commit.RepoURL).To(Equal("https://github.com/upstream/repo"))
					g.Expect(promotionStrategy.Status.Environments[0].Active.Dry.References[0].Commit.Sha).To(Equal("c4c862564afe56abf8cc8ac683eee3dc8bf96108"))

					g.Expect(promotionStrategy.Status.Environments[1].Active.Dry.Author).To(Equal("testuser <testmail@test.com>"))
					g.Expect(promotionStrategy.Status.Environments[1].Active.Dry.Subject).To(Equal("added fake manifests commit with timestamp"))
					g.Expect(promotionStrategy.Status.Environments[1].Active.Dry.Body).To(Equal(""))
					scmTarget.expectPromotionMergeCommit(g, promotionStrategy.Status.Environments[1].Active.Hydrated)

					g.Expect(promotionStrategy.Status.Environments[0].PullRequest).ToNot(BeNil(), "PromotionStrategy should preserve PR status")
					g.Expect(promotionStrategy.Status.Environments[0].PullRequest.State).To(Equal(promoterv1alpha1.PullRequestMerged), "PR state should be merged")
					g.Expect(promotionStrategy.Status.Environments[1].PullRequest).ToNot(BeNil(), "PromotionStrategy should preserve PR status")
					g.Expect(promotionStrategy.Status.Environments[1].PullRequest.State).To(Equal(promoterv1alpha1.PullRequestMerged), "PR state should be merged")
					g.Expect(promotionStrategy.Status.Environments[2].PullRequest).To(Not(BeNil()))
				}, constants.EventuallyTimeout).Should(Succeed())
			})
		})
	})

	// docs/upgrading.md (0.52, ChangeTransferPolicy names) describes this transition; keep the two in step.
	Context("When ChangeTransferPolicies move from legacy names", func() {
		It("keeps a busy legacy policy until its promotion merges, switches, and survives a rollback", func() {
			name, scmSecret, scmProvider, gitRepo, _, _, ps := promotionStrategyResource(ctx, "ctp-rename", "default")
			ps.Spec.Environments[0].AutoMerge = new(false)
			psKey := types.NamespacedName{Name: name, Namespace: "default"}
			legacyName := utils.LegacyChangeTransferPolicyName(name, testBranchDevelopment)
			newName := utils.ChangeTransferPolicyNameForEnvironment(name, testBranchDevelopment)
			Expect(legacyName).NotTo(Equal(newName))
			legacyKey := types.NamespacedName{Name: legacyName, Namespace: "default"}
			newKey := types.NamespacedName{Name: newName, Namespace: "default"}

			// rollBack makes the strategy, and the policy it creates, name objects the way releases before
			// 0.52 did; upgrade undoes it.
			rollBack := func() {
				legacyChangeTransferPolicyNameStrategies.Store(psKey, struct{}{})
				for _, env := range ps.Spec.Environments {
					legacyPullRequestNamePolicies.Store(types.NamespacedName{
						Name:      utils.LegacyChangeTransferPolicyName(name, env.Branch),
						Namespace: "default",
					}, struct{}{})
				}
			}
			upgrade := func() {
				legacyChangeTransferPolicyNameStrategies.Delete(psKey)
				for _, env := range ps.Spec.Environments {
					legacyPullRequestNamePolicies.Delete(types.NamespacedName{
						Name:      utils.LegacyChangeTransferPolicyName(name, env.Branch),
						Namespace: "default",
					})
				}
			}
			// collectGarbage deletes this strategy's PullRequests whose controlling policy is gone, as the garbage
			// collector would; envtest runs none.
			collectGarbage := func() {
				var prs promoterv1alpha1.PullRequestList
				Expect(k8sClient.List(ctx, &prs, client.InNamespace("default"),
					client.MatchingLabels{promoterv1alpha1.PromotionStrategyLabel: utils.KubeSafeLabel(name)})).To(Succeed())
				for i := range prs.Items {
					owner := metav1.GetControllerOf(&prs.Items[i])
					Expect(owner).NotTo(BeNil())
					var ctp promoterv1alpha1.ChangeTransferPolicy
					err := k8sClient.Get(ctx, types.NamespacedName{Name: owner.Name, Namespace: "default"}, &ctp)
					if errors.IsNotFound(err) || (err == nil && ctp.UID != owner.UID) {
						Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &prs.Items[i]))).To(Succeed())
					}
				}
			}
			DeferCleanup(upgrade)
			setAutoMerge := func(autoMerge bool) {
				Eventually(func(g Gomega) {
					var live promoterv1alpha1.PromotionStrategy
					g.Expect(k8sClient.Get(ctx, psKey, &live)).To(Succeed())
					live.Spec.Environments[0].AutoMerge = new(autoMerge)
					g.Expect(k8sClient.Update(ctx, &live)).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())
			}
			// reconcileStrategy wakes the strategy through an update of a policy it owns.
			reconcileStrategy := func(policy types.NamespacedName) {
				patch := fmt.Sprintf(`{"metadata":{"annotations":{"test.promoter.argoproj.io/touched":%q}}}`, time.Now().String())
				Expect(k8sClient.Patch(ctx, &promoterv1alpha1.ChangeTransferPolicy{Name: policy.Name, Namespace: policy.Namespace},
					client.RawPatch(types.MergePatchType, []byte(patch)))).To(Succeed())
			}
			openPullRequest := func(owner types.NamespacedName) promoterv1alpha1.PullRequest {
				GinkgoHelper()
				var pr promoterv1alpha1.PullRequest
				Eventually(func(g Gomega) {
					var ctp promoterv1alpha1.ChangeTransferPolicy
					g.Expect(k8sClient.Get(ctx, owner, &ctp)).To(Succeed())
					var prs promoterv1alpha1.PullRequestList
					g.Expect(k8sClient.List(ctx, &prs, ctpPullRequestListOptions(&ctp))).To(Succeed())
					g.Expect(prs.Items).To(HaveLen(1))
					pr = prs.Items[0]
					g.Expect(metav1.IsControlledBy(&pr, &ctp)).To(BeTrue())
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(pr.Status.ID).NotTo(BeEmpty())
				}, constants.EventuallyTimeout).Should(Succeed())
				return pr
			}
			expectOnlyPolicy := func(live, gone types.NamespacedName, activeDrySha string) {
				GinkgoHelper()
				Eventually(func(g Gomega) {
					g.Expect(errors.IsNotFound(k8sClient.Get(ctx, gone, &promoterv1alpha1.ChangeTransferPolicy{}))).To(BeTrue())
					var ctp promoterv1alpha1.ChangeTransferPolicy
					g.Expect(k8sClient.Get(ctx, live, &ctp)).To(Succeed())
					g.Expect(ctp.Status.Active.Dry.Sha).To(Equal(activeDrySha))
				}, constants.EventuallyTimeout).Should(Succeed())
			}

			rollBack()
			setupInitialTestGitRepoOnServer(ctx, gitRepo)
			Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
			Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
			Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
			Expect(k8sClient.Create(ctx, ps)).To(Succeed())
			createDependentsSuccessfulCommitStatus(ctx, ps)
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, ps) })
			gitPath, err := os.MkdirTemp("", "*")
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { _ = os.RemoveAll(gitPath) })

			By("Waiting for the strategy to create its policies under legacy names")
			Eventually(func(g Gomega) {
				for _, env := range ps.Spec.Environments {
					var ctp promoterv1alpha1.ChangeTransferPolicy
					g.Expect(k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.LegacyChangeTransferPolicyName(name, env.Branch),
						Namespace: "default",
					}, &ctp)).To(Succeed())
					g.Expect(ctp.Status.Active.Hydrated.Sha).NotTo(BeEmpty())
				}
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Opening a promotion under the legacy policy name")
			firstDrySha, _ := makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")
			legacyPR := openPullRequest(legacyKey)

			By("Upgrading while that promotion is open")
			upgrade()
			reconcileStrategy(legacyKey)
			Consistently(func(g Gomega) {
				g.Expect(errors.IsNotFound(k8sClient.Get(ctx, newKey, &promoterv1alpha1.ChangeTransferPolicy{}))).To(BeTrue())
				var ctp promoterv1alpha1.ChangeTransferPolicy
				g.Expect(k8sClient.Get(ctx, legacyKey, &ctp)).To(Succeed())
				g.Expect(ctp.DeletionTimestamp.IsZero()).To(BeTrue())
				var pr promoterv1alpha1.PullRequest
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&legacyPR), &pr)).To(Succeed())
				g.Expect(pr.UID).To(Equal(legacyPR.UID))
				g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
			}, 5*time.Second).Should(Succeed())

			By("Merging it, after which the strategy switches to the new policy name")
			setAutoMerge(true)
			expectOnlyPolicy(newKey, legacyKey, firstDrySha)

			By("Checking the new policy's history is rebuilt from git and includes that promotion")
			Eventually(func(g Gomega) {
				var history promoterv1alpha1.ChangeTransferPolicyHistory
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{
					Name:      utils.GetChangeTransferPolicyHistoryName(newName),
					Namespace: "default",
				}, &history)).To(Succeed())
				g.Expect(history.Status.History).NotTo(BeEmpty())
				g.Expect(history.Status.History[0].Active.Dry.Sha).To(Equal(firstDrySha))
				g.Expect(history.Status.History[0].PullRequest).NotTo(BeNil())
				g.Expect(history.Status.History[0].PullRequest.ID).To(Equal(legacyPR.Status.ID))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Opening a promotion under the new policy name")
			setAutoMerge(false)
			secondDrySha, _ := makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")
			newPR := openPullRequest(newKey)

			By("Rolling back while that promotion is open")
			rollBack()
			reconcileStrategy(newKey)
			Eventually(func(g Gomega) {
				g.Expect(errors.IsNotFound(k8sClient.Get(ctx, newKey, &promoterv1alpha1.ChangeTransferPolicy{}))).To(BeTrue())
				g.Expect(k8sClient.Get(ctx, legacyKey, &promoterv1alpha1.ChangeTransferPolicy{})).To(Succeed())
			}, constants.EventuallyTimeout).Should(Succeed())
			collectGarbage()

			By("Checking the earlier release opens its own pull request and merges it")
			rolledBackPR := openPullRequest(legacyKey)
			Expect(rolledBackPR.UID).NotTo(Equal(newPR.UID))
			setAutoMerge(true)
			expectOnlyPolicy(legacyKey, newKey, secondDrySha)
		})
	})
})

func promotionStrategyResource(ctx context.Context, name, namespace string) (string, *v1.Secret, *promoterv1alpha1.ScmProvider, *promoterv1alpha1.GitRepository, *promoterv1alpha1.CommitStatus, *promoterv1alpha1.CommitStatus, *promoterv1alpha1.PromotionStrategy) { //nolint:unparam // namespace is always "default" in tests but kept for consistency
	stem := name + "-" + utils.KubeSafeUniqueName(randomString(15))
	secName := stem + "-sec"
	scmName := stem + "-scm"
	grName := stem + "-gr"
	psName := stem + "-ps"

	repo := scmTarget.newRepo(ctx, grName)

	scmSecret := &v1.Secret{
		TypeMeta:  metav1.TypeMeta{},
		Name:      secName,
		Namespace: namespace,
		Data:      scmTarget.secretData(repo),
	}

	scmProvider := &promoterv1alpha1.ScmProvider{
		TypeMeta:  metav1.TypeMeta{},
		Name:      scmName,
		Namespace: namespace,
		Spec:      scmTarget.scmProviderSpec(repo, secName),
		Status:    promoterv1alpha1.ScmProviderStatus{},
	}

	gitRepo := &promoterv1alpha1.GitRepository{
		Name:      grName,
		Namespace: namespace,
		Spec: scmTarget.gitRepositorySpec(repo, promoterv1alpha1.ScmProviderObjectReference{
			Kind: promoterv1alpha1.ScmProviderKind,
			Name: scmName,
		}),
	}

	commitStatusDevelopment := &promoterv1alpha1.CommitStatus{
		TypeMeta:  metav1.TypeMeta{},
		Name:      "development-" + grName,
		Namespace: namespace,
		Spec: promoterv1alpha1.CommitStatusSpec{
			RepositoryReference: promoterv1alpha1.ObjectReference{
				Name: grName,
			},
			Sha:         "",
			Name:        "",
			Description: "",
			Phase:       promoterv1alpha1.CommitPhasePending,
			Url:         "",
		},
	}

	commitStatusStaging := &promoterv1alpha1.CommitStatus{
		TypeMeta:  metav1.TypeMeta{},
		Name:      "staging-" + grName,
		Namespace: namespace,
		Spec: promoterv1alpha1.CommitStatusSpec{
			RepositoryReference: promoterv1alpha1.ObjectReference{
				Name: grName,
			},
			Sha:         "",
			Name:        "",
			Description: "",
			Phase:       promoterv1alpha1.CommitPhasePending,
			Url:         "",
		},
	}

	promotionStrategy := &promoterv1alpha1.PromotionStrategy{
		Name:      psName,
		Namespace: namespace,
		Spec: promoterv1alpha1.PromotionStrategySpec{
			RepositoryReference: promoterv1alpha1.ObjectReference{
				Name: grName,
			},
			OrderCommitStatusRef: promoterv1alpha1.OrderCommitStatusRef{
				Group: promoterv1alpha1.SchemeGroupVersion.Group,
				Kind:  "DependentsSuccessfulCommitStatus",
				Name:  psName,
			},
			Environments: []promoterv1alpha1.Environment{
				{Branch: testBranchDevelopment},
				{Branch: testBranchStaging},
				{Branch: testBranchProduction},
			},
		},
	}

	return psName, scmSecret, scmProvider, gitRepo, commitStatusDevelopment, commitStatusStaging, promotionStrategy
}

// declareDependentsSuccessfulGate sets the required orderCommitStatusRef on the PromotionStrategy.
// When dcsName is empty, ps.Name is used. Pair with createDependentsSuccessfulCommitStatus.
func declareDependentsSuccessfulGate(ps *promoterv1alpha1.PromotionStrategy) {
	ps.Spec.OrderCommitStatusRef = promoterv1alpha1.OrderCommitStatusRef{
		Group: promoterv1alpha1.SchemeGroupVersion.Group,
		Kind:  "DependentsSuccessfulCommitStatus",
		Name:  ps.Name,
	}
}

// createDependentsSuccessfulCommitStatus creates the DependentsSuccessfulCommitStatus referenced by
// orderCommitStatusRef. Call after the PromotionStrategy has been created (or create the DSCS first
// if the test expects the PS to reconcile successfully on the first pass).
func createDependentsSuccessfulCommitStatus(ctx context.Context, ps *promoterv1alpha1.PromotionStrategy) {
	dcsName := ps.Spec.OrderCommitStatusRef.Name
	if dcsName == "" {
		dcsName = ps.Name
	}
	dcs := &promoterv1alpha1.DependentsSuccessfulCommitStatus{
		Name: dcsName, Namespace: ps.Namespace,
		Spec: promoterv1alpha1.DependentsSuccessfulCommitStatusSpec{
			PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: ps.Name},
			Key:                  promoterv1alpha1.DependentsSuccessfulCommitStatusKey,
		},
	}
	Expect(k8sClient.Create(ctx, dcs)).To(Succeed())
}

func argocdApplications(namespace, appLabel, repoOwner, repoName string) (argocd.Application, argocd.Application, argocd.Application) {
	environments := []string{"development", "staging", "production"}
	apps := make([]argocd.Application, len(environments))
	for i, environment := range environments {
		envAppName := appLabel + "-" + environment
		envApp := argocd.Application{
			Kind:       "Application",
			APIVersion: "argoproj.io/v1alpha1",
			Name:       envAppName,
			Namespace:  namespace,
			Labels: map[string]string{
				"app": appLabel,
			},
			Spec: argocd.ApplicationSpec{
				SourceHydrator: &argocd.SourceHydrator{
					DrySource: argocd.DrySource{
						RepoURL: fmt.Sprintf("http://localhost:%s/%s/%s", gitServerPort, repoOwner, repoName),
					},
					SyncSource: argocd.SyncSource{
						TargetBranch: "environment/" + environment,
					},
				},
			},
			Status: argocd.ApplicationStatus{
				Sync: argocd.SyncStatus{
					Status: argocd.SyncStatusCodeOutOfSync,
				},
				Health: argocd.HealthStatus{
					Status:             argocd.HealthStatusHealthy,
					LastTransitionTime: &metav1.Time{Time: time.Now()},
				},
			},
		}
		apps[i] = envApp
	}
	return apps[0], apps[1], apps[2]
}

var _ = Describe("PromotionStrategy commit status key validation", func() {
	// Keys must be valid label values as a whole, because ChangeTransferPolicies select
	// CommitStatuses by the promoter.argoproj.io/commit-status label using the key as is.
	promotionStrategyWithKey := func(key string) *promoterv1alpha1.PromotionStrategy {
		return &promoterv1alpha1.PromotionStrategy{
			Name:      "key-validation",
			Namespace: "default",
			Spec: promoterv1alpha1.PromotionStrategySpec{
				RepositoryReference: promoterv1alpha1.ObjectReference{Name: "key-validation"},
				OrderCommitStatusRef: promoterv1alpha1.OrderCommitStatusRef{
					Group: promoterv1alpha1.SchemeGroupVersion.Group,
					Kind:  "DependentsSuccessfulCommitStatus",
					Name:  "key-validation",
				},
				ActiveCommitStatuses: []promoterv1alpha1.CommitStatusSelector{{Key: key}},
				Environments:         []promoterv1alpha1.Environment{{Branch: testBranchDevelopment}},
			},
		}
	}

	DescribeTable("accepts keys that are valid label values",
		func(key string) {
			Expect(k8sClient.Create(ctx, promotionStrategyWithKey(key), client.DryRunAll)).To(Succeed())
		},
		Entry("hyphenated", "argocd-health"),
		Entry("with a dot", "soak.time"),
		Entry("with an underscore", "my_check"),
		Entry("with consecutive hyphens", "a--b"),
		Entry("mixed case", "Deploy.Freeze"),
		Entry("single character", "x"),
	)

	DescribeTable("rejects keys that are not valid label values",
		func(key string) {
			err := k8sClient.Create(ctx, promotionStrategyWithKey(key), client.DryRunAll)
			Expect(errors.IsInvalid(err)).To(BeTrue(), "expected an Invalid error, got %v", err)
			Expect(err).To(MatchError(ContainSubstring("spec.activeCommitStatuses[0].key")))
		},
		Entry("trailing underscore", "env_"),
		Entry("trailing hyphen", "env-"),
		Entry("leading hyphen", "-env"),
		Entry("leading dot", ".env"),
		Entry("space", "my key"),
		Entry("slash", "team/check"),
	)
})

var _ = Describe("PromotionStrategy orderCommitStatusRef resolution", func() {
	var (
		ctx                              context.Context
		name                             string
		scmSecret                        *v1.Secret
		scmProvider                      *promoterv1alpha1.ScmProvider
		gitRepo                          *promoterv1alpha1.GitRepository
		promotionStrategy                *promoterv1alpha1.PromotionStrategy
		dependentsSuccessfulCommitStatus *promoterv1alpha1.DependentsSuccessfulCommitStatus
	)

	BeforeEach(func() {
		ctx = context.Background()
		name, scmSecret, scmProvider, gitRepo, _, _, promotionStrategy = promotionStrategyResource(ctx, "ps-dag-safety-check", "default")
	})

	AfterEach(func() {
		By("Cleaning up resources")
		if dependentsSuccessfulCommitStatus != nil {
			_ = k8sClient.Delete(ctx, dependentsSuccessfulCommitStatus)
			dependentsSuccessfulCommitStatus = nil
		}
		_ = k8sClient.Delete(ctx, promotionStrategy)
	})

	It("hard-fails the reconcile when orderCommitStatusRef points to a missing DependentsSuccessfulCommitStatus", func() {
		By("Creating a PromotionStrategy whose orderCommitStatusRef target does not exist")
		Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
		Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
		Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
		Expect(k8sClient.Create(ctx, promotionStrategy)).To(Succeed())

		By("Checking that the Ready condition reports the missing ordering gate")
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: "default"}, promotionStrategy)).To(Succeed())
			cond := meta.FindStatusCondition(promotionStrategy.Status.Conditions, string(promoterConditions.Ready))
			g.Expect(cond).ToNot(BeNil())
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(Equal(string(promoterConditions.ReconciliationError)))
			g.Expect(cond.Message).To(ContainSubstring("orderCommitStatusRef"))
			g.Expect(cond.Message).To(ContainSubstring("was not found"))
		}, constants.EventuallyTimeout).Should(Succeed())
	})

	It("hard-fails the reconcile when orderCommitStatusRef points to a DSCS with a mismatched promotionStrategyRef", func() {
		By("Creating a PromotionStrategy and a DSCS that references a different PS")
		Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
		Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
		Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
		Expect(k8sClient.Create(ctx, promotionStrategy)).To(Succeed())

		dependentsSuccessfulCommitStatus = &promoterv1alpha1.DependentsSuccessfulCommitStatus{
			Name: name, Namespace: "default",
			Spec: promoterv1alpha1.DependentsSuccessfulCommitStatusSpec{
				PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: "other-ps"},
				Key:                  promoterv1alpha1.DependentsSuccessfulCommitStatusKey,
			},
		}
		Expect(k8sClient.Create(ctx, dependentsSuccessfulCommitStatus)).To(Succeed())

		By("Checking that the PromotionStrategy's Ready condition reports the misconfiguration")
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: "default"}, promotionStrategy)).To(Succeed())
			cond := meta.FindStatusCondition(promotionStrategy.Status.Conditions, string(promoterConditions.Ready))
			g.Expect(cond).ToNot(BeNil())
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(Equal(string(promoterConditions.ReconciliationError)))
			g.Expect(cond.Message).To(ContainSubstring("promotionStrategyRef.name"))
		}, constants.EventuallyTimeout).Should(Succeed())
	})

	It("reconciles successfully when orderCommitStatusRef and the DSCS agree", func() {
		By("Creating a PromotionStrategy and matching DependentsSuccessfulCommitStatus")
		setupInitialTestGitRepoOnServer(ctx, gitRepo)
		Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
		Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
		Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
		Expect(k8sClient.Create(ctx, promotionStrategy)).To(Succeed())
		createDependentsSuccessfulCommitStatus(ctx, promotionStrategy)
		dependentsSuccessfulCommitStatus = &promoterv1alpha1.DependentsSuccessfulCommitStatus{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: "default"}, dependentsSuccessfulCommitStatus)).To(Succeed())

		By("Checking that the PromotionStrategy becomes Ready")
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: "default"}, promotionStrategy)).To(Succeed())
			cond := meta.FindStatusCondition(promotionStrategy.Status.Conditions, string(promoterConditions.Ready))
			g.Expect(cond).ToNot(BeNil())
			g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		}, constants.EventuallyTimeout).Should(Succeed())
	})

	It("injects the ordering gate key onto CTP proposedCommitStatuses without declaring it on the PS", func() {
		By("Creating a PromotionStrategy with no proposedCommitStatuses ordering key")
		setupInitialTestGitRepoOnServer(ctx, gitRepo)
		Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
		Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
		Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
		Expect(k8sClient.Create(ctx, promotionStrategy)).To(Succeed())
		createDependentsSuccessfulCommitStatus(ctx, promotionStrategy)
		dependentsSuccessfulCommitStatus = &promoterv1alpha1.DependentsSuccessfulCommitStatus{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: "default"}, dependentsSuccessfulCommitStatus)).To(Succeed())

		Eventually(func(g Gomega) {
			var ctp promoterv1alpha1.ChangeTransferPolicy
			ctpName := utils.ChangeTransferPolicyNameForEnvironment(name, testBranchDevelopment)
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: ctpName, Namespace: "default"}, &ctp)).To(Succeed())
			found := false
			for _, sel := range ctp.Spec.ProposedCommitStatuses {
				if sel.Key == promoterv1alpha1.DependentsSuccessfulCommitStatusKey {
					found = true
					break
				}
			}
			g.Expect(found).To(BeTrue())
		}, constants.EventuallyTimeout).Should(Succeed())
	})
})

var _ = Describe("PromotionStrategy Bug Tests", func() {
	Context("When PR merges while previous environment has non-passing checks", func() {
		Context("When PR is merged before checks pass", func() {
			var name string
			var gitRepo *promoterv1alpha1.GitRepository
			var promotionStrategy *promoterv1alpha1.PromotionStrategy
			var activeCommitStatusDevelopment, activeCommitStatusStaging *promoterv1alpha1.CommitStatus
			var typeNamespacedName types.NamespacedName
			var ctpDev, ctpStaging promoterv1alpha1.ChangeTransferPolicy

			BeforeEach(func() {
				By("Creating the resource")
				var scmSecret *v1.Secret
				var scmProvider *promoterv1alpha1.ScmProvider
				name, scmSecret, scmProvider, gitRepo, activeCommitStatusDevelopment, activeCommitStatusStaging, promotionStrategy = promotionStrategyResource(ctx, "promotion-strategy-bug-test", "default")
				setupInitialTestGitRepoOnServer(ctx, gitRepo)

				typeNamespacedName = types.NamespacedName{
					Name:      name,
					Namespace: "default",
				}

				promotionStrategy.Spec.ActiveCommitStatuses = []promoterv1alpha1.CommitStatusSelector{
					{
						Key: healthCheckCSKey,
					},
				}

				activeCommitStatusDevelopment.Spec.Name = healthCheckCSKey
				activeCommitStatusDevelopment.Labels = map[string]string{
					promoterv1alpha1.CommitStatusLabel: healthCheckCSKey,
				}
				activeCommitStatusStaging.Spec.Name = healthCheckCSKey
				activeCommitStatusStaging.Labels = map[string]string{
					promoterv1alpha1.CommitStatusLabel: healthCheckCSKey,
				}

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				declareDependentsSuccessfulGate(promotionStrategy)
				Expect(k8sClient.Create(ctx, promotionStrategy)).To(Succeed())
				createDependentsSuccessfulCommitStatus(ctx, promotionStrategy)

				// Initialize empty structs for use in tests
				ctpDev = promoterv1alpha1.ChangeTransferPolicy{}
				ctpStaging = promoterv1alpha1.ChangeTransferPolicy{}
			})

			AfterEach(func() {
				By("Cleaning up resources")
				_ = k8sClient.Delete(ctx, promotionStrategy)
			})

			It("should not update commit status to pending after PR is already merged", func() {
				By("Waiting for ChangeTransferPolicies to be created")
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[0].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpDev)
					g.Expect(err).To(Succeed())

					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[1].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpStaging)
					g.Expect(err).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Adding first commit")
				gitPath1, err := os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())
				firstDrySha, _ := makeChangeAndHydrateRepo(gitPath1, gitRepo, "first commit", "")

				By("Waiting for dev PR to be auto-merged (first commit)")
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      ctpDev.Name,
						Namespace: ctpDev.Namespace,
					}, &ctpDev)
					g.Expect(err).To(Succeed())
					g.Expect(ctpDev.Status.Active.Dry.Sha).To(Equal(firstDrySha))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Marking dev's active commit status as success for first commit")
				var firstDevActiveSha string
				Eventually(func(g Gomega) {
					_, err = runGitCmd(ctx, gitPath1, "fetch")
					Expect(err).NotTo(HaveOccurred())
					sha, err := runGitCmd(ctx, gitPath1, "rev-parse", "origin/"+ctpDev.Spec.ActiveBranch)
					Expect(err).NotTo(HaveOccurred())
					firstDevActiveSha = strings.TrimSpace(sha)

					_, err = controllerutil.CreateOrUpdate(ctx, k8sClient, activeCommitStatusDevelopment, func() error {
						activeCommitStatusDevelopment.Spec.Sha = firstDevActiveSha
						activeCommitStatusDevelopment.Spec.Phase = promoterv1alpha1.CommitPhaseSuccess
						return nil
					})
					g.Expect(err).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Waiting for staging PR to be auto-merged (first commit)")
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      ctpStaging.Name,
						Namespace: ctpStaging.Namespace,
					}, &ctpStaging)
					g.Expect(err).To(Succeed())
					g.Expect(ctpStaging.Status.Active.Dry.Sha).To(Equal(firstDrySha))
					// At this point, staging's active == proposed (both are firstDrySha)
					g.Expect(ctpStaging.Status.Proposed.Dry.Sha).To(Equal(firstDrySha))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Verifying staging stays stable with active == proposed (ensure skip logic kicks in)")
				Consistently(func(g Gomega) {
					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      ctpStaging.Name,
						Namespace: ctpStaging.Namespace,
					}, &ctpStaging)
					g.Expect(err).To(Succeed())
					g.Expect(ctpStaging.Status.Active.Dry.Sha).To(Equal(firstDrySha))
					g.Expect(ctpStaging.Status.Proposed.Dry.Sha).To(Equal(firstDrySha))
				}, time.Second*5, time.Millisecond*500).Should(Succeed())

				By("Capturing baseline: DAG ordering commit status should be at success")
				// The gate CommitStatus is produced by the DependentsSuccessfulCommitStatus that the
				// DependentsSuccessfulCommitStatus controller generates. Look it up by its gate-key
				// and environment labels rather than reconstructing the resource name, so the test
				// does not depend on the naming scheme.
				commitStatus := &promoterv1alpha1.CommitStatus{}
				var commitStatusOriginalSha string
				var commitStatusOriginalPhase promoterv1alpha1.CommitStatusPhase

				gateLabels := client.MatchingLabels{
					promoterv1alpha1.CommitStatusLabel: promoterv1alpha1.DependentsSuccessfulCommitStatusKey,
					promoterv1alpha1.EnvironmentLabel:  utils.KubeSafeLabel(ctpStaging.Spec.ActiveBranch),
				}
				// The gate is owned by the generated DependentsSuccessfulCommitStatus (named after this test's
				// resources), so filter by owner name to isolate this test's gate from other tests
				// that may have a gate on the same environment branch.
				getDAGOrderingGate := func(g Gomega) promoterv1alpha1.CommitStatus {
					csList := promoterv1alpha1.CommitStatusList{}
					g.Expect(k8sClient.List(ctx, &csList, gateLabels)).To(Succeed())
					var matches []promoterv1alpha1.CommitStatus
					for _, cs := range csList.Items {
						for _, owner := range cs.OwnerReferences {
							if owner.Name == name {
								matches = append(matches, cs)
								break
							}
						}
					}
					g.Expect(matches).To(HaveLen(1))
					return matches[0]
				}
				Eventually(func(g Gomega) {
					*commitStatus = getDAGOrderingGate(g)
					g.Expect(commitStatus.Spec.Phase).To(Equal(promoterv1alpha1.CommitPhaseSuccess))
				}, constants.EventuallyTimeout).Should(Succeed())

				// Capture baseline values
				commitStatusOriginalSha = commitStatus.Spec.Sha
				commitStatusOriginalPhase = commitStatus.Spec.Phase

				GinkgoLogr.Info("Baseline commit status captured",
					"phase", commitStatusOriginalPhase,
					"sha", commitStatusOriginalSha)

				By("Setting dev's commit status to PENDING (simulating a non-passing check)")
				Eventually(func(g Gomega) {
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      activeCommitStatusDevelopment.Name,
						Namespace: activeCommitStatusDevelopment.Namespace,
					}, activeCommitStatusDevelopment)
					g.Expect(err).To(Succeed())

					activeCommitStatusDevelopment.Spec.Phase = promoterv1alpha1.CommitPhasePending
					err = k8sClient.Update(ctx, activeCommitStatusDevelopment)
					g.Expect(err).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Triggering PromotionStrategy reconciliation multiple times to test skip logic")
				for range 5 {
					Eventually(func(g Gomega) {
						err := k8sClient.Get(ctx, typeNamespacedName, promotionStrategy)
						g.Expect(err).To(Succeed())
						orig := promotionStrategy.DeepCopy()
						if promotionStrategy.Annotations == nil {
							promotionStrategy.Annotations = make(map[string]string)
						}
						// Use a test annotation to trigger reconciliation by modifying the object
						promotionStrategy.Annotations["test-trigger"] = metav1.Now().Format(time.RFC3339)
						err = k8sClient.Patch(ctx, promotionStrategy, client.MergeFrom(orig))
						g.Expect(err).To(Succeed())
					}, constants.EventuallyTimeout).Should(Succeed())
				}

				By("Verifying commit status was NOT updated after staging PR merged")
				// The bug would be: commit status gets updated to "pending" even though staging's active == proposed
				// Prevent this by skipping the update when active == proposed
				// Use Consistently (not Eventually) since we're checking that something DOESN'T change
				Consistently(func(g Gomega) {
					gate := getDAGOrderingGate(g)
					commitStatus := &gate

					// Phase should stay at success
					g.Expect(commitStatus.Spec.Phase).To(Equal(commitStatusOriginalPhase),
						"CommitStatus phase changed from '%s' to '%s' after PR merged. "+
							"The skip logic should have prevented any updates.",
						commitStatusOriginalPhase, commitStatus.Spec.Phase)

					// SHA should not have changed - it should still point to the original merged commit
					g.Expect(commitStatus.Spec.Sha).To(Equal(commitStatusOriginalSha),
						"CommitStatus SHA changed from '%s' to '%s' after PR merged. "+
							"The skip logic should have kept it pointing to the original merged commit.",
						commitStatusOriginalSha, commitStatus.Spec.Sha)
				}, time.Second*5, time.Millisecond*500).Should(Succeed())

				GinkgoLogr.Info("Final commit status state (after all reconciliations)",
					"phase", commitStatus.Spec.Phase,
					"sha", commitStatus.Spec.Sha,
					"originalPhase", commitStatusOriginalPhase,
					"originalSha", commitStatusOriginalSha)

				By("Verifying staging CTP still has active == proposed")
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      ctpStaging.Name,
						Namespace: ctpStaging.Namespace,
					}, &ctpStaging)
					g.Expect(err).To(Succeed())
					g.Expect(ctpStaging.Status.Active.Dry.Sha).To(Equal(ctpStaging.Status.Proposed.Dry.Sha),
						"Staging should still have active == proposed")
				}, constants.EventuallyTimeout).Should(Succeed())
			})
		})
	})

	Context("When environment branch names are changed", func() {
		Context("When cleaning up orphaned CTPs", func() {
			var name string
			var gitRepo *promoterv1alpha1.GitRepository
			var promotionStrategy *promoterv1alpha1.PromotionStrategy
			var typeNamespacedName types.NamespacedName
			var oldCtpDevName, oldCtpStagingName, oldCtpProdName string

			BeforeEach(func() {
				By("Creating initial resources with environments/dev naming")
				var scmSecret *v1.Secret
				var scmProvider *promoterv1alpha1.ScmProvider
				name, scmSecret, scmProvider, gitRepo, _, _, promotionStrategy = promotionStrategyResource(ctx, "promotion-strategy-cleanup-test", "default")

				// Setup git repo with branches using "environments" prefix (with typo)
				setupInitialTestGitRepoOnServer(ctx, gitRepo)

				// Modify the PromotionStrategy to use "environments" prefix (simulating typo)
				promotionStrategy.Spec.Environments = []promoterv1alpha1.Environment{
					{
						Branch:    "environments/development",
						AutoMerge: new(true),
					},
					{
						Branch:    "environments/staging",
						AutoMerge: new(true),
					},
					{
						Branch:    "environments/production",
						AutoMerge: new(true),
					},
				}

				typeNamespacedName = types.NamespacedName{
					Name:      name,
					Namespace: "default",
				}

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				declareDependentsSuccessfulGate(promotionStrategy)
				Expect(k8sClient.Create(ctx, promotionStrategy)).To(Succeed())
				createDependentsSuccessfulCommitStatus(ctx, promotionStrategy)
			})

			AfterEach(func() {
				By("Cleaning up resources")
				_ = k8sClient.Delete(ctx, promotionStrategy)
			})

			It("should cleanup orphaned ChangeTransferPolicies", func() {
				// Wait for initial CTPs to be created with wrong names
				By("Waiting for initial ChangeTransferPolicies to be created")
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, promotionStrategy)
					g.Expect(err).To(Succeed())

					oldCtpDevName = utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, "environments/development")
					oldCtpStagingName = utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, "environments/staging")
					oldCtpProdName = utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, "environments/production")

					oldCtpDev := &promoterv1alpha1.ChangeTransferPolicy{}
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      oldCtpDevName,
						Namespace: "default",
					}, oldCtpDev)
					g.Expect(err).To(Succeed())

					oldCtpStaging := &promoterv1alpha1.ChangeTransferPolicy{}
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      oldCtpStagingName,
						Namespace: "default",
					}, oldCtpStaging)
					g.Expect(err).To(Succeed())

					oldCtpProd := &promoterv1alpha1.ChangeTransferPolicy{}
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      oldCtpProdName,
						Namespace: "default",
					}, oldCtpProd)
					g.Expect(err).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Updating PromotionStrategy to fix branch names (environments -> environment)")
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, promotionStrategy)
					g.Expect(err).To(Succeed())

					// Fix the typo in branch names
					promotionStrategy.Spec.Environments = []promoterv1alpha1.Environment{
						{
							Branch:    testBranchDevelopment, // "environment/development"
							AutoMerge: new(true),
						},
						{
							Branch:    testBranchStaging, // "environment/staging"
							AutoMerge: new(true),
						},
						{
							Branch:    testBranchProduction, // "environment/production"
							AutoMerge: new(true),
						},
					}

					err = k8sClient.Update(ctx, promotionStrategy)
					g.Expect(err).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Verifying new ChangeTransferPolicies are created with correct names")
				newCtpDev := &promoterv1alpha1.ChangeTransferPolicy{}
				newCtpStaging := &promoterv1alpha1.ChangeTransferPolicy{}
				newCtpProd := &promoterv1alpha1.ChangeTransferPolicy{}

				Eventually(func(g Gomega) {
					newCtpDevName := utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, testBranchDevelopment)
					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      newCtpDevName,
						Namespace: "default",
					}, newCtpDev)
					g.Expect(err).To(Succeed())
					g.Expect(newCtpDev.Spec.ActiveBranch).To(Equal(testBranchDevelopment))

					newCtpStagingName := utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, testBranchStaging)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      newCtpStagingName,
						Namespace: "default",
					}, newCtpStaging)
					g.Expect(err).To(Succeed())
					g.Expect(newCtpStaging.Spec.ActiveBranch).To(Equal(testBranchStaging))

					newCtpProdName := utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, testBranchProduction)
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      newCtpProdName,
						Namespace: "default",
					}, newCtpProd)
					g.Expect(err).To(Succeed())
					g.Expect(newCtpProd.Spec.ActiveBranch).To(Equal(testBranchProduction))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Verifying old ChangeTransferPolicies are deleted")
				Eventually(func(g Gomega) {
					oldCtpDev := &promoterv1alpha1.ChangeTransferPolicy{}
					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      oldCtpDevName,
						Namespace: "default",
					}, oldCtpDev)
					g.Expect(errors.IsNotFound(err)).To(BeTrue(), "Old dev CTP should be deleted")

					oldCtpStaging := &promoterv1alpha1.ChangeTransferPolicy{}
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      oldCtpStagingName,
						Namespace: "default",
					}, oldCtpStaging)
					g.Expect(errors.IsNotFound(err)).To(BeTrue(), "Old staging CTP should be deleted")

					oldCtpProd := &promoterv1alpha1.ChangeTransferPolicy{}
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      oldCtpProdName,
						Namespace: "default",
					}, oldCtpProd)
					g.Expect(errors.IsNotFound(err)).To(BeTrue(), "Old prod CTP should be deleted")
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Verifying only 3 ChangeTransferPolicies exist for this PromotionStrategy")
				Eventually(func(g Gomega) {
					ctpList := &promoterv1alpha1.ChangeTransferPolicyList{}
					err := k8sClient.List(ctx, ctpList, client.InNamespace("default"), client.MatchingLabels{
						promoterv1alpha1.PromotionStrategyLabel: utils.KubeSafeLabel(promotionStrategy.Name),
					})
					g.Expect(err).To(Succeed())
					g.Expect(ctpList.Items).To(HaveLen(3), "Should have exactly 3 CTPs after cleanup")
				}, constants.EventuallyTimeout).Should(Succeed())

				Expect(k8sClient.Delete(ctx, promotionStrategy)).To(Succeed())
			})
		})
	})

	Context("When an environment is removed from PromotionStrategy", func() {
		var name string
		var gitRepo *promoterv1alpha1.GitRepository
		var promotionStrategy *promoterv1alpha1.PromotionStrategy
		var typeNamespacedName types.NamespacedName

		BeforeEach(func() {
			By("Creating repository and SCM resources (PromotionStrategy created in test after hydration)")
			var scmSecret *v1.Secret
			var scmProvider *promoterv1alpha1.ScmProvider
			name, scmSecret, scmProvider, gitRepo, _, _, promotionStrategy = promotionStrategyResource(ctx, "promotion-strategy-remove-env", "default")

			setupInitialTestGitRepoOnServer(ctx, gitRepo)

			promotionStrategy.Spec.ProposedCommitStatuses = []promoterv1alpha1.CommitStatusSelector{
				{Key: "test-validation"}, // Will never pass, and that's okay. We're just trying to confirm that PRs get cleaned up, not that they get merged.
			}
			promotionStrategy.Spec.Environments = []promoterv1alpha1.Environment{
				{
					Branch:    testBranchDevelopment,
					AutoMerge: new(true),
				},
				{
					Branch:    testBranchStaging,
					AutoMerge: new(true),
				},
				{
					Branch:    testBranchProduction,
					AutoMerge: new(true),
				},
			}

			typeNamespacedName = types.NamespacedName{
				Name:      name,
				Namespace: "default",
			}

			Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
			Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
			Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
		})

		AfterEach(func() {
			By("Cleaning up resources")
			_ = k8sClient.Delete(ctx, promotionStrategy)
		})

		// Orphan cleanup when an environment is removed: production ChangeTransferPolicy should be deleted via
		// cleanupOrphanedChangeTransferPolicies. For the owned PullRequest, envtest does not run kube garbage
		// collection like a real cluster, so we accept either PullRequest deletion or removal of
		// ChangeTransferPolicyPullRequestFinalizer—either proves the CTP is no longer blocking PR cleanup.
		It("should delete the orphaned ChangeTransferPolicy and unblock production PullRequest cleanup for the removed environment", func() {
			By("Hydrating proposed branches then creating PromotionStrategy")
			gitPath, err := os.MkdirTemp("", "*")
			Expect(err).NotTo(HaveOccurred())
			defer func() { _ = os.RemoveAll(gitPath) }()
			makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")
			declareDependentsSuccessfulGate(promotionStrategy)
			Expect(k8sClient.Create(ctx, promotionStrategy)).To(Succeed())
			createDependentsSuccessfulCommitStatus(ctx, promotionStrategy)

			var ctpDev, ctpStaging, ctpProd promoterv1alpha1.ChangeTransferPolicy
			var pullRequestDev, pullRequestStaging, pullRequestProd promoterv1alpha1.PullRequest
			var ctpProdName, prProdName string

			By("Waiting for ChangeTransferPolicies and PullRequests for all three environments")
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, typeNamespacedName, promotionStrategy)
				g.Expect(err).To(Succeed())

				err = k8sClient.Get(ctx, types.NamespacedName{
					Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, testBranchDevelopment),
					Namespace: typeNamespacedName.Namespace,
				}, &ctpDev)
				g.Expect(err).To(Succeed())
				g.Expect(ctpDev.Status.PullRequest).ToNot(BeNil())
				g.Expect(ctpDev.Status.PullRequest.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				g.Expect(ctpDev.Status.PullRequest.ID).ToNot(BeZero())

				err = k8sClient.Get(ctx, types.NamespacedName{
					Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, testBranchStaging),
					Namespace: typeNamespacedName.Namespace,
				}, &ctpStaging)
				g.Expect(err).To(Succeed())
				g.Expect(ctpStaging.Status.PullRequest).ToNot(BeNil())
				g.Expect(ctpStaging.Status.PullRequest.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				g.Expect(ctpStaging.Status.PullRequest.ID).ToNot(BeZero())

				err = k8sClient.Get(ctx, types.NamespacedName{
					Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, testBranchProduction),
					Namespace: typeNamespacedName.Namespace,
				}, &ctpProd)
				g.Expect(err).To(Succeed())
				g.Expect(ctpProd.Status.PullRequest).ToNot(BeNil())
				g.Expect(ctpProd.Status.PullRequest.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				g.Expect(ctpProd.Status.PullRequest.ID).ToNot(BeZero())

				prName := scmTarget.prName(gitRepo, ctpDev.Spec.ProposedBranch, ctpDev.Spec.ActiveBranch)
				err = k8sClient.Get(ctx, types.NamespacedName{
					Name:      prName,
					Namespace: typeNamespacedName.Namespace,
				}, &pullRequestDev)
				g.Expect(err).To(Succeed())

				prName = scmTarget.prName(gitRepo, ctpStaging.Spec.ProposedBranch, ctpStaging.Spec.ActiveBranch)
				err = k8sClient.Get(ctx, types.NamespacedName{
					Name:      prName,
					Namespace: typeNamespacedName.Namespace,
				}, &pullRequestStaging)
				g.Expect(err).To(Succeed())

				ctpProdName = utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, testBranchProduction)
				prProdName = scmTarget.prName(gitRepo, ctpProd.Spec.ProposedBranch, ctpProd.Spec.ActiveBranch)
				err = k8sClient.Get(ctx, types.NamespacedName{
					Name:      prProdName,
					Namespace: typeNamespacedName.Namespace,
				}, &pullRequestProd)
				g.Expect(err).To(Succeed())
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Removing production environment from PromotionStrategy")
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, typeNamespacedName, promotionStrategy)
				g.Expect(err).To(Succeed())

				promotionStrategy.Spec.Environments = []promoterv1alpha1.Environment{
					{
						Branch:    testBranchDevelopment,
						AutoMerge: new(true),
					},
					{
						Branch:    testBranchStaging,
						AutoMerge: new(true),
					},
				}

				err = k8sClient.Update(ctx, promotionStrategy)
				g.Expect(err).To(Succeed())
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Verifying production ChangeTransferPolicy is deleted")
			Eventually(func(g Gomega) {
				ctp := &promoterv1alpha1.ChangeTransferPolicy{}
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      ctpProdName,
					Namespace: typeNamespacedName.Namespace,
				}, ctp)
				g.Expect(errors.IsNotFound(err)).To(BeTrue(), "production ChangeTransferPolicy should be deleted when removed from PromotionStrategy, but it was present with finalizers: "+fmt.Sprint(ctp.Finalizers))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Verifying production PullRequest is deleted or no longer has the ChangeTransferPolicy finalizer")
			Eventually(func(g Gomega) {
				pr := &promoterv1alpha1.PullRequest{}
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      prProdName,
					Namespace: typeNamespacedName.Namespace,
				}, pr)
				if errors.IsNotFound(err) {
					return
				}
				g.Expect(err).To(Succeed())
				g.Expect(pr.Finalizers).NotTo(ContainElement(promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer),
					"production PullRequest should be gone or no longer blocked by CTP; finalizers were: "+fmt.Sprint(pr.Finalizers))
			}, constants.EventuallyTimeout).Should(Succeed())

			Expect(k8sClient.Delete(ctx, promotionStrategy)).To(Succeed())
		})
	})

	Context("Out-of-order hydration protection", func() {
		// This test verifies that the system correctly blocks downstream environments
		// from promoting when upstream environments haven't been hydrated yet.

		var name string
		var gitRepo *promoterv1alpha1.GitRepository
		var promotionStrategy *promoterv1alpha1.PromotionStrategy
		var activeCommitStatusDevelopment, activeCommitStatusStaging *promoterv1alpha1.CommitStatus
		var typeNamespacedName types.NamespacedName
		var ctpDev, ctpStaging promoterv1alpha1.ChangeTransferPolicy

		// getDAGOrderingGate returns the DAG ordering gate CommitStatus for the given
		// environment branch. The gate is produced by the DependentsSuccessfulCommitStatus that the
		// DependentsSuccessfulCommitStatus controller generates (named after this test's resources),
		// so filter by owner name to isolate this test's gate from any other test's.
		getDAGOrderingGate := func(g Gomega, branch string) promoterv1alpha1.CommitStatus {
			csList := promoterv1alpha1.CommitStatusList{}
			g.Expect(k8sClient.List(ctx, &csList, client.MatchingLabels{
				promoterv1alpha1.CommitStatusLabel: promoterv1alpha1.DependentsSuccessfulCommitStatusKey,
				promoterv1alpha1.EnvironmentLabel:  utils.KubeSafeLabel(branch),
			})).To(Succeed())
			var matches []promoterv1alpha1.CommitStatus
			for _, cs := range csList.Items {
				for _, owner := range cs.OwnerReferences {
					if owner.Name == name {
						matches = append(matches, cs)
						break
					}
				}
			}
			g.Expect(matches).To(HaveLen(1))
			return matches[0]
		}

		BeforeEach(func() {
			By("Creating the resources with active commit statuses to enable previous environment checks")
			var scmSecret *v1.Secret
			var scmProvider *promoterv1alpha1.ScmProvider
			name, scmSecret, scmProvider, gitRepo, activeCommitStatusDevelopment, activeCommitStatusStaging, promotionStrategy = promotionStrategyResource(ctx, "out-of-order-hydration-test", "default")
			setupInitialTestGitRepoOnServer(ctx, gitRepo)

			typeNamespacedName = types.NamespacedName{
				Name:      name,
				Namespace: "default",
			}

			// Configure active commit statuses - this enables the previous environment check
			promotionStrategy.Spec.ActiveCommitStatuses = []promoterv1alpha1.CommitStatusSelector{
				{
					Key: healthCheckCSKey,
				},
			}
			declareDependentsSuccessfulGate(promotionStrategy)
			activeCommitStatusDevelopment.Spec.Name = healthCheckCSKey
			activeCommitStatusDevelopment.Labels = map[string]string{
				promoterv1alpha1.CommitStatusLabel: healthCheckCSKey,
			}
			activeCommitStatusStaging.Spec.Name = healthCheckCSKey
			activeCommitStatusStaging.Labels = map[string]string{
				promoterv1alpha1.CommitStatusLabel: healthCheckCSKey,
			}

			Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
			Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
			Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
			Expect(k8sClient.Create(ctx, promotionStrategy)).To(Succeed())
			createDependentsSuccessfulCommitStatus(ctx, promotionStrategy)

			ctpDev = promoterv1alpha1.ChangeTransferPolicy{}
			ctpStaging = promoterv1alpha1.ChangeTransferPolicy{}
		})

		AfterEach(func() {
			By("Cleaning up resources")
			_ = k8sClient.Delete(ctx, promotionStrategy)
		})

		It("should block staging promotion when dev hasn't been hydrated for the same dry commit", func() {
			By("Waiting for ChangeTransferPolicies to be created and reconciled")
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[0].Branch),
					Namespace: typeNamespacedName.Namespace,
				}, &ctpDev)
				g.Expect(err).To(Succeed())
				g.Expect(ctpDev.Status.Active.Dry.Sha).NotTo(BeEmpty())

				err = k8sClient.Get(ctx, types.NamespacedName{
					Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[1].Branch),
					Namespace: typeNamespacedName.Namespace,
				}, &ctpStaging)
				g.Expect(err).To(Succeed())
				g.Expect(ctpStaging.Status.Active.Dry.Sha).NotTo(BeEmpty())
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Making a change and hydrating all environments (normal flow first)")
			gitPath1, err := os.MkdirTemp("", "*")
			Expect(err).NotTo(HaveOccurred())
			defer func() { _ = os.RemoveAll(gitPath1) }()
			firstDrySha, _ := makeChangeAndHydrateRepo(gitPath1, gitRepo, "first commit", "")

			By("Setting dev's commit status to success so staging can promote")
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      ctpDev.Name,
					Namespace: ctpDev.Namespace,
				}, &ctpDev)
				g.Expect(err).To(Succeed())
				g.Expect(ctpDev.Status.Active.Dry.Sha).To(Equal(firstDrySha))
			}, constants.EventuallyTimeout).Should(Succeed())

			// Get the active hydrated SHA for dev to set the commit status
			_, err = runGitCmd(ctx, gitPath1, "fetch")
			Expect(err).NotTo(HaveOccurred())
			devActiveSha, err := runGitCmd(ctx, gitPath1, "rev-parse", "origin/"+ctpDev.Spec.ActiveBranch)
			Expect(err).NotTo(HaveOccurred())
			devActiveSha = strings.TrimSpace(devActiveSha)

			_, err = controllerutil.CreateOrUpdate(ctx, k8sClient, activeCommitStatusDevelopment, func() error {
				activeCommitStatusDevelopment.Spec.Sha = devActiveSha
				activeCommitStatusDevelopment.Spec.Phase = promoterv1alpha1.CommitPhaseSuccess
				return nil
			})
			Expect(err).To(Succeed())

			By("Waiting for staging to be promoted (first commit)")
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      ctpStaging.Name,
					Namespace: ctpStaging.Namespace,
				}, &ctpStaging)
				g.Expect(err).To(Succeed())
				g.Expect(ctpStaging.Status.Active.Dry.Sha).To(Equal(firstDrySha))
			}, constants.EventuallyTimeout).Should(Succeed())

			// Set staging's commit status to success
			stagingActiveSha, err := runGitCmd(ctx, gitPath1, "rev-parse", "origin/"+ctpStaging.Spec.ActiveBranch)
			Expect(err).NotTo(HaveOccurred())
			stagingActiveSha = strings.TrimSpace(stagingActiveSha)
			_, err = controllerutil.CreateOrUpdate(ctx, k8sClient, activeCommitStatusStaging, func() error {
				activeCommitStatusStaging.Spec.Sha = stagingActiveSha
				activeCommitStatusStaging.Spec.Phase = promoterv1alpha1.CommitPhaseSuccess
				return nil
			})
			Expect(err).To(Succeed())

			By("Now simulating out-of-order hydration: hydrate ONLY staging for a new commit")
			gitPath2, err := cloneTestRepo(ctx, gitRepo)
			Expect(err).NotTo(HaveOccurred())
			defer func() { _ = os.RemoveAll(gitPath2) }()

			secondDrySha, err := makeDryCommit(ctx, gitPath2, "second commit - will be hydrated out of order")
			Expect(err).NotTo(HaveOccurred())

			By("Hydrating ONLY staging-next (simulating out-of-order hydration)")
			err = hydrateEnvironment(ctx, gitPath2, "environment/staging-next", secondDrySha, "hydrate staging for second dry sha")
			Expect(err).NotTo(HaveOccurred())

			By("Verifying staging sees the new proposed dry SHA")
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      ctpStaging.Name,
					Namespace: ctpStaging.Namespace,
				}, &ctpStaging)
				g.Expect(err).To(Succeed())
				g.Expect(ctpStaging.Status.Proposed.Dry.Sha).To(Equal(secondDrySha))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Verifying dev still has the old proposed dry SHA (hasn't been hydrated)")
			Consistently(func(g Gomega) {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      ctpDev.Name,
					Namespace: ctpDev.Namespace,
				}, &ctpDev)
				g.Expect(err).To(Succeed())
				// Dev's proposed should still be the first dry SHA
				g.Expect(ctpDev.Status.Proposed.Dry.Sha).To(Equal(firstDrySha))
			}, 3*time.Second, 500*time.Millisecond).Should(Succeed())

			By("Verifying the previous environment commit status is pending (blocking staging)")
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, typeNamespacedName, promotionStrategy)
				g.Expect(err).To(Succeed())
				g.Expect(promotionStrategy.Status.Environments).To(HaveLen(3))

				// Check that staging has a pending previous environment status
				stagingEnv := promotionStrategy.Status.Environments[1]
				g.Expect(stagingEnv.Proposed.Dry.Sha).To(Equal(secondDrySha))

				// The previous environment commit status should exist and be pending
				prevEnvCS := getDAGOrderingGate(g, ctpStaging.Spec.ActiveBranch)
				g.Expect(prevEnvCS.Spec.Phase).To(Equal(promoterv1alpha1.CommitPhasePending))
				g.Expect(prevEnvCS.Spec.Description).To(Equal(fmt.Sprintf(
					`Waiting for hydrator on %q to process dry %s (currently %s)`,
					testBranchDevelopment, secondDrySha[:7], firstDrySha[:7])))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Now hydrating dev-next with the second dry SHA")
			err = hydrateEnvironment(ctx, gitPath2, testBranchDevelopmentNext, secondDrySha, "hydrate dev for second dry sha")
			Expect(err).NotTo(HaveOccurred())

			By("Verifying dev now has the new proposed dry SHA")
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      ctpDev.Name,
					Namespace: ctpDev.Namespace,
				}, &ctpDev)
				g.Expect(err).To(Succeed())
				g.Expect(ctpDev.Status.Proposed.Dry.Sha).To(Equal(secondDrySha))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Waiting for dev to promote the second dry SHA")
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      ctpDev.Name,
					Namespace: ctpDev.Namespace,
				}, &ctpDev)
				g.Expect(err).To(Succeed())
				g.Expect(ctpDev.Status.Active.Dry.Sha).To(Equal(secondDrySha))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Setting dev's commit status to success for the second commit")
			_, err = runGitCmd(ctx, gitPath2, "fetch")
			Expect(err).NotTo(HaveOccurred())
			devActiveSha2, err := runGitCmd(ctx, gitPath2, "rev-parse", "origin/"+ctpDev.Spec.ActiveBranch)
			Expect(err).NotTo(HaveOccurred())
			devActiveSha2 = strings.TrimSpace(devActiveSha2)

			_, err = controllerutil.CreateOrUpdate(ctx, k8sClient, activeCommitStatusDevelopment, func() error {
				activeCommitStatusDevelopment.Spec.Sha = devActiveSha2
				activeCommitStatusDevelopment.Spec.Phase = promoterv1alpha1.CommitPhaseSuccess
				return nil
			})
			Expect(err).To(Succeed())

			By("Verifying staging can now be promoted (previous environment check passes)")
			Eventually(func(g Gomega) {
				prevEnvCS := getDAGOrderingGate(g, ctpStaging.Spec.ActiveBranch)
				g.Expect(prevEnvCS.Spec.Phase).To(Equal(promoterv1alpha1.CommitPhaseSuccess))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Verifying staging promotes the second dry SHA")
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      ctpStaging.Name,
					Namespace: ctpStaging.Namespace,
				}, &ctpStaging)
				g.Expect(err).To(Succeed())
				g.Expect(ctpStaging.Status.Active.Dry.Sha).To(Equal(secondDrySha))
			}, constants.EventuallyTimeout).Should(Succeed())
		})

		It("should unblock staging when dev receives only a git note (no new commit)", func() {
			By("Waiting for ChangeTransferPolicies to be created and reconciled")
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[0].Branch),
					Namespace: typeNamespacedName.Namespace,
				}, &ctpDev)
				g.Expect(err).To(Succeed())
				g.Expect(ctpDev.Status.Active.Dry.Sha).NotTo(BeEmpty())

				err = k8sClient.Get(ctx, types.NamespacedName{
					Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[1].Branch),
					Namespace: typeNamespacedName.Namespace,
				}, &ctpStaging)
				g.Expect(err).To(Succeed())
				g.Expect(ctpStaging.Status.Active.Dry.Sha).NotTo(BeEmpty())
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Making a change and hydrating all environments (normal flow first)")
			gitPath1, err := os.MkdirTemp("", "*")
			Expect(err).NotTo(HaveOccurred())
			defer func() { _ = os.RemoveAll(gitPath1) }()
			firstDrySha, _ := makeChangeAndHydrateRepo(gitPath1, gitRepo, "first commit", "")

			By("Setting dev's commit status to success so staging can promote")
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      ctpDev.Name,
					Namespace: ctpDev.Namespace,
				}, &ctpDev)
				g.Expect(err).To(Succeed())
				g.Expect(ctpDev.Status.Active.Dry.Sha).To(Equal(firstDrySha))
			}, constants.EventuallyTimeout).Should(Succeed())

			// Get the active hydrated SHA for dev to set the commit status
			_, err = runGitCmd(ctx, gitPath1, "fetch")
			Expect(err).NotTo(HaveOccurred())
			devActiveSha, err := runGitCmd(ctx, gitPath1, "rev-parse", "origin/"+ctpDev.Spec.ActiveBranch)
			Expect(err).NotTo(HaveOccurred())
			devActiveSha = strings.TrimSpace(devActiveSha)

			_, err = controllerutil.CreateOrUpdate(ctx, k8sClient, activeCommitStatusDevelopment, func() error {
				activeCommitStatusDevelopment.Spec.Sha = devActiveSha
				activeCommitStatusDevelopment.Spec.Phase = promoterv1alpha1.CommitPhaseSuccess
				return nil
			})
			Expect(err).To(Succeed())

			By("Waiting for staging to be promoted (first commit)")
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      ctpStaging.Name,
					Namespace: ctpStaging.Namespace,
				}, &ctpStaging)
				g.Expect(err).To(Succeed())
				g.Expect(ctpStaging.Status.Active.Dry.Sha).To(Equal(firstDrySha))
			}, constants.EventuallyTimeout).Should(Succeed())

			// Set staging's commit status to success
			stagingActiveSha, err := runGitCmd(ctx, gitPath1, "rev-parse", "origin/"+ctpStaging.Spec.ActiveBranch)
			Expect(err).NotTo(HaveOccurred())
			stagingActiveSha = strings.TrimSpace(stagingActiveSha)
			_, err = controllerutil.CreateOrUpdate(ctx, k8sClient, activeCommitStatusStaging, func() error {
				activeCommitStatusStaging.Spec.Sha = stagingActiveSha
				activeCommitStatusStaging.Spec.Phase = promoterv1alpha1.CommitPhaseSuccess
				return nil
			})
			Expect(err).To(Succeed())

			By("Now simulating out-of-order hydration: hydrate ONLY staging for a new commit")
			gitPath2, err := cloneTestRepo(ctx, gitRepo)
			Expect(err).NotTo(HaveOccurred())
			defer func() { _ = os.RemoveAll(gitPath2) }()

			secondDrySha, err := makeDryCommit(ctx, gitPath2, "second commit - git note only test")
			Expect(err).NotTo(HaveOccurred())

			By("Hydrating ONLY staging-next (simulating out-of-order hydration)")
			err = hydrateEnvironment(ctx, gitPath2, "environment/staging-next", secondDrySha, "hydrate staging for second dry sha")
			Expect(err).NotTo(HaveOccurred())

			By("Verifying staging sees the new proposed dry SHA")
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      ctpStaging.Name,
					Namespace: ctpStaging.Namespace,
				}, &ctpStaging)
				g.Expect(err).To(Succeed())
				g.Expect(ctpStaging.Status.Proposed.Dry.Sha).To(Equal(secondDrySha))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Verifying the previous environment commit status is pending (blocking staging)")
			Eventually(func(g Gomega) {
				prevEnvCS := getDAGOrderingGate(g, ctpStaging.Spec.ActiveBranch)
				g.Expect(prevEnvCS.Spec.Phase).To(Equal(promoterv1alpha1.CommitPhasePending))
				g.Expect(prevEnvCS.Spec.Description).To(Equal(fmt.Sprintf(
					`Waiting for hydrator on %q to process dry %s (currently %s)`,
					testBranchDevelopment, secondDrySha[:7], firstDrySha[:7])))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Adding ONLY a git note to dev's existing hydrated commit (no new commit)")
			// This simulates the hydrator saying "the manifests haven't changed, but I've processed this dry SHA"
			err = addNoteToEnvironment(ctx, gitPath2, testBranchDevelopmentNext, secondDrySha)
			Expect(err).NotTo(HaveOccurred())

			By("Waiting for dev CTP to pick up the git note")
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      ctpDev.Name,
					Namespace: ctpDev.Namespace,
				}, &ctpDev)
				g.Expect(err).To(Succeed())
				g.Expect(ctpDev.Status.Proposed.Note).NotTo(BeNil())
				// Dev's Note.DrySha should be the second dry SHA (from git note)
				g.Expect(ctpDev.Status.Proposed.Note.DrySha).To(Equal(secondDrySha))
				// Dev's Proposed.Dry.Sha should still be the first dry SHA (no new commit was made)
				g.Expect(ctpDev.Status.Proposed.Dry.Sha).To(Equal(firstDrySha))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Verifying staging is now unblocked (previous env check passes due to git note)")
			Eventually(func(g Gomega) {
				prevEnvCS := getDAGOrderingGate(g, ctpStaging.Spec.ActiveBranch)
				g.Expect(prevEnvCS.Spec.Phase).To(Equal(promoterv1alpha1.CommitPhaseSuccess))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Verifying staging promotes the second dry SHA")
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      ctpStaging.Name,
					Namespace: ctpStaging.Namespace,
				}, &ctpStaging)
				g.Expect(err).To(Succeed())
				g.Expect(ctpStaging.Status.Active.Dry.Sha).To(Equal(secondDrySha))
			}, constants.EventuallyTimeout).Should(Succeed())
		})

		It("should allow production to promote older commit when staging has moved ahead", func() {
			// This test verifies the scenario where:
			// 1. Dry commit A is made (commitTime: 10:00)
			// 2. All environments get hydrated for A
			// 3. Before production merges A, someone makes dry commit B (commitTime: 10:05) that only affects staging
			// 4. Staging hydrates and merges B (production's hydrated manifests are unchanged for B)
			// 5. Production should be allowed to promote A since staging has already moved on

			By("Waiting for ChangeTransferPolicies to be created and reconciled")
			var ctpProd promoterv1alpha1.ChangeTransferPolicy
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[0].Branch),
					Namespace: typeNamespacedName.Namespace,
				}, &ctpDev)
				g.Expect(err).To(Succeed())
				g.Expect(ctpDev.Status.Active.Dry.Sha).NotTo(BeEmpty())

				err = k8sClient.Get(ctx, types.NamespacedName{
					Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[1].Branch),
					Namespace: typeNamespacedName.Namespace,
				}, &ctpStaging)
				g.Expect(err).To(Succeed())
				g.Expect(ctpStaging.Status.Active.Dry.Sha).NotTo(BeEmpty())

				err = k8sClient.Get(ctx, types.NamespacedName{
					Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[2].Branch),
					Namespace: typeNamespacedName.Namespace,
				}, &ctpProd)
				g.Expect(err).To(Succeed())
				g.Expect(ctpProd.Status.Active.Dry.Sha).NotTo(BeEmpty())
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Making first commit (A) and hydrating all environments")
			gitPath1, err := os.MkdirTemp("", "*")
			Expect(err).NotTo(HaveOccurred())
			defer func() { _ = os.RemoveAll(gitPath1) }()
			firstDrySha, _ := makeChangeAndHydrateRepo(gitPath1, gitRepo, "first commit A", "")

			By("Setting dev's commit status to success")
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      ctpDev.Name,
					Namespace: ctpDev.Namespace,
				}, &ctpDev)
				g.Expect(err).To(Succeed())
				g.Expect(ctpDev.Status.Active.Dry.Sha).To(Equal(firstDrySha))
			}, constants.EventuallyTimeout).Should(Succeed())

			_, err = runGitCmd(ctx, gitPath1, "fetch")
			Expect(err).NotTo(HaveOccurred())
			devActiveSha, err := runGitCmd(ctx, gitPath1, "rev-parse", "origin/"+ctpDev.Spec.ActiveBranch)
			Expect(err).NotTo(HaveOccurred())
			devActiveSha = strings.TrimSpace(devActiveSha)

			_, err = controllerutil.CreateOrUpdate(ctx, k8sClient, activeCommitStatusDevelopment, func() error {
				activeCommitStatusDevelopment.Spec.Sha = devActiveSha
				activeCommitStatusDevelopment.Spec.Phase = promoterv1alpha1.CommitPhaseSuccess
				return nil
			})
			Expect(err).To(Succeed())

			By("Waiting for staging to promote first commit A")
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      ctpStaging.Name,
					Namespace: ctpStaging.Namespace,
				}, &ctpStaging)
				g.Expect(err).To(Succeed())
				g.Expect(ctpStaging.Status.Active.Dry.Sha).To(Equal(firstDrySha))
			}, constants.EventuallyTimeout).Should(Succeed())

			// Set staging's commit status to success
			stagingActiveSha, err := runGitCmd(ctx, gitPath1, "rev-parse", "origin/"+ctpStaging.Spec.ActiveBranch)
			Expect(err).NotTo(HaveOccurred())
			stagingActiveSha = strings.TrimSpace(stagingActiveSha)
			_, err = controllerutil.CreateOrUpdate(ctx, k8sClient, activeCommitStatusStaging, func() error {
				activeCommitStatusStaging.Spec.Sha = stagingActiveSha
				activeCommitStatusStaging.Spec.Phase = promoterv1alpha1.CommitPhaseSuccess
				return nil
			})
			Expect(err).To(Succeed())

			By("Verifying production sees the first commit A as proposed")
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      ctpProd.Name,
					Namespace: ctpProd.Namespace,
				}, &ctpProd)
				g.Expect(err).To(Succeed())
				g.Expect(ctpProd.Status.Proposed.Dry.Sha).To(Equal(firstDrySha))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Now making second commit (B) that only affects staging")
			gitPath2, err := cloneTestRepo(ctx, gitRepo)
			Expect(err).NotTo(HaveOccurred())
			defer func() { _ = os.RemoveAll(gitPath2) }()

			secondDrySha, err := makeDryCommit(ctx, gitPath2, "second commit B - only affects staging")
			Expect(err).NotTo(HaveOccurred())

			By("Hydrating ONLY staging-next for commit B (dev and prod manifests unchanged)")
			// Only staging gets a new hydrated commit, dev and prod just get git notes
			err = hydrateEnvironment(ctx, gitPath2, "environment/staging-next", secondDrySha, "hydrate staging for B")
			Expect(err).NotTo(HaveOccurred())

			By("Adding git note to dev's existing hydrated commit for commit B (no new commit)")
			// Dev's manifests haven't changed for B, so just update the git note
			err = addNoteToEnvironment(ctx, gitPath2, testBranchDevelopmentNext, secondDrySha)
			Expect(err).NotTo(HaveOccurred())

			By("Waiting for dev CTP to pick up the git note for B")
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      ctpDev.Name,
					Namespace: ctpDev.Namespace,
				}, &ctpDev)
				g.Expect(err).To(Succeed())
				g.Expect(ctpDev.Status.Proposed.Note).NotTo(BeNil())
				// Dev's Note.DrySha should be the second dry SHA (from git note)
				g.Expect(ctpDev.Status.Proposed.Note.DrySha).To(Equal(secondDrySha))
				// Dev's Proposed.Dry.Sha should still be the first dry SHA (no new commit was made)
				g.Expect(ctpDev.Status.Proposed.Dry.Sha).To(Equal(firstDrySha))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Waiting for staging to promote second commit B")
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      ctpStaging.Name,
					Namespace: ctpStaging.Namespace,
				}, &ctpStaging)
				g.Expect(err).To(Succeed())
				g.Expect(ctpStaging.Status.Active.Dry.Sha).To(Equal(secondDrySha))
			}, constants.EventuallyTimeout).Should(Succeed())

			// Set staging's commit status to success for B
			_, err = runGitCmd(ctx, gitPath2, "fetch")
			Expect(err).NotTo(HaveOccurred())
			stagingActiveSha2, err := runGitCmd(ctx, gitPath2, "rev-parse", "origin/"+ctpStaging.Spec.ActiveBranch)
			Expect(err).NotTo(HaveOccurred())
			stagingActiveSha2 = strings.TrimSpace(stagingActiveSha2)
			_, err = controllerutil.CreateOrUpdate(ctx, k8sClient, activeCommitStatusStaging, func() error {
				activeCommitStatusStaging.Spec.Sha = stagingActiveSha2
				activeCommitStatusStaging.Spec.Phase = promoterv1alpha1.CommitPhaseSuccess
				return nil
			})
			Expect(err).To(Succeed())

			By("Adding git note to production's existing hydrated commit for commit B (no new commit)")
			// This simulates the hydrator saying "production's manifests haven't changed for B"
			err = addNoteToEnvironment(ctx, gitPath2, "environment/production-next", secondDrySha)
			Expect(err).NotTo(HaveOccurred())

			By("Waiting for production CTP to pick up the git note")
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      ctpProd.Name,
					Namespace: ctpProd.Namespace,
				}, &ctpProd)
				g.Expect(err).To(Succeed())
				g.Expect(ctpProd.Status.Proposed.Note).NotTo(BeNil())
				// Production's Note.DrySha should be the second dry SHA (from git note)
				g.Expect(ctpProd.Status.Proposed.Note.DrySha).To(Equal(secondDrySha))
				// Production's Proposed.Dry.Sha should still be the first dry SHA (no new commit was made)
				g.Expect(ctpProd.Status.Proposed.Dry.Sha).To(Equal(firstDrySha))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Verifying production's previous environment check passes (staging is ahead with matching Note.DrySha)")
			Eventually(func(g Gomega) {
				prevEnvCS := getDAGOrderingGate(g, ctpProd.Spec.ActiveBranch)
				g.Expect(prevEnvCS.Spec.Phase).To(Equal(promoterv1alpha1.CommitPhaseSuccess))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Verifying production promotes the first dry SHA (A)")
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      ctpProd.Name,
					Namespace: ctpProd.Namespace,
				}, &ctpProd)
				g.Expect(err).To(Succeed())
				g.Expect(ctpProd.Status.Active.Dry.Sha).To(Equal(firstDrySha))
			}, constants.EventuallyTimeout).Should(Succeed())
		})

		It("should block production when staging is no-op but dev hasn't finished promoting", func() {
			// This test verifies the bug fix for the scenario where:
			// 1. A change is made that affects dev and prod but NOT staging (staging is no-op)
			// 2. Dev, staging, and prod all get hydrated (staging via git note only)
			// 3. Production should NOT be able to promote until dev has merged AND is healthy
			//
			// Previously, prod would incorrectly promote in parallel with dev because
			// the code only checked the immediate previous environment (staging), which
			// had a no-op hydration and thus appeared "complete".

			By("Waiting for ChangeTransferPolicies to be created and reconciled")
			var ctpProd promoterv1alpha1.ChangeTransferPolicy
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[0].Branch),
					Namespace: typeNamespacedName.Namespace,
				}, &ctpDev)
				g.Expect(err).To(Succeed())
				g.Expect(ctpDev.Status.Active.Dry.Sha).NotTo(BeEmpty())

				err = k8sClient.Get(ctx, types.NamespacedName{
					Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[1].Branch),
					Namespace: typeNamespacedName.Namespace,
				}, &ctpStaging)
				g.Expect(err).To(Succeed())
				g.Expect(ctpStaging.Status.Active.Dry.Sha).NotTo(BeEmpty())

				err = k8sClient.Get(ctx, types.NamespacedName{
					Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[2].Branch),
					Namespace: typeNamespacedName.Namespace,
				}, &ctpProd)
				g.Expect(err).To(Succeed())
				g.Expect(ctpProd.Status.Active.Dry.Sha).NotTo(BeEmpty())
			}, constants.EventuallyTimeout).Should(Succeed())

			initialDevActiveSha := ctpDev.Status.Active.Dry.Sha

			By("Making a dry commit that will affect dev and prod but NOT staging")
			gitPath, err := cloneTestRepo(ctx, gitRepo)
			Expect(err).NotTo(HaveOccurred())
			defer func() { _ = os.RemoveAll(gitPath) }()

			By("Setting staging's active commit status to success (simulates healthy initial deployment)")
			stagingActiveSha, err := runGitCmd(ctx, gitPath, "rev-parse", "origin/"+ctpStaging.Spec.ActiveBranch)
			Expect(err).NotTo(HaveOccurred())
			stagingActiveSha = strings.TrimSpace(stagingActiveSha)
			_, err = controllerutil.CreateOrUpdate(ctx, k8sClient, activeCommitStatusStaging, func() error {
				activeCommitStatusStaging.Spec.Sha = stagingActiveSha
				activeCommitStatusStaging.Spec.Phase = promoterv1alpha1.CommitPhaseSuccess
				return nil
			})
			Expect(err).To(Succeed())

			drySha, err := makeDryCommit(ctx, gitPath, "change affecting dev and prod only")
			Expect(err).NotTo(HaveOccurred())

			By("Hydrating dev-next (has real changes)")
			err = hydrateEnvironment(ctx, gitPath, testBranchDevelopmentNext, drySha, "hydrate dev")
			Expect(err).NotTo(HaveOccurred())

			By("Adding git note to staging-next (no-op - manifests unchanged)")
			err = addNoteToEnvironment(ctx, gitPath, testBranchStagingNext, drySha)
			Expect(err).NotTo(HaveOccurred())

			By("Hydrating prod-next (has real changes)")
			err = hydrateEnvironment(ctx, gitPath, testBranchProductionNext, drySha, "hydrate prod")
			Expect(err).NotTo(HaveOccurred())

			By("Waiting for all CTPs to see the new proposed dry SHA")
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      ctpDev.Name,
					Namespace: ctpDev.Namespace,
				}, &ctpDev)
				g.Expect(err).To(Succeed())
				g.Expect(ctpDev.Status.Proposed.Dry.Sha).To(Equal(drySha))

				err = k8sClient.Get(ctx, types.NamespacedName{
					Name:      ctpStaging.Name,
					Namespace: ctpStaging.Namespace,
				}, &ctpStaging)
				g.Expect(err).To(Succeed())
				// Staging should have the git note but NOT a new proposed commit
				g.Expect(ctpStaging.Status.Proposed.Note).NotTo(BeNil())
				g.Expect(ctpStaging.Status.Proposed.Note.DrySha).To(Equal(drySha))

				err = k8sClient.Get(ctx, types.NamespacedName{
					Name:      ctpProd.Name,
					Namespace: ctpProd.Namespace,
				}, &ctpProd)
				g.Expect(err).To(Succeed())
				g.Expect(ctpProd.Status.Proposed.Dry.Sha).To(Equal(drySha))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Verifying production's previous environment check is PENDING (waiting for dev)")
			// At this point, dev hasn't merged yet, so prod should be blocked
			Eventually(func(g Gomega) {
				prevEnvCS := getDAGOrderingGate(g, ctpProd.Spec.ActiveBranch)
				g.Expect(prevEnvCS.Spec.Phase).To(Equal(promoterv1alpha1.CommitPhasePending), "prod should be blocked while dev hasn't merged")
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Verifying production has NOT promoted yet (still on initial SHA)")
			Consistently(func(g Gomega) {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      ctpProd.Name,
					Namespace: ctpProd.Namespace,
				}, &ctpProd)
				g.Expect(err).To(Succeed())
				g.Expect(ctpProd.Status.Active.Dry.Sha).NotTo(Equal(drySha), "prod should NOT have promoted yet")
			}, "3s", "500ms").Should(Succeed())

			By("Waiting for dev to merge (auto-merge since it's first environment)")
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      ctpDev.Name,
					Namespace: ctpDev.Namespace,
				}, &ctpDev)
				g.Expect(err).To(Succeed())
				g.Expect(ctpDev.Status.Active.Dry.Sha).To(Equal(drySha))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Setting dev's commit status to success")
			_, err = runGitCmd(ctx, gitPath, "fetch")
			Expect(err).NotTo(HaveOccurred())
			devActiveSha, err := runGitCmd(ctx, gitPath, "rev-parse", "origin/"+ctpDev.Spec.ActiveBranch)
			Expect(err).NotTo(HaveOccurred())
			devActiveSha = strings.TrimSpace(devActiveSha)

			_, err = controllerutil.CreateOrUpdate(ctx, k8sClient, activeCommitStatusDevelopment, func() error {
				activeCommitStatusDevelopment.Spec.Sha = devActiveSha
				activeCommitStatusDevelopment.Spec.Phase = promoterv1alpha1.CommitPhaseSuccess
				return nil
			})
			Expect(err).To(Succeed())

			By("Verifying production's previous environment check is now SUCCESS")
			Eventually(func(g Gomega) {
				prevEnvCS := getDAGOrderingGate(g, ctpProd.Spec.ActiveBranch)
				g.Expect(prevEnvCS.Spec.Phase).To(Equal(promoterv1alpha1.CommitPhaseSuccess), "prod should be unblocked after dev is healthy")
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Verifying production now promotes the dry SHA")
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      ctpProd.Name,
					Namespace: ctpProd.Namespace,
				}, &ctpProd)
				g.Expect(err).To(Succeed())
				g.Expect(ctpProd.Status.Active.Dry.Sha).To(Equal(drySha))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Verifying dev promoted before prod (dev's active SHA changed first)")
			// This is a sanity check - dev should have the new SHA
			Expect(ctpDev.Status.Active.Dry.Sha).To(Equal(drySha))
			// And it should be different from the initial SHA
			Expect(ctpDev.Status.Active.Dry.Sha).NotTo(Equal(initialDevActiveSha))
		})

		// A hydrator may push a new hydrated commit whose hydrator.metadata still names the dry SHA
		// it already hydrated (re-hydration: for example the Argo CD 3.7+ source hydrator after an
		// upgrade or a remote Helm chart change), and then, for later dry commits that do not change
		// this environment's manifests, advance only the git note while hydrator.metadata keeps the
		// old dry SHA. GitOps Promoter's stance (docs/advanced-usage/custom-hydrator.md): promotions
		// are driven by the dry SHA in hydrator.metadata, so neither event opens a PR. The
		// re-hydrated manifests wait on the proposed branch until a dry commit changes this
		// environment's manifests, and that PR carries them out. These specs lock that in.
		Context("re-hydration without a new dry SHA", func() {
			const rehydratedPath = "rehydrated.yaml"
			const rehydratedContent = "rendered-by: hydrator-v2"

			refreshCTP := func(g Gomega, ctp *promoterv1alpha1.ChangeTransferPolicy) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ctp), ctp)).To(Succeed())
			}

			pullRequestKey := func(ctp *promoterv1alpha1.ChangeTransferPolicy) types.NamespacedName {
				return types.NamespacedName{
					Name:      scmTarget.prName(gitRepo, ctp.Spec.ProposedBranch, ctp.Spec.ActiveBranch),
					Namespace: ctp.Namespace,
				}
			}

			expectNoPullRequest := func(g Gomega, ctp *promoterv1alpha1.ChangeTransferPolicy) {
				err := k8sClient.Get(ctx, pullRequestKey(ctp), &promoterv1alpha1.PullRequest{})
				g.Expect(errors.IsNotFound(err)).To(BeTrue(), "expected no PullRequest for %s, got err=%v", ctp.Spec.ActiveBranch, err)
			}

			waitForCTPs := func() {
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[0].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpDev)).To(Succeed())
					g.Expect(ctpDev.Status.Active.Dry.Sha).NotTo(BeEmpty())
					g.Expect(k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, promotionStrategy.Spec.Environments[1].Branch),
						Namespace: typeNamespacedName.Namespace,
					}, &ctpStaging)).To(Succeed())
					g.Expect(ctpStaging.Status.Active.Dry.Sha).NotTo(BeEmpty())
				}, constants.EventuallyTimeout).Should(Succeed())
			}

			// markActiveHealthy reports the health check as successful on the active branch tip.
			markActiveHealthy := func(gitPath string, cs *promoterv1alpha1.CommitStatus, activeBranch string) {
				GinkgoHelper()
				_, err := runGitCmd(ctx, gitPath, "fetch", "origin")
				Expect(err).NotTo(HaveOccurred())
				activeSha, err := runGitCmd(ctx, gitPath, "rev-parse", "origin/"+activeBranch)
				Expect(err).NotTo(HaveOccurred())
				_, err = controllerutil.CreateOrUpdate(ctx, k8sClient, cs, func() error {
					cs.Spec.Sha = strings.TrimSpace(activeSha)
					cs.Spec.Phase = promoterv1alpha1.CommitPhaseSuccess
					return nil
				})
				Expect(err).To(Succeed())
			}

			expectActiveBranchHasRehydratedManifests := func(gitPath, activeBranch string) {
				GinkgoHelper()
				_, err := runGitCmd(ctx, gitPath, "fetch", "origin")
				Expect(err).NotTo(HaveOccurred())
				content, err := gitShowPathAtRef(ctx, gitPath, "origin/"+activeBranch, rehydratedPath)
				Expect(err).NotTo(HaveOccurred())
				Expect(content).To(ContainSubstring(rehydratedContent))
			}

			It("should hold re-hydrated manifests and note-only advances on the proposed branch until a manifest-changing dry commit promotes them", func() {
				waitForCTPs()
				gitPath, err := cloneTestRepo(ctx, gitRepo)
				Expect(err).NotTo(HaveOccurred())
				defer func() { _ = os.RemoveAll(gitPath) }()

				By("Promoting dry commit A to dev normally")
				drySha1, err := makeDryCommit(ctx, gitPath, "dry commit A")
				Expect(err).NotTo(HaveOccurred())
				Expect(hydrateEnvironment(ctx, gitPath, testBranchDevelopmentNext, drySha1, "hydrate dev for A")).To(Succeed())
				Eventually(func(g Gomega) {
					refreshCTP(g, &ctpDev)
					g.Expect(ctpDev.Status.Active.Dry.Sha).To(Equal(drySha1))
					g.Expect(ctpDev.Status.Proposed.Dry.Sha).To(Equal(drySha1))
					expectNoPullRequest(g, &ctpDev)
				}, constants.EventuallyTimeout).Should(Succeed())
				activeHydratedSha := ctpDev.Status.Active.Hydrated.Sha

				By("Re-hydrating dev for the same dry commit A with changed manifests")
				rehydratedSha, err := rehydrateEnvironmentWithoutDryChange(ctx, gitPath, testBranchDevelopmentNext, rehydratedPath, rehydratedContent)
				Expect(err).NotTo(HaveOccurred())
				Eventually(func(g Gomega) {
					refreshCTP(g, &ctpDev)
					g.Expect(ctpDev.Status.Proposed.Hydrated.Sha).To(Equal(rehydratedSha))
					g.Expect(ctpDev.Status.Proposed.Dry.Sha).To(Equal(drySha1))
					g.Expect(ctpDev.Status.Proposed.Note).NotTo(BeNil())
					g.Expect(ctpDev.Status.Proposed.Note.DrySha).To(Equal(drySha1))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Verifying the re-hydration opens no PR and leaves the active branch alone")
				Consistently(func(g Gomega) {
					refreshCTP(g, &ctpDev)
					g.Expect(ctpDev.Status.Active.Hydrated.Sha).To(Equal(activeHydratedSha))
					g.Expect(ctpDev.Status.Active.Dry.Sha).To(Equal(drySha1))
					expectNoPullRequest(g, &ctpDev)
				}, "3s", "500ms").Should(Succeed())

				By("Advancing only dev's git note for dry commit B, which does not change dev's manifests")
				drySha2, err := makeDryCommit(ctx, gitPath, "dry commit B")
				Expect(err).NotTo(HaveOccurred())
				Expect(addNoteToEnvironment(ctx, gitPath, testBranchDevelopmentNext, drySha2)).To(Succeed())
				// SCMs don't send webhooks for git notes.
				enqueueCTP(ctpDev.Namespace, ctpDev.Name)
				Eventually(func(g Gomega) {
					refreshCTP(g, &ctpDev)
					g.Expect(ctpDev.Status.Proposed.Note).NotTo(BeNil())
					g.Expect(ctpDev.Status.Proposed.Note.DrySha).To(Equal(drySha2))
					g.Expect(ctpDev.Status.Proposed.Dry.Sha).To(Equal(drySha1), "hydrator.metadata keeps the re-hydrated dry SHA")
					g.Expect(ctpDev.Status.Proposed.Hydrated.Sha).To(Equal(rehydratedSha))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Verifying the note-only advance opens no PR either")
				Consistently(func(g Gomega) {
					refreshCTP(g, &ctpDev)
					g.Expect(ctpDev.Status.Active.Hydrated.Sha).To(Equal(activeHydratedSha))
					g.Expect(ctpDev.Status.Active.Dry.Sha).To(Equal(drySha1))
					expectNoPullRequest(g, &ctpDev)
				}, "3s", "500ms").Should(Succeed())

				By("Pushing dry commit C that changes dev's manifests (e.g. a bumped kustomize commonLabel)")
				drySha3, err := makeDryCommit(ctx, gitPath, "dry commit C: bump commonLabel")
				Expect(err).NotTo(HaveOccurred())
				Expect(hydrateEnvironment(ctx, gitPath, testBranchDevelopmentNext, drySha3, "hydrate dev for C")).To(Succeed())
				Eventually(func(g Gomega) {
					refreshCTP(g, &ctpDev)
					g.Expect(ctpDev.Status.Active.Dry.Sha).To(Equal(drySha3))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Verifying the promotion carried the held re-hydrated manifests to dev's active branch")
				expectActiveBranchHasRehydratedManifests(gitPath, testBranchDevelopment)
			})

			It("should not block downstream environments while an upstream holds re-hydrated manifests", func() {
				waitForCTPs()
				gitPath, err := cloneTestRepo(ctx, gitRepo)
				Expect(err).NotTo(HaveOccurred())
				defer func() { _ = os.RemoveAll(gitPath) }()

				By("Promoting dry commit A to dev and staging")
				drySha1, err := makeDryCommit(ctx, gitPath, "dry commit A")
				Expect(err).NotTo(HaveOccurred())
				Expect(hydrateEnvironment(ctx, gitPath, testBranchDevelopmentNext, drySha1, "hydrate dev for A")).To(Succeed())
				Expect(hydrateEnvironment(ctx, gitPath, testBranchStagingNext, drySha1, "hydrate staging for A")).To(Succeed())
				Eventually(func(g Gomega) {
					refreshCTP(g, &ctpDev)
					g.Expect(ctpDev.Status.Active.Dry.Sha).To(Equal(drySha1))
				}, constants.EventuallyTimeout).Should(Succeed())
				markActiveHealthy(gitPath, activeCommitStatusDevelopment, testBranchDevelopment)
				Eventually(func(g Gomega) {
					refreshCTP(g, &ctpStaging)
					g.Expect(ctpStaging.Status.Active.Dry.Sha).To(Equal(drySha1))
				}, constants.EventuallyTimeout).Should(Succeed())
				refreshCTP(Default, &ctpDev)
				devActiveHydratedSha := ctpDev.Status.Active.Hydrated.Sha

				By("Re-hydrating dev for the same dry commit A with changed manifests")
				rehydratedSha, err := rehydrateEnvironmentWithoutDryChange(ctx, gitPath, testBranchDevelopmentNext, rehydratedPath, rehydratedContent)
				Expect(err).NotTo(HaveOccurred())
				Eventually(func(g Gomega) {
					refreshCTP(g, &ctpDev)
					g.Expect(ctpDev.Status.Proposed.Hydrated.Sha).To(Equal(rehydratedSha))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Pushing dry commit B that changes staging's manifests but only advances dev's git note")
				drySha2, err := makeDryCommit(ctx, gitPath, "dry commit B: staging only")
				Expect(err).NotTo(HaveOccurred())
				Expect(addNoteToEnvironment(ctx, gitPath, testBranchDevelopmentNext, drySha2)).To(Succeed())
				Expect(hydrateEnvironment(ctx, gitPath, testBranchStagingNext, drySha2, "hydrate staging for B")).To(Succeed())
				enqueueCTP(ctpDev.Namespace, ctpDev.Name)

				By("Verifying staging promotes B: dev's held re-hydration is not a pending promotion")
				Eventually(func(g Gomega) {
					refreshCTP(g, &ctpStaging)
					g.Expect(ctpStaging.Status.Active.Dry.Sha).To(Equal(drySha2))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Verifying dev still holds its re-hydrated manifests without a PR")
				Consistently(func(g Gomega) {
					refreshCTP(g, &ctpDev)
					g.Expect(ctpDev.Status.Proposed.Hydrated.Sha).To(Equal(rehydratedSha))
					g.Expect(ctpDev.Status.Proposed.Dry.Sha).To(Equal(drySha1))
					g.Expect(ctpDev.Status.Active.Dry.Sha).To(Equal(drySha1))
					g.Expect(ctpDev.Status.Active.Hydrated.Sha).To(Equal(devActiveHydratedSha))
					expectNoPullRequest(g, &ctpDev)
				}, "3s", "500ms").Should(Succeed())
			})

			It("should carry a re-hydration of an in-flight dry SHA in the already-open PR", func() {
				waitForCTPs()
				gitPath, err := cloneTestRepo(ctx, gitRepo)
				Expect(err).NotTo(HaveOccurred())
				defer func() { _ = os.RemoveAll(gitPath) }()

				By("Promoting dry commit A to dev and staging")
				drySha1, err := makeDryCommit(ctx, gitPath, "dry commit A")
				Expect(err).NotTo(HaveOccurred())
				Expect(hydrateEnvironment(ctx, gitPath, testBranchDevelopmentNext, drySha1, "hydrate dev for A")).To(Succeed())
				Expect(hydrateEnvironment(ctx, gitPath, testBranchStagingNext, drySha1, "hydrate staging for A")).To(Succeed())
				Eventually(func(g Gomega) {
					refreshCTP(g, &ctpDev)
					g.Expect(ctpDev.Status.Active.Dry.Sha).To(Equal(drySha1))
				}, constants.EventuallyTimeout).Should(Succeed())
				markActiveHealthy(gitPath, activeCommitStatusDevelopment, testBranchDevelopment)
				Eventually(func(g Gomega) {
					refreshCTP(g, &ctpStaging)
					g.Expect(ctpStaging.Status.Active.Dry.Sha).To(Equal(drySha1))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Hydrating dry commit B for dev and staging; staging's PR waits on dev's health")
				drySha2, err := makeDryCommit(ctx, gitPath, "dry commit B")
				Expect(err).NotTo(HaveOccurred())
				Expect(hydrateEnvironment(ctx, gitPath, testBranchDevelopmentNext, drySha2, "hydrate dev for B")).To(Succeed())
				Expect(hydrateEnvironment(ctx, gitPath, testBranchStagingNext, drySha2, "hydrate staging for B")).To(Succeed())
				// The PR for B has the same name as the PR that merged A, which lingers (merged, possibly
				// mid-deletion) until the PullRequest controller removes it. Only capture the PR once it
				// is open and targets B's hydrated commit, so a lingering A PR isn't mistaken for it.
				var stagingPR promoterv1alpha1.PullRequest
				Eventually(func(g Gomega) {
					refreshCTP(g, &ctpDev)
					g.Expect(ctpDev.Status.Active.Dry.Sha).To(Equal(drySha2))
					refreshCTP(g, &ctpStaging)
					g.Expect(ctpStaging.Status.Proposed.Dry.Sha).To(Equal(drySha2))
					g.Expect(k8sClient.Get(ctx, pullRequestKey(&ctpStaging), &stagingPR)).To(Succeed())
					g.Expect(stagingPR.DeletionTimestamp).To(BeNil())
					g.Expect(stagingPR.Spec.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(stagingPR.Spec.MergeSha).To(Equal(ctpStaging.Status.Proposed.Hydrated.Sha))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Re-hydrating staging for the in-flight dry commit B")
				rehydratedSha, err := rehydrateEnvironmentWithoutDryChange(ctx, gitPath, testBranchStagingNext, rehydratedPath, rehydratedContent)
				Expect(err).NotTo(HaveOccurred())
				Eventually(func(g Gomega) {
					refreshCTP(g, &ctpStaging)
					g.Expect(ctpStaging.Status.Proposed.Hydrated.Sha).To(Equal(rehydratedSha))
					g.Expect(ctpStaging.Status.Proposed.Dry.Sha).To(Equal(drySha2))
					g.Expect(ctpStaging.Status.Active.Dry.Sha).To(Equal(drySha1))
					var pr promoterv1alpha1.PullRequest
					g.Expect(k8sClient.Get(ctx, pullRequestKey(&ctpStaging), &pr)).To(Succeed())
					g.Expect(pr.UID).To(Equal(stagingPR.UID), "the open PR should be reused, not replaced")
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Marking dev healthy so staging's PR merges")
				markActiveHealthy(gitPath, activeCommitStatusDevelopment, testBranchDevelopment)
				Eventually(func(g Gomega) {
					refreshCTP(g, &ctpStaging)
					g.Expect(ctpStaging.Status.Active.Dry.Sha).To(Equal(drySha2))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Verifying the merge included the re-hydrated manifests")
				expectActiveBranchHasRehydratedManifests(gitPath, testBranchStaging)
			})
		})
	})

	// Changing DependentsSuccessfulCommitStatusKey is a breaking change for users who reference it
	// in branch protection rules, rulesets, or automation. If this test fails after your change,
	// update documentation and migration guides before merging.
	Context("DependentsSuccessfulCommitStatusKey", func() {
		It("should remain a stable public API value", func() {
			Expect(promoterv1alpha1.DependentsSuccessfulCommitStatusKey).To(Equal("dependents-successful"),
				"DependentsSuccessfulCommitStatusKey is a public API used as the SCM commit status context (e.g. GitHub check run name). "+
					"Users may reference this value in branch protection rules. Update documentation and migration guides before merging.")
		})
	})

	// Linear regression guard: upstreamsPending (legacy linear) moved into the DAG controller as
	// upstreamsPending. These tests are kept as an explicit, readable guard against
	// reintroducing the out-of-order promotion bugs we hit before. They drive the linear cases
	// through linearUpstreamsPending, which adapts the old ordered-preceding-list call shape onto
	// the DAG's chain-shaped dependsOn edges.
	Context("upstreamsPending (linear regression guard)", func() {
		// Use fixed times for tests to ensure consistent time comparisons
		olderTime := metav1.NewTime(time.Date(2024, 1, 15, 10, 0, 0, 0, time.UTC))
		newerTime := metav1.NewTime(time.Date(2024, 1, 15, 11, 0, 0, 0, time.UTC))

		// Helper to create a HydratorMetadata pointer, or nil if empty
		makeNote := func(drySha string) *promoterv1alpha1.HydratorMetadata {
			if drySha == "" {
				return nil
			}
			return &promoterv1alpha1.HydratorMetadata{DrySha: drySha}
		}

		// Helper to create environment status with specific values
		makeEnvStatusWithTime := func(activeDrySha, proposedDrySha, noteDrySha string, activeTime metav1.Time) promoterv1alpha1.EnvironmentStatus {
			return promoterv1alpha1.EnvironmentStatus{
				Active: promoterv1alpha1.CommitBranchState{
					Dry: promoterv1alpha1.CommitShaState{
						Sha:        activeDrySha,
						CommitTime: activeTime,
					},
					CommitStatuses: []promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{
						{Key: "health", Phase: string(promoterv1alpha1.CommitPhaseSuccess)},
					},
				},
				Proposed: promoterv1alpha1.CommitBranchState{
					Dry: promoterv1alpha1.CommitShaState{
						Sha:        proposedDrySha,
						CommitTime: olderTime, // Set proposed commit time to olderTime by default
					},
					Note: makeNote(noteDrySha),
				},
			}
		}

		// Helper that uses the older time by default (for backward compatibility)
		makeEnvStatus := func(activeDrySha, proposedDrySha, noteSha string) promoterv1alpha1.EnvironmentStatus {
			return makeEnvStatusWithTime(activeDrySha, proposedDrySha, noteSha, olderTime)
		}

		// Truth table for isUpstreamPending, exercised through a linear chain (per environment):
		// | Hydrated | NoOp | Pending | Merged | Healthy | Result |
		// |----------|------|---------|--------|---------|--------|
		// | N        | -    | -       | -      | -       | BLOCK (hydrator) |
		// | Y        | N    | -       | N      | -       | BLOCK (waiting for promotion) |
		// | Y        | N    | -       | Y      | N       | BLOCK (commit status) |
		// | Y        | N    | -       | Y      | Y       | ALLOW |
		// | Y        | Y    | Y       | -      | -       | BLOCK (pending changes from previous commit) |
		// | Y        | Y    | N       | -      | N       | BLOCK (commit status on no-op env) |
		// | Y        | Y    | N       | -      | Y       | RECURSE (or ALLOW if base case) |

		// Single preceding environment tests - covers the truth table
		DescribeTable("single preceding environment - truth table coverage",
			func(prevActiveDry, prevProposedDry, prevNoteDry, currActiveDry, currProposedDry, currNoteSha string, expectPending bool, expectReasonContains string) {
				prevEnvStatus := makeEnvStatus(prevActiveDry, prevProposedDry, prevNoteDry)
				currEnvStatus := makeEnvStatus(currActiveDry, currProposedDry, currNoteSha)

				isPending, reason := linearUpstreamsPending([]promoterv1alpha1.EnvironmentStatus{prevEnvStatus}, getEffectiveHydratedDrySha(currEnvStatus), currEnvStatus.Active.Dry.CommitTime)

				Expect(isPending).To(Equal(expectPending), "isPending mismatch")
				if expectReasonContains != "" {
					Expect(reason).To(ContainSubstring(expectReasonContains), "reason mismatch")
				}
			},
			// Case 1: NOT hydrated → BLOCK "hydrator"
			Entry("blocks when not hydrated",
				"OLD", "OLD", "OLD", // prev: hasn't hydrated (note=OLD, target=ABC)
				"OLD", "ABC", "ABC", // curr: target SHA is ABC
				true, `Waiting for hydrator on "linear-env-0" to process dry ABC (currently OLD)`),

			// Case 2: Hydrated, NOT no-op, NOT merged → BLOCK "waiting for promotion"
			Entry("blocks when hydrated but not merged (has real changes)",
				"OLD", "ABC", "ABC", // prev: hydrated (note=ABC) but not merged (active=OLD)
				"OLD", "ABC", "ABC", // curr
				true, `Waiting for "linear-env-0" to be promoted`),

			// Case 3: Hydrated, NOT no-op, merged, NOT healthy → BLOCK "commit status"
			// (tested separately below since DescribeTable helper sets healthy)

			// Case 4: Hydrated, NOT no-op, merged, healthy → ALLOW
			Entry("allows when merged and healthy",
				"ABC", "ABC", "ABC", // prev: merged and healthy
				"OLD", "ABC", "ABC", // curr
				false, ""),

			// Case 7: Hydrated, IS no-op, healthy → ALLOW (base case with single env)
			Entry("allows when preceding env is no-op and healthy (base case)",
				"OLD", "OLD", "ABC", // prev: no-op (note=ABC != proposed=OLD)
				"OLD", "ABC", "ABC", // curr
				false, ""),
		)

		// Case 6: Hydrated, IS no-op, no pending changes, NOT healthy → BLOCK
		// This is the exact scenario that caused premature promotions: a newer no-op dry SHA
		// arrives while a real promotion has merged but apps haven't become healthy yet.
		It("blocks when no-op env has unhealthy active commit statuses", func() {
			prevEnvStatus := promoterv1alpha1.EnvironmentStatus{
				Branch: "environments/staging",
				Active: promoterv1alpha1.CommitBranchState{
					Dry: promoterv1alpha1.CommitShaState{
						Sha:        "COMMIT1",
						CommitTime: olderTime,
					},
					CommitStatuses: []promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{
						{Key: "argocd-health", Phase: string(promoterv1alpha1.CommitPhasePending)},
					},
				},
				Proposed: promoterv1alpha1.CommitBranchState{
					Dry:  promoterv1alpha1.CommitShaState{Sha: "COMMIT1", CommitTime: olderTime},
					Note: &promoterv1alpha1.HydratorMetadata{DrySha: "COMMIT2"},
				},
			}
			currEnvStatus := makeEnvStatus("OLD", "COMMIT1", "COMMIT2")

			isPending, reason := linearUpstreamsPending([]promoterv1alpha1.EnvironmentStatus{prevEnvStatus}, getEffectiveHydratedDrySha(currEnvStatus), currEnvStatus.Active.Dry.CommitTime)

			Expect(isPending).To(BeTrue())
			Expect(reason).To(Equal(`Waiting for "environments/staging" environment's "argocd-health" commit status to be successful`))
		})

		// Case 3 needs unhealthy status - separate test since DescribeTable helper sets healthy.
		// The preceding env has no Branch, so the adapter synthesizes "linear-env-0" for it.
		It("blocks when merged but commit statuses not passing", func() {
			prevEnvStatus := promoterv1alpha1.EnvironmentStatus{
				Active: promoterv1alpha1.CommitBranchState{
					Dry: promoterv1alpha1.CommitShaState{
						Sha:        "ABC",
						CommitTime: newerTime,
					},
					CommitStatuses: []promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{
						{Key: "health", Phase: string(promoterv1alpha1.CommitPhasePending)},
					},
				},
				Proposed: promoterv1alpha1.CommitBranchState{
					Dry:  promoterv1alpha1.CommitShaState{Sha: "ABC"},
					Note: &promoterv1alpha1.HydratorMetadata{DrySha: "ABC"},
				},
			}
			currEnvStatus := makeEnvStatus("OLD", "ABC", "ABC")

			isPending, reason := linearUpstreamsPending([]promoterv1alpha1.EnvironmentStatus{prevEnvStatus}, getEffectiveHydratedDrySha(currEnvStatus), currEnvStatus.Active.Dry.CommitTime)

			Expect(isPending).To(BeTrue())
			Expect(reason).To(Equal(`Waiting for "linear-env-0" environment's "health" commit status to be successful`))
		})

		// Legacy hydrator tests (no git notes - uses Proposed.Dry.Sha as effective hydrated SHA)
		Context("legacy hydrator (no git notes)", func() {
			DescribeTable("should work correctly without git notes",
				func(prevActiveDry, prevProposedDry, currActiveDry, currProposedDry string, expectPending bool, expectReasonContains string) {
					prevEnvStatus := makeEnvStatus(prevActiveDry, prevProposedDry, "") // empty note
					currEnvStatus := makeEnvStatus(currActiveDry, currProposedDry, "") // empty note

					isPending, reason := linearUpstreamsPending([]promoterv1alpha1.EnvironmentStatus{prevEnvStatus}, getEffectiveHydratedDrySha(currEnvStatus), currEnvStatus.Active.Dry.CommitTime)

					Expect(isPending).To(Equal(expectPending))
					if expectReasonContains != "" {
						Expect(reason).To(ContainSubstring(expectReasonContains))
					}
				},
				Entry("blocks when not hydrated",
					"OLD", "OLD", "OLD", "ABC",
					true, `Waiting for hydrator on "linear-env-0" to process dry ABC (currently OLD)`),
				Entry("blocks when hydrated but not merged",
					"OLD", "ABC", "OLD", "ABC",
					true, `Waiting for "linear-env-0" to be promoted`),
				Entry("allows when merged",
					"ABC", "ABC", "OLD", "ABC",
					false, ""),
			)
		})

		// Recursive tests - verify the recursion through no-ops works correctly
		Context("recursive lookback through no-ops", func() {
			makeEnv := func(branch, activeDrySha, proposedDrySha, noteDrySha string, activeCommitTime metav1.Time, healthStatus string) promoterv1alpha1.EnvironmentStatus {
				return promoterv1alpha1.EnvironmentStatus{
					Branch: branch,
					Active: promoterv1alpha1.CommitBranchState{
						Dry: promoterv1alpha1.CommitShaState{
							Sha:        activeDrySha,
							CommitTime: activeCommitTime,
						},
						CommitStatuses: []promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{
							{Key: "health", Phase: healthStatus},
						},
					},
					Proposed: promoterv1alpha1.CommitBranchState{
						Dry: promoterv1alpha1.CommitShaState{
							Sha:        proposedDrySha,
							CommitTime: activeCommitTime,
						},
						Note: &promoterv1alpha1.HydratorMetadata{DrySha: noteDrySha},
					},
				}
			}

			// Test each truth table case after recursing through no-ops
			It("blocks on hydration after recursing through no-ops", func() {
				env1 := makeEnv("env1", "OLD", "OLD", "OLD", olderTime, string(promoterv1alpha1.CommitPhaseSuccess)) // not hydrated
				env2 := makeEnv("env2", "OLD", "OLD", "ABC", olderTime, string(promoterv1alpha1.CommitPhaseSuccess)) // no-op
				env3 := makeEnv("env3", "OLD", "ABC", "ABC", olderTime, string(promoterv1alpha1.CommitPhaseSuccess))

				isPending, reason := linearUpstreamsPending([]promoterv1alpha1.EnvironmentStatus{env1, env2}, getEffectiveHydratedDrySha(env3), env3.Active.Dry.CommitTime)

				Expect(isPending).To(BeTrue())
				Expect(reason).To(Equal(`Waiting for hydrator on "env1" to process dry ABC (currently OLD)`))
			})

			It("blocks on unmerged env after recursing through no-ops", func() {
				env1 := makeEnv("env1", "OLD", "ABC", "ABC", olderTime, string(promoterv1alpha1.CommitPhaseSuccess)) // hydrated, not merged
				env2 := makeEnv("env2", "OLD", "OLD", "ABC", olderTime, string(promoterv1alpha1.CommitPhaseSuccess)) // no-op
				env3 := makeEnv("env3", "OLD", "ABC", "ABC", olderTime, string(promoterv1alpha1.CommitPhaseSuccess))

				isPending, reason := linearUpstreamsPending([]promoterv1alpha1.EnvironmentStatus{env1, env2}, getEffectiveHydratedDrySha(env3), env3.Active.Dry.CommitTime)

				Expect(isPending).To(BeTrue())
				Expect(reason).To(Equal(`Waiting for "env1" to be promoted`))
			})

			It("blocks on unhealthy env after recursing through no-ops", func() {
				env1 := makeEnv("env1", "ABC", "ABC", "ABC", newerTime, string(promoterv1alpha1.CommitPhasePending)) // merged, unhealthy
				env2 := makeEnv("env2", "OLD", "OLD", "ABC", olderTime, string(promoterv1alpha1.CommitPhaseSuccess)) // no-op
				env3 := makeEnv("env3", "OLD", "ABC", "ABC", olderTime, string(promoterv1alpha1.CommitPhaseSuccess))

				isPending, reason := linearUpstreamsPending([]promoterv1alpha1.EnvironmentStatus{env1, env2}, getEffectiveHydratedDrySha(env3), env3.Active.Dry.CommitTime)

				Expect(isPending).To(BeTrue())
				Expect(reason).To(Equal(`Waiting for "env1" environment's "health" commit status to be successful`))
			})

			It("allows after recursing through no-ops to healthy merged env", func() {
				env1 := makeEnv("env1", "ABC", "ABC", "ABC", newerTime, string(promoterv1alpha1.CommitPhaseSuccess)) // merged, healthy
				env2 := makeEnv("env2", "OLD", "OLD", "ABC", olderTime, string(promoterv1alpha1.CommitPhaseSuccess)) // no-op
				env3 := makeEnv("env3", "OLD", "ABC", "ABC", olderTime, string(promoterv1alpha1.CommitPhaseSuccess))

				isPending, reason := linearUpstreamsPending([]promoterv1alpha1.EnvironmentStatus{env1, env2}, getEffectiveHydratedDrySha(env3), env3.Active.Dry.CommitTime)

				Expect(isPending).To(BeFalse())
				Expect(reason).To(BeEmpty())
			})

			It("allows when all preceding envs are no-ops (base case)", func() {
				env1 := makeEnv("env1", "OLD", "OLD", "ABC", olderTime, string(promoterv1alpha1.CommitPhaseSuccess)) // no-op
				env2 := makeEnv("env2", "OLD", "OLD", "ABC", olderTime, string(promoterv1alpha1.CommitPhaseSuccess)) // no-op
				env3 := makeEnv("env3", "OLD", "ABC", "ABC", olderTime, string(promoterv1alpha1.CommitPhaseSuccess))

				isPending, reason := linearUpstreamsPending([]promoterv1alpha1.EnvironmentStatus{env1, env2}, getEffectiveHydratedDrySha(env3), env3.Active.Dry.CommitTime)

				Expect(isPending).To(BeFalse())
				Expect(reason).To(BeEmpty())
			})

			// Regression test: newer no-op dry SHA causes premature promotion through all envs.
			//
			// Scenario (dev → staging → prod, all with activeCommitStatuses: [argocd-health]):
			// - COMMIT1 changes all three envs, gets promoted through dev (healthy), staging merges
			// - COMMIT2 arrives and is a no-op for all envs (note updated, no new hydrated commit)
			// - Staging just merged COMMIT1 but argocd-health is still pending (apps deploying)
			// - Production should NOT be allowed to promote because staging is not healthy
			//
			// Bug: the no-op check saw staging as (note=COMMIT2 != proposed=COMMIT1 → no-op) and
			// (active=COMMIT1 == proposed=COMMIT1 → no pending changes), so it recursed past staging.
			// Same for dev. Hit the base case and allowed promotion without checking any health.
			It("blocks when newer no-op SHA causes all preceding envs to look like no-ops but staging is unhealthy", func() {
				dev := makeEnv("environments/development",
					"COMMIT1", // active: merged COMMIT1, healthy
					"COMMIT1", // proposed: same as active
					"COMMIT2", // note: hydrator saw COMMIT2 (no-op)
					newerTime,
					string(promoterv1alpha1.CommitPhaseSuccess))

				staging := makeEnv("environments/staging",
					"COMMIT1", // active: just merged COMMIT1, NOT healthy yet
					"COMMIT1", // proposed: same as active
					"COMMIT2", // note: hydrator saw COMMIT2 (no-op)
					newerTime,
					string(promoterv1alpha1.CommitPhasePending)) // apps still deploying

				prod := makeEnv("environments/production",
					"OLD",     // active: still on previous version
					"COMMIT1", // proposed: trying to promote COMMIT1
					"COMMIT2", // note: hydrator saw COMMIT2 (no-op)
					olderTime,
					string(promoterv1alpha1.CommitPhaseSuccess))

				isPending, reason := linearUpstreamsPending(
					[]promoterv1alpha1.EnvironmentStatus{dev, staging},
					getEffectiveHydratedDrySha(prod),
					prod.Active.Dry.CommitTime)

				Expect(isPending).To(BeTrue())
				Expect(reason).To(Equal(`Waiting for "environments/staging" environment's "health" commit status to be successful`))
			})

			// Same scenario but staging IS healthy - should allow promotion
			It("allows when newer no-op SHA and all preceding envs are healthy", func() {
				dev := makeEnv("environments/development",
					"COMMIT1", "COMMIT1", "COMMIT2",
					newerTime, string(promoterv1alpha1.CommitPhaseSuccess))

				staging := makeEnv("environments/staging",
					"COMMIT1", "COMMIT1", "COMMIT2",
					newerTime, string(promoterv1alpha1.CommitPhaseSuccess)) // healthy

				prod := makeEnv("environments/production",
					"OLD", "COMMIT1", "COMMIT2",
					olderTime, string(promoterv1alpha1.CommitPhaseSuccess))

				isPending, reason := linearUpstreamsPending(
					[]promoterv1alpha1.EnvironmentStatus{dev, staging},
					getEffectiveHydratedDrySha(prod),
					prod.Active.Dry.CommitTime)

				Expect(isPending).To(BeFalse())
				Expect(reason).To(BeEmpty())
			})

			// Edge case: no-op for current commit but has pending changes from previous commit
			// Scenario:
			// - Commit 1 (COMMIT1) changes env1 (autoMerge=false, PR not merged)
			// - Commit 2 (COMMIT2) does NOT change env1 (no-op for commit 2)
			// - env2 should still wait for env1's PR from commit 1 to be merged
			//
			// This tests the fix for the bug where a no-op environment with pending changes
			// was incorrectly skipped, allowing downstream environments to promote prematurely.
			It("blocks when no-op for current commit but has pending changes from previous commit", func() {
				// env1: Commit 1 changed it, PR created but not merged (autoMerge=false)
				//       Commit 2 is a no-op (note=COMMIT2, proposed=COMMIT1, active=OLD)
				env1 := makeEnv("env1",
					"OLD",     // active: still on OLD (PR not merged)
					"COMMIT1", // proposed: has changes from commit 1
					"COMMIT2", // note: hydrator processed commit 2 (no-op)
					olderTime,
					string(promoterv1alpha1.CommitPhaseSuccess))

				// env2: Both commits changed it, trying to promote commit 2
				env2 := makeEnv("env2",
					"OLD",     // active: still on OLD
					"COMMIT2", // proposed: has changes from commit 2
					"COMMIT2", // note: hydrator processed commit 2
					olderTime,
					string(promoterv1alpha1.CommitPhaseSuccess))

				isPending, reason := linearUpstreamsPending(
					[]promoterv1alpha1.EnvironmentStatus{env1},
					getEffectiveHydratedDrySha(env2),
					env2.Active.Dry.CommitTime)

				// Should block because env1 has pending changes (active=OLD != proposed=COMMIT1)
				// even though commit 2 is a no-op for env1
				Expect(isPending).To(BeTrue())
				Expect(reason).To(Equal(`Waiting for "env1" to be promoted`))
			})

			// Same scenario but env1's PR has been merged - should allow
			It("allows when no-op for current commit and previous changes have been merged", func() {
				// env1: Commit 1 changed it and was merged, Commit 2 is a no-op
				env1 := makeEnv("env1",
					"COMMIT1", // active: merged commit 1
					"COMMIT1", // proposed: same as active (no pending changes)
					"COMMIT2", // note: hydrator processed commit 2 (no-op)
					newerTime,
					string(promoterv1alpha1.CommitPhaseSuccess))

				// env2: Both commits changed it, trying to promote commit 2
				env2 := makeEnv("env2",
					"OLD",     // active: still on OLD
					"COMMIT2", // proposed: has changes from commit 2
					"COMMIT2", // note: hydrator processed commit 2
					olderTime,
					string(promoterv1alpha1.CommitPhaseSuccess))

				isPending, reason := linearUpstreamsPending(
					[]promoterv1alpha1.EnvironmentStatus{env1},
					getEffectiveHydratedDrySha(env2),
					env2.Active.Dry.CommitTime)

				// Should allow because env1 has no pending changes (active=proposed=COMMIT1)
				Expect(isPending).To(BeFalse())
				Expect(reason).To(BeEmpty())
			})
		})

		// Tests for non-no-op predecessor blocking (doesn't recurse)
		Context("immediate predecessor with real changes", func() {
			//nolint:unparam // proposedDrySha is always "ABC" in these tests but kept for consistency with other makeEnv helpers
			makeEnv := func(branch, activeDrySha, proposedDrySha, noteDrySha string, activeCommitTime metav1.Time, healthStatus string) promoterv1alpha1.EnvironmentStatus {
				return promoterv1alpha1.EnvironmentStatus{
					Branch: branch,
					Active: promoterv1alpha1.CommitBranchState{
						Dry: promoterv1alpha1.CommitShaState{
							Sha:        activeDrySha,
							CommitTime: activeCommitTime,
						},
						CommitStatuses: []promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{
							{Key: "health", Phase: healthStatus},
						},
					},
					Proposed: promoterv1alpha1.CommitBranchState{
						Dry: promoterv1alpha1.CommitShaState{
							Sha:        proposedDrySha,
							CommitTime: activeCommitTime,
						},
						Note: &promoterv1alpha1.HydratorMetadata{DrySha: noteDrySha},
					},
				}
			}

			It("blocks when immediate predecessor hasn't merged", func() {
				env1 := makeEnv("env1", "ABC", "ABC", "ABC", newerTime, string(promoterv1alpha1.CommitPhaseSuccess)) // merged, healthy
				env2 := makeEnv("env2", "OLD", "ABC", "ABC", olderTime, string(promoterv1alpha1.CommitPhaseSuccess)) // NOT merged (has real changes)
				env3 := makeEnv("env3", "OLD", "ABC", "ABC", olderTime, string(promoterv1alpha1.CommitPhaseSuccess))

				isPending, reason := linearUpstreamsPending([]promoterv1alpha1.EnvironmentStatus{env1, env2}, getEffectiveHydratedDrySha(env3), env3.Active.Dry.CommitTime)

				Expect(isPending).To(BeTrue())
				Expect(reason).To(Equal(`Waiting for "env2" to be promoted`))
			})

			It("blocks when immediate predecessor merged but unhealthy", func() {
				env1 := makeEnv("env1", "ABC", "ABC", "ABC", newerTime, string(promoterv1alpha1.CommitPhaseSuccess))
				env2 := makeEnv("env2", "ABC", "ABC", "ABC", newerTime, string(promoterv1alpha1.CommitPhasePending)) // merged, unhealthy
				env3 := makeEnv("env3", "OLD", "ABC", "ABC", olderTime, string(promoterv1alpha1.CommitPhaseSuccess))

				isPending, reason := linearUpstreamsPending([]promoterv1alpha1.EnvironmentStatus{env1, env2}, getEffectiveHydratedDrySha(env3), env3.Active.Dry.CommitTime)

				Expect(isPending).To(BeTrue())
				Expect(reason).To(Equal(`Waiting for "env2" environment's "health" commit status to be successful`))
			})

			It("allows when immediate predecessor merged and healthy", func() {
				env1 := makeEnv("env1", "ABC", "ABC", "ABC", newerTime, string(promoterv1alpha1.CommitPhaseSuccess))
				env2 := makeEnv("env2", "ABC", "ABC", "ABC", newerTime, string(promoterv1alpha1.CommitPhaseSuccess)) // merged, healthy
				env3 := makeEnv("env3", "OLD", "ABC", "ABC", olderTime, string(promoterv1alpha1.CommitPhaseSuccess))

				isPending, reason := linearUpstreamsPending([]promoterv1alpha1.EnvironmentStatus{env1, env2}, getEffectiveHydratedDrySha(env3), env3.Active.Dry.CommitTime)

				Expect(isPending).To(BeFalse())
				Expect(reason).To(BeEmpty())
			})
		})

		// Edge case: previous env has already moved past the commit we're trying to promote.
		// This can happen when:
		// 1. Dry commit ABC is made
		// 2. All environments get hydrated for ABC
		// 3. Before production merges ABC, someone makes dry commit DEF
		// 4. Staging hydrates and merges DEF (skipping ABC)
		// 5. Production is still trying to promote ABC, but staging is now ahead
		//
		// In this case, we allow promotion because:
		// - Both environments have the same Note.DrySha (DEF), confirming they've seen the same dry commits
		// - Staging has already merged a newer commit (which includes ABC's changes), so it's safe for production to proceed
		//
		// Note on timing: In practice, there's a race between staging and production merging.
		// If staging merges DEF first but hasn't become healthy yet (Argo CD sync, health checks,
		// timers, etc.), production will temporarily block until staging's health checks pass.
		// This is the expected behavior - we wait for the newer commit to be validated before
		// allowing the older commit to proceed. The two tests below cover both outcomes of this race.
		It("allows when previous env merged newer commit with matching Note.DrySha", func() {
			// Staging: merged DEF, Note.DrySha=DEF (has processed up to DEF), healthy
			prevEnvStatus := makeEnvStatusWithTime("DEF", "DEF", "DEF", newerTime)
			// Production: trying to promote ABC, but Note.DrySha=DEF (hydrator has also processed up to DEF)
			currEnvStatus := promoterv1alpha1.EnvironmentStatus{
				Active: promoterv1alpha1.CommitBranchState{
					Dry: promoterv1alpha1.CommitShaState{Sha: "OLD", CommitTime: olderTime},
					CommitStatuses: []promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{
						{Key: "health", Phase: string(promoterv1alpha1.CommitPhaseSuccess)},
					},
				},
				Proposed: promoterv1alpha1.CommitBranchState{
					Dry:  promoterv1alpha1.CommitShaState{Sha: "ABC", CommitTime: olderTime},
					Note: &promoterv1alpha1.HydratorMetadata{DrySha: "DEF"},
				},
			}

			isPending, reason := linearUpstreamsPending([]promoterv1alpha1.EnvironmentStatus{prevEnvStatus}, getEffectiveHydratedDrySha(currEnvStatus), currEnvStatus.Active.Dry.CommitTime)

			Expect(isPending).To(BeFalse())
			Expect(reason).To(BeEmpty())
		})

		// Same scenario as above, but staging merged first and is still becoming healthy.
		// Production should block until staging's health checks pass.
		It("blocks when previous env merged newer commit but is unhealthy", func() {
			// Staging: merged DEF, Note.DrySha=DEF (has processed up to DEF), but UNHEALTHY
			// (e.g., Argo CD is still syncing, or health checks haven't passed yet)
			prevEnvStatus := promoterv1alpha1.EnvironmentStatus{
				Branch: "environment/staging",
				Active: promoterv1alpha1.CommitBranchState{
					Dry: promoterv1alpha1.CommitShaState{Sha: "DEF", CommitTime: newerTime},
					CommitStatuses: []promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{
						{Key: "health", Phase: string(promoterv1alpha1.CommitPhasePending)},
					},
				},
				Proposed: promoterv1alpha1.CommitBranchState{
					Dry:  promoterv1alpha1.CommitShaState{Sha: "DEF", CommitTime: newerTime},
					Note: &promoterv1alpha1.HydratorMetadata{DrySha: "DEF"},
				},
			}
			// Production: trying to promote ABC, but Note.DrySha=DEF (hydrator has also processed up to DEF)
			currEnvStatus := promoterv1alpha1.EnvironmentStatus{
				Active: promoterv1alpha1.CommitBranchState{
					Dry: promoterv1alpha1.CommitShaState{Sha: "OLD", CommitTime: olderTime},
					CommitStatuses: []promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{
						{Key: "health", Phase: string(promoterv1alpha1.CommitPhaseSuccess)},
					},
				},
				Proposed: promoterv1alpha1.CommitBranchState{
					Dry:  promoterv1alpha1.CommitShaState{Sha: "ABC", CommitTime: olderTime},
					Note: &promoterv1alpha1.HydratorMetadata{DrySha: "DEF"},
				},
			}

			isPending, reason := linearUpstreamsPending([]promoterv1alpha1.EnvironmentStatus{prevEnvStatus}, getEffectiveHydratedDrySha(currEnvStatus), currEnvStatus.Active.Dry.CommitTime)

			Expect(isPending).To(BeTrue())
			Expect(reason).To(Equal(`Waiting for "environment/staging" environment's "health" commit status to be successful`))
		})
	})

	// Note: Each test creates its own reconciler and state instead of using shared BeforeEach setup.
	// This ensures complete test isolation because enqueueOutOfSyncCTPs schedules background
	// timers (time.AfterFunc) that may fire during other tests. With isolated state per test,
	// background timers from one test cannot contaminate another test's assertions.
	//
	// Mutex locking pattern: After each call to enqueueOutOfSyncCTPs, tests acquire the lock,
	// read enqueuedCTPs, then immediately release the lock before calling enqueueOutOfSyncCTPs
	// again. This fine-grained locking is required because background timer goroutines need to
	// acquire the lock to append to enqueuedCTPs while the test waits (Eventually/Consistently
	// polling). Using defer to hold the lock for an entire test would cause deadlock: the test
	// would wait for timers to fire, but timers would block waiting for the lock that won't
	// release until the test completes.
	Context("Enqueue decisions and rate limiting for enqueueOutOfSyncCTPs", func() {
		promotionStrategyUID := types.UID("11111111-1111-1111-1111-111111111111")

		// The batch target is the effective proposed dry SHA (Note.DrySha if set, else
		// Proposed.Dry.Sha) of the CTP with the newest proposed hydrated commit. A CTP is
		// enqueued when its own effective proposed dry SHA disagrees with that target — one
		// immediate enqueue plus chained delayed retries on the threshold until the
		// disagreement changes or the CTP converges (a retried nudge covers a git note
		// landing shortly after the previous one).
		makeCTPWithShas := func(name, proposedDrySha string, note *promoterv1alpha1.HydratorMetadata, commitTime metav1.Time) *promoterv1alpha1.ChangeTransferPolicy { //nolint:unparam // proposedDrySha is a fixture knob; the current specs all model note-vs-file divergence on the same file SHA
			return &promoterv1alpha1.ChangeTransferPolicy{
				Name:      name,
				Namespace: "test-ns",
				Status: promoterv1alpha1.ChangeTransferPolicyStatus{
					Proposed: promoterv1alpha1.CommitBranchState{
						Dry: promoterv1alpha1.CommitShaState{
							Sha: proposedDrySha,
						},
						Hydrated: promoterv1alpha1.CommitShaState{
							CommitTime: commitTime,
						},
						Note: note,
					},
				},
			}
		}

		// The environment with the newest hydrated commit; its note agrees with its file,
		// so it establishes target "abc123" and is never itself a candidate.
		makeTargetCTP := func() *promoterv1alpha1.ChangeTransferPolicy {
			return makeCTPWithShas("newest-ctp", "abc123", &promoterv1alpha1.HydratorMetadata{DrySha: "abc123"}, metav1.Now())
		}

		// An environment whose git note lags the target: file already at abc123 but the
		// note still reports old123, so its effective dry SHA disagrees with the target.
		makeLaggingCTP := func(name string) *promoterv1alpha1.ChangeTransferPolicy {
			return makeCTPWithShas(name, "abc123", &promoterv1alpha1.HydratorMetadata{DrySha: "old123"}, metav1.NewTime(time.Now().Add(-time.Minute)))
		}

		// Helper to create reconciler with enqueue tracking
		makeReconciler := func() (*PromotionStrategyReconciler, *[]client.ObjectKey, *sync.Mutex) {
			enqueuedCTPs := &[]client.ObjectKey{}
			mutex := &sync.Mutex{}

			reconciler := &PromotionStrategyReconciler{
				// Shrink the rate-limit window from the 15s production default so
				// delayed-retry behavior can be exercised without real 15s waits;
				// the semantics under test are all threshold-relative.
				enqueueThreshold: 500 * time.Millisecond,
				EnqueueCTP: func(namespace, name string) {
					mutex.Lock()
					defer mutex.Unlock()
					*enqueuedCTPs = append(*enqueuedCTPs, client.ObjectKey{Namespace: namespace, Name: name})
				},
			}

			return reconciler, enqueuedCTPs, mutex
		}

		enqueuedNames := func(enqueuedCTPs *[]client.ObjectKey, mutex *sync.Mutex) []string {
			mutex.Lock()
			defer mutex.Unlock()

			names := make([]string, 0, len(*enqueuedCTPs))
			for _, key := range *enqueuedCTPs {
				names = append(names, key.Name)
			}
			return names
		}

		It("should not enqueue a single-environment strategy", func() {
			reconciler, enqueuedCTPs, enqueueMutex := makeReconciler()

			// A lone environment's own effective dry SHA is the target by definition, even
			// when its note disagrees with its hydrator.metadata file (a no-op hydration).
			// There is no sibling to catch up with and nothing a refetch could change.
			reconciler.enqueueOutOfSyncCTPs(ctx, promotionStrategyUID, []*promoterv1alpha1.ChangeTransferPolicy{
				makeLaggingCTP("lonely-ctp"),
			})

			Expect(enqueuedNames(enqueuedCTPs, enqueueMutex)).To(BeEmpty())
		})

		It("should stay silent when every environment's note already agrees", func() {
			reconciler, enqueuedCTPs, enqueueMutex := makeReconciler()

			// The terminal no-op hydration batch: the hydrator updated every environment's
			// git note to newnote456 without new commits, so every file still reads abc123.
			// All effective dry SHAs agree, so the batch is converged — this exact state
			// used to re-enqueue every CTP forever because the target was file-derived.
			note := func() *promoterv1alpha1.HydratorMetadata {
				return &promoterv1alpha1.HydratorMetadata{DrySha: "newnote456"}
			}
			reconciler.enqueueOutOfSyncCTPs(ctx, promotionStrategyUID, []*promoterv1alpha1.ChangeTransferPolicy{
				makeCTPWithShas("dev-ctp", "abc123", note(), metav1.NewTime(time.Now().Add(-time.Minute))),
				makeCTPWithShas("prod-ctp", "abc123", note(), metav1.Now()),
			})

			Expect(enqueuedNames(enqueuedCTPs, enqueueMutex)).To(BeEmpty())
		})

		It("should enqueue the environment whose note lags a sibling's", func() {
			reconciler, enqueuedCTPs, enqueueMutex := makeReconciler()

			// The newest environment's note moved to newnote456 (a no-op hydration); the
			// lagging environment still reports abc123. The laggard is the environment
			// with something to fetch — it must be the one selected, not the sibling that
			// already has the note.
			reconciler.enqueueOutOfSyncCTPs(ctx, promotionStrategyUID, []*promoterv1alpha1.ChangeTransferPolicy{
				makeCTPWithShas("lagging-ctp", "abc123", &promoterv1alpha1.HydratorMetadata{DrySha: "abc123"}, metav1.NewTime(time.Now().Add(-time.Minute))),
				makeCTPWithShas("newest-ctp", "abc123", &promoterv1alpha1.HydratorMetadata{DrySha: "newnote456"}, metav1.Now()),
			})

			Expect(enqueuedNames(enqueuedCTPs, enqueueMutex)).To(Equal([]string{"lagging-ctp"}))
		})

		It("should fall back to the file SHA for environments without notes", func() {
			reconciler, enqueuedCTPs, enqueueMutex := makeReconciler()

			// Mixed fleet: the newest environment's hydrator writes notes (target moves to
			// its note newnote456); the other environment's hydrator does not, so it can
			// never represent newnote456 and a refetch cannot help it. It gets one prompt
			// nudge for the disagreement; repeats defer to the running delayed-retry chain
			// rather than a live-lock of immediate re-enqueues.
			noteless := makeCTPWithShas("noteless-ctp", "abc123", nil, metav1.NewTime(time.Now().Add(-time.Minute)))
			newest := makeCTPWithShas("newest-ctp", "abc123", &promoterv1alpha1.HydratorMetadata{DrySha: "newnote456"}, metav1.Now())

			reconciler.enqueueOutOfSyncCTPs(ctx, promotionStrategyUID, []*promoterv1alpha1.ChangeTransferPolicy{noteless, newest})
			Expect(enqueuedNames(enqueuedCTPs, enqueueMutex)).To(Equal([]string{"noteless-ctp"}))

			// Repeated owner-watch loops with the identical disagreement do not enqueue
			// again immediately (they defer to the single scheduled retry).
			reconciler.enqueueOutOfSyncCTPs(ctx, promotionStrategyUID, []*promoterv1alpha1.ChangeTransferPolicy{noteless, newest})
			reconciler.enqueueOutOfSyncCTPs(ctx, promotionStrategyUID, []*promoterv1alpha1.ChangeTransferPolicy{noteless, newest})
			Expect(enqueuedNames(enqueuedCTPs, enqueueMutex)).To(Equal([]string{"noteless-ctp"}))
		})

		It("should enqueue a noteless environment after detecting a note-based hydrator", func() {
			reconciler, enqueuedCTPs, enqueueMutex := makeReconciler()

			// Both environments resolve to the same effective SHA. The note on qal proves
			// this PromotionStrategy uses a note-based hydrator, so prd's absent note means
			// it has not observed the note push and needs a reconcile.
			reconciler.enqueueOutOfSyncCTPs(ctx, promotionStrategyUID, []*promoterv1alpha1.ChangeTransferPolicy{
				makeCTPWithShas("prd-ctp", "abc123", nil, metav1.NewTime(time.Now().Add(-time.Minute))),
				makeCTPWithShas("qal-ctp", "abc123", &promoterv1alpha1.HydratorMetadata{DrySha: "abc123"}, metav1.Now()),
			})

			Expect(enqueuedNames(enqueuedCTPs, enqueueMutex)).To(Equal([]string{"prd-ctp"}))
		})

		It("should remember note-based hydration by PromotionStrategy UID", func() {
			reconciler, enqueuedCTPs, enqueueMutex := makeReconciler()
			note := func() *promoterv1alpha1.HydratorMetadata {
				return &promoterv1alpha1.HydratorMetadata{DrySha: "abc123"}
			}
			prd := makeCTPWithShas("prd-ctp", "abc123", note(), metav1.NewTime(time.Now().Add(-time.Minute)))
			qal := makeCTPWithShas("qal-ctp", "abc123", note(), metav1.Now())

			reconciler.enqueueOutOfSyncCTPs(
				ctx,
				promotionStrategyUID,
				[]*promoterv1alpha1.ChangeTransferPolicy{prd, qal},
			)
			Expect(enqueuedNames(enqueuedCTPs, enqueueMutex)).To(BeEmpty())

			// The current snapshot no longer contains prd's note, but the process-lifetime
			// marker proves this PromotionStrategy uses note-based hydration.
			prd.Status.Proposed.Note = nil
			reconciler.enqueueOutOfSyncCTPs(
				ctx,
				promotionStrategyUID,
				[]*promoterv1alpha1.ChangeTransferPolicy{prd},
			)
			Expect(enqueuedNames(enqueuedCTPs, enqueueMutex)).To(Equal([]string{"prd-ctp"}))
		})

		It("should not enqueue noteless environments before detecting note-based hydration", func() {
			reconciler, enqueuedCTPs, enqueueMutex := makeReconciler()

			reconciler.enqueueOutOfSyncCTPs(ctx, promotionStrategyUID, []*promoterv1alpha1.ChangeTransferPolicy{
				makeCTPWithShas("dev-ctp", "abc123", nil, metav1.NewTime(time.Now().Add(-time.Minute))),
				makeCTPWithShas("prd-ctp", "abc123", nil, metav1.Now()),
			})

			Expect(enqueuedNames(enqueuedCTPs, enqueueMutex)).To(BeEmpty())
		})

		It("should track note-based hydration independently per PromotionStrategy", func() {
			reconciler, enqueuedCTPs, enqueueMutex := makeReconciler()
			otherPromotionStrategyUID := types.UID("22222222-2222-2222-2222-222222222222")

			reconciler.enqueueOutOfSyncCTPs(ctx, promotionStrategyUID, []*promoterv1alpha1.ChangeTransferPolicy{
				makeCTPWithShas("marked-ctp", "abc123", &promoterv1alpha1.HydratorMetadata{DrySha: "abc123"}, metav1.Now()),
			})
			reconciler.enqueueOutOfSyncCTPs(ctx, otherPromotionStrategyUID, []*promoterv1alpha1.ChangeTransferPolicy{
				makeCTPWithShas("other-dev-ctp", "abc123", nil, metav1.NewTime(time.Now().Add(-time.Minute))),
				makeCTPWithShas("other-prd-ctp", "abc123", nil, metav1.Now()),
			})

			Expect(enqueuedNames(enqueuedCTPs, enqueueMutex)).To(BeEmpty())
		})

		It("should enqueue a lagging CTP on first call", func() {
			reconciler, enqueuedCTPs, enqueueMutex := makeReconciler()

			ctps := []*promoterv1alpha1.ChangeTransferPolicy{
				makeLaggingCTP("test-ctp"),
				makeTargetCTP(),
			}

			reconciler.enqueueOutOfSyncCTPs(ctx, promotionStrategyUID, ctps)

			enqueueMutex.Lock()
			Expect(*enqueuedCTPs).To(HaveLen(1))
			Expect((*enqueuedCTPs)[0].Name).To(Equal("test-ctp"))
			Expect((*enqueuedCTPs)[0].Namespace).To(Equal("test-ns"))
			enqueueMutex.Unlock()
		})

		It("should keep retrying an unchanged disagreement until it converges", func() {
			reconciler, enqueuedCTPs, enqueueMutex := makeReconciler()

			lagging := makeLaggingCTP("test-ctp")
			ctps := []*promoterv1alpha1.ChangeTransferPolicy{
				lagging,
				makeTargetCTP(),
			}

			// One call enqueues immediately and auto-chains threshold-spaced delayed
			// retries. Repeats within the rate-limit window do not enqueue again or
			// arm duplicate chains.
			reconciler.enqueueOutOfSyncCTPs(ctx, promotionStrategyUID, ctps)
			for range 3 {
				reconciler.enqueueOutOfSyncCTPs(ctx, promotionStrategyUID, ctps)
			}
			Expect(enqueuedNames(enqueuedCTPs, enqueueMutex)).To(HaveLen(1))

			// The chained retries cover a git note landing shortly after each nudge (note
			// pushes have no webhooks). With no retry max, the chain continues past the
			// former budget of 3 delayed retries (4 total including the immediate enqueue).
			Eventually(func() int {
				return len(enqueuedNames(enqueuedCTPs, enqueueMutex))
			}, 5*time.Second, 20*time.Millisecond).Should(BeNumerically(">=", 5),
				"chained delayed retries should continue past the former retry max")

			// Convergence stops the chain. A tick already in flight may still fire once;
			// after that, lastDisagreement is cleared and further ticks are no-ops.
			lagging.Status.Proposed.Note.DrySha = "abc123"
			reconciler.enqueueOutOfSyncCTPs(ctx, promotionStrategyUID, ctps)
			time.Sleep(reconciler.enqueueThreshold)
			stoppedAt := len(enqueuedNames(enqueuedCTPs, enqueueMutex))
			Consistently(func() int {
				return len(enqueuedNames(enqueuedCTPs, enqueueMutex))
			}, 2*time.Second, 100*time.Millisecond).Should(Equal(stoppedAt),
				"convergence must stop further retries")
		})

		It("should re-arm when the disagreement changes and auto-chain retries for the new disagreement", func() {
			reconciler, enqueuedCTPs, enqueueMutex := makeReconciler()

			lagging := makeLaggingCTP("test-ctp")
			ctps := []*promoterv1alpha1.ChangeTransferPolicy{lagging, makeTargetCTP()}

			// First call enqueues for disagreement (old123 vs abc123) and arms a retry chain.
			reconciler.enqueueOutOfSyncCTPs(ctx, promotionStrategyUID, ctps)
			Expect(enqueuedNames(enqueuedCTPs, enqueueMutex)).To(Equal([]string{"test-ctp"}))

			// The CTP's note moves (a fetched note, a different value): a NEW disagreement
			// within the rate-limit window replaces the old retry chain with a fresh one and
			// defers its first nudge to the chain (no immediate enqueue while rate limited),
			// no matter how many owner-watch loops repeat it.
			lagging.Status.Proposed.Note.DrySha = "older999"
			for range 5 {
				reconciler.enqueueOutOfSyncCTPs(ctx, promotionStrategyUID, ctps)
			}
			Expect(enqueuedNames(enqueuedCTPs, enqueueMutex)).To(Equal([]string{"test-ctp"}),
				"changed disagreement within the threshold must defer, not enqueue immediately")

			// The new chain delivers threshold-spaced nudges (at least two delayed retries
			// beyond the original immediate enqueue).
			Eventually(func() int {
				return len(enqueuedNames(enqueuedCTPs, enqueueMutex))
			}, 5*time.Second, 20*time.Millisecond).Should(BeNumerically(">=", 3),
				"new disagreement should get a fresh chained retry")

			// Convergence stops the replacement chain. A tick already in flight may still
			// fire once; after that, further ticks are no-ops.
			lagging.Status.Proposed.Note.DrySha = "abc123"
			reconciler.enqueueOutOfSyncCTPs(ctx, promotionStrategyUID, ctps)
			time.Sleep(reconciler.enqueueThreshold)
			stoppedAt := len(enqueuedNames(enqueuedCTPs, enqueueMutex))
			Consistently(func() int {
				return len(enqueuedNames(enqueuedCTPs, enqueueMutex))
			}, 2*time.Second, 100*time.Millisecond).Should(Equal(stoppedAt),
				"convergence must stop retries for the re-armed disagreement")
		})

		It("should cancel pending retries when the CTP converges with the target", func() {
			reconciler, enqueuedCTPs, enqueueMutex := makeReconciler()

			lagging := makeLaggingCTP("test-ctp")
			ctps := []*promoterv1alpha1.ChangeTransferPolicy{lagging, makeTargetCTP()}

			reconciler.enqueueOutOfSyncCTPs(ctx, promotionStrategyUID, ctps)
			Expect(enqueuedNames(enqueuedCTPs, enqueueMutex)).To(Equal([]string{"test-ctp"}))

			// The lagging environment's note catches up to the batch target.
			lagging.Status.Proposed.Note.DrySha = "abc123"
			reconciler.enqueueOutOfSyncCTPs(ctx, promotionStrategyUID, ctps)

			// Without cancellation the auto-chain would keep enqueueing on the threshold.
			Consistently(func() []string {
				return enqueuedNames(enqueuedCTPs, enqueueMutex)
			}, 3*time.Second, 100*time.Millisecond).Should(Equal([]string{"test-ctp"}),
				"convergence must cancel pending retry timers")
		})

		It("should track disagreements per CTP independently", func() {
			reconciler, enqueuedCTPs, enqueueMutex := makeReconciler()

			ctps := []*promoterv1alpha1.ChangeTransferPolicy{
				makeLaggingCTP("ctp-1"),
				makeLaggingCTP("ctp-2"),
				makeTargetCTP(),
			}

			// First call - both lagging CTPs should enqueue
			reconciler.enqueueOutOfSyncCTPs(ctx, promotionStrategyUID, ctps)
			Expect(enqueuedNames(enqueuedCTPs, enqueueMutex)).To(Equal([]string{"ctp-1", "ctp-2"}))

			// Second call immediately - both disagreements are unchanged and within the
			// rate-limit window, so neither enqueues immediately (each defers to a single
			// scheduled delayed retry instead, tracked independently per CTP).
			reconciler.enqueueOutOfSyncCTPs(ctx, promotionStrategyUID, ctps)
			Expect(enqueuedNames(enqueuedCTPs, enqueueMutex)).To(Equal([]string{"ctp-1", "ctp-2"}))
		})

		It("should rate limit one CTP while allowing a fresh CTP through", func() {
			reconciler, enqueuedCTPs, enqueueMutex := makeReconciler()

			ctp1 := makeLaggingCTP("ctp-1")
			ctp2 := makeLaggingCTP("ctp-2")

			// First call - enqueue ctp-1 only
			reconciler.enqueueOutOfSyncCTPs(ctx, promotionStrategyUID, []*promoterv1alpha1.ChangeTransferPolicy{ctp1, makeTargetCTP()})
			Expect(enqueuedNames(enqueuedCTPs, enqueueMutex)).To(Equal([]string{"ctp-1"}))

			// Immediately call again with both CTPs: ctp-1 is inside its rate-limit
			// window, so it does not enqueue immediately (it defers to a scheduled
			// delayed retry); ctp-2 has never been enqueued and goes through right away.
			time.Sleep(100 * time.Millisecond)
			reconciler.enqueueOutOfSyncCTPs(ctx, promotionStrategyUID, []*promoterv1alpha1.ChangeTransferPolicy{ctp1, ctp2, makeTargetCTP()})

			Expect(enqueuedNames(enqueuedCTPs, enqueueMutex)).To(Equal([]string{"ctp-1", "ctp-2"}))
		})
	})
})

// linearUpstreamsPending adapts the old upstreamsPending (legacy linear) call shape — an ordered list
// of preceding environments plus the current environment's target dry SHA and commit time — onto
// the DAG controller's upstreamsPending. It builds a chain-shaped DAG (current dependsOn the last
// preceding env, each preceding env dependsOn the one before it) so the linear regression tests
// exercise the same logic through the DAG code.
//
// Every environment needs a unique branch name because upstreamsPending keys everything by branch
// (both the statusByBranch map and the dependsOn edges); two empty branch names would collide in
// the map. Preceding envs that already carry a Branch keep it (so reason messages that assert a
// specific branch name still match); envs without one get a synthetic, unique name.
func linearUpstreamsPending(precedingEnvs []promoterv1alpha1.EnvironmentStatus, targetDrySha string, currentActiveCommitTime metav1.Time) (bool, string) {
	statusByBranch := make(map[string]promoterv1alpha1.EnvironmentStatus, len(precedingEnvs)+1)

	// Assign a unique branch to each preceding env, preserving any name it already has.
	branchNames := make([]string, len(precedingEnvs))
	for i := range precedingEnvs {
		env := precedingEnvs[i]
		branch := env.Branch
		if branch == "" {
			branch = fmt.Sprintf("linear-env-%d", i)
		}
		env.Branch = branch
		branchNames[i] = branch
		statusByBranch[branch] = env
	}

	// The current environment sits at the tail of the chain. It only needs enough state for
	// upstreamsPending to read its dependsOn edges; its own status is not inspected (the function
	// evaluates the current branch's upstreams, not the current branch itself).
	currentBranch := "linear-env-current"

	// Build the chain: env[0] -> env[1] -> ... -> current.
	envs := make([]promoterv1alpha1.DependentEnvironment, 0, len(precedingEnvs)+1)
	for i, branch := range branchNames {
		var dependsOn []string
		if i > 0 {
			dependsOn = []string{branchNames[i-1]}
		}
		envs = append(envs, promoterv1alpha1.DependentEnvironment{Branch: branch, DependsOn: dependsOn})
	}
	var currentDependsOn []string
	if len(branchNames) > 0 {
		currentDependsOn = []string{branchNames[len(branchNames)-1]}
	}
	envs = append(envs, promoterv1alpha1.DependentEnvironment{Branch: currentBranch, DependsOn: currentDependsOn})

	g, err := buildDAG(envs)
	if err != nil {
		return true, fmt.Sprintf("failed to build linear DAG: %v", err)
	}

	return upstreamsPending(
		buildUpstreamSnapshots(g, currentBranch, targetDrySha, currentActiveCommitTime, statusByBranch),
		g.dependsOn[currentBranch],
	)
}

var _ = Describe("Child creation instance-id label propagation", func() {
	// Controller files must call StampInstanceIDLabel at child-creation sites for multi-install
	// label propagation (not gate CommitStatus paths, which use CommitStatusStandardLabels).
	DescribeTable("controller files call StampInstanceIDLabel",
		func(file string, expectedCalls int) {
			path := filepath.Join(".", file)
			src, err := os.ReadFile(path)
			Expect(err).NotTo(HaveOccurred(), "read %s", path)

			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, path, src, 0)
			Expect(err).NotTo(HaveOccurred(), "parse %s", path)

			count := 0
			ast.Inspect(f, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				if id, ok := sel.X.(*ast.Ident); ok && id.Name == "utils" && sel.Sel.Name == "StampInstanceIDLabel" {
					count++
				}
				return true
			})
			Expect(count).To(Equal(expectedCalls),
				"%s must call utils.StampInstanceIDLabel %d times for instance-id label propagation", file, expectedCalls)
		},
		// One call stamps instance-id onto owned ChangeTransferPolicies.
		// The former DependentsSuccessfulCommitStatus call was removed when ordering gates became
		// explicit CRDs. History objects are created by the ChangeTransferPolicy controller.
		Entry("promotionstrategy_controller.go", "promotionstrategy_controller.go", 1),
		// History, pull request, and an adopted RestoreActiveCommit.
		Entry("changetransferpolicy_controller.go", "changetransferpolicy_controller.go", 3),
	)
})

var _ = Describe("PromotionStrategy changeTransferPolicyName", func() {
	const (
		namespace = "default"
		branch    = "environment/dev"
	)
	var (
		ps         *promoterv1alpha1.PromotionStrategy
		newName    string
		legacyName string
	)

	BeforeEach(func() {
		ps = &promoterv1alpha1.PromotionStrategy{Name: "app", Namespace: namespace, UID: "app-uid"}
		newName = utils.ChangeTransferPolicyNameForEnvironment(ps.Name, branch)
		legacyName = utils.LegacyChangeTransferPolicyName(ps.Name, branch)
		Expect(newName).NotTo(Equal(legacyName))
	})

	policy := func(name, activeBranch string, controller *promoterv1alpha1.PromotionStrategy) *promoterv1alpha1.ChangeTransferPolicy {
		return &promoterv1alpha1.ChangeTransferPolicy{
			Name:      name,
			Namespace: namespace,
			UID:       types.UID(name + "-uid"),
			Labels:    map[string]string{promoterv1alpha1.PromotionStrategyLabel: utils.KubeSafeLabel(controller.Name)},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: promoterv1alpha1.GroupVersion.String(),
				Kind:       "PromotionStrategy",
				Name:       controller.Name,
				UID:        controller.UID,
				Controller: new(true),
			}},
			Spec: promoterv1alpha1.ChangeTransferPolicySpec{ActiveBranch: activeBranch},
		}
	}
	pullRequestOf := func(ctp *promoterv1alpha1.ChangeTransferPolicy) *promoterv1alpha1.PullRequest {
		return &promoterv1alpha1.PullRequest{
			Name:      ctp.Name + "-pr",
			Namespace: namespace,
			Labels: map[string]string{
				promoterv1alpha1.PromotionStrategyLabel:    ctp.Labels[promoterv1alpha1.PromotionStrategyLabel],
				promoterv1alpha1.ChangeTransferPolicyLabel: utils.KubeSafeLabel(ctp.Name),
				promoterv1alpha1.EnvironmentLabel:          utils.KubeSafeLabel(ctp.Spec.ActiveBranch),
			},
		}
	}
	restoreFor := func(deleting bool) *promoterv1alpha1.RestoreActiveCommit {
		rc := &promoterv1alpha1.RestoreActiveCommit{
			Name:      "restore",
			Namespace: namespace,
			Spec: promoterv1alpha1.RestoreActiveCommitSpec{
				PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: ps.Name},
				Branch:               branch,
			},
		}
		if deleting {
			rc.Finalizers = []string{promoterv1alpha1.RestoreActiveCommitFinalizer}
			rc.DeletionTimestamp = new(metav1.Now())
		}
		return rc
	}
	resolve := func(objs ...client.Object) string {
		GinkgoHelper()
		r := &PromotionStrategyReconciler{Client: ctrlfake.NewClientBuilder().WithScheme(k8sClient.Scheme()).WithObjects(objs...).Build()}
		got, err := r.changeTransferPolicyName(context.Background(), ps, branch)
		Expect(err).NotTo(HaveOccurred())
		return got
	}

	It("uses the new name when no policy exists", func() {
		Expect(resolve()).To(Equal(newName))
	})

	It("keeps a legacy-named policy that has a PullRequest", func() {
		legacy := policy(legacyName, branch, ps)
		Expect(resolve(legacy, pullRequestOf(legacy))).To(Equal(legacyName))
	})

	It("keeps a legacy-named policy that a RestoreActiveCommit selects", func() {
		Expect(resolve(policy(legacyName, branch, ps), restoreFor(false))).To(Equal(legacyName))
	})

	It("keeps a legacy-named policy while a RestoreActiveCommit that selects it is being deleted", func() {
		Expect(resolve(policy(legacyName, branch, ps), restoreFor(true))).To(Equal(legacyName))
	})

	It("switches from an idle legacy-named policy", func() {
		Expect(resolve(policy(legacyName, branch, ps))).To(Equal(newName))
	})

	It("does not keep a legacy-named policy that is being deleted", func() {
		legacy := policy(legacyName, branch, ps)
		legacy.Finalizers = []string{"test.promoter.argoproj.io/hold"}
		legacy.DeletionTimestamp = new(metav1.Now())
		Expect(resolve(legacy, pullRequestOf(legacy))).To(Equal(newName))
	})

	It("does not keep a legacy-named policy that another strategy controls", func() {
		other := &promoterv1alpha1.PromotionStrategy{Name: "app.v2", Namespace: namespace, UID: "other-uid"}
		legacy := policy(legacyName, branch, other)
		Expect(resolve(legacy, pullRequestOf(legacy))).To(Equal(newName))
	})

	It("does not keep a legacy-named policy that this strategy uses for a colliding branch", func() {
		legacy := policy(legacyName, "environment-dev", ps)
		Expect(resolve(legacy, pullRequestOf(legacy))).To(Equal(newName))
	})

	It("uses the new name once a policy exists under it", func() {
		legacy := policy(legacyName, branch, ps)
		Expect(resolve(policy(newName, branch, ps), legacy, pullRequestOf(legacy))).To(Equal(newName))
	})
})
