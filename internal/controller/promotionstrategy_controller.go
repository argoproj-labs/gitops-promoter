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
	"fmt"
	"path"
	"reflect"
	"slices"
	"sync"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/controller"

	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	acv1alpha1 "github.com/argoproj-labs/gitops-promoter/applyconfiguration/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
	promoterConditions "github.com/argoproj-labs/gitops-promoter/internal/types/conditions"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
	"github.com/argoproj-labs/gitops-promoter/internal/utils/ordercommitstatusgate"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	acmetav1 "k8s.io/client-go/applyconfigurations/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// ctpDisagreement identifies one distinct effective-dry-SHA gap for a CTP:
// its own observed value versus the newest effective dry SHA among sibling CTPs.
// Reconcile refetches git; if the gap is unchanged afterward, git had nothing new
// for that snapshot. The same disagreement is re-enqueued on a threshold until
// the gap changes or the CTP converges.
type ctpDisagreement struct {
	// ctpEffectiveProposedDrySha is this CTP's effective proposed dry SHA
	// (Note.DrySha if set, else Proposed.Dry.Sha).
	ctpEffectiveProposedDrySha string
	// newestEffectiveProposedDrySha is the effective proposed dry SHA from the
	// sibling CTP with the newest hydrated commit — the batch convergence target.
	newestEffectiveProposedDrySha string
}

// ctpEnqueueState tracks rate limiting and retry state for enqueuing out-of-sync CTPs.
type ctpEnqueueState struct {
	// lastEnqueueTime is when this CTP was last enqueued. It bounds enqueue spacing to
	// the threshold, so a fresh disagreement arriving right after a nudge cannot bypass
	// the rate limit.
	lastEnqueueTime time.Time
	// lastSeenTime is when the enqueue decision last considered this CTP. The hourly
	// cleanup sweeps on this rather than lastEnqueueTime because retry-chain ticks
	// refresh lastEnqueueTime: a deleted CTP would otherwise stay in the map forever
	// while its stranded chain kept nudging. handleRateLimitedEnqueue and markConverged
	// refresh lastSeenTime on every PromotionStrategy pass, so a live CTP stays. A
	// deleted CTP is no longer considered, lastSeenTime goes stale, the entry is swept
	// within the hour, and the stranded chain sees a missing state and stops.
	lastSeenTime time.Time
	// lastDisagreement is the disagreement this CTP is currently armed for — the value a
	// retry chain was started with. It is the single source of truth for two things:
	//   - Chain liveness: a chain re-nudges only while lastDisagreement still equals the
	//     value it was armed with. A changed disagreement overwrites it (starting a new
	//     chain and stranding the old one); convergence clears it to the zero value. In
	//     both cases the stranded chain sees a mismatch on its next tick and stops — no
	//     per-chain flag or generation counter is needed.
	//   - Enqueue suppression: while lastDisagreement still matches, handleRateLimitedEnqueue
	//     treats the disagreement as already handled by the running chain and does nothing.
	lastDisagreement ctpDisagreement
}

const (
	// defaultEnqueueThreshold is the minimum spacing between enqueues of the same CTP,
	// and the spacing between chained retries.
	defaultEnqueueThreshold = 15 * time.Second
)

// PromotionStrategyReconciler reconciles a PromotionStrategy object
type PromotionStrategyReconciler struct {
	client.Client
	Scheme      *runtime.Scheme
	RESTMapper  meta.RESTMapper
	Recorder    events.EventRecorder
	SettingsMgr *settings.Manager

	// EnqueueCTP is a function to enqueue CTP reconcile requests without modifying the CTP object.
	EnqueueCTP CTPEnqueueFunc

	// legacyChangeTransferPolicyNameOnly, when set and true for a strategy, makes the strategy name its
	// ChangeTransferPolicies only the way releases before 0.52 did. Tests set it to run rollback recovery
	// against that behavior.
	//
	// TODO(1.0): remove with the legacy ChangeTransferPolicy name fallback.
	legacyChangeTransferPolicyNameOnly func(*promoterv1alpha1.PromotionStrategy) bool

	// enqueueStates tracks rate limiting state for out-of-sync CTP enqueues.
	// Key is client.ObjectKey of the CTP. Protected by enqueueStateMutex.
	enqueueStates map[client.ObjectKey]*ctpEnqueueState

	// noteBasedHydratorPromotionStrategies is a process-lifetime set of PromotionStrategy
	// UIDs that have exposed a non-empty Proposed.Note.DrySha on any environment.
	// Presence means noteless sibling CTPs should be reconciled to fetch their notes.
	noteBasedHydratorPromotionStrategies sync.Map
	enqueueStateMutex                    sync.Mutex

	// enqueueThreshold is the minimum spacing between enqueues of the same CTP.
	// The zero value means the production default (defaultEnqueueThreshold); tests
	// override it so retry behavior can be exercised without real 15s waits.
	enqueueThreshold time.Duration
}

//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=dependentssuccessfulcommitstatuses,verbs=get
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=promotionstrategies,verbs=get;list;watch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=promotionstrategies/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=promotionstrategies/finalizers,verbs=update
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=changetransferpolicies,verbs=get;list;watch;patch;create;delete
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=commitstatuses,verbs=get;list;watch;patch;create
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=pullrequests,verbs=get;list;watch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=restoreactivecommits,verbs=get;list;watch
//+kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
//+kubebuilder:rbac:groups="",resources=events,verbs=create;patch
//+kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.17.2/pkg/reconcile
func (r *PromotionStrategyReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error) {
	logger := log.FromContext(ctx)
	logger.Info("Reconciling PromotionStrategy")
	startTime := time.Now()

	var ps promoterv1alpha1.PromotionStrategy
	// skipStatusWrite is set on the deletion fast-path below to suppress the deferred status
	// apply: the controller intentionally stops reconciling deleting objects, so patching
	// status (and emitting Ready events) for them is pure noise.
	skipStatusWrite := false
	// This function applies the resource status via Server-Side Apply at the end of the reconciliation. Don't write status manually.
	var previousReady *metav1.Condition
	defer func() {
		if skipStatusWrite {
			return
		}
		utils.HandleReconciliationResult(ctx, startTime, &ps, r.Client, r.Recorder, constants.PromotionStrategyControllerFieldOwner, &result, &err, &previousReady)
	}()

	err = r.Get(ctx, req.NamespacedName, &ps, &client.GetOptions{})
	if err != nil {
		if k8serrors.IsNotFound(err) {
			logger.Info("PromotionStrategy not found")
			return ctrl.Result{}, nil
		}
		logger.Error(err, "failed to get PromotionStrategy")
		return ctrl.Result{}, fmt.Errorf("failed to get PromitionStrategy %q: %w", req.Name, err)
	}

	// If the resource is being deleted, stop reconciling immediately without requeuing
	if !ps.DeletionTimestamp.IsZero() {
		skipStatusWrite = true
		logger.V(4).Info("PromotionStrategy is being deleted, skipping reconciliation")
		return ctrl.Result{}, nil
	}

	// Remove any existing Ready condition. We want to start fresh.
	previousReady = utils.RemoveReadyCondition(&ps)

	// Safety check: resolve the ordering gate referenced by orderCommitStatusRef and verify it
	// points back at this PromotionStrategy.
	orderGateKey, err := ordercommitstatusgate.Resolve(ctx, r.Client, r.RESTMapper, &ps)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to resolve orderCommitStatusRef: %w", err)
	}

	if err := ensureControllerInstanceIDStable(ctx, r.SettingsMgr); err != nil {
		return ctrl.Result{}, err
	}

	// If a ChangeTransferPolicy does not exist, create it otherwise get it and store the ChangeTransferPolicy in a slice with the same order as ps.Spec.Environments.
	ctps := make([]*promoterv1alpha1.ChangeTransferPolicy, len(ps.Spec.Environments))
	for i, environment := range ps.Spec.Environments {
		var ctp *promoterv1alpha1.ChangeTransferPolicy
		ctp, err = r.upsertChangeTransferPolicy(ctx, &ps, environment, orderGateKey)
		if err != nil {
			logger.Error(err, "failed to upsert ChangeTransferPolicy")
			return ctrl.Result{}, fmt.Errorf("failed to create ChangeTransferPolicy for branch %q: %w", environment.Branch, err)
		}
		ctps[i] = ctp
	}

	// Clean up orphaned ChangeTransferPolicies that are no longer in the environment list
	err = r.cleanupOrphanedChangeTransferPolicies(ctx, &ps, ctps)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to cleanup orphaned ChangeTransferPolicies: %w", err)
	}

	// Calculate the status of the PromotionStrategy. Updates ps in place.
	r.calculateStatus(&ps, ctps)

	// Check if any environments need to refresh their git notes.
	// SCM's do not send webhooks when git notes are pushed, so we need to
	// trigger CTP reconciliation when we detect stale NoteDrySha values.
	// This is done AFTER updating the PromotionStrategy status to avoid conflicts.
	// When CTPs reconcile and update their status, the .Owns() watch will automatically
	// trigger this PromotionStrategy to reconcile again.
	r.enqueueOutOfSyncCTPs(ctx, ps.UID, ctps)

	requeueDuration, err := settings.GetRequeueDuration[promoterv1alpha1.PromotionStrategyConfiguration](ctx, r.SettingsMgr)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get requeue duration for PromotionStrategy %q: %w", ps.Name, err)
	}

	return ctrl.Result{
		RequeueAfter: requeueDuration,
	}, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *PromotionStrategyReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	if err := mgr.GetFieldIndexer().IndexField(ctx, &promoterv1alpha1.CommitStatus{}, ".spec.sha", func(rawObj client.Object) []string {
		//nolint:forcetypeassert // type is guaranteed by the IndexField API
		cs := rawObj.(*promoterv1alpha1.CommitStatus)
		return []string{cs.Spec.Sha}
	}); err != nil {
		return fmt.Errorf("failed to set field index for .spec.sha: %w", err)
	}

	if err := RegisterGatePromotionStrategyRefFieldIndexes(ctx, mgr.GetFieldIndexer()); err != nil {
		return err
	}

	if err := utils.RegisterControllerOwnerUIDFieldIndex(ctx, mgr.GetFieldIndexer(), &promoterv1alpha1.ChangeTransferPolicy{}); err != nil {
		return fmt.Errorf("PromotionStrategy controller: %w", err)
	}

	// Use Direct methods to read configuration from the API server without cache during setup.
	// The cache is not started during SetupWithManager, so we must use the non-cached API reader.
	rateLimiter, err := settings.GetRateLimiterDirect[promoterv1alpha1.PromotionStrategyConfiguration, ctrl.Request](ctx, r.SettingsMgr)
	if err != nil {
		return fmt.Errorf("failed to get PromotionStrategy rate limiter: %w", err)
	}

	maxConcurrentReconciles, err := settings.GetMaxConcurrentReconcilesDirect[promoterv1alpha1.PromotionStrategyConfiguration](ctx, r.SettingsMgr)
	if err != nil {
		return fmt.Errorf("failed to get PromotionStrategy max concurrent reconciles: %w", err)
	}

	err = ctrl.NewControllerManagedBy(mgr).
		For(&promoterv1alpha1.PromotionStrategy{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Owns(&promoterv1alpha1.ChangeTransferPolicy{}).
		WithOptions(controller.Options{MaxConcurrentReconciles: maxConcurrentReconciles, RateLimiter: rateLimiter}).
		Complete(r)
	if err != nil {
		return fmt.Errorf("failed to create controller: %w", err)
	}
	return nil
}

func (r *PromotionStrategyReconciler) upsertChangeTransferPolicy(ctx context.Context, ps *promoterv1alpha1.PromotionStrategy, environment promoterv1alpha1.Environment, orderGateKey string) (*promoterv1alpha1.ChangeTransferPolicy, error) {
	logger := log.FromContext(ctx)

	ctpName, err := r.changeTransferPolicyName(ctx, ps, environment.Branch)
	if err != nil {
		return nil, err
	}

	// Build owner reference
	kind := reflect.TypeFor[promoterv1alpha1.PromotionStrategy]().Name()
	gvk := promoterv1alpha1.GroupVersion.WithKind(kind)

	// Build active commit status selectors
	activeCommitStatuses := make([]*acv1alpha1.CommitStatusSelectorApplyConfiguration, 0, len(environment.ActiveCommitStatuses)+len(ps.Spec.ActiveCommitStatuses))
	for _, cs := range environment.ActiveCommitStatuses {
		activeCommitStatuses = append(activeCommitStatuses, acv1alpha1.CommitStatusSelector().WithKey(cs.Key))
	}
	for _, cs := range ps.Spec.ActiveCommitStatuses {
		activeCommitStatuses = append(activeCommitStatuses, acv1alpha1.CommitStatusSelector().WithKey(cs.Key))
	}

	// Build proposed commit status selectors
	proposedCommitStatuses := make([]*acv1alpha1.CommitStatusSelectorApplyConfiguration, 0, len(environment.ProposedCommitStatuses)+len(ps.Spec.ProposedCommitStatuses))
	for _, cs := range environment.ProposedCommitStatuses {
		proposedCommitStatuses = append(proposedCommitStatuses, acv1alpha1.CommitStatusSelector().WithKey(cs.Key))
	}
	for _, cs := range ps.Spec.ProposedCommitStatuses {
		proposedCommitStatuses = append(proposedCommitStatuses, acv1alpha1.CommitStatusSelector().WithKey(cs.Key))
	}
	if orderGateKey != "" && !slices.ContainsFunc(proposedCommitStatuses, func(sel *acv1alpha1.CommitStatusSelectorApplyConfiguration) bool {
		return sel.Key != nil && *sel.Key == orderGateKey
	}) {
		proposedCommitStatuses = append(proposedCommitStatuses, acv1alpha1.CommitStatusSelector().WithKey(orderGateKey))
	}

	activePath := ps.Spec.ActivePath
	if environment.ActivePath != "" {
		activePath = environment.ActivePath
	}

	proposedBranch := fmt.Sprintf("%s-%s", environment.Branch, "next")
	if activePath != "" {
		proposedBranch = path.Join(proposedBranch, activePath)
	}

	// Build the spec
	ctpSpec := acv1alpha1.ChangeTransferPolicySpec().
		WithRepositoryReference(acv1alpha1.ObjectReference().WithName(ps.Spec.RepositoryReference.Name)).
		WithProposedBranch(proposedBranch).
		WithActiveBranch(environment.Branch).
		WithActiveCommitStatuses(activeCommitStatuses...).
		WithProposedCommitStatuses(proposedCommitStatuses...)

	if activePath != "" {
		ctpSpec = ctpSpec.WithActivePath(activePath)
	}

	if environment.AutoMerge != nil {
		ctpSpec = ctpSpec.WithAutoMerge(*environment.AutoMerge)
	}

	if ps.Spec.PullRequest != nil {
		prPolicy := acv1alpha1.PullRequestPolicySpec()
		if ps.Spec.PullRequest.Labels != nil {
			prPolicy = prPolicy.WithLabels(
				acv1alpha1.ScmLabelsSpec().WithExpression(ps.Spec.PullRequest.Labels.Expression))
		}
		ctpSpec = ctpSpec.WithPullRequest(prPolicy)
	}

	// Build the apply configuration
	ctpLabels := utils.StampInstanceIDLabel(map[string]string{
		promoterv1alpha1.PromotionStrategyLabel: utils.KubeSafeLabel(ps.Name),
		promoterv1alpha1.EnvironmentLabel:       utils.KubeSafeLabel(environment.Branch),
	})
	ctpApply := acv1alpha1.ChangeTransferPolicy(ctpName, ps.Namespace).
		WithLabels(ctpLabels).
		WithOwnerReferences(acmetav1.OwnerReference().
			WithAPIVersion(gvk.GroupVersion().String()).
			WithKind(gvk.Kind).
			WithName(ps.Name).
			WithUID(ps.UID).
			WithController(true).
			WithBlockOwnerDeletion(true)).
		WithSpec(ctpSpec)

	// Apply using Server-Side Apply with Patch to get the result directly
	ctp := &promoterv1alpha1.ChangeTransferPolicy{}
	ctp.Name = ctpName
	ctp.Namespace = ps.Namespace
	if err := r.Patch(ctx, ctp, utils.ApplyPatch{ApplyConfig: ctpApply}, client.FieldOwner(constants.PromotionStrategyControllerFieldOwner), client.ForceOwnership); err != nil {
		return nil, fmt.Errorf("failed to apply ChangeTransferPolicy %q: %w", ctpName, err)
	}

	logger.V(4).Info("Applied ChangeTransferPolicy")

	return ctp, nil
}

// changeTransferPolicyName returns the name of ps's ChangeTransferPolicy for branch:
// utils.ChangeTransferPolicyNameForEnvironment, unless ps still controls a busy ChangeTransferPolicy for
// branch under its legacy name. That policy keeps its name until it has no PullRequest and no
// RestoreActiveCommit. Switching then lets cleanupOrphanedChangeTransferPolicies delete it with nothing in
// flight: deleting a policy deletes its PullRequests, which closes their SCM pull requests, and its
// RestoreActiveCommits.
//
// TODO(1.0): remove the legacy name fallback and use utils.ChangeTransferPolicyNameForEnvironment directly.
// Before then, a release must move any remaining busy policies to their new names.
func (r *PromotionStrategyReconciler) changeTransferPolicyName(ctx context.Context, ps *promoterv1alpha1.PromotionStrategy, branch string) (string, error) {
	name := utils.ChangeTransferPolicyNameForEnvironment(ps.Name, branch)
	legacyName := utils.LegacyChangeTransferPolicyName(ps.Name, branch)
	if r.legacyChangeTransferPolicyNameOnly != nil && r.legacyChangeTransferPolicyNameOnly(ps) {
		return legacyName, nil
	}
	if legacyName == name {
		return name, nil
	}

	existing := &promoterv1alpha1.ChangeTransferPolicy{}
	err := r.Get(ctx, client.ObjectKey{Namespace: ps.Namespace, Name: name}, existing)
	if err == nil {
		return name, nil
	}
	if !k8serrors.IsNotFound(err) {
		return "", fmt.Errorf("failed to get ChangeTransferPolicy %q: %w", name, err)
	}

	err = r.Get(ctx, client.ObjectKey{Namespace: ps.Namespace, Name: legacyName}, existing)
	if k8serrors.IsNotFound(err) {
		return name, nil
	}
	if err != nil {
		return "", fmt.Errorf("failed to get ChangeTransferPolicy %q: %w", legacyName, err)
	}
	// Legacy names could collide, so the policy under one may belong to another strategy or branch.
	if !metav1.IsControlledBy(existing, ps) || existing.Spec.ActiveBranch != branch || !existing.DeletionTimestamp.IsZero() {
		return name, nil
	}
	busy, err := changeTransferPolicyBusy(ctx, r.Client, existing)
	if err != nil {
		return "", err
	}
	if busy {
		return legacyName, nil
	}
	return name, nil
}

// changeTransferPolicyBusy reports whether ctp has a PullRequest or a RestoreActiveCommit, including ones
// being deleted, which deleting ctp would disrupt.
func changeTransferPolicyBusy(ctx context.Context, reader client.Reader, ctp *promoterv1alpha1.ChangeTransferPolicy) (bool, error) {
	var prs promoterv1alpha1.PullRequestList
	if err := reader.List(ctx, &prs, ctpPullRequestListOptions(ctp)); err != nil {
		return false, fmt.Errorf("failed to list PullRequests for ChangeTransferPolicy %q: %w", ctp.Name, err)
	}
	if len(prs.Items) > 0 {
		return true, nil
	}
	restores, err := restoreActiveCommitsSelectingPolicy(ctx, reader, ctp, true)
	if err != nil {
		return false, err
	}
	return len(restores) > 0, nil
}

// cleanupOrphanedChangeTransferPolicies deletes ChangeTransferPolicies that are owned by this PromotionStrategy
// but are not in the current list of valid CTPs (i.e., they correspond to removed or renamed environments).
//
//nolint:dupl // Similar to TimedCommitStatus cleanup but works with different types
func (r *PromotionStrategyReconciler) cleanupOrphanedChangeTransferPolicies(ctx context.Context, ps *promoterv1alpha1.PromotionStrategy, validCtps []*promoterv1alpha1.ChangeTransferPolicy) error {
	logger := log.FromContext(ctx)

	// Create a set of valid CTP names for quick lookup
	validCtpNames := make(map[string]bool)
	for _, ctp := range validCtps {
		validCtpNames[ctp.Name] = true
	}

	// List the CTPs this PromotionStrategy controls and labels. Only controlled CTPs can be deleted
	// below, so use the controller-owner index rather than scanning every CTP in the namespace.
	var ctpList promoterv1alpha1.ChangeTransferPolicyList
	err := r.List(ctx, &ctpList,
		client.InNamespace(ps.Namespace),
		client.MatchingFields{utils.ControllerOwnerUIDField: string(ps.GetUID())},
		client.MatchingLabels{promoterv1alpha1.PromotionStrategyLabel: utils.KubeSafeLabel(ps.Name)},
	)
	if err != nil {
		return fmt.Errorf("failed to list ChangeTransferPolicies: %w", err)
	}

	// Delete CTPs that are not in the valid list
	for _, ctp := range ctpList.Items {
		// Skip if this CTP is in the valid list
		if validCtpNames[ctp.Name] {
			continue
		}

		// Verify this CTP is owned by this PromotionStrategy before deleting
		if !metav1.IsControlledBy(&ctp, ps) {
			logger.V(4).Info("Skipping ChangeTransferPolicy not owned by this PromotionStrategy",
				"ctpName", ctp.Name,
				"promotionStrategy", ps.Name)
			continue
		}

		// Delete the orphaned CTP
		logger.Info("Deleting orphaned ChangeTransferPolicy",
			"ctpName", ctp.Name,
			"promotionStrategy", ps.Name,
			"namespace", ps.Namespace)

		if err := r.Delete(ctx, &ctp); err != nil {
			if k8serrors.IsNotFound(err) {
				// Already deleted, which is fine
				logger.V(4).Info("ChangeTransferPolicy already deleted", "ctpName", ctp.Name)
				continue
			}
			return fmt.Errorf("failed to delete orphaned ChangeTransferPolicy %q: %w", ctp.Name, err)
		}

		r.Recorder.Eventf(ps, nil, "Normal", constants.OrphanedChangeTransferPolicyDeletedReason, "CleaningOrphanedResources", constants.OrphanedChangeTransferPolicyDeletedMessage, ctp.Name)
	}

	return nil
}

// calculateStatus calculates the status of the PromotionStrategy based on the ChangeTransferPolicies.
// ps.Spec.Environments must be the same length and in the same order as ctps.
// This function updates ps.Status.Environments to be the same length and order as ps.Spec.Environments.
func (r *PromotionStrategyReconciler) calculateStatus(ps *promoterv1alpha1.PromotionStrategy, ctps []*promoterv1alpha1.ChangeTransferPolicy) {
	// Reconstruct current environment state based on ps.Environments order. Dropped environments will effectively be
	// deleted, and new environments will be added as empty statuses. Those new environments will be populated in the
	// ctp loop.
	environmentStatuses := make([]promoterv1alpha1.EnvironmentStatus, len(ps.Spec.Environments))
	for i, environment := range ps.Spec.Environments {
		for _, environmentStatus := range ps.Status.Environments {
			if environmentStatus.Branch == environment.Branch {
				environmentStatuses[i] = environmentStatus
				break
			}
		}
	}
	ps.Status.Environments = environmentStatuses

	for i, ctp := range ctps {
		// Update fields individually to avoid overwriting existing fields.
		ps.Status.Environments[i].Branch = ctp.Spec.ActiveBranch
		ps.Status.Environments[i].Active = ctp.Status.Active
		ps.Status.Environments[i].Proposed = ctp.Status.Proposed
		ps.Status.Environments[i].PullRequest = ctp.Status.PullRequest

		// TODO: actually implement keeping track of healthy dry sha's
		// We only want to keep the last 10 healthy dry sha's
		if i < len(ps.Status.Environments) && len(ps.Status.Environments[i].LastHealthyDryShas) > 10 {
			ps.Status.Environments[i].LastHealthyDryShas = ps.Status.Environments[i].LastHealthyDryShas[:10]
		}
	}

	utils.InheritNotReadyConditionFromObjects(ps, promoterConditions.ChangeTransferPolicyNotReady, ctps...)
}

// enqueueOutOfSyncCTPs checks if all CTPs have the same effective dry SHA
// (Note.DrySha if set, otherwise Proposed.Dry.Sha). If they differ, the CTPs with
// different values need to reconcile to fetch updated git notes or proposed dry sha. This is needed
// because GitHub doesn't send webhooks when git notes are pushed.
//
// Once any environment reports a non-empty Note.DrySha, the PromotionStrategy UID
// is remembered for the lifetime of this controller process as using a note-based
// hydrator. From then on, any sibling without a proposed note is also out of sync,
// even when its Proposed.Dry.Sha fallback equals the batch target.
//
// Target selection: the target is the effective dry SHA of the CTP with the newest
// proposed hydrated commit — the environment with the freshest knowledge of hydrator
// output. Using the effective (note-preferred) SHA rather than the hydrator.metadata file
// means a no-op hydration (git note updated to a newer dry SHA without a new commit)
// moves the target too, so environments whose notes lag behind a sibling's are the ones
// nudged, and a batch where every note already agrees is left alone.
//
// Retry control: a triggered reconcile refetches the branch and its git notes; if the
// disagreement is unchanged afterwards, git held nothing the status hadn't already seen
// at that moment. The note the disagreement is waiting on may still land shortly after
// (note pushes have no webhooks), so the same disagreement gets one immediate enqueue
// plus a chained series of threshold-spaced delayed retries that continue until the
// gap changes or the CTP converges. A changed disagreement (a fetched note, a new
// target) starts a fresh chain and is nudged promptly again.
func (r *PromotionStrategyReconciler) enqueueOutOfSyncCTPs(
	ctx context.Context,
	promotionStrategyUID types.UID,
	ctps []*promoterv1alpha1.ChangeTransferPolicy,
) {
	// Initialize state map lazily
	if r.enqueueStates == nil {
		r.enqueueStateMutex.Lock()
		if r.enqueueStates == nil {
			r.enqueueStates = make(map[client.ObjectKey]*ctpEnqueueState)
		}
		r.enqueueStateMutex.Unlock()

		r.startCleanupTimer()
	}

	// Get the effective proposed dry SHA for each CTP (Note.DrySha if set, else Proposed.Dry.Sha).
	getEffectiveProposedDrySha := func(ctp *promoterv1alpha1.ChangeTransferPolicy) string {
		if ctp.Status.Proposed.Note != nil && ctp.Status.Proposed.Note.DrySha != "" {
			return ctp.Status.Proposed.Note.DrySha
		}
		return ctp.Status.Proposed.Dry.Sha
	}
	getProposedNoteDrySha := func(ctp *promoterv1alpha1.ChangeTransferPolicy) string {
		if ctp.Status.Proposed.Note == nil {
			return ""
		}
		return ctp.Status.Proposed.Note.DrySha
	}

	for _, ctp := range ctps {
		if getProposedNoteDrySha(ctp) != "" {
			r.noteBasedHydratorPromotionStrategies.Store(promotionStrategyUID, struct{}{})
			break
		}
	}
	_, usesNoteBasedHydrator := r.noteBasedHydratorPromotionStrategies.Load(promotionStrategyUID)

	// Find the newest effective proposed dry SHA — from the CTP with the newest proposed
	// hydrated commit. CTPs whose own effective proposed dry SHA doesn't match need to
	// reconcile to fetch the updated git note. A single-environment strategy can never
	// disagree with itself: its own effective SHA is the batch target.
	var newestEffectiveProposedDrySha string
	var newestTime metav1.Time
	for _, ctp := range ctps {
		ctpEffectiveProposedDrySha := getEffectiveProposedDrySha(ctp)
		if ctpEffectiveProposedDrySha == "" {
			continue
		}
		commitTime := ctp.Status.Proposed.Hydrated.CommitTime
		if newestEffectiveProposedDrySha == "" || commitTime.After(newestTime.Time) {
			newestEffectiveProposedDrySha = ctpEffectiveProposedDrySha
			newestTime = commitTime
		}
	}

	if newestEffectiveProposedDrySha == "" {
		return
	}

	// Consider enqueuing reconcile for CTPs whose effective proposed dry SHA differs
	// from the batch target. Rate limiting in handleRateLimitedEnqueue spaces retries
	// of the same disagreement to one enqueue per threshold.
	for _, ctp := range ctps {
		ctpEffectiveProposedDrySha := getEffectiveProposedDrySha(ctp)
		proposedNoteMissing := usesNoteBasedHydrator && getProposedNoteDrySha(ctp) == ""
		// Matching effective SHAs is not enough once this PromotionStrategy has used
		// notes: Proposed.Dry.Sha can equal the target while Proposed.Note is still
		// unset, so the CTP has not actually fetched the hydrator note.
		if ctpEffectiveProposedDrySha == newestEffectiveProposedDrySha && !proposedNoteMissing {
			r.markConverged(client.ObjectKey{Namespace: ctp.Namespace, Name: ctp.Name})
			continue
		}

		// Add SHA information to context for logging
		ctxWithLog := log.IntoContext(ctx, log.FromContext(ctx).WithValues(
			"ctpEffectiveProposedDrySha", ctpEffectiveProposedDrySha,
			"newestEffectiveProposedDrySha", newestEffectiveProposedDrySha,
			"proposedNoteMissing", proposedNoteMissing,
		))
		r.handleRateLimitedEnqueue(ctxWithLog, ctp, ctpDisagreement{
			ctpEffectiveProposedDrySha:    ctpEffectiveProposedDrySha,
			newestEffectiveProposedDrySha: newestEffectiveProposedDrySha,
		})
	}
}

// startCleanupTimer starts a self-rescheduling background timer to remove stale entries
// from the enqueueStates map, preventing memory leaks from deleted CTPs.
func (r *PromotionStrategyReconciler) startCleanupTimer() {
	// Memory footprint per entry (64-bit system, measured with unsafe.Sizeof):
	//   - client.ObjectKey (2 strings): ~96 bytes
	//       * Struct: 32 bytes (2 string headers, 16 bytes each)
	//       * String content: namespace (32 chars) + name (32 chars) = 64 bytes
	//   - *ctpEnqueueState pointer: 8 bytes
	//   - ctpEnqueueState struct: ~80 bytes
	//       * 2x time.Time: 48 bytes
	//       * ctpDisagreement (2 string headers): 32 bytes
	//   - ctpDisagreement string content: 2 SHAs at 40-64 chars = ~80-128 bytes
	//   - Map overhead: ~8 bytes per entry
	//   Total: ~300 bytes per CTP. The disagreement is a single value overwritten on
	//   each enqueue, never an accumulating set, so entries do not grow over time.
	//
	// Memory bounds (assuming 32-char namespace and name):
	//   - 100 stale entries = ~30 KB
	//   - 1,000 stale entries = ~300 KB
	//   - 10,000 stale entries = ~3 MB
	//
	// With 1 hour cleanup interval, worst case is 1 hour of deleted CTPs in memory.
	var scheduleCleanup func()
	scheduleCleanup = func() {
		time.AfterFunc(1*time.Hour, func() {
			r.enqueueStateMutex.Lock()
			for key, state := range r.enqueueStates {
				// Sweep on lastSeenTime, not lastEnqueueTime. A live disagreement is
				// still considered on every PromotionStrategy reconcile, which keeps
				// lastSeenTime fresh. Entries go stale here only when the enqueue
				// decision stops considering the CTP — it was deleted, its
				// PromotionStrategy is gone, or it converged with the target
				// (harmless to sweep: a future disagreement re-arms from a fresh
				// entry anyway). A stranded retry chain then sees a missing state
				// and stops.
				if time.Since(state.lastSeenTime) > 1*time.Hour {
					delete(r.enqueueStates, key)
				}
			}
			r.enqueueStateMutex.Unlock()
			scheduleCleanup() // Reschedule for next hour
		})
	}
	scheduleCleanup()
}

// handleRateLimitedEnqueue nudges a CTP to reconcile for the given disagreement, rate
// limited so the same CTP is not enqueued more than once per threshold (15s by default).
//
// A disagreement that differs from the one the CTP is currently armed for (a brand-new
// gap, a fetched note, a new target) starts a fresh retry chain and enqueues
// right away — unless the CTP was enqueued within the threshold, in which case the
// immediate nudge is skipped and the chain delivers it on its first tick. That tick is a
// full threshold after the chain starts (not just the time remaining in the rate-limit
// window), so a deferred first nudge can land up to nearly two thresholds after the
// previous enqueue; this is acceptable because the note being waited on typically lands
// within that window anyway. A disagreement identical to the one already armed is left to
// the existing chain, so it is ignored here. The chain (see startRetryChain) owns all
// subsequent re-nudging and its own termination; this function never schedules directly.
func (r *PromotionStrategyReconciler) handleRateLimitedEnqueue(
	ctx context.Context,
	ctp *promoterv1alpha1.ChangeTransferPolicy,
	disagreement ctpDisagreement,
) {
	enqueueThreshold := r.enqueueThreshold
	if enqueueThreshold <= 0 {
		enqueueThreshold = defaultEnqueueThreshold
	}

	logger := log.FromContext(ctx)
	now := time.Now()
	key := client.ObjectKey{Namespace: ctp.Namespace, Name: ctp.Name}

	r.enqueueStateMutex.Lock()
	state := r.getOrCreateState(key)
	state.lastSeenTime = now
	if state.lastDisagreement == disagreement {
		// Already armed for this exact disagreement: a retry chain is ticking. There
		// is nothing to do here until the disagreement changes or the CTP converges.
		r.enqueueStateMutex.Unlock()
		logger.V(4).Info("Enqueue skipped, already armed for this disagreement", "ctp", ctp.Name)
		return
	}
	state.lastDisagreement = disagreement
	rateLimited := now.Sub(state.lastEnqueueTime) < enqueueThreshold
	r.enqueueStateMutex.Unlock()

	// Start a fresh chain for the new disagreement, then enqueue immediately unless the
	// CTP was nudged within the rate-limit window — in which case the chain's first tick
	// delivers the nudge once the window elapses. The chain keeps nudging on the
	// threshold until the disagreement changes or the CTP converges.
	if rateLimited {
		logger.V(4).Info("Rate limited, deferring enqueue to retry chain", "ctp", ctp.Name)
	} else {
		logger.V(4).Info("Enqueueing out-of-sync CTP", "ctp", ctp.Name)
		r.enqueue(key)
	}
	r.startRetryChain(ctx, key, disagreement)
}

// getOrCreateState returns the enqueue state for key, creating it if absent. Callers must
// hold enqueueStateMutex.
func (r *PromotionStrategyReconciler) getOrCreateState(key client.ObjectKey) *ctpEnqueueState {
	state := r.enqueueStates[key]
	if state == nil {
		state = &ctpEnqueueState{}
		r.enqueueStates[key] = state
	}
	return state
}

// enqueue records the enqueue time and triggers a CTP reconcile. Callers must NOT hold
// enqueueStateMutex.
func (r *PromotionStrategyReconciler) enqueue(key client.ObjectKey) {
	r.enqueueStateMutex.Lock()
	r.getOrCreateState(key).lastEnqueueTime = time.Now()
	r.enqueueStateMutex.Unlock()

	if r.EnqueueCTP != nil {
		r.EnqueueCTP(key.Namespace, key.Name)
	}
}

// startRetryChain re-nudges a CTP every threshold until the disagreement changes or the
// CTP converges. It exists because SCMs send no webhook for git-note pushes: the note a
// disagreement is waiting on may land in the seconds after a reconcile, and at a long CTP
// requeue interval that would otherwise be the only retry. Each tick re-nudges only while
// lastDisagreement still equals the disagreement the chain was armed with; a changed
// disagreement (new chain), convergence (cleared), or a swept map entry makes the tick a
// no-op and ends the chain. lastSeenTime is not refreshed here: only the enqueue decision
// (handleRateLimitedEnqueue / markConverged) does, so a deleted CTP's entry goes stale
// and the stranded chain stops after cleanup.
func (r *PromotionStrategyReconciler) startRetryChain(
	ctx context.Context,
	key client.ObjectKey,
	disagreement ctpDisagreement,
) {
	enqueueThreshold := r.enqueueThreshold
	if enqueueThreshold <= 0 {
		enqueueThreshold = defaultEnqueueThreshold
	}
	logger := log.FromContext(ctx)

	time.AfterFunc(enqueueThreshold, func() {
		r.enqueueStateMutex.Lock()
		state := r.enqueueStates[key]
		stale := state == nil || state.lastDisagreement != disagreement
		r.enqueueStateMutex.Unlock()

		if stale {
			// The disagreement changed, the CTP converged, or the entry was swept;
			// a newer chain, if any, owns it.
			return
		}

		logger.V(4).Info("Retrying enqueue for unchanged disagreement",
			"ctp", key.Name)
		r.enqueue(key)
		r.startRetryChain(ctx, key, disagreement)
	})
}

// markConverged clears the retry chain for a CTP whose effective dry SHA now matches the
// batch target. Zeroing lastDisagreement makes the running chain's next tick a no-op
// (see startRetryChain); lastSeenTime is refreshed so the cleanup sweep does not evict a
// still-live entry.
func (r *PromotionStrategyReconciler) markConverged(key client.ObjectKey) {
	r.enqueueStateMutex.Lock()
	defer r.enqueueStateMutex.Unlock()

	state := r.enqueueStates[key]
	if state == nil {
		return
	}

	state.lastSeenTime = time.Now()
	state.lastDisagreement = ctpDisagreement{}
}
