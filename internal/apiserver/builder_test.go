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

package apiserver

import (
	"context"
	"encoding/json"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/controller"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

const (
	testNamespace = "test-ns"
	testPSName    = "my-ps"
	testPSUID     = types.UID("11111111-1111-1111-1111-111111111111")
	testSecretVal = "SUPER-SECRET-TOKEN"
)

func objectMeta(name string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Name: name, Namespace: testNamespace}
}

func psLabeledMeta(name string) metav1.ObjectMeta {
	m := objectMeta(name)
	m.Labels = map[string]string{promoterv1alpha1.PromotionStrategyLabel: testPSName}
	return m
}

// newFakeClientBuilder returns a fake client builder with gate promotionStrategyRef field indexes.
func newFakeClientBuilder() *fake.ClientBuilder {
	b := fake.NewClientBuilder().WithScheme(utils.GetScheme())
	for _, obj := range controller.GateCommitStatusKinds() {
		b = b.WithIndex(obj, controller.PromotionStrategyRefField, controller.PromotionStrategyRefIndexValues)
	}
	return b
}

// newFakeReader builds a fake controller-runtime read client over the promoter scheme.
func newFakeReader(objs ...client.Object) client.Reader {
	return newFakeClientBuilder().WithObjects(objs...).Build()
}

// seedObjects returns a representative PromotionStrategy and all of its related
// resources, including a Secret that must NEVER end up in the bundle.
func seedObjects() []client.Object {
	ps := &promoterv1alpha1.PromotionStrategy{
		Name:      testPSName,
		Namespace: testNamespace,
		UID:       testPSUID,
		ManagedFields: []metav1.ManagedFieldsEntry{
			{Manager: "controller", Operation: metav1.ManagedFieldsOperationUpdate, APIVersion: "promoter.argoproj.io/v1alpha1", FieldsType: "FieldsV1"},
		},
		Annotations: map[string]string{
			lastAppliedAnnotation: "{\"should\":\"be stripped\"}",
			"keep-me":             "yes",
		},
		Spec: promoterv1alpha1.PromotionStrategySpec{
			RepositoryReference:  promoterv1alpha1.ObjectReference{Name: "my-repo"},
			OrderCommitStatusRef: testOrderCommitStatusRef("my-dscs"),
			Environments:         []promoterv1alpha1.Environment{{Branch: "environment/dev"}},
		},
		Status: promoterv1alpha1.PromotionStrategyStatus{
			Environments: []promoterv1alpha1.EnvironmentStatus{
				{
					Branch:   "environment/dev",
					Active:   promoterv1alpha1.CommitBranchState{Dry: promoterv1alpha1.CommitShaState{Sha: "aaaaaaa"}},
					Proposed: promoterv1alpha1.CommitBranchState{Dry: promoterv1alpha1.CommitShaState{Sha: "aaaaaaa"}},
				},
			},
		},
	}

	return []client.Object{
		ps,
		&promoterv1alpha1.ChangeTransferPolicy{
			ObjectMeta: psLabeledMeta("dev-ctp"),
			Spec:       promoterv1alpha1.ChangeTransferPolicySpec{ActiveBranch: "environment/dev"},
		},
		&promoterv1alpha1.ChangeTransferPolicyHistory{
			ObjectMeta: psLabeledMeta("dev-ctph"),
			Spec:       promoterv1alpha1.ChangeTransferPolicyHistorySpec{ActiveBranch: "environment/dev"},
		},
		&promoterv1alpha1.RestoreActiveCommit{
			ObjectMeta: objectMeta("dev-revert"),
			Spec: promoterv1alpha1.RestoreActiveCommitSpec{
				PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: testPSName},
				Branch:               "environment/dev",
				Sha:                  "abcdef1234567890abcdef1234567890abcdef12",
			},
		},
		// A RestoreActiveCommit for a different PromotionStrategy; must be excluded.
		&promoterv1alpha1.RestoreActiveCommit{
			ObjectMeta: objectMeta("other-revert"),
			Spec: promoterv1alpha1.RestoreActiveCommitSpec{
				PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: "other-ps"},
				Branch:               "environment/dev",
				Sha:                  "abcdef1234567890abcdef1234567890abcdef12",
			},
		},
		&promoterv1alpha1.PullRequest{ObjectMeta: psLabeledMeta("dev-pr")},
		&promoterv1alpha1.CommitStatus{ObjectMeta: psLabeledMeta("dev-cs")},
		// Managers that reference the PS by spec.promotionStrategyRef.name.
		&promoterv1alpha1.ArgoCDCommitStatus{
			ObjectMeta: objectMeta("argo-1"),
			Spec:       promoterv1alpha1.ArgoCDCommitStatusSpec{PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: testPSName}},
		},
		// A manager referencing a DIFFERENT PS; must be excluded.
		&promoterv1alpha1.ArgoCDCommitStatus{
			ObjectMeta: objectMeta("argo-other"),
			Spec:       promoterv1alpha1.ArgoCDCommitStatusSpec{PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: "other-ps"}},
		},
		&promoterv1alpha1.GitCommitStatus{
			ObjectMeta: objectMeta("git-1"),
			Spec:       promoterv1alpha1.GitCommitStatusSpec{PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: testPSName}},
		},
		&promoterv1alpha1.TimedCommitStatus{
			ObjectMeta: objectMeta("timed-1"),
			Spec:       promoterv1alpha1.TimedCommitStatusSpec{PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: testPSName}},
		},
		&promoterv1alpha1.WebRequestCommitStatus{
			ObjectMeta: objectMeta("web-1"),
			Spec:       promoterv1alpha1.WebRequestCommitStatusSpec{PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: testPSName}},
		},
		&promoterv1alpha1.ScheduledCommitStatus{
			ObjectMeta: objectMeta("scheduled-1"),
			Spec:       promoterv1alpha1.ScheduledCommitStatusSpec{PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: testPSName}},
		},
		&promoterv1alpha1.GitRepository{
			ObjectMeta: objectMeta("my-repo"),
			Spec: promoterv1alpha1.GitRepositorySpec{
				ScmProviderRef: promoterv1alpha1.ScmProviderObjectReference{Kind: "ScmProvider", Name: "my-scm"},
			},
		},
		&promoterv1alpha1.ScmProvider{
			ObjectMeta: objectMeta("my-scm"),
			Spec: promoterv1alpha1.ScmProviderSpec{
				SecretRef: &corev1.LocalObjectReference{Name: "my-secret"},
			},
		},
		&corev1.Secret{
			ObjectMeta: objectMeta("my-secret"),
			Data:       map[string][]byte{"token": []byte(testSecretVal)},
		},
	}
}

var _ = Describe("BuildBundle", func() {
	It("assembles a bundle joining all related resources without any Secret", func() {
		reader := newFakeReader(seedObjects()...)

		bundle, err := buildBundle(context.Background(), reader, testNamespace, testPSName, "42", true)
		Expect(err).NotTo(HaveOccurred())
		Expect(bundle).NotTo(BeNil())

		Expect(bundle.Name).To(Equal(testPSName))
		Expect(bundle.Namespace).To(Equal(testNamespace))
		Expect(bundle.ResourceVersion).To(Equal("42"))
		Expect(bundle.PromotionStrategy.Name).To(Equal(testPSName))

		By("assigning the details object its own UID, distinct from the PromotionStrategy")
		Expect(bundle.UID).NotTo(BeEmpty())
		Expect(bundle.UID).NotTo(Equal(testPSUID))
		Expect(bundle.UID).To(Equal(detailsUID(testPSUID)), "details UID must be deterministic")

		By("setting an owner reference to the source PromotionStrategy")
		Expect(bundle.OwnerReferences).To(HaveLen(1))
		Expect(bundle.OwnerReferences[0].APIVersion).To(Equal("promoter.argoproj.io/v1alpha1"))
		Expect(bundle.OwnerReferences[0].Kind).To(Equal("PromotionStrategy"))
		Expect(bundle.OwnerReferences[0].Name).To(Equal(testPSName))
		Expect(bundle.OwnerReferences[0].UID).To(Equal(testPSUID))

		By("selecting label-owned children")
		Expect(bundle.ChangeTransferPolicies).To(HaveLen(1))
		Expect(bundle.ChangeTransferPolicyHistories).To(HaveLen(1))
		Expect(bundle.ChangeTransferPolicyHistories[0].Name).To(Equal("dev-ctph"))
		Expect(bundle.PullRequests).To(HaveLen(1))
		Expect(bundle.CommitStatuses).To(HaveLen(1))

		By("selecting RestoreActiveCommits by the PromotionStrategy they name")
		Expect(bundle.RestoreActiveCommits).To(HaveLen(1))
		Expect(bundle.RestoreActiveCommits[0].Name).To(Equal("dev-revert"))

		By("filtering managers by promotionStrategyRef.name")
		Expect(bundle.ArgoCDCommitStatuses).To(HaveLen(1))
		Expect(bundle.ArgoCDCommitStatuses[0].Name).To(Equal("argo-1"))
		Expect(bundle.GitCommitStatuses).To(HaveLen(1))
		Expect(bundle.TimedCommitStatuses).To(HaveLen(1))
		Expect(bundle.WebRequestCommitStatuses).To(HaveLen(1))
		Expect(bundle.ScheduledCommitStatuses).To(HaveLen(1))
		Expect(bundle.ScheduledCommitStatuses[0].Name).To(Equal("scheduled-1"))

		By("resolving git config but never the Secret")
		Expect(bundle.GitRepository).NotTo(BeNil())
		Expect(bundle.GitRepository.Name).To(Equal("my-repo"))
		Expect(bundle.ScmProvider).NotTo(BeNil())
		Expect(bundle.ScmProvider.Spec.SecretRef).NotTo(BeNil())
		Expect(bundle.ScmProvider.Spec.SecretRef.Name).To(Equal("my-secret"))
		Expect(bundle.ClusterScmProvider).To(BeNil())

		By("dropping the PromotionStrategy status (reconstructed from CTPs by consumers)")
		Expect(bundle.PromotionStrategy.Status.Environments).To(BeEmpty())

		By("never leaking the Secret value into the serialized bundle")
		// Marshal the served view type; any leaked secret value would appear in the JSON.
		raw, err := json.Marshal(bundle)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(raw)).NotTo(ContainSubstring(testSecretVal))
	})

	It("serializes each commit-status manager with its apiVersion, kind and annotations", func() {
		web := &promoterv1alpha1.WebRequestCommitStatus{
			ObjectMeta: objectMeta("web-annotated"),
			Spec:       promoterv1alpha1.WebRequestCommitStatusSpec{PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: testPSName}},
		}
		web.Annotations = map[string]string{"promoter.argoproj.io/ui-plugin": "change-management"}
		objs := append(seedObjects(), web)

		bundle, err := buildBundle(context.Background(), newFakeReader(objs...), testNamespace, testPSName, "1", true)
		Expect(err).NotTo(HaveOccurred())

		raw, err := json.Marshal(bundle)
		Expect(err).NotTo(HaveOccurred())
		var served map[string]any
		Expect(json.Unmarshal(raw, &served)).To(Succeed())

		for field, kind := range map[string]string{
			"argoCDCommitStatuses":     "ArgoCDCommitStatus",
			"gitCommitStatuses":        "GitCommitStatus",
			"timedCommitStatuses":      "TimedCommitStatus",
			"webRequestCommitStatuses": "WebRequestCommitStatus",
			"scheduledCommitStatuses":  "ScheduledCommitStatus",
		} {
			items, ok := served[field].([]any)
			Expect(ok).To(BeTrue(), field)
			for _, item := range items {
				manager := item.(map[string]any)
				Expect(manager).To(HaveKeyWithValue("apiVersion", "promoter.argoproj.io/v1alpha1"), field)
				Expect(manager).To(HaveKeyWithValue("kind", kind), field)
			}
		}

		var annotated map[string]any
		for _, item := range served["webRequestCommitStatuses"].([]any) {
			manager := item.(map[string]any)
			if manager["metadata"].(map[string]any)["name"] == "web-annotated" {
				annotated = manager
			}
		}
		Expect(annotated).NotTo(BeNil())
		Expect(annotated["metadata"].(map[string]any)["annotations"]).To(HaveKeyWithValue("promoter.argoproj.io/ui-plugin", "change-management"))
	})

	It("serves sanitized objects when read through the cache transform", func() {
		// The fake reader does not run the cache's DefaultTransform, so mimic the
		// real read path (run.go wires cacheTransform() as DefaultTransform) by
		// passing each seeded object through the transform before it is cached.
		// This is the end-to-end guarantee builder.go no longer provides itself.
		transform := cacheTransform()
		seeded := seedObjects()
		for _, obj := range seeded {
			// The transform mutates in place and returns the same object.
			_, err := transform(obj)
			Expect(err).NotTo(HaveOccurred())
		}
		reader := newFakeReader(seeded...)

		bundle, err := buildBundle(context.Background(), reader, testNamespace, testPSName, "42", true)
		Expect(err).NotTo(HaveOccurred())

		By("stripping managedFields and the last-applied annotation while preserving others")
		Expect(bundle.PromotionStrategy.ManagedFields).To(BeNil())
		Expect(bundle.PromotionStrategy.Annotations).NotTo(HaveKey(lastAppliedAnnotation))
		Expect(bundle.PromotionStrategy.Annotations).To(HaveKeyWithValue("keep-me", "yes"))
	})

	It("returns NotFound when the PromotionStrategy is missing", func() {
		reader := newFakeReader()

		_, err := buildBundle(context.Background(), reader, testNamespace, "missing", "1", true)
		Expect(err).To(HaveOccurred())
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
	})

	It("resolves a ClusterScmProvider when the GitRepository references one", func() {
		objs := []client.Object{
			&promoterv1alpha1.PromotionStrategy{
				Name: testPSName, Namespace: testNamespace,
				Spec: promoterv1alpha1.PromotionStrategySpec{
					RepositoryReference:  promoterv1alpha1.ObjectReference{Name: "my-repo"},
					OrderCommitStatusRef: testOrderCommitStatusRef(testPSName),
					Environments:         []promoterv1alpha1.Environment{{Branch: "environment/dev"}},
				},
			},
			&promoterv1alpha1.GitRepository{
				ObjectMeta: objectMeta("my-repo"),
				Spec: promoterv1alpha1.GitRepositorySpec{
					ScmProviderRef: promoterv1alpha1.ScmProviderObjectReference{Kind: "ClusterScmProvider", Name: "cluster-scm"},
				},
			},
			&promoterv1alpha1.ClusterScmProvider{Name: "cluster-scm"},
		}
		reader := newFakeReader(objs...)

		bundle, err := buildBundle(context.Background(), reader, testNamespace, testPSName, "1", true)
		Expect(err).NotTo(HaveOccurred())
		Expect(bundle.ScmProvider).To(BeNil())
		Expect(bundle.ClusterScmProvider).NotTo(BeNil())
		Expect(bundle.ClusterScmProvider.Name).To(Equal("cluster-scm"))
	})

	It("omits the ClusterScmProvider when ClusterScmProvider support is disabled", func() {
		objs := []client.Object{
			&promoterv1alpha1.PromotionStrategy{
				Name: testPSName, Namespace: testNamespace,
				Spec: promoterv1alpha1.PromotionStrategySpec{
					RepositoryReference:  promoterv1alpha1.ObjectReference{Name: "my-repo"},
					OrderCommitStatusRef: testOrderCommitStatusRef(testPSName),
					Environments:         []promoterv1alpha1.Environment{{Branch: "environment/dev"}},
				},
			},
			&promoterv1alpha1.GitRepository{
				ObjectMeta: objectMeta("my-repo"),
				Spec: promoterv1alpha1.GitRepositorySpec{
					ScmProviderRef: promoterv1alpha1.ScmProviderObjectReference{Kind: "ClusterScmProvider", Name: "cluster-scm"},
				},
			},
			&promoterv1alpha1.ClusterScmProvider{Name: "cluster-scm"},
		}

		bundle, err := buildBundle(context.Background(), newFakeReader(objs...), testNamespace, testPSName, "1", false)
		Expect(err).NotTo(HaveOccurred())
		Expect(bundle.GitRepository).NotTo(BeNil())
		Expect(bundle.ClusterScmProvider).To(BeNil())
	})
})
