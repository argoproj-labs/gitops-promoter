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
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/argoproj-labs/gitops-promoter/internal/git"
)

var _ = Describe("requeueWhileHistoryNoteBusy", func() {
	It("turns a busy history note write into a short requeue with no error", func() {
		result := ctrl.Result{}
		err := fmt.Errorf("failed to handle PR finalizer removal: %w", fmt.Errorf("write note: %w", git.ErrHistoryNoteBusy))

		requeueWhileHistoryNoteBusy(context.Background(), &result, &err)

		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeNumerically(">=", historyNoteBusyRequeue))
		Expect(result.RequeueAfter).To(BeNumerically("<=", 2*historyNoteBusyRequeue))
	})

	It("leaves other errors and successful results alone", func() {
		other := errors.New("push rejected")
		result := ctrl.Result{RequeueAfter: time.Minute}
		err := other
		requeueWhileHistoryNoteBusy(context.Background(), &result, &err)
		Expect(err).To(BeIdenticalTo(other))
		Expect(result).To(Equal(ctrl.Result{RequeueAfter: time.Minute}))

		err = nil
		requeueWhileHistoryNoteBusy(context.Background(), &result, &err)
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(ctrl.Result{RequeueAfter: time.Minute}))
	})
})
