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

// PromotionStrategySpec defines the desired state of PromotionStrategy
type PromotionStrategySpec struct {
	// INSERT ADDITIONAL SPEC FIELDS - desired state of cluster
	// Important: Run "make" to regenerate code after modifying this file

	// RepositoryReference indicates what repository to promote commits in.
	// +kubebuilder:validation:Required
	RepositoryReference ObjectReference `json:"gitRepositoryRef"`

	// ActiveCommitStatuses are commit statuses describing an actively running dry commit. If an active commit status
	// is failing for an environment, subsequent environments will not deploy the failing commit.
	//
	// The commit statuses specified in this field apply to all environments in the promotion sequence. You can also
	// specify commit statuses for individual environments in the `environments` field.
	// +kubebuilder:validation:Optional
	// +listType:=map
	// +listMapKey=key
	ActiveCommitStatuses []CommitStatusSelector `json:"activeCommitStatuses,omitempty"`

	// ProposedCommitStatuses are commit statuses describing a proposed dry commit, i.e. one that is not yet running
	// in a live environment. If a proposed commit status is failing for a given environment, the dry commit will not
	// be promoted to that environment.
	//
	// The commit statuses specified in this field apply to all environments in the promotion sequence. You can also
	// specify commit statuses for individual environments in the `environments` field.
	//
	// The ordering gate key from orderCommitStatusRef is injected onto each ChangeTransferPolicy automatically and
	// does not need to be declared here.
	// +kubebuilder:validation:Optional
	// +listType:=map
	// +listMapKey=key
	ProposedCommitStatuses []CommitStatusSelector `json:"proposedCommitStatuses,omitempty"`

	// OrderCommitStatusRef is a reference to the commit status gate that enforces promotion ordering across
	// environments. The controller injects that gate's key onto every ChangeTransferPolicy's proposedCommitStatuses.
	// +kubebuilder:validation:Required
	OrderCommitStatusRef OrderCommitStatusRef `json:"orderCommitStatusRef"`

	// Environments is the sequence of environments that a dry commit will be promoted through.
	// +kubebuilder:validation:MinItems:=1
	// +kubebuilder:validation:MaxItems:=500
	// +listType:=map
	// +listMapKey=branch
	Environments []Environment `json:"environments"`

	// ActivePath is the default repository subpath for this strategy's active state.
	// When set, proposed branches are created as <environment-branch>-next/<activePath>.
	// Individual environments can override this value via their own activePath field.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MinLength=1
	ActivePath string `json:"activePath,omitempty"`

	// PullRequest configures SCM pull request behavior for all environments in this strategy.
	// +kubebuilder:validation:Optional
	PullRequest *PullRequestPolicySpec `json:"pullRequest,omitempty"`
}

// Environment defines a single environment in the promotion sequence.
// +kubebuilder:validation:XValidation:rule="!has(self.dependsOn) || self.dependsOn.all(d, d != self.branch)",message="branch cannot depend on itself"
type Environment struct {
	// Branch is the name of the active branch for the environment.
	// Must not start with '-', contain ':', or contain '..'.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=100
	// +kubebuilder:validation:XValidation:rule="!self.startsWith('-')",message="branch must not start with '-'"
	// +kubebuilder:validation:XValidation:rule="!self.contains(':')",message="branch must not contain ':'"
	// +kubebuilder:validation:XValidation:rule="!self.contains('..')",message="branch must not contain '..'"
	Branch string `json:"branch"`
	// AutoMerge determines whether the dry commit should be automatically merged into the next branch in the sequence.
	// If false, the dry commit will be proposed but not merged.
	// +kubebuilder:validation:Optional
	// +kubebuilder:default:=true
	AutoMerge *bool `json:"autoMerge,omitempty"`
	// ActiveCommitStatuses are commit statuses describing an actively running dry commit. If an active commit status
	// is failing for an environment, subsequent environments will not deploy the failing commit.
	//
	// The commit statuses specified in this field apply to this environment only. You can also specify commit statuses
	// for all environments in the `spec.activeCommitStatuses` field.
	// +kubebuilder:validation:Optional
	// +listType:=map
	// +listMapKey=key
	ActiveCommitStatuses []CommitStatusSelector `json:"activeCommitStatuses,omitempty"`
	// ProposedCommitStatuses are commit statuses describing a proposed dry commit, i.e. one that is not yet running
	// in a live environment. If a proposed commit status is failing for a given environment, the dry commit will not
	// be promoted to that environment.
	//
	// The commit statuses specified in this field apply to this environment only. You can also specify commit statuses
	// for all environments in the `spec.proposedCommitStatuses` field.
	// +kubebuilder:validation:Optional
	// +listType:=map
	// +listMapKey=key
	ProposedCommitStatuses []CommitStatusSelector `json:"proposedCommitStatuses,omitempty"`

	// ActivePath optionally overrides the strategy-level activePath for this environment.
	// When set, this environment's CTP uses this path instead of spec.activePath.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MinLength=1
	ActivePath string `json:"activePath,omitempty"`

	// DependsOn is the list of upstream environment branches this environment waits on before it becomes eligible
	// for promotion (evaluated by DependentsSuccessfulCommitStatus). An empty or omitted list makes this environment
	// a root when any environment declares dependsOn; when no environment declares dependsOn, that controller infers
	// a linear chain from spec.environments order.
	// Each item must not start with '-', contain ':', or contain '..'.
	// +optional
	// +listType:=set
	// +kubebuilder:validation:MaxItems=100
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=100
	// +kubebuilder:validation:items:XValidation:rule="!self.startsWith('-')",message="branch must not start with '-'"
	// +kubebuilder:validation:items:XValidation:rule="!self.contains(':')",message="branch must not contain ':'"
	// +kubebuilder:validation:items:XValidation:rule="!self.contains('..')",message="branch must not contain '..'"
	DependsOn []string `json:"dependsOn,omitempty"`
}

// CommitStatusSelector is used to select commit statuses by their key.
type CommitStatusSelector struct {
	// +required
	// +kubebuilder:validation:MinLength:=1
	// +kubebuilder:validation:MaxLength:=63
	// +kubebuilder:validation:Pattern:=`^([A-Za-z0-9][-A-Za-z0-9_.]*)?[A-Za-z0-9]$`
	Key string `json:"key"`
}

// ScmLabelsSpec configures dynamic SCM pull request labels via an expression.
type ScmLabelsSpec struct {
	// Expression is evaluated using the expr library (github.com/expr-lang/expr) against
	// ChangeTransferPolicy status and spec. It must return a list of SCM label name strings.
	//
	// Available variables:
	//   - Status: ChangeTransferPolicy status (Proposed/Active commit statuses, branch SHAs, etc.)
	//   - Spec: ChangeTransferPolicy spec (ActiveBranch, ProposedBranch, etc.)
	//   - PromotionStrategy: owning PromotionStrategy spec and status when available
	//
	// Each returned label name must satisfy the same validation as PullRequest.spec.labels
	// (non-empty, max 50 characters, no newlines, max 10 labels, unique).
	//
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=8192
	Expression string `json:"expression"`
}

// PullRequestPolicySpec configures SCM pull request behavior for a promotion policy.
type PullRequestPolicySpec struct {
	// Labels configures dynamic SCM labels applied to promotion pull requests.
	// +kubebuilder:validation:Optional
	Labels *ScmLabelsSpec `json:"labels,omitempty"`

	// Merge configures how the promoter merges promotion pull requests.
	// +kubebuilder:validation:Optional
	Merge *PullRequestMergeSpec `json:"merge,omitempty"`
}

// PullRequestMergeMethod is the method used to merge a pull request in the SCM.
// +kubebuilder:validation:Enum=merge;squash
type PullRequestMergeMethod string

const (
	// PullRequestMergeMethodMerge merges the pull request without squashing it. This is the default.
	PullRequestMergeMethodMerge PullRequestMergeMethod = "merge"
	// PullRequestMergeMethodSquash squashes the pull request's commits into a single commit on the target branch.
	PullRequestMergeMethodSquash PullRequestMergeMethod = "squash"
)

// PullRequestMergeSpec configures how promotion pull requests are merged.
type PullRequestMergeSpec struct {
	// Method is the merge method used when the promoter merges a promotion pull request.
	// "merge" (the default) merges without squashing. It creates a merge commit, except on SCMs whose repository
	// settings decide between a merge commit and a fast-forward (GitLab). "squash" squashes the pull request into a
	// single commit; the SCM repository must allow squash merges.
	// +kubebuilder:validation:Optional
	// +kubebuilder:default:=merge
	Method PullRequestMergeMethod `json:"method,omitempty"`
}

// IsSquash reports whether the pull request should be squash merged. A nil spec is not a squash.
func (m *PullRequestMergeSpec) IsSquash() bool {
	return m != nil && m.Method == PullRequestMergeMethodSquash
}

// IsMerge reports whether the "merge" method was explicitly requested, as opposed to left unset. Providers whose
// merge API otherwise falls back to the repository's default strategy use this to ask for a merge commit.
func (m *PullRequestMergeSpec) IsMerge() bool {
	return m != nil && m.Method == PullRequestMergeMethodMerge
}

// PromotionStrategyStatus defines the observed state of PromotionStrategy
type PromotionStrategyStatus struct {
	// ObservedGeneration is the .metadata.generation that this status was reconciled from.
	// Because status is written via Server-Side Apply with ForceOwnership (which has no
	// optimistic-concurrency check), this field is the canonical way to detect stale
	// status writes: compare status.observedGeneration with metadata.generation.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Environments holds the status of each environment in the promotion sequence.
	// +optional
	// +kubebuilder:validation:MaxItems=500
	// +listType:=map
	// +listMapKey=branch
	Environments []EnvironmentStatus `json:"environments,omitempty"`

	// Conditions Represents the observations of the current state.
	// +patchMergeKey=type
	// +patchStrategy=merge
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`

	// InstanceID mirrors metadata.labels[promoter.argoproj.io/instance-id] stamped on each
	// reconcile attempt by this install's controller, including when Ready=False; omitted
	// when the resource has no instance-id label (default install).
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9]([a-zA-Z0-9._-]*[a-zA-Z0-9])?$`
	InstanceID *string `json:"instanceID,omitempty"`
}

// GetConditions returns the conditions of the PromotionStrategy.
func (ps *PromotionStrategy) GetConditions() *[]metav1.Condition {
	return &ps.Status.Conditions
}

// SetObservedGeneration records the object generation that produced the current status.
func (ps *PromotionStrategy) SetObservedGeneration(generation int64) {
	ps.Status.ObservedGeneration = generation
}

// SetStatusInstanceID records the instance-id label mirrored into status on each reconcile attempt.
func (ps *PromotionStrategy) SetStatusInstanceID(v *string) {
	ps.Status.InstanceID = v
}

// EnvironmentStatus defines the observed state of an environment in a PromotionStrategy.
type EnvironmentStatus struct {
	// Branch is the name of the active branch for the environment.
	// +kubebuilder:validation:MinLength=1
	Branch string `json:"branch"`
	// Proposed is the state of the proposed branch for the environment.
	Proposed CommitBranchState `json:"proposed"`
	// Active is the state of the active branch for the environment.
	Active CommitBranchState `json:"active"`

	// PullRequest is the state of the pull request that was created for this environment.
	PullRequest *PullRequestCommonStatus `json:"pullRequest,omitempty"`

	// LastHealthyDryShas is a list of dry commits that were observed to be healthy in the environment.
	// +kubebuilder:validation:Optional
	LastHealthyDryShas []HealthyDryShas `json:"lastHealthyDryShas"`
}

// HealthyDryShas is a list of dry commits that were observed to be healthy in the environment.
type HealthyDryShas struct {
	// Sha is the commit SHA of the dry commit that was observed to be healthy.
	// Supports both SHA-1 (40 chars) and SHA-256 (64 chars) Git hash formats.
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^([a-f0-9]{40}|[a-f0-9]{64})$`
	Sha string `json:"sha"`
	// Time is the time when the proposed commit for the given dry SHA was merged into the active branch.
	Time metav1.Time `json:"time"`
}

// +kubebuilder:ac:generate=true
// +kubebuilder:externalDocs:url="https://gitops-promoter.readthedocs.io/en/stable/crd-specs/#promotionstrategy",description="CRD reference (examples and behavior)"
//+kubebuilder:object:root=true
//+kubebuilder:subresource:status

// PromotionStrategy is the Schema for the promotionstrategies API
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
type PromotionStrategy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   PromotionStrategySpec   `json:"spec"`
	Status PromotionStrategyStatus `json:"status,omitempty"`
}

//+kubebuilder:object:root=true

// PromotionStrategyList contains a list of PromotionStrategy
type PromotionStrategyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []PromotionStrategy `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &PromotionStrategy{}, &PromotionStrategyList{})
		return nil
	})
}
