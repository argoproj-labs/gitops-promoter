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

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// EDIT THIS FILE!  THIS IS SCAFFOLDING FOR YOU TO OWN!
// NOTE: json tags are required.  Any new fields you add must have json tags for the fields to be serialized.

// RestoreActiveCommitSpec defines the desired state of RestoreActiveCommit. promotionStrategyRef,
// branch, and sha are immutable: the restore runs once, and status.blockedDrySha is read from the
// active tip it moved off of, so pointing an existing RestoreActiveCommit at a different sha,
// strategy, or branch would lose track of what dry SHA it moved off. To restore something else, create a new
// RestoreActiveCommit. blockEnvironment may change.
// +kubebuilder:validation:XValidation:rule="self.promotionStrategyRef == oldSelf.promotionStrategyRef && self.branch == oldSelf.branch && self.sha == oldSelf.sha",message="promotionStrategyRef, branch, and sha are immutable; create a new RestoreActiveCommit to restore a different commit, strategy, or branch"
// +kubebuilder:validation:XValidation:rule="has(self.adoptedSha) == has(oldSelf.adoptedSha) && (!has(self.adoptedSha) || self.adoptedSha == oldSelf.adoptedSha)",message="adoptedSha is immutable"
type RestoreActiveCommitSpec struct {
	// PromotionStrategyRef selects the PromotionStrategy that owns the environment to restore.
	// +kubebuilder:validation:Required
	PromotionStrategyRef ObjectReference `json:"promotionStrategyRef"`

	// Branch is the environment branch on that PromotionStrategy to restore. The controller resolves
	// it to the ChangeTransferPolicy the strategy created for this branch, which supplies the
	// repository, the active and proposed branches, and activePath.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=100
	// +kubebuilder:validation:XValidation:rule="!self.startsWith('-')",message="branch must not start with '-'"
	// +kubebuilder:validation:XValidation:rule="!self.contains(':')",message="branch must not contain ':'"
	// +kubebuilder:validation:XValidation:rule="!self.contains('..')",message="branch must not contain '..'"
	Branch string `json:"branch"`

	// Sha is the hydrated commit to restore onto the active branch. It must already be in the active
	// branch's history (the tip or one of its ancestors); any other commit is refused. A commit that
	// carries Promoter-restored-from is itself a restore and is refused. Once the active tip already
	// restores this sha and its note carries Promoter-restore-unblocked-at, another RestoreActiveCommit
	// for the same sha deletes itself without writing a commit or changing that note, so it does not
	// stay and block promotion. Otherwise the controller writes a new commit (the commit's tree, or only
	// activePath when the policy sets
	// one) parented on the current active tip and records a promotion-history note with
	// Promoter-restored-from. When the active branch already has that content, nothing is written.
	// The proposed branch is left as the hydrator wrote it. The ChangeTransferPolicy does not open
	// a promotion pull request that would put the active branch's dry SHA back. A pull request
	// for a different proposed dry SHA may open, but nothing is auto-merged while this
	// RestoreActiveCommit exists. Releasing it lifts that block but does not propose the
	// blocked dry SHA again; see status.blockedDrySha.
	// The restore runs once. Later promotions are left alone.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=40
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^([a-f0-9]{40}|[a-f0-9]{64})$`
	Sha string `json:"sha"`

	// AdoptedSha is set by the ChangeTransferPolicy controller when it creates this object for a
	// rollback that is already on the active branch (a restore written by hand, a git revert, a pull
	// request merged outside Promoter). It is that rollback's commit. The controller then records the
	// restore without writing to the active branch, and deletes this object if that commit is no
	// longer the restore in force, instead of restoring sha over a newer commit. Leave it empty on
	// objects you create.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^([a-f0-9]{40}|[a-f0-9]{64})$`
	AdoptedSha string `json:"adoptedSha,omitempty"`

	// BlockEnvironment blocks promotion for this environment while true. It defaults to true.
	// Set it to false to stamp Promoter-restore-unblocked-at on the restore commit's promotion-history
	// note and delete this object. Deleting it while the field is still true does not stamp that
	// trailer, so deleting the PromotionStrategy cannot release the block. While the active tip is
	// still a blocked restore, the ChangeTransferPolicy recreates this object (with the default true)
	// so the field can be set false again.
	// +kubebuilder:default=true
	// +optional
	BlockEnvironment *bool `json:"blockEnvironment,omitempty"`
}

// BlocksEnvironment reports whether this restore should keep blocking promotion. A nil
// BlockEnvironment is true, matching the CRD default, so an object that omits the field stays blocked.
func (s *RestoreActiveCommitSpec) BlocksEnvironment() bool {
	return s.BlockEnvironment == nil || *s.BlockEnvironment
}

// RestoreActiveCommitStatus defines the observed state of RestoreActiveCommit.
type RestoreActiveCommitStatus struct {
	// ObservedGeneration is the .metadata.generation that this status was reconciled from.
	// Because status is written via Server-Side Apply with ForceOwnership (which has no
	// optimistic-concurrency check), this field is the canonical way to detect stale
	// status writes: compare status.observedGeneration with metadata.generation.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// ActiveSha is the commit on the active branch after a successful restore.
	// +optional
	// +kubebuilder:validation:MinLength=40
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^([a-f0-9]{40}|[a-f0-9]{64})$`
	ActiveSha string `json:"activeSha,omitempty"`

	// BlockedDrySha is the dry SHA read from hydrator.metadata on the active tip that this restore
	// moved off of. While the restore commit is the active tip, the ChangeTransferPolicy does not open
	// a promotion pull request whose proposed dry SHA equals this value, whether or not the restore has
	// been released, so the blocked dry SHA is not put back under any merge strategy. A different
	// proposed dry SHA may open a pull request, but nothing is auto-merged until spec.blockEnvironment
	// is set to false. That stamps Promoter-restore-unblocked-at and deletes this object. Deleting it
	// while the field is still true does not stamp the trailer, so the block stays. Empty when that
	// active tip had no hydrator.metadata, or when the active branch already had spec.sha's content
	// so nothing was moved off it.
	// +optional
	// +kubebuilder:validation:MinLength=40
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^([a-f0-9]{40}|[a-f0-9]{64})$`
	BlockedDrySha string `json:"blockedDrySha,omitempty"`

	// RestoredFrom is the spec.sha this status applied. It is written in the same status update as
	// activeSha and blockedDrySha, so it alone marks the restore as done. While it matches spec.sha
	// the controller does not restore again, so a later promotion is not overwritten on resync.
	// +optional
	// +kubebuilder:validation:MinLength=40
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^([a-f0-9]{40}|[a-f0-9]{64})$`
	RestoredFrom string `json:"restoredFrom,omitempty"`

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

// GetConditions returns the conditions of the RestoreActiveCommit.
func (r *RestoreActiveCommit) GetConditions() *[]metav1.Condition {
	return &r.Status.Conditions
}

// SetObservedGeneration records the object generation that produced the current status.
func (r *RestoreActiveCommit) SetObservedGeneration(generation int64) {
	r.Status.ObservedGeneration = generation
}

// SetStatusInstanceID records the instance-id label mirrored into status on each reconcile attempt.
func (r *RestoreActiveCommit) SetStatusInstanceID(v *string) {
	r.Status.InstanceID = v
}

// +kubebuilder:ac:generate=true
//+kubebuilder:object:root=true
//+kubebuilder:subresource:status

// RestoreActiveCommit restores one environment's active branch to a previously hydrated commit and records
// the dry SHA that was on the active branch then, so that dry SHA is not promoted again.
// Creating the resource is the authorization boundary: whoever can create a RestoreActiveCommit in the
// strategy's namespace can restore that environment, and the controller's git credentials perform the push.
// The controller sets the environment's ChangeTransferPolicy as owner, so deleting the policy removes its restores.
// +kubebuilder:printcolumn:name="Strategy",type=string,JSONPath=`.spec.promotionStrategyRef.name`
// +kubebuilder:printcolumn:name="Branch",type=string,JSONPath=`.spec.branch`
// +kubebuilder:printcolumn:name="Sha",type=string,JSONPath=`.spec.sha`,priority=1
// +kubebuilder:printcolumn:name="Active Sha",type=string,JSONPath=`.status.activeSha`,priority=1
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
type RestoreActiveCommit struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   RestoreActiveCommitSpec   `json:"spec,omitempty"`
	Status RestoreActiveCommitStatus `json:"status,omitempty"`
}

//+kubebuilder:object:root=true

// RestoreActiveCommitList contains a list of RestoreActiveCommit
type RestoreActiveCommitList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []RestoreActiveCommit `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &RestoreActiveCommit{}, &RestoreActiveCommitList{})
		return nil
	})
}
