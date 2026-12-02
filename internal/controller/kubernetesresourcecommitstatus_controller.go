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
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"
	acmetav1 "k8s.io/client-go/applyconfigurations/meta/v1"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	acv1alpha1 "github.com/argoproj-labs/gitops-promoter/applyconfiguration/api/v1alpha1"
	promotercache "github.com/argoproj-labs/gitops-promoter/internal/cache"
	"github.com/argoproj-labs/gitops-promoter/internal/metrics"
	"github.com/argoproj-labs/gitops-promoter/internal/resourcetemplate"
	"github.com/argoproj-labs/gitops-promoter/internal/resourcewatch"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
	promoterConditions "github.com/argoproj-labs/gitops-promoter/internal/types/conditions"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

// KubernetesResourceCommitStatusReconciler reconciles KubernetesResourceCommitStatus resources: for every
// applicable PromotionStrategy environment it instantiates the real resource from spec.template,
// evaluates spec.phase.expression against the live resource, and upserts the child CommitStatus.
type KubernetesResourceCommitStatusReconciler struct {
	client.Client
	Recorder    events.EventRecorder
	Scheme      *runtime.Scheme
	SettingsMgr *settings.Manager
	EnqueueCTP  CTPEnqueueFunc

	compiler *resourcetemplate.Compiler
	// directClient is an uncached client, acting as ResourceServiceAccount, for everything the controller does
	// to the kinds gates create apart from the reads served by watches. The manager client must not touch
	// those kinds: it acts as the controller itself, and its read-your-writes
	// consistency starts a cluster-wide informer for the kind on the first write and blocks until it syncs,
	// which needs cluster-wide RBAC the controller is not expected to have.
	directClient client.Client
	// watches runs the watches on the kinds gates create: one cluster-wide watch for a kind the controller may
	// list and watch everywhere, otherwise a watch per namespace, started when a gate first needs it.
	watches *resourcewatch.Registry[types.NamespacedName]
	mapper  meta.RESTMapper

	// ControllerNamespace and ResourceServiceAccount name the ServiceAccount the controller acts as for
	// everything it does to the resources gates create: reading, watching, creating, patching, and deleting
	// them. The controller's own permissions exist for its own work (it can create CommitStatuses and
	// PullRequests, for example) and must not be reachable from a template, so access to created kinds is
	// granted to this ServiceAccount instead, and the controller is only allowed to impersonate it.
	ControllerNamespace    string
	ResourceServiceAccount string
}

// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=kubernetesresourcecommitstatuses,verbs=get;list;watch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=kubernetesresourcecommitstatuses/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=kubernetesresourcecommitstatuses/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=commitstatuses,verbs=get;list;watch;patch;create;delete
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=promotionstrategies,verbs=get;list;watch

// Reconcile fetches the KubernetesResourceCommitStatus and its PromotionStrategy, parses the template, processes each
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
			r.watches.Release(req.NamespacedName)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to get KubernetesResourceCommitStatus %q: %w", req.Name, err)
	}

	// Remove any existing Ready condition. We want to start fresh.
	previousReady = utils.RemoveReadyCondition(&krcs)

	if deleting, err := r.handleFinalizer(ctx, &krcs); err != nil || deleting {
		return ctrl.Result{}, err
	}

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

	template, sourceGVK, err := r.parseTemplate(ctx, &krcs)
	if err != nil {
		return ctrl.Result{}, err
	}

	namespaceMeta, err := r.getNamespaceMetadata(ctx, krcs.Namespace)
	if err != nil {
		return ctrl.Result{}, err
	}

	// A gate creates one kind at a time; drop the watch of a kind its template no longer names.
	target := resourcewatch.Target{GVK: sourceGVK, Namespace: krcs.Namespace}
	r.watches.Retain(req.NamespacedName, target)
	resources, err := r.watches.Acquire(ctx, req.NamespacedName, target, resourcewatch.WithPredicate(eventsFor(&krcs)))
	if err != nil {
		return ctrl.Result{}, r.withRBACHint(err, sourceGVK, krcs.Namespace)
	}

	commitStatuses, transitioned, requeueSoon, err := r.processEnvironments(ctx, &krcs, &ps, resources, template, sourceGVK, namespaceMeta)
	// An invalid template for some environments is reported as Ready=False, but the other environments, pruning,
	// and CommitStatus cleanup still run with what was reconciled.
	var templateErr *templateInvalidError
	if err != nil && !errors.As(err, &templateErr) {
		return ctrl.Result{}, err
	}

	if err := r.pruneResources(ctx, &krcs, &ps, resources, sourceGVK); err != nil {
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
	if requeueSoon {
		// A resource reached a terminal phase this reconcile; its finalizer is released on the next pass, once the
		// deferred status write has recorded that phase.
		requeueDuration = min(requeueDuration, time.Second)
	}
	if templateErr != nil {
		return ctrl.Result{}, templateErr
	}
	return ctrl.Result{RequeueAfter: requeueDuration}, nil
}

// templateInvalidError reports environments whose rendering of the template the API server rejected in a dry-run.
type templateInvalidError struct {
	messages []string
}

func (e *templateInvalidError) Error() string {
	return strings.Join(e.messages, "; ")
}

// templateValidationMessageMaxLength bounds the API server error stored in status.
const templateValidationMessageMaxLength = 2048

// validateTemplate dry-runs a create of the template rendered for the environment, once per gate generation, and
// returns the verdict (the previous one when the generation was already validated). The dry-run exercises the
// kind's native validation, defaulting, CEL rules, and admission, which neither the schema nor the static checks
// can see, and it is the only timely signal for a template edited after the current SHA's resource exists or
// reached a terminal phase. Transient failures (transport, RBAC) return an error and leave no verdict.
func (r *KubernetesResourceCommitStatusReconciler) validateTemplate(ctx context.Context, in environmentInput, data resourcetemplate.TemplateData) (*promoterv1alpha1.KubernetesResourceTemplateValidation, error) {
	if in.previous != nil && in.previous.TemplateValidation != nil && in.previous.TemplateValidation.ObservedGeneration == in.gate.Generation {
		return in.previous.TemplateValidation, nil
	}
	logger := log.FromContext(ctx).WithValues("branch", in.branch)
	now := metav1.Now()
	verdict := func(valid bool, message string) *promoterv1alpha1.KubernetesResourceTemplateValidation {
		return &promoterv1alpha1.KubernetesResourceTemplateValidation{
			ObservedGeneration: in.gate.Generation,
			Valid:              valid,
			Message:            utils.TruncateString(message, templateValidationMessageMaxLength),
			LastValidationTime: &now,
		}
	}
	invalid := func(message string) *promoterv1alpha1.KubernetesResourceTemplateValidation {
		r.Recorder.Eventf(in.gate, nil, "Warning", constants.KubernetesResourceTemplateInvalidReason, "ValidatingTemplate",
			constants.KubernetesResourceTemplateInvalidMessage, in.sourceGVK.Kind, in.branch, message)
		return verdict(false, message)
	}

	name := utils.KubeSafeUniqueNameWithMaxLength(in.resourceName()+"-dryrun", resourcetemplate.ResourceNameMaxLength)
	rendered, err := r.buildObject(in, name, data, time.Now())
	if err != nil {
		return invalid(err.Error()), nil
	}
	err = r.directClient.Create(ctx, rendered, client.DryRunAll, client.FieldValidation(metav1.FieldValidationStrict))
	switch {
	case err == nil, k8serrors.IsAlreadyExists(err):
		logger.Info("template validated with a server-side dry-run", "kind", in.sourceGVK.Kind, "generation", in.gate.Generation)
		return verdict(true, ""), nil
	case strings.Contains(err.Error(), "does not support dry run"):
		// An admission webhook on the kind refuses dry-run requests; validation is unavailable rather than failed.
		logger.Info("template dry-run skipped: an admission webhook on the kind does not support dry run", "kind", in.sourceGVK.Kind, "error", err.Error())
		return verdict(true, "validation skipped: "+err.Error()), nil
	case k8serrors.IsInvalid(err), k8serrors.IsBadRequest(err), isAdmissionDenial(err):
		return invalid(err.Error()), nil
	default:
		return nil, r.withRBACHint(fmt.Errorf("failed to dry-run the template for %s %q: %w", in.sourceGVK.Kind, name, err), in.sourceGVK, in.gate.Namespace)
	}
}

// isAdmissionDenial reports whether err is a policy denial (admission webhook or ValidatingAdmissionPolicy),
// which the API server returns as forbidden, as opposed to a missing RBAC permission.
func isAdmissionDenial(err error) bool {
	return k8serrors.IsForbidden(err) && strings.Contains(err.Error(), "denied the request")
}

// keepPreviousReport returns the environment's previous status entry (or an empty one) carrying an invalid
// template verdict, and re-upserts the previous CommitStatus so it is not cleaned up as orphaned.
func (r *KubernetesResourceCommitStatusReconciler) keepPreviousReport(ctx context.Context, in environmentInput, validation *promoterv1alpha1.KubernetesResourceTemplateValidation) (promoterv1alpha1.KubernetesResourceCommitStatusEnvironmentStatus, *promoterv1alpha1.CommitStatus, bool, error) {
	entry := promoterv1alpha1.KubernetesResourceCommitStatusEnvironmentStatus{Branch: in.branch}
	var cs *promoterv1alpha1.CommitStatus
	if previous := in.previous.DeepCopy(); previous != nil {
		entry = *previous
		if in.previous.ReportedSha != "" {
			var err error
			if cs, err = r.upsertCommitStatus(ctx, in, in.previous.GateEnvironmentCommitStatus); err != nil {
				return promoterv1alpha1.KubernetesResourceCommitStatusEnvironmentStatus{}, nil, false, err
			}
		}
	}
	entry.TemplateValidation = validation
	return entry, cs, false, &templateInvalidError{messages: []string{fmt.Sprintf("environment %s: template renders to an invalid %s: %s", in.branch, in.sourceGVK.Kind, validation.Message)}}
}

// handleFinalizer keeps KubernetesResourceCommitStatusCleanupFinalizer on the gate while it exists, and on deletion
// releases the resource finalizers the gate left on its per-SHA resources so garbage collection can remove them.
// The bool is true when Reconcile should stop because the gate is being deleted.
func (r *KubernetesResourceCommitStatusReconciler) handleFinalizer(ctx context.Context, krcs *promoterv1alpha1.KubernetesResourceCommitStatus) (bool, error) {
	finalizer := promoterv1alpha1.KubernetesResourceCommitStatusCleanupFinalizer
	if krcs.DeletionTimestamp.IsZero() {
		if !controllerutil.AddFinalizer(krcs, finalizer) {
			return false, nil
		}
		// A single attempt: on conflict the workqueue retries with a fresh Get.
		if err := r.Update(ctx, krcs); err != nil {
			return false, fmt.Errorf("failed to add finalizer: %w", err)
		}
		return false, nil
	}
	if !controllerutil.ContainsFinalizer(krcs, finalizer) {
		return true, nil
	}
	if err := r.releaseResourceFinalizers(ctx, krcs); err != nil {
		return true, err
	}
	r.watches.Release(client.ObjectKeyFromObject(krcs))
	if controllerutil.RemoveFinalizer(krcs, finalizer) {
		if err := r.Update(ctx, krcs); err != nil {
			return true, fmt.Errorf("failed to remove finalizer: %w", err)
		}
	}
	return true, nil
}

// pruneOnSuccess implements spec.lifecycle.pruneOnSuccess. Like the finalizer release, it waits until success is
// recorded in status: deleting earlier would let a failed status write recreate the resource. The bool asks for a
// prompt requeue when success was computed in this pass, so the prune follows the status write.
func (r *KubernetesResourceCommitStatusReconciler) pruneOnSuccess(ctx context.Context, in environmentInput, live *unstructured.Unstructured, exists bool, phase promoterv1alpha1.CommitStatusPhase) (bool, error) {
	if !exists || !in.gate.Spec.Lifecycle.PruneOnSuccess || in.mode() != promoterv1alpha1.KubernetesResourceLifecyclePerSha {
		return false, nil
	}
	if in.recordedPhaseForSha() != promoterv1alpha1.CommitPhaseSuccess {
		return phase == promoterv1alpha1.CommitPhaseSuccess, nil
	}
	if !live.GetDeletionTimestamp().IsZero() {
		return false, nil
	}
	return false, r.deleteResource(ctx, in.gate, live, "pruneOnSuccess")
}

// settleResourceFinalizer decides what happens to the resource finalizer after this reconcile's evaluation. It is
// released once the terminal phase is persisted in the gate's status (the previous report, written by the last
// reconcile), or right away when the resource is being deleted before it finished: there is nothing to protect then,
// and the gate recreates it. A phase that became terminal in this reconcile is persisted by the deferred status
// write, so the release waits for the next pass and the bool asks for a prompt requeue.
func (r *KubernetesResourceCommitStatusReconciler) settleResourceFinalizer(ctx context.Context, in environmentInput, live *unstructured.Unstructured, exists bool, phase promoterv1alpha1.CommitStatusPhase) (bool, error) {
	if in.mode() != promoterv1alpha1.KubernetesResourceLifecyclePerSha || !exists || !controllerutil.ContainsFinalizer(live, promoterv1alpha1.KubernetesResourceCommitStatusResourceFinalizer) {
		return false, nil
	}
	switch {
	case isTerminalPhase(in.recordedPhaseForSha()), !live.GetDeletionTimestamp().IsZero() && !isTerminalPhase(phase):
		return false, r.releaseResourceFinalizer(ctx, live)
	case isTerminalPhase(phase):
		return true, nil
	default:
		return false, nil
	}
}

// releaseResourceFinalizers releases the resource finalizer from every resource the gate controls. It covers the
// kinds the gate is known to have created: the template's kind and the kinds its status names (the template may
// have changed kind). It lists from the API server, so it needs no watch and works for a kind the gate no longer
// uses. Missing RBAC on a kind is skipped: the controller cannot have left a finalizer it may not patch away.
func (r *KubernetesResourceCommitStatusReconciler) releaseResourceFinalizers(ctx context.Context, krcs *promoterv1alpha1.KubernetesResourceCommitStatus) error {
	kinds := map[schema.GroupVersionKind]struct{}{}
	if _, gvk, err := resourcetemplate.ParseTemplate(krcs.Spec.Template); err == nil {
		kinds[gvk] = struct{}{}
	}
	for _, e := range krcs.Status.Environments {
		if e.Resource != nil {
			kinds[schema.FromAPIVersionAndKind(e.Resource.APIVersion, e.Resource.Kind)] = struct{}{}
		}
	}
	for gvk := range kinds {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
		err := r.directClient.List(ctx, list, client.InNamespace(krcs.Namespace), client.MatchingLabels{
			utils.CommitStatusGateLabelKeyForParent(krcs): utils.KubeSafeLabel(krcs.Name),
		})
		if meta.IsNoMatchError(err) || k8serrors.IsForbidden(err) {
			log.FromContext(ctx).Info("skipping finalizer release for a kind that is not served or not permitted", "gvk", gvk.String(), "error", err.Error())
			continue
		}
		if err != nil {
			return fmt.Errorf("failed to list %s resources to release finalizers: %w", gvk.Kind, err)
		}
		for i := range list.Items {
			if !metav1.IsControlledBy(&list.Items[i], krcs) {
				continue
			}
			if err := r.releaseResourceFinalizer(ctx, &list.Items[i]); err != nil {
				return err
			}
		}
	}
	return nil
}

// releaseResourceFinalizer removes KubernetesResourceCommitStatusResourceFinalizer from obj if present.
func (r *KubernetesResourceCommitStatusReconciler) releaseResourceFinalizer(ctx context.Context, obj *unstructured.Unstructured) error {
	if !controllerutil.ContainsFinalizer(obj, promoterv1alpha1.KubernetesResourceCommitStatusResourceFinalizer) {
		return nil
	}
	patch := client.MergeFrom(obj.DeepCopy())
	controllerutil.RemoveFinalizer(obj, promoterv1alpha1.KubernetesResourceCommitStatusResourceFinalizer)
	if err := r.directClient.Patch(ctx, obj, patch); err != nil && !k8serrors.IsNotFound(err) {
		return fmt.Errorf("failed to release the finalizer of %s %q: %w", obj.GetKind(), obj.GetName(), err)
	}
	log.FromContext(ctx).V(4).Info("released resource finalizer", "kind", obj.GetKind(), "resource", obj.GetName())
	return nil
}

// getNamespaceMetadata returns the NamespaceMetadata variable for the gate's namespace, or empty maps when the
// feature is disabled in ControllerConfiguration.
func (r *KubernetesResourceCommitStatusReconciler) getNamespaceMetadata(ctx context.Context, namespace string) (map[string]any, error) {
	mode, err := r.SettingsMgr.GetKubernetesResourceCommitStatusNamespaceMetadata(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get namespace metadata setting: %w", err)
	}
	if mode == promoterv1alpha1.FeatureModeDisabled {
		return resourcetemplate.NamespaceMetadataObject(nil, nil), nil
	}
	var ns corev1.Namespace
	if err := r.Get(ctx, client.ObjectKey{Name: namespace}, &ns); err != nil {
		return nil, fmt.Errorf("failed to get namespace %q: %w", namespace, err)
	}
	return resourcetemplate.NamespaceMetadataObject(ns.Labels, ns.Annotations), nil
}

func isTerminalPhase(phase promoterv1alpha1.CommitStatusPhase) bool {
	return phase == promoterv1alpha1.CommitPhaseSuccess || phase == promoterv1alpha1.CommitPhaseFailure
}

// parseTemplate decodes spec.template and checks that its kind is served by the cluster and namespaced.
// parseTemplate parses spec.template and runs the admission webhook's static checks, so a gate stored while the
// webhook was off reports the same errors as Ready=False and creates nothing. When the kind's schema cannot be
// resolved, only the checks that need no schema run; the API server validates the rendered object.
func (r *KubernetesResourceCommitStatusReconciler) parseTemplate(ctx context.Context, krcs *promoterv1alpha1.KubernetesResourceCommitStatus) (map[string]any, schema.GroupVersionKind, error) {
	template, sourceGVK, err := resourcetemplate.ParseTemplate(krcs.Spec.Template)
	if err != nil {
		return nil, schema.GroupVersionKind{}, fmt.Errorf("invalid spec.template: %w", err)
	}
	if err := resourcetemplate.CheckCreatableKind(r.mapper, sourceGVK); err != nil {
		return nil, schema.GroupVersionKind{}, fmt.Errorf("invalid spec.template: %w", err)
	}
	ks, err := r.compiler.ResolveKindSchema(sourceGVK)
	if err != nil {
		ks = nil
	}
	if _, errs := resourcetemplate.ValidateSpecWithRefresh(ctx, r.compiler, sourceGVK, ks, template, &krcs.Spec, field.NewPath("spec")); len(errs) > 0 {
		return nil, schema.GroupVersionKind{}, fmt.Errorf("invalid spec: %w", errs.ToAggregate())
	}
	return template, sourceGVK, nil
}

// processEnvironments reconciles every applicable environment and rebuilds krcs.Status.Environments. When an
// environment fails, the previous status entries of the environments not yet reached are kept.
func (r *KubernetesResourceCommitStatusReconciler) processEnvironments(
	ctx context.Context,
	krcs *promoterv1alpha1.KubernetesResourceCommitStatus,
	ps *promoterv1alpha1.PromotionStrategy,
	resources client.Reader,
	template map[string]any,
	sourceGVK schema.GroupVersionKind,
	namespaceMeta map[string]any,
) (commitStatuses []*promoterv1alpha1.CommitStatus, transitioned []string, requeueSoon bool, err error) {
	snapshot, err := resourcetemplate.ToActivationObject(krcs)
	if err != nil {
		return nil, nil, false, fmt.Errorf("failed to convert KubernetesResourceCommitStatus for expressions: %w", err)
	}
	psObject, err := resourcetemplate.ToActivationObject(ps)
	if err != nil {
		return nil, nil, false, fmt.Errorf("failed to convert PromotionStrategy for expressions: %w", err)
	}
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
	commitStatuses = make([]*promoterv1alpha1.CommitStatus, 0, len(applicable))
	var invalidMessages []string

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
		entry, cs, envRequeueSoon, err := r.reconcileEnvironment(ctx, environmentInput{
			gate: krcs, snapshot: snapshot, ps: ps, psObject: psObject, resources: resources, namespaceMeta: namespaceMeta, template: template, sourceGVK: sourceGVK,
			branch: env.Branch, envStatus: envStatus, sha: sha, previous: prevPtr,
		})
		requeueSoon = requeueSoon || envRequeueSoon
		var invalid *templateInvalidError
		if errors.As(err, &invalid) {
			newStatus = append(newStatus, entry)
			if cs != nil {
				commitStatuses = append(commitStatuses, cs)
			}
			invalidMessages = append(invalidMessages, invalid.messages...)
			continue
		}
		if err != nil {
			// Preserve the previous reports of the environments we did not reach.
			for _, rest := range applicable[i:] {
				if p, ok := previous[rest.Branch]; ok {
					newStatus = append(newStatus, p)
				}
			}
			krcs.Status.Environments = newStatus
			return nil, nil, false, fmt.Errorf("environment %s: %w", env.Branch, err)
		}
		newStatus = append(newStatus, entry)
		commitStatuses = append(commitStatuses, cs)

		emitCommitStatusPhaseChangedEvent(r.Recorder, krcs, krcs.Spec.Key, env.Branch, string(prev.Phase), string(entry.Phase))
		if prev.Phase != promoterv1alpha1.CommitPhaseSuccess && entry.Phase == promoterv1alpha1.CommitPhaseSuccess {
			transitioned = append(transitioned, env.Branch)
		}
	}
	krcs.Status.Environments = newStatus
	if len(invalidMessages) > 0 {
		return commitStatuses, transitioned, requeueSoon, &templateInvalidError{messages: invalidMessages}
	}
	return commitStatuses, transitioned, requeueSoon, nil
}

func reportedSha(envStatus *promoterv1alpha1.EnvironmentStatus, reportOn string) string {
	if reportOn == constants.CommitRefActive {
		return envStatus.Active.Hydrated.Sha
	}
	return envStatus.Proposed.Hydrated.Sha
}

// environmentInput bundles the per-environment reconcile inputs.
type environmentInput struct {
	gate *promoterv1alpha1.KubernetesResourceCommitStatus
	ps   *promoterv1alpha1.PromotionStrategy
	// resources reads the created kind from the gate's watch.
	resources client.Reader
	// snapshot and psObject are the gate (as of the previous reconcile) and the PromotionStrategy in the map
	// form expressions read.
	snapshot      map[string]any
	psObject      map[string]any
	namespaceMeta map[string]any
	template      map[string]any
	envStatus     *promoterv1alpha1.EnvironmentStatus
	previous      *promoterv1alpha1.KubernetesResourceCommitStatusEnvironmentStatus
	sourceGVK     schema.GroupVersionKind
	branch        string
	sha           string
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

// recordedPhaseForSha returns the phase the gate's status already records for the current SHA, or "" when the
// previous report is for another SHA or missing. Unlike a phase computed in the current reconcile, which the
// deferred status update writes, a phase returned here is persisted.
func (in environmentInput) recordedPhaseForSha() promoterv1alpha1.CommitStatusPhase {
	if in.previous == nil || in.previous.ReportedSha != in.sha {
		return ""
	}
	return in.previous.Phase
}

// isTerminalForSha reports whether the SHA's recorded phase is final, so a resource that disappeared is not
// recreated. Success is always terminal; failure is terminal unless spec.lifecycle.retryOnDelete asks for a rerun.
func (in environmentInput) isTerminalForSha() bool {
	switch in.recordedPhaseForSha() {
	case promoterv1alpha1.CommitPhaseSuccess:
		return true
	case promoterv1alpha1.CommitPhaseFailure:
		return !in.gate.Spec.Lifecycle.RetryOnDelete
	default:
		return false
	}
}

// reconcileEnvironment ensures the real resource exists for the environment (or re-applies it in InPlace mode),
// evaluates the phase expression against the live object, and upserts the child CommitStatus.
// The bool asks Reconcile to requeue soon: a phase became terminal in this pass and the resource finalizer is
// released on the next one, after the status write.
func (r *KubernetesResourceCommitStatusReconciler) reconcileEnvironment(ctx context.Context, in environmentInput) (promoterv1alpha1.KubernetesResourceCommitStatusEnvironmentStatus, *promoterv1alpha1.CommitStatus, bool, error) {
	logger := log.FromContext(ctx).WithValues("branch", in.branch, "sha", in.sha)
	name := in.resourceName()
	live, exists, err := r.getResource(ctx, in, name)
	if err != nil {
		return promoterv1alpha1.KubernetesResourceCommitStatusEnvironmentStatus{}, nil, false, err
	}

	envObject, err := resourcetemplate.ToActivationObject(in.envStatus)
	if err != nil {
		return promoterv1alpha1.KubernetesResourceCommitStatusEnvironmentStatus{}, nil, false, fmt.Errorf("failed to convert environment status for expressions: %w", err)
	}
	templateData := resourcetemplate.TemplateData{
		Branch:                         in.branch,
		Sha:                            in.sha,
		ShortSha:                       resourcetemplate.ShortSha(in.sha),
		ReportOn:                       in.gate.Spec.ReportOn,
		Environment:                    envObject,
		PromotionStrategy:              in.psObject,
		KubernetesResourceCommitStatus: in.snapshot,
		NamespaceMetadata:              in.namespaceMeta,
	}

	// PerSha resources are created once, so a template edited afterwards is only exercised by a dry-run.
	var validation *promoterv1alpha1.KubernetesResourceTemplateValidation
	if in.mode() == promoterv1alpha1.KubernetesResourceLifecyclePerSha {
		validation, err = r.validateTemplate(ctx, in, templateData)
		if err != nil {
			return promoterv1alpha1.KubernetesResourceCommitStatusEnvironmentStatus{}, nil, false, err
		}
		if validation != nil && !validation.Valid {
			return r.keepPreviousReport(ctx, in, validation)
		}
	}

	// Terminal-phase rule: once a SHA reached success or failure, a resource that disappeared afterwards
	// (for example a Job removed by ttlSecondsAfterFinished) must not be recreated, or the gate would loop.
	// isTerminalForSha implies in.previous is set; the nil check on its copy is for nilaway.
	if previous := in.previous.DeepCopy(); previous != nil && !exists &&
		in.mode() == promoterv1alpha1.KubernetesResourceLifecyclePerSha && in.isTerminalForSha() {
		logger.Info("resource is gone but the SHA already reached a terminal phase; keeping the previous report", "resource", name, "phase", previous.Phase)
		entry := *previous
		entry.TemplateValidation = validation
		cs, err := r.upsertCommitStatus(ctx, in, entry.GateEnvironmentCommitStatus)
		if err != nil {
			return promoterv1alpha1.KubernetesResourceCommitStatusEnvironmentStatus{}, nil, false, err
		}
		return entry, cs, false, nil
	}

	switch {
	case in.mode() == promoterv1alpha1.KubernetesResourceLifecycleInPlace:
		// Always re-apply so template changes and SHA changes propagate. Keep the original created-at
		// annotation: a fresh timestamp would modify the object on every reconcile.
		createdAt := time.Now()
		if exists {
			createdAt = resourcetemplate.ResourceCreationTime(live)
		}
		desired, err := r.buildObject(in, name, templateData, createdAt)
		if err != nil {
			return promoterv1alpha1.KubernetesResourceCommitStatusEnvironmentStatus{}, nil, false, err
		}
		// Server-Side Apply of the rendered template. The unstructured object was built from the template, not
		// from a typed API object, so zero values are explicit and ApplyConfigurationFromUnstructured is safe.
		if err := r.directClient.Apply(ctx, client.ApplyConfigurationFromUnstructured(desired), client.FieldOwner(constants.KubernetesResourceCommitStatusControllerFieldOwner), client.ForceOwnership); err != nil {
			return promoterv1alpha1.KubernetesResourceCommitStatusEnvironmentStatus{}, nil, false, r.withRBACHint(fmt.Errorf("failed to apply %s %q: %w", in.sourceGVK.Kind, name, err), in.sourceGVK, in.gate.Namespace)
		}
		if !exists {
			r.Recorder.Eventf(in.gate, desired, "Normal", constants.KubernetesResourceCreatedReason, "CreatingResource",
				constants.KubernetesResourceCreatedMessage, in.sourceGVK.Kind, name, in.branch, in.sha)
		}
		live = desired
	case !exists:
		desired, err := r.buildObject(in, name, templateData, time.Now())
		if err != nil {
			return promoterv1alpha1.KubernetesResourceCommitStatusEnvironmentStatus{}, nil, false, err
		}
		// The finalizer keeps the resource around until the gate has recorded its terminal phase, so a
		// ttlSecondsAfterFinished shorter than a controller outage cannot make the gate re-run the work.
		desired.SetFinalizers([]string{promoterv1alpha1.KubernetesResourceCommitStatusResourceFinalizer})
		if err := r.directClient.Create(ctx, desired, client.FieldValidation(metav1.FieldValidationStrict)); err != nil && !k8serrors.IsAlreadyExists(err) {
			return promoterv1alpha1.KubernetesResourceCommitStatusEnvironmentStatus{}, nil, false, r.withRBACHint(fmt.Errorf("failed to create %s %q: %w", in.sourceGVK.Kind, name, err), in.sourceGVK, in.gate.Namespace)
		}
		logger.Info("created resource from template", "kind", in.sourceGVK.Kind, "resource", name)
		r.Recorder.Eventf(in.gate, desired, "Normal", constants.KubernetesResourceCreatedReason, "CreatingResource",
			constants.KubernetesResourceCreatedMessage, in.sourceGVK.Kind, name, in.branch, in.sha)
		live = desired
	default:
		// PerSha and the resource already exists: it is immutable from our side, evaluate it as is.
	}

	result, err := r.evaluatePhase(in, live, templateData)
	if err != nil {
		return promoterv1alpha1.KubernetesResourceCommitStatusEnvironmentStatus{}, nil, false, err
	}

	requeueSoon, err := r.settleResourceFinalizer(ctx, in, live, exists, result.Phase)
	if err != nil {
		return promoterv1alpha1.KubernetesResourceCommitStatusEnvironmentStatus{}, nil, false, err
	}
	pruneSoon, err := r.pruneOnSuccess(ctx, in, live, exists, result.Phase)
	if err != nil {
		return promoterv1alpha1.KubernetesResourceCommitStatusEnvironmentStatus{}, nil, false, err
	}
	requeueSoon = requeueSoon || pruneSoon

	report, err := r.buildReport(in, name, live, result, templateData)
	if err != nil {
		return promoterv1alpha1.KubernetesResourceCommitStatusEnvironmentStatus{}, nil, false, err
	}
	cs, err := r.upsertCommitStatus(ctx, in, report)
	if err != nil {
		return promoterv1alpha1.KubernetesResourceCommitStatusEnvironmentStatus{}, nil, false, err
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
		TemplateValidation: validation,
	}, cs, requeueSoon, nil
}

// getResource reads the environment's resource from the gate's watch. A miss is confirmed with the API server:
// the watch trails the controller's own writes, and treating a resource it just created as absent would create
// or re-run it.
func (r *KubernetesResourceCommitStatusReconciler) getResource(ctx context.Context, in environmentInput, name string) (*unstructured.Unstructured, bool, error) {
	key := client.ObjectKey{Namespace: in.gate.Namespace, Name: name}
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(in.sourceGVK)
	err := in.resources.Get(ctx, key, live)
	if k8serrors.IsNotFound(err) {
		err = r.directClient.Get(ctx, key, live)
	}
	switch {
	case err == nil:
		return live, true, nil
	case k8serrors.IsNotFound(err):
		return live, false, nil
	default:
		return nil, false, r.withRBACHint(fmt.Errorf("failed to get %s %q: %w", in.sourceGVK.Kind, name, err), in.sourceGVK, in.gate.Namespace)
	}
}

// withRBACHint appends how to grant access when err is a missing permission on the created kind, so the fix is
// in the gate's Ready condition where the namespace's owner can read it. The API server's message, which err
// carries, names the ServiceAccount and the verb it was refused.
func (r *KubernetesResourceCommitStatusReconciler) withRBACHint(err error, gvk schema.GroupVersionKind, namespace string) error {
	if !k8serrors.IsForbidden(err) || isAdmissionDenial(err) {
		return err
	}
	resource := strings.ToLower(gvk.Kind)
	if mapping, mapErr := r.mapper.RESTMapping(gvk.GroupKind(), gvk.Version); mapErr == nil {
		resource = mapping.Resource.Resource
	}
	account := fmt.Sprintf("ServiceAccount %q in namespace %q", r.ResourceServiceAccount, r.ControllerNamespace)
	if strings.Contains(err.Error(), "cannot impersonate") {
		return fmt.Errorf("%w. The controller acts as %s for the resources gates create and is not allowed to impersonate it; "+
			"the installation is missing the Role and RoleBinding that grant this", err, account)
	}
	var watchErr *resourcewatch.WatchError
	if errors.As(err, &watchErr) && watchErr.Key.Namespace == "" {
		return fmt.Errorf("%w. The controller watches this kind cluster-wide because %s had list and watch on %q (API group %q) "+
			"in every namespace when the kind was first needed. Restore that access with a ClusterRole and ClusterRoleBinding, "+
			"or restart the controller to watch only the namespaces that grant it",
			err, account, resource, gvk.Group)
	}
	return fmt.Errorf("%w. Grant %s get, list, watch, create, patch, and delete on %q (API group %q) "+
		"with a Role and RoleBinding in namespace %q; the gate recovers on its own once access is granted",
		err, account, resource, gvk.Group, namespace)
}

// resourceUser is the user name of the ServiceAccount the controller acts as for the resources gates create.
func (r *KubernetesResourceCommitStatusReconciler) resourceUser() string {
	return "system:serviceaccount:" + r.ControllerNamespace + ":" + r.ResourceServiceAccount
}

func (r *KubernetesResourceCommitStatusReconciler) buildObject(in environmentInput, name string, data resourcetemplate.TemplateData, createdAt time.Time) (*unstructured.Unstructured, error) {
	gvk := promoterv1alpha1.GroupVersion.WithKind(reflect.TypeFor[promoterv1alpha1.KubernetesResourceCommitStatus]().Name())
	obj, err := resourcetemplate.BuildObject(resourcetemplate.BuildParams{
		Template:     in.template,
		Compiler:     r.compiler,
		ResourceType: r.compiler.ResourceType(in.sourceGVK),
		SourceGVK:    in.sourceGVK,
		Name:         name,
		Namespace:    in.gate.Namespace,
		Labels:       resourcetemplate.ResourceLabels(in.gate, in.branch, in.sha),
		Annotations:  resourcetemplate.ResourceAnnotations(createdAt),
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
		return nil, fmt.Errorf("failed to render template: %w", err)
	}
	return obj, nil
}

func (r *KubernetesResourceCommitStatusReconciler) evaluatePhase(in environmentInput, live *unstructured.Unstructured, data resourcetemplate.TemplateData) (resourcetemplate.PhaseResult, error) {
	data.Resource = live.Object
	result, err := resourcetemplate.EvaluatePhaseExpression(r.compiler, in.sourceGVK, in.gate.Spec.Phase.Expression, data.PhaseEnv())
	if err != nil {
		return resourcetemplate.PhaseResult{}, fmt.Errorf("failed to evaluate phase for %s %q: %w", in.sourceGVK.Kind, live.GetName(), err)
	}
	return result, nil
}

// buildReport renders the description and URL for the CommitStatus from spec.description / spec.url, the
// expression result, or the built-in defaults.
func (r *KubernetesResourceCommitStatusReconciler) buildReport(in environmentInput, name string, live *unstructured.Unstructured, result resourcetemplate.PhaseResult, data resourcetemplate.TemplateData) (promoterv1alpha1.GateEnvironmentCommitStatus, error) {
	data.Phase = result.Phase
	data.ResourceName = name
	data.ResourceKind = in.sourceGVK.Kind
	data.Resource = live.Object
	data.ExpressionDescription = result.Description
	data.ExpressionURL = result.URL
	interpolator := resourcetemplate.NewInterpolator(r.compiler, resourcetemplate.ReportVariables, in.sourceGVK, data.ReportEnv())

	description := result.Description
	if in.gate.Spec.Description != "" {
		rendered, err := interpolator.String(in.gate.Spec.Description)
		if err != nil {
			return promoterv1alpha1.GateEnvironmentCommitStatus{}, fmt.Errorf("failed to render spec.description: %w", err)
		}
		description = rendered
	}
	if description == "" {
		description = defaultDescription(in.sourceGVK.Kind, name, result.Phase)
	}

	url := result.URL
	if in.gate.Spec.Url != "" {
		rendered, err := interpolator.String(in.gate.Spec.Url)
		if err != nil {
			return promoterv1alpha1.GateEnvironmentCommitStatus{}, fmt.Errorf("failed to render spec.url: %w", err)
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
func (r *KubernetesResourceCommitStatusReconciler) pruneResources(ctx context.Context, krcs *promoterv1alpha1.KubernetesResourceCommitStatus, ps *promoterv1alpha1.PromotionStrategy, resources client.Reader, sourceGVK schema.GroupVersionKind) error {
	logger := log.FromContext(ctx)
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(sourceGVK.GroupVersion().WithKind(sourceGVK.Kind + "List"))
	if err := resources.List(ctx, list, client.InNamespace(krcs.Namespace), client.MatchingLabels{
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
	if err := r.releaseResourceFinalizer(ctx, obj); err != nil {
		return err
	}
	if err := r.directClient.Delete(ctx, obj, client.PropagationPolicy(metav1.DeletePropagationBackground)); err != nil && !k8serrors.IsNotFound(err) {
		return fmt.Errorf("failed to delete %s %q: %w", obj.GetKind(), obj.GetName(), err)
	}
	// The resource is the event's related object. The recorder folds events with the same reason, action, and
	// objects into one, whatever their message, so without it only the first prune of a reconcile is reported.
	r.Recorder.Eventf(krcs, obj, "Normal", constants.KubernetesResourcePrunedReason, "PruningResource",
		constants.KubernetesResourcePrunedMessage, obj.GetKind(), obj.GetName(), reason)
	return nil
}

// Compiler returns the expression compiler. It is set by SetupWithManager and is shared with the admission
// webhook so both type-check against the same kind schemas.
func (r *KubernetesResourceCommitStatusReconciler) Compiler() *resourcetemplate.Compiler {
	return r.compiler
}

// Watches returns the registry of resource watches. It is set by SetupWithManager.
func (r *KubernetesResourceCommitStatusReconciler) Watches() *resourcewatch.Registry[types.NamespacedName] {
	return r.watches
}

// eventsFor selects the watch events that concern gate. Gates in a namespace share one watch per kind, so each
// one asks only for the resources it controls. This is also the place to narrow further, for example to changes
// in the fields the gate's expressions read.
func eventsFor(gate *promoterv1alpha1.KubernetesResourceCommitStatus) predicate.Predicate {
	uid := gate.UID
	return predicate.NewPredicateFuncs(func(obj client.Object) bool {
		owner := metav1.GetControllerOf(obj)
		return owner != nil && owner.UID == uid
	})
}

// resourceSelector limits the watches to resources this controller instance created: they carry the gate label,
// and the instance-id label when the controller runs with one.
func resourceSelector() (labels.Selector, error) {
	gateLabel, err := labels.NewRequirement(utils.CommitStatusGateLabelKeyForParent(&promoterv1alpha1.KubernetesResourceCommitStatus{}), selection.Exists, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to build the resource label selector: %w", err)
	}
	selector := labels.NewSelector().Add(*gateLabel)
	instance, _ := promotercache.InstanceIDSelector(settings.ControllerInstanceID()).Requirements()
	return selector.Add(instance...), nil
}

// resourceWatchCounts aggregates the running watches for the promoter_resource_watches metric.
func (r *KubernetesResourceCommitStatusReconciler) resourceWatchCounts() []metrics.ResourceWatchCount {
	counts := map[metrics.ResourceWatchCount]int{}
	for _, stat := range r.watches.Stats() {
		scope := resourcewatch.ScopeNamespace
		if stat.Key.Namespace == "" {
			scope = resourcewatch.ScopeCluster
		}
		counts[metrics.ResourceWatchCount{Group: stat.Key.GVK.Group, Kind: stat.Key.GVK.Kind, Scope: string(scope), State: string(stat.State)}]++
	}
	out := make([]metrics.ResourceWatchCount, 0, len(counts))
	for labels, count := range counts {
		labels.Count = count
		out = append(out, labels)
	}
	return out
}

// SetupWithManager registers the controller: it watches KubernetesResourceCommitStatus and PromotionStrategy, and
// receives the events of the resources gates create from watches that start when a gate first needs them
// (enqueuing the owning gate). ctx bounds the lifetime of those watches.
func (r *KubernetesResourceCommitStatusReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	logger := log.FromContext(ctx).WithName("kubernetesresourcecommitstatus-setup")
	discoveryClient, err := discovery.NewDiscoveryClientForConfig(mgr.GetConfig())
	if err != nil {
		return fmt.Errorf("failed to create discovery client: %w", err)
	}
	// Resource is typed from the created kind's OpenAPI v3 schema, resolved through discovery on first use.
	r.compiler, err = resourcetemplate.NewCompiler(&resourcetemplate.DiscoveryResolver{Discovery: discoveryClient}, logger)
	if err != nil {
		return fmt.Errorf("failed to create expression compiler: %w", err)
	}
	r.mapper = mgr.GetRESTMapper()
	if r.ControllerNamespace == "" || r.ResourceServiceAccount == "" {
		return errors.New("ControllerNamespace and ResourceServiceAccount are required: gates create resources as that ServiceAccount")
	}
	// Impersonation is part of the HTTP client, so these clients cannot share the manager's.
	resourceConfig := rest.CopyConfig(mgr.GetConfig())
	resourceConfig.Impersonate = rest.ImpersonationConfig{UserName: r.resourceUser()}
	if r.directClient == nil {
		r.directClient, err = client.New(resourceConfig, client.Options{Scheme: mgr.GetScheme(), Mapper: r.mapper})
		if err != nil {
			return fmt.Errorf("failed to create the uncached client: %w", err)
		}
	}
	selector, err := resourceSelector()
	if err != nil {
		return err
	}
	// The watches get their own HTTP client without response compression: every watch stream otherwise keeps
	// about 50 KiB of decompression state, a third of a watch's memory, and their lists are small because they
	// are filtered to the resources this controller created.
	watchConfig := rest.CopyConfig(resourceConfig)
	watchConfig.DisableCompression = true
	watchHTTPClient, err := rest.HTTPClientFor(watchConfig)
	if err != nil {
		return fmt.Errorf("failed to create the HTTP client for resource watches: %w", err)
	}
	r.watches, err = resourcewatch.New[types.NamespacedName](ctx, resourcewatch.Options{
		Config:     watchConfig,
		HTTPClient: watchHTTPClient,
		Scheme:     mgr.GetScheme(),
		Mapper:     r.mapper,
		Selector:   selector,
	})
	if err != nil {
		return fmt.Errorf("failed to create the resource watch registry: %w", err)
	}
	metrics.SetResourceWatchesSource(r.resourceWatchCounts)

	rateLimiter, err := settings.GetRateLimiterDirect[promoterv1alpha1.KubernetesResourceCommitStatusConfiguration, ctrl.Request](ctx, r.SettingsMgr)
	if err != nil {
		return fmt.Errorf("failed to get KubernetesResourceCommitStatus rate limiter: %w", err)
	}
	maxConcurrentReconciles, err := settings.GetMaxConcurrentReconcilesDirect[promoterv1alpha1.KubernetesResourceCommitStatusConfiguration](ctx, r.SettingsMgr)
	if err != nil {
		return fmt.Errorf("failed to get KubernetesResourceCommitStatus max concurrent reconciles: %w", err)
	}

	toGate := func(gate types.NamespacedName) reconcile.Request { return reconcile.Request{NamespacedName: gate} }
	if err := ctrl.NewControllerManagedBy(mgr).
		For(&promoterv1alpha1.KubernetesResourceCommitStatus{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&promoterv1alpha1.PromotionStrategy{}, CommitStatusGatePromotionStrategyWatchHandler[promoterv1alpha1.KubernetesResourceCommitStatusList](r.Client)).
		WatchesRawSource(r.watches.Source(toGate)).
		WithOptions(controller.Options{MaxConcurrentReconciles: maxConcurrentReconciles, RateLimiter: rateLimiter}).
		Named("kubernetesresourcecommitstatus").
		Complete(r); err != nil {
		return fmt.Errorf("failed to create controller: %w", err)
	}
	return nil
}
