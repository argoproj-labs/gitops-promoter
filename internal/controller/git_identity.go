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

package controller

import (
	"context"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/log"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/git"
)

// Git identities name each owner's private refs in a repository's shared clone (see the internal/git
// package documentation). Each starts with the owner's kind: without it, a ChangeTransferPolicy named
// foo-history and the ChangeTransferPolicyHistory of foo, both namespace/name strings, could share refs.

func changeTransferPolicyGitIdentity(ctp *promoterv1alpha1.ChangeTransferPolicy) string {
	return "ChangeTransferPolicy/" + ctp.Namespace + "/" + ctp.Name
}

func changeTransferPolicyHistoryGitIdentity(ctph *promoterv1alpha1.ChangeTransferPolicyHistory) string {
	return "ChangeTransferPolicyHistory/" + ctph.Namespace + "/" + ctph.Name
}

func restoreGitIdentity(rc *promoterv1alpha1.RestoreActiveCommit) string {
	return "RestoreActiveCommit/" + rc.Namespace + "/" + rc.Name
}

// releaseGitRefsTimeout bounds ReleaseRefs when it runs after a reconcile, whose own context may
// already be done.
const releaseGitRefsTimeout = 30 * time.Second

// releaseGitRefs deletes a short-lived identity's refs from the shared clone and logs a failure. It
// runs even when the reconcile's context was canceled, so a failed or timed-out reconcile does not
// leave its refs behind.
func releaseGitRefs(ctx context.Context, gitOperations *git.EnvironmentOperations, msg string) {
	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseGitRefsTimeout)
	defer cancel()
	if err := gitOperations.ReleaseRefs(releaseCtx); err != nil {
		log.FromContext(ctx).Error(err, msg)
	}
}
