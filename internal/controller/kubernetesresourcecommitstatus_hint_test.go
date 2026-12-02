/*
Copyright 2026.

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

package controller

import (
	"errors"
	"strings"
	"testing"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func TestWithRBACHint(t *testing.T) {
	t.Parallel()
	jobGVK := schema.GroupVersionKind{Group: "batch", Version: "v1", Kind: "Job"}
	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(jobGVK, meta.RESTScopeNamespace)
	r := &KubernetesResourceCommitStatusReconciler{
		ControllerNamespace: "promoter-system", ResourceServiceAccount: "promoter-gate-resources", mapper: mapper,
	}
	forbidden := func(message string) error {
		return k8serrors.NewForbidden(schema.GroupResource{Group: "batch", Resource: "jobs"}, "", errors.New(message))
	}

	tests := map[string]struct {
		err      error
		contains []string
		excludes []string
	}{
		"missing access to the kind names the ServiceAccount and the grant": {
			err: forbidden(`User "system:serviceaccount:promoter-system:promoter-gate-resources" cannot create resource "jobs"`),
			contains: []string{
				`Grant ServiceAccount "promoter-gate-resources" in namespace "promoter-system"`,
				`on "jobs" (API group "batch")`, `RoleBinding in namespace "team-a"`,
			},
		},
		"a controller that may not impersonate points at the installation, not the namespace": {
			err: forbidden(`User "system:serviceaccount:promoter-system:promoter-controller-manager" cannot impersonate resource "serviceaccounts"`),
			contains: []string{
				"is not allowed to impersonate", "the installation is missing the Role and RoleBinding",
			},
			excludes: []string{`RoleBinding in namespace "team-a"`},
		},
		"an admission denial is not an RBAC problem": {
			err:      forbidden(`admission webhook "policy.example.com" denied the request: no`),
			excludes: []string{"Grant ServiceAccount"},
		},
		"other errors pass through": {
			err:      errors.New("connection refused"),
			excludes: []string{"Grant ServiceAccount"},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got := r.withRBACHint(tc.err, jobGVK, "team-a").Error()
			for _, want := range tc.contains {
				if !strings.Contains(got, want) {
					t.Errorf("expected %q in %q", want, got)
				}
			}
			for _, unwanted := range tc.excludes {
				if strings.Contains(got, unwanted) {
					t.Errorf("did not expect %q in %q", unwanted, got)
				}
			}
		})
	}
}
