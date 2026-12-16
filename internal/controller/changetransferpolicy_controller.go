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
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/argoproj-labs/gitops-promoter/internal/git"
	"github.com/argoproj-labs/gitops-promoter/internal/gitauth"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
	k8s_errors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	acmetav1 "k8s.io/client-go/applyconfigurations/meta/v1"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/controller"

	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	acv1alpha1 "github.com/argoproj-labs/gitops-promoter/applyconfiguration/api/v1alpha1"
	prlabels "github.com/argoproj-labs/gitops-promoter/internal/labels"
	promoterConditions "github.com/argoproj-labs/gitops-promoter/internal/types/conditions"
)

// CTPEnqueueFunc is a function type that can be used to enqueue CTP reconcile requests
// without modifying the CTP object. This is used by other controllers (like PromotionStrategy)
// to trigger CTP reconciliation without causing object conflicts.
type CTPEnqueueFunc func(namespace, name string)

// ChangeTransferPolicyReconciler reconciles a ChangeTransferPolicy object
type ChangeTransferPolicyReconciler struct {
	client.Client
	Recorder    events.EventRecorder
	Scheme      *runtime.Scheme
	SettingsMgr *settings.Manager

	// enqueueFunc is set during SetupWithManager and can be retrieved via GetEnqueueFunc.
	// It allows other controllers to enqueue CTP reconcile requests.
	enqueueFunc CTPEnqueueFunc

	// EnqueuePR wakes the PullRequest controller without patching the PR object.
	EnqueuePR PREnqueueFunc

	// EnqueueCTPH wakes the ChangeTransferPolicyHistory controller without patching the
	// ChangeTransferPolicyHistory object. Used after writing a promotion-history git note so the
	// history status reflects the merged pull request without waiting for the next requeue.
	EnqueueCTPH CTPHEnqueueFunc

	// legacyPullRequestNameOnly, when set and true for a policy, makes the policy name its PullRequest only
	// the way releases before 0.52 did. Tests set it to run rollback recovery against that behavior.
	//
	// TODO(1.0): remove with the legacy PullRequest name fallback.
	legacyPullRequestNameOnly func(*promoterv1alpha1.ChangeTransferPolicy) bool

	labelEvaluator prlabels.Evaluator
}

// GetEnqueueFunc returns a function that can be used to enqueue CTP reconcile requests.
// This should be called after SetupWithManager has been called.
func (r *ChangeTransferPolicyReconciler) GetEnqueueFunc() CTPEnqueueFunc {
	return r.enqueueFunc
}

//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=changetransferpolicies,verbs=get;list;watch;update
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=changetransferpolicies/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=changetransferpolicies/finalizers,verbs=update
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=pullrequests,verbs=get;list;watch;patch;create
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=pullrequests/finalizers,verbs=update
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=changetransferpolicyhistories,verbs=get;list;watch;create;patch;delete
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=restoreactivecommits,verbs=get;list;watch;update;patch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=commitstatuses,verbs=get;list;watch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=promotionstrategies,verbs=get;list;watch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=gitrepositories,verbs=get;list;watch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=scmproviders,verbs=get;list;watch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=clusterscmproviders,verbs=get;list;watch
//+kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
// TODO(user): Modify the Reconcile function to compare the state specified by
// the ChangeTransferPolicy object against the actual cluster state, and then
// perform operations to make the cluster state reflect the state specified by
// the user.
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.17.2/pkg/reconcile
func (r *ChangeTransferPolicyReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error) {
	logger := log.FromContext(ctx)
	logger.Info("Reconciling ChangeTransferPolicy")
	startTime := time.Now()

	var ctp promoterv1alpha1.ChangeTransferPolicy
	// This function applies the resource status via Server-Side Apply at the end of the reconciliation. Don't write status manually.
	var previousReady *metav1.Condition
	defer utils.HandleReconciliationResult(ctx, startTime, &ctp, r.Client, r.Recorder, constants.ChangeTransferPolicyControllerFieldOwner, &result, &err, &previousReady)

	err = r.Get(ctx, req.NamespacedName, &ctp, &client.GetOptions{})
	if err != nil {
		if k8s_errors.IsNotFound(err) {
			logger.Info("ChangeTransferPolicy not found")
			return ctrl.Result{}, nil
		}

		logger.Error(err, "failed to get ChangeTransferPolicy")
		return ctrl.Result{}, fmt.Errorf("failed to get ChangeTransferPolicy: %w", err)
	}

	if deleted, err := r.handleFinalizer(ctx, &ctp); err != nil || deleted {
		return ctrl.Result{}, err
	}

	// Remove any existing Ready condition. We want to start fresh.
	previousReady = utils.RemoveReadyCondition(&ctp)

	if err := ensureControllerInstanceIDStable(ctx, r.SettingsMgr); err != nil {
		return ctrl.Result{}, err
	}

	// Before anything that needs the SCM or git: a cancelled restore must not wait for those to work.
	if err := r.releaseUnwrittenRestoreActiveCommits(ctx, &ctp); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to release cancelled RestoreActiveCommits: %w", err)
	}

	if err := r.upsertChangeTransferPolicyHistory(ctx, &ctp); err != nil {
		return ctrl.Result{}, err
	}

	scmProvider, secret, err := utils.GetScmProviderAndSecretFromRepositoryReference(ctx, r.Client, r.SettingsMgr, ctp.Spec.RepositoryReference, &ctp)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get ScmProvider and secret for repo %q: %w", ctp.Spec.RepositoryReference.Name, err)
	}

	gitAuthProvider, err := gitauth.CreateGitOperationsProvider(ctx, r.Client, scmProvider, secret, client.ObjectKey{Namespace: ctp.Namespace, Name: ctp.Spec.RepositoryReference.Name})
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to create git auth provider for ScmProvider %q: %w", scmProvider.GetName(), err)
	}
	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, r.Client, client.ObjectKey{Namespace: ctp.GetNamespace(), Name: ctp.Spec.RepositoryReference.Name})
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get GitRepository: %w", err)
	}
	gitOperations := git.NewEnvironmentOperations(gitRepo, gitAuthProvider, ctp.Namespace+"/"+ctp.Name)

	// TODO: could probably short circuit the clone and use an ls-remote to compare the sha's of the current ctp status,
	// this would help with slamming the git provider with clone requests on controller restarts.

	err = gitOperations.CloneRepo(ctx)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to clone repo %q: %w", ctp.Spec.RepositoryReference.Name, err)
	}

	// A single ls-remote records the remote tips of both branches and both notes refs. FetchNotes and
	// GetBranchSha below use it to skip fetching anything whose local copy already matches the remote,
	// so a reconcile where nothing moved costs one network round trip. On failure they probe on their own.
	if err := gitOperations.SnapshotRemoteRefs(ctx, ctp.Spec.ProposedBranch, ctp.Spec.ActiveBranch); err != nil {
		logger.V(4).Info("failed to snapshot remote refs, falling back to per-ref probes", "error", err)
	}

	// Fetch git notes for hydrator metadata (used to track hydration completion)
	err = gitOperations.FetchNotes(ctx)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to fetch git notes: %w", err)
	}

	// Handle PR finalizer removal if PR is being deleted and CTP status is already synced. This must run after
	// CloneRepo because it writes the promotion-history git note before releasing the PR, and building that note
	// reads the merge commit out of the local clone (hydrator metadata blob, commit time, parents). Requiring a
	// working clone for finalizer removal is acceptable since promotion as a whole is blocked when git is
	// unreachable, and handleCTPCleanupOnDelete remains the note-free escape hatch when the CTP itself is deleted.
	if err := r.handlePRFinalizerRemoval(ctx, &ctp, gitOperations); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to handle PR finalizer removal: %w", err)
	}

	// Snapshot the persisted status (from the Get above) before calculateStatus overwrites it,
	// so promotion lifecycle events can be emitted only on actual state transitions.
	var prevStatus promoterv1alpha1.ChangeTransferPolicyStatus
	ctp.Status.DeepCopyInto(&prevStatus)
	err = r.calculateStatus(ctx, &ctp, gitOperations)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to calculate ChangeTransferPolicy status: %w", err)
	}
	r.emitPromotionLifecycleEvents(&ctp, &prevStatus)

	// Checked against prevStatus, the persisted status, so a RestoreActiveCommit is released only once
	// its outcome is durably recorded (see releaseRestoreActiveCommits).
	holding, err := r.releaseRestoreActiveCommits(ctx, &ctp, &prevStatus, gitOperations)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to release RestoreActiveCommits: %w", err)
	}

	promotions, err := r.knownPromotions(ctx, &ctp)
	if err != nil {
		return ctrl.Result{}, err
	}

	gate, err := evaluateRevertGate(ctx, &ctp, holding, promotions, gitOperations)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to evaluate revert gate: %w", err)
	}
	ctp.Status.Restore = gate.restoreStatus()

	r.markRollbackInForce(ctx, &ctp, gate, gitOperations)

	// Record older rollbacks (below the active tip) as restores in their promotion-history notes, so
	// history shows every rollback whoever wrote it. This never gates promotion, so a failure is only
	// logged; the next reconcile tries again.
	if marked, err := gitOperations.BackfillRestoreNotes(ctx, ctp.Status.Active.Hydrated.Sha, ctp.Spec.ActiveBranch, ctp.Spec.ActivePath, promotions...); err != nil {
		logger.Error(err, "Failed to record earlier rollbacks of the active branch as restores", "branch", ctp.Spec.ActiveBranch)
	} else if marked > 0 && firstBackfillWake(client.ObjectKeyFromObject(&ctp), ctp.Status.Active.Hydrated.Sha) {
		logger.Info("Recorded earlier rollbacks of the active branch as restores", "branch", ctp.Spec.ActiveBranch, "count", marked)
		// The history rebuild reads these notes; without a wake it waits for its periodic requeue.
		r.enqueueChangeTransferPolicyHistory(&ctp)
	}

	mergedProposedBranch, err := r.gitMergeStrategyOurs(ctx, gitOperations, &ctp)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to git merge for conflict resolution: %w", err)
	}

	// gitMergeStrategyOurs just pushed a new commit to the proposed branch (origin/<proposedBranch>
	// is now ahead of ctp.Status.Proposed.Hydrated.Sha, which calculateStatus set before the merge
	// ran). Returning to the workqueue here lets the next reconcile re-derive Status.Proposed via
	// the normal calculateStatus path so PR.Spec.MergeSha matches origin/<proposedBranch> on the
	// very next attempt. Otherwise we would patch the PR with the pre-merge sha on this reconcile,
	// the PullRequest controller would fail to merge with a sha-mismatch error, and we would burn
	// at least one extra SCM merge call per conflict-resolved promotion before recovering.
	if mergedProposedBranch {
		return ctrl.Result{RequeueAfter: 100 * time.Millisecond}, nil
	}

	pr, err := r.createOrUpdatePullRequest(ctx, &ctp, gitOperations, gate)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to set promotion state: %w", err)
	}

	if pr != nil {
		utils.InheritNotReadyConditionFromObjects(&ctp, promoterConditions.PullRequestNotReady, pr)
	}

	pr, err = r.mergePullRequests(ctx, &ctp, gate)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to merge pull requests: %w", err)
	}

	if pr != nil {
		utils.InheritNotReadyConditionFromObjects(&ctp, promoterConditions.PullRequestNotReady, pr)
	}

	requeueDuration, err := r.requeueDuration(ctx, &ctp, holding, gitOperations)
	if err != nil {
		return ctrl.Result{}, err
	}

	return ctrl.Result{
		RequeueAfter: requeueDuration,
	}, nil
}

// requeueDuration is how long until the next reconcile: the configured interval, or
// restoreReleaseRequeue when the status this reconcile computed records a restore whose
// RestoreActiveCommit is in holding. That RestoreActiveCommit is released by the next reconcile, and
// nothing changes on it in between to trigger one.
func (r *ChangeTransferPolicyReconciler) requeueDuration(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, holding []promoterv1alpha1.RestoreActiveCommit, gitOperations *git.EnvironmentOperations) (time.Duration, error) {
	requeueDuration, err := settings.GetRequeueDuration[promoterv1alpha1.ChangeTransferPolicyConfiguration](ctx, r.SettingsMgr)
	if err != nil {
		return 0, fmt.Errorf("failed to get global promotion configuration: %w", err)
	}
	releaseNext, err := anyRestoreActiveCommitRecorded(ctx, holding, &ctp.Status, gitOperations)
	if err != nil {
		return 0, fmt.Errorf("failed to check RestoreActiveCommits against the new status: %w", err)
	}
	if releaseNext {
		return min(requeueDuration, restoreReleaseRequeue), nil
	}
	return requeueDuration, nil
}

// restoreReleaseRequeue is how soon a ChangeTransferPolicy reconciles again after recording a restore
// whose RestoreActiveCommit is still waiting to be released.
const restoreReleaseRequeue = 100 * time.Millisecond

// getFirstTrailerValue returns the first value for a given trailer key, or an empty string if not found.
func getFirstTrailerValue(trailers map[string][]string, key string) string {
	if values, ok := trailers[key]; ok && len(values) > 0 {
		return values[0]
	}
	return ""
}

func encodeTrailerDescription(description string) (string, error) {
	encoded, err := json.Marshal(description)
	if err != nil {
		return "", fmt.Errorf("encode commit status description: %w", err)
	}
	return string(encoded), nil
}

func addCommitStatusTrailers(commitTrailers trailers, prefix string, statuses []promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase) error {
	for _, status := range statuses {
		commitTrailers[prefix+status.Key+"-phase"] = status.Phase
		commitTrailers[prefix+status.Key+"-url"] = status.Url
		if status.Description == "" {
			continue
		}
		encoded, err := encodeTrailerDescription(status.Description)
		if err != nil {
			return err
		}
		commitTrailers[prefix+status.Key+"-description"] = encoded
	}
	return nil
}

// TODO: if rollbacks ever land through pull requests, keep Promoter-restored-from in the pull request's
// commit message (do not strip it here), so the merge commit is recognized as a restore (D3).
func removeKnownTrailers(input string) string {
	toRemove := []string{
		constants.TrailerPullRequestID,
		constants.TrailerPullRequestSourceBranch,
		constants.TrailerPullRequestTargetBranch,
		constants.TrailerPullRequestCreationTime,
		constants.TrailerPullRequestMergeTime,
		constants.TrailerPullRequestUrl,
		constants.TrailerCommitStatusActivePrefix,
		constants.TrailerCommitStatusProposedPrefix,
		constants.TrailerShaHydratedActive,
		constants.TrailerShaHydratedProposed,
		constants.TrailerShaDryActive,
		constants.TrailerShaDryProposed,
		constants.TrailerMergeCommitSnapshotMismatch,
		constants.TrailerRestoredFrom,
		constants.TrailerRestoreUnblockedAt,
	}

	lines := strings.Split(input, "\n")
	filtered := make([]string, 0, len(lines))

	for _, line := range lines {
		shouldKeep := true
		for _, rm := range toRemove {
			if strings.HasPrefix(line, rm) {
				shouldKeep = false
				break
			}
		}
		if shouldKeep {
			filtered = append(filtered, line)
		}
	}

	result := strings.Join(filtered, "\n")
	result = strings.TrimSpace(result)
	return result
}

// SetupWithManager sets up the controller with the Manager.
func (r *ChangeTransferPolicyReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	// The hydrated-SHA indexes map a CommitStatus (by its SHA) to the policies that read it, for the
	// CommitStatus watch below. The webhook server uses them too.
	if err := mgr.GetFieldIndexer().IndexField(ctx, &promoterv1alpha1.ChangeTransferPolicy{}, ctpProposedHydratedShaIndex, func(rawObj client.Object) []string {
		//nolint:forcetypeassert // type is guaranteed by the IndexField API
		ctp := rawObj.(*promoterv1alpha1.ChangeTransferPolicy)
		return []string{ctp.Status.Proposed.Hydrated.Sha}
	}); err != nil {
		return fmt.Errorf("failed to set field index for .status.proposed.hydrated.sha: %w", err)
	}

	if err := mgr.GetFieldIndexer().IndexField(ctx, &promoterv1alpha1.ChangeTransferPolicy{}, ctpActiveHydratedShaIndex, func(rawObj client.Object) []string {
		//nolint:forcetypeassert // type is guaranteed by the IndexField API
		ctp := rawObj.(*promoterv1alpha1.ChangeTransferPolicy)
		return []string{ctp.Status.Active.Hydrated.Sha}
	}); err != nil {
		return fmt.Errorf("failed to set field index for .status.active.hydrated.sha: %w", err)
	}

	// Use Direct methods to read configuration from the API server without cache during setup.
	// The cache is not started during SetupWithManager, so we must use the non-cached API reader.
	rateLimiter, err := settings.GetRateLimiterDirect[promoterv1alpha1.ChangeTransferPolicyConfiguration, ctrl.Request](ctx, r.SettingsMgr)
	if err != nil {
		return fmt.Errorf("failed to get ChangeTransferPolicy rate limiter: %w", err)
	}

	maxConcurrentReconciles, err := settings.GetMaxConcurrentReconcilesDirect[promoterv1alpha1.ChangeTransferPolicyConfiguration](ctx, r.SettingsMgr)
	if err != nil {
		return fmt.Errorf("failed to get ChangeTransferPolicy max concurrent reconciles: %w", err)
	}

	// Create a channel for external enqueue requests. This allows other controllers
	// to trigger CTP reconciliation without modifying the CTP object.
	// The channel uses GenericEvent with a minimal CTP object containing just the namespace/name.
	// We use a buffer of 1024 to match the default internal buffer size of source.Channel.
	// Sends will block if the buffer is full, providing natural backpressure to callers.
	externalEnqueueChan := make(chan event.GenericEvent, 1024)

	// Store the enqueue function so it can be retrieved by other controllers.
	// This is a blocking send - callers will wait if the channel buffer is full.
	r.enqueueFunc = func(namespace, name string) {
		ctp := &promoterv1alpha1.ChangeTransferPolicy{}
		ctp.SetNamespace(namespace)
		ctp.SetName(name)

		select {
		case externalEnqueueChan <- event.GenericEvent{Object: ctp}:
			// Sent successfully
		default:
			// Channel is full, log a warning and block until space is available
			log.FromContext(ctx).Info("CTP enqueue channel is full, blocking until space is available",
				"namespace", namespace, "name", name)
			externalEnqueueChan <- event.GenericEvent{Object: ctp}
		}
	}

	err = ctrl.NewControllerManagedBy(mgr).
		For(&promoterv1alpha1.ChangeTransferPolicy{},
			builder.WithPredicates(changeTransferPolicyPredicate())).
		// CommitStatuses are not owned by ChangeTransferPolicies; they are matched by SHA. Waking on the
		// CommitStatus spec (which this controller reads) rather than on its SCM publish means a gate's
		// result reaches the policy even while the SCM is slow or unavailable.
		Watches(&promoterv1alpha1.CommitStatus{},
			enqueueChangeTransferPoliciesForCommitStatus(mgr.GetClient()),
			builder.WithPredicates(commitStatusPhaseChangedPredicate())).
		Owns(&promoterv1alpha1.PullRequest{}, builder.WithPredicates(pullRequestUpdateEnqueuesChangeTransferPolicyPredicate())).
		// Only deletes are interesting here: the owned ChangeTransferPolicyHistory is re-applied on
		// every reconcile, so recreating it after an out-of-band delete would otherwise wait for the
		// periodic requeue. Its own controller writes status continuously, and enqueueing on those
		// writes would drive a CTP reconcile (clone plus fetch) per history update.
		Owns(&promoterv1alpha1.ChangeTransferPolicyHistory{}, builder.WithPredicates(predicate.Funcs{
			CreateFunc:  func(event.CreateEvent) bool { return false },
			UpdateFunc:  func(event.UpdateEvent) bool { return false },
			DeleteFunc:  func(event.DeleteEvent) bool { return true },
			GenericFunc: func(event.GenericEvent) bool { return false },
		})).
		// Any RestoreActiveCommit for this policy holds promotion until this controller releases its
		// finalizer (see releaseRestoreActiveCommits). Map by the ChangeTransferPolicy name derived from
		// spec.promotionStrategyRef and spec.branch, rather than the owner reference, so a create is seen
		// before the RestoreActiveCommit controller has stamped ownership. Updates are watched when the
		// restore is recorded (status.activeSha), and when deletion starts or a finalizer is removed, the
		// steps the release waits for.
		Watches(&promoterv1alpha1.RestoreActiveCommit{}, handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []reconcile.Request {
			rc, ok := obj.(*promoterv1alpha1.RestoreActiveCommit)
			if !ok {
				return nil
			}
			ctpName := changeTransferPolicyNameForRevert(rc)
			if ctpName == "" {
				return nil
			}
			return []reconcile.Request{{Namespace: rc.Namespace, Name: ctpName}}
		}), builder.WithPredicates(predicate.Funcs{
			CreateFunc: func(event.CreateEvent) bool { return true },
			UpdateFunc: func(e event.UpdateEvent) bool {
				oldRC, okOld := e.ObjectOld.(*promoterv1alpha1.RestoreActiveCommit)
				newRC, okNew := e.ObjectNew.(*promoterv1alpha1.RestoreActiveCommit)
				if !okOld || !okNew {
					return false
				}
				return oldRC.Status.ActiveSha != newRC.Status.ActiveSha ||
					!oldRC.DeletionTimestamp.Equal(newRC.DeletionTimestamp) ||
					!slices.Equal(oldRC.Finalizers, newRC.Finalizers)
			},
			DeleteFunc:  func(event.DeleteEvent) bool { return true },
			GenericFunc: func(event.GenericEvent) bool { return false },
		})).
		// Watch for external enqueue requests from other controllers (e.g., PromotionStrategy).
		// The handler.EnqueueRequestForObject extracts the namespace/name from the GenericEvent.
		WatchesRawSource(source.Channel(externalEnqueueChan, &handler.EnqueueRequestForObject{})).
		WithOptions(controller.Options{MaxConcurrentReconciles: maxConcurrentReconciles, RateLimiter: rateLimiter}).
		Complete(r)
	if err != nil {
		return fmt.Errorf("failed to create controller: %w", err)
	}
	return nil
}

func (r *ChangeTransferPolicyReconciler) calculateStatus(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gitOperations *git.EnvironmentOperations) error {
	logger := log.FromContext(ctx)

	// TODO: consider parallelizing parts of this function that are network-bound work. This requires the git library
	// to be made concurrency-safe for a single identity first; today its EnvironmentOperations methods share one
	// on-disk clone and must be called sequentially (see the internal/git package documentation).

	// GetBranchSha skips the network fetch for a branch when the remote snapshot taken at the start of
	// the reconcile shows this identity's clone already has the remote tip. In the common steady state
	// (nothing changed since the last reconcile) this avoids paying for a fetch on either branch. A
	// branch missing from the remote (for example not created yet) falls back to a real fetch, which
	// reports the error.
	proposedSha, err := gitOperations.GetBranchSha(ctx, ctp.Spec.ProposedBranch, ctp.Status.Proposed.Hydrated.Sha)
	if err != nil {
		// If the proposed branch doesn't exist, it's likely because the hydrator hasn't run yet
		if strings.Contains(err.Error(), "couldn't find remote ref") {
			return fmt.Errorf("failed to get SHAs for proposed branch %q: %w (this branch may not exist yet - check if your hydrator is running and has processed this branch)", ctp.Spec.ProposedBranch, err)
		}
		return fmt.Errorf("failed to get SHAs for proposed branch %q: %w", ctp.Spec.ProposedBranch, err)
	}

	activeSha, err := gitOperations.GetBranchSha(ctx, ctp.Spec.ActiveBranch, ctp.Status.Active.Hydrated.Sha)
	if err != nil {
		return fmt.Errorf("failed to get SHAs for active branch %q: %w", ctp.Spec.ActiveBranch, err)
	}

	logger.Info("Branch SHAs", "branchShas", map[string]string{
		ctp.Spec.ActiveBranch:   activeSha,
		ctp.Spec.ProposedBranch: proposedSha,
	})

	if err := gitOperations.LoadCommitAndMetadataBlobs(ctx, ctp.Spec.ActivePath, activeSha, proposedSha); err != nil {
		return fmt.Errorf("failed to prefetch commit metadata objects: %w", err)
	}

	err = r.setCommitMetadata(ctx, ctp, gitOperations, activeSha, proposedSha)
	if err != nil {
		return fmt.Errorf("failed to set commit metadata: %w", err)
	}

	if err := validateProposedDryMetadata(ctp); err != nil {
		metadataPath := hydratorMetadataPath(ctp.Spec.ActivePath)
		r.Recorder.Eventf(ctp, nil, "Warning", constants.MissingProposedHydratorMetadataReason, "EvaluatingPromotion",
			constants.MissingProposedHydratorMetadataMessage, ctp.Spec.ProposedBranch, ctp.Status.Proposed.Hydrated.Sha, metadataPath)
		return err
	}

	err = r.setCommitStatusState(ctx, &ctp.Status.Active, ctp.Spec.ActiveCommitStatuses)
	if err != nil {
		if _, ok := errors.AsType[*TooManyMatchingShaError](err); ok {
			r.Recorder.Eventf(ctp, nil, "Warning", constants.TooManyMatchingShaReason, "EvaluatingPromotion", constants.TooManyMatchingShaActiveMessage)
		}
		return fmt.Errorf("failed to set active commit status state: %w", err)
	}

	err = r.setCommitStatusState(ctx, &ctp.Status.Proposed, ctp.Spec.ProposedCommitStatuses)
	if err != nil {
		if _, ok := errors.AsType[*TooManyMatchingShaError](err); ok {
			r.Recorder.Eventf(ctp, nil, "Warning", constants.TooManyMatchingShaReason, "EvaluatingPromotion", constants.TooManyMatchingShaProposedMessage)
		}
		return fmt.Errorf("failed to set proposed commit status state: %w", err)
	}

	err = r.setPullRequestState(ctx, ctp)
	if err != nil {
		return fmt.Errorf("failed to set pull request status state: %w", err)
	}

	return nil
}

func hydratorMetadataPath(activePath string) string {
	if activePath == "" {
		return "hydrator.metadata"
	}
	return path.Join(activePath, "hydrator.metadata")
}

// validateProposedDryMetadata returns an error when the proposed branch has clearly moved ahead of
// active but promoter could not read a dry SHA from hydrator.metadata at activePath. An empty active
// dry SHA is normal before the first promotion; an empty proposed dry SHA is not once the proposed
// branch tip differs from active. A git note dry SHA that differs from proposed dry SHA is fine.
//
// This function assumes ctp.Status.Proposed.Hydrated.Sha is non-empty. That should already be
// confirmed by this point in the reconcile.
func validateProposedDryMetadata(ctp *promoterv1alpha1.ChangeTransferPolicy) error {
	if ctp.Status.Proposed.Dry.Sha != "" {
		return nil
	}

	proposedHydratedSha := ctp.Status.Proposed.Hydrated.Sha

	if proposedHydratedSha == ctp.Status.Active.Hydrated.Sha {
		return nil
	}

	metadataPath := hydratorMetadataPath(ctp.Spec.ActivePath)
	msg := fmt.Sprintf("proposed branch %q has hydrated commit %s but no dry SHA from %q on that commit",
		ctp.Spec.ProposedBranch, proposedHydratedSha, metadataPath)
	if ctp.Spec.ActivePath != "" {
		msg += fmt.Sprintf("; ensure the hydrator writes hydrator.metadata under activePath %q", ctp.Spec.ActivePath)
	}
	if noteDrySha := getNoteDrySha(ctp.Status.Proposed.Note); noteDrySha != "" {
		msg += fmt.Sprintf(" (git note reports dry SHA %s, confirming hydration ran)", noteDrySha)
	}

	return errors.New(msg)
}

// NewTooManyMatchingShaError creates a new TooManyMatchingShaError. This error indicates that there are too many
// commit status resources matching the given SHA and key.
func NewTooManyMatchingShaError(commitStatusKey string, commitStatuses []promoterv1alpha1.CommitStatus) error {
	return &TooManyMatchingShaError{
		commitStatusKey: commitStatusKey,
		commitStatuses:  commitStatuses,
	}
}

// emitPromotionLifecycleEvents compares the status persisted by the previous reconcile (prev,
// snapshotted before calculateStatus overwrote it) with the freshly calculated status and emits
// promotion lifecycle events. All events are transition-only: a state that persists across
// reconciles (e.g. still blocked on the same pending commit status) emits nothing.
func (r *ChangeTransferPolicyReconciler) emitPromotionLifecycleEvents(ctp *promoterv1alpha1.ChangeTransferPolicy, prev *promoterv1alpha1.ChangeTransferPolicyStatus) {
	cur := &ctp.Status
	pendingNow := cur.Proposed.Dry.Sha != "" && cur.Proposed.Dry.Sha != cur.Active.Dry.Sha
	pendingBefore := prev.Proposed.Dry.Sha != "" && prev.Proposed.Dry.Sha != prev.Active.Dry.Sha
	// A new attempt is a proposed dry sha we haven't seen before, either because nothing was
	// pending or because a newer change superseded the in-flight one.
	newAttempt := pendingNow && (!pendingBefore || prev.Proposed.Dry.Sha != cur.Proposed.Dry.Sha)

	if newAttempt {
		r.Recorder.Eventf(ctp, nil, "Normal", constants.PromotionStartedReason, "Promoting",
			constants.PromotionStartedMessage, cur.Proposed.Dry.Sha, ctp.Spec.ActiveBranch, cur.Active.Dry.Sha)
	}

	if pendingNow {
		prevPhases := make(map[string]string, len(prev.Proposed.CommitStatuses))
		for _, s := range prev.Proposed.CommitStatuses {
			prevPhases[s.Key] = s.Phase
		}
		for _, s := range cur.Proposed.CommitStatuses {
			if s.Phase == string(promoterv1alpha1.CommitPhaseSuccess) {
				continue
			}
			if !newAttempt && prevPhases[s.Key] == s.Phase {
				// Same gate, same phase as the last reconcile: already announced.
				continue
			}
			eventType := "Normal"
			if s.Phase == string(promoterv1alpha1.CommitPhaseFailure) {
				eventType = "Warning"
			}
			r.Recorder.Eventf(ctp, nil, eventType, constants.PromotionBlockedReason, "Promoting",
				constants.PromotionBlockedMessage, cur.Proposed.Dry.Sha, ctp.Spec.ActiveBranch, s.Key, s.Phase)
		}
	}

	// The first-ever status population is not a promotion, hence the prev guard.
	if prev.Active.Dry.Sha != "" && cur.Active.Dry.Sha != "" && prev.Active.Dry.Sha != cur.Active.Dry.Sha {
		r.Recorder.Eventf(ctp, nil, "Normal", constants.PromotionCompletedReason, "Promoting",
			constants.PromotionCompletedMessage, ctp.Spec.ActiveBranch, cur.Active.Dry.Sha, prev.Active.Dry.Sha)
	}
}

// TooManyMatchingShaError is an error type that indicates that there are too many matching SHAs for a commit status.
type TooManyMatchingShaError struct {
	commitStatusKey string
	commitStatuses  []promoterv1alpha1.CommitStatus
}

// Error implements the error interface for TooManyMatchingShaError.
func (e *TooManyMatchingShaError) Error() string {
	// Construct a message that includes the namespace/name of each commit status.
	// If there are more than two, finish the message with "and X more..."
	var msg strings.Builder
	msg.WriteString("there are too many matching SHAs for the '" + e.commitStatusKey + "' commit status: ")
	for i, cs := range e.commitStatuses {
		if i > 0 {
			msg.WriteString(", ")
		}
		if i >= 2 {
			fmt.Fprintf(&msg, "and %d more...", len(e.commitStatuses)-i)
			break
		}
		fmt.Fprintf(&msg, "%s/%s", cs.Namespace, cs.Name)
	}
	return msg.String()
}

func (r *ChangeTransferPolicyReconciler) setCommitMetadata(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gitOperations *git.EnvironmentOperations, activeHydratedSha, proposedHydratedSha string) error {
	logger := log.FromContext(ctx)

	activeCommitMetadata, err := gitOperations.GetShaMetadataFromFile(ctx, activeHydratedSha, ctp.Spec.ActivePath)
	if err != nil {
		return fmt.Errorf("failed to get commit metadata for hydrated SHA %q: %w", activeHydratedSha, err)
	}
	ctp.Status.Active.Dry = activeCommitMetadata

	proposedCommitMetadata, err := gitOperations.GetShaMetadataFromFile(ctx, proposedHydratedSha, ctp.Spec.ActivePath)
	if err != nil {
		return fmt.Errorf("failed to get commit metadata for hydrated SHA %q: %w", activeHydratedSha, err)
	}
	ctp.Status.Proposed.Dry = proposedCommitMetadata

	activeCommitMetadata, err = gitOperations.GetShaMetadataFromGit(ctx, activeHydratedSha)
	if err != nil {
		return fmt.Errorf("failed to get commit active metadata for hydrated SHA %q: %w", activeHydratedSha, err)
	}
	ctp.Status.Active.Hydrated = activeCommitMetadata
	ctp.Status.Active.Hydrated.Body = removeKnownTrailers(ctp.Status.Active.Hydrated.Body)
	proposedCommitMetadata, err = gitOperations.GetShaMetadataFromGit(ctx, proposedHydratedSha)
	if err != nil {
		return fmt.Errorf("failed to get commit proposed metadata for hydrated SHA %q: %w", proposedHydratedSha, err)
	}
	ctp.Status.Proposed.Hydrated = proposedCommitMetadata

	// Read the git note for the proposed hydrated commit to get the Note.DrySha.
	// This is used by downstream environments to verify that hydration is complete
	// for a given dry commit before allowing promotion. When conflict-resolution
	// ours-merge advances the branch tip past the hydrated commit (no note on the
	// merge commit), walk first-parent ancestors for a note whose drySha matches
	// hydrator.metadata on the tip.
	proposedNote, err := gitOperations.FindMatchingHydratorNote(ctx, proposedHydratedSha, ctp.Status.Proposed.Dry.Sha, git.MaxHydratorNoteFirstParentWalk)
	if err != nil {
		return fmt.Errorf("failed to get hydrator note for proposed hydrated SHA %q: %w", proposedHydratedSha, err)
	}
	var drySha string
	if proposedNote != nil {
		drySha = proposedNote.DrySha
		ctp.Status.Proposed.Note = &promoterv1alpha1.HydratorMetadata{
			DrySha: drySha,
		}
	} else {
		// No git note for this proposed hydrated commit. Clear any stale Note
		// from a previous reconcile (which referenced a different hydrated
		// commit), so downstream gates like getEffectiveHydratedDrySha don't
		// trust an old drySha as the current env's "effective" hydrated dry.
		// Leaving the old value in place causes
		// upstream DAG ordering gate logic to compute
		// targetDrySha from a stale note and incorrectly mark the previous-env
		// CommitStatus success against the wrong dry SHA.
		ctp.Status.Proposed.Note = nil
	}
	logger.V(4).Info("Set proposed Note.DrySha from git note",
		"proposedHydratedSha", proposedHydratedSha,
		"noteDrySha", drySha)

	return nil
}

// setCommitStatusState sets the hydrated and dry SHAs and commit times for the target commit branch state and sets the
// commit statuses.
func (r *ChangeTransferPolicyReconciler) setCommitStatusState(ctx context.Context, targetCommitBranchState *promoterv1alpha1.CommitBranchState, commitStatuses []promoterv1alpha1.CommitStatusSelector) error {
	logger := log.FromContext(ctx)

	commitStatusesState := []promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{}
	var tooManyMatchingShaError error
	for _, status := range commitStatuses {
		var csList promoterv1alpha1.CommitStatusList
		// Find the CommitStatuses for this key on the hydrated SHA. The key is matched as is: the CRD
		// restricts keys to valid label values, and gate controllers stamp the raw key on the label.
		err := r.List(ctx, &csList, &client.ListOptions{
			LabelSelector: labels.SelectorFromSet(map[string]string{
				promoterv1alpha1.CommitStatusLabel: status.Key,
			}),
			FieldSelector: fields.SelectorFromSet(map[string]string{
				".spec.sha": targetCommitBranchState.Hydrated.Sha,
			}),
		})
		if err != nil {
			return fmt.Errorf("failed to list CommitStatuses for key %q and SHA %q: %w", status.Key, targetCommitBranchState.Hydrated.Sha, err)
		}

		found := false
		phase := promoterv1alpha1.CommitPhasePending
		if len(csList.Items) == 1 {
			cs := csList.Items[0]

			// Read phase from spec instead of status. Since we query by spec.sha, reading from
			// spec.phase ensures we get the phase that corresponds to the SHA we're checking.
			// This prevents reading stale status.phase values when spec was just updated.
			csPhase := cs.Spec.Phase
			if csPhase == "" {
				csPhase = promoterv1alpha1.CommitPhasePending
			}
			commitStatusesState = append(commitStatusesState, promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{
				Key:         status.Key,
				Phase:       string(csPhase),
				Url:         cs.Spec.Url,
				Description: cs.Spec.Description,
			})
			found = true
			phase = csPhase
		} else if len(csList.Items) > 1 {
			// TODO: Decide how to bubble up errors. In the cases of too many CommitStatuses or none found, today we
			//       build a "synthetic" CommitStatus. But this can be confusing, because the commitStatuses field we're
			//       populating generally contains copies of the contents of actual CommitStatus resources. We should
			//       consider whether the API should have a dedicated field for reporting errors.
			commitStatusesState = append(commitStatusesState, promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{
				Key:   status.Key,
				Phase: string(promoterv1alpha1.CommitPhasePending),
			})
			tooManyMatchingShaError = NewTooManyMatchingShaError(status.Key, csList.Items)
			phase = promoterv1alpha1.CommitPhasePending
		} else if len(csList.Items) == 0 {
			commitStatusesState = append(commitStatusesState, promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{
				Key:         status.Key,
				Phase:       string(promoterv1alpha1.CommitPhasePending),
				Description: "Waiting for status to be reported",
			})
			found = false
			phase = promoterv1alpha1.CommitPhasePending
			// We might not want to event here because of the potential for a lot of events, when say Argo CD is slow at updating the status
		}
		logger.Info("CommitStatus State",
			"key", status.Key,
			"sha", targetCommitBranchState.Hydrated.Sha,
			"phase", phase,
			"found", found,
			"tooManyMatchingSha", tooManyMatchingShaError != nil,
			"foundCount", len(csList.Items))
	}

	// Keep the URL from previous reconciliation where the phase was a success, if the commit status was not found, likely due to a sha mismatch.
	// This is to ensure that the URL is not lost when the commit status is not found in the current reconciliation.
	// We do not want to solve this with the code below please do no uncomment it. A better solution would be to come up with
	// a standard that CommitStatus managers can use to informer the CTPs the URLs for the commit statuses for each environment.
	// for _, ctpStatusState := range targetCommitBranchState.CommitStatuses { // nolint:gocritic
	//	for i, calculatedCSState := range commitStatusesState {
	//		if calculatedCSState.Key == ctpStatusState.Key && ctpStatusState.Url != "" {
	//			commitStatusesState[i].Url = ctpStatusState.Url
	//		}
	//	}
	//}
	targetCommitBranchState.CommitStatuses = commitStatusesState

	return tooManyMatchingShaError
}

func (r *ChangeTransferPolicyReconciler) setPullRequestState(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy) error {
	logger := log.FromContext(ctx)

	pr := &promoterv1alpha1.PullRequestList{}
	err := r.List(ctx, pr, ctpPullRequestListOptions(ctp))
	if err != nil {
		return fmt.Errorf("failed to list PullRequests for ChangeTransferPolicy %q status update: %w", ctp.Name, err)
	}
	if len(pr.Items) == 0 {
		// No PR resource found - keep existing status to preserve last-known PR metadata.
		// This allows the CTP to maintain a record of the last known PR state even after the PR resource
		// is deleted (e.g., after external merge/close). The status is only replaced when a new PR is created.
		logger.V(4).Info("No PR resource found, preserving existing PR status in CTP")
		return nil
	}

	if len(pr.Items) > 1 {
		return tooManyPRsError(pr)
	}

	if pr.Items[0].Status.ID == "" && pr.Items[0].Status.State == "" {
		// A successor PR object exists (e.g. just created to replace a merged/closed one), but the
		// PullRequest controller hasn't populated its status yet. Clear any last-known status rather
		// than copying this empty one over it: an all-empty PullRequestCommonStatus (every field is
		// omitempty) marshals to "{}" in the server-side-apply body, which structured-merge turns into
		// a JSON null on re-apply, and unlike status.proposed.dry (+nullable), the CRD schema for
		// status.pullRequest rejects a null value. This is safe: pullRequestUpdateEnqueuesChangeTransferPolicyPredicate
		// re-triggers a reconcile once the new PR's status is populated (ID transitions from "" to non-empty),
		// so the real status is filled in on the very next reconcile instead of being lost.
		logger.V(4).Info("Successor PR status not yet populated, clearing stale PR status in CTP",
			"prName", pr.Items[0].Name)
		ctp.Status.PullRequest = nil
		return nil
	}

	if ctp.Status.PullRequest == nil {
		ctp.Status.PullRequest = &promoterv1alpha1.PullRequestCommonStatus{}
	}

	logger.V(4).Info("CTP copying PR status",
		"prName", pr.Items[0].Name,
		"prState", pr.Items[0].Status.State,
		"prID", pr.Items[0].Status.ID,
		"prDeletionTimestamp", metaTimeString(pr.Items[0].DeletionTimestamp),
		"specState", pr.Items[0].Spec.State,
		"statusState", pr.Items[0].Status.State,
		"hasCTPFinalizer", controllerutil.ContainsFinalizer(&pr.Items[0], promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer))

	ctp.Status.PullRequest.ID = pr.Items[0].Status.ID
	ctp.Status.PullRequest.State = pr.Items[0].Status.State
	ctp.Status.PullRequest.PRCreationTime = pr.Items[0].Status.PRCreationTime
	ctp.Status.PullRequest.Url = pr.Items[0].Status.Url
	ctp.Status.PullRequest.MergedTargetSha = pr.Items[0].Status.MergedTargetSha

	// If PR is being deleted and has our finalizer, we need to ensure the CTP status is persisted.
	// The status will be persisted by the defer in Reconcile, and then on the next reconcile
	// (triggered by enqueue below) the finalizer will be removed by handlePRFinalizerRemoval.
	//
	// Enqueue only once the PR's deletion outcome is recorded: handlePRFinalizerRemoval keeps the finalizer
	// until then, so an earlier reconcile could only wait and enqueue again. Until the outcome is recorded,
	// the PullRequest controller's status update that records it wakes this CTP through
	// pullRequestUpdateEnqueuesChangeTransferPolicyPredicate. With SCMs that do not return the merge commit
	// SHA from a merge (Gitea, Forgejo), that takes another PullRequest reconcile after the delete.
	if !pr.Items[0].DeletionTimestamp.IsZero() &&
		controllerutil.ContainsFinalizer(&pr.Items[0], promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer) &&
		pullRequestStatusIsFinalized(&pr.Items[0]) {
		logger.V(4).Info("PR being deleted with CTP finalizer, CTP status will be persisted and finalizer removed on next reconcile")
		// Enqueue a reconcile to trigger finalizer removal after status is persisted
		if r.enqueueFunc != nil {
			r.enqueueFunc(ctp.Namespace, ctp.Name)
		}
	}

	return nil
}

// handlePRFinalizerRemoval handles a PR being deleted with our finalizer. As soon as the PR reports a merge
// it makes sure the promotion-history git note exists on the merge commit and wakes the
// ChangeTransferPolicyHistory controller to rebuild history from it, and once the CTP status matches the PR
// status it removes the finalizer to allow the PR to be deleted.
//
// The note is written before the CTP-status gate on purpose. The PullRequest controller reports the merge
// (state and mergedTargetSha) a reconcile or two before the CTP's own copy of that status is persisted, and
// during that window the active tip has already moved to the merge commit. Without the note, a history
// rebuild in that window falls back to the merge commit's message, which for a squash or SCM-side merge
// carries no trailers, and persists an entry with no pull request metadata that a later pass has to correct.
// Writing the note first means every history entry for the merge commit is built from it. Only
// the finalizer release keeps waiting for the CTP status, so the PR object stays around until the CTP has
// durably recorded it.
func (r *ChangeTransferPolicyReconciler) handlePRFinalizerRemoval(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gitOperations *git.EnvironmentOperations) error {
	logger := log.FromContext(ctx)

	// Find any PR resources for this CTP
	pr := &promoterv1alpha1.PullRequestList{}
	err := r.List(ctx, pr, ctpPullRequestListOptions(ctp))
	if err != nil {
		return fmt.Errorf("failed to list PullRequests for finalizer check: %w", err)
	}

	if len(pr.Items) == 0 {
		// No PR found, nothing to do
		return nil
	}

	if len(pr.Items) > 1 {
		// Multiple PRs found, return the error immediately
		return tooManyPRsError(pr)
	}

	prItem := &pr.Items[0]
	prKey := client.ObjectKeyFromObject(prItem)

	var livePR promoterv1alpha1.PullRequest
	if err := r.Get(ctx, prKey, &livePR); err != nil {
		return fmt.Errorf("failed to get PullRequest for finalizer removal: %w", err)
	}

	// Use a single live object for all checks (List can be slightly stale vs Get).
	if livePR.DeletionTimestamp.IsZero() || !controllerutil.ContainsFinalizer(&livePR, promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer) {
		return nil
	}

	// Write the promotion-history note before the CTP-status checks below: the note is built from the PR
	// object and the merge commit, neither of which the CTP status gates, and the ChangeTransferPolicyHistory
	// controller is woken immediately after so a history entry that predates the note is not carried
	// forward. The PR's commit message is the last place the trailers survive when the SCM rewrote the
	// merge commit (squash or external merge), and the finalizer is what guarantees that data is still
	// around. A failure here keeps the finalizer so the next reconcile retries; SetHistoryNote's overwrite
	// semantics make the retry idempotent.
	if err := r.ensurePromotionHistoryNote(ctx, ctp, gitOperations, &livePR); err != nil {
		r.Recorder.Eventf(ctp, nil, "Warning", constants.PromotionHistoryNoteFailedReason, "WritingPromotionHistoryNote", constants.PromotionHistoryNoteFailedMessage, livePR.Name, err)
		return fmt.Errorf("failed to write promotion history note for PullRequest %q: %w", livePR.Name, err)
	}

	if ctp.Status.PullRequest == nil {
		logger.V(4).Info("PR being deleted but CTP has no PR status, cannot remove finalizer yet")
		return nil
	}

	statusMatches := ctp.Status.PullRequest.ID == livePR.Status.ID &&
		ctp.Status.PullRequest.State == livePR.Status.State &&
		ctp.Status.PullRequest.MergedTargetSha == livePR.Status.MergedTargetSha
	if !statusMatches {
		logger.V(4).Info("PR being deleted but CTP status doesn't match PR status, cannot remove finalizer yet",
			"ctpPRID", ctp.Status.PullRequest.ID,
			"prID", livePR.Status.ID,
			"ctpPRState", ctp.Status.PullRequest.State,
			"prState", livePR.Status.State,
			"ctpMergedTargetSha", ctp.Status.PullRequest.MergedTargetSha,
			"prMergedTargetSha", livePR.Status.MergedTargetSha)
		return nil
	}

	// Do not release our finalizer until the PullRequest controller records a finalized deletion outcome.
	if !pullRequestStatusIsFinalized(&livePR) {
		logger.V(4).Info("PR being deleted but PullRequest status is not finalized yet, cannot remove finalizer yet",
			"prState", livePR.Status.State,
			"mergedTargetSha", livePR.Status.MergedTargetSha)
		return nil
	}

	logger.Info("Removing CTP finalizer from PR - status already synced",
		"prName", livePR.Name,
		"prID", livePR.Status.ID,
		"prState", livePR.Status.State)

	prApply := pullRequestApplyOwnedByChangeTransferPolicy(&livePR, nil, false)
	prObj := &promoterv1alpha1.PullRequest{}
	prObj.Name = livePR.Name
	prObj.Namespace = livePR.Namespace
	if err := r.Patch(ctx, prObj, utils.ApplyPatch{ApplyConfig: prApply},
		client.FieldOwner(constants.ChangeTransferPolicyControllerFieldOwner), client.ForceOwnership); err != nil {
		return fmt.Errorf("failed to remove CTP finalizer from PullRequest: %w", err)
	}

	logger.V(4).Info("PR finalizer removed")
	return nil
}

// ensurePromotionHistoryNote makes sure the promotion-history note for a merged, terminating PullRequest
// exists on its merge commit and wakes the ChangeTransferPolicyHistory controller to rebuild history from it.
// A history entry for the merge commit may predate the note and carry trailer-derived metadata (including
// a PR ID from merge-commit trailers); the rebuild corrects that.
//
// handlePRFinalizerRemoval calls this on every reconcile between the PullRequest reporting the merge and
// the finalizer release, typically two or three passes. The note's content is fixed once the PR is merged
// (spec.commit.message is never rewritten for a merged PR and the merge commit is immutable), so an existing
// note is reused rather than rewritten (unless it marks the commit as a restore, see below), which avoids a redundant notes-ref push per pass. GetHistoryNote
// reads the notes ref FetchNotes mirrored from the remote at the start of the reconcile, so a note whose
// push failed is not mistaken for one that exists, and it does not need the merge commit locally; when
// the note already exists, both the branch fetch and the ChangeTransferPolicyHistory wake-up are skipped.
//
// The merge commit may not be in the local clone yet: CloneRepo is blob-less and the active branch is only
// fetched later in the reconcile by calculateStatus, so on the first pass after an external merge the active
// branch is fetched here before the note is built from the commit.
func (r *ChangeTransferPolicyReconciler) ensurePromotionHistoryNote(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gitOperations *git.EnvironmentOperations, livePR *promoterv1alpha1.PullRequest) error {
	logger := log.FromContext(ctx)

	// Nothing to record yet: the PR was closed, or the SCM has not reported the merge commit. This mirrors
	// writePromotionHistoryNote's own early returns and skips the branch fetch in those cases.
	if livePR.Status.State != promoterv1alpha1.PullRequestMerged || livePR.Status.MergedTargetSha == "" {
		return nil
	}
	mergedTargetSha := livePR.Status.MergedTargetSha

	existing, err := gitOperations.GetHistoryNote(ctx, mergedTargetSha)
	if err != nil {
		return fmt.Errorf("failed to check for an existing history note on merge commit %q: %w", mergedTargetSha, err)
	}
	// A note carrying Promoter-restored-from on a pull request's merge commit was written by backfill or
	// a release that mistook this promotion of older content for a rollback (it raced this write). Being
	// this pull request's merge commit proves it is a promotion, so Promoter's note replaces it. The
	// pull request's trailers never carry Promoter-restored-from (removeKnownTrailers strips it), so once
	// replaced the note is reused on later passes rather than rewritten.
	// TODO: if rollbacks ever land through pull requests, replace the note only when this pull request
	// is a promotion; a rollback pull request's merge commit must keep Promoter-restored-from.
	if len(existing) > 0 && len(existing[constants.TrailerRestoredFrom]) == 0 {
		logger.V(4).Info("Promotion history note already present",
			"mergeCommit", mergedTargetSha, "prID", livePR.Status.ID)
		return nil
	}

	// writePromotionHistoryNote reads from origin/<activeBranch>, and the blob-less clone may not hold
	// the merge commit yet: calculateStatus only fetches the branch later in this reconcile. GetBranchSha
	// skips the fetch when the clone already has the remote tip, so calculateStatus does not fetch it again.
	if _, err := gitOperations.GetBranchSha(ctx, ctp.Spec.ActiveBranch, ctp.Status.Active.Hydrated.Sha); err != nil {
		return fmt.Errorf("failed to fetch active branch %q before writing promotion history note: %w", ctp.Spec.ActiveBranch, err)
	}
	if err := r.writePromotionHistoryNote(ctx, ctp, gitOperations, livePR); err != nil {
		return err
	}

	// Wake the ChangeTransferPolicyHistory controller now that the note is on the remote: a history entry for
	// this merge commit may predate the note and carry trailer-derived metadata that the note corrects,
	// and the note push generates no SCM webhook or CTP status change on its own.
	r.enqueueChangeTransferPolicyHistory(ctp)
	return nil
}

// enqueueChangeTransferPolicyHistory wakes the ChangeTransferPolicyHistory owned by this CTP via the
// external enqueue channel, without patching the object. No-op when EnqueueCTPH is unset.
func (r *ChangeTransferPolicyReconciler) enqueueChangeTransferPolicyHistory(ctp *promoterv1alpha1.ChangeTransferPolicy) {
	if r.EnqueueCTPH == nil {
		return
	}
	r.EnqueueCTPH(ctp.Namespace, utils.GetChangeTransferPolicyHistoryName(ctp.Name))
}

// writePromotionHistoryNote records the pull request's commit message trailers as a git note on the merge
// commit of the active branch. The note is the durable copy of the trailer data: when the SCM rewrites the
// merge commit message (squash merges, or merges performed directly on the SCM), the trailers are lost from
// the commit itself, and history building falls back to this note.
//
// The merge commit SHA comes from status.mergedTargetSha (populated by the PullRequest controller from SCM
// Get after merge). If we discover that a provider cannot return the merged target SHA reliably,
// we can introduce inference via a git walk and wire it through status.mergedTargetSha.
//
// Returns nil without writing a note when there is nothing to record: the PR was closed rather than merged,
// or it never accumulated trailers.
func (r *ChangeTransferPolicyReconciler) writePromotionHistoryNote(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gitOperations *git.EnvironmentOperations, livePR *promoterv1alpha1.PullRequest) error {
	logger := log.FromContext(ctx)

	if livePR.Status.State == promoterv1alpha1.PullRequestClosed || livePR.Status.State == promoterv1alpha1.PullRequestUnknown {
		logger.V(4).Info("PR was closed or unknown on SCM, skipping promotion history note", "prState", livePR.Status.State)
		return nil
	}
	if livePR.Status.State != promoterv1alpha1.PullRequestMerged {
		logger.V(4).Info("PR is not merged, skipping promotion history note", "prState", livePR.Status.State)
		return nil
	}

	trailers, err := git.ParseTrailersFromMessage(ctx, livePR.Spec.Commit.Message)
	if err != nil {
		return fmt.Errorf("failed to parse trailers from PullRequest commit message: %w", err)
	}
	if len(trailers) == 0 {
		// A brand-new PR can be merged before the CTP's trailer-bearing update ever ran; there is nothing to record.
		logger.V(4).Info("PR commit message has no trailers, skipping promotion history note")
		return nil
	}

	mergedTargetSha := livePR.Status.MergedTargetSha
	if mergedTargetSha == "" {
		logger.V(4).Info("merged pull request has no status.mergedTargetSha, skipping promotion history note (best-effort)",
			"prID", livePR.Status.ID, "prState", livePR.Status.State)
		return nil
	}

	// The merge-time trailer is added in-flight by the PullRequest controller during a controller-initiated
	// merge and is never persisted to spec.commit.message, so derive it from the merge commit itself.
	if _, ok := trailers[constants.TrailerPullRequestMergeTime]; !ok {
		mergeMeta, err := gitOperations.GetShaMetadataFromGit(ctx, mergedTargetSha)
		if err != nil {
			return fmt.Errorf("failed to get commit time for merge commit %q: %w", mergedTargetSha, err)
		}
		trailers[constants.TrailerPullRequestMergeTime] = []string{mergeMeta.CommitTime.Format(time.RFC3339)}
	}

	// The trailers above are a snapshot of spec.commit.message, which the promoter last refreshed on a
	// reconcile. For a controller-initiated merge that snapshot always matches what merged (the SCM merge is
	// gated on spec.MergeSha == proposed head). An EXTERNAL merge has no such guard: the proposed branch can
	// advance past the snapshot, so the merged commit carries a newer dry sha than the trailer records. The
	// active branch is the ground truth for what actually merged, so prefer the merge commit's own hydrator
	// metadata for the proposed dry sha and, for a real merge commit, its second parent for the proposed
	// hydrated sha. Commit statuses cannot be reconstructed from git and stay as the snapshot.
	if err := reconcileProposedTrailersWithMergeCommit(ctx, r.Recorder, gitOperations, ctp, livePR, mergedTargetSha, trailers); err != nil {
		return err
	}

	if err := gitOperations.SetHistoryNote(ctx, mergedTargetSha, trailers); err != nil {
		return fmt.Errorf("failed to set history note on merge commit %q: %w", mergedTargetSha, err)
	}

	logger.Info("Wrote promotion history note", "mergeCommit", mergedTargetSha, "prID", livePR.Status.ID)
	return nil
}

// reconcileProposedTrailersWithMergeCommit corrects the proposed-side trailers against the commit that
// actually merged before the note is written. The trailers start as a snapshot of spec.commit.message; an
// externally merged pull request can have merged a proposed commit newer than that snapshot (see
// writePromotionHistoryNote). When the merge commit's own dry sha disagrees with the snapshot, it overwrites
// the proposed dry sha (and, for a real merge commit, the proposed hydrated sha from the second parent) and
// emits a Warning event. On the normal path the two agree and this is a no-op. Commit-status trailers are not
// recoverable from git and are left as the snapshot.
func reconcileProposedTrailersWithMergeCommit(ctx context.Context, recorder events.EventRecorder, gitOperations *git.EnvironmentOperations, ctp *promoterv1alpha1.ChangeTransferPolicy, livePR *promoterv1alpha1.PullRequest, mergedTargetSha string, trailers map[string][]string) error {
	logger := log.FromContext(ctx)

	mergedDrySha, err := mergedProposedDrySha(ctx, gitOperations, mergedTargetSha, ctp.Spec.ActivePath)
	if err != nil {
		return fmt.Errorf("failed to read dry sha from merge commit %q: %w", mergedTargetSha, err)
	}
	// Empty means the merge commit has no readable metadata for this activePath (missing or malformed); keep
	// the snapshot rather than clobbering it with nothing.
	if mergedDrySha == "" {
		return nil
	}

	snapshotDrySha := getFirstTrailerValue(trailers, constants.TrailerShaDryProposed)
	if snapshotDrySha == mergedDrySha {
		// The actually-merged dry sha didn't change since the trailer snapshot. Keep the snapshot.
		return nil
	}

	logger.Info("promotion history merge commit snapshot mismatch; using the merge commit as the source of truth",
		"mergeCommit", mergedTargetSha, "snapshotDrySha", snapshotDrySha, "mergedDrySha", mergedDrySha)
	recorder.Eventf(ctp, nil, "Warning", constants.PromotionHistoryNoteMergeCommitSnapshotMismatchReason, "WritingPromotionHistoryNote",
		constants.PromotionHistoryNoteMergeCommitSnapshotMismatchMessage, livePR.Name, snapshotDrySha, mergedDrySha)

	trailers[constants.TrailerShaDryProposed] = []string{mergedDrySha}
	if mergedHydratedSha := mergeCommitSecondParent(ctx, gitOperations, mergedTargetSha); mergedHydratedSha != "" {
		trailers[constants.TrailerShaHydratedProposed] = []string{mergedHydratedSha}
	}
	// Persist the mismatch marker into the note so history readers know proposed SHAs were reconstructed from
	// the merge commit and other snapshot-derived trailers (especially commit statuses) may not reflect what merged.
	trailers[constants.TrailerMergeCommitSnapshotMismatch] = []string{"true"}
	return nil
}

// mergedProposedDrySha returns the dry sha the merge commit brought onto the active branch, read from
// <activePath>/hydrator.metadata on the merge commit itself — the authoritative "what actually merged" value.
// A missing or malformed metadata file returns "" so the caller keeps the trailer snapshot; genuine read
// failures are returned as errors so finalization retries.
func mergedProposedDrySha(ctx context.Context, gitOperations *git.EnvironmentOperations, mergedTargetSha, activePath string) (string, error) {
	meta, err := gitOperations.GetShaMetadataFromFile(ctx, mergedTargetSha, activePath)
	if err != nil {
		if _, ok := errors.AsType[*git.MalformedHydratorMetadataError](err); ok {
			log.FromContext(ctx).Error(err, "malformed hydrator metadata on merge commit; keeping trailer snapshot",
				"sha", mergedTargetSha)
			return "", nil
		}
		return "", fmt.Errorf("read hydrator metadata at %q: %w", mergedTargetSha, err)
	}
	return meta.Sha, nil
}

// mergeCommitSecondParent returns the second parent of a two-parent merge commit (the merged proposed
// hydrated tip), or "" for fast-forward or squash commits that have no second parent.
func mergeCommitSecondParent(ctx context.Context, gitOperations *git.EnvironmentOperations, mergedTargetSha string) string {
	parents, err := gitOperations.GetCommitParents(ctx, mergedTargetSha)
	if err != nil {
		log.FromContext(ctx).V(4).Info("failed to read parents of merge commit; leaving proposed hydrated trailer as snapshot",
			"sha", mergedTargetSha, "err", err)
		return ""
	}
	if len(parents) < 2 {
		return ""
	}
	return parents[1]
}

// pullRequestName returns the name of ctp's PullRequest: utils.PullRequestName, unless a PullRequest that ctp
// controls still exists under its legacy name. That PullRequest keeps its name until it is gone, so an open
// promotion is not given a second PullRequest object. The PR controller would adopt the same SCM pull request
// into the new object, and the ChangeTransferPolicy would then find two PullRequests.
//
// TODO(1.0): remove the legacy name fallback and use utils.PullRequestName directly.
func (r *ChangeTransferPolicyReconciler) pullRequestName(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gitRepo *promoterv1alpha1.GitRepository) (string, error) {
	name, err := utils.PullRequestName(gitRepo, ctp.Spec.ProposedBranch, ctp.Spec.ActiveBranch)
	if err != nil {
		return "", fmt.Errorf("failed to get PullRequest name: %w", err)
	}
	legacyName, err := utils.LegacyPullRequestName(gitRepo, ctp.Spec.ProposedBranch, ctp.Spec.ActiveBranch)
	if err != nil {
		return "", fmt.Errorf("failed to get legacy PullRequest name: %w", err)
	}
	if r.legacyPullRequestNameOnly != nil && r.legacyPullRequestNameOnly(ctp) {
		return legacyName, nil
	}
	if legacyName == name {
		return name, nil
	}

	existing := &promoterv1alpha1.PullRequest{}
	err = r.Get(ctx, client.ObjectKey{Namespace: ctp.Namespace, Name: name}, existing)
	if err == nil {
		return name, nil
	}
	if !k8s_errors.IsNotFound(err) {
		return "", fmt.Errorf("failed to get PullRequest %q: %w", name, err)
	}

	err = r.Get(ctx, client.ObjectKey{Namespace: ctp.Namespace, Name: legacyName}, existing)
	if k8s_errors.IsNotFound(err) {
		return name, nil
	}
	if err != nil {
		return "", fmt.Errorf("failed to get PullRequest %q: %w", legacyName, err)
	}
	// Another ChangeTransferPolicy's PullRequest can hold the legacy name, since legacy names could collide.
	if !metav1.IsControlledBy(existing, ctp) {
		return name, nil
	}
	return legacyName, nil
}

// ctpPullRequestListOptions returns list options for PullRequests owned by this ChangeTransferPolicy.
func ctpPullRequestListOptions(ctp *promoterv1alpha1.ChangeTransferPolicy) *client.ListOptions {
	return &client.ListOptions{
		Namespace: ctp.Namespace,
		LabelSelector: labels.SelectorFromSet(map[string]string{
			promoterv1alpha1.PromotionStrategyLabel:    utils.KubeSafeLabel(ctp.Labels[promoterv1alpha1.PromotionStrategyLabel]),
			promoterv1alpha1.ChangeTransferPolicyLabel: utils.KubeSafeLabel(ctp.Name),
			promoterv1alpha1.EnvironmentLabel:          utils.KubeSafeLabel(ctp.Spec.ActiveBranch),
		}),
	}
}

// ownerReferenceToApply maps a live OwnerReference into an apply configuration fragment.
func ownerReferenceToApply(ref metav1.OwnerReference) *acmetav1.OwnerReferenceApplyConfiguration {
	return acmetav1.OwnerReference().
		WithAPIVersion(ref.APIVersion).
		WithKind(ref.Kind).
		WithName(ref.Name).
		WithUID(ref.UID).
		WithController(ptr.Deref(ref.Controller, false)).
		WithBlockOwnerDeletion(ptr.Deref(ref.BlockOwnerDeletion, false))
}

// pullRequestApplyOwnedByChangeTransferPolicy builds the Server-Side Apply configuration this reconciler uses for
// PullRequests it manages (labels, owner references, spec, and optionally the CTP PullRequest finalizer).
// When includeCTPFinalizer is false, the CTP finalizer is omitted so SSA withdraws this field manager's claim and
// the entry is removed from the live object.
func pullRequestApplyOwnedByChangeTransferPolicy(pr *promoterv1alpha1.PullRequest, specStateOverride *promoterv1alpha1.PullRequestState, includeCTPFinalizer bool) *acv1alpha1.PullRequestApplyConfiguration {
	specState := pr.Spec.State
	if specStateOverride != nil {
		specState = *specStateOverride
	}

	prSpec := acv1alpha1.PullRequestSpec().
		WithRepositoryReference(acv1alpha1.ObjectReference().WithName(pr.Spec.RepositoryReference.Name)).
		WithTitle(pr.Spec.Title).
		WithTargetBranch(pr.Spec.TargetBranch).
		WithSourceBranch(pr.Spec.SourceBranch).
		WithMergeSha(pr.Spec.MergeSha).
		WithState(specState)

	if pr.Spec.Description != "" {
		prSpec = prSpec.WithDescription(pr.Spec.Description)
	}
	if pr.Spec.Commit.Message != "" {
		prSpec = prSpec.WithCommit(acv1alpha1.CommitConfiguration().WithMessage(pr.Spec.Commit.Message))
	}
	if len(pr.Spec.Labels) > 0 {
		prSpec = prSpec.WithLabels(pr.Spec.Labels...)
	} else if pr.Spec.Labels != nil {
		prSpec.Labels = []string{}
	}

	prApply := acv1alpha1.PullRequest(pr.Name, pr.Namespace).
		WithLabels(pr.Labels)

	for i := range pr.OwnerReferences {
		prApply = prApply.WithOwnerReferences(ownerReferenceToApply(pr.OwnerReferences[i]))
	}

	if includeCTPFinalizer {
		prApply = prApply.WithFinalizers(promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer)
	}

	return prApply.WithSpec(prSpec)
}

// upsertChangeTransferPolicyHistory creates or updates the ChangeTransferPolicyHistory owned by this
// ChangeTransferPolicy. The history controller reconstructs status.history from git; this function
// only manages the object's spec, labels, and ownership.
func (r *ChangeTransferPolicyReconciler) upsertChangeTransferPolicyHistory(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy) error {
	logger := log.FromContext(ctx)

	ctphName := utils.GetChangeTransferPolicyHistoryName(ctp.Name)

	kind := reflect.TypeFor[promoterv1alpha1.ChangeTransferPolicy]().Name()
	gvk := promoterv1alpha1.GroupVersion.WithKind(kind)

	ctphSpec := acv1alpha1.ChangeTransferPolicyHistorySpec().
		WithRepositoryReference(acv1alpha1.ObjectReference().WithName(ctp.Spec.RepositoryReference.Name)).
		WithActiveBranch(ctp.Spec.ActiveBranch)
	if ctp.Spec.ActivePath != "" {
		ctphSpec = ctphSpec.WithActivePath(ctp.Spec.ActivePath)
	}

	ctphLabels := make(map[string]string, len(ctp.Labels)+1)
	maps.Copy(ctphLabels, ctp.Labels)
	ctphLabels[promoterv1alpha1.ChangeTransferPolicyLabel] = utils.KubeSafeLabel(ctp.Name)
	ctphLabels = utils.StampInstanceIDLabel(ctphLabels)

	ctphApply := acv1alpha1.ChangeTransferPolicyHistory(ctphName, ctp.Namespace).
		WithLabels(ctphLabels).
		WithOwnerReferences(acmetav1.OwnerReference().
			WithAPIVersion(gvk.GroupVersion().String()).
			WithKind(gvk.Kind).
			WithName(ctp.Name).
			WithUID(ctp.UID).
			WithController(true).
			WithBlockOwnerDeletion(true)).
		WithSpec(ctphSpec)

	ctph := &promoterv1alpha1.ChangeTransferPolicyHistory{}
	ctph.Name = ctphName
	ctph.Namespace = ctp.Namespace
	if err := r.Patch(ctx, ctph, utils.ApplyPatch{ApplyConfig: ctphApply}, client.FieldOwner(constants.ChangeTransferPolicyControllerFieldOwner), client.ForceOwnership); err != nil {
		return fmt.Errorf("failed to apply ChangeTransferPolicyHistory %q: %w", ctphName, err)
	}

	logger.V(4).Info("Applied ChangeTransferPolicyHistory")
	return nil
}

// handleCTPCleanupOnDelete removes ChangeTransferPolicyPullRequestFinalizer from all PullRequests for this CTP.
// After that, the PullRequest controller and kube garbage collection (on a real cluster) complete removal; envtest
// does not run the garbage collector, so owned PullRequests are not cascade-deleted by the apiserver alone.
// Integration tests accept either PullRequest deletion or absence of this finalizer as proof the CTP no longer
// blocks PR cleanup.
func (r *ChangeTransferPolicyReconciler) handleCTPCleanupOnDelete(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy) error {
	logger := log.FromContext(ctx)

	// envtest does not run kube garbage collection, so delete the owned history object explicitly
	// rather than relying on owner-reference cascade.
	ctph := &promoterv1alpha1.ChangeTransferPolicyHistory{}
	ctph.Name = utils.GetChangeTransferPolicyHistoryName(ctp.Name)
	ctph.Namespace = ctp.Namespace
	if err := r.Delete(ctx, ctph); err != nil && !k8s_errors.IsNotFound(err) {
		return fmt.Errorf("failed to delete ChangeTransferPolicyHistory %q: %w", ctph.Name, err)
	}

	prList := &promoterv1alpha1.PullRequestList{}
	err := r.List(ctx, prList, ctpPullRequestListOptions(ctp))
	if err != nil {
		return fmt.Errorf("failed to list PullRequests for ChangeTransferPolicy deletion cleanup: %w", err)
	}

	for i := range prList.Items {
		prKey := client.ObjectKeyFromObject(&prList.Items[i])

		var livePR promoterv1alpha1.PullRequest
		if err := r.Get(ctx, prKey, &livePR); err != nil {
			if k8s_errors.IsNotFound(err) {
				continue
			}
			return fmt.Errorf("failed to get PullRequest %q: %w", prKey.Name, err)
		}
		if !controllerutil.ContainsFinalizer(&livePR, promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer) {
			continue
		}

		logger.Info("Removing ChangeTransferPolicy PullRequest finalizer during ChangeTransferPolicy deletion",
			"pullRequest", livePR.Name)

		prApply := pullRequestApplyOwnedByChangeTransferPolicy(&livePR, nil, false)
		prObj := &promoterv1alpha1.PullRequest{}
		prObj.Name = livePR.Name
		prObj.Namespace = livePR.Namespace
		if err := r.Patch(ctx, prObj, utils.ApplyPatch{ApplyConfig: prApply},
			client.FieldOwner(constants.ChangeTransferPolicyControllerFieldOwner), client.ForceOwnership); err != nil {
			return fmt.Errorf("failed to remove PullRequest finalizer for %q: %w", prKey.Name, err)
		}
	}

	return nil
}

// getPromotionStrategy fetches the PromotionStrategy for the CTP.
// It uses the controller owner reference.
// Returns nil, nil if no PS owner reference is present (PS is optional or not yet set).
// Returns an error only if the owner reference is present but the PS cannot be found.
func (r *ChangeTransferPolicyReconciler) getPromotionStrategy(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy) (*promoterv1alpha1.PromotionStrategy, error) {
	logger := log.FromContext(ctx)

	psKind := reflect.TypeFor[promoterv1alpha1.PromotionStrategy]().Name()
	for _, ref := range ctp.OwnerReferences {
		if ref.Kind == psKind && ptr.Deref(ref.Controller, false) {
			var ps promoterv1alpha1.PromotionStrategy
			if err := r.Get(ctx, client.ObjectKey{Namespace: ctp.Namespace, Name: ref.Name}, &ps); err != nil {
				return nil, fmt.Errorf("failed to get PromotionStrategy %q in namespace %q: %w", ref.Name, ctp.Namespace, err)
			}
			return &ps, nil
		}
	}

	logger.V(4).Info("ChangeTransferPolicy has no PromotionStrategy owner reference, skipping PromotionStrategy lookup")
	return nil, nil
}

// tooManyPRsError constructs an error indicating that there are too many open pull requests for the CTP.
func tooManyPRsError(pr *promoterv1alpha1.PullRequestList) error {
	prNames := make([]string, 0, len(pr.Items))
	for _, prItem := range pr.Items {
		prNames = append(prNames, prItem.Name)
	}
	// Only show the first 3 PR names and then indicate how many more there are
	summary := strings.Join(prNames, ", ")
	if len(prNames) > 3 {
		summary = strings.Join(prNames[:3], ", ") + fmt.Sprintf(" and %d more", len(prNames)-3)
	}
	return fmt.Errorf("found more than one open PullRequest: %s", summary)
}

// pullRequestStatusFreezesSpec reports whether status has reached an SCM outcome that makes
// spec (mergeSha, commit message trailers, etc.) a history snapshot. spec.state == closed alone
// does not freeze spec: close intent can lead the CR while status is still catching up.
func pullRequestStatusFreezesSpec(pr *promoterv1alpha1.PullRequest) bool {
	switch pr.Status.State {
	case promoterv1alpha1.PullRequestMerged, promoterv1alpha1.PullRequestClosed, promoterv1alpha1.PullRequestMergedOrClosed:
		return true
	default:
		return false
	}
}

func (r *ChangeTransferPolicyReconciler) createOrUpdatePullRequest(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gitOperations *git.EnvironmentOperations, gate revertGate) (*promoterv1alpha1.PullRequest, error) {
	logger := log.FromContext(ctx)
	if ctp.Status.Proposed.Dry.Sha == ctp.Status.Active.Dry.Sha {
		// If the proposed dry sha is the same as the active dry sha, no need to create a pull request
		logger.V(4).Info("No promotion needed - active branch already has proposed changes",
			"activeDrySha", ctp.Status.Active.Dry.Sha,
			"proposedDrySha", ctp.Status.Proposed.Dry.Sha)
		// If there's a PullRequest resource, enqueue it so it quickly realizes it's already merged
		// (thus the matching active/proposed dry shas) and gets cleaned up.
		r.enqueuePullRequestsForCTP(ctx, ctp)
		return nil, nil
	}

	logger.V(4).Info("Proposed dry sha, does not match active", "proposedDrySha", ctp.Status.Proposed.Dry.Sha, "activeDrySha", ctp.Status.Active.Dry.Sha)

	skip, err := r.skipPullRequestAfterRevert(ctx, ctp, gate, gitOperations)
	if err != nil {
		return nil, err
	}
	if skip {
		return nil, nil
	}

	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, r.Client, client.ObjectKey{Namespace: ctp.Namespace, Name: ctp.Spec.RepositoryReference.Name})
	if err != nil {
		return nil, fmt.Errorf("failed to get GitRepository %q: %w", ctp.Spec.RepositoryReference.Name, err)
	}

	prName, err := r.pullRequestName(ctx, ctp, gitRepo)
	if err != nil {
		return nil, err
	}

	ps, err := r.getPromotionStrategy(ctx, ctp)
	if err != nil {
		return nil, fmt.Errorf("failed to get PromotionStrategy for template: %w", err)
	}

	templatePullRequestTemplate, err := r.SettingsMgr.GetPullRequestControllersTemplate(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get pull request template from settings: %w", err)
	}

	// Template receives the current CTP and its PromotionStrategy.
	templateData := map[string]any{
		"ChangeTransferPolicy": ctp,
		"PromotionStrategy":    ps,
	}
	title, description, baseCommitMessage, err := templatePullRequestAndCommitMessage(templatePullRequestTemplate, templateData)
	if err != nil {
		return nil, err
	}

	// Check if the PR already exists to determine the commit message
	existingPR := &promoterv1alpha1.PullRequest{}
	prExists := true
	if err := r.Get(ctx, client.ObjectKey{Namespace: ctp.Namespace, Name: prName}, existingPR); err != nil {
		if !k8s_errors.IsNotFound(err) {
			return nil, fmt.Errorf("failed to get existing PullRequest: %w", err)
		}
		prExists = false
	}

	// A PullRequest that has actually merged on the SCM (status, not spec — spec.State == merged only records
	// the intent to merge, and such a PR still needs MergeSha refreshes when the proposed branch moves, e.g.
	// after conflict resolution) exists only to have its promotion history note written and its finalizer
	// released. Overwriting its spec here (MergeSha, dry-sha trailers) would point the note-writing logic at a
	// merge that never happened for this PR, silently losing the history entry. Leave it alone; a new
	// PullRequest is created once this one is gone.
	if prExists && (pullRequestStatusFreezesSpec(existingPR) || !existingPR.DeletionTimestamp.IsZero()) {
		logger.V(4).Info("Skipping PullRequest apply because the existing PullRequest has terminal status or is terminating",
			"pullRequest", existingPR.Name, "statusState", existingPR.Status.State,
			"deletionTimestamp", metaTimeString(existingPR.DeletionTimestamp))
		return existingPR, nil
	}

	// Build owner reference
	kind := reflect.TypeFor[promoterv1alpha1.ChangeTransferPolicy]().Name()
	gvk := promoterv1alpha1.GroupVersion.WithKind(kind)

	// Determine the commit message based on whether this is a new or existing PR.
	// The rendered commitMessage template is the whole human-readable message; there is no fallback
	// to title or description. An empty template stays empty.
	var commitMessage string
	if !prExists {
		// New PR
		commitMessage = baseCommitMessage
	} else {
		// Update existing PR - add trailers
		commitTrailers := trailers{}
		commitTrailers[constants.TrailerPullRequestID] = existingPR.Status.ID
		commitTrailers[constants.TrailerPullRequestSourceBranch] = ctp.Spec.ProposedBranch
		commitTrailers[constants.TrailerPullRequestTargetBranch] = ctp.Spec.ActiveBranch
		commitTrailers[constants.TrailerPullRequestCreationTime] = existingPR.Status.PRCreationTime.Format(time.RFC3339)
		commitTrailers[constants.TrailerPullRequestUrl] = existingPR.Status.Url

		if err := addCommitStatusTrailers(commitTrailers, constants.TrailerCommitStatusActivePrefix, ctp.Status.Active.CommitStatuses); err != nil {
			return nil, err
		}
		if err := addCommitStatusTrailers(commitTrailers, constants.TrailerCommitStatusProposedPrefix, ctp.Status.Proposed.CommitStatuses); err != nil {
			return nil, err
		}
		commitTrailers[constants.TrailerShaHydratedActive] = ctp.Status.Active.Hydrated.Sha
		commitTrailers[constants.TrailerShaHydratedProposed] = ctp.Status.Proposed.Hydrated.Sha
		commitTrailers[constants.TrailerShaDryActive] = ctp.Status.Active.Dry.Sha
		commitTrailers[constants.TrailerShaDryProposed] = ctp.Status.Proposed.Dry.Sha

		commitMessage = assembleCommitMessageWithTrailers(baseCommitMessage, commitTrailers)
	}

	// Determine the state: preserve existing state if PR exists, otherwise default to open
	prState := promoterv1alpha1.PullRequestOpen
	if prExists {
		prState = existingPR.Spec.State
	}

	desiredLabels, manageLabels, err := r.evaluatePullRequestLabels(ctp, ps)
	if err != nil {
		return nil, fmt.Errorf("failed to evaluate pull request labels: %w", err)
	}

	prLabels := utils.StampInstanceIDLabel(map[string]string{
		promoterv1alpha1.PromotionStrategyLabel:    utils.KubeSafeLabel(ctp.Labels[promoterv1alpha1.PromotionStrategyLabel]),
		promoterv1alpha1.ChangeTransferPolicyLabel: utils.KubeSafeLabel(ctp.Name),
		promoterv1alpha1.EnvironmentLabel:          utils.KubeSafeLabel(ctp.Spec.ActiveBranch),
	})

	draftPR := &promoterv1alpha1.PullRequest{
		Name:      prName,
		Namespace: ctp.Namespace,
		Labels:    prLabels,
		OwnerReferences: []metav1.OwnerReference{
			{
				APIVersion:         gvk.GroupVersion().String(),
				Kind:               kind,
				Name:               ctp.Name,
				UID:                ctp.UID,
				Controller:         new(true),
				BlockOwnerDeletion: new(true),
			},
		},
		Spec: promoterv1alpha1.PullRequestSpec{
			RepositoryReference: promoterv1alpha1.ObjectReference{Name: ctp.Spec.RepositoryReference.Name},
			Title:               title,
			TargetBranch:        ctp.Spec.ActiveBranch,
			SourceBranch:        ctp.Spec.ProposedBranch,
			Description:         description,
			Commit:              promoterv1alpha1.CommitConfiguration{Message: commitMessage},
			MergeSha:            ctp.Status.Proposed.Hydrated.Sha,
			State:               prState,
		},
	}
	if manageLabels {
		draftPR.Spec.Labels = desiredLabels
	} else if prExists {
		draftPR.Spec.Labels = existingPR.Spec.Labels
	}

	prApply := pullRequestApplyOwnedByChangeTransferPolicy(draftPR, nil, true)

	// Apply using Server-Side Apply with Patch to get the result directly
	pr := &promoterv1alpha1.PullRequest{}
	pr.Name = prName
	pr.Namespace = ctp.Namespace
	if err = r.Patch(ctx, pr, utils.ApplyPatch{ApplyConfig: prApply}, client.FieldOwner(constants.ChangeTransferPolicyControllerFieldOwner), client.ForceOwnership); err != nil {
		return nil, fmt.Errorf("failed to apply PullRequest %q: %w", prName, err)
	}

	// Log and emit events
	if !prExists {
		r.Recorder.Eventf(ctp, nil, "Normal", constants.PullRequestCreatedReason, "CreatingPullRequest", constants.PullRequestCreatedMessage, pr.Name)
		logger.V(4).Info("Created pull request", "pullRequest", pr.Name)
	} else {
		logger.V(4).Info("Applied pull request", "pullRequest", pr.Name)
	}

	return pr, nil
}

func ctpStatusShowsPullRequestExists(ctp *promoterv1alpha1.ChangeTransferPolicy) bool {
	pr := ctp.Status.PullRequest
	if pr == nil || pr.ID == "" {
		return false
	}
	return pr.State == promoterv1alpha1.PullRequestOpen
}

func (r *ChangeTransferPolicyReconciler) enqueuePullRequestsForCTP(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy) {
	if r.EnqueuePR == nil || !ctpStatusShowsPullRequestExists(ctp) {
		return
	}
	prList := &promoterv1alpha1.PullRequestList{}
	if err := r.List(ctx, prList, ctpPullRequestListOptions(ctp)); err != nil {
		log.FromContext(ctx).Error(err, "failed to list PullRequests to enqueue for SCM sync")
		return
	}
	for i := range prList.Items {
		pr := &prList.Items[i]
		if pr.DeletionTimestamp.IsZero() {
			r.EnqueuePR(pr.Namespace, pr.Name)
		}
	}
}

func (r *ChangeTransferPolicyReconciler) evaluatePullRequestLabels(ctp *promoterv1alpha1.ChangeTransferPolicy, ps *promoterv1alpha1.PromotionStrategy) ([]string, bool, error) {
	if ctp.Spec.PullRequest == nil || ctp.Spec.PullRequest.Labels == nil || ctp.Spec.PullRequest.Labels.Expression == "" {
		return nil, false, nil
	}

	desiredLabels, err := r.labelEvaluator.Evaluate(ctp.Spec.PullRequest.Labels.Expression, prlabels.ExpressionContext{
		Status:            ctp.Status,
		Spec:              ctp.Spec,
		PromotionStrategy: ps,
	})
	if err != nil {
		return nil, false, fmt.Errorf("failed to evaluate pull request labels expression: %w", err)
	}

	return desiredLabels, true, nil
}

// backfillWoken records, per ChangeTransferPolicy, the active tip whose backfilled restore notes its
// history was woken for. BackfillRestoreNotes writes the notes for a tip once, for whichever policy
// sharing that tip reconciles first, and reports them to every policy, so each policy wakes its own
// history once per tip instead of only the one that wrote them. An entry for a deleted policy only
// costs a map slot until the controller restarts.
var (
	backfillWokenMu sync.Mutex
	backfillWoken   = map[client.ObjectKey]string{}
)

// firstBackfillWake reports whether the history of the policy at key has not been woken for tip's
// backfilled notes yet, and records that it now has been.
func firstBackfillWake(key client.ObjectKey, tip string) bool {
	backfillWokenMu.Lock()
	defer backfillWokenMu.Unlock()
	if backfillWoken[key] == tip {
		return false
	}
	backfillWoken[key] = tip
	return true
}

// skipPullRequestAfterRevert reports whether createOrUpdatePullRequest must not open a pull request
// because of a restore. An already-open pull request is for a different proposed commit and is
// left alone in both cases.
//
// A pending RestoreActiveCommit (status.restoredFrom still empty) blocks every proposed SHA without
// touching git. Once the restore is recorded, the gate is the restore in force (see restoreState):
// while it is a rollback, the dry SHAs it moved off of are never proposed again, whether or not
// Promoter-restore-unblocked-at has been stamped. The release only lifts the auto-merge hold (see
// mergePullRequests). Keying this on the dry SHA rather than on git ancestry is what makes it hold for
// squash promotions: the active branch then holds a squash commit, not the proposed commit, so the
// proposed commit is never "contained" in active.
//
// A restore commit is parented on the old active tip and the proposed branch is left where it
// was, so after a merge-commit promotion the proposed SHA can also already be contained in active.
// Creating a pull request then is rejected by the SCM ("No commits between <branch> and
// <branch>-next"), so that ancestor check still runs whenever a restore is in force.
func (r *ChangeTransferPolicyReconciler) skipPullRequestAfterRevert(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gate revertGate, gitOperations *git.EnvironmentOperations) (bool, error) {
	logger := log.FromContext(ctx)

	if gate.pendingRevert != "" {
		logger.Info("RestoreActiveCommit restore is still pending; not opening a pull request",
			"restoreActiveCommit", gate.pendingRevert,
			"branch", ctp.Spec.ActiveBranch,
			"drySha", ctp.Status.Proposed.Dry.Sha)
		return true, nil
	}

	if gate.blocksDrySha(ctp.Status.Proposed.Dry.Sha) {
		logger.Info("Restore commit blocks promotion of this dry SHA; not opening a pull request",
			"branch", ctp.Spec.ActiveBranch,
			"drySha", ctp.Status.Proposed.Dry.Sha,
			"active", ctp.Status.Active.Hydrated.Sha)
		return true, nil
	}

	if !gate.isRestore {
		return false, nil
	}
	contained, err := gitOperations.CommitIsAncestor(ctx, ctp.Status.Proposed.Hydrated.Sha, ctp.Status.Active.Hydrated.Sha)
	if err != nil {
		return false, fmt.Errorf("failed to check whether proposed commit is contained in active branch %q: %w", ctp.Spec.ActiveBranch, err)
	}
	if contained {
		logger.Info("Proposed commit is already contained in the active branch; not opening a pull request",
			"branch", ctp.Spec.ActiveBranch,
			"proposed", ctp.Status.Proposed.Hydrated.Sha,
			"active", ctp.Status.Active.Hydrated.Sha)
	}
	return contained, nil
}

// changeTransferPolicyNameForRevert is the ChangeTransferPolicy object name a RestoreActiveCommit selects:
// the name the PromotionStrategy controller assigns to spec.branch.
func changeTransferPolicyNameForRevert(rc *promoterv1alpha1.RestoreActiveCommit) string {
	if rc.Spec.PromotionStrategyRef.Name == "" || rc.Spec.Branch == "" {
		return ""
	}
	return utils.ChangeTransferPolicyNameForEnvironment(rc.Spec.PromotionStrategyRef.Name, rc.Spec.Branch)
}

// restoreActiveCommitsForPolicy lists the RestoreActiveCommits that select this policy, including ones
// being deleted: those still hold promotion until releaseRestoreActiveCommits releases them.
func (r *ChangeTransferPolicyReconciler) restoreActiveCommitsForPolicy(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy) ([]promoterv1alpha1.RestoreActiveCommit, error) {
	list := &promoterv1alpha1.RestoreActiveCommitList{}
	// Namespace list, filtered in memory. A field index only works on the cache client, and this
	// check also runs from tests that use a direct client. A namespace has few RestoreActiveCommits.
	err := r.List(ctx, list, client.InNamespace(ctp.Namespace))
	if err != nil {
		return nil, fmt.Errorf("failed to list RestoreActiveCommits for ChangeTransferPolicy %q: %w", ctp.Name, err)
	}
	matched := make([]promoterv1alpha1.RestoreActiveCommit, 0, len(list.Items))
	for i := range list.Items {
		rc := &list.Items[i]
		if changeTransferPolicyNameForRevert(rc) != ctp.Name {
			continue
		}
		matched = append(matched, *rc)
	}
	return matched, nil
}

// revertGate is the restore hold for one ChangeTransferPolicy reconcile. pendingRevert is set when
// a RestoreActiveCommit for this policy has not finished its restore yet; otherwise isRestore /
// unblocked / blockedDryShas come from restoreState: the restore in force at the active tip, which with
// an activePath can sit under commits that left that path alone (git.RestoreBlockState).
type revertGate struct {
	pendingRevert  string
	blockedDryShas []string
	state          git.RestoreBlock
	isRestore      bool
	unblocked      bool
}

// blocksDrySha reports whether the restore at the active tip keeps drySha from being promoted: it is
// one of the dry SHAs the restore moved off of. That holds after Promoter-restore-unblocked-at too:
// the release lifts the auto-merge hold for new dry SHAs, not for the ones the restore rolled back.
func (gate revertGate) blocksDrySha(drySha string) bool {
	return gate.isRestore && slices.Contains(gate.blockedDryShas, drySha)
}

// restoreStatus is the gate as status.restore reports it, or nil when nothing is held or blocked.
func (gate revertGate) restoreStatus() *promoterv1alpha1.ChangeTransferPolicyRestoreStatus {
	if gate.pendingRevert != "" {
		return &promoterv1alpha1.ChangeTransferPolicyRestoreStatus{State: promoterv1alpha1.RestoreStateRestoring}
	}
	if !gate.isRestore {
		return nil
	}
	status := &promoterv1alpha1.ChangeTransferPolicyRestoreStatus{
		RestoreSha:     gate.state.RestoreSha,
		RestoredFrom:   gate.state.RestoredFrom,
		BlockedDryShas: gate.blockedDryShas,
		State:          promoterv1alpha1.RestoreStateRestored,
	}
	if gate.unblocked {
		status.State = promoterv1alpha1.RestoreStateReleased
		if !gate.state.UnblockedAt.IsZero() {
			status.ReleasedAt = &metav1.Time{Time: gate.state.UnblockedAt}
		}
	}
	return status
}

// commitNotInClone reports whether err is git failing to resolve a commit that is not in the clone.
// A partial clone tries to fetch the object first, so the text is "Not a valid commit name" or
// "not our ref" rather than only "Not a valid object name". Other git failures do not match.
func commitNotInClone(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "Not a valid object name") ||
		strings.Contains(msg, "Not a valid commit name") ||
		strings.Contains(msg, "not our ref")
}

// releaseRestoreActiveCommits removes this controller's finalizer from each RestoreActiveCommit that
// has finished, and returns the RestoreActiveCommits that still hold promotion (see evaluateRevertGate).
//
// The RestoreActiveCommit adds this finalizer itself, before any git work, so a pushed restore always
// passes through here whichever controller runs first. The finalizer is released only when:
//  1. the RestoreActiveCommit is being deleted,
//  2. its own finalizer is gone, so no git write for it is in flight, and
//  3. persisted reflects its outcome: status.activeSha is empty (deleted before it wrote anything), or
//     persisted.active.hydrated.sha is status.activeSha or a descendant of it.
//
// persisted is the status read at the start of this reconcile, not the one being computed. Status.restore
// is written in the same status update as active.hydrated.sha, so once that SHA has reached the
// restore, the restore (or what replaced it) is already recorded. A RestoreActiveCommit recorded by this
// reconcile is released on the next one, which Reconcile requeues for (see requeueDuration):
// the RestoreActiveCommit's own events can all have arrived before the status write, for example when an
// earlier write failed and was retried, and would then leave it waiting for the periodic requeue.
func (r *ChangeTransferPolicyReconciler) releaseRestoreActiveCommits(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, persisted *promoterv1alpha1.ChangeTransferPolicyStatus, gitOperations *git.EnvironmentOperations) ([]promoterv1alpha1.RestoreActiveCommit, error) {
	logger := log.FromContext(ctx)
	reverts, err := r.restoreActiveCommitsForPolicy(ctx, ctp)
	if err != nil {
		return nil, err
	}
	holding := make([]promoterv1alpha1.RestoreActiveCommit, 0, len(reverts))
	for i := range reverts {
		rc := &reverts[i]
		done, err := restoreActiveCommitRecorded(ctx, rc, persisted, gitOperations)
		if err != nil {
			return nil, err
		}
		if !done {
			holding = append(holding, *rc)
			continue
		}
		if controllerutil.RemoveFinalizer(rc, promoterv1alpha1.ChangeTransferPolicyRestoreFinalizer) {
			if err := r.Update(ctx, rc); err != nil && !k8s_errors.IsNotFound(err) {
				return nil, fmt.Errorf("failed to remove finalizer from RestoreActiveCommit %q: %w", rc.Name, err)
			}
			logger.Info("Released RestoreActiveCommit", "restoreActiveCommit", rc.Name, "activeSha", rc.Status.ActiveSha)
		}
	}
	return holding, nil
}

// releaseUnwrittenRestoreActiveCommits removes this controller's finalizer from each RestoreActiveCommit
// that was deleted before it wrote anything: it is being deleted, its own finalizer is gone, and
// status.activeSha is empty. That is the part of releaseRestoreActiveCommits that needs neither git nor
// this policy's status, so Reconcile runs it first. Otherwise a reconcile that keeps failing earlier
// (git unreachable, a missing proposed branch) would leave a cancelled restore terminating.
// RestoreActiveCommits that recorded a result are left to releaseRestoreActiveCommits.
func (r *ChangeTransferPolicyReconciler) releaseUnwrittenRestoreActiveCommits(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy) error {
	reverts, err := r.restoreActiveCommitsForPolicy(ctx, ctp)
	if err != nil {
		return err
	}
	for i := range reverts {
		rc := &reverts[i]
		if rc.DeletionTimestamp.IsZero() || rc.Status.ActiveSha != "" ||
			controllerutil.ContainsFinalizer(rc, promoterv1alpha1.RestoreActiveCommitFinalizer) {
			continue
		}
		if !controllerutil.RemoveFinalizer(rc, promoterv1alpha1.ChangeTransferPolicyRestoreFinalizer) {
			continue
		}
		if err := r.Update(ctx, rc); err != nil && !k8s_errors.IsNotFound(err) {
			return fmt.Errorf("failed to remove finalizer from RestoreActiveCommit %q: %w", rc.Name, err)
		}
		log.FromContext(ctx).Info("Released RestoreActiveCommit that was deleted before it wrote anything", "restoreActiveCommit", rc.Name)
	}
	return nil
}

// restoreActiveCommitRecorded reports whether rc has finished and its outcome is in persisted (see
// releaseRestoreActiveCommits).
func restoreActiveCommitRecorded(ctx context.Context, rc *promoterv1alpha1.RestoreActiveCommit, persisted *promoterv1alpha1.ChangeTransferPolicyStatus, gitOperations *git.EnvironmentOperations) (bool, error) {
	if rc.DeletionTimestamp.IsZero() || controllerutil.ContainsFinalizer(rc, promoterv1alpha1.RestoreActiveCommitFinalizer) {
		return false, nil
	}
	activeSha := rc.Status.ActiveSha
	if activeSha == "" {
		return true, nil
	}
	recorded := persisted.Active.Hydrated.Sha
	if recorded == "" {
		return false, nil
	}
	if recorded == activeSha {
		return true, nil
	}
	isAncestor, err := gitOperations.CommitIsAncestor(ctx, activeSha, recorded)
	if commitNotInClone(err) {
		// The recorded tip predates the restore (it was fetched before the restore was pushed), or the
		// branch was force-pushed. Wait: the next status write moves the recorded tip forward.
		log.FromContext(ctx).V(4).Info("RestoreActiveCommit restore is not in the clone yet; keeping finalizer",
			"restoreActiveCommit", rc.Name, "activeSha", activeSha, "recorded", recorded)
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("failed to check whether RestoreActiveCommit %q restore %q is recorded at %q: %w", rc.Name, activeSha, recorded, err)
	}
	return isAncestor, nil
}

// anyRestoreActiveCommitRecorded reports whether status records the outcome of any of holding, the
// RestoreActiveCommits releaseRestoreActiveCommits kept because the persisted status did not. Called
// with the status this reconcile computed, it tells whether the next reconcile has one to release.
func anyRestoreActiveCommitRecorded(ctx context.Context, holding []promoterv1alpha1.RestoreActiveCommit, status *promoterv1alpha1.ChangeTransferPolicyStatus, gitOperations *git.EnvironmentOperations) (bool, error) {
	for i := range holding {
		recorded, err := restoreActiveCommitRecorded(ctx, &holding[i], status, gitOperations)
		if err != nil || recorded {
			return recorded, err
		}
	}
	return false, nil
}

// markRollbackInForce writes the restore note on a rollback in force that something other than
// Promoter wrote (git revert, a pull request merged outside Promoter), so history and the UI show it as
// a restore. The gate does not need the note: it detects the rollback from content either way. A
// released rollback is left alone, since its note already exists (a person may have pushed only the
// stamp). Backfill covers rollbacks below the one in force.
//
// A failed write is logged and reported as a Warning event, never returned: the hold is already
// decided, and stopping the reconcile here would keep a pull request for a new dry SHA from opening.
// The rollback stays unmarked, so the next reconcile tries again.
func (r *ChangeTransferPolicyReconciler) markRollbackInForce(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gate revertGate, gitOperations *git.EnvironmentOperations) {
	state := gate.state
	if gate.pendingRevert != "" || !state.IsRestore || state.Marked || state.Unblocked || state.RestoredFrom == "" {
		return
	}
	if err := gitOperations.WriteRestoreNote(ctx, state.RestoreSha, state.RestoredFrom); err != nil {
		log.FromContext(ctx).Error(err, "Failed to mark rollback written outside Promoter as a restore; auto-merge stays held and the next reconcile tries again",
			"rollback", state.RestoreSha, "restoredFrom", state.RestoredFrom, "branch", ctp.Spec.ActiveBranch)
		r.Recorder.Eventf(ctp, nil, "Warning", constants.RollbackMarkFailedReason, "MarkingRollback", constants.RollbackMarkFailedMessage, state.RestoreSha, state.RestoredFrom, err)
		return
	}
	log.FromContext(ctx).Info("Marked rollback written outside Promoter as a restore",
		"rollback", state.RestoreSha, "restoredFrom", state.RestoredFrom, "branch", ctp.Spec.ActiveBranch)
	r.Recorder.Eventf(ctp, nil, "Normal", constants.RollbackMarkedReason, "MarkingRollback", constants.RollbackMarkedMessage, state.RestoreSha, state.RestoredFrom)
	// History may already list this commit as an ordinary one.
	r.enqueueChangeTransferPolicyHistory(ctp)
}

// knownPromotions returns commits this policy is promoting or has just promoted: the proposed commit,
// and the merge commit of a merged pull request whose finalizer this controller still holds (its
// promotion-history note may not be written yet). Rollback detection and backfill treat them as
// promotions, so a promotion of older content is not mistaken for a rollback while its note is pending.
// TODO: if rollbacks ever land through pull requests, leave out merged pull requests whose trailers
// carry Promoter-restored-from: their merge commits are restores, not promotions (N1).
func (r *ChangeTransferPolicyReconciler) knownPromotions(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy) ([]string, error) {
	promotions := []string{ctp.Status.Proposed.Hydrated.Sha}
	prs := &promoterv1alpha1.PullRequestList{}
	if err := r.List(ctx, prs, ctpPullRequestListOptions(ctp)); err != nil {
		return nil, fmt.Errorf("failed to list PullRequests for ChangeTransferPolicy %q: %w", ctp.Name, err)
	}
	for i := range prs.Items {
		pr := &prs.Items[i]
		if pr.Status.State == promoterv1alpha1.PullRequestMerged && pr.Status.MergedTargetSha != "" &&
			controllerutil.ContainsFinalizer(pr, promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer) {
			promotions = append(promotions, pr.Status.MergedTargetSha)
		}
	}
	return promotions, nil
}

// evaluateRevertGate decides the restore hold for this reconcile. holding is what
// releaseRestoreActiveCommits returned: while any RestoreActiveCommit for this policy still holds,
// every proposed SHA is blocked without reading git. Otherwise the gate is the restore in force (see
// restoreState). A rollback blocks the dry SHAs it moved off of for as long as it is in force, and
// blocks auto-merge until Promoter-restore-unblocked-at is stamped.
func evaluateRevertGate(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, holding []promoterv1alpha1.RestoreActiveCommit, promotions []string, gitOperations *git.EnvironmentOperations) (revertGate, error) {
	if len(holding) > 0 {
		return revertGate{pendingRevert: holding[0].Name}, nil
	}
	state, err := restoreState(ctx, ctp, promotions, gitOperations)
	if err != nil {
		return revertGate{}, err
	}
	return revertGate{
		state:          state,
		isRestore:      state.IsRestore,
		unblocked:      state.Unblocked,
		blockedDryShas: state.BlockedDryShas,
	}, nil
}

// restoreState is git.RestoreBlockState for the active tip. promotions (see knownPromotions) are
// promotions in flight: a rollback that does not carry Promoter-restored-from is ignored when the
// active tip is one of them or has the same content as one. Such a tip is a promotion being merged
// (for example a dry branch that was reset to an older commit and promoted through a pull request), not
// a rollback, and its promotion-history note may not have been written yet when this reconcile reads it.
func restoreState(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, promotions []string, gitOperations *git.EnvironmentOperations) (git.RestoreBlock, error) {
	tip := ctp.Status.Active.Hydrated.Sha
	// One git log for the active tip's promotion-history note. RestoreBlockState reads that note
	// more than once when the tip is a restore, and GetHistoryNote does not fill the cache on a miss.
	if err := gitOperations.LoadHistoryNotes(ctx, tip); err != nil {
		return git.RestoreBlock{}, fmt.Errorf("failed to prefetch history note for active tip %q: %w", tip, err)
	}
	state, err := gitOperations.RestoreBlockState(ctx, tip, ctp.Spec.ActiveBranch, ctp.Spec.ActivePath, promotions...)
	if err != nil {
		return git.RestoreBlock{}, fmt.Errorf("failed to read restore gate for active tip %q: %w", tip, err)
	}
	return state, nil
}

// mergePullRequests tries to merge the pull request if all the checks have passed and the
// environment is set to auto merge. A pending RestoreActiveCommit, or a restore tip whose note lacks
// Promoter-restore-unblocked-at, blocks auto-merge for every proposed dry SHA. Deleting the
// RestoreActiveCommit stamps that trailer and is what lets an open pull request merge, such as one
// opened for a dry SHA that arrived after the restore. The dry SHA the restore rolled back stays
// blocked after the release (see revertGate.blocksDrySha).
func (r *ChangeTransferPolicyReconciler) mergePullRequests(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gate revertGate) (*promoterv1alpha1.PullRequest, error) {
	logger := log.FromContext(ctx)

	for i, status := range ctp.Status.Proposed.CommitStatuses {
		if status.Phase != string(promoterv1alpha1.CommitPhaseSuccess) {
			logger.V(4).Info("Proposed commit status is not success", "key", ctp.Spec.ProposedCommitStatuses[i].Key, "sha", ctp.Status.Proposed.Hydrated.Sha, "phase", status.Phase)
			return nil, nil
		}
	}

	if !*ctp.Spec.AutoMerge {
		return nil, nil
	}

	if gate.pendingRevert != "" {
		logger.Info("RestoreActiveCommit restore is still pending; not auto-merging",
			"restoreActiveCommit", gate.pendingRevert,
			"branch", ctp.Spec.ActiveBranch,
			"drySha", ctp.Status.Proposed.Dry.Sha)
		return nil, nil
	}
	if gate.isRestore && !gate.unblocked {
		logger.Info("Restore commit blocks auto-merge until Promoter-restore-unblocked-at is stamped",
			"branch", ctp.Spec.ActiveBranch,
			"active", ctp.Status.Active.Hydrated.Sha,
			"drySha", ctp.Status.Proposed.Dry.Sha)
		return nil, nil
	}
	// A pull request opened for this dry SHA before the restore is left open (skipPullRequestAfterRevert
	// only stops new ones), so the release must not auto-merge it.
	if gate.blocksDrySha(ctp.Status.Proposed.Dry.Sha) {
		logger.Info("Restore commit blocks auto-merge of the dry SHA it rolled back",
			"branch", ctp.Spec.ActiveBranch,
			"active", ctp.Status.Active.Hydrated.Sha,
			"drySha", ctp.Status.Proposed.Dry.Sha)
		return nil, nil
	}

	prl := promoterv1alpha1.PullRequestList{}
	// Find the PRs that match the proposed commit and the environment. There should only be one.
	err := r.List(ctx, &prl, &client.ListOptions{
		Namespace: ctp.Namespace,
		LabelSelector: labels.SelectorFromSet(map[string]string{
			promoterv1alpha1.PromotionStrategyLabel:    utils.KubeSafeLabel(ctp.Labels[promoterv1alpha1.PromotionStrategyLabel]),
			promoterv1alpha1.ChangeTransferPolicyLabel: utils.KubeSafeLabel(ctp.Name),
			promoterv1alpha1.EnvironmentLabel:          utils.KubeSafeLabel(ctp.Spec.ActiveBranch),
		}),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list PullRequests for ChangeTransferPolicy %s and Environment %s: %w", ctp.Name, ctp.Spec.ActiveBranch, err)
	}

	if len(prl.Items) > 1 {
		return nil, tooManyPRsError(&prl)
	}

	if len(prl.Items) != 1 {
		return nil, nil
	}

	// We found 1 pull request process it.
	pullRequest := prl.Items[0]
	if pullRequest.Status.State == promoterv1alpha1.PullRequestOpen {
		logger.Info("Commit status checks passed", "branch", ctp.Spec.ActiveBranch,
			"activeCommitStatuses", ctp.Status.Active.CommitStatuses,
			"proposedCommitStatuses", ctp.Status.Proposed.CommitStatuses,
			"activeDryCommitTime", ctp.Status.Active.Dry.CommitTime)
	}

	if pullRequest.Status.State != promoterv1alpha1.PullRequestOpen {
		// Nothing to do, the PR has to be open to be merged.
		return &pullRequest, nil
	}

	if pullRequest.Spec.State != promoterv1alpha1.PullRequestOpen {
		// This is for the case where the PR is set to merge in k8s but something else is blocking it, like an external commit status check.
		logger.Info("Pull request can not be merged, probably due to SCM", "pr", pullRequest.Name)

		return &pullRequest, nil
	}

	if pullRequest.Spec.MergeSha != ctp.Status.Proposed.Hydrated.Sha {
		// The checks above passed for the current proposed commit, but this pull request still names another
		// one: createOrUpdatePullRequest did not refresh it this reconcile (for example the proposed and active
		// dry SHAs match after the DRY branch was rewound to the live version), or this copy predates the
		// refresh. Marking it merged would ask the SCM for a merge it refuses, and spec.state stays merged
		// when a later dry commit refreshes mergeSha, so that commit would merge without its own checks.
		logger.Info("Pull request mergeSha is not the proposed commit; not marking it merged",
			"pr", pullRequest.Name,
			"mergeSha", pullRequest.Spec.MergeSha,
			"proposed", ctp.Status.Proposed.Hydrated.Sha)
		return &pullRequest, nil
	}

	if pullRequest.Status.ID == "" {
		// We could rely on XValidation to catch the missing ID when setting the PR to merged, but this gives a
		// better error message.

		// If the PR has a ready condition with status false, get that reason/message for this error message.
		prReadyCondition := meta.FindStatusCondition(pullRequest.Status.Conditions, string(promoterConditions.Ready))
		if prReadyCondition != nil && prReadyCondition.Status == metav1.ConditionFalse {
			return &pullRequest, fmt.Errorf("cannot merge PullRequest without an ID: PullRequest not ready: %s: %s", prReadyCondition.Reason, prReadyCondition.Message)
		}

		return &pullRequest, fmt.Errorf("cannot merge PullRequest %q without an ID", pullRequest.Name)
	}

	// Update the PR state to merged using SSA.
	// Re-specify labels, owner references, finalizers, and spec so this field manager stays consistent with createOrUpdatePullRequest.
	prApply := pullRequestApplyOwnedByChangeTransferPolicy(&pullRequest, ptr.To(promoterv1alpha1.PullRequestMerged), true)

	// Apply using Server-Side Apply with Patch to get the result directly
	pr := &promoterv1alpha1.PullRequest{}
	pr.Name = pullRequest.Name
	pr.Namespace = pullRequest.Namespace
	if err := r.Patch(ctx, pr, utils.ApplyPatch{ApplyConfig: prApply}, client.FieldOwner(constants.ChangeTransferPolicyControllerFieldOwner), client.ForceOwnership); err != nil {
		return &pullRequest, fmt.Errorf("failed to apply PR %q state to merged: %w", pullRequest.Name, err)
	}
	r.Recorder.Eventf(ctp, nil, "Normal", constants.PullRequestMergedReason, "MergingPullRequest", constants.PullRequestMergedMessage, pr.Name)
	logger.Info("Merged pull request")
	return pr, nil
}

// gitMergeStrategyOurs tests if there is a conflict between the active and proposed branches. If there is, we
// perform a merge with ours as the strategy. This is to prevent conflicts in the pull request by assuming that
// the proposed branch is the source of truth.
//
// Returns true if a merge was performed (and therefore the proposed branch tip on origin is now ahead of
// ctp.Status.Proposed.Hydrated.Sha as set by calculateStatus). Callers should requeue rather than continue this
// reconcile when true is returned, so that the next reconcile re-derives Status.Proposed from the new tip.
func (r *ChangeTransferPolicyReconciler) gitMergeStrategyOurs(ctx context.Context, gitOperations *git.EnvironmentOperations, ctp *promoterv1alpha1.ChangeTransferPolicy) (bool, error) {
	logger := log.FromContext(ctx)

	proposedSha := ctp.Status.Proposed.Hydrated.Sha
	activeSha := ctp.Status.Active.Hydrated.Sha
	if proposedSha != "" && proposedSha == activeSha {
		logger.V(4).Info("Skipping conflict check, proposed and active hydrated tips are the same commit", "sha", proposedSha)
		return false, nil
	}

	logger.Info("Testing for conflicts between branches", "proposed", ctp.Spec.ProposedBranch, "active", ctp.Spec.ActiveBranch)

	// Check if there's a conflict between branches
	hasConflict, err := gitOperations.HasConflict(ctx, ctp.Spec.ProposedBranch, ctp.Spec.ActiveBranch)
	if err != nil {
		return false, fmt.Errorf("failed to check for conflicts between branches %q and %q: %w", ctp.Spec.ProposedBranch, ctp.Spec.ActiveBranch, err)
	}

	if !hasConflict {
		logger.V(4).Info("No conflicts detected between branches", "proposed", ctp.Spec.ProposedBranch, "active", ctp.Spec.ActiveBranch)
		return false, nil // No conflict, nothing to do
	}

	// If we have a conflict, perform a merge with "ours" strategy
	logger.Info("Conflicts detected, performing merge with 'ours' strategy", "proposed", ctp.Spec.ProposedBranch, "active", ctp.Spec.ActiveBranch, "activePath", ctp.Spec.ActivePath)

	if ctp.Spec.ActivePath != "" {
		err = gitOperations.MergeWithOursStrategyForPath(ctx, ctp.Spec.ProposedBranch, ctp.Spec.ActiveBranch, ctp.Spec.ActivePath)
	} else {
		err = gitOperations.MergeWithOursStrategy(ctx, ctp.Spec.ProposedBranch, ctp.Spec.ActiveBranch)
	}
	if err != nil {
		return false, fmt.Errorf("failed to merge branches %q and %q with 'ours' strategy: %w", ctp.Spec.ProposedBranch, ctp.Spec.ActiveBranch, err)
	}

	r.Recorder.Eventf(ctp, nil, "Normal", constants.ResolvedConflictReason, "ResolvingConflict", constants.ResolvedConflictMessage, ctp.Spec.ProposedBranch, ctp.Spec.ActiveBranch)

	return true, nil
}

// handleFinalizer ensures ChangeTransferPolicyPullRequestCleanupFinalizer is on the CTP while it exists so deletion
// runs handleCTPCleanupOnDelete (strip ChangeTransferPolicyPullRequestFinalizer from PullRequests) before the policy
// is removed. This is reconciled at entry, separate from PullRequest SSA in createOrUpdatePullRequest / mergePullRequests.
//
// The first bool is true when Reconcile should not run normal promotion work (for example the CTP is deleting, so we
// must not re-add PR finalizers via createOrUpdatePullRequest / mergePullRequests).
func (r *ChangeTransferPolicyReconciler) handleFinalizer(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy) (bool, error) {
	finalizer := promoterv1alpha1.ChangeTransferPolicyPullRequestCleanupFinalizer

	if ctp.DeletionTimestamp.IsZero() {
		if !controllerutil.AddFinalizer(ctp, finalizer) {
			// Already has the finalizer.
			return false, nil
		}

		// A single attempt, not a Get-retry loop: on conflict Reconcile returns the error and the
		// standard workqueue rate limiter retries with a fresh top-level Get on the next Reconcile
		// call. Re-Getting here would overwrite ctp -- including status.conditions, which Reconcile
		// already reset via RemoveReadyCondition -- with whatever was last persisted, silently
		// reintroducing a stale Ready condition from an earlier failed reconcile.
		if err := r.Update(ctx, ctp); err != nil {
			return false, fmt.Errorf("failed to add finalizer: %w", err)
		}
		return false, nil
	}

	// If we're here, the object is being deleted
	if !controllerutil.ContainsFinalizer(ctp, finalizer) {
		// Finalizer already removed; still skip normal reconcile while terminating.
		return true, nil
	}

	// Remove CTP finalizers from any PRs. The CTP is being deleted, we don't care about monitoring those PRs anymore.
	err := r.handleCTPCleanupOnDelete(ctx, ctp)
	if err != nil {
		return false, fmt.Errorf("failed to clean up PullRequest finalizers for deleted ChangeTransferPolicy: %w", err)
	}

	// A single attempt, not a Get-retry loop: see the add-finalizer path above.
	if controllerutil.RemoveFinalizer(ctp, finalizer) {
		if err := r.Update(ctx, ctp); err != nil {
			return true, fmt.Errorf("failed to remove finalizer: %w", err)
		}
	}
	return true, nil
}

// TemplatePullRequest renders the title and description of a pull request using the provided data map.
func TemplatePullRequest(prt promoterv1alpha1.PullRequestTemplate, data map[string]any) (string, string, error) {
	title, err := utils.RenderStringTemplate(prt.Title, data)
	if err != nil {
		return "", "", fmt.Errorf("failed to render pull request title template: %w", err)
	}

	description, err := utils.RenderStringTemplate(prt.Description, data)
	if err != nil {
		return "", "", fmt.Errorf("failed to render pull request description template: %w", err)
	}

	return title, description, nil
}

// TemplateCommitMessage renders the commit message template of a pull request template using the
// provided data map. Returns an empty string if the commit message template is empty.
func TemplateCommitMessage(prt promoterv1alpha1.PullRequestTemplate, data map[string]any) (string, error) {
	if prt.CommitMessage == "" {
		return "", nil
	}
	commitMessage, err := utils.RenderStringTemplate(prt.CommitMessage, data)
	if err != nil {
		return "", fmt.Errorf("failed to render pull request commit message template: %w", err)
	}
	return commitMessage, nil
}

// templatePullRequestAndCommitMessage renders the title, description and merge commit message of a
// pull request template. Trailing newlines are trimmed from the commit message so the trailer block
// appended later remains its final paragraph.
func templatePullRequestAndCommitMessage(prt promoterv1alpha1.PullRequestTemplate, data map[string]any) (title, description, commitMessage string, err error) {
	title, description, err = TemplatePullRequest(prt, data)
	if err != nil {
		return "", "", "", fmt.Errorf("failed to template pull request: %w", err)
	}
	commitMessage, err = TemplateCommitMessage(prt, data)
	if err != nil {
		return "", "", "", fmt.Errorf("failed to template pull request commit message: %w", err)
	}
	return title, description, strings.TrimRight(commitMessage, "\n"), nil
}

// assembleCommitMessageWithTrailers joins a human-readable base message with promoter trailers.
// The title and description are never substituted for an empty base.
func assembleCommitMessageWithTrailers(base string, commitTrailers trailers) string {
	if len(commitTrailers) == 0 {
		return base
	}
	if base == "" {
		// git treats the first paragraph of a message as the subject and never parses it as trailers,
		// so a message made only of the trailer block yields no trailers from git interpret-trailers
		// (ParseTrailersFromMessage), and the promotion history note would be silently skipped. A
		// leading blank line is not enough: git strips leading blank lines when it creates the merge
		// commit. Use a minimal subject so the trailers always form a separate, final paragraph.
		base = "Promote"
		if target := commitTrailers[constants.TrailerPullRequestTargetBranch]; target != "" {
			base = fmt.Sprintf("Promote to `%s`", target)
		}
	}
	return fmt.Sprintf("%s\n\n%s", base, commitTrailers)
}

// changeTransferPolicyPredicate filters the events on ChangeTransferPolicies themselves that start a reconcile.
func changeTransferPolicyPredicate() predicate.Predicate {
	return predicate.Or(
		predicate.GenerationChangedPredicate{},
		// Webhooks trigger reconciliations by bumping an annotation.
		// TODO: use a custom predicate to only trigger on the specific annotation change.
		predicate.AnnotationChangedPredicate{},
	)
}

// pullRequestUpdateEnqueuesChangeTransferPolicyPredicate limits CTP reconciles triggered by owned
// PullRequests. Without it, bare Owns(PullRequest) re-enqueues CTP on every PR status write and can
// drive a CTP→PR→CTP feedback loop (PR SCM sync → status churn → CTP SSA → PR generation bump → repeat).
//
// Enqueues CTP on:
//   - Create and Delete of the owned PullRequest
//   - Update when metadata.generation changes (spec was patched — title, commit.message, state, etc.)
//   - Update when the CTP pull-request finalizer is added or removed
//   - Update when status.state changes (open, merged, closed, or cleared on external close)
//   - Update when status.mergedTargetSha changes. SCMs that do not return the merge commit SHA from a merge
//     (Gitea, Forgejo) leave it empty when the PR is marked merged, and the PullRequest controller reads it
//     from the SCM after deleting the PR. That update leaves status.state unchanged, but it is what makes the
//     PR's deletion outcome final, which the CTP waits for before releasing its finalizer.
//   - Update when status.id is first set ("" → non-empty; PR now exists on the SCM)
//   - Update when the Ready condition's status changes (including appearing or disappearing). The CTP
//     inherits a not-Ready PR's condition, so without this a CTP whose PR recovers from a transient
//     failure would stay not-Ready until its periodic requeue.
//   - Update when the Ready condition catches up to the current generation (its observedGeneration was
//     behind metadata.generation and now matches it). A CTP reconcile that runs between a PR spec patch
//     and the PR controller's next reconcile records "Ready condition is not up to date"; the catch-up
//     usually leaves the Ready status unchanged, so without this the CTP would stay not-Ready until its
//     periodic requeue.
//
// Does not enqueue CTP on status-only updates, including:
//   - status.url (stable or changed)
//   - status.prCreationTime (e.g. fake FindOpen returns time.Now() each sync)
//   - other status.conditions changes (Ready message, reason, lastTransitionTime, or observedGeneration
//     when the condition was already current or is still behind)
//   - status.observedGeneration
//   - status.id changes after the ID is already populated
func pullRequestUpdateEnqueuesChangeTransferPolicyPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(event.CreateEvent) bool { return true },
		DeleteFunc: func(event.DeleteEvent) bool { return true },
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldPR, ok := e.ObjectOld.(*promoterv1alpha1.PullRequest)
			if !ok || oldPR == nil {
				return false
			}
			newPR, ok := e.ObjectNew.(*promoterv1alpha1.PullRequest)
			if !ok || newPR == nil {
				return false
			}
			if oldPR.Generation != newPR.Generation {
				return true
			}
			oldHasCTPFinalizer := controllerutil.ContainsFinalizer(oldPR, promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer)
			newHasCTPFinalizer := controllerutil.ContainsFinalizer(newPR, promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer)
			if oldHasCTPFinalizer != newHasCTPFinalizer {
				return true
			}
			if oldPR.Status.State != newPR.Status.State {
				return true
			}
			if oldPR.Status.MergedTargetSha != newPR.Status.MergedTargetSha {
				return true
			}
			if oldPR.Status.ID == "" && newPR.Status.ID != "" {
				return true
			}
			if readyConditionStatus(oldPR) != readyConditionStatus(newPR) {
				return true
			}
			if !readyConditionCurrent(oldPR) && readyConditionCurrent(newPR) {
				return true
			}
			return false
		},
	}
}

// Field indexes on ChangeTransferPolicy used to find the policies that read a CommitStatus.
const (
	ctpProposedHydratedShaIndex = ".status.proposed.hydrated.sha"
	ctpActiveHydratedShaIndex   = ".status.active.hydrated.sha"
)

// commitStatusPhaseChangedPredicate passes the CommitStatus events that can change what a
// ChangeTransferPolicy decides. Every decision that reads a commit status phase asks only whether it
// is success: the policy merges when all of its proposed statuses are success, and
// DependentsSuccessfulCommitStatus treats an upstream environment as healthy when all of its active
// statuses are success. So an update wakes the policy only when it moves the CommitStatus across the
// success boundary, moves it to another SHA, or changes the commit-status key label the policy
// selects by. Creates and deletes always pass: a second CommitStatus for the same key and SHA makes
// the policy treat that key as pending, whatever its phase.
//
// Dropped updates leave copies in the policy's status behind until its next reconcile: a change
// between pending and failure, and description and URL edits. Those copies are informational. A
// PromotionBlocked event that names the failure phase is emitted on that next reconcile.
//
// Creates from the informer's initial list are dropped. Every ChangeTransferPolicy is reconciled
// on controller start through its own informer and reads current CommitStatus state, so waking it
// again for each existing CommitStatus would only repeat its git work.
func commitStatusPhaseChangedPredicate() predicate.Funcs {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			return !e.IsInInitialList
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldCS, okOld := e.ObjectOld.(*promoterv1alpha1.CommitStatus)
			newCS, okNew := e.ObjectNew.(*promoterv1alpha1.CommitStatus)
			if !okOld || !okNew {
				return false
			}
			return (oldCS.Spec.Phase == promoterv1alpha1.CommitPhaseSuccess) != (newCS.Spec.Phase == promoterv1alpha1.CommitPhaseSuccess) ||
				oldCS.Spec.Sha != newCS.Spec.Sha ||
				oldCS.Labels[promoterv1alpha1.CommitStatusLabel] != newCS.Labels[promoterv1alpha1.CommitStatusLabel]
		},
		DeleteFunc:  func(event.DeleteEvent) bool { return true },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

// enqueueChangeTransferPoliciesForCommitStatus maps a CommitStatus event to every
// ChangeTransferPolicy whose active or proposed hydrated SHA is the CommitStatus's SHA. On an
// update that moves the CommitStatus to another SHA, policies on the previous SHA are enqueued too:
// for them the status has disappeared, which reads as pending.
//
// Policies are matched across namespaces, the same way setCommitStatusState lists CommitStatuses.
//
// Accepted risk: policies are found through the hydrated SHAs they have recorded, and a policy records
// a new SHA only when the reconcile that discovers it ends. A CommitStatus change for that SHA made
// during that reconcile maps to no policy, so the policy keeps the phase it read until its next
// reconcile (at most one requeue interval). This needs a CommitStatus that already reports on a SHA
// the policy has not recorded, which only gates that resolve SHAs themselves do (ArgoCDCommitStatus
// reports on the branch head; external writers), and a SHA change with no pull request activity,
// which would otherwise wake the policy again. The window is the length of one reconcile.
func enqueueChangeTransferPoliciesForCommitStatus(c client.Client) handler.Funcs {
	enqueue := func(ctx context.Context, q workqueue.TypedRateLimitingInterface[reconcile.Request], objs ...client.Object) {
		shas := make([]string, 0, len(objs))
		for _, obj := range objs {
			cs, ok := obj.(*promoterv1alpha1.CommitStatus)
			if !ok {
				continue
			}
			shas = append(shas, cs.Spec.Sha)
		}
		for _, key := range changeTransferPoliciesForShas(ctx, c, shas...) {
			q.Add(reconcile.Request{NamespacedName: key})
		}
	}
	return handler.Funcs{
		CreateFunc: func(ctx context.Context, e event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			enqueue(ctx, q, e.Object)
		},
		UpdateFunc: func(ctx context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			enqueue(ctx, q, e.ObjectOld, e.ObjectNew)
		},
		DeleteFunc: func(ctx context.Context, e event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			enqueue(ctx, q, e.Object)
		},
	}
}

// changeTransferPoliciesForShas returns the distinct ChangeTransferPolicies whose active or proposed
// hydrated SHA is one of shas.
//
// An empty SHA is never looked up: the hydrated-SHA indexes file every policy that has not recorded a
// hydrated SHA yet (new, or failing early) under "", across all namespaces, and enqueueing all of them
// for each new CommitStatus would cost each one a reconcile with git network calls.
func changeTransferPoliciesForShas(ctx context.Context, c client.Client, shas ...string) []types.NamespacedName {
	logger := log.FromContext(ctx)

	seen := make(map[types.NamespacedName]struct{})
	keys := make([]types.NamespacedName, 0, 2)
	for _, sha := range shas {
		if sha == "" {
			continue
		}
		for _, field := range []string{ctpActiveHydratedShaIndex, ctpProposedHydratedShaIndex} {
			var ctps promoterv1alpha1.ChangeTransferPolicyList
			if err := c.List(ctx, &ctps,
				client.MatchingFields{field: sha},
				client.UnsafeDisableDeepCopy,
			); err != nil {
				logger.Error(err, "failed to list ChangeTransferPolicies for CommitStatus SHA", "field", field, "sha", sha)
				continue
			}
			for i := range ctps.Items {
				key := client.ObjectKeyFromObject(&ctps.Items[i])
				if _, dup := seen[key]; dup {
					continue
				}
				seen[key] = struct{}{}
				keys = append(keys, key)
			}
		}
	}
	return keys
}

// readyConditionStatus returns the status of pr's Ready condition, or "" when it has none.
func readyConditionStatus(pr *promoterv1alpha1.PullRequest) metav1.ConditionStatus {
	ready := meta.FindStatusCondition(pr.Status.Conditions, string(promoterConditions.Ready))
	if ready == nil {
		return ""
	}
	return ready.Status
}

// readyConditionCurrent reports whether pr has a Ready condition whose observedGeneration matches
// pr's metadata.generation.
func readyConditionCurrent(pr *promoterv1alpha1.PullRequest) bool {
	ready := meta.FindStatusCondition(pr.Status.Conditions, string(promoterConditions.Ready))
	return ready != nil && ready.ObservedGeneration == pr.Generation
}

// metaTimeString formats a metadata timestamp for logs. A nil *metav1.Time
// implements fmt.Stringer, and calling String on it panics.
func metaTimeString(t *metav1.Time) string {
	if t == nil {
		return ""
	}
	return t.String()
}
