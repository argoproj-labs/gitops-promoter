package controller

import (
	"context"
	"fmt"
	"time"

	k8s_errors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	acv1alpha1 "github.com/argoproj-labs/gitops-promoter/applyconfiguration/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/git"
	"github.com/argoproj-labs/gitops-promoter/internal/gitauth"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

// ReleaseRestoredCommitReconciler reconciles a ReleaseRestoredCommit object.
//
// A ReleaseRestoredCommit is a one-shot git operation. It stamps Promoter-restore-unblocked-at on the
// rollback in force on its environment's activePath, wakes the ChangeTransferPolicy, and deletes
// itself. It records the rollback in status.restoreSha on one pass and stamps it on the next, and it
// records how the request ended in status.state before it deletes the object. A retry, for example
// after the delete failed, therefore never releases a rollback made in the meantime. The
// ChangeTransferPolicy reads the release from git, so a stamp pushed by hand has the same
// effect, and no finalizer is needed: deleting the object at any point leaves git either released or
// not, never half-written.
type ReleaseRestoredCommitReconciler struct {
	client.Client
	Scheme      *runtime.Scheme
	Recorder    events.EventRecorder
	SettingsMgr *settings.Manager
	// EnqueueCTP wakes the ChangeTransferPolicy after a release so auto-merge resumes without waiting
	// for its periodic requeue.
	EnqueueCTP CTPEnqueueFunc
}

// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=releaserestoredcommits,verbs=get;list;watch;patch;delete
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=releaserestoredcommits/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=promotionstrategies,verbs=get;list;watch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=changetransferpolicies,verbs=get;list;watch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=pullrequests,verbs=get;list;watch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=gitrepositories,verbs=get;list;watch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=scmproviders,verbs=get;list;watch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=clusterscmproviders,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch

// Reconcile resolves spec.promotionStrategyRef and spec.branch to that environment's
// ChangeTransferPolicy, finds the rollback in force on its activePath (git.RestoreBlockState), records it
// in status.restoreSha, and on the next pass stamps Promoter-restore-unblocked-at on it. Every outcome
// is recorded in status.state the same way, and the object is deleted on the following pass: a stamped
// rollback, no rollback in force, one that is already released, and one that another rollback has
// replaced. Git errors leave the object in place with Ready=False, and the normal retry runs it again.
func (r *ReleaseRestoredCommitReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error) {
	logger := log.FromContext(ctx)
	logger.Info("Reconciling ReleaseRestoredCommit")
	startTime := time.Now()

	var rrc promoterv1alpha1.ReleaseRestoredCommit
	// This function applies the resource status via Server-Side Apply at the end of the reconciliation. Don't write status manually.
	var previousReady *metav1.Condition
	defer utils.HandleReconciliationResult(ctx, startTime, &rrc, r.Client, r.Recorder, constants.ReleaseRestoredCommitControllerFieldOwner, &result, &err, &previousReady)

	err = r.Get(ctx, req.NamespacedName, &rrc)
	if err != nil {
		if k8s_errors.IsNotFound(err) {
			logger.Info("ReleaseRestoredCommit not found")
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to get ReleaseRestoredCommit: %w", err)
	}
	if !rrc.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	previousReady = utils.RemoveReadyCondition(&rrc)

	if err := ensureControllerInstanceIDStable(ctx, r.SettingsMgr); err != nil {
		return ctrl.Result{}, err
	}

	ctp, err := changeTransferPolicyForEnvironment(ctx, r.Client, rrc.Namespace, rrc.Spec.PromotionStrategyRef.Name, rrc.Spec.Branch)
	if err != nil {
		return ctrl.Result{}, err
	}

	// Before any git work, so a release that keeps failing is garbage-collected with its policy.
	if err := applyChangeTransferPolicyOwnerReference(ctx, r.Client, &rrc, &promoterv1alpha1.ReleaseRestoredCommit{},
		acv1alpha1.ReleaseRestoredCommit(rrc.Name, rrc.Namespace), constants.ReleaseRestoredCommitControllerFieldOwner, ctp); err != nil {
		return ctrl.Result{}, err
	}

	if rrc.Status.State != "" && rrc.Status.State != promoterv1alpha1.ReleaseStateReleasing {
		// The outcome was persisted on the previous pass. Git is not read again, so however often the
		// delete is retried, a rollback made since then stays held.
		logger.Info("Release finished; deleting ReleaseRestoredCommit", "state", rrc.Status.State, "restoreSha", rrc.Status.RestoreSha)
		if err := r.Delete(ctx, &rrc); err != nil && !k8s_errors.IsNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("failed to delete ReleaseRestoredCommit after its outcome was recorded: %w", err)
		}
		return ctrl.Result{}, nil
	}

	return r.release(ctx, &rrc, ctp)
}

// release clones the repository and runs releaseRollback in the clone. It requeues so the next pass
// stamps the recorded rollback, or deletes the object, after the status apply at the end of this
// reconcile has stored what this pass recorded. A status write does not change the generation, so
// without the requeue nothing would wake this object again.
func (r *ReleaseRestoredCommitReconciler) release(ctx context.Context, rrc *promoterv1alpha1.ReleaseRestoredCommit, ctp *promoterv1alpha1.ChangeTransferPolicy) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	scmProvider, secret, gitRepo, err := utils.GetScmProviderSecretAndGitRepositoryFromRepositoryReference(ctx, r.Client, r.SettingsMgr, ctp.Spec.RepositoryReference, ctp)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get ScmProvider and secret for repo %q: %w", ctp.Spec.RepositoryReference.Name, err)
	}
	gitAuthProvider, err := gitauth.CreateGitOperationsProvider(ctx, r.Client, scmProvider, secret, client.ObjectKey{Namespace: ctp.Namespace, Name: ctp.Spec.RepositoryReference.Name})
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to create git auth provider for ScmProvider %q: %w", scmProvider.GetName(), err)
	}
	// A clone of its own, removed when this reconcile ends: the object lives for only a few passes.
	gitOperations := git.NewEnvironmentOperations(gitRepo, gitAuthProvider, "release/"+rrc.Namespace+"/"+rrc.Name)
	defer func() {
		if rmErr := gitOperations.RemoveClone(); rmErr != nil {
			logger.Error(rmErr, "failed to remove ReleaseRestoredCommit clone")
		}
	}()
	if err := gitOperations.CloneRepo(ctx); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to clone repo %q: %w", ctp.Spec.RepositoryReference.Name, err)
	}
	if err := r.releaseRollback(ctx, rrc, ctp, gitOperations); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: 100 * time.Millisecond}, nil
}

// releaseRollback releases the rollback in force on ctp's active branch in the clone gitOperations, and
// sets rrc's status.state. The first call that finds a held rollback only records it (status.restoreSha,
// state releasing): the caller stores that and calls again, and that call writes the stamp. Every other
// call that succeeds ends the request, and emits an event for what it did or why there was nothing to stamp.
func (r *ReleaseRestoredCommitReconciler) releaseRollback(ctx context.Context, rrc *promoterv1alpha1.ReleaseRestoredCommit, ctp *promoterv1alpha1.ChangeTransferPolicy, gitOperations *git.EnvironmentOperations) error {
	logger := log.FromContext(ctx)

	// The same promotions the ChangeTransferPolicy's own gate passes (the proposed commit and the
	// merge commits of pull requests whose notes are still pending), so a release does not mark a
	// promotion as a restore.
	//
	// Listed before the notes are fetched, and the order matters: the ChangeTransferPolicy writes a
	// promotion's note and only then removes its finalizer from the pull request. A pull request
	// listed here without the finalizer therefore already has its note on the remote, and the fetch
	// below reads it. Fetching first could miss both, if the note and the finalizer removal landed
	// in between.
	// The proposed commit is read from git, as the ChangeTransferPolicy reads it: the copy in its
	// status is only as new as its last reconcile.
	proposedSha, err := gitOperations.GetBranchSha(ctx, ctp.Spec.ProposedBranch, "")
	if err != nil {
		return fmt.Errorf("failed to get proposed branch %q: %w", ctp.Spec.ProposedBranch, err)
	}
	promotions, err := knownPromotions(ctx, r.Client, ctp, proposedSha)
	if err != nil {
		return err
	}
	if err := gitOperations.FetchNotes(ctx); err != nil {
		return fmt.Errorf("failed to fetch git notes: %w", err)
	}
	activeTip, err := gitOperations.GetBranchSha(ctx, ctp.Spec.ActiveBranch, "")
	if err != nil {
		return fmt.Errorf("failed to get active branch %q: %w", ctp.Spec.ActiveBranch, err)
	}

	state, err := gitOperations.RestoreBlockState(ctx, activeTip, ctp.Spec.ActiveBranch, ctp.Spec.ActivePath, promotions...)
	if err != nil {
		return fmt.Errorf("failed to read the rollback in force on %q at %q: %w", ctp.Spec.ActiveBranch, activeTip, err)
	}
	switch {
	case !state.IsRestore:
		logger.Info("No rollback in force; nothing to release", "branch", ctp.Spec.ActiveBranch, "activeTip", activeTip)
		rrc.Status.State = promoterv1alpha1.ReleaseStateNothingToRelease
		r.Recorder.Eventf(rrc, nil, "Normal", constants.NothingToReleaseReason, "Releasing", constants.NothingToReleaseMessage, ctp.Spec.ActiveBranch, activeTip)
		return nil
	case rrc.Status.RestoreSha != "" && rrc.Status.RestoreSha != state.RestoreSha:
		// Whoever created this object asked to release the recorded rollback, not this one.
		logger.Info("Another rollback is in force; not releasing it", "branch", ctp.Spec.ActiveBranch, "recorded", rrc.Status.RestoreSha, "rollback", state.RestoreSha)
		rrc.Status.State = promoterv1alpha1.ReleaseStateSuperseded
		r.Recorder.Eventf(rrc, nil, "Normal", constants.ReleaseSupersededReason, "Releasing", constants.ReleaseSupersededMessage, rrc.Status.RestoreSha, ctp.Spec.ActiveBranch, state.RestoreSha)
		return nil
	case state.Unblocked:
		logger.Info("Rollback in force is already released", "branch", ctp.Spec.ActiveBranch, "rollback", state.RestoreSha)
		rrc.Status.State = promoterv1alpha1.ReleaseStateNothingToRelease
		if rrc.Status.RestoreSha != "" {
			// The recorded rollback was stamped, but that outcome was not stored, or someone else has
			// stamped it since it was recorded.
			rrc.Status.State = promoterv1alpha1.ReleaseStateReleased
		}
		r.Recorder.Eventf(rrc, nil, "Normal", constants.RestoreAlreadyReleasedReason, "Releasing", constants.RestoreAlreadyReleasedMessage, state.RestoreSha)
		return nil
	}

	if rrc.Status.RestoreSha == "" {
		rrc.Status.RestoreSha = state.RestoreSha
		rrc.Status.State = promoterv1alpha1.ReleaseStateReleasing
		return nil
	}

	wrote, err := gitOperations.UnblockRestore(ctx, state.RestoreSha, state.RestoredFrom, time.Now())
	if err != nil {
		return fmt.Errorf("failed to release rollback %q on %q: %w", state.RestoreSha, ctp.Spec.ActiveBranch, err)
	}
	if !wrote {
		// RestoreBlockState found a rollback but could not name the commit it put back, and the commit is
		// not marked, so there is no restore note to build. Retrying cannot change that.
		return fmt.Errorf("rollback %q on %q is not marked with %s and its restored commit is unknown; release it by pushing %s to its promotion-history note by hand",
			state.RestoreSha, ctp.Spec.ActiveBranch, constants.TrailerRestoredFrom, constants.TrailerRestoreUnblockedAt)
	}
	logger.Info("Released rollback", "branch", ctp.Spec.ActiveBranch, "rollback", state.RestoreSha)
	rrc.Status.State = promoterv1alpha1.ReleaseStateReleased
	r.Recorder.Eventf(rrc, nil, "Normal", constants.RestoreReleasedReason, "Releasing", constants.RestoreReleasedMessage, ctp.Spec.ActiveBranch, state.RestoreSha)
	if r.EnqueueCTP != nil {
		r.EnqueueCTP(ctp.Namespace, ctp.Name)
	}
	return nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *ReleaseRestoredCommitReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	// Use Direct methods to read configuration from the API server without cache during setup.
	// The cache is not started during SetupWithManager, so we must use the non-cached API reader.
	rateLimiter, err := settings.GetRateLimiterDirect[promoterv1alpha1.ReleaseRestoredCommitConfiguration, ctrl.Request](ctx, r.SettingsMgr)
	if err != nil {
		return fmt.Errorf("failed to get ReleaseRestoredCommit rate limiter: %w", err)
	}
	maxConcurrentReconciles, err := settings.GetMaxConcurrentReconcilesDirect[promoterv1alpha1.ReleaseRestoredCommitConfiguration](ctx, r.SettingsMgr)
	if err != nil {
		return fmt.Errorf("failed to get ReleaseRestoredCommit max concurrent reconciles: %w", err)
	}

	err = ctrl.NewControllerManagedBy(mgr).
		For(&promoterv1alpha1.ReleaseRestoredCommit{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		WithOptions(controller.Options{MaxConcurrentReconciles: maxConcurrentReconciles, RateLimiter: rateLimiter}).
		Complete(r)
	if err != nil {
		return fmt.Errorf("failed to create controller: %w", err)
	}
	return nil
}
