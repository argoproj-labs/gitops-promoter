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
	"context"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	promotercache "github.com/argoproj-labs/gitops-promoter/internal/cache"
	"github.com/argoproj-labs/gitops-promoter/internal/resourcetemplate"
	"github.com/argoproj-labs/gitops-promoter/internal/resourcewatch"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
	promoterConditions "github.com/argoproj-labs/gitops-promoter/internal/types/conditions"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

// These specs run the reconciler as an identity that, like the shipped ClusterRole, can manage Promoter resources
// cluster-wide and may impersonate the gate-resources ServiceAccount, which starts with no access to the kinds
// gates create. Access to those is granted to that ServiceAccount per namespace, the way a namespace owner
// would, against an API server that enforces RBAC. The manager uses the production cache and
// client options, so a code path that starts a cluster-wide informer for a created kind would fail here.
var _ = Describe("KubernetesResourceCommitStatus with namespace-granted RBAC", Ordered, func() {
	const (
		controllerUser = "system:serviceaccount:promoter-system:promoter-controller-manager"
		// gateAccount is the ServiceAccount the controller acts as for the resources gates create.
		gateAccountNamespace = "promoter-system"
		gateAccount          = constants.DefaultGateResourcesServiceAccount
		gateAccountUser      = "system:serviceaccount:" + gateAccountNamespace + ":" + gateAccount
		gateKey              = "rbac-gate"
		branch               = "environment/development"
		sha                  = "0123456789abcdef0123456789abcdef01234567"
	)
	var (
		ctx      context.Context
		cancel   context.CancelFunc
		env      *envtest.Environment
		admin    client.Client
		watches  *resourcewatch.Registry[types.NamespacedName]
		cmGVK    = schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}
		timeout  = 60 * time.Second
		interval = 250 * time.Millisecond
	)

	BeforeAll(func() {
		//nolint:fatcontext // ctx is intentionally reassigned in test setup
		ctx, cancel = context.WithCancel(context.Background())
		var adminCfg *rest.Config
		env, adminCfg, admin = createAndStartTestEnv()

		// What the install grants the controller: the manager ClusterRole, which includes creating CommitStatuses
		// but nothing on ConfigMaps or Jobs, and impersonating the gate-resources ServiceAccount.
		Expect(admin.Create(ctx, &rbacv1.ClusterRole{
			ObjectMeta: metav1.ObjectMeta{Name: "promoter-manager"},
			Rules: []rbacv1.PolicyRule{
				{APIGroups: []string{promoterv1alpha1.GroupVersion.Group}, Resources: []string{"*"}, Verbs: []string{"*"}},
				{APIGroups: []string{""}, Resources: []string{"namespaces"}, Verbs: []string{"get", "list", "watch"}},
				{APIGroups: []string{"", "events.k8s.io"}, Resources: []string{"events"}, Verbs: []string{"create", "patch"}},
			},
		})).To(Succeed())
		Expect(admin.Create(ctx, &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "promoter-manager"},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "promoter-manager"},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: controllerUser}},
		})).To(Succeed())
		Expect(admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: gateAccountNamespace}})).To(Succeed())
		Expect(admin.Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: gateAccountNamespace, Name: gateAccount}})).To(Succeed())
		Expect(admin.Create(ctx, &rbacv1.Role{
			ObjectMeta: metav1.ObjectMeta{Namespace: gateAccountNamespace, Name: "gate-resources-impersonator"},
			Rules: []rbacv1.PolicyRule{{
				APIGroups: []string{""}, Resources: []string{"serviceaccounts"}, ResourceNames: []string{gateAccount}, Verbs: []string{"impersonate"},
			}},
		})).To(Succeed())
		Expect(admin.Create(ctx, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Namespace: gateAccountNamespace, Name: "gate-resources-impersonator"},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: "gate-resources-impersonator"},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: controllerUser}},
		})).To(Succeed())
		// The one rule the gate-resources ServiceAccount ships with.
		Expect(admin.Create(ctx, &rbacv1.ClusterRole{
			ObjectMeta: metav1.ObjectMeta{Name: "gate-resources"},
			Rules: []rbacv1.PolicyRule{{
				APIGroups: []string{promoterv1alpha1.GroupVersion.Group}, Resources: []string{"kubernetesresourcecommitstatuses/finalizers"}, Verbs: []string{"update"},
			}},
		})).To(Succeed())
		Expect(admin.Create(ctx, &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "gate-resources"},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "gate-resources"},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Namespace: gateAccountNamespace, Name: gateAccount}},
		})).To(Succeed())
		user, err := env.AddUser(envtest.User{Name: controllerUser}, adminCfg)
		Expect(err).NotTo(HaveOccurred())

		Expect(admin.Create(ctx, controllerConfigurationForTests())).To(Succeed())

		skipNameValidation := true
		mgr, err := ctrl.NewManager(user.Config(), ctrl.Options{
			Scheme:                 utils.GetScheme(),
			Client:                 promotercache.ClientOptions(),
			Cache:                  promotercache.OptionsForInstanceID(settings.ControllerInstanceID(), "default"),
			Metrics:                metricsserver.Options{BindAddress: "0"},
			HealthProbeBindAddress: "0",
			Controller:             config.Controller{SkipNameValidation: &skipNameValidation},
		})
		Expect(err).NotTo(HaveOccurred())
		reconciler := &KubernetesResourceCommitStatusReconciler{
			Client:      mgr.GetClient(),
			Scheme:      mgr.GetScheme(),
			Recorder:    mgr.GetEventRecorder("KubernetesResourceCommitStatus"),
			SettingsMgr: settings.NewManager(mgr.GetClient(), mgr.GetAPIReader(), settings.ManagerConfig{ControllerNamespace: "default"}),
			EnqueueCTP:  func(string, string) {},

			ControllerNamespace:    gateAccountNamespace,
			ResourceServiceAccount: gateAccount,
		}
		Expect(reconciler.SetupWithManager(ctx, mgr)).To(Succeed())
		watches = reconciler.Watches()
		go func() {
			defer GinkgoRecover()
			Expect(mgr.Start(ctx)).To(Succeed())
		}()
	})

	AfterAll(func() {
		cancel()
		Expect(env.Stop()).To(Succeed())
	})

	// newTenant creates a namespace with a hydrated PromotionStrategy and an InPlace ConfigMap gate.
	newTenant := func(namespace string) {
		GinkgoHelper()
		Expect(admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})).To(Succeed())
		ps := &promoterv1alpha1.PromotionStrategy{
			ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: namespace},
			Spec: promoterv1alpha1.PromotionStrategySpec{
				RepositoryReference:    promoterv1alpha1.ObjectReference{Name: "demo"},
				Environments:           []promoterv1alpha1.Environment{{Branch: branch}},
				ProposedCommitStatuses: []promoterv1alpha1.CommitStatusSelector{{Key: gateKey}},
			},
		}
		// Only the gate controller runs here, so the ordering gate is declared but never reconciled.
		declareDependentsSuccessfulGate(ps)
		Expect(admin.Create(ctx, ps)).To(Succeed())
		ps.Status.Environments = []promoterv1alpha1.EnvironmentStatus{{Branch: branch}}
		ps.Status.Environments[0].Proposed.Hydrated.Sha = sha
		Expect(admin.Status().Update(ctx, ps)).To(Succeed())

		Expect(admin.Create(ctx, &promoterv1alpha1.KubernetesResourceCommitStatus{
			ObjectMeta: metav1.ObjectMeta{Name: "gate", Namespace: namespace},
			Spec: promoterv1alpha1.KubernetesResourceCommitStatusSpec{
				PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: "demo"},
				Key:                  gateKey,
				Template:             configMapTemplate("v1"),
				Lifecycle:            promoterv1alpha1.KubernetesResourceLifecycle{Mode: promoterv1alpha1.KubernetesResourceLifecycleInPlace},
				Phase:                promoterv1alpha1.KubernetesResourcePhaseSpec{Expression: `Resource.data.sha == Sha`},
			},
		})).To(Succeed())
	}

	grant := func(namespace string) {
		GinkgoHelper()
		Expect(admin.Create(ctx, &rbacv1.Role{
			ObjectMeta: metav1.ObjectMeta{Name: "promoter-configmaps", Namespace: namespace},
			Rules: []rbacv1.PolicyRule{{
				APIGroups: []string{""}, Resources: []string{"configmaps"},
				Verbs: []string{"get", "list", "watch", "create", "patch", "delete"},
			}},
		})).To(Succeed())
		Expect(admin.Create(ctx, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "promoter-configmaps", Namespace: namespace},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: "promoter-configmaps"},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Namespace: gateAccountNamespace, Name: gateAccount}},
		})).To(Succeed())
	}

	getGate := func(g Gomega, namespace string) *promoterv1alpha1.KubernetesResourceCommitStatus {
		gate := &promoterv1alpha1.KubernetesResourceCommitStatus{}
		g.Expect(admin.Get(ctx, types.NamespacedName{Namespace: namespace, Name: "gate"}, gate)).To(Succeed())
		return gate
	}

	expectForbidden := func(namespace string, substrings ...string) {
		GinkgoHelper()
		Eventually(func(g Gomega) {
			ready := meta.FindStatusCondition(getGate(g, namespace).Status.Conditions, string(promoterConditions.Ready))
			g.Expect(ready).NotTo(BeNil())
			g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(ready.Message).To(ContainSubstring("forbidden"))
			for _, s := range substrings {
				g.Expect(ready.Message).To(ContainSubstring(s))
			}
		}, timeout, interval).Should(Succeed())
	}

	expectSuccess := func(namespace string) {
		GinkgoHelper()
		Eventually(func(g Gomega) {
			gate := getGate(g, namespace)
			g.Expect(gate.Status.Environments).To(HaveLen(1))
			g.Expect(gate.Status.Environments[0].Phase).To(Equal(promoterv1alpha1.CommitPhaseSuccess))
			cm := &corev1.ConfigMap{}
			g.Expect(admin.Get(ctx, types.NamespacedName{Namespace: namespace, Name: resourcetemplate.InPlaceResourceName("gate", branch)}, cm)).To(Succeed())
			g.Expect(cm.Data).To(HaveKeyWithValue("sha", sha))
			if ready := meta.FindStatusCondition(gate.Status.Conditions, string(promoterConditions.Ready)); ready != nil {
				g.Expect(strings.ToLower(ready.Message)).NotTo(ContainSubstring("forbidden"))
			}
		}, timeout, interval).Should(Succeed())
	}

	It("tells the namespace owner what to grant, then recovers without a restart once it is granted", func() {
		newTenant("team-a")
		expectForbidden("team-a",
			gateAccountUser, // the API server refused the ServiceAccount, not the controller
			`Grant ServiceAccount "promoter-gate-resources" in namespace "promoter-system"`,
			`"configmaps"`,
			`with a Role and RoleBinding in namespace "team-a"`,
		)

		grant("team-a")
		expectSuccess("team-a")
		Expect(watches.Active()).To(ConsistOf(resourcewatch.Key{GVK: cmGVK, Namespace: "team-a"}),
			"the only watch on ConfigMaps is the one in the granted namespace")
	})

	It("keeps tenants independent: a namespace without a grant stays forbidden while the other works", func() {
		newTenant("team-b")
		expectForbidden("team-b", `namespace "team-b"`)
		expectSuccess("team-a")

		// The controller reacts to changes in the granted namespace through its watch.
		cmKey := types.NamespacedName{Namespace: "team-a", Name: resourcetemplate.InPlaceResourceName("gate", branch)}
		Expect(admin.Delete(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cmKey.Namespace, Name: cmKey.Name}})).To(Succeed())
		Eventually(func() error {
			return admin.Get(ctx, cmKey, &corev1.ConfigMap{})
		}, 20*time.Second, interval).Should(Succeed(), "a deleted InPlace resource is re-applied on the watch event, well before the requeue interval")
	})

	It("does not lend the controller's own permissions to a template", func() {
		// The controller may create CommitStatuses: reporting them is its job. A gate whose template is a
		// CommitStatus must still be refused, or anyone who can create a gate could forge another gate's result.
		forged := &promoterv1alpha1.KubernetesResourceCommitStatus{
			ObjectMeta: metav1.ObjectMeta{Name: "forger", Namespace: "team-a"},
			Spec: promoterv1alpha1.KubernetesResourceCommitStatusSpec{
				PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: "demo"},
				Key:                  gateKey,
				Template: templateJSON(map[string]any{
					"apiVersion": promoterv1alpha1.GroupVersion.String(),
					"kind":       "CommitStatus",
					"spec": map[string]any{
						"gitRepositoryRef": map[string]any{"name": "demo"},
						"sha":              sha,
						"name":             "someone-elses-gate/" + branch,
						"description":      "forged",
						"phase":            "success",
					},
				}),
				Phase: promoterv1alpha1.KubernetesResourcePhaseSpec{Expression: "true"},
			},
		}
		Expect(admin.Create(ctx, forged)).To(Succeed())
		Eventually(func(g Gomega) {
			gate := &promoterv1alpha1.KubernetesResourceCommitStatus{}
			g.Expect(admin.Get(ctx, client.ObjectKeyFromObject(forged), gate)).To(Succeed())
			ready := meta.FindStatusCondition(gate.Status.Conditions, string(promoterConditions.Ready))
			g.Expect(ready).NotTo(BeNil())
			g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(ready.Message).To(ContainSubstring("forbidden"))
			g.Expect(ready.Message).To(ContainSubstring(gateAccountUser))
			g.Expect(ready.Message).To(ContainSubstring(`"commitstatuses"`))
		}, timeout, interval).Should(Succeed())

		var statuses promoterv1alpha1.CommitStatusList
		Expect(admin.List(ctx, &statuses, client.InNamespace("team-a"))).To(Succeed())
		for _, cs := range statuses.Items {
			Expect(cs.Spec.Description).NotTo(Equal("forged"))
		}
		Expect(admin.Delete(ctx, forged)).To(Succeed())
	})

	It("releases the gate's watch when the gate is deleted", func() {
		gate := &promoterv1alpha1.KubernetesResourceCommitStatus{ObjectMeta: metav1.ObjectMeta{Namespace: "team-b", Name: "gate"}}
		Expect(admin.Delete(ctx, gate)).To(Succeed())
		Eventually(func() bool {
			err := admin.Get(ctx, client.ObjectKeyFromObject(gate), gate)
			return client.IgnoreNotFound(err) == nil && err != nil
		}, timeout, interval).Should(BeTrue(), "the cleanup finalizer must not block deletion when the kind was never permitted")
	})
})
