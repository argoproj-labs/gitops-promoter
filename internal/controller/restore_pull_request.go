package controller

import (
	"context"
	"fmt"

	"github.com/argoproj-labs/gitops-promoter/internal/git"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
)

const (
	restorePullRequestAnnotation = "promoter.argoproj.io/restore-via-pull-request"
	restorePullRequestFinalizer  = "promoter.argoproj.io/observe-restore-pull-request"
)

func restoreUsesPullRequest(restore *promoterv1alpha1.RestoreActiveCommit) bool {
	return restore.Annotations[restorePullRequestAnnotation] == "true"
}

func restorePullRequestKey(restore *promoterv1alpha1.RestoreActiveCommit) client.ObjectKey {
	return client.ObjectKey{Namespace: restore.Namespace, Name: utils.KubeSafeUniqueName(restore.Name + "-pull-request")}
}

func (r *RestoreActiveCommitReconciler) reconcileRestorePullRequest(ctx context.Context, restore *promoterv1alpha1.RestoreActiveCommit, policy *promoterv1alpha1.ChangeTransferPolicy, operations *git.EnvironmentOperations) (*git.RestoreResult, error) {
	if policy.Spec.ActivePath == "" || policy.Spec.ActivePath == "." || policy.Spec.ActivePath == "/" {
		return nil, fmt.Errorf("restore through a pull request requires an activePath")
	}

	key := restorePullRequestKey(restore)
	request := &promoterv1alpha1.PullRequest{}
	if err := r.Get(ctx, key, request); err != nil {
		if !apierrors.IsNotFound(err) {
			return nil, err
		}
		source := "promoter-restore/" + string(restore.UID) + "/" + restore.Spec.Sha
		head, err := operations.PrepareRestorePullRequest(ctx, policy.Spec.ActiveBranch, policy.Spec.ActivePath, restore.Spec.Sha, source)
		if err != nil {
			return nil, err
		}
		if head == "" {
			active, err := operations.GetBranchSha(ctx, policy.Spec.ActiveBranch, "")
			return &git.RestoreResult{ActiveSha: active, Unchanged: true}, err
		}

		request = &promoterv1alpha1.PullRequest{
			ObjectMeta: metav1.ObjectMeta{
				Name: key.Name, Namespace: key.Namespace,
				Finalizers: []string{restorePullRequestFinalizer},
				Labels:     utils.StampInstanceIDLabel(nil),
			},
			Spec: promoterv1alpha1.PullRequestSpec{
				RepositoryReference: policy.Spec.RepositoryReference,
				Title:               fmt.Sprintf("Restore %s to %.7s", policy.Spec.ActiveBranch, restore.Spec.Sha),
				Description:         "Restore the previously promoted content. Preserve the Promoter-restored-from trailer when merging.",
				SourceBranch:        source,
				TargetBranch:        policy.Spec.ActiveBranch,
				MergeSha:            head,
				State:               promoterv1alpha1.PullRequestOpen,
			},
		}
		if err := controllerutil.SetControllerReference(restore, request, r.Scheme, controllerutil.WithBlockOwnerDeletion(false)); err != nil {
			return nil, err
		}
		return nil, r.Create(ctx, request)
	}
	if !metav1.IsControlledBy(request, restore) {
		return nil, fmt.Errorf("pull request resource %q is owned by a different restore", key.Name)
	}
	if request.Status.MergedTargetSha != "" {
		result, err := operations.ObserveRestorePullRequest(ctx, policy.Spec.ActiveBranch, policy.Spec.ActivePath, restore.Spec.Sha, request.Status.MergedTargetSha)
		if err == nil {
			meta.RemoveStatusCondition(&restore.Status.Conditions, "RestorePullRequest")
		}
		return &result, err
	}
	switch request.Status.State {
	case promoterv1alpha1.PullRequestClosed, promoterv1alpha1.PullRequestUnknown:
		return nil, fmt.Errorf("restore pull request %q closed without a verified merge; delete the restore request to cancel", request.Status.Url)
	}
	if ready := meta.FindStatusCondition(request.Status.Conditions, "Ready"); ready != nil &&
		ready.ObservedGeneration == request.Generation && ready.Status == metav1.ConditionFalse {
		return nil, fmt.Errorf("restore pull request is not ready: %s", ready.Message)
	}
	if request.Status.Url != "" {
		meta.SetStatusCondition(&restore.Status.Conditions, metav1.Condition{
			Type: "RestorePullRequest", Status: metav1.ConditionTrue, Reason: "WaitingForMerge",
			Message: request.Status.Url, ObservedGeneration: restore.Generation,
		})
	}
	return nil, nil
}

func (r *RestoreActiveCommitReconciler) finishRestorePullRequest(ctx context.Context, restore *promoterv1alpha1.RestoreActiveCommit) (bool, error) {
	request := &promoterv1alpha1.PullRequest{}
	if err := r.Get(ctx, restorePullRequestKey(restore), request); err != nil {
		return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
	}
	if !metav1.IsControlledBy(request, restore) {
		return false, fmt.Errorf("pull request resource %q is owned by a different restore", request.Name)
	}
	if request.Status.MergedTargetSha != "" {
		if restore.Status.RestoredFrom != restore.Spec.Sha {
			policy, err := r.resolveChangeTransferPolicy(ctx, restore)
			if err != nil {
				return false, err
			}
			operations, err := r.openRestoreRepository(ctx, restore, policy)
			if err != nil {
				return false, err
			}
			defer closeRestoreRepository(ctx, operations)
			result, err := operations.ObserveRestorePullRequest(ctx, policy.Spec.ActiveBranch, policy.Spec.ActivePath, restore.Spec.Sha, request.Status.MergedTargetSha)
			if err != nil {
				return false, err
			}
			restore.Status.ActiveSha = result.ActiveSha
			restore.Status.BlockedDrySha = result.BlockedDrySha
			restore.Status.RestoredFrom = restore.Spec.Sha
			meta.RemoveStatusCondition(&restore.Status.Conditions, "RestorePullRequest")
			return false, nil
		}
		if restore.Spec.BlocksEnvironment() {
			return false, fmt.Errorf("restore pull request already merged; set blockEnvironment to false to finish deleting the restore")
		}
	}
	if request.DeletionTimestamp.IsZero() {
		return false, client.IgnoreNotFound(r.Delete(ctx, request))
	}
	if controllerutil.ContainsFinalizer(request, promoterv1alpha1.PullRequestFinalizer) {
		return false, nil
	}
	if controllerutil.RemoveFinalizer(request, restorePullRequestFinalizer) {
		return false, client.IgnoreNotFound(r.Update(ctx, request))
	}
	return true, nil
}
