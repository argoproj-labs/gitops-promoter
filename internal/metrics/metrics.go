//nolint:goconst // Prometheus label names are inlined next to metric definitions; extracting constants hurts readability.
package metrics //nolint:revive // max-public-structs: counts every exported type, and these label and result types are the metric vocabulary that belongs next to the metric definitions.

import (
	"context"
	"maps"
	"strconv"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
)

// GitOperation represents the type of git operation being performed.
type GitOperation string

const (
	// GitOperationClone is used when cloning a git repository.
	GitOperationClone GitOperation = "clone"
	// GitOperationFetch is used when fetching updates from a git repository.
	GitOperationFetch GitOperation = "fetch"
	// GitOperationFetchNotes is used when fetching git notes from a git repository.
	GitOperationFetchNotes GitOperation = "fetch-notes"
	// GitOperationPushNotes is used when pushing git notes to a git repository.
	GitOperationPushNotes GitOperation = "push-notes"
	// GitOperationPull is used when pulling changes from a git repository.
	GitOperationPull GitOperation = "pull"
	// GitOperationPush is used when pushing changes to a git repository.
	GitOperationPush GitOperation = "push"
	// GitOperationLsRemote is used when listing remote references in a git repository.
	GitOperationLsRemote GitOperation = "ls-remote"
)

// GitOperationResult represents the result of a git operation, indicating whether it was successful or failed.
type GitOperationResult string

const (
	// GitOperationResultSuccess indicates that the git operation was successful.
	GitOperationResultSuccess GitOperationResult = "success"
	// GitOperationResultFailure indicates that the git operation failed.
	GitOperationResultFailure GitOperationResult = "failure"
)

// GitOperationResultFromError converts an error to a GitOperationResult based on whether the error is nil or not.
func GitOperationResultFromError(err error) GitOperationResult {
	if err == nil {
		return GitOperationResultSuccess
	}
	return GitOperationResultFailure
}

// SCMAPI represents the type of API being used in the SCM operations.
type SCMAPI string

const (
	// SCMAPICommitStatus is used for operations related to commit statuses.
	SCMAPICommitStatus SCMAPI = "CommitStatus"
	// SCMAPIPullRequest is used for operations related to pull requests.
	SCMAPIPullRequest SCMAPI = "PullRequest"
	// SCMAPIProvider is for provider-specific calls other than the Promoter APIs
	// (pull requests, commit statuses, and similar). Listing GitHub App
	// installations is one example.
	SCMAPIProvider SCMAPI = "Provider"
)

// SCMOperation represents the type of operation being performed on the SCM API.
type SCMOperation string

const (
	// SCMOperationCreate is used when creating resources such as pull requests or commit statuses.
	SCMOperationCreate SCMOperation = "create"
	// SCMOperationUpdate is used when updating resources such as pull requests.
	SCMOperationUpdate SCMOperation = "update"
	// SCMOperationMerge is used when merging pull requests.
	SCMOperationMerge SCMOperation = "merge"
	// SCMOperationClose is used when closing pull requests.
	SCMOperationClose SCMOperation = "close"
	// SCMOperationList is used when listing resources, such as pull requests.
	SCMOperationList SCMOperation = "list"
	// SCMOperationGet is used when getting a single resource, such as a specific pull request.
	SCMOperationGet SCMOperation = "get"
	// SCMOperationAddLabels is used when adding labels to pull requests.
	SCMOperationAddLabels SCMOperation = "add-labels"
	// SCMOperationCreateLabel is used when creating repository or project labels before applying them to pull requests.
	SCMOperationCreateLabel SCMOperation = "create-label"
	// SCMOperationListLabels is used when listing repository labels. Each page is one call.
	SCMOperationListLabels SCMOperation = "list-labels"
	// SCMOperationRemoveLabels is used when removing labels from pull requests.
	SCMOperationRemoveLabels SCMOperation = "remove-labels"
)

// GitHubSCMProviderOperation is a GitHub-specific operation outside the shared
// SCMOperation values. The Prometheus operation label is still this string;
// scm_provider identifies which provider resource made the call.
type GitHubSCMProviderOperation string

const (
	// GitHubSCMProviderOperationGetOrgInstallation gets a GitHub App's installation
	// on an organization to resolve its installation ID.
	GitHubSCMProviderOperationGetOrgInstallation GitHubSCMProviderOperation = "get-org-installation"
	// GitHubSCMProviderOperationGetUserInstallation gets a GitHub App's installation
	// on a user account, when the repository owner is not an organization.
	GitHubSCMProviderOperationGetUserInstallation GitHubSCMProviderOperation = "get-user-installation"
)

// RateLimit represents the rate limit information for SCM API calls.
type RateLimit struct {
	// Limit is the maximum number of requests allowed in the current rate limit window.
	Limit int
	// Remaining is the number of requests remaining in the current rate limit window.
	Remaining int
	// ResetRemaining is the duration until the rate limit resets.
	ResetRemaining time.Duration
}

var (
	// Labels for git_operations metrics.
	// Namespace labels sit next to the resource name so same-named resources in different namespaces stay separate.
	// scm_provider_namespace is empty for ClusterScmProvider.
	gitOperationLabels = []string{"git_repository", "git_repository_namespace", "scm_provider", "scm_provider_namespace", "scm_provider_kind", "operation", "result"}

	// Labels for scm_calls metrics.
	scmCallLabels = []string{"git_repository", "git_repository_namespace", "scm_provider", "scm_provider_namespace", "scm_provider_kind", "api", "operation", "response_code"}

	// Labels for scm_calls_rate_limit metrics.
	// scm_provider_namespace is empty for ClusterScmProvider.
	// scm_account separates buckets when one provider credential is shared across accounts
	// (GitHub App installations). Empty means the credential is the whole bucket.
	scmCallRateLimitLabels = []string{"scm_provider", "scm_provider_namespace", "scm_provider_kind", "scm_account"}

	// Labels for WebRequestCommitStatus outbound HTTP metrics
	webRequestCommitStatusHTTPLabels = []string{"namespace", "name", "response_code"}

	// git_operations_total
	gitOperationsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "git_operations_total",
			Help: "A counter of git clone operations.",
		},
		gitOperationLabels,
	)

	gitOperationsDurationSeconds = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "git_operations_duration_seconds",
			Help:    "A histogram of the duration of git clone operations.",
			Buckets: prometheus.DefBuckets,
		},
		gitOperationLabels,
	)

	scmCallsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "scm_calls_total",
			Help: "A counter of SCM API calls.",
		},
		scmCallLabels,
	)

	scmCallsDurationSeconds = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "scm_calls_duration_seconds",
			Help:    "A histogram of the duration of SCM API calls.",
			Buckets: prometheus.DefBuckets,
		},
		scmCallLabels,
	)

	scmCallsRateLimitLimit = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "scm_calls_rate_limit_limit",
			Help: "A gauge for the rate limit of SCM API calls.",
		},
		scmCallRateLimitLabels,
	)

	scmCallsRateLimitRemaining = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "scm_calls_rate_limit_remaining",
			Help: "A gauge for the remaining rate limit of SCM API calls.",
		},
		scmCallRateLimitLabels,
	)

	scmCallsRateLimitResetRemainingSeconds = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "scm_calls_rate_limit_reset_remaining_seconds",
			Help: "A gauge for the remaining seconds until the SCM API rate limit resets.",
		},
		scmCallRateLimitLabels,
	)

	webhookCallsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "webhook_calls_total",
			Help: "A counter of webhook calls.",
		},
		[]string{"ctp_found", "response_code"},
	)

	webhookProcessingDurationSeconds = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name: "webhook_processing_duration_seconds",
			Help: "A histogram of the duration of webhook processing.",
		},
		[]string{"ctp_found", "response_code"},
	)

	// WebhookMissRetryPending tracks in-flight async miss-retry goroutines (0–max capacity).
	WebhookMissRetryPending = prometheus.NewGauge(
		prometheus.GaugeOpts{
			Name: "webhook_miss_retry_pending",
			Help: "Current number of in-flight async webhook miss-retry goroutines.",
		},
	)

	webRequestCommitStatusHTTPRequestsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "webrequest_commit_status_http_requests_total",
			Help: "A counter of completed outbound HTTP round-trips from WebRequestCommitStatus reconciliation " +
				"(Do succeeded, response non-nil, body read successfully).",
		},
		webRequestCommitStatusHTTPLabels,
	)

	webRequestCommitStatusHTTPRequestDurationSeconds = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name: "webrequest_commit_status_http_request_duration_seconds",
			Help: "A histogram of duration from http.Client.Do through reading the response body for successful " +
				"WebRequestCommitStatus outbound HTTP round-trips.",
			Buckets: prometheus.DefBuckets,
		},
		webRequestCommitStatusHTTPLabels,
	)

	// FinalizerDependentCount tracks the current number of dependent resources blocking deletion
	FinalizerDependentCount = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "promoter_finalizer_dependent_resources",
			Help: "Current number of dependent resources preventing deletion (gauge is cleared when finalizer is removed)",
		},
		[]string{"resource_type", "resource_name", "namespace"},
	)

	// ApplicationWatchEventsHandled tracks the number of times the ArgoCD application event handler is called
	ApplicationWatchEventsHandled = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "application_watch_events_handled_total",
			Help: "Number of times the ArgoCD application event handler is called.",
		},
	)

	// Git subprocess metrics. They are labeled by git subcommand only, not by repository, so their
	// series count is bounded by the subcommands the controller runs.
	gitSubprocessesTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "git_subprocesses_total",
			Help: "A counter of git subprocesses run by the controller, by git subcommand and result.",
		},
		[]string{"subcommand", "result"},
	)

	gitSubprocessSecondsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "git_subprocess_seconds_total",
			Help: "Total wall-clock seconds git subprocesses ran, by git subcommand.",
		},
		[]string{"subcommand"},
	)

	gitSubprocessCPUSecondsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "git_subprocess_cpu_seconds_total",
			Help: "Total CPU seconds used by git subprocesses and the helpers they waited for, by git subcommand and CPU mode.",
		},
		[]string{"subcommand", "mode"},
	)

	// If you add metrics here, document them in docs/monitoring/metrics.md.
)

func init() {
	// Register custom metrics with the k8s controller-runtime metrics registry
	metrics.Registry.MustRegister(
		gitOperationsTotal,
		gitOperationsDurationSeconds,
		scmCallsTotal,
		scmCallsDurationSeconds,
		scmCallsRateLimitLimit,
		scmCallsRateLimitRemaining,
		scmCallsRateLimitResetRemainingSeconds,
		webhookProcessingDurationSeconds,
		WebhookMissRetryPending,
		webRequestCommitStatusHTTPRequestsTotal,
		webRequestCommitStatusHTTPRequestDurationSeconds,
		FinalizerDependentCount,
		ApplicationWatchEventsHandled,
		gitSubprocessesTotal,
		gitSubprocessSecondsTotal,
		gitSubprocessCPUSecondsTotal,
	)
}

var (
	// gitRepositoryLabelsMu is held for reading while recording, so SetGitRepositoryLabels cannot reset the
	// metrics between a recorder reading the mode and writing a series under the old mode.
	gitRepositoryLabelsMu  sync.RWMutex
	gitRepositoryLabelMode = v1alpha1.MetricLabelModeAll
)

// SetGitRepositoryLabels sets which git_operations_* and scm_calls_* metrics carry the git_repository
// and git_repository_namespace labels (ControllerConfiguration spec.metrics.labels.gitRepository).
// When the value changes, metrics whose labels change are reset so series recorded under the old
// value don't linger.
func SetGitRepositoryLabels(mode v1alpha1.MetricLabelMode) {
	gitRepositoryLabelsMu.Lock()
	defer gitRepositoryLabelsMu.Unlock()

	previous := gitRepositoryLabelMode
	gitRepositoryLabelMode = mode
	if countersKeepRepository(previous) != countersKeepRepository(mode) {
		gitOperationsTotal.Reset()
		scmCallsTotal.Reset()
	}
	if histogramsKeepRepository(previous) != histogramsKeepRepository(mode) {
		gitOperationsDurationSeconds.Reset()
		scmCallsDurationSeconds.Reset()
	}
}

func countersKeepRepository(mode v1alpha1.MetricLabelMode) bool {
	return mode != v1alpha1.MetricLabelModeNone
}

func histogramsKeepRepository(mode v1alpha1.MetricLabelMode) bool {
	return mode != v1alpha1.MetricLabelModeCounters && mode != v1alpha1.MetricLabelModeNone
}

// withRepositoryLabels returns labels unchanged when keep is true, otherwise a copy with the
// repository labels blanked. The label names stay so the series match the registered label set.
func withRepositoryLabels(labels prometheus.Labels, keep bool) prometheus.Labels {
	if keep {
		return labels
	}
	blanked := make(prometheus.Labels, len(labels))
	maps.Copy(blanked, labels)
	blanked["git_repository"] = ""
	blanked["git_repository_namespace"] = ""
	return blanked
}

// RecordGitOperation records both the increment and observation for git operations.
func RecordGitOperation(gitRepo *v1alpha1.GitRepository, operation GitOperation, result GitOperationResult, duration time.Duration) {
	labels := prometheus.Labels{
		"git_repository":           gitRepo.Name,
		"git_repository_namespace": gitRepo.Namespace,
		"scm_provider":             gitRepo.SCMCallSCMProvider(),
		"scm_provider_namespace":   gitRepo.SCMCallSCMProviderNamespace(),
		"scm_provider_kind":        gitRepo.SCMCallSCMProviderKind(),
		"operation":                string(operation),
		"result":                   string(result),
	}
	gitRepositoryLabelsMu.RLock()
	defer gitRepositoryLabelsMu.RUnlock()
	gitOperationsTotal.With(withRepositoryLabels(labels, countersKeepRepository(gitRepositoryLabelMode))).Inc()
	gitOperationsDurationSeconds.With(withRepositoryLabels(labels, histogramsKeepRepository(gitRepositoryLabelMode))).Observe(duration.Seconds())
}

// RecordSCMCall records both the increment and observation for SCM API calls, and optionally observes rate limit metrics.
// It emits a structured debug log (verbosity V(1); enable with e.g. --zap-log-level=1) for each call, matching metric labels.
// scope is typically a *GitRepository or GenericScmProvider (provider-only calls use empty git_repository labels).
// operation is an SCMOperation, or a provider-specific type such as GitHubSCMProviderOperation. Both are recorded on the operation label.
func RecordSCMCall[O ~string](ctx context.Context, scope v1alpha1.SCMCallScope, api SCMAPI, operation O, responseCode int, duration time.Duration, rateLimit *RateLimit) {
	scmProvider := scope.SCMCallSCMProvider()
	scmProviderKind := scope.SCMCallSCMProviderKind()
	gitRepository := scope.SCMCallGitRepository()
	gitRepositoryNamespace := scope.SCMCallGitRepositoryNamespace()
	scmProviderNamespace := scope.SCMCallSCMProviderNamespace()
	scmAccount := scope.SCMCallAccount()

	labels := prometheus.Labels{
		"git_repository":           gitRepository,
		"git_repository_namespace": gitRepositoryNamespace,
		"scm_provider":             scmProvider,
		"scm_provider_namespace":   scmProviderNamespace,
		"scm_provider_kind":        scmProviderKind,
		"api":                      string(api),
		"operation":                string(operation),
		"response_code":            strconv.Itoa(responseCode),
	}
	gitRepositoryLabelsMu.RLock()
	scmCallsTotal.With(withRepositoryLabels(labels, countersKeepRepository(gitRepositoryLabelMode))).Inc()
	scmCallsDurationSeconds.With(withRepositoryLabels(labels, histogramsKeepRepository(gitRepositoryLabelMode))).Observe(duration.Seconds())
	gitRepositoryLabelsMu.RUnlock()

	log.FromContext(ctx).V(1).Info("SCM API call",
		"git_repository", gitRepository,
		"git_repository_namespace", gitRepositoryNamespace,
		"scm_provider", scmProvider,
		"scm_provider_namespace", scmProviderNamespace,
		"scm_provider_kind", scmProviderKind,
		"scm_account", scmAccount,
		"api", string(api),
		"operation", string(operation),
		"response_code", responseCode,
		"duration_seconds", duration.Seconds(),
	)

	if rateLimit != nil {
		rateLimitLabels := prometheus.Labels{
			"scm_provider":           scmProvider,
			"scm_provider_namespace": scmProviderNamespace,
			"scm_provider_kind":      scmProviderKind,
			"scm_account":            scmAccount,
		}

		scmCallsRateLimitLimit.With(rateLimitLabels).Set(float64(rateLimit.Limit))
		scmCallsRateLimitRemaining.With(rateLimitLabels).Set(float64(rateLimit.Remaining))
		scmCallsRateLimitResetRemainingSeconds.With(rateLimitLabels).Set(rateLimit.ResetRemaining.Seconds())
	}
}

// RecordGitSubprocess records one git subprocess: its count and result, its wall-clock time, and the user and
// system CPU time of it and the helpers it waited for. A subprocess that failed to start has no CPU time.
func RecordGitSubprocess(subcommand string, result GitOperationResult, wall, user, system time.Duration) {
	gitSubprocessesTotal.WithLabelValues(subcommand, string(result)).Inc()
	gitSubprocessSecondsTotal.WithLabelValues(subcommand).Add(wall.Seconds())
	gitSubprocessCPUSecondsTotal.WithLabelValues(subcommand, "user").Add(user.Seconds())
	gitSubprocessCPUSecondsTotal.WithLabelValues(subcommand, "system").Add(system.Seconds())
}

// RecordWebhookCall records the duration of webhook processing.
func RecordWebhookCall(ctpFound bool, responseCode int, duration time.Duration) {
	labels := prometheus.Labels{
		"ctp_found":     strconv.FormatBool(ctpFound),
		"response_code": strconv.Itoa(responseCode),
	}
	webhookCallsTotal.With(labels).Inc()
	webhookProcessingDurationSeconds.With(labels).Observe(duration.Seconds())
}

// IncWebhookMissRetryPending increments the in-flight miss-retry gauge when a slot is acquired.
func IncWebhookMissRetryPending() {
	WebhookMissRetryPending.Inc()
}

// DecWebhookMissRetryPending decrements the in-flight miss-retry gauge when a slot is released.
func DecWebhookMissRetryPending() {
	WebhookMissRetryPending.Dec()
}

// RecordWebRequestCommitStatusHTTPRequest records count and duration for a completed outbound HTTP
// round-trip (Do succeeded, response read). responseCode is the HTTP status from the response;
// duration is elapsed time from Do through finishing the body read.
func RecordWebRequestCommitStatusHTTPRequest(wrcs *v1alpha1.WebRequestCommitStatus, responseCode int, duration time.Duration) {
	labels := prometheus.Labels{
		"namespace":     wrcs.Namespace,
		"name":          wrcs.Name,
		"response_code": strconv.Itoa(responseCode),
	}
	webRequestCommitStatusHTTPRequestsTotal.With(labels).Inc()
	webRequestCommitStatusHTTPRequestDurationSeconds.With(labels).Observe(duration.Seconds())
}
