package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// ReleaseRestoredCommitSpec defines the desired state of ReleaseRestoredCommit. The whole spec is
// immutable: a ReleaseRestoredCommit performs one release and then deletes itself.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec is immutable; create a new ReleaseRestoredCommit to release a different environment"
type ReleaseRestoredCommitSpec struct {
	// PromotionStrategyRef selects the PromotionStrategy that owns the environment to release.
	// +kubebuilder:validation:Required
	PromotionStrategyRef ObjectReference `json:"promotionStrategyRef"`

	// Branch is the environment branch on that PromotionStrategy to release. The controller resolves it
	// to the ChangeTransferPolicy the strategy created for this branch and releases the rollback in
	// force on that policy's activePath: the latest commit on the active branch that changed
	// activePath (the tip when activePath is empty), when that commit is a rollback. Commits other
	// applications push on top of a shared active branch do not change which commit is released.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=100
	// +kubebuilder:validation:XValidation:rule="!self.startsWith('-')",message="branch must not start with '-'"
	// +kubebuilder:validation:XValidation:rule="!self.contains(':')",message="branch must not contain ':'"
	// +kubebuilder:validation:XValidation:rule="!self.contains('..')",message="branch must not contain '..'"
	Branch string `json:"branch"`
}

// ReleaseRestoredCommitStatus defines the observed state of ReleaseRestoredCommit.
type ReleaseRestoredCommitStatus struct {
	// ObservedGeneration is the .metadata.generation that this status was reconciled from.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// RestoreSha is the rollback commit this object releases: the one in force when the controller first
	// found a held rollback. It is recorded before the release is written, so a retry never releases a
	// rollback made later. Empty until then.
	// +optional
	// +kubebuilder:validation:MinLength=40
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^([a-f0-9]{40}|[a-f0-9]{64})$`
	RestoreSha string `json:"restoreSha,omitempty"`

	// State is how far this request has got. It is releasing once the rollback to release is recorded in
	// RestoreSha, and otherwise how the request ended: released, superseded, or nothing-to-release. Once
	// it has ended, the object only deletes itself on the next reconcile, so a retry never releases a
	// rollback made later. Empty until the controller has read the branch.
	// +optional
	// +kubebuilder:validation:Enum=releasing;released;superseded;nothing-to-release
	State ReleaseState `json:"state,omitempty"`

	// Conditions represent the latest available observations of an object's state.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// InstanceID mirrors metadata.labels[promoter.argoproj.io/instance-id] stamped on each
	// reconcile attempt by this install's controller, including when Ready=False; omitted
	// when the resource has no instance-id label (default install).
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9]([a-zA-Z0-9._-]*[a-zA-Z0-9])?$`
	InstanceID *string `json:"instanceID,omitempty"`
}

// ReleaseState is how far a ReleaseRestoredCommit has got, from finding the rollback to its outcome.
type ReleaseState string

const (
	// ReleaseStateReleasing indicates that the rollback to release is recorded and not released yet.
	ReleaseStateReleasing ReleaseState = "releasing"
	// ReleaseStateReleased indicates that the recorded rollback is released.
	ReleaseStateReleased ReleaseState = "released"
	// ReleaseStateSuperseded indicates that another rollback replaced the recorded one before this request
	// ended. The newer rollback was not released. The recorded one may have been, if storing that failed.
	ReleaseStateSuperseded ReleaseState = "superseded"
	// ReleaseStateNothingToRelease indicates that no rollback was in force, or that it was already
	// released before this request recorded it.
	ReleaseStateNothingToRelease ReleaseState = "nothing-to-release"
)

// GetConditions returns the conditions of the ReleaseRestoredCommit.
func (r *ReleaseRestoredCommit) GetConditions() *[]metav1.Condition {
	return &r.Status.Conditions
}

// SetObservedGeneration records the object generation that produced the current status.
func (r *ReleaseRestoredCommit) SetObservedGeneration(generation int64) {
	r.Status.ObservedGeneration = generation
}

// SetStatusInstanceID records the instance-id label mirrored into status on each reconcile attempt.
func (r *ReleaseRestoredCommit) SetStatusInstanceID(v *string) {
	r.Status.InstanceID = v
}

// +kubebuilder:ac:generate=true
//+kubebuilder:object:root=true
//+kubebuilder:subresource:status

// ReleaseRestoredCommit releases the rollback in force on one environment, then deletes itself. It
// stamps Promoter-restore-unblocked-at on the rollback commit's promotion-history note, which lets
// auto-merge resume. The dry SHAs the rollback moved off of stay blocked while it is in force. Pushing
// that note by hand has the same effect. Whoever can create a ReleaseRestoredCommit in the strategy's
// namespace can release that environment, and the controller's git credentials perform the push.
// +kubebuilder:printcolumn:name="Strategy",type=string,JSONPath=`.spec.promotionStrategyRef.name`
// +kubebuilder:printcolumn:name="Branch",type=string,JSONPath=`.spec.branch`
// +kubebuilder:printcolumn:name="State",type=string,JSONPath=`.status.state`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
type ReleaseRestoredCommit struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ReleaseRestoredCommitSpec   `json:"spec,omitempty"`
	Status ReleaseRestoredCommitStatus `json:"status,omitempty"`
}

//+kubebuilder:object:root=true

// ReleaseRestoredCommitList contains a list of ReleaseRestoredCommit
type ReleaseRestoredCommitList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ReleaseRestoredCommit `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &ReleaseRestoredCommit{}, &ReleaseRestoredCommitList{})
		return nil
	})
}
