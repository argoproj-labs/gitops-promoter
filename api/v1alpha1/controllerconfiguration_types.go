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

// ControllerConfigurationSpec defines the desired state of ControllerConfiguration.
//
// This spec contains the global configuration for all controllers in the promoter system.
// Each controller has its own configuration section that specifies WorkQueue settings,
// rate limiters, and other controller-specific parameters. All fields should be required,
// with defaults set in manifests rather than in code.
type ControllerConfigurationSpec struct {
	// InstanceID scopes which Promoter CRs this install reconciles. When set, only resources
	// labeled promoter.argoproj.io/instance-id with this exact value enter the informer cache.
	// When unset (nil), only resources without that label are reconciled. There is no mode that
	// reconciles labeled and unlabeled resources together. Changing this value rebuilds the
	// informer cache partition: a single-replica install shuts down and restarts automatically;
	// HA installs (multiple replicas with leader election) require a rolling restart of all pods.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9]([a-zA-Z0-9._-]*[a-zA-Z0-9])?$`
	InstanceID *string `json:"instanceID,omitempty"`

	// PromotionStrategy contains the configuration for the PromotionStrategy controller,
	// including WorkQueue settings that control reconciliation behavior.
	// +required
	PromotionStrategy PromotionStrategyConfiguration `json:"promotionStrategy"`

	// ChangeTransferPolicyHistory contains the configuration for the ChangeTransferPolicyHistory controller,
	// including WorkQueue settings that control reconciliation behavior.
	// +required
	ChangeTransferPolicyHistory ChangeTransferPolicyHistoryConfiguration `json:"changeTransferPolicyHistory"`

	// ChangeTransferPolicy contains the configuration for the ChangeTransferPolicy controller,
	// including WorkQueue settings that control reconciliation behavior.
	// +required
	ChangeTransferPolicy ChangeTransferPolicyConfiguration `json:"changeTransferPolicy"`

	// PullRequest contains the configuration for the PullRequest controller,
	// including WorkQueue settings and pull request template configuration.
	// +required
	PullRequest PullRequestConfiguration `json:"pullRequest"`

	// CommitStatus contains the configuration for the CommitStatus controller,
	// including WorkQueue settings that control reconciliation behavior.
	// +required
	CommitStatus CommitStatusConfiguration `json:"commitStatus"`

	// ArgoCDCommitStatus contains the configuration for the ArgoCDCommitStatus controller,
	// including WorkQueue settings that control reconciliation behavior.
	// +required
	ArgoCDCommitStatus ArgoCDCommitStatusConfiguration `json:"argocdCommitStatus"`

	// TimedCommitStatus contains the configuration for the TimedCommitStatus controller,
	// including WorkQueue settings that control reconciliation behavior.
	// +required
	TimedCommitStatus TimedCommitStatusConfiguration `json:"timedCommitStatus"`

	// GitCommitStatus contains the configuration for the GitCommitStatus controller,
	// including WorkQueue settings that control reconciliation behavior.
	// +required
	GitCommitStatus GitCommitStatusConfiguration `json:"gitCommitStatus"`

	// WebRequestCommitStatus contains the configuration for the WebRequestCommitStatus controller,
	// including WorkQueue settings that control reconciliation behavior.
	// +required
	WebRequestCommitStatus WebRequestCommitStatusConfiguration `json:"webRequestCommitStatus"`

	// DependentsSuccessfulCommitStatus contains the configuration for the DependentsSuccessfulCommitStatus controller,
	// including WorkQueue settings that control reconciliation behavior.
	// +required
	DependentsSuccessfulCommitStatus DependentsSuccessfulCommitStatusConfiguration `json:"dependentsSuccessfulCommitStatus"`

	// ScheduledCommitStatus contains the configuration for the ScheduledCommitStatus controller,
	// including WorkQueue settings that control reconciliation behavior.
	// +required
	ScheduledCommitStatus ScheduledCommitStatusConfiguration `json:"scheduledCommitStatus"`

	// KubernetesResourceCommitStatus contains the configuration for the KubernetesResourceCommitStatus controller,
	// including WorkQueue settings and the list of resource kinds the gate may instantiate.
	// +required
	KubernetesResourceCommitStatus KubernetesResourceCommitStatusConfiguration `json:"kubernetesResourceCommitStatus"`

	// RestoreActiveCommit contains the configuration for the RestoreActiveCommit controller,
	// including WorkQueue settings that control reconciliation behavior.
	// +required
	RestoreActiveCommit RestoreActiveCommitConfiguration `json:"restoreActiveCommit"`

	// ClusterScmProvider contains the configuration for ClusterScmProvider support.
	// +optional
	// +kubebuilder:default={}
	ClusterScmProvider ClusterScmProviderConfiguration `json:"clusterScmProvider,omitzero"`

	// Scope limits watches of namespaced resources: Cluster (all namespaces) or Namespace (controller namespace only).
	// Requires a controller restart.
	// +optional
	// +kubebuilder:default=Cluster
	Scope ControllerScope `json:"scope,omitempty"`

	// Metrics contains the configuration for the controller's Prometheus metrics.
	// +optional
	// +kubebuilder:default={}
	Metrics MetricsConfiguration `json:"metrics,omitzero"`
}

// MetricsConfiguration defines the configuration for the controller's Prometheus metrics.
type MetricsConfiguration struct {
	// Labels controls which metrics carry selected Prometheus labels (not Kubernetes labels).
	// +optional
	// +kubebuilder:default={}
	Labels MetricsLabelsConfiguration `json:"labels,omitzero"`
}

// MetricsLabelsConfiguration selects which metrics carry each configurable Prometheus label.
type MetricsLabelsConfiguration struct {
	// GitRepository controls which of git_operations_total, git_operations_duration_seconds,
	// scm_calls_total, and scm_calls_duration_seconds set the git_repository and
	// git_repository_namespace labels. These labels multiply series by the number of GitRepositories,
	// and histograms multiply them again by their bucket count. The scm_calls_rate_limit_* gauges
	// never carry these labels.
	// Where a metric doesn't set the labels, the label names remain with empty values, aggregating
	// series across repositories.
	// All: all four metrics set the labels.
	// Counters: only the two _total counters set them, so percentiles from the _duration_seconds
	// histograms stay available at much lower cardinality.
	// None: none of the four metrics set them.
	// Changing this value resets the affected metrics.
	// +optional
	// +kubebuilder:default=All
	GitRepository MetricLabelMode `json:"gitRepository,omitempty"`
}

// MetricLabelMode selects which of the affected metrics set a Prometheus label's value. Metrics that
// don't set it keep the label name with an empty value.
// +kubebuilder:validation:Enum=All;Counters;None
type MetricLabelMode string

const (
	// MetricLabelModeAll sets the label's value on every affected metric.
	MetricLabelModeAll MetricLabelMode = "All"
	// MetricLabelModeCounters sets the label's value only on the affected counters and leaves it empty on the others.
	MetricLabelModeCounters MetricLabelMode = "Counters"
	// MetricLabelModeNone leaves the label's value empty on every affected metric.
	MetricLabelModeNone MetricLabelMode = "None"
)

// ControllerScope is the scope of namespaced resources the controller watches.
// +kubebuilder:validation:Enum=Cluster;Namespace
type ControllerScope string

const (
	// ControllerScopeCluster watches namespaced resources in all namespaces.
	ControllerScopeCluster ControllerScope = "Cluster"
	// ControllerScopeNamespace watches namespaced resources only in the controller install namespace.
	ControllerScopeNamespace ControllerScope = "Namespace"
)

// FeatureMode enables or disables a controller feature.
// +kubebuilder:validation:Enum=Enabled;Disabled
type FeatureMode string

const (
	// FeatureModeEnabled enables the feature.
	FeatureModeEnabled FeatureMode = "Enabled"
	// FeatureModeDisabled disables the feature.
	FeatureModeDisabled FeatureMode = "Disabled"
)

// ClusterScmProviderConfiguration defines the configuration for ClusterScmProvider support.
type ClusterScmProviderConfiguration struct {
	// Mode enables or disables ClusterScmProvider support. When Disabled, ClusterScmProviders are not watched
	// and references to them fail. Requires a controller restart.
	// +optional
	// +kubebuilder:default=Enabled
	Mode FeatureMode `json:"mode,omitempty"`
}

// PromotionStrategyConfiguration defines the configuration for the PromotionStrategy controller.
//
// This configuration controls how the PromotionStrategy controller processes reconciliation
// requests, including requeue intervals, concurrency limits, and rate limiting behavior.
type PromotionStrategyConfiguration struct {
	// WorkQueue contains the work queue configuration for the PromotionStrategy controller.
	// This includes requeue duration, maximum concurrent reconciles, and rate limiter settings.
	// +required
	WorkQueue WorkQueue `json:"workQueue"`
}

// ChangeTransferPolicyHistoryConfiguration defines the configuration for the ChangeTransferPolicyHistory controller.
//
// This configuration controls how the ChangeTransferPolicyHistory controller processes reconciliation
// requests, including requeue intervals, concurrency limits, and rate limiting behavior.
type ChangeTransferPolicyHistoryConfiguration struct {
	// WorkQueue contains the work queue configuration for the ChangeTransferPolicyHistory controller.
	// This includes requeue duration, maximum concurrent reconciles, and rate limiter settings.
	// +required
	WorkQueue WorkQueue `json:"workQueue"`
}

// ChangeTransferPolicyConfiguration defines the configuration for the ChangeTransferPolicy controller.
//
// This configuration controls how the ChangeTransferPolicy controller processes reconciliation
// requests, including requeue intervals, concurrency limits, and rate limiting behavior.
type ChangeTransferPolicyConfiguration struct {
	// WorkQueue contains the work queue configuration for the ChangeTransferPolicy controller.
	// This includes requeue duration, maximum concurrent reconciles, and rate limiter settings.
	// +required
	WorkQueue WorkQueue `json:"workQueue"`
}

// PullRequestConfiguration defines the configuration for the PullRequest controller.
//
// This configuration controls how the PullRequest controller processes reconciliation requests
// and generates pull requests, including WorkQueue settings and template configuration.
type PullRequestConfiguration struct {
	// Template is the template configuration used to generate pull request titles, descriptions,
	// and merge commit messages. Uses Go template syntax with Sprig functions available.
	// +required
	Template PullRequestTemplate `json:"template"`

	// WorkQueue contains the work queue configuration for the PullRequest controller.
	// This includes requeue duration, maximum concurrent reconciles, and rate limiter settings.
	// +required
	WorkQueue WorkQueue `json:"workQueue"`
}

// CommitStatusConfiguration defines the configuration for the CommitStatus controller.
//
// This configuration controls how the CommitStatus controller processes reconciliation
// requests, including requeue intervals, concurrency limits, and rate limiting behavior.
type CommitStatusConfiguration struct {
	// WorkQueue contains the work queue configuration for the CommitStatus controller.
	// This includes requeue duration, maximum concurrent reconciles, and rate limiter settings.
	// +required
	WorkQueue WorkQueue `json:"workQueue"`
}

// ArgoCDCommitStatusConfiguration defines the configuration for the ArgoCDCommitStatus controller.
//
// This configuration controls how the ArgoCDCommitStatus controller processes reconciliation
// requests, including requeue intervals, concurrency limits, and rate limiting behavior.
type ArgoCDCommitStatusConfiguration struct {
	// WorkQueue contains the work queue configuration for the ArgoCDCommitStatus controller.
	// This includes requeue duration, maximum concurrent reconciles, and rate limiter settings.
	// +required
	WorkQueue WorkQueue `json:"workQueue"`

	// WatchLocalApplications controls whether the controller monitors Argo CD Applications
	// in the local cluster. When false, the controller will only watch Applications in remote clusters
	// configured via kubeconfig secrets. This is useful when the Argo CD Application CRD is not installed
	// in the local cluster or when all Applications are deployed to remote clusters.
	// +required
	// +kubebuilder:default=true
	WatchLocalApplications bool `json:"watchLocalApplications"`
}

// TimedCommitStatusConfiguration defines the configuration for the TimedCommitStatus controller.
//
// This configuration controls how the TimedCommitStatus controller processes reconciliation
// requests, including requeue intervals, concurrency limits, and rate limiting behavior.
type TimedCommitStatusConfiguration struct {
	// WorkQueue contains the work queue configuration for the TimedCommitStatus controller.
	// This includes requeue duration, maximum concurrent reconciles, and rate limiter settings.
	// +required
	WorkQueue WorkQueue `json:"workQueue"`
}

// DependentsSuccessfulCommitStatusConfiguration defines the configuration for the DependentsSuccessfulCommitStatus controller.
//
// This configuration controls how the DependentsSuccessfulCommitStatus controller processes reconciliation
// requests, including requeue intervals, concurrency limits, and rate limiting behavior.
type DependentsSuccessfulCommitStatusConfiguration struct {
	// WorkQueue contains the work queue configuration for the DependentsSuccessfulCommitStatus controller.
	// This includes requeue duration, maximum concurrent reconciles, and rate limiter settings.
	// +required
	WorkQueue WorkQueue `json:"workQueue"`
}

// GitCommitStatusConfiguration defines the configuration for the GitCommitStatus controller.
//
// This configuration controls how the GitCommitStatus controller processes reconciliation
// requests, including requeue intervals, concurrency limits, and rate limiting behavior.
type GitCommitStatusConfiguration struct {
	// WorkQueue contains the work queue configuration for the GitCommitStatus controller.
	// This includes requeue duration, maximum concurrent reconciles, and rate limiter settings.
	// +required
	WorkQueue WorkQueue `json:"workQueue"`
}

// WebRequestCommitStatusConfiguration defines the configuration for the WebRequestCommitStatus controller.
//
// This configuration controls how the WebRequestCommitStatus controller processes reconciliation
// requests, including requeue intervals, concurrency limits, and rate limiting behavior.
type WebRequestCommitStatusConfiguration struct {
	// WorkQueue contains the work queue configuration for the WebRequestCommitStatus controller.
	// This includes requeue duration, maximum concurrent reconciles, and rate limiter settings.
	// +required
	WorkQueue WorkQueue `json:"workQueue"`

	// NamespaceMetadata enables or disables reading the Namespace for NamespaceMetadata in templates and expressions.
	// When Disabled, Namespaces are not watched and NamespaceMetadata is empty.
	// Requires a controller restart.
	// +optional
	// +kubebuilder:default=Enabled
	NamespaceMetadata FeatureMode `json:"namespaceMetadata,omitempty"`
}

// ScheduledCommitStatusConfiguration defines the configuration for the ScheduledCommitStatus controller.
//
// This configuration controls how the ScheduledCommitStatus controller processes reconciliation
// requests, including requeue intervals, concurrency limits, and rate limiting behavior.
type ScheduledCommitStatusConfiguration struct {
	// WorkQueue contains the work queue configuration for the ScheduledCommitStatus controller.
	// This includes requeue duration, maximum concurrent reconciles, and rate limiter settings.
	// +required
	WorkQueue WorkQueue `json:"workQueue"`
}

// KubernetesResourceCommitStatusConfiguration defines the configuration for the KubernetesResourceCommitStatus controller.
//
// Gates may create any namespaced kind the controller's ServiceAccount is allowed to manage in the gate's
// namespace (get, list, watch, create, patch, delete); RBAC is the only allowlist. The controller starts a watch
// for a kind in a namespace when the first gate there needs it and stops it when none does.
type KubernetesResourceCommitStatusConfiguration struct {
	// WorkQueue contains the work queue configuration for the KubernetesResourceCommitStatus controller.
	// This includes requeue duration, maximum concurrent reconciles, and rate limiter settings.
	// +required
	WorkQueue WorkQueue `json:"workQueue"`

	// Watches tunes how the controller watches the resources gates create, per kind. A kind that is not listed
	// is watched per namespace, which needs list and watch only in the namespaces that have gates. List a kind
	// with scope Cluster to use one cluster-wide watch for it instead, which needs cluster-wide list and watch
	// and saves watch connections when the kind is used in many namespaces.
	// Changes apply to each gate on its next reconcile; no restart is needed.
	// +optional
	// +listType=map
	// +listMapKey=group
	// +listMapKey=kind
	// +kubebuilder:validation:MaxItems=50
	Watches []KubernetesResourceWatch `json:"watches,omitempty"`

	// NamespaceMetadata enables or disables reading the Namespace for the NamespaceMetadata expression variable
	// (the labels and annotations of the gate's namespace). When Disabled, NamespaceMetadata is empty.
	// +optional
	// +kubebuilder:default=Enabled
	NamespaceMetadata FeatureMode `json:"namespaceMetadata,omitempty"`
}

// KubernetesResourceWatchScope is how widely the controller watches a kind that gates create.
// +kubebuilder:validation:Enum=Namespace;Cluster
type KubernetesResourceWatchScope string

const (
	// KubernetesResourceWatchScopeNamespace runs one watch per namespace that has a gate creating the kind.
	KubernetesResourceWatchScopeNamespace KubernetesResourceWatchScope = "Namespace"
	// KubernetesResourceWatchScopeCluster runs one cluster-wide watch for the kind.
	KubernetesResourceWatchScopeCluster KubernetesResourceWatchScope = "Cluster"
)

// KubernetesResourceWatch sets the watch scope for one kind, in every version.
type KubernetesResourceWatch struct {
	// Group is the API group. Use the empty string for the core group (for example core/v1 ConfigMap).
	// +required
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^([a-z0-9]([-a-z0-9.]*[a-z0-9])?)?$`
	Group string `json:"group"`

	// Kind is the API kind, for example Job.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[A-Z][A-Za-z0-9]*$`
	Kind string `json:"kind"`

	// Scope is Namespace (one watch per namespace with gates, the default for unlisted kinds) or Cluster (one
	// cluster-wide watch).
	// +required
	Scope KubernetesResourceWatchScope `json:"scope"`
}

// RestoreActiveCommitConfiguration defines the configuration for the RestoreActiveCommit controller.
//
// This configuration controls how the RestoreActiveCommit controller processes reconciliation
// requests, including requeue intervals, concurrency limits, and rate limiting behavior.
type RestoreActiveCommitConfiguration struct {
	// WorkQueue contains the work queue configuration for the RestoreActiveCommit controller.
	// This includes requeue duration, maximum concurrent reconciles, and rate limiter settings.
	// +required
	WorkQueue WorkQueue `json:"workQueue"`
}

// WorkQueue defines the work queue configuration for a controller.
//
// This configuration directly correlates to parameters used with Kubernetes client-go work queues.
// It controls how frequently resources are reconciled, how many reconciliations can run concurrently,
// and how rate limiting is applied to prevent overwhelming external systems.
//
// See https://pkg.go.dev/k8s.io/client-go/util/workqueue for implementation details.
type WorkQueue struct {
	// RequeueDuration specifies how frequently resources should be requeued for automatic reconciliation.
	// This creates a periodic reconciliation loop that ensures the desired state is maintained even
	// without external triggers. Format follows Go's time.Duration syntax (e.g., "5m" for 5 minutes).
	// +required
	RequeueDuration metav1.Duration `json:"requeueDuration"`

	// MaxConcurrentReconciles defines the maximum number of concurrent reconcile operations
	// that can run for this controller. Higher values increase throughput but consume more
	// resources.
	// +required
	// +kubebuilder:validation:Minimum=1
	MaxConcurrentReconciles int `json:"maxConcurrentReconciles"`

	// RateLimiter defines the rate limiting strategy for the controller's work queue.
	// Rate limiting controls how quickly failed reconciliations are retried and helps
	// prevent overwhelming external APIs or systems.
	// +required
	RateLimiter RateLimiter `json:"rateLimiter"`
}

// ExponentialFailure defines an exponential backoff rate limiter configuration.
//
// This rate limiter increases the delay exponentially with each consecutive failure, starting at
// BaseDelay and capping at MaxDelay. This is useful for backing off when operations fail repeatedly,
// reducing load on external systems while they recover. The delay doubles with each failure until
// reaching the maximum.
//
// See https://pkg.go.dev/k8s.io/client-go/util/workqueue#NewTypedItemExponentialFailureRateLimiter
type ExponentialFailure struct {
	// BaseDelay is the initial delay after the first failure. Subsequent failures will exponentially
	// increase this delay (2x, 4x, 8x, etc.) until MaxDelay is reached.
	// Format follows Go's time.Duration syntax (e.g., "1s" for 1 second).
	// +required
	BaseDelay metav1.Duration `json:"baseDelay"`

	// MaxDelay is the maximum delay between retry attempts. Once the exponential backoff reaches
	// this value, all subsequent retries will use this delay.
	// Format follows Go's time.Duration syntax (e.g., "1m" for 1 minute).
	// +required
	MaxDelay metav1.Duration `json:"maxDelay"`
}

// RateLimiter defines the rate limiting configuration for controllers.
//
// This type supports both simple rate limiting strategies (FastSlow, ExponentialFailure, Bucket)
// and composite strategies using MaxOf, which returns the maximum delay from multiple rate limiters.
// This allows for sophisticated rate limiting behavior that combines multiple strategies.
//
// Exactly one of the rate limiter types or MaxOf must be specified.
//
// See https://pkg.go.dev/k8s.io/client-go/util/workqueue for rate limiter implementation details.
// +kubebuilder:validation:ExactlyOneOf=fastSlow;exponentialFailure;bucket;maxOf
type RateLimiter struct {
	// RateLimiterTypes can be one of: FastSlow, ExponentialFailure, or Bucket.
	// +optional
	RateLimiterTypes `json:",inline"`

	// MaxOf allows combining multiple rate limiters, where the maximum delay from all
	// limiters is used. This enables sophisticated rate limiting that respects multiple
	// constraints simultaneously (e.g., both per-item exponential backoff and global rate limits).
	// +optional
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=3
	// +kubebuilder:validation:items:XValidation:rule="(has(self.fastSlow)?1:0)+(has(self.exponentialFailure)?1:0)+(has(self.bucket)?1:0) == 1",message="exactly one of fastSlow, exponentialFailure or bucket must be specified"
	MaxOf []RateLimiterTypes `json:"maxOf,omitempty"`
}

// RateLimiterTypes defines the different algorithms available for rate limiting.
//
// Exactly one of the three rate limiter types must be specified:
//   - FastSlow: Quick retry for transient errors, then slower retry for persistent failures
//   - ExponentialFailure: Standard exponential backoff for repeated failures
//   - Bucket: Token bucket algorithm for controlling overall request rate
//
// See https://pkg.go.dev/k8s.io/client-go/util/workqueue for implementation details.
// +kubebuilder:validation:AtMostOneOf=fastSlow;exponentialFailure;bucket
type RateLimiterTypes struct {
	// FastSlow rate limiter provides fast retries initially, then switches to slow retries.
	// Useful for quickly retrying transient errors while backing off for persistent failures.
	// +optional
	FastSlow *FastSlow `json:"fastSlow,omitempty"`

	// ExponentialFailure rate limiter increases delay exponentially with each failure.
	// Standard approach for backing off when operations fail repeatedly.
	// +optional
	ExponentialFailure *ExponentialFailure `json:"exponentialFailure,omitempty"`

	// Bucket rate limiter uses a token bucket algorithm to control request rate.
	// Allows bursts while maintaining an average rate limit.
	// +optional
	Bucket *Bucket `json:"bucket,omitempty"`
}

// FastSlow defines a rate limiter that uses different delays based on failure count.
//
// This rate limiter returns FastDelay for the first MaxFastAttempts failures, then switches
// to SlowDelay for all subsequent failures. This is useful for quickly retrying transient
// errors while backing off for persistent failures, without the exponential growth of
// ExponentialFailure.
//
// See https://pkg.go.dev/k8s.io/client-go/util/workqueue#NewTypedItemFastSlowRateLimiter
type FastSlow struct {
	// FastDelay is the delay used for the first MaxFastAttempts retry attempts.
	// Format follows Go's time.Duration syntax (e.g., "100ms" for 100 milliseconds).
	// +required
	FastDelay metav1.Duration `json:"fastDelay"`

	// SlowDelay is the delay used for retry attempts after MaxFastAttempts have been exhausted.
	// Format follows Go's time.Duration syntax (e.g., "10s" for 10 seconds).
	// +required
	SlowDelay metav1.Duration `json:"slowDelay"`

	// MaxFastAttempts is the number of retry attempts that use FastDelay before switching to SlowDelay.
	// Must be at least 1.
	// +required
	// +kubebuilder:validation:Minimum=1
	MaxFastAttempts int `json:"maxFastAttempts"`
}

// Bucket defines a token bucket rate limiter configuration.
//
// This rate limiter uses the token bucket algorithm to control the rate of operations.
// Tokens are added to the bucket at a rate of Qps per second, up to a maximum of Bucket tokens.
// Each operation consumes one token. This allows for bursts of activity up to the bucket size
// while maintaining an average rate of Qps operations per second.
//
// See https://pkg.go.dev/k8s.io/client-go/util/workqueue#TypedBucketRateLimiter
type Bucket struct {
	// Qps (queries per second) is the rate at which tokens are added to the bucket.
	// This defines the sustained rate limit for operations. Must be non-negative.
	// +required
	// +kubebuilder:validation:Minimum=0
	Qps int `json:"qps"`

	// Bucket is the maximum number of tokens that can be accumulated in the bucket.
	// This defines the maximum burst size - how many operations can occur in rapid
	// succession before rate limiting takes effect. Must be non-negative.
	// +required
	// +kubebuilder:validation:Minimum=0
	Bucket int `json:"bucket"`
}

// PullRequestTemplate defines the template configuration for generating pull requests.
//
// Templates use Go template syntax and have access to Sprig functions for flexible string
// manipulation and formatting.
//
// The CommitMessage template is the whole human-readable merge commit message; the title and
// description are never used in its place. Commit trailers required by the promoter are appended
// automatically after the rendered message. When the template renders empty and trailers are
// appended, a minimal "Promote to `<branch>`" subject is added so git can still parse the trailers.
//
// Template data available when rendering (used by the ChangeTransferPolicy controller when creating/updating PRs):
//   - .ChangeTransferPolicy – the ChangeTransferPolicy for the managing this PullRequest
//   - .PromotionStrategy – the PromotionStrategy for the CTP
type PullRequestTemplate struct {
	// Title is the template used to generate the title of the pull request.
	// Uses Go template syntax with Sprig functions available for string manipulation.
	// +required
	Title string `json:"title"`

	// Description is the template used to generate the body/description of the pull request.
	// Uses Go template syntax with Sprig functions available for string manipulation.
	// +required
	Description string `json:"description"`

	// CommitMessage is the template used to generate the merge commit message for the pull request.
	// The rendered template is the whole human-readable message; the title and description are never
	// used in its place. Machine-read commit trailers used by the promoter to reconstruct promotion
	// history are always appended after the rendered message; do not attempt to include them in the template.
	// When the template renders empty and trailers are appended, a minimal "Promote to `<branch>`"
	// subject is added, because git does not parse trailers from the first paragraph of a message.
	// Uses Go template syntax with Sprig functions available for string manipulation.
	// +required
	CommitMessage string `json:"commitMessage"`
}

// ControllerConfigurationStatus defines the observed state of ControllerConfiguration.
type ControllerConfigurationStatus struct {
	// ObservedGeneration is the .metadata.generation that this status was reconciled from.
	// Because status is written via Server-Side Apply with ForceOwnership (which has no
	// optimistic-concurrency check), this field is the canonical way to detect stale
	// status writes: compare status.observedGeneration with metadata.generation.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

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

// +kubebuilder:ac:generate=true
// +kubebuilder:externalDocs:url="https://gitops-promoter.readthedocs.io/en/stable/crd-specs/#controllerconfiguration",description="CRD reference (examples and behavior)"
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status

// ControllerConfiguration is the Schema for the controllerconfigurations API.
type ControllerConfiguration struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ControllerConfigurationSpec   `json:"spec,omitempty"`
	Status ControllerConfigurationStatus `json:"status,omitempty"`
}

// GetConditions returns the conditions of the ControllerConfiguration.
func (cc *ControllerConfiguration) GetConditions() *[]metav1.Condition {
	return &cc.Status.Conditions
}

// SetObservedGeneration records the object generation that produced the current status.
func (cc *ControllerConfiguration) SetObservedGeneration(generation int64) {
	cc.Status.ObservedGeneration = generation
}

// SetStatusInstanceID records the instance-id label mirrored into status on each reconcile attempt.
func (cc *ControllerConfiguration) SetStatusInstanceID(v *string) {
	cc.Status.InstanceID = v
}

// +kubebuilder:object:root=true

// ControllerConfigurationList contains a list of ControllerConfiguration.
type ControllerConfigurationList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ControllerConfiguration `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &ControllerConfiguration{}, &ControllerConfigurationList{})
		return nil
	})
}
