package controller

import (
	"testing"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

func TestRestorePullRequestKeepsPromotionHeld(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := promoterv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	restore := &promoterv1alpha1.RestoreActiveCommit{
		ObjectMeta: metav1.ObjectMeta{
			Name: "restore", Namespace: "default", UID: "restore-uid",
			Annotations: map[string]string{restorePullRequestAnnotation: "true"},
		},
		Spec: promoterv1alpha1.RestoreActiveCommitSpec{
			PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: "app"},
			Branch:               "master",
			Sha:                  "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		},
	}
	policy := &promoterv1alpha1.ChangeTransferPolicy{ObjectMeta: metav1.ObjectMeta{
		Name: changeTransferPolicyNameForRevert(restore), Namespace: restore.Namespace,
	}}
	policy.Spec.ActivePath = "deploy/production"
	prKey := restorePullRequestKey(restore)
	pr := &promoterv1alpha1.PullRequest{
		ObjectMeta: metav1.ObjectMeta{Name: prKey.Name, Namespace: prKey.Namespace},
		Status: promoterv1alpha1.PullRequestStatus{
			State: promoterv1alpha1.PullRequestOpen,
			Url:   "https://example.com/pull/42",
		},
	}
	if err := controllerutil.SetControllerReference(restore, pr, scheme); err != nil {
		t.Fatal(err)
	}

	r := &RestoreActiveCommitReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(restore, pr).Build(),
		Scheme: scheme,
	}
	result, err := r.reconcileRestorePullRequest(t.Context(), restore, policy, nil)
	if err != nil || result != nil {
		t.Fatalf("restore should remain pending while the pull request is open: result=%v err=%v", result, err)
	}
	if condition := meta.FindStatusCondition(restore.Status.Conditions, "RestorePullRequest"); condition == nil || condition.Message != pr.Status.Url {
		t.Fatalf("expected the restore condition to contain %s, got %+v", pr.Status.Url, condition)
	}

	transfer := &ChangeTransferPolicyReconciler{Client: r.Client}
	gate, err := transfer.evaluateRevertGate(t.Context(), policy, nil)
	if err != nil || gate.pendingRevert != restore.Name {
		t.Fatalf("promotion must remain held while the restore is pending: gate=%+v err=%v", gate, err)
	}

	restore.Status.RestoredFrom = restore.Spec.Sha
	restore.Status.BlockedDrySha = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	transfer.Client = fake.NewClientBuilder().WithScheme(scheme).WithObjects(restore).Build()
	gate, err = transfer.evaluateRevertGate(t.Context(), policy, nil)
	if err != nil || !gate.isRestoreTip || gate.unblocked || gate.blockedDrySha != restore.Status.BlockedDrySha {
		t.Fatalf("promotion must remain held after the pull request merges: gate=%+v err=%v", gate, err)
	}
}
