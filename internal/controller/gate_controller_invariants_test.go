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
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/types/argocd"
	promoterConditions "github.com/argoproj-labs/gitops-promoter/internal/types/conditions"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// The specs in this file state the gate controller invariants from INVARIANTS.md, and each names the
// invariant it covers. They were written from a logic review of the gate controllers. The ones for
// invariants INVARIANTS.md still lists as Violated fail until that violation is fixed.

var _ = Describe("Argo CD gate invariants", func() {
	const (
		namespace  = "default"
		devCluster = "testenv-dev"
		// How long a wrong `success` is given to appear or to go away. The gate reconciles on Application
		// and spec changes within a second or two.
		settleTime = 20 * time.Second
	)

	var (
		name     string
		gateKey  string
		headSha  string
		gitRepo  *promoterv1alpha1.GitRepository
		selector map[string]string
	)

	// application returns an Application on the environment's branch that carries the gate's label and
	// is synced to the branch head.
	application := func(appName string, health argocd.HealthStatusCode) *argocd.Application {
		return &argocd.Application{
			Kind:       "Application",
			APIVersion: "argoproj.io/v1alpha1",
			Namespace:  namespace,
			Name:       appName,
			Labels:     selector,
			Spec: argocd.ApplicationSpec{
				SourceHydrator: &argocd.SourceHydrator{
					SyncSource: argocd.SyncSource{TargetBranch: testBranchStaging},
					DrySource:  argocd.DrySource{RepoURL: testGitRepoCloneURL(gitRepo)},
				},
			},
			Status: argocd.ApplicationStatus{
				Health: argocd.HealthStatus{Status: health},
				Sync:   argocd.SyncStatus{Status: argocd.SyncStatusCodeSynced, Revision: headSha},
			},
		}
	}

	createApplication := func(cl ctrlclient.Client, app *argocd.Application) {
		GinkgoHelper()
		Expect(cl.Create(ctx, app)).To(Succeed())
		DeferCleanup(func() { _ = cl.Delete(ctx, app) })
	}

	// gatePhases returns the phase of every CommitStatus the gate has for the environment's branch
	// head. An environment the gate reports nothing for is pending.
	gatePhases := func(g Gomega) []promoterv1alpha1.CommitStatusPhase {
		GinkgoHelper()
		var list promoterv1alpha1.CommitStatusList
		g.Expect(k8sClient.List(ctx, &list, &ctrlclient.ListOptions{
			Namespace: namespace,
			LabelSelector: labels.SelectorFromSet(map[string]string{
				promoterv1alpha1.CommitStatusLabel: gateKey,
				promoterv1alpha1.EnvironmentLabel:  utils.KubeSafeLabel(testBranchStaging),
			}),
		})).To(Succeed())
		phases := make([]promoterv1alpha1.CommitStatusPhase, 0, len(list.Items))
		for _, cs := range list.Items {
			if cs.Spec.Sha == headSha {
				phases = append(phases, cs.Spec.Phase)
			}
		}
		return phases
	}

	gate := func(g Gomega) *promoterv1alpha1.ArgoCDCommitStatus {
		GinkgoHelper()
		var acs promoterv1alpha1.ArgoCDCommitStatus
		g.Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &acs)).To(Succeed())
		return &acs
	}

	// reconcileGate changes the gate's spec, which is one of the things that makes it reconcile.
	reconcileGate := func(g Gomega, attempt int) {
		GinkgoHelper()
		acs := gate(g)
		acs.Spec.URL.Template = fmt.Sprintf("https://example.com/attempt/%d", attempt)
		g.Expect(k8sClient.Update(ctx, acs)).To(Succeed())
	}

	// setup creates a one-environment PromotionStrategy on a fresh repository and an Argo CD gate for it.
	setup := func(prefix string) {
		GinkgoHelper()
		var scmSecret *v1.Secret
		var scmProvider *promoterv1alpha1.ScmProvider
		var promotionStrategy *promoterv1alpha1.PromotionStrategy
		name, scmSecret, scmProvider, gitRepo, _, _, promotionStrategy = promotionStrategyResource(ctx, prefix, namespace)
		setupInitialTestGitRepoOnServer(ctx, gitRepo)
		promotionStrategy.Spec.Environments = []promoterv1alpha1.Environment{{Branch: testBranchStaging}}
		gateKey = prefix
		selector = map[string]string{"gate-invariant": name}

		Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
		Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
		Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
		Expect(k8sClient.Create(ctx, promotionStrategy)).To(Succeed())

		out, err := runGitCmd(ctx, "", "ls-remote", testGitRepoCloneURL(gitRepo), "refs/heads/"+testBranchStaging)
		Expect(err).NotTo(HaveOccurred())
		fields := strings.Fields(out)
		Expect(fields).NotTo(BeEmpty())
		headSha = fields[0]

		acs := &promoterv1alpha1.ArgoCDCommitStatus{
			Namespace: namespace,
			Name:      name,
			Spec: promoterv1alpha1.ArgoCDCommitStatusSpec{
				PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: name},
				ApplicationSelector:  &metav1.LabelSelector{MatchLabels: selector},
				Key:                  gateKey,
			},
		}
		Expect(k8sClient.Create(ctx, acs)).To(Succeed())

		DeferCleanup(func() {
			_ = k8sClient.Delete(ctx, acs)
			_ = k8sClient.Delete(ctx, promotionStrategy)
			_ = k8sClient.Delete(ctx, gitRepo)
			_ = k8sClient.Delete(ctx, scmProvider)
			_ = k8sClient.Delete(ctx, scmSecret)
		})
	}

	// INVARIANTS.md C7. Here the gate stops being able to evaluate because a second Application with its
	// label points at another repository. Deleting the last selected Application has the same effect.
	It("does not keep reporting success for an environment it can no longer evaluate", Label(knownViolationLabel), func() {
		setup("argocd-gate-unevaluable")
		app := application(name+"-app", argocd.HealthStatusHealthy)
		createApplication(k8sClient, app)

		By("reporting success while the only selected Application is healthy at the branch head")
		Eventually(func(g Gomega) {
			g.Expect(gatePhases(g)).To(Equal([]promoterv1alpha1.CommitStatusPhase{promoterv1alpha1.CommitPhaseSuccess}))
		}, constants.EventuallyTimeout).Should(Succeed())

		By("selecting a second Application that the gate cannot evaluate together with the first")
		other := application(name+"-other-repository", argocd.HealthStatusHealthy)
		other.Spec.SourceHydrator.DrySource.RepoURL = "https://example.com/another/repository.git"
		createApplication(k8sClient, other)
		Eventually(func(g Gomega) {
			ready := meta.FindStatusCondition(gate(g).Status.Conditions, string(promoterConditions.Ready))
			g.Expect(ready).NotTo(BeNil())
			g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(ready.Message).To(ContainSubstring("same repo"))
		}, constants.EventuallyTimeout).Should(Succeed())

		By("degrading the first Application on the same commit")
		Eventually(func(g Gomega) {
			var current argocd.Application
			g.Expect(k8sClient.Get(ctx, ctrlclient.ObjectKeyFromObject(app), &current)).To(Succeed())
			now := metav1.Now()
			current.Status.Health = argocd.HealthStatus{Status: argocd.HealthStatusDegraded, LastTransitionTime: &now}
			g.Expect(k8sClient.Update(ctx, &current)).To(Succeed())
		}, constants.EventuallyTimeout).Should(Succeed())

		Eventually(func(g Gomega) {
			g.Expect(gatePhases(g)).NotTo(ContainElement(promoterv1alpha1.CommitPhaseSuccess),
				"an Application of this environment is Degraded at %s", headSha)
		}, settleTime).Should(Succeed())
	})

	// INVARIANTS.md C6. A cluster leaves the gate's view when its kubeconfig Secret is deleted or
	// changed, and it is not in the view yet when the controller has just started.
	It("does not report success for an environment while one of its clusters is not connected", Label(knownViolationLabel), func() {
		setup("argocd-gate-partial-view")

		By("selecting a healthy Application on the local cluster and a degraded one on the dev cluster")
		createApplication(k8sClient, application(name+"-local", argocd.HealthStatusHealthy))
		createApplication(k8sClientDev, application(name+"-dev", argocd.HealthStatusDegraded))
		Eventually(func(g Gomega) {
			g.Expect(gate(g).Status.ApplicationsSelected).To(HaveLen(2))
			g.Expect(gatePhases(g)).To(Equal([]promoterv1alpha1.CommitStatusPhase{promoterv1alpha1.CommitPhasePending}))
		}, constants.EventuallyTimeout).Should(Succeed())

		By("disconnecting the dev cluster")
		var kubeconfig v1.Secret
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: constants.KubeconfigSecretNamespace, Name: devCluster}, &kubeconfig)).To(Succeed())
		Expect(k8sClient.Delete(ctx, &kubeconfig)).To(Succeed())
		DeferCleanup(func() {
			// The rest of the suite needs the dev cluster back. An Application created there after the
			// Secret is restored shows up in the gate's status only once the cluster is connected again.
			Expect(createKubeconfigSecret(ctx, devCluster, constants.KubeconfigSecretNamespace, cfgDev, k8sClient)).To(Succeed())
			probe := application(name+"-dev-reconnected", argocd.HealthStatusDegraded)
			Expect(k8sClientDev.Create(ctx, probe)).To(Succeed())
			attempt := 1000
			Eventually(func(g Gomega) {
				attempt++
				reconcileGate(g, attempt)
				g.Expect(gate(g).Status.ApplicationsSelected).To(ContainElement(HaveField("Name", probe.Name)))
			}, constants.EventuallyTimeout, time.Second).Should(Succeed())
			Expect(k8sClientDev.Delete(ctx, probe)).To(Succeed())
		})

		attempt := 0
		Consistently(func(g Gomega) {
			attempt++
			reconcileGate(g, attempt)
			g.Expect(gatePhases(g)).NotTo(ContainElement(promoterv1alpha1.CommitPhaseSuccess),
				"the Application on %s is Degraded at %s", devCluster, headSha)
		}, settleTime, time.Second).Should(Succeed())
	})
})

var _ = Describe("Git gate invariants", func() {
	// INVARIANTS.md C8. A subject followed by a trailer block is the usual shape of a commit that
	// carries trailers. With the trailers missing, an expression that requires one, such as the
	// documented "Approved-for-production" in Commit.Trailers, holds a commit that has it, and one
	// that forbids one, such as !("Do-not-promote" in Commit.Trailers), passes a commit that has it.
	It("gives the expression the trailers of a commit whose message is a subject and a trailer block", Label(knownViolationLabel), func() {
		const sha = "1111111111111111111111111111111111111111"
		gcs := &promoterv1alpha1.GitCommitStatus{
			Spec: promoterv1alpha1.GitCommitStatusSpec{Target: constants.CommitRefProposed},
		}
		// status.proposed.hydrated as the ChangeTransferPolicy controller records the commit
		// "feat: add a feature\n\nDo-not-promote: true": the body is the message without its subject.
		envStatus := &promoterv1alpha1.EnvironmentStatus{
			Branch: testBranchDevelopment,
			Proposed: promoterv1alpha1.CommitBranchState{
				Hydrated: promoterv1alpha1.CommitShaState{Sha: sha, Subject: "feat: add a feature", Body: "Do-not-promote: true"},
			},
		}

		data, err := (&GitCommitStatusReconciler{}).getCommitData(ctx, gcs, envStatus, sha, testBranchDevelopment)
		Expect(err).NotTo(HaveOccurred())
		Expect(data.Trailers).To(HaveKeyWithValue("Do-not-promote", []string{"true"}))
	})

	// INVARIANTS.md C7. The API documentation of status.environments[].phase says a compilation failure
	// is reported as `failure`.
	It("does not keep reporting success once its expression no longer compiles", Label(knownViolationLabel), func() {
		const (
			namespace  = "default"
			key        = "git-gate-invariant"
			settleTime = 20 * time.Second
		)
		name, scmSecret, scmProvider, gitRepo, _, _, promotionStrategy := promotionStrategyResource(ctx, key, namespace)
		promotionStrategy.Spec.ProposedCommitStatuses = []promoterv1alpha1.CommitStatusSelector{
			{Key: promoterv1alpha1.DependentsSuccessfulCommitStatusKey},
			{Key: key},
		}
		setupInitialTestGitRepoOnServer(ctx, gitRepo)

		orderingGate := &promoterv1alpha1.DependentsSuccessfulCommitStatus{
			Name:      name,
			Namespace: namespace,
			Spec: promoterv1alpha1.DependentsSuccessfulCommitStatusSpec{
				PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: name},
				Key:                  promoterv1alpha1.DependentsSuccessfulCommitStatusKey,
			},
		}
		gitGate := &promoterv1alpha1.GitCommitStatus{
			Name:      name,
			Namespace: namespace,
			Spec: promoterv1alpha1.GitCommitStatusSpec{
				PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: name},
				Key:                  key,
				Expression:           `true`,
			},
		}
		Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
		Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
		Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
		Expect(k8sClient.Create(ctx, promotionStrategy)).To(Succeed())
		Expect(k8sClient.Create(ctx, orderingGate)).To(Succeed())
		Expect(k8sClient.Create(ctx, gitGate)).To(Succeed())
		DeferCleanup(func() {
			_ = k8sClient.Delete(ctx, gitGate)
			_ = k8sClient.Delete(ctx, orderingGate)
			_ = k8sClient.Delete(ctx, promotionStrategy)
			_ = k8sClient.Delete(ctx, gitRepo)
			_ = k8sClient.Delete(ctx, scmProvider)
			_ = k8sClient.Delete(ctx, scmSecret)
		})

		commitStatusKey := types.NamespacedName{Namespace: namespace, Name: utils.CommitStatusResourceName(ctx, gitGate, testBranchDevelopment)}
		By("reporting success while the expression is true")
		Eventually(func(g Gomega) {
			var cs promoterv1alpha1.CommitStatus
			g.Expect(k8sClient.Get(ctx, commitStatusKey, &cs)).To(Succeed())
			g.Expect(cs.Spec.Phase).To(Equal(promoterv1alpha1.CommitPhaseSuccess))
		}, constants.EventuallyTimeout).Should(Succeed())

		By("changing the expression to one that does not compile")
		Eventually(func(g Gomega) {
			var current promoterv1alpha1.GitCommitStatus
			g.Expect(k8sClient.Get(ctx, ctrlclient.ObjectKeyFromObject(gitGate), &current)).To(Succeed())
			current.Spec.Expression = `Commit.Invalid..Field`
			g.Expect(k8sClient.Update(ctx, &current)).To(Succeed())
		}, constants.EventuallyTimeout).Should(Succeed())
		Eventually(func(g Gomega) {
			var current promoterv1alpha1.GitCommitStatus
			g.Expect(k8sClient.Get(ctx, ctrlclient.ObjectKeyFromObject(gitGate), &current)).To(Succeed())
			g.Expect(current.Status.ObservedGeneration).To(Equal(current.Generation))
			ready := meta.FindStatusCondition(current.Status.Conditions, string(promoterConditions.Ready))
			g.Expect(ready).NotTo(BeNil())
			g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		}, constants.EventuallyTimeout).Should(Succeed())

		Eventually(func(g Gomega) {
			var cs promoterv1alpha1.CommitStatus
			g.Expect(k8sClient.Get(ctx, commitStatusKey, &cs)).To(Succeed())
			g.Expect(cs.Spec.Phase).NotTo(Equal(promoterv1alpha1.CommitPhaseSuccess), "the gate's expression does not compile")
		}, settleTime).Should(Succeed())
	})
})

var _ = Describe("Scheduled gate invariants", func() {
	// INVARIANTS.md C9. In New York the clocks go from 01:59 EST to 03:00 EDT on 2026-03-08, so 02:00
	// does not exist that Sunday.
	It("holds an exclusion that starts in the hour a daylight-saving change skips", Label(knownViolationLabel), func() {
		exclude := []promoterv1alpha1.CronWindow{{
			Description: "Sunday maintenance",
			Cron:        "0 2 * * 0",
			Duration:    metav1.Duration{Duration: 4 * time.Hour},
			Timezone:    "America/New_York",
		}}

		By("holding the exclusion at 03:30 local time on an ordinary Sunday")
		result, err := evaluateWindows(time.Date(2026, 3, 15, 7, 30, 0, 0, time.UTC), nil, exclude, "UTC")
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Phase).To(Equal(promoterv1alpha1.CommitPhasePending))

		By("holding it at 03:30 local time on the Sunday the clocks go forward")
		result, err = evaluateWindows(time.Date(2026, 3, 8, 7, 30, 0, 0, time.UTC), nil, exclude, "UTC")
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Phase).To(Equal(promoterv1alpha1.CommitPhasePending))
	})
})

var _ = Describe("Timed gate invariants", Label(fakeSCMOnlyLabel), func() {
	// INVARIANTS.md C10. A fast-forward merge makes the hydrator's own commit the active tip, and that
	// commit can be much older than the merge. Here a commit made two hours ago is pushed to the active
	// branch, which leaves the branch in the same state.
	It("does not count the time before a commit became active", Label(knownViolationLabel), func() {
		const namespace = "default"
		name, scmSecret, scmProvider, gitRepo, _, _, promotionStrategy := promotionStrategyResource(ctx, "timed-gate-invariant", namespace)
		promotionStrategy.Spec.ActiveCommitStatuses = []promoterv1alpha1.CommitStatusSelector{{Key: "timer"}}
		setupInitialTestGitRepoOnServer(ctx, gitRepo)

		orderingGate := &promoterv1alpha1.DependentsSuccessfulCommitStatus{
			Name:      name,
			Namespace: namespace,
			Spec: promoterv1alpha1.DependentsSuccessfulCommitStatusSpec{
				PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: name},
				Key:                  promoterv1alpha1.DependentsSuccessfulCommitStatusKey,
			},
		}
		timer := &promoterv1alpha1.TimedCommitStatus{
			Name:      name,
			Namespace: namespace,
			Spec: promoterv1alpha1.TimedCommitStatusSpec{
				PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: name},
				Environments: []promoterv1alpha1.TimedCommitStatusEnvironments{
					{Branch: testBranchDevelopment, Duration: metav1.Duration{Duration: time.Hour}},
				},
			},
		}
		Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
		Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
		Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
		Expect(k8sClient.Create(ctx, promotionStrategy)).To(Succeed())
		Expect(k8sClient.Create(ctx, orderingGate)).To(Succeed())
		Expect(k8sClient.Create(ctx, timer)).To(Succeed())
		DeferCleanup(func() {
			_ = k8sClient.Delete(ctx, timer)
			_ = k8sClient.Delete(ctx, orderingGate)
			_ = k8sClient.Delete(ctx, promotionStrategy)
			_ = k8sClient.Delete(ctx, gitRepo)
			_ = k8sClient.Delete(ctx, scmProvider)
			_ = k8sClient.Delete(ctx, scmSecret)
		})

		// timerStatus returns the timed gate's status for the development environment.
		timerStatus := func(g Gomega) promoterv1alpha1.TimedCommitStatusEnvironmentsStatus {
			GinkgoHelper()
			var tcs promoterv1alpha1.TimedCommitStatus
			g.Expect(k8sClient.Get(ctx, ctrlclient.ObjectKeyFromObject(timer), &tcs)).To(Succeed())
			g.Expect(tcs.Status.Environments).To(HaveLen(1))
			return tcs.Status.Environments[0]
		}

		clone, err := cloneTestRepo(ctx, gitRepo)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(clone) })
		_, err = runGitCmd(ctx, clone, "checkout", "-B", testBranchDevelopment, "origin/"+testBranchDevelopment)
		Expect(err).NotTo(HaveOccurred())
		previousActive, err := runGitCmd(ctx, clone, "rev-parse", "HEAD")
		Expect(err).NotTo(HaveOccurred())
		previousActive = strings.TrimSpace(previousActive)

		By("waiting for the timer to start on the first active commit")
		Eventually(func(g Gomega) {
			status := timerStatus(g)
			g.Expect(status.Sha).To(Equal(previousActive))
			g.Expect(status.Phase).To(Equal(string(promoterv1alpha1.CommitPhasePending)))
		}, constants.EventuallyTimeout).Should(Succeed())

		By("making a commit that is two hours old the active tip")
		Expect(os.WriteFile(filepath.Join(clone, "manifests-fake.yaml"), []byte(`{"replicas": 3}`), 0o644)).To(Succeed())
		_, err = runGitCmd(ctx, clone, "add", "manifests-fake.yaml")
		Expect(err).NotTo(HaveOccurred())
		twoHoursAgo := time.Now().Add(-2 * time.Hour).Format(time.RFC3339)
		commit := exec.CommandContext(ctx, "git", "commit", "-m", "hydrated two hours ago")
		commit.Dir = clone
		commit.Env = append(os.Environ(), "GIT_AUTHOR_DATE="+twoHoursAgo, "GIT_COMMITTER_DATE="+twoHoursAgo)
		out, err := commit.CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), string(out))
		_, err = runGitCmd(ctx, clone, "push", "origin", testBranchDevelopment)
		Expect(err).NotTo(HaveOccurred())
		newActive, err := runGitCmd(ctx, clone, "rev-parse", "HEAD")
		Expect(err).NotTo(HaveOccurred())
		newActive = strings.TrimSpace(newActive)
		sendWebhookForPush(ctx, previousActive, testBranchDevelopment)

		var status promoterv1alpha1.TimedCommitStatusEnvironmentsStatus
		Eventually(func(g Gomega) {
			status = timerStatus(g)
			g.Expect(status.Sha).To(Equal(newActive))
		}, constants.EventuallyTimeout).Should(Succeed())
		Expect(status.Phase).To(Equal(string(promoterv1alpha1.CommitPhasePending)),
			"%s has been active for seconds, and the gate asks for one hour", newActive)
	})
})
