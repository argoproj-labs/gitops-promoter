package utils

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"regexp"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"time"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
	promoterConditions "github.com/argoproj-labs/gitops-promoter/internal/types/conditions"
	v1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// GetScmProviderFromGitRepository retrieves the ScmProvider from the GitRepository reference.
func GetScmProviderFromGitRepository(ctx context.Context, k8sClient client.Client, settingsMgr *settings.Manager, repositoryRef *promoterv1alpha1.GitRepository, obj metav1.Object) (promoterv1alpha1.GenericScmProvider, error) {
	logger := log.FromContext(ctx)

	var provider promoterv1alpha1.GenericScmProvider
	kind := repositoryRef.Spec.ScmProviderRef.Kind
	switch kind {
	case promoterv1alpha1.ClusterScmProviderKind:
		mode, err := settingsMgr.GetClusterScmProviderMode(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to get ClusterScmProvider mode: %w", err)
		}
		if mode == promoterv1alpha1.FeatureModeDisabled {
			return nil, fmt.Errorf("GitRepository %q references ClusterScmProvider %q, but ClusterScmProvider support is disabled (ControllerConfiguration spec.clusterScmProvider.mode)",
				repositoryRef.Name, repositoryRef.Spec.ScmProviderRef.Name)
		}
		var scmProvider promoterv1alpha1.ClusterScmProvider
		objectKey := client.ObjectKey{
			Name: repositoryRef.Spec.ScmProviderRef.Name,
		}

		err = k8sClient.Get(ctx, objectKey, &scmProvider, &client.GetOptions{})
		if err != nil {
			logger.Error(err, "failed to get ClusterScmProvider", "name", objectKey.Name)
			return nil, fmt.Errorf("failed to get ClusterScmProvider: %w", err)
		}
		provider = &scmProvider
	case promoterv1alpha1.ScmProviderKind:
		var scmProvider promoterv1alpha1.ScmProvider
		objectKey := client.ObjectKey{
			Namespace: obj.GetNamespace(),
			Name:      repositoryRef.Spec.ScmProviderRef.Name,
		}

		err := k8sClient.Get(ctx, objectKey, &scmProvider, &client.GetOptions{})
		if err != nil {
			logger.Error(err, "failed to get ScmProvider", "namespace", obj.GetNamespace(), "name", objectKey.Name)
			return nil, fmt.Errorf("failed to get ScmProvider: %w", err)
		}
		provider = &scmProvider
	default:
		return nil, fmt.Errorf("unsupported ScmProvider kind: %s", kind)
	}

	if (repositoryRef.Spec.GitHub != nil && provider.GetSpec().GitHub == nil) ||
		(repositoryRef.Spec.GitLab != nil && provider.GetSpec().GitLab == nil) ||
		(repositoryRef.Spec.Forgejo != nil && provider.GetSpec().Forgejo == nil) ||
		(repositoryRef.Spec.Gitea != nil && provider.GetSpec().Gitea == nil) ||
		(repositoryRef.Spec.BitbucketCloud != nil && provider.GetSpec().BitbucketCloud == nil) ||
		(repositoryRef.Spec.BitbucketDataCenter != nil && provider.GetSpec().BitbucketDataCenter == nil) ||
		(repositoryRef.Spec.AzureDevOps != nil && provider.GetSpec().AzureDevOps == nil) ||
		(repositoryRef.Spec.Fake != nil && provider.GetSpec().Fake == nil) {
		return nil, errors.New("wrong ScmProvider configured for Repository")
	}

	return provider, nil
}

// GetGitRepositoryFromObjectKey returns the GitRepository for objectKey.
//
//nolint:wrapcheck // trivial client.Get wrapper; callers add context
func GetGitRepositoryFromObjectKey(ctx context.Context, k8sClient client.Client, objectKey client.ObjectKey) (*promoterv1alpha1.GitRepository, error) {
	var gitRepo promoterv1alpha1.GitRepository
	if err := k8sClient.Get(ctx, objectKey, &gitRepo); err != nil {
		return nil, err
	}
	return &gitRepo, nil
}

// getScmProviderAndSecretFromGitRepository returns the ScmProvider and Secret for the given GitRepository.
// Used by GetScmProviderAndSecretFromRepositoryReference and GetScmProviderSecretAndGitRepositoryFromRepositoryReference.
func getScmProviderAndSecretFromGitRepository(ctx context.Context, k8sClient client.Client, settingsMgr *settings.Manager, gitRepo *promoterv1alpha1.GitRepository, obj metav1.Object) (promoterv1alpha1.GenericScmProvider, *v1.Secret, error) {
	logger := log.FromContext(ctx)
	scmProvider, err := GetScmProviderFromGitRepository(ctx, k8sClient, settingsMgr, gitRepo, obj)
	if err != nil {
		return nil, nil, err
	}

	var secretNamespace string
	if scmProvider.GetObjectKind().GroupVersionKind().Kind == promoterv1alpha1.ClusterScmProviderKind {
		secretNamespace = settingsMgr.GetControllerNamespace()
	} else {
		secretNamespace = scmProvider.GetNamespace()
	}

	if scmProvider.GetSpec().SecretRef == nil {
		kind := scmProvider.GetObjectKind().GroupVersionKind().Kind
		if azdo := scmProvider.GetSpec().AzureDevOps; azdo != nil && azdo.WorkloadIdentity != nil {
			// Azure DevOps workload identity authenticates with the controller's identity, not a secret.
			return scmProvider, &v1.Secret{}, nil
		}
		return nil, nil, fmt.Errorf("%s %q has no secretRef", kind, scmProvider.GetName())
	}

	var secret v1.Secret
	objectKey := client.ObjectKey{
		Namespace: secretNamespace,
		Name:      scmProvider.GetSpec().SecretRef.Name,
	}
	err = k8sClient.Get(ctx, objectKey, &secret)
	if err != nil {
		kind := scmProvider.GetObjectKind().GroupVersionKind().Kind
		if k8serrors.IsNotFound(err) {
			logger.Info("Secret not found for "+kind, "namespace", secretNamespace, "name", objectKey.Name)
			return nil, nil, fmt.Errorf("secret from %s not found: %w", kind, err)
		}

		logger.Error(err, "failed to get Secret from "+kind, "namespace", secretNamespace, "name", objectKey.Name)
		return nil, nil, fmt.Errorf("failed to get Secret from %s: %w", kind, err)
	}

	return scmProvider, &secret, nil
}

// GetScmProviderAndSecretFromRepositoryReference retrieves the ScmProvider and its associated Secret from a GitRepository reference.
func GetScmProviderAndSecretFromRepositoryReference(ctx context.Context, k8sClient client.Client, settingsMgr *settings.Manager, repositoryRef promoterv1alpha1.ObjectReference, obj metav1.Object) (promoterv1alpha1.GenericScmProvider, *v1.Secret, error) {
	gitRepo, err := GetGitRepositoryFromObjectKey(ctx, k8sClient, client.ObjectKey{Namespace: obj.GetNamespace(), Name: repositoryRef.Name})
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get GitRepository: %w", err)
	}
	return getScmProviderAndSecretFromGitRepository(ctx, k8sClient, settingsMgr, gitRepo, obj)
}

// GetScmProviderSecretAndGitRepositoryFromRepositoryReference retrieves the ScmProvider, its Secret, and the GitRepository
// from a repository reference in a single GitRepository GET. Use when the GitRepository is also needed (e.g. scm
// that requires repo owner for GitHub installation resolution).
func GetScmProviderSecretAndGitRepositoryFromRepositoryReference(ctx context.Context, k8sClient client.Client, settingsMgr *settings.Manager, repositoryRef promoterv1alpha1.ObjectReference, obj metav1.Object) (promoterv1alpha1.GenericScmProvider, *v1.Secret, *promoterv1alpha1.GitRepository, error) {
	gitRepo, err := GetGitRepositoryFromObjectKey(ctx, k8sClient, client.ObjectKey{Namespace: obj.GetNamespace(), Name: repositoryRef.Name})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to get GitRepository: %w", err)
	}
	scmProvider, secret, err := getScmProviderAndSecretFromGitRepository(ctx, k8sClient, settingsMgr, gitRepo, obj)
	if err != nil {
		return nil, nil, nil, err //nolint:wrapcheck // err is already contextualized by getScmProviderAndSecretFromGitRepository
	}
	return scmProvider, secret, gitRepo, nil
}

// TruncateString truncates a string to a specified length. If the length is less than or equal to 0, it returns an
// empty string.
func TruncateString(str string, length int) string {
	if length <= 0 {
		return ""
	}
	var truncated strings.Builder
	count := 0
	for _, char := range str {
		truncated.WriteRune(char)
		count++
		if count >= length {
			break
		}
	}
	return truncated.String()
}

// TruncateStringFromBeginning truncates from front of string. For example, if the string is "abcdefg" and length is 3,
// it will return "efg". Truncation is by rune so the result is always valid UTF-8.
func TruncateStringFromBeginning(str string, length int) string {
	if length <= 0 {
		return ""
	}
	runes := []rune(str)
	if len(runes) <= length {
		// Return string(runes), not str: decoding replaces invalid UTF-8 with U+FFFD; the
		// original bytes may not be valid UTF-8 (e.g. a lone continuation byte).
		return string(runes)
	}
	return string(runes[len(runes)-length:])
}

var m1 = regexp.MustCompile("[^a-zA-Z0-9]+")

// GetPullRequestName returns a name for the pull request based on the repository owner, repository name, proposed branch, and active branch.
// This combination should make the PR name unique.
func GetPullRequestName(repoOwner, repoName, pcProposedBranch, pcActiveBranch string) string {
	return fmt.Sprintf("%s-%s-%s-%s", repoOwner, repoName, pcProposedBranch, pcActiveBranch)
}

// PullRequestName returns the name of the PullRequest that promotes proposedBranch into activeBranch in
// gitRepo.
//
// The readable stem is the same as before: the sanitized "<owner>-<repo>-<proposed>-<active>". The hash is over
// "<GitRepository name>:<proposed>:<active>" with the branches unsanitized, so names differ whenever the
// GitRepository object or either branch differs, including branches that differ only in punctuation or case.
// ':' cannot appear in any part: GitRepository names are DNS-1123 subdomains, and the ChangeTransferPolicy CRD
// rejects ':' in proposedBranch and activeBranch (git refs cannot contain it either).
func PullRequestName(gitRepo *promoterv1alpha1.GitRepository, proposedBranch, activeBranch string) (string, error) {
	owner, repo, err := pullRequestRepoOwnerName(gitRepo)
	if err != nil {
		return "", err
	}
	stem := kubeSafeStem(GetPullRequestName(owner, repo, proposedBranch, activeBranch))
	return kubeSafeNameWithHash(stem, gitRepo.Name+":"+proposedBranch+":"+activeBranch), nil
}

// LegacyPullRequestName returns the PullRequest name used before PullRequestName, which hashed the sanitized
// "<owner>-<repo>-<proposed>-<active>" and so could give different promotions the same name.
//
// TODO(1.0): remove LegacyPullRequestName once PullRequests created under legacy names no longer need adopting.
func LegacyPullRequestName(gitRepo *promoterv1alpha1.GitRepository, proposedBranch, activeBranch string) (string, error) {
	owner, repo, err := pullRequestRepoOwnerName(gitRepo)
	if err != nil {
		return "", err
	}
	return KubeSafeUniqueName(GetPullRequestName(owner, repo, proposedBranch, activeBranch)), nil
}

// pullRequestRepoOwnerName returns the SCM owner (or namespace or project) and repository name of gitRepo.
func pullRequestRepoOwnerName(gitRepo *promoterv1alpha1.GitRepository) (string, string, error) {
	switch spec := gitRepo.Spec; {
	case spec.GitHub != nil:
		return spec.GitHub.Owner, spec.GitHub.Name, nil
	case spec.GitLab != nil:
		return spec.GitLab.Namespace, spec.GitLab.Name, nil
	case spec.Forgejo != nil:
		return spec.Forgejo.Owner, spec.Forgejo.Name, nil
	case spec.Gitea != nil:
		return spec.Gitea.Owner, spec.Gitea.Name, nil
	case spec.Fake != nil:
		return spec.Fake.Owner, spec.Fake.Name, nil
	case spec.BitbucketCloud != nil:
		return spec.BitbucketCloud.Owner, spec.BitbucketCloud.Name, nil
	case spec.BitbucketDataCenter != nil:
		return spec.BitbucketDataCenter.Project, spec.BitbucketDataCenter.Name, nil
	case spec.AzureDevOps != nil:
		return spec.AzureDevOps.Project, spec.AzureDevOps.Name, nil
	default:
		return "", "", errors.New("unsupported git repository type")
	}
}

// GetChangeTransferPolicyName returns a name for the ChangeTransferPolicy based on the promotion strategy name and environment branch.
func GetChangeTransferPolicyName(promotionStrategyName, environmentBranch string) string {
	return fmt.Sprintf("%s-%s", promotionStrategyName, environmentBranch)
}

// ChangeTransferPolicyNameForEnvironment is the object name the PromotionStrategy controller
// assigns to the ChangeTransferPolicy for one environment branch.
//
// The readable stem is the sanitized "<strategy>-<branch>". The hash is over "<strategy>:<branch>" with the
// branch unsanitized, so names differ whenever the strategy or the branch differs, including names and
// branches that differ only in punctuation or case. ':' cannot appear in either part: PromotionStrategy names
// are DNS-1123 subdomains, and the PromotionStrategy CRD rejects ':' in environment branches.
//
// A ChangeTransferPolicy created before this naming may still be under LegacyChangeTransferPolicyName; the
// PromotionStrategy controller keeps using it until it is idle.
func ChangeTransferPolicyNameForEnvironment(promotionStrategyName, environmentBranch string) string {
	stem := kubeSafeStem(GetChangeTransferPolicyName(promotionStrategyName, environmentBranch))
	return kubeSafeNameWithHash(stem, promotionStrategyName+":"+environmentBranch)
}

// LegacyChangeTransferPolicyName returns the ChangeTransferPolicy name used before
// ChangeTransferPolicyNameForEnvironment, which hashed the sanitized "<strategy>-<branch>" and so could give
// different strategies, or different branches of one strategy, the same name.
//
// TODO(1.0): remove once ChangeTransferPolicies created under legacy names no longer need adopting.
func LegacyChangeTransferPolicyName(promotionStrategyName, environmentBranch string) string {
	return KubeSafeUniqueName(GetChangeTransferPolicyName(promotionStrategyName, environmentBranch))
}

const changeTransferPolicyHistoryNameSuffix = "-history"

// GetChangeTransferPolicyHistoryName returns the name of the ChangeTransferPolicyHistory owned by
// the given ChangeTransferPolicy. CTP and CTPH are 1:1, and ctpName is already a
// KubeSafeUniqueName, so uniqueness is inherited; we only append "-history". If that would exceed
// DNS-1123 subdomain length, the CTP name is truncated from the beginning so the unique hash suffix
// and "-history" are preserved.
func GetChangeTransferPolicyHistoryName(ctpName string) string {
	limit := validation.DNS1123SubdomainMaxLength
	stemBudget := limit - len(changeTransferPolicyHistoryNameSuffix)
	stem := TruncateStringFromBeginning(ctpName, stemBudget)
	for len(stem) > 0 && stem[0] == '-' {
		stem = stem[1:]
	}
	if stem == "" {
		stem = "x"
	}
	return stem + changeTransferPolicyHistoryNameSuffix
}

// KubeSafeUniqueName returns a DNS-1123 subdomain-safe unique name: lowercase, non-alphanumerics become '-',
// then a rune budget is reserved for "-"+FNV hash (hash of the full sanitized string) under DNS1123 max length.
//
// When trimming and truncation leave no usable stem (for example input that is only spaces or punctuation, so
// sanitization is all hyphens), the stem falls back to "x" so the result is still "x-<hash>" instead of "-<hash>",
// which would violate DNS1123 (names must start and end with an alphanumeric character). The same fallback
// applies if the stem would end up empty after TruncateString + TrimRight.
func KubeSafeUniqueName(name string) string {
	s := kubeSafeStem(name)
	return kubeSafeNameWithHash(s, s)
}

// kubeSafeStem lowercases name and replaces each run of non-alphanumeric characters with '-'.
func kubeSafeStem(name string) string {
	return strings.ToLower(m1.ReplaceAllString(name, "-"))
}

// kubeSafeNameWithHash returns "<stem>-<FNV-1a hash of hashInput>", with the stem trimmed and truncated so the
// result is a DNS-1123 subdomain. stem must already be sanitized by kubeSafeStem.
func kubeSafeNameWithHash(stem, hashInput string) string {
	h := fnv.New32a()
	if _, err := h.Write([]byte(hashInput)); err != nil {
		// hash.Hash.Write is documented to never return an error; this panic should never be reached.
		panic(fmt.Sprintf("KubeSafeUniqueName: unexpected error writing to FNV hash: %v", err))
	}
	hash := strconv.FormatUint(uint64(h.Sum32()), 16)
	limit := validation.DNS1123SubdomainMaxLength
	if len(hash)+1 > limit {
		return TruncateString(hash, limit)
	}
	budget := limit - len(hash) - 1 // runes for stem before the final "-<hash>"
	stem = strings.Trim(stem, "-")
	if stem == "" {
		stem = "x"
	}
	stem = TruncateString(stem, budget)
	stem = strings.TrimRight(stem, "-")
	if stem == "" {
		stem = "x"
	}
	return stem + "-" + hash
}

// KubeSafeLabel Creates a safe label buy truncating from the beginning of 'name' to a max of 63 characters. Leading and
// trailing hyphens are removed, since a label value must begin and end with an alphanumeric character.
// We truncate from beginning so that we can keep the unique hash at the end of the name.
func KubeSafeLabel(name string) string {
	if name == "" {
		return ""
	}
	name = m1.ReplaceAllString(name, "-")
	name = TruncateStringFromBeginning(name, 63)
	// A label value must begin and end with an alphanumeric character.
	return strings.Trim(name, "-")
}

// GetEnvironmentByBranch returns the index and the Environment object for a given branch in the PromotionStrategy.
func GetEnvironmentByBranch(promotionStrategy *promoterv1alpha1.PromotionStrategy, branch string) (int, *promoterv1alpha1.Environment) {
	for i, environment := range promotionStrategy.Spec.Environments {
		if environment.Branch == branch {
			return i, &environment
		}
	}
	return -1, nil
}

// UpsertChangeTransferPolicyList adds or updates a list of ChangeTransferPolicies in the slice.
func UpsertChangeTransferPolicyList(slice []promoterv1alpha1.ChangeTransferPolicy, insertList ...[]promoterv1alpha1.ChangeTransferPolicy) []promoterv1alpha1.ChangeTransferPolicy {
	for _, policies := range insertList {
		for _, p := range policies {
			slice = UpsertChangeTransferPolicy(slice, p)
		}
	}
	return slice
}

// UpsertChangeTransferPolicy adds or updates a ChangeTransferPolicy in the slice, keyed by namespace and name.
// The callers merge cluster-wide lookups (a CommitStatus gates policies in any namespace), so two policies
// that share a name across namespaces are distinct entries, not one.
func UpsertChangeTransferPolicy(policies []promoterv1alpha1.ChangeTransferPolicy, policy promoterv1alpha1.ChangeTransferPolicy) []promoterv1alpha1.ChangeTransferPolicy {
	if len(policies) == 0 {
		policies = append(policies, policy)
		return policies
	}
	for index, ele := range policies {
		if ele.Namespace == policy.Namespace && ele.Name == policy.Name {
			return slices.Replace(policies, index, index+1, policy)
		}
	}
	return append(policies, policy)
}

// AreCommitStatusesPassing checks if all commit statuses in the provided slice are in the success phase.
func AreCommitStatusesPassing(commitStatuses []promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase) bool {
	for _, status := range commitStatuses {
		if status.Phase != string(promoterv1alpha1.CommitPhaseSuccess) {
			return false
		}
	}
	return true
}

// PromoterResource is implemented by Promoter CRs reconciled through HandleReconciliationResult.
// It combines status condition updates, observedGeneration stamping, and status.instanceID mirroring.
type PromoterResource interface {
	client.Object
	GetConditions() *[]metav1.Condition
	SetObservedGeneration(generation int64)
	SetStatusInstanceID(*string)
}

// RemoveReadyCondition removes the Ready condition from obj's status conditions and returns a deep
// copy of the removed condition, or nil if none was present. Controllers call this at the top of
// Reconcile (instead of meta.RemoveStatusCondition) so stale conditions from a previous reconcile
// don't bleed into this one, and pass the returned condition to HandleReconciliationResult so it
// can emit an event only when the Ready condition actually transitions.
func RemoveReadyCondition(obj PromoterResource) *metav1.Condition {
	conditions := obj.GetConditions()
	prev := meta.FindStatusCondition(*conditions, string(promoterConditions.Ready))
	if prev != nil {
		prev = prev.DeepCopy()
	}
	meta.RemoveStatusCondition(conditions, string(promoterConditions.Ready))
	return prev
}

// withPreservedTransitionTime returns current with previous's lastTransitionTime when the Ready status did
// not change, so the timestamp records the last transition rather than the last reconcile. A nil or
// zero-timed previous condition leaves current untouched.
func withPreservedTransitionTime(current metav1.Condition, previous *metav1.Condition) *metav1.Condition {
	if previous != nil && previous.Status == current.Status && !previous.LastTransitionTime.IsZero() {
		current.LastTransitionTime = previous.LastTransitionTime
	}
	return &current
}

// setReadyCondition replaces the Ready condition with cond exactly as given. meta.SetStatusCondition keeps
// an existing entry's lastTransitionTime when the status matches, which would discard the time chosen by
// withPreservedTransitionTime whenever a caller such as InheritNotReadyConditionFromObjects already set a
// Ready condition during this reconcile.
func setReadyCondition(conditions *[]metav1.Condition, cond metav1.Condition) {
	meta.RemoveStatusCondition(conditions, string(promoterConditions.Ready))
	meta.SetStatusCondition(conditions, cond)
}

// readyConditionTransitioned reports whether the Ready condition changed status or reason compared
// to the previous reconcile's condition. Message-only changes are not transitions: failure messages
// often vary per attempt (timestamps, retry counts), and treating them as transitions would re-emit
// an event on every reconcile.
func readyConditionTransitioned(prev, current *metav1.Condition) bool {
	return prev == nil || prev.Status != current.Status || prev.Reason != current.Reason
}

// HandleReconciliationResult handles reconciliation results for any object with status conditions.
// It applies the object's status subresource via Server-Side Apply under the provided
// fieldOwner with ForceOwnership. If the full-status apply is rejected (e.g. by an
// OpenAPI schema or CEL validation rule on some status field), a second SSA patch that
// populates only status.conditions is attempted under a DISTINCT fallback FieldOwner
// (fieldOwner + "-fallback"). Using a separate owner is deliberate: SSA deletes fields
// that a manager previously owned but dropped from a new apply body, so reusing the
// main fieldOwner for a conditions-only patch would wipe every other status field
// (status.proposed, status.active, status.history, ...). The fallback owner only ever
// declares status.conditions, so the main owner's fields stay untouched. On the next
// successful full reconcile the main owner reclaims conditions via ForceOwnership.
//
// The fallback patch also deliberately OMITS status.observedGeneration. The stored
// top-level value stays pinned to the last successful full apply so consumers can
// detect that the persisted status body is stale; the Ready condition's own
// ObservedGeneration field records the generation the controller attempted to
// reconcile, so users still see which generation produced the failure message.
//
// If result is non-nil and this function sets an error (e.g. status apply failed), it
// clears any Requeue/RequeueAfter in *result so the caller does not return both a
// requeue and an error.
//
// previousReady points at the Ready condition captured by RemoveReadyCondition at the top of
// Reconcile (a pointer-to-pointer because this function is deferred before the capture happens,
// same idiom as result and err). Ready-condition events are emitted only when the condition
// transitions relative to *previousReady; pass nil to always emit (e.g. when no previous
// condition is available).
//
//nolint:revive // argument-limit: the trailing previousReady pointer mirrors result/err; folding the late-bound pointers into a struct would obscure the defer idiom at every call site.
func HandleReconciliationResult(
	ctx context.Context,
	startTime time.Time,
	obj PromoterResource,
	c client.Client,
	recorder events.EventRecorder,
	fieldOwner string,
	result *reconcile.Result,
	err *error,
	previousReady **metav1.Condition,
) {
	// Recover from any panic and convert it to an error.
	// This function is always called as a defer from the Reconcile function, which means recover() will work correctly here.
	//nolint:revive // False positive: recover() works in a deferred function, and this function is always deferred by callers
	if r := recover(); r != nil {
		logger := log.FromContext(ctx)
		logger.Error(nil, "recovered from panic in reconciliation", "panic", r, "trace", string(debug.Stack()))
		*err = fmt.Errorf("panic in reconciliation: %v", r)
		if result != nil {
			*result = reconcile.Result{}
		}
	}

	logger := log.FromContext(ctx)

	logger.Info(fmt.Sprintf("Reconciling %s End", obj.GetObjectKind().GroupVersionKind().Kind), "duration", time.Since(startTime))
	if obj.GetName() == "" && obj.GetNamespace() == "" {
		// This happens when the Get in the Reconcile function returns "not found." It's expected and safe to skip.
		logger.V(4).Info(obj.GetObjectKind().GroupVersionKind().Kind + " not found, skipping reconciliation")
		return
	}

	conditions := obj.GetConditions() // GetConditions() is guaranteed to be non-nil for our CRDs.
	// Controllers are expected to call RemoveReadyCondition at the top of Reconcile so
	// stale conditions from a previous reconcile don't bleed into this one. If
	// FindStatusCondition still returns non-nil here, the reconciler deliberately set a
	// Ready state during this reconcile (e.g. via InheritNotReadyConditionFromObjects)
	// and we preserve it.
	readyCondition := meta.FindStatusCondition(*conditions, string(promoterConditions.Ready))
	if readyCondition == nil {
		// If the condition hasn't already been set by the caller, assume success.
		readyCondition = &metav1.Condition{
			Type:               string(promoterConditions.Ready),
			Status:             metav1.ConditionTrue,
			Reason:             string(promoterConditions.ReconciliationSuccess),
			Message:            "Reconciliation successful",
			ObservedGeneration: obj.GetGeneration(),
			LastTransitionTime: metav1.NewTime(time.Now()),
		}
	}

	// Set the Ready condition based on reconciliation result
	if *err != nil {
		readyCondition = &metav1.Condition{
			Type:               string(promoterConditions.Ready),
			Status:             metav1.ConditionFalse,
			Reason:             string(promoterConditions.ReconciliationError),
			Message:            fmt.Sprintf("Reconciliation failed: %v", *err),
			ObservedGeneration: obj.GetGeneration(),
		}
	}

	var prevReadyCondition *metav1.Condition
	if previousReady != nil {
		prevReadyCondition = *previousReady
	}
	// RemoveReadyCondition cleared the previous condition at the top of the reconcile, so
	// meta.SetStatusCondition cannot carry its lastTransitionTime forward on its own; left alone, every
	// reconcile stamps the current time, and a status write that changes nothing else still bumps the
	// resourceVersion and wakes every watcher of this object.
	readyCondition = withPreservedTransitionTime(*readyCondition, prevReadyCondition)
	setReadyCondition(conditions, *readyCondition)

	// Ready-condition events are emitted only when the condition transitions relative to the
	// previous reconcile's condition (captured by RemoveReadyCondition); emitting on every
	// reconcile floods the event stream and buries domain events. A persistently failing
	// resource emits one Warning on the True->False transition; the evolving failure message
	// stays visible on the Ready condition itself. Conflict errors (from Update calls
	// elsewhere in the reconcile flow) are expected and transient, so never emit for those;
	// the retry will emit the event if the condition persists.
	//
	// Emission is deferred until this function settles on the final outcome: the fallback
	// path below can rewrite the Ready condition to ReconciliationError after a failed full
	// apply, and the event must describe what was actually persisted, not what the reconcile
	// computed in memory. persistedReady is set only on the paths where a status patch
	// succeeded; when nothing was persisted (object deleted, both applies failed) no event is
	// emitted and the next reconcile, still seeing the old persisted condition, retries.
	var persistedReady *metav1.Condition
	defer func() {
		if persistedReady == nil {
			return
		}
		if *err != nil && k8serrors.IsConflict(*err) {
			return
		}
		if !readyConditionTransitioned(prevReadyCondition, persistedReady) {
			return
		}
		eventType := "Normal"
		if persistedReady.Status == metav1.ConditionFalse {
			eventType = "Warning"
		}
		recorder.Eventf(obj, nil, eventType, persistedReady.Reason, "Reconciling", persistedReady.Message)
	}()

	// Stamp status.instanceID on every reconcile attempt so consumers can see which controller
	// instance is actively reconciling this resource, including when Ready=False.
	obj.SetStatusInstanceID(settings.ControllerInstanceID())
	// Stamp status.observedGeneration before building the apply configuration so the SSA
	// patch records which spec generation produced this status. SSA with ForceOwnership
	// has no optimistic-concurrency guard, so observedGeneration is the only signal a
	// consumer can use to tell whether a status reflects the current spec.
	obj.SetObservedGeneration(obj.GetGeneration())

	// Build the full status apply configuration and SSA-patch the status subresource.
	// This function should be the only place status is written for reconciled resources.
	fullCfg, buildErr := statusApplyConfig(obj, false)
	if buildErr != nil {
		if *err == nil {
			*err = fmt.Errorf("failed to build status apply configuration: %w", buildErr)
		} else {
			//nolint:errorlint // The initial error is intentionally quoted instead of wrapped for clarity.
			*err = fmt.Errorf("failed to build status apply configuration with error %q: %w", *err, buildErr)
		}
		if result != nil {
			*result = reconcile.Result{}
		}
		return
	}

	patchErr := c.Status().Patch(ctx, obj, ApplyPatch{ApplyConfig: fullCfg},
		client.FieldOwner(fieldOwner), client.ForceOwnership)
	if patchErr == nil {
		persistedReady = readyCondition
		return
	}

	// Object was deleted concurrently; nothing to write.
	if k8serrors.IsNotFound(patchErr) {
		logger.V(4).Info("status apply skipped, object no longer exists", "error", patchErr)
		return
	}

	// Full status apply failed. Try a fallback that applies only status.conditions so the
	// Ready condition explaining the failure still lands on the object. SSA on /status is
	// atomic, so a validation rejection (OpenAPI or CEL) on any other status field loses
	// the Ready condition we just set in memory.
	//
	// The fallback uses a DISTINCT FieldOwner so it only claims ownership of
	// status.conditions. Under SSA, when a manager re-applies and drops fields it
	// previously owned, those fields are deleted from the live object unless another
	// manager owns them. If we used the same FieldOwner here, this conditions-only patch
	// would wipe status.proposed, status.active, status.history, etc. — a severe UX
	// regression. Using a separate owner leaves those fields untouched under the main
	// owner until the next successful full apply reclaims conditions via ForceOwnership.
	//
	// Also note: this patch deliberately does NOT include status.observedGeneration.
	// Keeping the stored top-level observedGeneration pinned to the last successful
	// reconcile is the canonical "status is stale" signal; the Ready condition's own
	// ObservedGeneration field records the generation that was attempted.
	fallbackFieldOwner := fieldOwner + "-fallback"
	logger.V(4).Info("full status apply failed, attempting conditions-only apply",
		"error", patchErr, "fallbackFieldOwner", fallbackFieldOwner)

	// Rewrite the in-memory Ready condition to describe the apply failure. If the
	// reconcile already produced an error, we keep that as the primary cause; otherwise
	// the status apply failure is the cause.
	fallbackCondition := metav1.Condition{
		Type:               string(promoterConditions.Ready),
		Status:             metav1.ConditionFalse,
		Reason:             string(promoterConditions.ReconciliationError),
		ObservedGeneration: obj.GetGeneration(),
	}
	if *err != nil {
		fallbackCondition.Message = fmt.Sprintf("Reconciliation failed: %s", *err)
	} else {
		fallbackCondition.Message = fmt.Sprintf("Reconciliation succeeded but failed to apply status: %s", patchErr)
	}
	fallbackCondition = *withPreservedTransitionTime(fallbackCondition, prevReadyCondition)
	setReadyCondition(conditions, fallbackCondition)

	condCfg, buildErr := statusApplyConfig(obj, true)
	if buildErr != nil {
		if *err == nil {
			*err = fmt.Errorf("failed to apply status (%w), and building conditions-only apply configuration also failed: %w", patchErr, buildErr)
		} else {
			//nolint:errorlint // The initial error is intentionally quoted instead of wrapped for clarity.
			*err = fmt.Errorf("failed to apply status with error condition regarding error %q (%w), and building conditions-only apply configuration also failed: %w", *err, patchErr, buildErr)
		}
		if result != nil {
			*result = reconcile.Result{}
		}
		return
	}

	//nolint:forcetypeassert // Type assertion is guaranteed to succeed for all CRDs in this codebase.
	fallbackObj := obj.DeepCopyObject().(PromoterResource)
	fallbackErr := c.Status().Patch(ctx, fallbackObj, ApplyPatch{ApplyConfig: condCfg},
		client.FieldOwner(fallbackFieldOwner), client.ForceOwnership)
	if fallbackErr != nil {
		if k8serrors.IsNotFound(fallbackErr) {
			logger.V(4).Info("conditions-only status apply skipped, object no longer exists", "error", fallbackErr)
			return
		}
		// Fallback also failed, report both errors
		if *err == nil {
			*err = fmt.Errorf("failed to apply status (original error: %w), and applying only the Ready condition also failed: %w", patchErr, fallbackErr)
		} else {
			//nolint:errorlint // The initial error is intentionally quoted instead of wrapped for clarity.
			*err = fmt.Errorf("failed to apply status with error condition regarding error %q (original status apply error: %w), and applying only the Ready condition also failed: %w", *err, patchErr, fallbackErr)
		}
		if result != nil {
			*result = reconcile.Result{}
		}
		return
	}

	// Fallback succeeded, but report the original status apply failure
	persistedReady = &fallbackCondition
	logger.Info("Successfully applied only the Ready condition after full status apply failed")
	if *err == nil {
		*err = fmt.Errorf("failed to apply full status (but applying only the Ready condition succeeded): %w", patchErr)
	} else {
		//nolint:errorlint // The initial error is intentionally quoted instead of wrapped for clarity.
		*err = fmt.Errorf("failed to apply status with error condition regarding error %q (but applying only the Ready condition succeeded): %w", *err, patchErr)
	}
	if result != nil {
		*result = reconcile.Result{}
	}
}

// InheritNotReadyConditionFromObjects sets the Ready condition of the parent to False if any of the child objects are not ready.
// This will override any existing Ready condition on the parent.
//
// All child objects must be non-nil.
func InheritNotReadyConditionFromObjects[T PromoterResource](parent PromoterResource, notReadyReason promoterConditions.CommonReason, childObjs ...T) {
	// This function does not nil-check the result of GetConditions() for either the parent or child objects. This is
	// because all our CRDs have non-nilable status.conditions fields. The return value of GetConditions() is a pointer
	// only to facilitate mutations on the referenced slice.
	// If we ever make status.conditions nilable, we will need to add nil checks here.

	condition := metav1.Condition{
		Type:               string(promoterConditions.Ready),
		Status:             metav1.ConditionUnknown,
		Reason:             string(notReadyReason),
		ObservedGeneration: parent.GetGeneration(),
		LastTransitionTime: metav1.NewTime(time.Now()),
	}

	// We always take the first non-ready condition we find. So sort the child objects by name to get more consistent
	// results. We sort a copy of the slice to avoid mutating the caller's slice.
	sortedChildObjs := slices.Clone(childObjs)
	slices.SortFunc(sortedChildObjs, func(a, b T) int {
		return strings.Compare(a.GetName(), b.GetName())
	})

	for _, childObj := range sortedChildObjs {
		childObjKind := childObj.GetObjectKind().GroupVersionKind().Kind
		childObjReady := meta.FindStatusCondition(*childObj.GetConditions(), string(promoterConditions.Ready))

		if childObjReady == nil {
			condition.Message = fmt.Sprintf("%s %q Ready condition is missing", childObjKind, childObj.GetName())
			meta.SetStatusCondition(parent.GetConditions(), condition)
			return
		}
		if childObjReady.ObservedGeneration != childObj.GetGeneration() {
			condition.Message = fmt.Sprintf("%s %q Ready condition is not up to date", childObjKind, childObj.GetName())
			meta.SetStatusCondition(parent.GetConditions(), condition)
			return
		}
		if childObjReady.Status != metav1.ConditionTrue {
			condition.Message = fmt.Sprintf("%s %q is not Ready because %q: %s", childObjKind, childObj.GetName(), childObjReady.Reason, childObjReady.Message)
			condition.Status = childObjReady.Status // Could be False or Unknown, inherit the child's status.
			meta.SetStatusCondition(parent.GetConditions(), condition)
			return
		}
	}
}
