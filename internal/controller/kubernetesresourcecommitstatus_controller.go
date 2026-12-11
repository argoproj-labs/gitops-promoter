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
	"reflect"
	"slices"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	acmetav1 "k8s.io/client-go/applyconfigurations/meta/v1"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	acv1alpha1 "github.com/argoproj-labs/gitops-promoter/applyconfiguration/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/exprcache"
	"github.com/argoproj-labs/gitops-promoter/internal/resourcetemplate"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
	promoterConditions "github.com/argoproj-labs/gitops-promoter/internal/types/conditions"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

// KubernetesResourceTemplateRefField is the field index on KubernetesResourceCommitStatus.spec.templateRef.name,
// used to enqueue gates when their template object changes.
const KubernetesResourceTemplateRefField = ".spec.templateRef.name"

// KubernetesResourceCommitStatusReconciler reconciles KubernetesResourceCommitStatus resources: for every
// applicable PromotionStrategy environment it instantiates the real resource from the referenced template,
// evaluates spec.phase.expression against the live resource, and upserts the child CommitStatus.
type KubernetesResourceCommitStatusReconciler struct {
	client.Client
	Recorder    events.EventRecorder
	Scheme      *runtime.Scheme
	SettingsMgr *settings.Manager
	EnqueueCTP  CTPEnqueueFunc

	// configured is the startup snapshot of ControllerConfiguration.spec.kubernetesResourceCommitStatus.resources,
	// read in SetupWithManager. Gates referencing a kind outside this set fail reconcile.
	configured map[schema.GroupVersionKind]struct{}
	exprCache  *exprcache.Cache
	// dryRunClient is an uncached client used for template dry-run creates. The manager client's
	// read-your-writes consistency rejects dry-run responses, which carry no resourceVersion.
	dryRunClient client.Client
}

// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=kubernetesresourcecommitstatuses,verbs=get;list;watch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=kubernetesresourcecommitstatuses/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=kubernetesresourcecommitstatuses/finalizers,verbs=update
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=commitstatuses,verbs=get;list;watch;patch;create;delete
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=promotionstrategies,verbs=get;list;watch
// +kubebuilder:rbac:groups=apiextensions.k8s.io,resources=customresourcedefinitions,verbs=get;list;watch;create;update

// Reconcile fetches the KubernetesResourceCommitStatus, its PromotionStrategy and template, processes each
// applicable environment (create or apply the real resource, evaluate the phase expression, upsert the
// CommitStatus), prunes resources beyond the history limit, cleans up orphaned CommitStatuses, and enqueues
// ChangeTransferPolicies when an environment transitions to success.
func (r *KubernetesResourceCommitStatusReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error) {
	logger := log.FromContext(ctx)
	logger.Info("Reconciling KubernetesResourceCommitStatus")
	startTime := time.Now()

	var krcs promoterv1alpha1.KubernetesResourceCommitStatus
	var previousReady *metav1.Condition
	// This function applies the resource status via Server-Side Apply at the end of the reconciliation. Don't write status manually.
	defer func() {
		utils.HandleReconciliationResult(ctx, startTime, &krcs, r.Client, r.Recorder, constants.KubernetesResourceCommitStatusControllerFieldOwner, &result, &err, &previousReady)
	}()

	if err = r.Get(ctx, req.NamespacedName, &krcs); err != nil {
		if k8serrors.IsNotFound(err) {
			logger.Info("KubernetesResourceCommitStatus not found")
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to get KubernetesResourceCommitStatus %q: %w", req.Name, err)
	}

	// Remove any existing Ready condition. We want to start fresh.
	previousReady = utils.RemoveReadyCondition(&krcs)

	if err := ensureControllerInstanceIDStable(ctx, r.SettingsMgr); err != nil {
		return ctrl.Result{}, err
	}

	var ps promoterv1alpha1.PromotionStrategy
	if err = r.Get(ctx, client.ObjectKey{Namespace: krcs.Namespace, Name: krcs.Spec.PromotionStrategyRef.Name}, &ps); err != nil {
		if k8serrors.IsNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("referenced PromotionStrategy %q not found: %w", krcs.Spec.PromotionStrategyRef.Name, err)
		}
		return ctrl.Result{}, fmt.Errorf("failed to get PromotionStrategy %q: %w", krcs.Spec.PromotionStrategyRef.Name, err)
	}

	template, sourceGVK, err := r.getTemplate(ctx, &krcs)
	if err != nil {
		return ctrl.Result{}, err
	}

	if err := r.validateTemplate(ctx, &krcs, &ps, template, sourceGVK); err != nil {
		return ctrl.Result{}, err
	}

	commitStatuses, transitioned, err := r.processEnvironments(ctx, &krcs, &ps, template, sourceGVK)
	if err != nil {
		return ctrl.Result{}, err
	}

	if err := r.pruneResources(ctx, &krcs, &ps, sourceGVK); err != nil {
		return ctrl.Result{}, err
	}

	if err := utils.CleanupOrphanedCommitStatuses(ctx, r.Client, r.Recorder, &krcs, commitStatuses); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to cleanup orphaned CommitStatus resources: %w", err)
	}

	utils.InheritNotReadyConditionFromObjects(&krcs, promoterConditions.CommitStatusesNotReady, commitStatuses...)

	utils.EnqueueChangeTransferPolicies(ctx, r.EnqueueCTP, &ps, transitioned, "resource phase transition")

	requeueDuration, err := settings.GetRequeueDuration[promoterv1alpha1.KubernetesResourceCommitStatusConfiguration](ctx, r.SettingsMgr)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get requeue duration: %w", err)
	}
	return ctrl.Result{RequeueAfter: requeueDuration}, nil
}

// getTemplate resolves spec.templateRef to the template object and the real GVK it stands for.
func (r *KubernetesResourceCommitStatusReconciler) getTemplate(ctx context.Context, krcs *promoterv1alpha1.KubernetesResourceCommitStatus) (*unstructured.Unstructured, schema.GroupVersionKind, error) {
	templateGVK, sourceGVK, err := resourcetemplate.SourceGVKForTemplateRef(krcs.Spec.TemplateRef)
	if err != nil {
		return nil, schema.GroupVersionKind{}, fmt.Errorf("invalid spec.templateRef: %w", err)
	}
	if _, ok := r.configured[sourceGVK]; !ok {
		return nil, schema.GroupVersionKind{}, fmt.Errorf("resource kind %s is not listed in ControllerConfiguration.spec.kubernetesResourceCommitStatus.resources", sourceGVK)
	}

	template := &unstructured.Unstructured{}
	template.SetGroupVersionKind(templateGVK)
	err = r.Get(ctx, client.ObjectKey{Namespace: krcs.Namespace, Name: krcs.Spec.TemplateRef.Name}, template)
	switch {
	case k8serrors.IsNotFound(err):
		return nil, schema.GroupVersionKind{}, fmt.Errorf("template %s %q not found in namespace %s: %w", templateGVK.Kind, krcs.Spec.TemplateRef.Name, krcs.Namespace, err)
	case meta.IsNoMatchError(err):
		return nil, schema.GroupVersionKind{}, fmt.Errorf("template kind %s is not installed; the wrapped template CRD has not been generated yet: %w", templateGVK, err)
	case err != nil:
		return nil, schema.GroupVersionKind{}, fmt.Errorf("failed to get template %s %q: %w", templateGVK.Kind, krcs.Spec.TemplateRef.Name, err)
	}
	return template, sourceGVK, nil
}

// templateValidationMessageMaxLength bounds the API server error stored in status.templateValidation.message.
const templateValidationMessageMaxLength = 2048

// validateTemplate dry-runs a create of the rendered template against the real kind with strict field
// validation once per template resourceVersion and records the outcome in status.templateValidation.
//
// Create and Apply already surface errors when a resource is created, but a template edited after the current
// SHA's resource exists (or after a terminal phase) would otherwise go unnoticed until the next SHA. The
// dry-run exercises the kind's native validation, defaulting, and admission, which the copied CRD schema
// cannot. Validation is skipped until some environment has a reported SHA to render for.
func (r *KubernetesResourceCommitStatusReconciler) validateTemplate(
	ctx context.Context,
	krcs *promoterv1alpha1.KubernetesResourceCommitStatus,
	ps *promoterv1alpha1.PromotionStrategy,
	template *unstructured.Unstructured,
	sourceGVK schema.GroupVersionKind,
) error {
	templateRef := krcs.Spec.TemplateRef
	resourceVersion := template.GetResourceVersion()
	if prev := krcs.Status.TemplateValidation; prev != nil && prev.ObservedResourceVersion == resourceVersion {
		if prev.Valid {
			return nil
		}
		return fmt.Errorf("template %s %q is invalid: %s", templateRef.Kind, templateRef.Name, prev.Message)
	}

	in, ok := r.firstRenderableEnvironment(krcs, ps, template, sourceGVK)
	if !ok {
		return nil
	}
	name := utils.KubeSafeUniqueNameWithMaxLength(in.resourceName()+"-dryrun", resourcetemplate.ResourceNameMaxLength)
	data := resourcetemplate.TemplateData{
		Branch:                         in.branch,
		Sha:                            in.sha,
		ShortSha:                       resourcetemplate.ShortSha(in.sha),
		ReportOn:                       krcs.Spec.ReportOn,
		Environment:                    in.envStatus,
		PromotionStrategy:              ps,
		KubernetesResourceCommitStatus: in.snapshot,
		Template:                       template.Object,
	}

	now := metav1.Now()
	record := func(valid bool, message string) {
		krcs.Status.TemplateValidation = &promoterv1alpha1.KubernetesResourceTemplateValidation{
			ObservedResourceVersion: resourceVersion,
			Valid:                   valid,
			Message:                 utils.TruncateString(message, templateValidationMessageMaxLength),
			LastValidationTime:      &now,
		}
	}

	rendered, err := r.buildObject(in, name, data)
	if err != nil {
		record(false, err.Error())
		return fmt.Errorf("template %s %q is invalid: %w", templateRef.Kind, templateRef.Name, err)
	}
	err = r.dryRunClient.Create(ctx, rendered, client.DryRunAll, client.FieldValidation(metav1.FieldValidationStrict))
	switch {
	case err == nil, k8serrors.IsAlreadyExists(err):
		record(true, "")
	case k8serrors.IsInvalid(err), k8serrors.IsBadRequest(err):
		// The API server rejected the rendered object: a template problem, remembered for this resourceVersion.
		record(false, err.Error())
		return fmt.Errorf("template %s %q is invalid: %w", templateRef.Kind, templateRef.Name, err)
	default:
		// Transport, RBAC, or webhook availability problems are not template problems; retry without
		// pinning the verdict to this resourceVersion.
		return fmt.Errorf("failed to dry-run template %s %q: %w", templateRef.Kind, templateRef.Name, err)
	}
	log.FromContext(ctx).Info("template validated with a server-side dry-run", "template", templateRef.Name, "resourceVersion", resourceVersion, "branch", in.branch)
	return nil
}

// firstRenderableEnvironment returns the input for the first applicable environment with a reported SHA.
func (r *KubernetesResourceCommitStatusReconciler) firstRenderableEnvironment(
	krcs *promoterv1alpha1.KubernetesResourceCommitStatus,
	ps *promoterv1alpha1.PromotionStrategy,
	template *unstructured.Unstructured,
	sourceGVK schema.GroupVersionKind,
) (environmentInput, bool) {
	statusByBranch := make(map[string]*promoterv1alpha1.EnvironmentStatus, len(ps.Status.Environments))
	for i := range ps.Status.Environments {
		statusByBranch[ps.Status.Environments[i].Branch] = &ps.Status.Environments[i]
	}
	for _, env := range utils.GetApplicableEnvironments(ps, krcs.Spec.Key, krcs.Spec.ReportOn) {
		envStatus := statusByBranch[env.Branch]
		if envStatus == nil {
			continue
		}
		sha := reportedSha(envStatus, krcs.Spec.ReportOn)
		if sha == "" {
			continue
		}
		return environmentInput{
			gate: krcs, snapshot: krcs.DeepCopy(), ps: ps, template: template, sourceGVK: sourceGVK,
			branch: env.Branch, envStatus: envStatus, sha: sha,
		}, true
	}
	return environmentInput{}, false
}

// processEnvironments reconciles every applicable environment and rebuilds krcs.Status.Environments. When an
// environment fails, the previous status entries of the environments not yet reached are kept.
func (r *KubernetesResourceCommitStatusReconciler) processEnvironments(
	ctx context.Context,
	krcs *promoterv1alpha1.KubernetesResourceCommitStatus,
	ps *promoterv1alpha1.PromotionStrategy,
	template *unstructured.Unstructured,
	sourceGVK schema.GroupVersionKind,
) ([]*promoterv1alpha1.CommitStatus, []string, error) {
	snapshot := krcs.DeepCopy()
	previous := make(map[string]promoterv1alpha1.KubernetesResourceCommitStatusEnvironmentStatus, len(krcs.Status.Environments))
	for _, e := range krcs.Status.Environments {
		previous[e.Branch] = e
	}
	statusByBranch := make(map[string]*promoterv1alpha1.EnvironmentStatus, len(ps.Status.Environments))
	for i := range ps.Status.Environments {
		statusByBranch[ps.Status.Environments[i].Branch] = &ps.Status.Environments[i]
	}

	applicable := utils.GetApplicableEnvironments(ps, krcs.Spec.Key, krcs.Spec.ReportOn)
	newStatus := make([]promoterv1alpha1.KubernetesResourceCommitStatusEnvironmentStatus, 0, len(applicable))
	commitStatuses := make([]*promoterv1alpha1.CommitStatus, 0, len(applicable))
	var transitioned []string

	for i, env := range applicable {
		envStatus := statusByBranch[env.Branch]
		sha := ""
		if envStatus != nil {
			sha = reportedSha(envStatus, krcs.Spec.ReportOn)
		}
		prev, hasPrev := previous[env.Branch]
		if sha == "" {
			// The PromotionStrategy has not hydrated this environment yet; keep the last report.
			if hasPrev {
				newStatus = append(newStatus, prev)
			}
			continue
		}

		var prevPtr *promoterv1alpha1.KubernetesResourceCommitStatusEnvironmentStatus
		if hasPrev {
			prevPtr = &prev
		}
		entry, cs, err := r.reconcileEnvironment(ctx, environmentInput{
			gate: krcs, snapshot: snapshot, ps: ps, template: template, sourceGVK: sourceGVK,
			branch: env.Branch, envStatus: envStatus, sha: sha, previous: prevPtr,
		})
		if err != nil {
			// Preserve the previous reports of the environments we did not reach.
			for _, rest := range applicable[i:] {
				if p, ok := previous[rest.Branch]; ok {
					newStatus = append(newStatus, p)
				}
			}
			krcs.Status.Environments = newStatus
			return nil, nil, fmt.Errorf("environment %s: %w", env.Branch, err)
		}
		newStatus = append(newStatus, entry)
		commitStatuses = append(commitStatuses, cs)

		emitCommitStatusPhaseChangedEvent(r.Recorder, krcs, krcs.Spec.Key, env.Branch, string(prev.Phase), string(entry.Phase))
		if prev.Phase != promoterv1alpha1.CommitPhaseSuccess && entry.Phase == promoterv1alpha1.CommitPhaseSuccess {
			transitioned = append(transitioned, env.Branch)
		}
	}
	krcs.Status.Environments = newStatus
	return commitStatuses, transitioned, nil
}

func reportedSha(envStatus *promoterv1alpha1.EnvironmentStatus, reportOn string) string {
	if reportOn == constants.CommitRefActive {
		return envStatus.Active.Hydrated.Sha
	}
	return envStatus.Proposed.Hydrated.Sha
}

// environmentInput bundles the per-environment reconcile inputs.
type environmentInput struct {
	gate      *promoterv1alpha1.KubernetesResourceCommitStatus
	snapshot  *promoterv1alpha1.KubernetesResourceCommitStatus
	ps        *promoterv1alpha1.PromotionStrategy
	template  *unstructured.Unstructured
	envStatus *promoterv1alpha1.EnvironmentStatus
	previous  *promoterv1alpha1.KubernetesResourceCommitStatusEnvironmentStatus
	sourceGVK schema.GroupVersionKind
	branch    string
	sha       string
}

func (in environmentInput) mode() promoterv1alpha1.KubernetesResourceLifecycleMode {
	if in.gate.Spec.Lifecycle.Mode == promoterv1alpha1.KubernetesResourceLifecycleInPlace {
		return promoterv1alpha1.KubernetesResourceLifecycleInPlace
	}
	return promoterv1alpha1.KubernetesResourceLifecyclePerSha
}

func (in environmentInput) resourceName() string {
	if in.mode() == promoterv1alpha1.KubernetesResourceLifecycleInPlace {
		return resourcetemplate.InPlaceResourceName(in.gate.Name, in.branch)
	}
	return resourcetemplate.PerShaResourceName(in.gate.Name, in.branch, in.sha)
}

// isTerminalForSha reports whether the previous report already reached a terminal phase for the current SHA.
func (in environmentInput) isTerminalForSha() bool {
	if in.previous == nil || in.previous.ReportedSha != in.sha {
		return false
	}
	return in.previous.Phase == promoterv1alpha1.CommitPhaseSuccess || in.previous.Phase == promoterv1alpha1.CommitPhaseFailure
}

// reconcileEnvironment ensures the real resource exists for the environment (or re-applies it in InPlace mode),
// evaluates the phase expression against the live object, and upserts the child CommitStatus.
func (r *KubernetesResourceCommitStatusReconciler) reconcileEnvironment(ctx context.Context, in environmentInput) (promoterv1alpha1.KubernetesResourceCommitStatusEnvironmentStatus, *promoterv1alpha1.CommitStatus, error) {
	logger := log.FromContext(ctx).WithValues("branch", in.branch, "sha", in.sha)
	name := in.resourceName()
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(in.sourceGVK)
	err := r.Get(ctx, client.ObjectKey{Namespace: in.gate.Namespace, Name: name}, live)
	exists := err == nil
	if err != nil && !k8serrors.IsNotFound(err) {
		return promoterv1alpha1.KubernetesResourceCommitStatusEnvironmentStatus{}, nil, fmt.Errorf("failed to get %s %q: %w", in.sourceGVK.Kind, name, err)
	}

	// Terminal-phase rule: once a SHA reached success or failure, a resource that disappeared afterwards
	// (for example a Job removed by ttlSecondsAfterFinished) must not be recreated, or the gate would loop.
	if !exists && in.mode() == promoterv1alpha1.KubernetesResourceLifecyclePerSha && in.isTerminalForSha() {
		logger.Info("resource is gone but the SHA already reached a terminal phase; keeping the previous report", "resource", name, "phase", in.previous.Phase)
		var entry promoterv1alpha1.KubernetesResourceCommitStatusEnvironmentStatus
		in.previous.DeepCopyInto(&entry)
		cs, err := r.upsertCommitStatus(ctx, in, entry.GateEnvironmentCommitStatus)
		if err != nil {
			return promoterv1alpha1.KubernetesResourceCommitStatusEnvironmentStatus{}, nil, err
		}
		return entry, cs, nil
	}

	templateData := resourcetemplate.TemplateData{
		Branch:                         in.branch,
		Sha:                            in.sha,
		ShortSha:                       resourcetemplate.ShortSha(in.sha),
		ReportOn:                       in.gate.Spec.ReportOn,
		Environment:                    in.envStatus,
		PromotionStrategy:              in.ps,
		KubernetesResourceCommitStatus: in.snapshot,
		Template:                       in.template.Object,
	}

	switch {
	case in.mode() == promoterv1alpha1.KubernetesResourceLifecycleInPlace:
		// Always re-apply so template changes and SHA changes propagate. Keep the original created-at
		// annotation so the apply is a no-op when nothing else changed (a new timestamp on every reconcile
		// would make the resource change, fire the owner watch, and loop).
		createdAt := time.Now()
		if exists {
			createdAt = resourcetemplate.ResourceCreationTime(live)
		}
		desired, err := r.buildObjectAt(in, name, templateData, createdAt)
		if err != nil {
			return promoterv1alpha1.KubernetesResourceCommitStatusEnvironmentStatus{}, nil, err
		}
		// Server-Side Apply of the rendered template. The unstructured object was built from the template, not
		// from a typed API object, so zero values are explicit and ApplyConfigurationFromUnstructured is safe.
		if err := r.Apply(ctx, client.ApplyConfigurationFromUnstructured(desired), client.FieldOwner(constants.KubernetesResourceCommitStatusControllerFieldOwner), client.ForceOwnership); err != nil {
			return promoterv1alpha1.KubernetesResourceCommitStatusEnvironmentStatus{}, nil, fmt.Errorf("failed to apply %s %q: %w", in.sourceGVK.Kind, name, err)
		}
		if !exists {
			r.Recorder.Eventf(in.gate, nil, "Normal", constants.KubernetesResourceCreatedReason, "CreatingResource",
				constants.KubernetesResourceCreatedMessage, in.sourceGVK.Kind, name, in.branch, in.sha)
		}
		live = desired
	case !exists:
		desired, err := r.buildObject(in, name, templateData)
		if err != nil {
			return promoterv1alpha1.KubernetesResourceCommitStatusEnvironmentStatus{}, nil, err
		}
		if err := r.Create(ctx, desired); err != nil && !k8serrors.IsAlreadyExists(err) {
			return promoterv1alpha1.KubernetesResourceCommitStatusEnvironmentStatus{}, nil, fmt.Errorf("failed to create %s %q: %w", in.sourceGVK.Kind, name, err)
		}
		logger.Info("created resource from template", "kind", in.sourceGVK.Kind, "resource", name)
		r.Recorder.Eventf(in.gate, nil, "Normal", constants.KubernetesResourceCreatedReason, "CreatingResource",
			constants.KubernetesResourceCreatedMessage, in.sourceGVK.Kind, name, in.branch, in.sha)
		live = desired
	default:
		// PerSha and the resource already exists: it is immutable from our side, evaluate it as is.
	}

	result, err := r.evaluatePhase(in, live, templateData)
	if err != nil {
		return promoterv1alpha1.KubernetesResourceCommitStatusEnvironmentStatus{}, nil, err
	}

	report, err := r.buildReport(in, name, live, result, templateData)
	if err != nil {
		return promoterv1alpha1.KubernetesResourceCommitStatusEnvironmentStatus{}, nil, err
	}
	cs, err := r.upsertCommitStatus(ctx, in, report)
	if err != nil {
		return promoterv1alpha1.KubernetesResourceCommitStatusEnvironmentStatus{}, nil, err
	}
	now := metav1.Now()
	return promoterv1alpha1.KubernetesResourceCommitStatusEnvironmentStatus{
		Branch:                      in.branch,
		GateEnvironmentCommitStatus: report,
		Resource: &promoterv1alpha1.KubernetesResourceReference{
			APIVersion: in.sourceGVK.GroupVersion().String(),
			Kind:       in.sourceGVK.Kind,
			Name:       name,
		},
		LastEvaluationTime: &now,
	}, cs, nil
}

func (r *KubernetesResourceCommitStatusReconciler) buildObject(in environmentInput, name string, data resourcetemplate.TemplateData) (*unstructured.Unstructured, error) {
	return r.buildObjectAt(in, name, data, time.Now())
}

// buildObjectAt renders the real resource with the given creation time stamped in the created-at annotation.
func (r *KubernetesResourceCommitStatusReconciler) buildObjectAt(in environmentInput, name string, data resourcetemplate.TemplateData, createdAt time.Time) (*unstructured.Unstructured, error) {
	gvk := promoterv1alpha1.GroupVersion.WithKind(reflect.TypeFor[promoterv1alpha1.KubernetesResourceCommitStatus]().Name())
	obj, err := resourcetemplate.BuildObject(resourcetemplate.BuildParams{
		Template:    in.template,
		SourceGVK:   in.sourceGVK,
		Name:        name,
		Namespace:   in.gate.Namespace,
		Labels:      resourcetemplate.ResourceLabels(in.gate, in.branch, in.sha),
		Annotations: resourcetemplate.ResourceAnnotations(createdAt),
		Owner: metav1.OwnerReference{
			APIVersion:         gvk.GroupVersion().String(),
			Kind:               gvk.Kind,
			Name:               in.gate.Name,
			UID:                in.gate.UID,
			Controller:         new(true),
			BlockOwnerDeletion: new(true),
		},
		Data: data,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to render template %s %q: %w", in.gate.Spec.TemplateRef.Kind, in.gate.Spec.TemplateRef.Name, err)
	}
	return obj, nil
}

func (r *KubernetesResourceCommitStatusReconciler) evaluatePhase(in environmentInput, live *unstructured.Unstructured, data resourcetemplate.TemplateData) (resourcetemplate.PhaseResult, error) {
	env := map[string]any{
		"Resource":                       live.Object,
		"Branch":                         in.branch,
		"Sha":                            in.sha,
		"ReportOn":                       in.gate.Spec.ReportOn,
		"Environment":                    data.Environment,
		"PromotionStrategy":              in.ps,
		"KubernetesResourceCommitStatus": in.snapshot,
		"Template":                       in.template.Object,
	}
	result, err := resourcetemplate.EvaluatePhaseExpression(r.exprCache, in.gate.Spec.Phase.Expression, env)
	if err != nil {
		return resourcetemplate.PhaseResult{}, fmt.Errorf("failed to evaluate phase for %s %q: %w", in.sourceGVK.Kind, live.GetName(), err)
	}
	return result, nil
}

// buildReport renders the description and URL for the CommitStatus from the templates, the expression result,
// or the built-in defaults.
func (r *KubernetesResourceCommitStatusReconciler) buildReport(in environmentInput, name string, live *unstructured.Unstructured, result resourcetemplate.PhaseResult, data resourcetemplate.TemplateData) (promoterv1alpha1.GateEnvironmentCommitStatus, error) {
	data.Phase = result.Phase
	data.ResourceName = name
	data.ResourceKind = in.sourceGVK.Kind
	data.Resource = live.Object
	data.ExpressionDescription = result.Description

	description := result.Description
	if in.gate.Spec.DescriptionTemplate != "" {
		rendered, err := utils.RenderStringTemplate(in.gate.Spec.DescriptionTemplate, data)
		if err != nil {
			return promoterv1alpha1.GateEnvironmentCommitStatus{}, fmt.Errorf("failed to render description template: %w", err)
		}
		description = rendered
	}
	if description == "" {
		description = defaultDescription(in.sourceGVK.Kind, name, result.Phase)
	}

	url := result.URL
	if in.gate.Spec.UrlTemplate != "" {
		rendered, err := utils.RenderStringTemplate(in.gate.Spec.UrlTemplate, data)
		if err != nil {
			return promoterv1alpha1.GateEnvironmentCommitStatus{}, fmt.Errorf("failed to render URL template: %w", err)
		}
		url = rendered
	}

	return promoterv1alpha1.GateEnvironmentCommitStatus{
		Phase:       result.Phase,
		Description: description,
		Url:         url,
		ReportedSha: in.sha,
	}, nil
}

func defaultDescription(kind, name string, phase promoterv1alpha1.CommitStatusPhase) string {
	switch phase {
	case promoterv1alpha1.CommitPhaseSuccess:
		return fmt.Sprintf("%s %s reports success", kind, name)
	case promoterv1alpha1.CommitPhaseFailure:
		return fmt.Sprintf("%s %s reports failure", kind, name)
	default:
		return fmt.Sprintf("Waiting for %s %s", kind, name)
	}
}

// upsertCommitStatus creates or updates the CommitStatus that reports this gate's result for the environment.
func (r *KubernetesResourceCommitStatusReconciler) upsertCommitStatus(ctx context.Context, in environmentInput, report promoterv1alpha1.GateEnvironmentCommitStatus) (*promoterv1alpha1.CommitStatus, error) {
	gvk := promoterv1alpha1.GroupVersion.WithKind(reflect.TypeFor[promoterv1alpha1.KubernetesResourceCommitStatus]().Name())
	commitStatusName := utils.CommitStatusResourceName(ctx, in.gate, in.branch)

	spec := acv1alpha1.CommitStatusSpec().
		WithRepositoryReference(acv1alpha1.ObjectReference().WithName(in.ps.Spec.RepositoryReference.Name)).
		WithName(in.gate.Spec.Key + "/" + in.branch).
		WithDescription(report.Description).
		WithPhase(report.Phase).
		WithSha(report.ReportedSha)
	if in.gate.Spec.PublishTo != nil {
		spec = spec.WithPublishTo(*in.gate.Spec.PublishTo)
	}
	if report.Url != "" {
		spec = spec.WithUrl(report.Url)
	}

	apply := acv1alpha1.CommitStatus(commitStatusName, in.gate.Namespace).
		WithLabels(utils.CommitStatusStandardLabels(in.gate, in.branch, in.gate.Spec.Key)).
		WithOwnerReferences(acmetav1.OwnerReference().
			WithAPIVersion(gvk.GroupVersion().String()).
			WithKind(gvk.Kind).
			WithName(in.gate.Name).
			WithUID(in.gate.UID).
			WithController(true).
			WithBlockOwnerDeletion(true)).
		WithSpec(spec)

	cs := &promoterv1alpha1.CommitStatus{}
	cs.Name = commitStatusName
	cs.Namespace = in.gate.Namespace
	if err := r.Patch(ctx, cs, utils.ApplyPatch{ApplyConfig: apply}, client.FieldOwner(constants.KubernetesResourceCommitStatusControllerFieldOwner), client.ForceOwnership); err != nil {
		return nil, fmt.Errorf("failed to apply CommitStatus: %w", err)
	}
	return cs, nil
}

// pruneResources deletes created resources whose environment is no longer gated and, in PerSha mode, older
// per-SHA resources beyond spec.lifecycle.historyLimit. The resource named in each status entry is always kept.
func (r *KubernetesResourceCommitStatusReconciler) pruneResources(ctx context.Context, krcs *promoterv1alpha1.KubernetesResourceCommitStatus, ps *promoterv1alpha1.PromotionStrategy, sourceGVK schema.GroupVersionKind) error {
	logger := log.FromContext(ctx)
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(sourceGVK.GroupVersion().WithKind(sourceGVK.Kind + "List"))
	if err := r.List(ctx, list, client.InNamespace(krcs.Namespace), client.MatchingLabels{
		utils.CommitStatusGateLabelKeyForParent(krcs): utils.KubeSafeLabel(krcs.Name),
	}); err != nil {
		return fmt.Errorf("failed to list %s resources for pruning: %w", sourceGVK.Kind, err)
	}

	applicable := map[string]bool{}
	for _, env := range utils.GetApplicableEnvironments(ps, krcs.Spec.Key, krcs.Spec.ReportOn) {
		applicable[utils.KubeSafeLabel(env.Branch)] = true
	}
	current := map[string]bool{}
	for _, e := range krcs.Status.Environments {
		if e.Resource != nil {
			current[e.Resource.Name] = true
		}
	}
	historyLimit := 1
	if krcs.Spec.Lifecycle.HistoryLimit != nil {
		historyLimit = int(*krcs.Spec.Lifecycle.HistoryLimit)
	}
	perSha := krcs.Spec.Lifecycle.Mode != promoterv1alpha1.KubernetesResourceLifecycleInPlace

	byEnv := map[string][]unstructured.Unstructured{}
	for _, item := range list.Items {
		if !metav1.IsControlledBy(&item, krcs) {
			continue
		}
		envLabel := item.GetLabels()[promoterv1alpha1.EnvironmentLabel]
		if !applicable[envLabel] {
			if err := r.deleteResource(ctx, krcs, &item, "environment is no longer gated"); err != nil {
				return err
			}
			continue
		}
		byEnv[envLabel] = append(byEnv[envLabel], item)
	}
	if !perSha {
		return nil
	}

	for env, items := range byEnv {
		// Newest first; the current resource always sorts first so it is never pruned. The created-at
		// annotation breaks ties that metadata.creationTimestamp (second granularity) cannot.
		slices.SortStableFunc(items, func(a, b unstructured.Unstructured) int {
			ca, cb := current[a.GetName()], current[b.GetName()]
			switch {
			case ca && !cb:
				return -1
			case cb && !ca:
				return 1
			default:
				return resourcetemplate.ResourceCreationTime(&b).Compare(resourcetemplate.ResourceCreationTime(&a))
			}
		})
		for i := historyLimit; i < len(items); i++ {
			if current[items[i].GetName()] {
				continue
			}
			logger.Info("pruning resource beyond history limit", "environment", env, "resource", items[i].GetName(), "historyLimit", historyLimit)
			if err := r.deleteResource(ctx, krcs, &items[i], fmt.Sprintf("exceeds historyLimit %d", historyLimit)); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *KubernetesResourceCommitStatusReconciler) deleteResource(ctx context.Context, krcs *promoterv1alpha1.KubernetesResourceCommitStatus, obj *unstructured.Unstructured, reason string) error {
	if err := r.Delete(ctx, obj, client.PropagationPolicy(metav1.DeletePropagationBackground)); err != nil && !k8serrors.IsNotFound(err) {
		return fmt.Errorf("failed to delete %s %q: %w", obj.GetKind(), obj.GetName(), err)
	}
	r.Recorder.Eventf(krcs, nil, "Normal", constants.KubernetesResourcePrunedReason, "PruningResource",
		constants.KubernetesResourcePrunedMessage, obj.GetKind(), obj.GetName(), reason)
	return nil
}

// SetupWithManager registers the controller: it watches KubernetesResourceCommitStatus, PromotionStrategy,
// every configured real kind (enqueuing the owning gate) and every wrapped template kind (enqueuing gates that
// reference the template). Configured kinds that are not served by the API server are skipped with an error log.
func (r *KubernetesResourceCommitStatusReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	logger := mgr.GetLogger().WithName("kubernetesresourcecommitstatus-setup")
	r.exprCache = exprcache.New(exprcache.DefaultMaxEntries)
	if r.dryRunClient == nil {
		dryRunClient, err := client.New(mgr.GetConfig(), client.Options{Scheme: mgr.GetScheme(), Mapper: mgr.GetRESTMapper()})
		if err != nil {
			return fmt.Errorf("failed to create dry-run client: %w", err)
		}
		r.dryRunClient = dryRunClient
	}

	resources, err := r.SettingsMgr.GetKubernetesResourceCommitStatusResourcesDirect(ctx)
	if err != nil {
		return fmt.Errorf("failed to get KubernetesResourceCommitStatus resources: %w", err)
	}
	rateLimiter, err := settings.GetRateLimiterDirect[promoterv1alpha1.KubernetesResourceCommitStatusConfiguration, ctrl.Request](ctx, r.SettingsMgr)
	if err != nil {
		return fmt.Errorf("failed to get KubernetesResourceCommitStatus rate limiter: %w", err)
	}
	maxConcurrentReconciles, err := settings.GetMaxConcurrentReconcilesDirect[promoterv1alpha1.KubernetesResourceCommitStatusConfiguration](ctx, r.SettingsMgr)
	if err != nil {
		return fmt.Errorf("failed to get KubernetesResourceCommitStatus max concurrent reconciles: %w", err)
	}

	if err := mgr.GetFieldIndexer().IndexField(ctx, &promoterv1alpha1.KubernetesResourceCommitStatus{}, KubernetesResourceTemplateRefField,
		func(rawObj client.Object) []string {
			krcs, ok := rawObj.(*promoterv1alpha1.KubernetesResourceCommitStatus)
			if !ok || krcs.Spec.TemplateRef.Name == "" {
				return nil
			}
			return []string{krcs.Spec.TemplateRef.Name}
		}); err != nil {
		return fmt.Errorf("failed to set field index %s: %w", KubernetesResourceTemplateRefField, err)
	}

	b := ctrl.NewControllerManagedBy(mgr).
		For(&promoterv1alpha1.KubernetesResourceCommitStatus{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&promoterv1alpha1.PromotionStrategy{}, CommitStatusGatePromotionStrategyWatchHandler[promoterv1alpha1.KubernetesResourceCommitStatusList](r.Client),
			builder.WithPredicates(kubernetesResourceCommitStatusPromotionStrategyPredicate())).
		// The gate inherits a Ready=False/Unknown condition from its CommitStatuses (InheritNotReadyConditionFromObjects).
		// Without this watch it would keep that condition until the next periodic requeue even after the
		// CommitStatus controller recovered, for example from a transient status-apply failure.
		Owns(&promoterv1alpha1.CommitStatus{}, builder.WithPredicates(commitStatusReadyChanged()))

	r.configured = make(map[schema.GroupVersionKind]struct{}, len(resources))
	mapper := mgr.GetRESTMapper()
	for _, res := range resources {
		gvk := resourcetemplate.GVKOf(res)
		mapping, err := mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
		if err != nil {
			logger.Error(err, "configured resource kind is not served by the API server; gates referencing it will fail", "gvk", gvk.String())
			continue
		}
		if mapping.Scope.Name() != meta.RESTScopeNameNamespace {
			logger.Error(nil, "configured resource kind is cluster-scoped and cannot be used as a template; skipping", "gvk", gvk.String())
			continue
		}
		r.configured[gvk] = struct{}{}

		realKind := &unstructured.Unstructured{}
		realKind.SetGroupVersionKind(gvk)
		b = b.Watches(realKind, handler.EnqueueRequestForOwner(mgr.GetScheme(), mapper, &promoterv1alpha1.KubernetesResourceCommitStatus{}, handler.OnlyControllerOwner()))

		templateGVK := resourcetemplate.TemplateGVKFor(gvk)
		if err := waitForRESTMapping(ctx, mapper, templateGVK); err != nil {
			logger.Error(err, "wrapped template kind is not installed; template changes will not trigger reconciles until restart", "gvk", templateGVK.String())
			continue
		}
		template := &unstructured.Unstructured{}
		template.SetGroupVersionKind(templateGVK)
		b = b.Watches(template, handler.EnqueueRequestsFromMapFunc(r.enqueueForTemplate))
		logger.Info("watching resource kind and its wrapped template kind", "gvk", gvk.String(), "templateGVK", templateGVK.String())
	}

	if err := b.WithOptions(controller.Options{MaxConcurrentReconciles: maxConcurrentReconciles, RateLimiter: rateLimiter}).
		Named("kubernetesresourcecommitstatus").
		Complete(r); err != nil {
		return fmt.Errorf("failed to create controller: %w", err)
	}
	return nil
}

// kubernetesResourceCommitStatusPromotionStrategyPredicate drops PromotionStrategy updates the gate does not read:
// those that change neither the spec (generation) nor status.environments. The gate reads the proposed or active
// hydrated SHA of every applicable environment (depending on reportOn) and hands the whole PromotionStrategy to
// the template, so any environment status change passes.
func kubernetesResourceCommitStatusPromotionStrategyPredicate() predicate.Funcs {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldPS, okOld := e.ObjectOld.(*promoterv1alpha1.PromotionStrategy)
			newPS, okNew := e.ObjectNew.(*promoterv1alpha1.PromotionStrategy)
			if !okOld || !okNew || oldPS.Generation != newPS.Generation {
				return true
			}
			return !equality.Semantic.DeepEqual(oldPS.Status.Environments, newPS.Status.Environments)
		},
	}
}

// commitStatusReadyChanged enqueues the owning gate when an owned CommitStatus is deleted (so it is recreated) or
// when its Ready condition changes. Creates are the gate's own writes and spec-only updates do not affect the
// inherited condition, so neither triggers a reconcile.
func commitStatusReadyChanged() predicate.Funcs {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldCS, okOld := e.ObjectOld.(*promoterv1alpha1.CommitStatus)
			newCS, okNew := e.ObjectNew.(*promoterv1alpha1.CommitStatus)
			if !okOld || !okNew {
				return false
			}
			oldReady := meta.FindStatusCondition(oldCS.Status.Conditions, string(promoterConditions.Ready))
			newReady := meta.FindStatusCondition(newCS.Status.Conditions, string(promoterConditions.Ready))
			switch {
			case oldReady == nil && newReady == nil:
				return false
			case oldReady == nil || newReady == nil:
				return true
			}
			return oldReady.Status != newReady.Status || oldReady.Reason != newReady.Reason ||
				oldReady.Message != newReady.Message || oldReady.ObservedGeneration != newReady.ObservedGeneration
		},
	}
}

// templateMappingWait bounds how long SetupWithManager retries the RESTMapper lookup of a wrapped template kind.
// The CRD generator waits for the CRD to be served, but discovery caches can lag by a few seconds.
const templateMappingWait = 15 * time.Second

// waitForRESTMapping retries mapper.RESTMapping while it reports no match, up to templateMappingWait.
func waitForRESTMapping(ctx context.Context, mapper meta.RESTMapper, gvk schema.GroupVersionKind) error {
	var lastErr error
	err := wait.PollUntilContextTimeout(ctx, time.Second, templateMappingWait, true, func(context.Context) (bool, error) {
		_, lastErr = mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
		if lastErr == nil {
			return true, nil
		}
		if meta.IsNoMatchError(lastErr) {
			return false, nil
		}
		return false, fmt.Errorf("REST mapping for %s: %w", gvk, lastErr)
	})
	if err == nil {
		return nil
	}
	if lastErr != nil {
		return fmt.Errorf("REST mapping for %s not available after %s: %w", gvk, templateMappingWait, lastErr)
	}
	return fmt.Errorf("REST mapping for %s: %w", gvk, err)
}

// enqueueForTemplate returns reconcile requests for every gate in the template's namespace that references it.
func (r *KubernetesResourceCommitStatusReconciler) enqueueForTemplate(ctx context.Context, obj client.Object) []ctrl.Request {
	var list promoterv1alpha1.KubernetesResourceCommitStatusList
	if err := r.List(ctx, &list, client.InNamespace(obj.GetNamespace()), client.MatchingFields{KubernetesResourceTemplateRefField: obj.GetName()}); err != nil {
		log.FromContext(ctx).Error(err, "failed to list KubernetesResourceCommitStatus resources for template watch")
		return nil
	}
	apiVersion, kind := obj.GetObjectKind().GroupVersionKind().ToAPIVersionAndKind()
	requests := make([]ctrl.Request, 0, len(list.Items))
	for i := range list.Items {
		ref := list.Items[i].Spec.TemplateRef
		if ref.APIVersion != apiVersion || ref.Kind != kind {
			continue
		}
		requests = append(requests, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(&list.Items[i])})
	}
	log.FromContext(ctx).V(1).Info("template changed; enqueuing referencing gates",
		"template", client.ObjectKeyFromObject(obj).String(), "apiVersion", apiVersion, "kind", kind, "candidates", len(list.Items), "enqueued", len(requests))
	return requests
}
