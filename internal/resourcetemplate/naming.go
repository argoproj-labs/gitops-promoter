// Package resourcetemplate implements the template machinery behind KubernetesResourceCommitStatus:
// parsing of spec.template, evaluation of its ${ } CEL expressions, naming of the created resources, and
// evaluation of the phase expression against the live resource.
package resourcetemplate

import (
	"fmt"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

// CheckCreatableKind reports why a gate cannot create gvk: the cluster does not serve it, or it is cluster-scoped.
// Gates create resources in their own namespace, so only namespaced kinds qualify. Whether the controller is
// allowed to manage the kind there is decided by RBAC, not here.
func CheckCreatableKind(mapper meta.RESTMapper, gvk schema.GroupVersionKind) error {
	mapping, err := mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
	if meta.IsNoMatchError(err) {
		return fmt.Errorf("the cluster does not serve kind %s", gvk)
	}
	if err != nil {
		return fmt.Errorf("failed to look up kind %s: %w", gvk, err)
	}
	if mapping.Scope.Name() != meta.RESTScopeNameNamespace {
		return fmt.Errorf("kind %s is cluster-scoped; gates can only create namespaced kinds", gvk)
	}
	return nil
}

// ResourceNameMaxLength bounds the names of created resources. Kinds such as batch/v1 Job copy their name into
// a label value (batch.kubernetes.io/job-name), so names must fit a DNS-1123 label.
const ResourceNameMaxLength = validation.DNS1123LabelMaxLength

// PerShaResourceName returns the name of the resource created for gate, branch, and sha in PerSha mode.
// The full SHA participates in the hash so names for different SHAs never collide after truncation.
func PerShaResourceName(gateName, branch, sha string) string {
	return utils.KubeSafeUniqueNameWithMaxLength(gateName+"-"+branch+"-"+sha, ResourceNameMaxLength)
}

// InPlaceResourceName returns the name of the single resource maintained for gate and branch in InPlace mode.
func InPlaceResourceName(gateName, branch string) string {
	return utils.KubeSafeUniqueNameWithMaxLength(gateName+"-"+branch, ResourceNameMaxLength)
}
