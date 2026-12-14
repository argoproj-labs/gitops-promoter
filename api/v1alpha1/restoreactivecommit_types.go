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

// RestoreActiveCommitSpec defines the desired state of RestoreActiveCommit. The whole spec is
// immutable: a RestoreActiveCommit performs one restore and then deletes itself. To restore
// something else, create a new RestoreActiveCommit.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec is immutable; create a new RestoreActiveCommit to restore a different commit, strategy, or branch"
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
	// carries Promoter-restored-from is itself a restore and is refused. The controller writes a new
	// commit (the commit's tree, or only activePath when the policy sets one) parented on the current
	// active tip, with a promotion-history note that carries Promoter-restored-from. When the active
	// branch already has that content, nothing is written. The proposed branch is left as the hydrator
	// wrote it.
	//
	// The restore holds the environment until it is released by pushing Promoter-restore-unblocked-at onto its note: nothing is
	// auto-merged, and the dry SHAs the restore moved off of get no pull request. The hold is read from
	// git, not from this object, which deletes itself once the restore is written.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=40
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^([a-f0-9]{40}|[a-f0-9]{64})$`
	Sha string `json:"sha"`
}

// RestoreActiveCommitStatus defines the observed state of RestoreActiveCommit.
type RestoreActiveCommitStatus struct {
	// ObservedGeneration is the .metadata.generation that this status was reconciled from.
	// Because status is written via Server-Side Apply with ForceOwnership (which has no
	// optimistic-concurrency check), this field is the canonical way to detect stale
	// status writes: compare status.observedGeneration with metadata.generation.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// ActiveSha is the active-branch commit this RestoreActiveCommit finished on: the restore commit it
	// wrote, the restore commit already in place, or the untouched active tip when the branch already
	// had spec.sha's content. Once it is set the restore is done, and the object deletes itself on the
	// next reconcile. The ChangeTransferPolicy keeps its finalizer on this object until its own status
	// has caught up with this commit.
	// +optional
	// +kubebuilder:validation:MinLength=40
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^([a-f0-9]{40}|[a-f0-9]{64})$`
	ActiveSha string `json:"activeSha,omitempty"`

	// BlockedDrySha is the dry SHA read from hydrator.metadata on the commit this restore moved off of.
	// Empty when that commit had no hydrator.metadata, or when nothing was written. The
	// ChangeTransferPolicy reads the blocked dry SHAs from git, not from this field.
	// +optional
	// +kubebuilder:validation:MinLength=40
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^([a-f0-9]{40}|[a-f0-9]{64})$`
	BlockedDrySha string `json:"blockedDrySha,omitempty"`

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

// RestoreActiveCommit restores one environment's active branch to a previously hydrated commit, then
// deletes itself. It is a one-shot git operation: the hold it puts on the environment lives in git (the
// restore commit's promotion-history note) and is lifted by pushing Promoter-restore-unblocked-at onto that note.
// Creating the resource is the authorization boundary: whoever can create a RestoreActiveCommit in the
// strategy's namespace can restore that environment, and the controller's git credentials perform the push.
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
