package controller

import (
	"context"
	_ "embed"
	"encoding/json"
	"os"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/resourcetemplate"
	promoterConditions "github.com/argoproj-labs/gitops-promoter/internal/types/conditions"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

//go:embed testdata/KubernetesResourceCommitStatus.yaml
var kubernetesResourceCommitStatusTestdataYAML string

// The gate's documentation includes these files, so the specs below verify its examples as published.
var (
	//go:embed testdata/KubernetesResourceCommitStatus-ArgoWorkflow.yaml
	krcsArgoWorkflowExampleYAML string
	//go:embed testdata/KubernetesResourceCommitStatus-TektonPipelineRun.yaml
	krcsTektonExampleYAML string
	//go:embed testdata/KubernetesResourceCommitStatus-ArgoRolloutsAnalysisRun.yaml
	krcsAnalysisRunExampleYAML string
	// jobPhaseExpression keys off status.succeeded / status.failed (the documented pod-count variant), which the
	// JobManagedBy status validation (enforced by the envtest API server) lets tests set without a fully
	// consistent condition set.
	//go:embed testdata/KubernetesResourceCommitStatus-JobPodCountsPhase.cel
	jobPhaseExpression string
)

// Each gate uses its own commit-status key: two CommitStatuses with the same key on one SHA make the
// ChangeTransferPolicy controller fail with "too many matching SHAs", and envtest has no garbage collector
// to remove the CommitStatuses of deleted gates.
const (
	k8sResourceGateKey          = "smoke-test"
	k8sResourceHistoryGateKey   = "smoke-history"
	k8sResourceConfigMapGateKey = "smoke-config"
	k8sResourceFailureGateKey   = "smoke-failure"
	k8sResourceFinalizerGateKey = "smoke-finalizer"
	k8sResourcePruneGateKey     = "smoke-prune"
	k8sResourceRetryGateKey     = "smoke-retry"
	k8sResourceJobExampleKey    = "example-job"
	k8sResourceWorkflowGateKey  = "example-workflow"
	k8sResourceTektonGateKey    = "example-tekton"
	k8sResourceAnalysisGateKey  = "example-analysisrun"
)

// templateJSON encodes an inline spec.template.
func templateJSON(object map[string]any) apiextensionsv1.JSON {
	GinkgoHelper()
	raw, err := json.Marshal(object)
	Expect(err).NotTo(HaveOccurred())
	return apiextensionsv1.JSON{Raw: raw}
}

// jobTemplate is a batch/v1 Job template exercising embedded expressions (args) and a standalone typed
// expression (parallelism is an integer in the Job schema, so a string would be rejected by the API server).
func jobTemplate() apiextensionsv1.JSON {
	return templateJSON(map[string]any{
		"apiVersion": "batch/v1",
		"kind":       "Job",
		"metadata":   map[string]any{"labels": map[string]any{"short-sha": "${ ShortSha }"}},
		"spec": map[string]any{
			"backoffLimit": 0,
			"parallelism":  "${ 1 + 1 }",
			"template": map[string]any{
				"spec": map[string]any{
					"restartPolicy": "Never",
					"containers": []any{map[string]any{
						"name":  "test",
						"image": "busybox",
						"args":  []any{"--sha", "${ Sha }", "--env", "${ Branch }", "--short", "${ ShortSha }"},
					}},
				},
			},
		},
	})
}

// jobTemplateWithBackoffLimit is jobTemplate with a different backoffLimit; -1 passes the schema (no minimum) and
// fails Job validation, which only a server-side dry-run can see.
func jobTemplateWithBackoffLimit(limit int) apiextensionsv1.JSON {
	raw := jobTemplate()
	var object map[string]any
	Expect(json.Unmarshal(raw.Raw, &object)).To(Succeed())
	spec, ok := object["spec"].(map[string]any)
	Expect(ok).To(BeTrue())
	spec["backoffLimit"] = limit
	return templateJSON(object)
}

func configMapTemplate(extra string) apiextensionsv1.JSON {
	return templateJSON(map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"data": map[string]any{
			"sha":    "${ Sha }",
			"branch": "${ Branch }",
			"extra":  extra,
		},
	})
}

func getK8sResourceGate(ctx context.Context, g Gomega, name string) *promoterv1alpha1.KubernetesResourceCommitStatus {
	var krcs promoterv1alpha1.KubernetesResourceCommitStatus
	g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: "default"}, &krcs)).To(Succeed())
	return &krcs
}

// devEnvironmentStatus returns the status entry for the development branch, failing the assertion when absent.
func devEnvironmentStatus(g Gomega, krcs *promoterv1alpha1.KubernetesResourceCommitStatus) promoterv1alpha1.KubernetesResourceCommitStatusEnvironmentStatus {
	for _, e := range krcs.Status.Environments {
		if e.Branch == testBranchDevelopment {
			return e
		}
	}
	g.Expect(krcs.Status.Environments).To(ContainElement(HaveField("Branch", testBranchDevelopment)), "expected a status entry for %s", testBranchDevelopment)
	return promoterv1alpha1.KubernetesResourceCommitStatusEnvironmentStatus{}
}

var _ = Describe("KubernetesResourceCommitStatus Controller", Ordered, func() {
	var (
		ctx               context.Context
		name              string
		scmSecret         *corev1.Secret
		scmProvider       *promoterv1alpha1.ScmProvider
		gitRepo           *promoterv1alpha1.GitRepository
		promotionStrategy *promoterv1alpha1.PromotionStrategy
	)

	BeforeAll(func() {
		ctx = context.Background()

		By("Setting up test git repository and resources")
		name, scmSecret, scmProvider, gitRepo, _, _, promotionStrategy = promotionStrategyResource(ctx, "k8s-resource-commit-status-test", "default")
		promotionStrategy.Spec.ProposedCommitStatuses = []promoterv1alpha1.CommitStatusSelector{
			{Key: k8sResourceGateKey},
			{Key: k8sResourceHistoryGateKey},
			{Key: k8sResourceConfigMapGateKey},
			{Key: k8sResourceFailureGateKey},
			{Key: k8sResourceFinalizerGateKey},
			{Key: k8sResourcePruneGateKey},
			{Key: k8sResourceRetryGateKey},
			{Key: k8sResourceJobExampleKey},
			{Key: k8sResourceWorkflowGateKey},
			{Key: k8sResourceTektonGateKey},
		}
		// The AnalysisRun example reports on the active commit, so its key gates downstream environments.
		promotionStrategy.Spec.ActiveCommitStatuses = append(promotionStrategy.Spec.ActiveCommitStatuses,
			promoterv1alpha1.CommitStatusSelector{Key: k8sResourceAnalysisGateKey})

		setupInitialTestGitRepoOnServer(ctx, gitRepo)

		Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
		Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
		Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
		declareDependentsSuccessfulGate(promotionStrategy)
		Expect(k8sClient.Create(ctx, promotionStrategy)).To(Succeed())
		createDependentsSuccessfulCommitStatus(ctx, promotionStrategy)
	})

	AfterAll(func() {
		By("Cleaning up test resources")
		_ = k8sClient.Delete(ctx, promotionStrategy)
		_ = k8sClient.Delete(ctx, gitRepo)
		_ = k8sClient.Delete(ctx, scmProvider)
		_ = k8sClient.Delete(ctx, scmSecret)
	})

	It("strictly unmarshals the testdata example", func() {
		var krcs promoterv1alpha1.KubernetesResourceCommitStatus
		Expect(unmarshalYamlStrict(kubernetesResourceCommitStatusTestdataYAML, &krcs)).To(Succeed())
		_, gvk, err := resourcetemplate.ParseTemplate(krcs.Spec.Template)
		Expect(err).NotTo(HaveOccurred())
		Expect(gvk.Kind).To(Equal("Job"))
	})

	Describe("PerSha Job gate", Ordered, func() {
		var (
			gateName    string
			gate        *promoterv1alpha1.KubernetesResourceCommitStatus
			firstJob    string
			firstSha    string
			gitPath     string
			historyGate string
		)

		BeforeAll(func() {
			gateName = name + "-job"
			gate = &promoterv1alpha1.KubernetesResourceCommitStatus{
				Name: gateName, Namespace: "default",
				Spec: promoterv1alpha1.KubernetesResourceCommitStatusSpec{
					PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: name},
					Key:                  k8sResourceGateKey,
					ReportOn:             constants.CommitRefProposed,
					Template:             jobTemplate(),
					Phase:                promoterv1alpha1.KubernetesResourcePhaseSpec{Expression: jobPhaseExpression},
					Description:          "Smoke test ${ ResourceName } is ${ Phase }",
				},
			}
			Expect(k8sClient.Create(ctx, gate)).To(Succeed())

			var err error
			gitPath, err = os.MkdirTemp("", "*")
			Expect(err).NotTo(HaveOccurred())
		})

		AfterAll(func() {
			_ = k8sClient.Delete(ctx, gate)
			if historyGate != "" {
				hg := &promoterv1alpha1.KubernetesResourceCommitStatus{}
				hg.Name, hg.Namespace = historyGate, "default"
				_ = k8sClient.Delete(ctx, hg)
			}
			_ = os.RemoveAll(gitPath)
		})

		It("creates a Job per environment from the rendered template and reports pending", func() {
			Eventually(func(g Gomega) {
				krcs := getK8sResourceGate(ctx, g, gateName)
				g.Expect(krcs.Status.Environments).To(HaveLen(3))
				dev := devEnvironmentStatus(g, krcs)
				g.Expect(dev.Phase).To(Equal(promoterv1alpha1.CommitPhasePending))
				g.Expect(dev.ReportedSha).NotTo(BeEmpty())
				g.Expect(dev.Resource).NotTo(BeNil())
				g.Expect(dev.Resource.APIVersion).To(Equal("batch/v1"))
				g.Expect(dev.Resource.Kind).To(Equal("Job"))
				g.Expect(dev.Resource.Name).To(Equal(resourcetemplate.PerShaResourceName(gateName, testBranchDevelopment, dev.ReportedSha)))
				g.Expect(dev.LastEvaluationTime).NotTo(BeNil())
				g.Expect(dev.Description).To(Equal("Smoke test " + dev.Resource.Name + " is pending"))
				g.Expect(dev.TemplateValidation).NotTo(BeNil(), "the template is dry-run once per generation")
				g.Expect(dev.TemplateValidation.Valid).To(BeTrue())
				g.Expect(dev.TemplateValidation.ObservedGeneration).To(Equal(krcs.Generation))
				firstJob, firstSha = dev.Resource.Name, dev.ReportedSha

				var job batchv1.Job
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: firstJob, Namespace: "default"}, &job)).To(Succeed())
				g.Expect(job.Spec.Template.Spec.Containers[0].Args).To(Equal([]string{"--sha", firstSha, "--env", testBranchDevelopment, "--short", resourcetemplate.ShortSha(firstSha)}))
				g.Expect(job.Spec.Parallelism).To(HaveValue(Equal(int32(2))), "a standalone expression keeps its integer type")
				g.Expect(job.Labels).To(HaveKeyWithValue("short-sha", resourcetemplate.ShortSha(firstSha)))
				g.Expect(job.Labels).To(HaveKeyWithValue(promoterv1alpha1.ShaLabel, firstSha))
				g.Expect(job.Labels).To(HaveKeyWithValue(promoterv1alpha1.EnvironmentLabel, utils.KubeSafeLabel(testBranchDevelopment)))
				g.Expect(job.Labels).To(HaveKeyWithValue(promoterv1alpha1.CommitStatusLabel, k8sResourceGateKey))
				g.Expect(job.Labels).To(HaveKeyWithValue("promoter.argoproj.io/kubernetes-resource-commit-status", utils.KubeSafeLabel(gateName)))
				g.Expect(metav1.IsControlledBy(&job, krcs)).To(BeTrue())
				g.Expect(job.Finalizers).To(ConsistOf(promoterv1alpha1.KubernetesResourceCommitStatusResourceFinalizer))

				var cs promoterv1alpha1.CommitStatus
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: utils.CommitStatusResourceName(ctx, krcs, testBranchDevelopment), Namespace: "default"}, &cs)).To(Succeed())
				g.Expect(cs.Spec.Phase).To(Equal(promoterv1alpha1.CommitPhasePending))
				g.Expect(cs.Spec.Sha).To(Equal(firstSha))
				g.Expect(cs.Spec.Name).To(Equal(k8sResourceGateKey + "/" + testBranchDevelopment))
				g.Expect(cs.Spec.Description).To(Equal("Smoke test " + firstJob + " is pending"))

				ready := meta.FindStatusCondition(krcs.Status.Conditions, string(promoterConditions.Ready))
				g.Expect(ready).NotTo(BeNil())
				g.Expect(ready.Status).To(Equal(metav1.ConditionTrue))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Verifying a KubernetesResourceCreated event was emitted")
			Eventually(func(g Gomega) {
				var eventList corev1.EventList
				g.Expect(k8sClient.List(ctx, &eventList, ctrlclient.InNamespace("default"))).To(Succeed())
				expectEventEmitted(g, hasEventWithReasonAndMessage(eventList, gateName, constants.KubernetesResourceCreatedReason, firstJob))
			}, constants.EventuallyTimeout).Should(Succeed())
		})

		It("reports success once the Job succeeds", func() {
			var job batchv1.Job
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: firstJob, Namespace: "default"}, &job)).To(Succeed())
			job.Status.Succeeded = 1
			Expect(k8sClient.Status().Update(ctx, &job)).To(Succeed())

			Eventually(func(g Gomega) {
				krcs := getK8sResourceGate(ctx, g, gateName)
				dev := devEnvironmentStatus(g, krcs)
				g.Expect(dev.Phase).To(Equal(promoterv1alpha1.CommitPhaseSuccess))
				g.Expect(dev.Description).To(Equal("Smoke test " + firstJob + " is success"))

				var cs promoterv1alpha1.CommitStatus
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: utils.CommitStatusResourceName(ctx, krcs, testBranchDevelopment), Namespace: "default"}, &cs)).To(Succeed())
				g.Expect(cs.Spec.Phase).To(Equal(promoterv1alpha1.CommitPhaseSuccess))
			}, constants.EventuallyTimeout).Should(Succeed())

			Eventually(func(g Gomega) {
				var eventList corev1.EventList
				g.Expect(k8sClient.List(ctx, &eventList, ctrlclient.InNamespace("default"))).To(Succeed())
				expectEventEmitted(g, hasEventWithReasonAndMessage(eventList, gateName, constants.CommitStatusPhaseChangedReason, "to success"))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Releasing the resource finalizer once the terminal phase is recorded")
			Eventually(func(g Gomega) {
				var job batchv1.Job
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: firstJob, Namespace: "default"}, &job)).To(Succeed())
				g.Expect(job.Finalizers).To(BeEmpty())
			}, constants.EventuallyTimeout).Should(Succeed())
		})

		It("keeps the terminal phase and does not recreate a Job that was deleted", func() {
			var job batchv1.Job
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: firstJob, Namespace: "default"}, &job)).To(Succeed())
			Expect(k8sClient.Delete(ctx, &job, ctrlclient.PropagationPolicy(metav1.DeletePropagationBackground))).To(Succeed())
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, types.NamespacedName{Name: firstJob, Namespace: "default"}, &batchv1.Job{})
				g.Expect(k8serrors.IsNotFound(err)).To(BeTrue())
			}, constants.EventuallyTimeout).Should(Succeed())

			// Force a reconcile by touching the gate spec, then make sure the Job stays gone and the phase sticks.
			Eventually(func(g Gomega) {
				krcs := getK8sResourceGate(ctx, g, gateName)
				if krcs.Annotations == nil {
					krcs.Annotations = map[string]string{}
				}
				krcs.Spec.Url = "https://example.com/${ Branch }"
				g.Expect(k8sClient.Update(ctx, krcs)).To(Succeed())
			}, constants.EventuallyTimeout).Should(Succeed())

			Consistently(func(g Gomega) {
				krcs := getK8sResourceGate(ctx, g, gateName)
				dev := devEnvironmentStatus(g, krcs)
				g.Expect(dev.Phase).To(Equal(promoterv1alpha1.CommitPhaseSuccess))
				g.Expect(dev.ReportedSha).To(Equal(firstSha))
				err := k8sClient.Get(ctx, types.NamespacedName{Name: firstJob, Namespace: "default"}, &batchv1.Job{})
				g.Expect(k8serrors.IsNotFound(err)).To(BeTrue(), "the Job must not be recreated after a terminal phase")
			}, 5*time.Second, 500*time.Millisecond).Should(Succeed())
		})

		It("reports a template the API server rejects in a dry-run and keeps the previous report", func() {
			By("Editing the template to a value the schema allows but Job validation rejects")
			var generation int64
			Eventually(func(g Gomega) {
				krcs := getK8sResourceGate(ctx, g, gateName)
				krcs.Spec.Template = jobTemplateWithBackoffLimit(-1)
				g.Expect(k8sClient.Update(ctx, krcs)).To(Succeed())
				generation = krcs.Generation
			}, constants.EventuallyTimeout).Should(Succeed())

			Eventually(func(g Gomega) {
				krcs := getK8sResourceGate(ctx, g, gateName)
				ready := meta.FindStatusCondition(krcs.Status.Conditions, string(promoterConditions.Ready))
				g.Expect(ready).NotTo(BeNil())
				g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(ready.Message).To(ContainSubstring("template renders to an invalid Job"))
				g.Expect(ready.Message).To(ContainSubstring("spec.backoffLimit"))
				dev := devEnvironmentStatus(g, krcs)
				g.Expect(dev.TemplateValidation).NotTo(BeNil())
				g.Expect(dev.TemplateValidation.Valid).To(BeFalse())
				g.Expect(dev.TemplateValidation.ObservedGeneration).To(Equal(generation))
				g.Expect(dev.TemplateValidation.Message).To(ContainSubstring("spec.backoffLimit"))
				g.Expect(dev.Phase).To(Equal(promoterv1alpha1.CommitPhaseSuccess), "the previous report is kept")
				g.Expect(dev.ReportedSha).To(Equal(firstSha))

				var cs promoterv1alpha1.CommitStatus
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: utils.CommitStatusResourceName(ctx, krcs, testBranchDevelopment), Namespace: "default"}, &cs)).To(Succeed(), "the CommitStatus is not cleaned up as orphaned")
				g.Expect(cs.Spec.Phase).To(Equal(promoterv1alpha1.CommitPhaseSuccess))

				var eventList corev1.EventList
				g.Expect(k8sClient.List(ctx, &eventList, ctrlclient.InNamespace("default"))).To(Succeed())
				expectEventEmitted(g, hasEventWithReasonAndMessage(eventList, gateName, constants.KubernetesResourceTemplateInvalidReason, "spec.backoffLimit"))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Checking no dry-run object was persisted and the real Job was not recreated")
			var jobs batchv1.JobList
			Expect(k8sClient.List(ctx, &jobs, ctrlclient.InNamespace("default"))).To(Succeed())
			for _, job := range jobs.Items {
				Expect(job.Name).NotTo(HaveSuffix("-dryrun"))
				Expect(job.Name).NotTo(Equal(firstJob))
			}

			By("Fixing the template")
			Eventually(func(g Gomega) {
				krcs := getK8sResourceGate(ctx, g, gateName)
				krcs.Spec.Template = jobTemplate()
				g.Expect(k8sClient.Update(ctx, krcs)).To(Succeed())
				generation = krcs.Generation
			}, constants.EventuallyTimeout).Should(Succeed())
			Eventually(func(g Gomega) {
				krcs := getK8sResourceGate(ctx, g, gateName)
				ready := meta.FindStatusCondition(krcs.Status.Conditions, string(promoterConditions.Ready))
				g.Expect(ready).NotTo(BeNil())
				g.Expect(ready.Status).To(Equal(metav1.ConditionTrue))
				dev := devEnvironmentStatus(g, krcs)
				g.Expect(dev.TemplateValidation).NotTo(BeNil())
				g.Expect(dev.TemplateValidation.Valid).To(BeTrue())
				g.Expect(dev.TemplateValidation.ObservedGeneration).To(Equal(generation))
				g.Expect(dev.Phase).To(Equal(promoterv1alpha1.CommitPhaseSuccess))
			}, constants.EventuallyTimeout).Should(Succeed())
		})

		It("creates a new Job for a new SHA and prunes older Jobs beyond historyLimit", func() {
			By("Creating a second gate with historyLimit 2 and the same template")
			historyGate = gateName + "-history"
			hg := &promoterv1alpha1.KubernetesResourceCommitStatus{
				Name: historyGate, Namespace: "default",
				Spec: promoterv1alpha1.KubernetesResourceCommitStatusSpec{
					PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: name},
					Key:                  k8sResourceHistoryGateKey,
					Template:             jobTemplate(),
					Lifecycle:            promoterv1alpha1.KubernetesResourceLifecycle{Mode: promoterv1alpha1.KubernetesResourceLifecyclePerSha, HistoryLimit: new(int32(2))},
					Phase:                promoterv1alpha1.KubernetesResourcePhaseSpec{Expression: jobPhaseExpression},
				},
			}
			Expect(k8sClient.Create(ctx, hg)).To(Succeed())
			var historyFirstJob string
			Eventually(func(g Gomega) {
				krcs := getK8sResourceGate(ctx, g, historyGate)
				dev := devEnvironmentStatus(g, krcs)
				g.Expect(dev.Resource).NotTo(BeNil())
				g.Expect(dev.ReportedSha).To(Equal(firstSha))
				historyFirstJob = dev.Resource.Name
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Pushing a new hydrated commit")
			newDrySha, _ := makeChangeAndHydrateRepo(gitPath, gitRepo, "second commit for kubernetes resource gate", "")
			Expect(newDrySha).NotTo(BeEmpty())

			var secondJob, secondSha string
			Eventually(func(g Gomega) {
				krcs := getK8sResourceGate(ctx, g, gateName)
				dev := devEnvironmentStatus(g, krcs)
				g.Expect(dev.ReportedSha).NotTo(Equal(firstSha))
				g.Expect(dev.Resource).NotTo(BeNil())
				g.Expect(dev.Resource.Name).NotTo(Equal(firstJob))
				g.Expect(dev.Phase).To(Equal(promoterv1alpha1.CommitPhasePending), "a new SHA starts over")
				secondJob, secondSha = dev.Resource.Name, dev.ReportedSha
				var job batchv1.Job
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: secondJob, Namespace: "default"}, &job)).To(Succeed())
				g.Expect(job.Labels).To(HaveKeyWithValue(promoterv1alpha1.ShaLabel, secondSha))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Verifying the historyLimit 2 gate keeps both Jobs while the default gate would keep one")
			Eventually(func(g Gomega) {
				krcs := getK8sResourceGate(ctx, g, historyGate)
				dev := devEnvironmentStatus(g, krcs)
				g.Expect(dev.ReportedSha).To(Equal(secondSha))
				g.Expect(dev.Resource.Name).NotTo(Equal(historyFirstJob))
			}, constants.EventuallyTimeout).Should(Succeed())
			Consistently(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: historyFirstJob, Namespace: "default"}, &batchv1.Job{})).To(Succeed(), "historyLimit 2 retains the previous Job")
			}, 3*time.Second, 500*time.Millisecond).Should(Succeed())

			By("Pushing a third commit so the oldest Job of the historyLimit 2 gate is pruned")
			thirdDrySha, _ := makeChangeAndHydrateRepo(gitPath, gitRepo, "third commit for kubernetes resource gate", "")
			Expect(thirdDrySha).NotTo(Equal(newDrySha))
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, types.NamespacedName{Name: historyFirstJob, Namespace: "default"}, &batchv1.Job{})
				g.Expect(k8serrors.IsNotFound(err)).To(BeTrue(), "oldest Job is pruned once a third SHA arrives")
				var jobs batchv1.JobList
				g.Expect(k8sClient.List(ctx, &jobs, ctrlclient.InNamespace("default"), ctrlclient.MatchingLabels{
					"promoter.argoproj.io/kubernetes-resource-commit-status": utils.KubeSafeLabel(historyGate),
					promoterv1alpha1.EnvironmentLabel:                        utils.KubeSafeLabel(testBranchDevelopment),
				})).To(Succeed())
				g.Expect(jobs.Items).To(HaveLen(2))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Verifying a KubernetesResourcePruned event was emitted")
			Eventually(func(g Gomega) {
				var eventList corev1.EventList
				g.Expect(k8sClient.List(ctx, &eventList, ctrlclient.InNamespace("default"))).To(Succeed())
				expectEventEmitted(g, hasEventWithReasonAndMessage(eventList, historyGate, constants.KubernetesResourcePrunedReason, historyFirstJob))
			}, constants.EventuallyTimeout).Should(Succeed())
		})
	})

	Describe("InPlace ConfigMap gate", Ordered, func() {
		var (
			gateName string
			gate     *promoterv1alpha1.KubernetesResourceCommitStatus
		)

		BeforeAll(func() {
			gateName = name + "-cm"
			gate = &promoterv1alpha1.KubernetesResourceCommitStatus{
				Name: gateName, Namespace: "default",
				Spec: promoterv1alpha1.KubernetesResourceCommitStatusSpec{
					PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: name},
					Key:                  k8sResourceConfigMapGateKey,
					Template:             configMapTemplate("v1"),
					Lifecycle:            promoterv1alpha1.KubernetesResourceLifecycle{Mode: promoterv1alpha1.KubernetesResourceLifecycleInPlace},
					// "external" is never set by the template, so another field manager can set it without
					// the controller's Server-Side Apply overwriting it.
					Phase: promoterv1alpha1.KubernetesResourcePhaseSpec{Expression: `Resource.?data.?external.orValue('') == 'ok' ? {'phase': 'success', 'url': 'https://example.com/' + Branch} : {'phase': 'pending'}`},
				},
			}
			Expect(k8sClient.Create(ctx, gate)).To(Succeed())
		})

		AfterAll(func() {
			_ = k8sClient.Delete(ctx, gate)
		})

		It("maintains one ConfigMap per environment and re-evaluates when it changes", func() {
			cmName := resourcetemplate.InPlaceResourceName(gateName, testBranchDevelopment)
			var reportedSha string
			Eventually(func(g Gomega) {
				krcs := getK8sResourceGate(ctx, g, gateName)
				dev := devEnvironmentStatus(g, krcs)
				g.Expect(dev.Phase).To(Equal(promoterv1alpha1.CommitPhasePending))
				g.Expect(dev.Resource).NotTo(BeNil())
				g.Expect(dev.Resource.Name).To(Equal(cmName))
				reportedSha = dev.ReportedSha

				var cm corev1.ConfigMap
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: cmName, Namespace: "default"}, &cm)).To(Succeed())
				g.Expect(cm.Data).To(HaveKeyWithValue("sha", reportedSha))
				g.Expect(cm.Data).To(HaveKeyWithValue("branch", testBranchDevelopment))
				g.Expect(cm.Data).To(HaveKeyWithValue("extra", "v1"))
				g.Expect(metav1.IsControlledBy(&cm, krcs)).To(BeTrue())
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Setting a field the template does not own")
			Eventually(func(g Gomega) {
				var cm corev1.ConfigMap
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: cmName, Namespace: "default"}, &cm)).To(Succeed())
				cm.Data["external"] = "ok"
				g.Expect(k8sClient.Update(ctx, &cm)).To(Succeed())
			}, constants.EventuallyTimeout).Should(Succeed())

			Eventually(func(g Gomega) {
				krcs := getK8sResourceGate(ctx, g, gateName)
				dev := devEnvironmentStatus(g, krcs)
				g.Expect(dev.Phase).To(Equal(promoterv1alpha1.CommitPhaseSuccess))
				g.Expect(dev.Url).To(Equal("https://example.com/" + testBranchDevelopment))
				g.Expect(dev.Description).To(Equal("ConfigMap " + cmName + " reports success"))
				var cs promoterv1alpha1.CommitStatus
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: utils.CommitStatusResourceName(ctx, krcs, testBranchDevelopment), Namespace: "default"}, &cs)).To(Succeed())
				g.Expect(cs.Spec.Phase).To(Equal(promoterv1alpha1.CommitPhaseSuccess))
				g.Expect(cs.Spec.Url).To(Equal("https://example.com/" + testBranchDevelopment))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Propagating a template change to the in-place resource")
			Eventually(func(g Gomega) {
				krcs := getK8sResourceGate(ctx, g, gateName)
				krcs.Spec.Template = configMapTemplate("v2")
				g.Expect(k8sClient.Update(ctx, krcs)).To(Succeed())
			}, constants.EventuallyTimeout).Should(Succeed())
			var createdAt string
			Eventually(func(g Gomega) {
				var cm corev1.ConfigMap
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: cmName, Namespace: "default"}, &cm)).To(Succeed())
				g.Expect(cm.Data).To(HaveKeyWithValue("extra", "v2"))
				g.Expect(cm.Data).To(HaveKeyWithValue("external", "ok"), "fields owned by other managers survive the re-apply")
				createdAt = cm.Annotations[promoterv1alpha1.ResourceCreatedAtAnnotation]
				g.Expect(createdAt).NotTo(BeEmpty())
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Keeping the created-at annotation stable across re-applies")
			Eventually(func(g Gomega) {
				krcs := getK8sResourceGate(ctx, g, gateName)
				krcs.Spec.Template = configMapTemplate("v3")
				g.Expect(k8sClient.Update(ctx, krcs)).To(Succeed())
			}, constants.EventuallyTimeout).Should(Succeed())
			Eventually(func(g Gomega) {
				var cm corev1.ConfigMap
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: cmName, Namespace: "default"}, &cm)).To(Succeed())
				g.Expect(cm.Data).To(HaveKeyWithValue("extra", "v3"))
				g.Expect(cm.Annotations).To(HaveKeyWithValue(promoterv1alpha1.ResourceCreatedAtAnnotation, createdAt))
			}, constants.EventuallyTimeout).Should(Succeed())
		})
	})

	Describe("Finalizers and namespace metadata", Ordered, func() {
		var (
			gateName string
			gate     *promoterv1alpha1.KubernetesResourceCommitStatus
			jobName  string
			firstUID types.UID
		)

		BeforeAll(func() {
			By("Labeling the namespace so NamespaceMetadata has something to read")
			Eventually(func(g Gomega) {
				var ns corev1.Namespace
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "default"}, &ns)).To(Succeed())
				if ns.Labels == nil {
					ns.Labels = map[string]string{}
				}
				ns.Labels["team"] = "platform"
				g.Expect(k8sClient.Update(ctx, &ns)).To(Succeed())
			}, constants.EventuallyTimeout).Should(Succeed())

			gateName = name + "-finalizer"
			template := templateJSON(map[string]any{
				"apiVersion": "batch/v1",
				"kind":       "Job",
				"metadata": map[string]any{"annotations": map[string]any{
					"team":    "${ NamespaceMetadata.labels['team'] }",
					"missing": "${ NamespaceMetadata.?labels[?'nope'].orValue('none') }",
				}},
				"spec": map[string]any{
					"backoffLimit": 0,
					"template": map[string]any{"spec": map[string]any{
						"restartPolicy": "Never",
						"containers":    []any{map[string]any{"name": "test", "image": "busybox"}},
					}},
				},
			})
			gate = &promoterv1alpha1.KubernetesResourceCommitStatus{
				Name: gateName, Namespace: "default",
				Spec: promoterv1alpha1.KubernetesResourceCommitStatusSpec{
					PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: name},
					Key:                  k8sResourceFinalizerGateKey,
					Template:             template,
					Phase:                promoterv1alpha1.KubernetesResourcePhaseSpec{Expression: jobPhaseExpression},
				},
			}
			Expect(k8sClient.Create(ctx, gate)).To(Succeed())
		})

		AfterAll(func() {
			_ = k8sClient.Delete(ctx, gate)
			if jobName != "" {
				job := &batchv1.Job{}
				job.Name, job.Namespace = jobName, "default"
				_ = k8sClient.Delete(ctx, job, ctrlclient.PropagationPolicy(metav1.DeletePropagationBackground))
			}
			Eventually(func(g Gomega) {
				var ns corev1.Namespace
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "default"}, &ns)).To(Succeed())
				delete(ns.Labels, "team")
				g.Expect(k8sClient.Update(ctx, &ns)).To(Succeed())
			}, constants.EventuallyTimeout).Should(Succeed())
		})

		It("renders namespace labels, adds the gate's cleanup finalizer, and the resource finalizer", func() {
			Eventually(func(g Gomega) {
				krcs := getK8sResourceGate(ctx, g, gateName)
				g.Expect(krcs.Finalizers).To(ContainElement(promoterv1alpha1.KubernetesResourceCommitStatusCleanupFinalizer))
				dev := devEnvironmentStatus(g, krcs)
				g.Expect(dev.Phase).To(Equal(promoterv1alpha1.CommitPhasePending))
				g.Expect(dev.Resource).NotTo(BeNil())
				jobName = dev.Resource.Name

				var job batchv1.Job
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: jobName, Namespace: "default"}, &job)).To(Succeed())
				g.Expect(job.Annotations).To(HaveKeyWithValue("team", "platform"))
				g.Expect(job.Annotations).To(HaveKeyWithValue("missing", "none"))
				g.Expect(job.Finalizers).To(ConsistOf(promoterv1alpha1.KubernetesResourceCommitStatusResourceFinalizer))
				firstUID = job.UID
			}, constants.EventuallyTimeout).Should(Succeed())
		})

		It("releases the finalizer of a Job deleted before it finished and recreates the Job", func() {
			job := &batchv1.Job{}
			job.Name, job.Namespace = jobName, "default"
			Expect(k8sClient.Delete(ctx, job, ctrlclient.PropagationPolicy(metav1.DeletePropagationBackground))).To(Succeed())

			Eventually(func(g Gomega) {
				var recreated batchv1.Job
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: jobName, Namespace: "default"}, &recreated)).To(Succeed())
				g.Expect(recreated.UID).NotTo(Equal(firstUID), "the deleted Job must be released and a new one created")
				g.Expect(recreated.DeletionTimestamp.IsZero()).To(BeTrue())
				g.Expect(recreated.Finalizers).To(ConsistOf(promoterv1alpha1.KubernetesResourceCommitStatusResourceFinalizer))
			}, constants.EventuallyTimeout).Should(Succeed())
		})

		It("releases resource finalizers when the gate is deleted", func() {
			Expect(k8sClient.Delete(ctx, gate)).To(Succeed())
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, types.NamespacedName{Name: gateName, Namespace: "default"}, &promoterv1alpha1.KubernetesResourceCommitStatus{})
				g.Expect(k8serrors.IsNotFound(err)).To(BeTrue(), "the gate's cleanup finalizer must be removed")
				// envtest runs no garbage collector, so the Job stays; without the finalizer it is collectable.
				var job batchv1.Job
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: jobName, Namespace: "default"}, &job)).To(Succeed())
				g.Expect(job.Finalizers).To(BeEmpty())
			}, constants.EventuallyTimeout).Should(Succeed())
		})
	})

	Describe("Lifecycle options", func() {
		newGate := func(suffix, key string, lifecycle promoterv1alpha1.KubernetesResourceLifecycle) *promoterv1alpha1.KubernetesResourceCommitStatus {
			return &promoterv1alpha1.KubernetesResourceCommitStatus{
				Name: name + "-" + suffix, Namespace: "default",
				Spec: promoterv1alpha1.KubernetesResourceCommitStatusSpec{
					PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: name},
					Key:                  key,
					Template:             jobTemplate(),
					Lifecycle:            lifecycle,
					Phase:                promoterv1alpha1.KubernetesResourcePhaseSpec{Expression: jobPhaseExpression},
				},
			}
		}
		devJob := func(g Gomega, gateName string) (string, promoterv1alpha1.KubernetesResourceCommitStatusEnvironmentStatus) {
			krcs := getK8sResourceGate(ctx, g, gateName)
			dev := devEnvironmentStatus(g, krcs)
			g.Expect(dev.Resource).NotTo(BeNil())
			return dev.Resource.Name, dev
		}
		waitForJob := func(gateName string) string {
			var jobName string
			Eventually(func(g Gomega) {
				jobName, _ = devJob(g, gateName)
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: jobName, Namespace: "default"}, &batchv1.Job{})).To(Succeed())
			}, constants.EventuallyTimeout).Should(Succeed())
			return jobName
		}
		setJobStatus := func(jobName string, set func(*batchv1.Job)) {
			Eventually(func(g Gomega) {
				var job batchv1.Job
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: jobName, Namespace: "default"}, &job)).To(Succeed())
				set(&job)
				g.Expect(k8sClient.Status().Update(ctx, &job)).To(Succeed())
			}, constants.EventuallyTimeout).Should(Succeed())
		}
		cleanup := func(gate *promoterv1alpha1.KubernetesResourceCommitStatus, jobName *string) {
			DeferCleanup(func() {
				_ = k8sClient.Delete(ctx, gate)
				if *jobName != "" {
					job := &batchv1.Job{}
					job.Name, job.Namespace = *jobName, "default"
					_ = k8sClient.Delete(ctx, job, ctrlclient.PropagationPolicy(metav1.DeletePropagationBackground))
				}
			})
		}

		It("deletes the resource once success is recorded with pruneOnSuccess and keeps reporting success", func() {
			gate := newGate("prune", k8sResourcePruneGateKey, promoterv1alpha1.KubernetesResourceLifecycle{PruneOnSuccess: true})
			Expect(k8sClient.Create(ctx, gate)).To(Succeed())
			var jobName string
			cleanup(gate, &jobName)

			jobName = waitForJob(gate.Name)
			setJobStatus(jobName, func(job *batchv1.Job) { job.Status.Succeeded = 1 })

			Eventually(func(g Gomega) {
				_, dev := devJob(g, gate.Name)
				g.Expect(dev.Phase).To(Equal(promoterv1alpha1.CommitPhaseSuccess))
				err := k8sClient.Get(ctx, types.NamespacedName{Name: jobName, Namespace: "default"}, &batchv1.Job{})
				g.Expect(k8serrors.IsNotFound(err)).To(BeTrue(), "the Job is pruned once success is recorded")
			}, constants.EventuallyTimeout).Should(Succeed())

			Consistently(func(g Gomega) {
				_, dev := devJob(g, gate.Name)
				g.Expect(dev.Phase).To(Equal(promoterv1alpha1.CommitPhaseSuccess))
				err := k8sClient.Get(ctx, types.NamespacedName{Name: jobName, Namespace: "default"}, &batchv1.Job{})
				g.Expect(k8serrors.IsNotFound(err)).To(BeTrue(), "the Job is not recreated")
			}, 3*time.Second, 500*time.Millisecond).Should(Succeed())

			Eventually(func(g Gomega) {
				var eventList corev1.EventList
				g.Expect(k8sClient.List(ctx, &eventList, ctrlclient.InNamespace("default"))).To(Succeed())
				expectEventEmitted(g, hasEventWithReasonAndMessage(eventList, gate.Name, constants.KubernetesResourcePrunedReason, "pruneOnSuccess"))
			}, constants.EventuallyTimeout).Should(Succeed())
		})

		It("reruns a failed SHA when its resource is deleted with retryOnDelete", func() {
			gate := newGate("retry", k8sResourceRetryGateKey, promoterv1alpha1.KubernetesResourceLifecycle{RetryOnDelete: true})
			Expect(k8sClient.Create(ctx, gate)).To(Succeed())
			var jobName string
			cleanup(gate, &jobName)

			jobName = waitForJob(gate.Name)
			setJobStatus(jobName, func(job *batchv1.Job) { job.Status.Failed = 1 })

			var failedUID types.UID
			Eventually(func(g Gomega) {
				_, dev := devJob(g, gate.Name)
				g.Expect(dev.Phase).To(Equal(promoterv1alpha1.CommitPhaseFailure))
				var job batchv1.Job
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: jobName, Namespace: "default"}, &job)).To(Succeed())
				g.Expect(job.Finalizers).To(BeEmpty(), "the resource finalizer is released once failure is recorded")
				failedUID = job.UID
			}, constants.EventuallyTimeout).Should(Succeed())

			By("deleting the failed Job")
			job := &batchv1.Job{}
			job.Name, job.Namespace = jobName, "default"
			Expect(k8sClient.Delete(ctx, job, ctrlclient.PropagationPolicy(metav1.DeletePropagationBackground))).To(Succeed())

			Eventually(func(g Gomega) {
				var recreated batchv1.Job
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: jobName, Namespace: "default"}, &recreated)).To(Succeed())
				g.Expect(recreated.UID).NotTo(Equal(failedUID), "a new Job is created for the same SHA")
				_, dev := devJob(g, gate.Name)
				g.Expect(dev.Phase).To(Equal(promoterv1alpha1.CommitPhasePending))
			}, constants.EventuallyTimeout).Should(Succeed())
		})
	})

	// The documented examples (testdata/KubernetesResourceCommitStatus*.yaml, included verbatim by the gate's docs)
	// run as published, except for the name, key, and PromotionStrategy, which belong to this suite. Third-party
	// kinds use their real CRDs from test/external_crds. No Job, Argo, or Tekton controller runs in envtest, so the
	// specs write the status those controllers would. Adapted from PR #2343.
	Describe("Documented examples", func() {
		// loadExample parses a documented gate and points it at this suite's PromotionStrategy.
		loadExample := func(yamlText, suffix, key string) *promoterv1alpha1.KubernetesResourceCommitStatus {
			GinkgoHelper()
			var krcs promoterv1alpha1.KubernetesResourceCommitStatus
			Expect(unmarshalYamlStrict(yamlText, &krcs)).To(Succeed())
			krcs.Name = name + "-" + suffix
			krcs.Namespace = "default"
			krcs.Spec.PromotionStrategyRef.Name = name
			krcs.Spec.Key = key
			return &krcs
		}

		// devResource waits for the development environment's created resource and returns it.
		devResource := func(gateName string, gvk schema.GroupVersionKind) (*unstructured.Unstructured, string) {
			GinkgoHelper()
			var resourceName, sha string
			Eventually(func(g Gomega) {
				dev := devEnvironmentStatus(g, getK8sResourceGate(ctx, g, gateName))
				g.Expect(dev.Resource).NotTo(BeNil())
				g.Expect(dev.Resource.Kind).To(Equal(gvk.Kind))
				g.Expect(dev.Phase).To(Equal(promoterv1alpha1.CommitPhasePending))
				resourceName, sha = dev.Resource.Name, dev.ReportedSha
			}, constants.EventuallyTimeout).Should(Succeed())
			obj := &unstructured.Unstructured{}
			obj.SetGroupVersionKind(gvk)
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: resourceName, Namespace: "default"}, obj)).To(Succeed())
			return obj, sha
		}

		expectDevPhase := func(gateName string, phase promoterv1alpha1.CommitStatusPhase, description string) {
			GinkgoHelper()
			Eventually(func(g Gomega) {
				dev := devEnvironmentStatus(g, getK8sResourceGate(ctx, g, gateName))
				g.Expect(dev.Phase).To(Equal(phase))
				g.Expect(dev.Description).To(Equal(description))
			}, constants.EventuallyTimeout).Should(Succeed())
		}

		// release drops the resource finalizer so the resource can be deleted after the spec.
		release := func(obj *unstructured.Unstructured) {
			DeferCleanup(func() {
				Eventually(func(g Gomega) {
					fresh := &unstructured.Unstructured{}
					fresh.SetGroupVersionKind(obj.GroupVersionKind())
					err := k8sClient.Get(ctx, types.NamespacedName{Name: obj.GetName(), Namespace: obj.GetNamespace()}, fresh)
					if k8serrors.IsNotFound(err) {
						return
					}
					g.Expect(err).NotTo(HaveOccurred())
					fresh.SetFinalizers(nil)
					g.Expect(k8sClient.Update(ctx, fresh)).To(Succeed())
					g.Expect(ctrlclient.IgnoreNotFound(k8sClient.Delete(ctx, fresh, ctrlclient.PropagationPolicy(metav1.DeletePropagationBackground)))).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())
			})
		}

		// updateObject writes status with the object, for CRDs without a status subresource.
		updateObject := func(obj *unstructured.Unstructured, status map[string]any, subresource bool) {
			GinkgoHelper()
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: obj.GetName(), Namespace: "default"}, obj)).To(Succeed())
				g.Expect(unstructured.SetNestedField(obj.Object, status, "status")).To(Succeed())
				if subresource {
					g.Expect(k8sClient.Status().Update(ctx, obj)).To(Succeed())
				} else {
					g.Expect(k8sClient.Update(ctx, obj)).To(Succeed())
				}
			}, constants.EventuallyTimeout).Should(Succeed())
		}

		It("runs the Job example and reports success from the Complete condition", func() {
			krcs := loadExample(kubernetesResourceCommitStatusTestdataYAML, "example-job", k8sResourceJobExampleKey)
			Expect(k8sClient.Create(ctx, krcs)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, krcs) })

			jobObj, sha := devResource(krcs.Name, schema.GroupVersionKind{Group: "batch", Version: "v1", Kind: "Job"})
			release(jobObj)
			var job batchv1.Job
			Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(jobObj.Object, &job)).To(Succeed())
			Expect(job.Spec.Suspend).To(HaveValue(BeFalse()), "only a first production run is held")
			container := job.Spec.Template.Spec.Containers[0]
			Expect(container.Args).To(Equal([]string{"--sha", sha, "--env", testBranchDevelopment}))
			Expect(container.Env).To(ContainElement(corev1.EnvVar{Name: "BRANCH_ENVIRONMENT_DEVELOPMENT", Value: testBranchDevelopment}))

			By("completing the Job, as the Job controller would")
			now := metav1.Now()
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: job.Name, Namespace: "default"}, &job)).To(Succeed())
				job.Status.StartTime = &now
				job.Status.CompletionTime = &now
				job.Status.Succeeded = 1
				job.Status.Conditions = []batchv1.JobCondition{
					{Type: batchv1.JobSuccessCriteriaMet, Status: corev1.ConditionTrue, LastTransitionTime: now},
					{Type: batchv1.JobComplete, Status: corev1.ConditionTrue, LastTransitionTime: now},
				}
				g.Expect(k8sClient.Status().Update(ctx, &job)).To(Succeed())
			}, constants.EventuallyTimeout).Should(Succeed())
			expectDevPhase(krcs.Name, promoterv1alpha1.CommitPhaseSuccess, "Smoke test "+job.Name+" is success")
		})

		It("runs the Argo Workflows example and reports a failed Workflow", func() {
			krcs := loadExample(krcsArgoWorkflowExampleYAML, "example-workflow", k8sResourceWorkflowGateKey)
			Expect(k8sClient.Create(ctx, krcs)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, krcs) })

			workflow, sha := devResource(krcs.Name, schema.GroupVersionKind{Group: "argoproj.io", Version: "v1alpha1", Kind: "Workflow"})
			release(workflow)
			params, found, err := unstructured.NestedSlice(workflow.Object, "spec", "arguments", "parameters")
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue())
			Expect(params).To(ConsistOf(
				map[string]any{"name": "sha", "value": sha},
				map[string]any{"name": "branch", "value": testBranchDevelopment},
			))
			deadline, found, err := unstructured.NestedInt64(workflow.Object, "spec", "activeDeadlineSeconds")
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue())
			Expect(deadline).To(Equal(int64(600)), "a standalone expression keeps its integer type")

			By("failing the Workflow, as the Argo Workflows controller would")
			// The Workflow CRD has no status subresource, so status is written with the object.
			updateObject(workflow, map[string]any{"phase": "Failed", "message": "integration tests failed"}, false)
			expectDevPhase(krcs.Name, promoterv1alpha1.CommitPhaseFailure, "Integration tests "+workflow.GetName()+" are failure")
		})

		It("runs the Tekton example and reads the PipelineRun's results", func() {
			krcs := loadExample(krcsTektonExampleYAML, "example-tekton", k8sResourceTektonGateKey)
			Expect(k8sClient.Create(ctx, krcs)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, krcs) })

			pipelineRun, sha := devResource(krcs.Name, schema.GroupVersionKind{Group: "tekton.dev", Version: "v1", Kind: "PipelineRun"})
			release(pipelineRun)
			params, found, err := unstructured.NestedSlice(pipelineRun.Object, "spec", "params")
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue())
			Expect(params).To(ContainElement(map[string]any{"name": "gitUrl", "value": "https://github.com/myorg/myrepo/commit/" + sha}))
			Expect(params).To(ContainElement(map[string]any{"name": "endpoints", "value": []any{"api/health", "api/users"}}))

			By("finishing the PipelineRun with results, as the Tekton controller would")
			updateObject(pipelineRun, map[string]any{
				"conditions": []any{map[string]any{"type": "Succeeded", "status": "True", "reason": "Succeeded"}},
				"results":    []any{map[string]any{"name": "vulnerabilities", "value": "3"}},
			}, true)
			expectDevPhase(krcs.Name, promoterv1alpha1.CommitPhaseFailure, "3 vulnerabilities found")
		})

		It("runs the Argo Rollouts example against the active commit and reports a failed analysis", func() {
			krcs := loadExample(krcsAnalysisRunExampleYAML, "example-analysisrun", k8sResourceAnalysisGateKey)
			Expect(krcs.Spec.ReportOn).To(Equal("active"))
			Expect(k8sClient.Create(ctx, krcs)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, krcs) })

			analysisRun, sha := devResource(krcs.Name, schema.GroupVersionKind{Group: "argoproj.io", Version: "v1alpha1", Kind: "AnalysisRun"})
			release(analysisRun)
			Eventually(func(g Gomega) {
				var ps promoterv1alpha1.PromotionStrategy
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: "default"}, &ps)).To(Succeed())
				for _, env := range ps.Status.Environments {
					if env.Branch == testBranchDevelopment {
						g.Expect(sha).To(Equal(env.Active.Hydrated.Sha), "reportOn: active creates the run for the live SHA")
					}
				}
			}, constants.EventuallyTimeout).Should(Succeed())
			args, found, err := unstructured.NestedSlice(analysisRun.Object, "spec", "args")
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue())
			Expect(args).To(ConsistOf(
				map[string]any{"name": "environment", "value": "development"},
				map[string]any{"name": "sha", "value": sha},
			))

			By("failing the analysis, as the Argo Rollouts controller would")
			// The AnalysisRun CRD has no status subresource, so status is written with the object.
			updateObject(analysisRun, map[string]any{"phase": "Failed", "message": "error rate above 1%"}, false)
			expectDevPhase(krcs.Name, promoterv1alpha1.CommitPhaseFailure, "Error rate analysis "+analysisRun.GetName()+" is failure")
		})
	})

	Describe("Failure modes and validation", func() {
		It("reports Ready=False when the template has no kind", func() {
			krcs := &promoterv1alpha1.KubernetesResourceCommitStatus{
				Name: name + "-no-kind", Namespace: "default",
				Spec: promoterv1alpha1.KubernetesResourceCommitStatusSpec{
					PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: name},
					Key:                  k8sResourceFailureGateKey,
					Template:             templateJSON(map[string]any{"apiVersion": "batch/v1", "spec": map[string]any{}}),
					Phase:                promoterv1alpha1.KubernetesResourcePhaseSpec{Expression: "true"},
				},
			}
			Expect(k8sClient.Create(ctx, krcs)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, krcs) })

			Eventually(func(g Gomega) {
				fetched := getK8sResourceGate(ctx, g, krcs.Name)
				ready := meta.FindStatusCondition(fetched.Status.Conditions, string(promoterConditions.Ready))
				g.Expect(ready).NotTo(BeNil())
				g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(ready.Message).To(ContainSubstring("invalid spec.template: template is missing kind"))
				g.Expect(fetched.Status.Environments).To(BeEmpty())
			}, constants.EventuallyTimeout).Should(Succeed())
		})

		It("reports the webhook's schema errors as Ready=False and creates nothing", func() {
			// The envtest suite runs without the admission webhook, like a gate stored before it was installed.
			krcs := &promoterv1alpha1.KubernetesResourceCommitStatus{
				Name: name + "-schema-errors", Namespace: "default",
				Spec: promoterv1alpha1.KubernetesResourceCommitStatusSpec{
					PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: name},
					Key:                  k8sResourceFailureGateKey,
					Template: templateJSON(map[string]any{
						"apiVersion": "batch/v1",
						"kind":       "Job",
						"spec": map[string]any{
							"paralellism": 1,
							"template": map[string]any{"spec": map[string]any{
								"restartPolicy": "Never",
								"containers":    []any{map[string]any{"image": "busybox"}},
							}},
						},
					}),
					Phase: promoterv1alpha1.KubernetesResourcePhaseSpec{Expression: "true"},
				},
			}
			Expect(k8sClient.Create(ctx, krcs)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, krcs) })

			Eventually(func(g Gomega) {
				fetched := getK8sResourceGate(ctx, g, krcs.Name)
				ready := meta.FindStatusCondition(fetched.Status.Conditions, string(promoterConditions.Ready))
				g.Expect(ready).NotTo(BeNil())
				g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(ready.Message).To(ContainSubstring(`spec.template.spec.paralellism`))
				g.Expect(ready.Message).To(ContainSubstring(`did you mean "parallelism"?`))
				g.Expect(ready.Message).To(ContainSubstring("spec.template.spec.template.spec.containers[0].name: Required value"))
				g.Expect(fetched.Status.Environments).To(BeEmpty())
			}, constants.EventuallyTimeout).Should(Succeed())

			var jobs batchv1.JobList
			Expect(k8sClient.List(ctx, &jobs, ctrlclient.InNamespace("default"), ctrlclient.MatchingLabels{"promoter.argoproj.io/kubernetes-resource-commit-status": utils.KubeSafeLabel(krcs.Name)})).To(Succeed())
			Expect(jobs.Items).To(BeEmpty())
		})

		It("reports Ready=False with a compile error when an expression produces the wrong type for a typed kind", func() {
			template := jobTemplate()
			var object map[string]any
			Expect(json.Unmarshal(template.Raw, &object)).To(Succeed())
			spec, ok := object["spec"].(map[string]any)
			Expect(ok).To(BeTrue())
			spec["parallelism"] = "${ 'two' }"
			krcs := &promoterv1alpha1.KubernetesResourceCommitStatus{
				Name: name + "-wrong-type", Namespace: "default",
				Spec: promoterv1alpha1.KubernetesResourceCommitStatusSpec{
					PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: name},
					Key:                  k8sResourceFailureGateKey,
					Template:             templateJSON(object),
					Phase:                promoterv1alpha1.KubernetesResourcePhaseSpec{Expression: "true"},
				},
			}
			Expect(k8sClient.Create(ctx, krcs)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, krcs) })

			Eventually(func(g Gomega) {
				fetched := getK8sResourceGate(ctx, g, krcs.Name)
				ready := meta.FindStatusCondition(fetched.Status.Conditions, string(promoterConditions.Ready))
				g.Expect(ready).NotTo(BeNil())
				g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(ready.Message).To(ContainSubstring("spec.parallelism"))
				g.Expect(ready.Message).To(ContainSubstring("returns string but the field expects int"), "the Job schema was resolved through discovery, so the mismatch is caught before anything is created")
			}, constants.EventuallyTimeout).Should(Succeed())
		})

		It("reports Ready=False when the kind is cluster-scoped", func() {
			krcs := &promoterv1alpha1.KubernetesResourceCommitStatus{
				Name: name + "-cluster-scoped-kind", Namespace: "default",
				Spec: promoterv1alpha1.KubernetesResourceCommitStatusSpec{
					PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: name},
					Key:                  k8sResourceFailureGateKey,
					Template:             templateJSON(map[string]any{"apiVersion": "v1", "kind": "Namespace"}),
					Phase:                promoterv1alpha1.KubernetesResourcePhaseSpec{Expression: "true"},
				},
			}
			Expect(k8sClient.Create(ctx, krcs)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, krcs) })

			Eventually(func(g Gomega) {
				fetched := getK8sResourceGate(ctx, g, krcs.Name)
				ready := meta.FindStatusCondition(fetched.Status.Conditions, string(promoterConditions.Ready))
				g.Expect(ready).NotTo(BeNil())
				g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(ready.Message).To(ContainSubstring("is cluster-scoped; gates can only create namespaced kinds"))
			}, constants.EventuallyTimeout).Should(Succeed())
		})

		It("reports Ready=False with the expression error when the expression is invalid", func() {
			krcs := &promoterv1alpha1.KubernetesResourceCommitStatus{
				Name: name + "-bad-expr", Namespace: "default",
				Spec: promoterv1alpha1.KubernetesResourceCommitStatusSpec{
					PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: name},
					Key:                  k8sResourceFailureGateKey,
					Template:             jobTemplate(),
					Phase:                promoterv1alpha1.KubernetesResourcePhaseSpec{Expression: `{'phase': 'done'}`},
				},
			}
			Expect(k8sClient.Create(ctx, krcs)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, krcs) })

			Eventually(func(g Gomega) {
				fetched := getK8sResourceGate(ctx, g, krcs.Name)
				ready := meta.FindStatusCondition(fetched.Status.Conditions, string(promoterConditions.Ready))
				g.Expect(ready).NotTo(BeNil())
				g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(ready.Message).To(ContainSubstring("invalid phase"))
			}, constants.EventuallyTimeout).Should(Succeed())
		})

		It("rejects invalid specs through CRD validation", func() {
			base := func(suffix string) *promoterv1alpha1.KubernetesResourceCommitStatus {
				return &promoterv1alpha1.KubernetesResourceCommitStatus{
					Name: name + "-invalid-" + suffix, Namespace: "default",
					Spec: promoterv1alpha1.KubernetesResourceCommitStatusSpec{
						PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: name},
						Key:                  k8sResourceFailureGateKey,
						Template:             jobTemplate(),
						Phase:                promoterv1alpha1.KubernetesResourcePhaseSpec{Expression: "true"},
					},
				}
			}

			By("rejecting historyLimit with InPlace mode")
			inPlace := base("inplace")
			inPlace.Spec.Lifecycle = promoterv1alpha1.KubernetesResourceLifecycle{Mode: promoterv1alpha1.KubernetesResourceLifecycleInPlace, HistoryLimit: new(int32(2))}
			err := k8sClient.Create(ctx, inPlace)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("historyLimit is only valid with mode PerSha"))

			By("rejecting pruneOnSuccess and retryOnDelete with InPlace mode")
			prune := base("inplace-prune")
			prune.Spec.Lifecycle = promoterv1alpha1.KubernetesResourceLifecycle{Mode: promoterv1alpha1.KubernetesResourceLifecycleInPlace, PruneOnSuccess: true}
			err = k8sClient.Create(ctx, prune)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("pruneOnSuccess is only valid with mode PerSha"))
			retry := base("inplace-retry")
			retry.Spec.Lifecycle = promoterv1alpha1.KubernetesResourceLifecycle{Mode: promoterv1alpha1.KubernetesResourceLifecycleInPlace, RetryOnDelete: true}
			err = k8sClient.Create(ctx, retry)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("retryOnDelete is only valid with mode PerSha"))

			By("rejecting a template that is not an object")
			notObject := base("not-object")
			notObject.Spec.Template = apiextensionsv1.JSON{Raw: []byte(`"a string"`)}
			err = k8sClient.Create(ctx, notObject)
			Expect(err).To(HaveOccurred())
			Expect(k8serrors.IsInvalid(err)).To(BeTrue())

			By("rejecting historyLimit 0")
			zero := base("zero")
			zero.Spec.Lifecycle = promoterv1alpha1.KubernetesResourceLifecycle{HistoryLimit: new(int32(0))}
			err = k8sClient.Create(ctx, zero)
			Expect(err).To(HaveOccurred())
			Expect(k8serrors.IsInvalid(err)).To(BeTrue())
		})
	})
})
