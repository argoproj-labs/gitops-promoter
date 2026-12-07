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
	"errors"
	"time"

	"k8s.io/apimachinery/pkg/util/wait"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/argoproj-labs/gitops-promoter/internal/git"
)

// historyNoteBusyRequeue is the base delay before a reconcile that found another history note write to the
// same repository in progress runs again. A write is one fetch, add and push, so the writer ahead of it has
// normally finished. The delay is jittered up to twice this, so the waiting reconciles do not all return at once.
const historyNoteBusyRequeue = time.Second

// requeueWhileHistoryNoteBusy turns a reconcile that stopped on git.ErrHistoryNoteBusy into a short requeue
// instead of a failure. The reconcile wrote nothing, and trying again shortly is the expected outcome, so it
// returns no error: the object does not go Ready=False, and the rate limiter's backoff does not start.
//
// Defer it after utils.HandleReconciliationResult, so that it runs first and that function sees the
// rewritten result.
func requeueWhileHistoryNoteBusy(ctx context.Context, result *ctrl.Result, err *error) {
	busy := *err
	if busy == nil || !errors.Is(busy, git.ErrHistoryNoteBusy) {
		return
	}
	log.FromContext(ctx).V(4).Info("Another history note write to the repository is in progress, requeuing", "reason", busy)
	*result = ctrl.Result{RequeueAfter: wait.Jitter(historyNoteBusyRequeue, 1.0)}
	*err = nil
}
