package webhookreceiver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/git"
	"github.com/argoproj-labs/gitops-promoter/internal/metrics"

	"github.com/tidwall/gjson"

	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/util/wait"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	controllerruntime "sigs.k8s.io/controller-runtime/pkg/manager"
)

var logger = ctrl.Log.WithName("webhookReceiver")

// Provider type constants
const (
	ProviderGitHub              = "github"
	ProviderGitLab              = "gitlab"
	ProviderForgejo             = "forgejo"
	ProviderGitea               = "gitea"
	ProviderBitbucketCloud      = "bitbucketCloud"
	ProviderBitbucketDataCenter = "bitbucketDataCenter"
	ProviderAzureDevops         = "azureDevOps"
	ProviderUnknown             = ""
)

// Miss-retry defaults for async field-index lookups after an initial webhook miss.
// TODO: consider making these configurable via ControllerConfiguration.
const (
	missRetryTimeout      = 15 * time.Second
	missRetryBaseDelay    = 100 * time.Millisecond
	missRetryMaxDelay     = 2 * time.Second
	missRetryFactor       = 2.0
	maxPendingMissRetries = 256
)

// EnqueueFunc is a function type that can be used to enqueue a reconcile request for an object
// without modifying the object. This matches controller.CTPEnqueueFunc.
type EnqueueFunc func(namespace, name string)

// WebhookReceiver is a server that listens for webhooks and triggers reconciles of ChangeTransferPolicies
// (for pushes to hydrated branches) and ValidatedCommitStatuses (for pushes to the dry branch
// or the environment tags they read).
type WebhookReceiver struct {
	mgr        controllerruntime.Manager
	k8sClient  client.Client
	enqueueCTP EnqueueFunc
	// enqueueDryGate enqueues a ValidatedCommitStatus. When nil, pushes are not matched
	// against gates at all.
	enqueueDryGate EnqueueFunc

	// baseCtx is the context passed to Start. Async miss-retries derive their contexts from
	// it so they are cancelled on shutdown without watching a separate signal.
	baseCtx context.Context //nolint:containedctx // server-lifetime context set once in Start, not a request context

	// pendingMissRetries counts in-flight miss-retry goroutines; new retries are dropped
	// once it reaches the max pending capacity. Nothing ever blocks on it.
	pendingMissRetries atomic.Int64

	// Optional overrides for tests (zero values use the package constants).
	retryTimeout      time.Duration
	retryBaseDelay    time.Duration
	retryMaxDelay     time.Duration
	retryFactor       float64
	maxPendingRetries int
}

// NewWebhookReceiver creates a new instance of WebhookReceiver. enqueueCTP is called for pushes to
// hydrated branches; enqueueDryGate for pushes to a dry branch or environment tag that a
// ValidatedCommitStatus reads (nil disables that routing).
func NewWebhookReceiver(mgr controllerruntime.Manager, enqueueCTP, enqueueDryGate EnqueueFunc) *WebhookReceiver {
	return &WebhookReceiver{
		mgr:            mgr,
		k8sClient:      mgr.GetClient(),
		enqueueCTP:     enqueueCTP,
		enqueueDryGate: enqueueDryGate,
	}
}

// Start starts the webhook receiver server on the given address.
func (wr *WebhookReceiver) Start(ctx context.Context, addr string) error {
	wr.baseCtx = ctx

	mux := http.NewServeMux()
	mux.HandleFunc("/", wr.postRoot)

	server := http.Server{
		Addr:    addr,
		Handler: mux,
	}

	go func() {
		err := server.ListenAndServe()
		if errors.Is(err, http.ErrServerClosed) {
			logger.Info("webhook receiver server closed")
		} else if err != nil {
			logger.Error(err, "error listening for server")
		}
	}()
	logger.Info("webhook receiver server started")

	<-ctx.Done()
	logger.Info("webhook receiver server stopped")

	if err := server.Shutdown(ctx); err != nil {
		logger.Error(err, "webhook receiver server shutdown failed")
	}
	logger.Info("webhook receiver server exited properly")

	return nil
}

// DetectProvider determines the SCM provider based on webhook headers.
// Returns ProviderGitHub, ProviderGitLab, ProviderForgejo, ProviderGitea, ProviderBitbucketCloud, ProviderBitbucketDataCenter, ProviderAzureDevops or ProviderUnknown.
func (wr *WebhookReceiver) DetectProvider(r *http.Request) string {
	// Check for GitHub webhook headers
	if r.Header.Get("X-Github-Event") != "" || r.Header.Get("X-Github-Delivery") != "" {
		return ProviderGitHub
	}

	// Check for GitLab webhook headers
	if r.Header.Get("X-Gitlab-Event") != "" || r.Header.Get("X-Gitlab-Token") != "" {
		return ProviderGitLab
	}

	// Check for Forgejo-specific headers first (Forgejo has its own headers)
	if r.Header.Get("X-Forgejo-Event") != "" {
		return ProviderForgejo
	}

	// Check for Gitea webhook headers (only if no Forgejo headers present)
	if r.Header.Get("X-Gitea-Event") != "" {
		return ProviderGitea
	}

	// Check for Bitbucket Cloud webhook headers (X-Hook-Uuid is Bitbucket Cloud-specific)
	if r.Header.Get("X-Hook-Uuid") != "" {
		return ProviderBitbucketCloud
	}

	// Check for Bitbucket DataCenter/Server webhook headers (X-Event-Key without X-Hook-Uuid)
	if r.Header.Get("X-Event-Key") != "" {
		return ProviderBitbucketDataCenter
	}

	if r.ContentLength > 0 {
		bodyBytes, err := io.ReadAll(r.Body)
		if err != nil {
			logger.Error(err, "error reading request body for provider detection")
			return ProviderUnknown
		}
		// Restore the body for downstream handlers
		r.Body = io.NopCloser(bytes.NewBuffer(bodyBytes))

		// Azure DevOps: check for both EventType and PublisherId
		if gjson.GetBytes(bodyBytes, "eventType").Exists() && gjson.GetBytes(bodyBytes, "publisherId").Exists() {
			return ProviderAzureDevops
		}
	}

	return ProviderUnknown
}

func (wr *WebhookReceiver) postRoot(w http.ResponseWriter, r *http.Request) {
	var responseCode int
	var ctpFound bool
	startTime := time.Now()

	// Record the webhook call metrics. We use a deferred function to ensure that the metrics are recorded even if an error occurs.
	defer func() {
		metrics.RecordWebhookCall(ctpFound, responseCode, time.Since(startTime))
	}()

	if r.Method != http.MethodPost {
		responseCode = http.StatusMethodNotAllowed
		http.Error(w, "must be a POST request", responseCode)
		return
	}

	// Determine provider from headers
	provider := wr.DetectProvider(r)

	// Extract and log a single delivery ID from common webhook headers (GitHub, GitLab, Forgejo/Gitea).
	deliveryID := wr.extractDeliveryID(r)
	reqLogger := logger.WithValues("provider", provider, "deliveryID", deliveryID)

	if provider == ProviderUnknown {
		reqLogger.V(4).Info("unable to detect provider from headers")
		responseCode = http.StatusBadRequest
		http.Error(w, "unable to detect SCM provider from headers", responseCode)
		return
	}

	// TODO: add a configurable payload max size for DoS protection.
	jsonBytes, err := io.ReadAll(r.Body)
	if err != nil {
		responseCode = http.StatusInternalServerError
		http.Error(w, "error reading body", responseCode)
		return
	}

	ctx := log.IntoContext(r.Context(), reqLogger)
	beforeSha, ref := parseWebhookPush(provider, jsonBytes)
	if beforeSha == "" {
		reqLogger.V(4).Info("unable to extract commit SHA from provider payload", "provider", provider)
		responseCode = http.StatusNoContent
		w.WriteHeader(responseCode)
		return
	}

	found, retryable, lookupErr := wr.tryLookupAndEnqueue(ctx, beforeSha, ref, "webhook")
	switch {
	case found:
		ctpFound = true
	case retryable:
		reqLogger.Info("no ChangeTransferPolicy matched webhook delivery; scheduling miss retry")
		//nolint:contextcheck // the retry must outlive the HTTP request, so it inherits the server-lifetime context instead
		wr.scheduleMissRetry(provider, beforeSha, ref, deliveryID)
	case lookupErr == nil:
		// Nothing here reads the pushed ref, and no later attempt would find otherwise.
		reqLogger.V(4).Info("nothing reads the pushed ref; ignoring webhook delivery", "ref", ref)
	default:
		// Terminal outcomes (ambiguous SHA match, unexpected lookup result) are config/logic
		// problems operators should see at default verbosity.
		reqLogger.Error(lookupErr, "giving up on webhook delivery")
	}

	responseCode = http.StatusNoContent
	w.WriteHeader(responseCode)
}

// scheduleMissRetry starts an async retry of the CTP lookup, bounded by the pending-retry
// capacity. The retry context inherits from baseCtx (not the HTTP request), so it outlives
// the handler but is cancelled on shutdown.
func (wr *WebhookReceiver) scheduleMissRetry(provider, sha, ref, deliveryID string) {
	if wr.pendingMissRetries.Add(1) > int64(wr.getMaxPendingRetries()) {
		wr.pendingMissRetries.Add(-1)
		logger.V(4).Info("skipping webhook miss retry; at capacity", "deliveryID", deliveryID)
		return
	}
	metrics.IncWebhookMissRetryPending()
	go func() {
		defer func() {
			wr.pendingMissRetries.Add(-1)
			metrics.DecWebhookMissRetryPending()
		}()
		retryCtx, cancel := context.WithTimeout(wr.getBaseContext(), wr.getRetryTimeout())
		defer cancel()
		wr.retryFindAndEnqueue(retryCtx, provider, sha, ref, deliveryID)
	}()
}

func (wr *WebhookReceiver) getBaseContext() context.Context {
	if wr.baseCtx != nil {
		return wr.baseCtx
	}
	return context.Background()
}

func (wr *WebhookReceiver) retryFindAndEnqueue(ctx context.Context, provider, sha, ref, deliveryID string) {
	reqLogger := logger.WithValues("provider", provider, "deliveryID", deliveryID, "sha", sha, "ref", ref)
	ctx = log.IntoContext(ctx, reqLogger)

	backoff := wait.Backoff{
		Duration: wr.getRetryBaseDelay(),
		Factor:   wr.getRetryFactor(),
		Cap:      wr.getRetryMaxDelay(),
		Steps:    math.MaxInt32,
	}

	err := wait.ExponentialBackoffWithContext(ctx, backoff, func(ctx context.Context) (bool, error) {
		// Retryable misses (no match yet, transient list failure) return (false, nil) to keep
		// backing off until the outer timeout; terminal outcomes return an error to stop.
		// A lookup that worked and found that nothing reads the ref ends the retry as well: there is
		// nothing left to wait for.
		found, retryable, err := wr.tryLookupAndEnqueue(ctx, sha, ref, "deferred webhook retry")
		return found || !retryable, err
	})
	if err != nil {
		if wait.Interrupted(err) {
			// Expected when no CTP appears before the miss-retry timeout.
			reqLogger.V(4).Info("deferred webhook miss retry exhausted without a match", "error", err)
		} else {
			// Terminal stop (e.g. ambiguous SHA match) — surface at Error so it is not filtered.
			reqLogger.Error(err, "deferred webhook miss retry stopped")
		}
	}
}

func (wr *WebhookReceiver) getRetryTimeout() time.Duration {
	if wr.retryTimeout > 0 {
		return wr.retryTimeout
	}
	return missRetryTimeout
}

func (wr *WebhookReceiver) getRetryBaseDelay() time.Duration {
	if wr.retryBaseDelay > 0 {
		return wr.retryBaseDelay
	}
	return missRetryBaseDelay
}

func (wr *WebhookReceiver) getRetryMaxDelay() time.Duration {
	if wr.retryMaxDelay > 0 {
		return wr.retryMaxDelay
	}
	return missRetryMaxDelay
}

func (wr *WebhookReceiver) getRetryFactor() float64 {
	if wr.retryFactor > 0 {
		return wr.retryFactor
	}
	return missRetryFactor
}

func (wr *WebhookReceiver) getMaxPendingRetries() int {
	if wr.maxPendingRetries > 0 {
		return wr.maxPendingRetries
	}
	return maxPendingMissRetries
}

// tryLookupAndEnqueue performs a single lookup for the pushed ref and enqueues what reads it:
// the ValidatedCommitStatuses whose dry branch or environment tag was pushed, or
// else the ChangeTransferPolicy whose hydrated branch was pushed when exactly one is found.
// via distinguishes the synchronous webhook path from the deferred retry path in logs. found
// reports whether anything was enqueued; retryable reports whether a later attempt could
// still succeed (no match yet, or a transient list failure). err is non-nil only for
// terminal outcomes.
func (wr *WebhookReceiver) tryLookupAndEnqueue(ctx context.Context, sha, ref, via string) (found, retryable bool, err error) {
	logger := log.FromContext(ctx)

	gates, gateErr := wr.enqueueDryGates(ctx, sha, ref, via)
	if gateErr != nil {
		// Transient API/index failure. Carry on with the CTP lookup; a miss there is retried,
		// and the retry looks for gates again.
		logger.V(4).Info("transient ValidatedCommitStatus lookup failure", "error", gateErr)
	}
	if gates > 0 {
		// A dry commit is never a hydrated commit, so there is no CTP to look for.
		return true, false, nil
	}

	ctp, outcome, lookupErr := wr.lookupCTPByHydratedSHA(ctx, sha, ref)
	switch outcome {
	case ctpLookupFound:
		if ctp == nil {
			// Defensive: lookupCTPByHydratedSHA should never return Found with a nil CTP.
			return false, false, errors.New("CTP lookup reported found but returned nil")
		}
		if wr.enqueueCTP != nil {
			wr.enqueueCTP(ctp.Namespace, ctp.Name)
		}
		logger.Info("Triggered reconcile of ChangeTransferPolicy via "+via, "namespace", ctp.Namespace, "name", ctp.Name)
		return true, false, nil
	case ctpLookupNotFound:
		// A branch push that nothing reads yet may be read in a moment: the hydrated commit is not in
		// a ChangeTransferPolicy's status yet, or the dry commit not in a gate's. A push that no gate
		// reads to a tag, or to a branch under the prefix of the environment refs, is none of this
		// receiver's business, and stays that way: release tags, and the pushes the gates themselves
		// make, whose new position they have recorded by the time the webhook arrives. Retrying those
		// would hold a retry slot until its timeout for nothing. A gate whose status was behind for a
		// ref someone pushed finds the ref on its next reconcile. An environment ref with a name of its
		// own (spec.environments[].tag) cannot be told from a hydrated branch here, and is retried.
		return false, gateErr != nil || !isUnreadRefPush(ref), nil
	case ctpLookupListError:
		// Transient API/index failures: a retry may succeed.
		logger.V(4).Info("transient CTP lookup failure", "error", lookupErr)
		return false, true, nil
	case ctpLookupTooManyMatches:
		return false, false, fmt.Errorf("too many changetransferpolicies found for sha: %s, ref: %s", sha, ref)
	default:
		return false, false, fmt.Errorf("unexpected CTP lookup outcome: %v", outcome)
	}
}

// enqueueDryGates enqueues every ValidatedCommitStatus that reads the pushed ref (its
// dry branch or one of its environment tags) and last observed the ref's previous SHA. It
// returns how many gates were enqueued.
func (wr *WebhookReceiver) enqueueDryGates(ctx context.Context, sha, ref, via string) (int, error) {
	if wr.enqueueDryGate == nil {
		return 0, nil
	}
	var gates promoterv1alpha1.ValidatedCommitStatusList
	err := wr.k8sClient.List(ctx, &gates, client.MatchingFields{promoterv1alpha1.ValidatedCommitStatusObservedDryShaField: sha})
	if err != nil {
		return 0, fmt.Errorf("failed to list validatedcommitstatuses for webhook receiver: %w", err)
	}

	enqueued := 0
	for i := range gates.Items {
		gate := &gates.Items[i]
		if !dryGateReadsRef(gate, ref) {
			continue
		}
		wr.enqueueDryGate(gate.Namespace, gate.Name)
		enqueued++
		log.FromContext(ctx).Info("Triggered reconcile of ValidatedCommitStatus via "+via, "namespace", gate.Namespace, "name", gate.Name)
	}
	return enqueued, nil
}

// isUnreadRefPush reports whether a push to ref that nothing reads now will not be read later either: a
// tag, or a branch in the namespace of the environment refs.
func isUnreadRefPush(ref string) bool {
	return strings.HasPrefix(ref, "refs/tags/") || strings.HasPrefix(ref, "refs/heads/"+git.EnvironmentRefPrefix)
}

// dryGateReadsRef reports whether ref is the gate's dry branch or one of its environment refs, which are
// branches too. Their names are taken from the gate's status: most are not in its spec, where only an
// override is written.
func dryGateReadsRef(gate *promoterv1alpha1.ValidatedCommitStatus, ref string) bool {
	branch, isBranch := strings.CutPrefix(ref, "refs/heads/")
	if !isBranch {
		return false
	}
	if branch == gate.Spec.DrySource.Branch {
		return true
	}
	for _, env := range gate.Status.Environments {
		if env.Tag != nil && env.Tag.Name == branch {
			return true
		}
	}
	return false
}

// ctpLookupOutcome is the result of a hydrated-SHA field-index lookup.
type ctpLookupOutcome int

const (
	ctpLookupFound ctpLookupOutcome = iota
	ctpLookupNotFound
	ctpLookupTooManyMatches
	ctpLookupListError
)

// parseWebhookPush extracts the pre-push commit SHA and ref from a provider payload.
// Returns an empty beforeSha when the payload cannot be parsed for this provider.
func parseWebhookPush(provider string, jsonBytes []byte) (beforeSha, ref string) {
	switch provider {
	case ProviderGitHub, ProviderForgejo, ProviderGitea:
		// GitHub, Forgejo, and Gitea webhook format (all use 'pusher')
		if gjson.GetBytes(jsonBytes, "before").Exists() && gjson.GetBytes(jsonBytes, "pusher").Exists() {
			beforeSha = gjson.GetBytes(jsonBytes, "before").String()
			ref = gjson.GetBytes(jsonBytes, "ref").String()
		}
	case ProviderGitLab:
		// GitLab webhook format
		if gjson.GetBytes(jsonBytes, "before").Exists() && gjson.GetBytes(jsonBytes, "user_name").Exists() {
			beforeSha = gjson.GetBytes(jsonBytes, "before").String()
			ref = gjson.GetBytes(jsonBytes, "ref").String()
		}
	case ProviderBitbucketCloud:
		// Bitbucket Cloud webhook format (repo:push event)
		beforeSha, ref = extractBitbucketCloudPayload(jsonBytes)
	case ProviderBitbucketDataCenter:
		// Bitbucket DataCenter/Server webhook format (repo:refs_changed event)
		beforeSha, ref = extractBitbucketDCPayload(jsonBytes)
	case ProviderAzureDevops:
		// Azure DevOps webhook format
		if gjson.GetBytes(jsonBytes, "resource.refUpdates").Exists() {
			refUpdates := gjson.GetBytes(jsonBytes, "resource.refUpdates")
			if refUpdates.IsArray() && len(refUpdates.Array()) > 0 {
				firstUpdate := refUpdates.Array()[0]
				beforeSha = firstUpdate.Get("oldObjectId").String()
				ref = firstUpdate.Get("name").String()
			}
		}
	default:
		// Unsupported or unknown provider: leave beforeSha empty so the caller no-ops.
	}
	return beforeSha, ref
}

// lookupCTPByHydratedSHA finds a ChangeTransferPolicy by proposed (then active) hydrated SHA.
// Parse failures are handled by the caller; this only performs the k8s index lookup.
func (wr *WebhookReceiver) lookupCTPByHydratedSHA(ctx context.Context, sha, ref string) (*promoterv1alpha1.ChangeTransferPolicy, ctpLookupOutcome, error) {
	logger := log.FromContext(ctx)
	ctpLists := promoterv1alpha1.ChangeTransferPolicyList{}

	err := wr.k8sClient.List(ctx, &ctpLists, &client.ListOptions{
		FieldSelector: fields.SelectorFromSet(map[string]string{
			".status.proposed.hydrated.sha": sha,
		}),
	})
	if err != nil {
		return nil, ctpLookupListError, fmt.Errorf("failed to list via proposed sha changetransferpolicies for webhook receiver: %w", err)
	}

	if len(ctpLists.Items) == 0 {
		// List again, this time checking the active sha. This lets us catch cases where someone manually merged a PR in the SCM.
		err = wr.k8sClient.List(ctx, &ctpLists, &client.ListOptions{
			FieldSelector: fields.SelectorFromSet(map[string]string{
				".status.active.hydrated.sha": sha,
			}),
		})
		if err != nil {
			return nil, ctpLookupListError, fmt.Errorf("failed to list via active sha changetransferpolicies for webhook receiver: %w", err)
		}
	}

	switch len(ctpLists.Items) {
	case 0:
		logger.V(4).Info("no changetransferpolicies found from webhook receiver", "sha", sha, "ref", ref)
		return nil, ctpLookupNotFound, nil
	case 1:
		return &ctpLists.Items[0], ctpLookupFound, nil
	default:
		return nil, ctpLookupTooManyMatches, nil
	}
}

// extractDeliveryID inspects common webhook headers and returns the first non-empty delivery ID string found (provider-agnostic).
func (wr *WebhookReceiver) extractDeliveryID(r *http.Request) string {
	// Check common headers in a sensible order and return the first non-empty value.
	// GitHub
	if id := r.Header.Get("X-Github-Delivery"); id != "" {
		return id
	}
	// GitLab - prefer Event UUID, fall back to Delivery
	if id := r.Header.Get("X-Gitlab-Event-Uuid"); id != "" {
		return id
	}
	if id := r.Header.Get("X-Gitlab-Delivery"); id != "" {
		return id
	}
	// Forgejo/Gitea
	if id := r.Header.Get("X-Forgejo-Delivery"); id != "" {
		return id
	}
	if id := r.Header.Get("X-Gitea-Delivery"); id != "" {
		return id
	}
	// Azure DevOps
	if id := r.Header.Get("X-Vss-Activityid"); id != "" {
		return id
	}
	// Bitbucket Cloud
	// X-Request-UUID: Unique identifier for the webhook request
	// X-Hook-UUID: Unique identifier for the webhook itself (also used for provider detection)
	// Note: Go's http.Header.Get is case-insensitive, so this will match X-Request-UUID correctly
	if id := r.Header.Get("X-Request-Uuid"); id != "" {
		return id
	}
	if id := r.Header.Get("X-Hook-Uuid"); id != "" {
		return id
	}
	// Bitbucket DataCenter/Server
	if id := r.Header.Get("X-Request-ID"); id != "" {
		return id
	}
	return ""
}

// extractBitbucketCloudPayload parses a Bitbucket Cloud repo:push webhook payload and returns the
// before-SHA and ref from the first entry in the "push.changes" array. Both values are empty
// strings when the payload does not match the expected shape.
func extractBitbucketCloudPayload(jsonBytes []byte) (sha, ref string) {
	if !gjson.GetBytes(jsonBytes, "push.changes").Exists() || !gjson.GetBytes(jsonBytes, "actor").Exists() {
		return "", ""
	}
	changes := gjson.GetBytes(jsonBytes, "push.changes")
	if !changes.IsArray() || len(changes.Array()) == 0 {
		return "", ""
	}
	firstChange := changes.Array()[0]
	sha = firstChange.Get("old.target.hash").String()
	// A deleted ref has no "new" side.
	side := firstChange.Get("new")
	if !side.Get("name").Exists() {
		side = firstChange.Get("old")
	}
	name := side.Get("name")
	if !name.Exists() {
		return sha, ""
	}
	// Branch and tag changes have the same shape and differ only in "type".
	if side.Get("type").String() == "tag" {
		return sha, "refs/tags/" + name.String()
	}
	return sha, "refs/heads/" + name.String()
}

// extractBitbucketDCPayload parses a Bitbucket DataCenter/Server repo:refs_changed webhook
// payload and returns the fromHash (before-SHA) and ref from the first entry in the
// "changes" array. Both values are empty strings when the payload does not match the
// expected shape.
func extractBitbucketDCPayload(jsonBytes []byte) (sha, ref string) {
	if !gjson.GetBytes(jsonBytes, "eventKey").Exists() || !gjson.GetBytes(jsonBytes, "changes").Exists() {
		return "", ""
	}
	changes := gjson.GetBytes(jsonBytes, "changes")
	if !changes.IsArray() || len(changes.Array()) == 0 {
		return "", ""
	}
	firstChange := changes.Array()[0]
	sha = firstChange.Get("fromHash").String()
	if refID := firstChange.Get("ref.id"); refID.Exists() {
		ref = refID.String()
	}
	return sha, ref
}
