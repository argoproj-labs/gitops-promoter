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
	"errors"
	"fmt"
	"reflect"
	"time"

	k8s_errors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	acmetav1 "k8s.io/client-go/applyconfigurations/meta/v1"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	acv1alpha1 "github.com/argoproj-labs/gitops-promoter/applyconfiguration/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/git"
	"github.com/argoproj-labs/gitops-promoter/internal/gitauth"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

// RestoreActiveCommitReconciler reconciles a RestoreActiveCommit object.
//
// A RestoreActiveCommit is a one-shot git operation. It writes the restore commit and its
// promotion-history note, records the result in status, and deletes itself on the next pass. The hold
// the restore puts on the environment lives in git and is lifted with a ReleaseRestoredCommit.
//
// Two finalizers sit on every RestoreActiveCommit, and each controller removes only its own. This
// controller adds both before any git work, so the ChangeTransferPolicy sees every restore whatever
// order the two controllers run in:
//   - RestoreActiveCommitFinalizer is this controller's. It is removed once the object is terminating.
//     Reconciles of one object never overlap, so its removal means no restore write is in flight.
//   - ChangeTransferPolicyRestoreFinalizer is the ChangeTransferPolicy's. The policy holds every pull
//     request and auto-merge while it is present, and removes it once its persisted status has caught
//     up with status.activeSha (see ChangeTransferPolicyReconciler.releaseRestoreActiveCommits).
type RestoreActiveCommitReconciler struct {
	client.Client
	Scheme      *runtime.Scheme
	Recorder    events.EventRecorder
	SettingsMgr *settings.Manager
}

// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=restoreactivecommits,verbs=get;list;watch;update;patch;delete
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=restoreactivecommits/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=restoreactivecommits/finalizers,verbs=update
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=promotionstrategies,verbs=get;list;watch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=changetransferpolicies,verbs=get;list;watch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=gitrepositories,verbs=get;list;watch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=scmproviders,verbs=get;list;watch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=clusterscmproviders,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch

// Reconcile resolves spec.promotionStrategyRef and spec.branch to that environment's
// ChangeTransferPolicy, adds both finalizers, restores the policy's active branch to spec.sha once,
// records status.activeSha, and deletes the object on the following pass. Every outcome that reaches
// git records status.activeSha the same way: a written restore, a restore already released (nothing
// written), and an active branch that already had spec.sha's content (nothing written).
func (r *RestoreActiveCommitReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error) {
	logger := log.FromContext(ctx)
	logger.Info("Reconciling RestoreActiveCommit")
	startTime := time.Now()

	var rc promoterv1alpha1.RestoreActiveCommit
	// This function applies the resource status via Server-Side Apply at the end of the reconciliation. Don't write status manually.
	var previousReady *metav1.Condition
	defer utils.HandleReconciliationResult(ctx, startTime, &rc, r.Client, r.Recorder, constants.RestoreActiveCommitControllerFieldOwner, &result, &err, &previousReady)

	err = r.Get(ctx, req.NamespacedName, &rc)
	if err != nil {
		if k8s_errors.IsNotFound(err) {
			logger.Info("RestoreActiveCommit not found")
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to get RestoreActiveCommit: %w", err)
	}

	if !rc.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, r.releaseFinalizers(ctx, &rc)
	}

	// Both finalizers before any git work, so the ChangeTransferPolicy's hold covers the push and the
	// policy records the result before the object can disappear. This runs before RemoveReadyCondition
	// because the update response replaces rc, status included.
	if err := r.addFinalizers(ctx, &rc); err != nil {
		return ctrl.Result{}, err
	}

	previousReady = utils.RemoveReadyCondition(&rc)

	if err := ensureControllerInstanceIDStable(ctx, r.SettingsMgr); err != nil {
		return ctrl.Result{}, err
	}

	ctp, err := changeTransferPolicyForEnvironment(ctx, r.Client, rc.Namespace, rc.Spec.PromotionStrategyRef.Name, rc.Spec.Branch)
	if err != nil {
		return ctrl.Result{}, err
	}

	// Owner reference first: deleting the policy garbage-collects its RestoreActiveCommits.
	if err := applyChangeTransferPolicyOwnerReference(ctx, r.Client, &rc, &promoterv1alpha1.RestoreActiveCommit{},
		acv1alpha1.RestoreActiveCommit(rc.Name, rc.Namespace), constants.RestoreActiveCommitControllerFieldOwner, ctp); err != nil {
		return ctrl.Result{}, err
	}

	if rc.Status.ActiveSha != "" {
		// The result was persisted on the previous pass. The ChangeTransferPolicy's finalizer keeps the
		// object until the policy's status has caught up with it.
		logger.Info("Restore recorded; deleting RestoreActiveCommit", "activeSha", rc.Status.ActiveSha)
		if err := r.Delete(ctx, &rc); err != nil && !k8s_errors.IsNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("failed to delete RestoreActiveCommit after its restore was recorded: %w", err)
		}
		return ctrl.Result{}, nil
	}

	return r.restore(ctx, &rc, ctp)
}

// restore writes the restore commit and records status.activeSha. It requeues so the next pass deletes
// the object after the status apply at the end of this reconcile has stored the result. A status write
// does not change the generation, so without the requeue nothing would wake this object again.
func (r *RestoreActiveCommitReconciler) restore(ctx context.Context, rc *promoterv1alpha1.RestoreActiveCommit, ctp *promoterv1alpha1.ChangeTransferPolicy) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	scmProvider, secret, gitRepo, err := utils.GetScmProviderSecretAndGitRepositoryFromRepositoryReference(ctx, r.Client, r.SettingsMgr, ctp.Spec.RepositoryReference, ctp)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get ScmProvider and secret for repo %q: %w", ctp.Spec.RepositoryReference.Name, err)
	}
	gitAuthProvider, err := gitauth.CreateGitOperationsProvider(ctx, r.Client, scmProvider, secret, client.ObjectKey{Namespace: ctp.Namespace, Name: ctp.Spec.RepositoryReference.Name})
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to create git auth provider for ScmProvider %q: %w", scmProvider.GetName(), err)
	}
	// Distinct from the ChangeTransferPolicy controller's identity (namespace/name). The suffix keeps
	// the restore clone independent of the policy's long-lived clone of the same repo. The restore
	// runs once, so the clone is removed when this reconcile ends rather than kept for the life of
	// the process.
	gitOperations := git.NewEnvironmentOperations(gitRepo, gitAuthProvider, "restore/"+rc.Namespace+"/"+rc.Name)
	defer func() {
		if rmErr := gitOperations.RemoveClone(); rmErr != nil {
			logger.Error(rmErr, "failed to remove RestoreActiveCommit clone")
		}
	}()
	if err := gitOperations.CloneRepo(ctx); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to clone repo %q: %w", ctp.Spec.RepositoryReference.Name, err)
	}

	restored, err := gitOperations.RestoreActiveBranch(ctx, ctp.Spec.ActiveBranch, ctp.Spec.ActivePath, rc.Spec.Sha)
	var released *git.RestoreAlreadyReleasedError
	switch {
	case errors.As(err, &released):
		// The same restore is already in force and was released. Nothing is written, and the existing
		// stamp stays. The object finishes like any other restore.
		rc.Status.ActiveSha = released.RestoreSha
		r.Recorder.Eventf(rc, nil, "Normal", constants.RestoreAlreadyReleasedReason, "Restoring", constants.RestoreAlreadyReleasedMessage, released.RestoreSha)
	case err != nil:
		return ctrl.Result{}, fmt.Errorf("failed to restore %q to %q: %w", ctp.Spec.ActiveBranch, rc.Spec.Sha, err)
	case restored.Unchanged:
		rc.Status.ActiveSha = restored.ActiveSha
		r.Recorder.Eventf(rc, nil, "Normal", constants.AlreadyRestoredReason, "Restoring", constants.AlreadyRestoredMessage, ctp.Spec.ActiveBranch, rc.Spec.Sha, restored.ActiveSha)
	default:
		rc.Status.ActiveSha = restored.ActiveSha
		rc.Status.BlockedDrySha = restored.BlockedDrySha
		r.Recorder.Eventf(rc, nil, "Normal", constants.RestoredReason, "Restoring", constants.RestoredMessage, ctp.Spec.ActiveBranch, rc.Spec.Sha, restored.ActiveSha)
	}
	return ctrl.Result{RequeueAfter: 100 * time.Millisecond}, nil
}

// addFinalizers adds this controller's finalizer and the ChangeTransferPolicy's in one update. A
// single attempt, not a Get-retry loop: on conflict Reconcile returns the error and the standard
// workqueue rate limiter retries with a fresh top-level Get on the next Reconcile call.
func (r *RestoreActiveCommitReconciler) addFinalizers(ctx context.Context, rc *promoterv1alpha1.RestoreActiveCommit) error {
	addedOwn := controllerutil.AddFinalizer(rc, promoterv1alpha1.RestoreActiveCommitFinalizer)
	addedPolicy := controllerutil.AddFinalizer(rc, promoterv1alpha1.ChangeTransferPolicyRestoreFinalizer)
	if !addedOwn && !addedPolicy {
		return nil
	}
	if err := r.Update(ctx, rc); err != nil {
		return fmt.Errorf("failed to add finalizers: %w", err)
	}
	return nil
}

// releaseFinalizers runs on a terminating RestoreActiveCommit. It removes this controller's finalizer,
// which tells the ChangeTransferPolicy that no restore write is in flight. Nothing is written to git on
// delete, so deleting an object before it recorded status.activeSha cancels the restore.
//
// The ChangeTransferPolicy's finalizer is removed here too when the policy can no longer release it:
// the policy is gone, or it is the owner of this object and is itself being deleted. A terminating
// policy skips its normal reconcile, so it never records the restore or releases the finalizer. Under
// foreground deletion it also stays until this object, its dependent, is gone, so waiting for it
// would leave both terminating forever.
func (r *RestoreActiveCommitReconciler) releaseFinalizers(ctx context.Context, rc *promoterv1alpha1.RestoreActiveCommit) error {
	changed := controllerutil.RemoveFinalizer(rc, promoterv1alpha1.RestoreActiveCommitFinalizer)

	if controllerutil.ContainsFinalizer(rc, promoterv1alpha1.ChangeTransferPolicyRestoreFinalizer) {
		ctpName := changeTransferPolicyNameForRevert(rc)
		ctp := &promoterv1alpha1.ChangeTransferPolicy{}
		err := r.Get(ctx, client.ObjectKey{Namespace: rc.Namespace, Name: ctpName}, ctp)
		switch {
		case k8s_errors.IsNotFound(err):
			log.FromContext(ctx).Info("ChangeTransferPolicy is gone; removing its finalizer from the RestoreActiveCommit", "changeTransferPolicy", ctpName)
			changed = controllerutil.RemoveFinalizer(rc, promoterv1alpha1.ChangeTransferPolicyRestoreFinalizer) || changed
		case err != nil:
			return fmt.Errorf("failed to get ChangeTransferPolicy %q: %w", ctpName, err)
		case !ctp.DeletionTimestamp.IsZero() && ownedBy(rc, ctp):
			log.FromContext(ctx).Info("ChangeTransferPolicy that owns the RestoreActiveCommit is being deleted; removing its finalizer from the RestoreActiveCommit", "changeTransferPolicy", ctpName)
			changed = controllerutil.RemoveFinalizer(rc, promoterv1alpha1.ChangeTransferPolicyRestoreFinalizer) || changed
		default:
			// The ChangeTransferPolicy is live, or is a different object from the one that owns this
			// RestoreActiveCommit, and releases its finalizer itself.
		}
	}

	if !changed {
		return nil
	}
	// A single attempt, not a Get-retry loop: see addFinalizers.
	if err := r.Update(ctx, rc); err != nil && !k8s_errors.IsNotFound(err) {
		return fmt.Errorf("failed to remove finalizers: %w", err)
	}
	return nil
}

// ownedBy reports whether obj has an owner reference to ctp itself, matched by UID so a policy
// re-created under the same name is not taken for the one that owned obj.
func ownedBy(obj metav1.Object, ctp *promoterv1alpha1.ChangeTransferPolicy) bool {
	for _, ref := range obj.GetOwnerReferences() {
		if ref.UID == ctp.UID {
			return true
		}
	}
	return false
}

// changeTransferPolicyForEnvironment loads the PromotionStrategy named psName and the
// ChangeTransferPolicy the strategy controller created for branch. RestoreActiveCommit and
// ReleaseRestoredCommit both name an environment this way.
func changeTransferPolicyForEnvironment(ctx context.Context, c client.Client, namespace, psName, branch string) (*promoterv1alpha1.ChangeTransferPolicy, error) {
	ps := &promoterv1alpha1.PromotionStrategy{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: psName}, ps); err != nil {
		return nil, fmt.Errorf("failed to get PromotionStrategy %q: %w", psName, err)
	}
	if !strategyHasBranch(ps, branch) {
		return nil, fmt.Errorf("branch %q is not an environment on PromotionStrategy %q", branch, ps.Name)
	}
	ctpName := utils.ChangeTransferPolicyNameForEnvironment(ps.Name, branch)
	ctp := &promoterv1alpha1.ChangeTransferPolicy{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: ctpName}, ctp); err != nil {
		return nil, fmt.Errorf("failed to get ChangeTransferPolicy %q for PromotionStrategy %q branch %q: %w", ctpName, ps.Name, branch, err)
	}
	return ctp, nil
}

func strategyHasBranch(ps *promoterv1alpha1.PromotionStrategy, branch string) bool {
	for i := range ps.Spec.Environments {
		if ps.Spec.Environments[i].Branch == branch {
			return true
		}
	}
	return false
}

// ownerReferenceApplyConfiguration is a kind's generated apply configuration, which can declare
// metadata.ownerReferences.
type ownerReferenceApplyConfiguration[A any] interface {
	WithOwnerReferences(values ...*acmetav1.OwnerReferenceApplyConfiguration) A
}

// applyChangeTransferPolicyOwnerReference makes ctp the controller owner of obj via Server-Side Apply,
// so deleting the policy garbage-collects obj. RestoreActiveCommit and ReleaseRestoredCommit both name
// an environment, and both are owned by its policy. apply is obj's apply configuration with only its
// name and namespace set, so the user's spec stays with its own field manager. target is an empty
// object of obj's kind: patching it, not obj, keeps the response from overwriting the in-memory status
// the reconcile is building.
func applyChangeTransferPolicyOwnerReference[A ownerReferenceApplyConfiguration[A]](ctx context.Context, c client.Client, obj, target client.Object, apply A, fieldOwner string, ctp *promoterv1alpha1.ChangeTransferPolicy) error {
	if ownedBy(obj, ctp) {
		return nil
	}

	kind := reflect.TypeFor[promoterv1alpha1.ChangeTransferPolicy]().Name()
	gvk := promoterv1alpha1.GroupVersion.WithKind(kind)
	apply = apply.WithOwnerReferences(acmetav1.OwnerReference().
		WithAPIVersion(gvk.GroupVersion().String()).
		WithKind(gvk.Kind).
		WithName(ctp.Name).
		WithUID(ctp.UID).
		WithController(true).
		WithBlockOwnerDeletion(true))

	target.SetName(obj.GetName())
	target.SetNamespace(obj.GetNamespace())
	if err := c.Patch(ctx, target, utils.ApplyPatch{ApplyConfig: apply}, client.FieldOwner(fieldOwner), client.ForceOwnership); err != nil {
		return fmt.Errorf("failed to set owner reference on %q: %w", obj.GetName(), err)
	}
	obj.SetOwnerReferences(target.GetOwnerReferences())
	return nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *RestoreActiveCommitReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	// Use Direct methods to read configuration from the API server without cache during setup.
	// The cache is not started during SetupWithManager, so we must use the non-cached API reader.
	rateLimiter, err := settings.GetRateLimiterDirect[promoterv1alpha1.RestoreActiveCommitConfiguration, ctrl.Request](ctx, r.SettingsMgr)
	if err != nil {
		return fmt.Errorf("failed to get RestoreActiveCommit rate limiter: %w", err)
	}

	maxConcurrentReconciles, err := settings.GetMaxConcurrentReconcilesDirect[promoterv1alpha1.RestoreActiveCommitConfiguration](ctx, r.SettingsMgr)
	if err != nil {
		return fmt.Errorf("failed to get RestoreActiveCommit max concurrent reconciles: %w", err)
	}

	err = ctrl.NewControllerManagedBy(mgr).
		For(&promoterv1alpha1.RestoreActiveCommit{}, builder.WithPredicates(predicate.Or(
			predicate.GenerationChangedPredicate{},
			// deletionTimestamp is metadata, so generation does not change when a delete is requested.
			// Without this, a terminating RestoreActiveCommit would never release its own finalizer.
			predicate.Funcs{
				UpdateFunc: func(e event.UpdateEvent) bool {
					return e.ObjectOld.GetDeletionTimestamp().IsZero() && !e.ObjectNew.GetDeletionTimestamp().IsZero()
				},
			},
		))).
		// A terminating RestoreActiveCommit waits on its ChangeTransferPolicy (see releaseFinalizers).
		// When that policy starts terminating or is removed nothing changes on the RestoreActiveCommit,
		// so without this watch it would wait for the next resync.
		Watches(&promoterv1alpha1.ChangeTransferPolicy{}, handler.EnqueueRequestsFromMapFunc(r.terminatingRestoreActiveCommitsForPolicy),
			builder.WithPredicates(predicate.Funcs{
				CreateFunc:  func(event.CreateEvent) bool { return false },
				GenericFunc: func(event.GenericEvent) bool { return false },
				DeleteFunc:  func(event.DeleteEvent) bool { return true },
				UpdateFunc: func(e event.UpdateEvent) bool {
					return e.ObjectOld.GetDeletionTimestamp().IsZero() && !e.ObjectNew.GetDeletionTimestamp().IsZero()
				},
			})).
		WithOptions(controller.Options{MaxConcurrentReconciles: maxConcurrentReconciles, RateLimiter: rateLimiter}).
		Complete(r)
	if err != nil {
		return fmt.Errorf("failed to create controller: %w", err)
	}
	return nil
}

// terminatingRestoreActiveCommitsForPolicy maps a ChangeTransferPolicy to the RestoreActiveCommits that
// select it and are being deleted: the ones that may be waiting on it to release its finalizer.
func (r *RestoreActiveCommitReconciler) terminatingRestoreActiveCommitsForPolicy(ctx context.Context, obj client.Object) []reconcile.Request {
	list := &promoterv1alpha1.RestoreActiveCommitList{}
	if err := r.List(ctx, list, client.InNamespace(obj.GetNamespace())); err != nil {
		log.FromContext(ctx).Error(err, "failed to list RestoreActiveCommits for ChangeTransferPolicy", "changeTransferPolicy", obj.GetName())
		return nil
	}
	var requests []reconcile.Request
	for i := range list.Items {
		rc := &list.Items[i]
		if rc.DeletionTimestamp.IsZero() || changeTransferPolicyNameForRevert(rc) != obj.GetName() {
			continue
		}
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(rc)})
	}
	return requests
}
