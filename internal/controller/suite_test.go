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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/rand"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap/zapcore"
	"golang.org/x/sync/errgroup"
	"sigs.k8s.io/controller-runtime/pkg/cluster"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/clientcmd/api"
	"k8s.io/client-go/util/retry"

	promotercache "github.com/argoproj-labs/gitops-promoter/internal/cache"
	"github.com/argoproj-labs/gitops-promoter/internal/git"
	"github.com/argoproj-labs/gitops-promoter/internal/k8sfault"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
	"github.com/argoproj-labs/gitops-promoter/internal/webhookreceiver"
	"github.com/argoproj-labs/gitops-promoter/test/scmserver"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	mcmanager "sigs.k8s.io/multicluster-runtime/pkg/manager"
	kubeconfigprovider "sigs.k8s.io/multicluster-runtime/providers/kubeconfig"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/sosedoff/gitkit"
	"gopkg.in/yaml.v3"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/resourcetemplate"
	//+kubebuilder:scaffold:imports
)

// Shared test constants for branch names used across multiple test files
const (
	testBranchDevelopment     = "environment/development"
	testBranchDevelopmentNext = "environment/development-next"
	testBranchStaging         = "environment/staging"
	testBranchStagingNext     = "environment/staging-next"
	testBranchProduction      = "environment/production"
	testBranchProductionNext  = "environment/production-next"
)

// These tests use Ginkgo (BDD-style Go testing framework). Refer to
// http://onsi.github.io/ginkgo/ to learn more about Ginkgo.

var (
	cfg                 *rest.Config
	cfgDev              *rest.Config
	cfgStaging          *rest.Config
	k8sClient           client.Client
	k8sClientDev        client.Client
	k8sClientStaging    client.Client
	testEnv             *envtest.Environment
	testEnvDev          *envtest.Environment
	testEnvStaging      *envtest.Environment
	gitServer           *http.Server
	gitStoragePath      string
	cancel              context.CancelFunc
	ctx                 context.Context
	gitServerPort       string
	webhookReceiverPort int
	scheme              = utils.GetScheme()
	enqueueCTP          CTPEnqueueFunc // Function to enqueue CTP reconciliation requests
	// legacyPullRequestNamePolicies holds the UIDs of ChangeTransferPolicies that name their PullRequest the
	// way releases before 0.52 did, to test recovery from a rollback.
	legacyPullRequestNamePolicies sync.Map
	// settingsMgr is the manager the suite's reconcilers use. It reads
	// ControllerConfiguration from the informer cache, not the API.
	settingsMgr *settings.Manager
	// managerClient is the suite manager's cache-backed client, with the field indexes the reconcilers
	// register. Use it to call a reconciler directly from a spec.
	managerClient client.Client
	// faultsInjected is true when K8S_FAULT_PROBABILITY or PROMOTER_TEST_SCM_FAULT_PROBABILITY is
	// enabled. Specs then stop asserting best-effort side effects (see expectEventEmitted).
	faultsInjected bool
)

func TestControllers(t *testing.T) {
	t.Parallel()

	RegisterFailHandler(Fail)

	c, _ := GinkgoConfiguration()
	// Narrow iteration without editing specs: run `FOCUS='SubString' make test-parallel` (see Makefile).
	// Or scope by file (do not commit):
	// c.FocusFiles = []string{"promotionstrategy_controller_test.go"}
	// GinkgoWriter.TeeTo(os.Stdout)

	RunSpecs(t, "Controller Suite", c)
}

// Process 1 sets up state shared by every process before any process starts its own setup or specs.
var _ = SynchronizedBeforeSuite(func() {
	installSCMFaultRulesFromEnv(context.Background())
}, func() {
	logf.SetLogger(zap.New(zap.WriteTo(GinkgoWriter), zap.UseDevMode(true), zap.Level(zapcore.Level(-4)), func(o *zap.Options) {
		o.TimeEncoder = zapcore.RFC3339NanoTimeEncoder
	}))
	var err error

	By("setting up git server")
	var errMkDir error
	gitStoragePath, errMkDir = os.MkdirTemp("", "*")
	if errMkDir != nil {
		panic("could not make temp dir for repo server")
	}
	gitServerPort, gitServer = startGitServer(gitStoragePath)
	logf.Log.Info("Git server started on port", "port", gitServerPort)
	logf.Log.Info("Git storage path", "path", gitStoragePath)

	By("bootstrapping test environments")
	// Create a local test environment to test the single cluster functionality
	testEnv, cfg, k8sClient = createAndStartTestEnv()

	// Create a dev and staging test environment to test the multi cluster functionality
	// for watching argocd applications in the other clusters
	testEnvDev, cfgDev, k8sClientDev = createAndStartTestEnv()
	testEnvStaging, cfgStaging, k8sClientStaging = createAndStartTestEnv()

	// kubeconfig provider
	kubeconfigProvider := kubeconfigprovider.New(kubeconfigprovider.Options{
		Namespace:             constants.KubeconfigSecretNamespace,
		KubeconfigSecretLabel: constants.KubeconfigSecretLabel,
		KubeconfigSecretKey:   constants.KubeconfigSecretKey,
		ClusterOptions: []cluster.Option{
			func(clusterOptions *cluster.Options) {
				clusterOptions.Scheme = scheme
				clusterOptions.Cache = promotercache.ProviderClusterCacheOptions()
			},
		},
	})

	//nolint:fatcontext // ctx is intentionally reassigned in test setup
	ctx, cancel = context.WithCancel(context.Background())

	// Create kubeconfig secret for dev and staging test environments in the local cluster
	// Secrets used by the kubeconfig provider controller to access the other clusters
	err = createKubeconfigSecret(ctx, "testenv-dev", constants.KubeconfigSecretNamespace, cfgDev, k8sClient)
	Expect(err).NotTo(HaveOccurred())

	err = createKubeconfigSecret(ctx, "testenv-staging", constants.KubeconfigSecretNamespace, cfgStaging, k8sClient)
	Expect(err).NotTo(HaveOccurred())

	// k8sClient is already built from cfg, and client.New copies the config, so wrapping here reaches only
	// clients created afterwards: the reconcilers, and the partitioned manager tests pass the same cfg.
	if probability, enabled := k8sfault.MaybeWrap(cfg); enabled {
		GinkgoWriter.Printf("fault injection enabled for reconciler writes to the Kubernetes API: probability=%.3f\n", probability)
		faultsInjected = true
	}

	multiClusterManager, err := mcmanager.New(cfg, kubeconfigProvider, ctrl.Options{
		Scheme: scheme,
		Client: promotercache.ClientOptions(),
		Metrics: metricsserver.Options{
			BindAddress: "0",
		},
	})
	Expect(err).ToNot(HaveOccurred())

	// Setup kubeconfig provider controller with manager
	err = kubeconfigProvider.SetupWithManager(ctx, multiClusterManager)
	Expect(err).ToNot(HaveOccurred())

	k8sManager := multiClusterManager.GetLocalManager()
	managerClient = k8sManager.GetClient()

	if _, ok := scmFaultProbabilityFromEnv(); ok {
		faultsInjected = true
	}
	Expect(k8sClient.Create(ctx, controllerConfigurationForTests())).To(Succeed())
	Expect(settings.BootstrapControllerInstanceID(ctx, cfg, "default")).To(Succeed())

	settingsMgr = settings.NewManager(k8sManager.GetClient(), k8sManager.GetAPIReader(), settings.ManagerConfig{
		ControllerNamespace: "default",
	})

	// PullRequest controller is set up before ChangeTransferPolicy so CTP can enqueue PR reconciles.
	prReconciler := &PullRequestReconciler{
		Client:      k8sManager.GetClient(),
		Scheme:      k8sManager.GetScheme(),
		Recorder:    k8sManager.GetEventRecorder("PullRequest"),
		SettingsMgr: settingsMgr,
	}
	err = prReconciler.SetupWithManager(ctx, k8sManager)
	Expect(err).ToNot(HaveOccurred())

	// ChangeTransferPolicyHistory controller is set up before ChangeTransferPolicy so CTP can enqueue
	// history rebuilds after writing promotion-history git notes.
	ctphReconciler := &ChangeTransferPolicyHistoryReconciler{
		Client:      k8sManager.GetClient(),
		Scheme:      k8sManager.GetScheme(),
		Recorder:    k8sManager.GetEventRecorder("ChangeTransferPolicyHistory"),
		SettingsMgr: settingsMgr,
	}
	err = ctphReconciler.SetupWithManager(ctx, k8sManager)
	Expect(err).ToNot(HaveOccurred())

	ctpReconciler := &ChangeTransferPolicyReconciler{
		Client:      k8sManager.GetClient(),
		Scheme:      k8sManager.GetScheme(),
		Recorder:    k8sManager.GetEventRecorder("ChangeTransferPolicy"),
		SettingsMgr: settingsMgr,
		EnqueuePR:   prReconciler.GetEnqueueFunc(),
		EnqueueCTPH: ctphReconciler.GetEnqueueFunc(),
		legacyPullRequestNameOnly: func(ctp *promoterv1alpha1.ChangeTransferPolicy) bool {
			_, ok := legacyPullRequestNamePolicies.Load(ctp.UID)
			return ok
		},
	}
	err = ctpReconciler.SetupWithManager(ctx, k8sManager)
	Expect(err).ToNot(HaveOccurred())

	// Store the enqueue function globally so tests can trigger CTP reconciliation
	enqueueCTP = ctpReconciler.GetEnqueueFunc()

	err = (&CommitStatusReconciler{
		Client:      k8sManager.GetClient(),
		Scheme:      k8sManager.GetScheme(),
		Recorder:    k8sManager.GetEventRecorder("CommitStatus"),
		SettingsMgr: settingsMgr,
	}).SetupWithManager(ctx, k8sManager)
	Expect(err).ToNot(HaveOccurred())

	err = (&TimedCommitStatusReconciler{
		Client:      k8sManager.GetClient(),
		Scheme:      k8sManager.GetScheme(),
		Recorder:    k8sManager.GetEventRecorder("TimedCommitStatus"),
		SettingsMgr: settingsMgr,
	}).SetupWithManager(ctx, k8sManager)
	Expect(err).ToNot(HaveOccurred())

	err = (&DependentsSuccessfulCommitStatusReconciler{
		Client:      k8sManager.GetClient(),
		Scheme:      k8sManager.GetScheme(),
		Recorder:    k8sManager.GetEventRecorder("DependentsSuccessfulCommitStatus"),
		SettingsMgr: settingsMgr,
	}).SetupWithManager(ctx, k8sManager)
	Expect(err).ToNot(HaveOccurred())

	err = (&PromotionStrategyReconciler{
		Client:      k8sManager.GetClient(),
		Scheme:      k8sManager.GetScheme(),
		RESTMapper:  k8sManager.GetRESTMapper(),
		Recorder:    k8sManager.GetEventRecorder("PromotionStrategy"),
		SettingsMgr: settingsMgr,
		EnqueueCTP:  ctpReconciler.GetEnqueueFunc(),
	}).SetupWithManager(ctx, k8sManager)
	Expect(err).ToNot(HaveOccurred())

	err = (&RestoreActiveCommitReconciler{
		Client:      k8sManager.GetClient(),
		Scheme:      k8sManager.GetScheme(),
		Recorder:    k8sManager.GetEventRecorder("RestoreActiveCommit"),
		SettingsMgr: settingsMgr,
	}).SetupWithManager(ctx, k8sManager)
	Expect(err).ToNot(HaveOccurred())

	err = (&ScmProviderReconciler{
		Client:      k8sManager.GetClient(),
		Scheme:      k8sManager.GetScheme(),
		Recorder:    k8sManager.GetEventRecorder("ScmProvider"),
		SettingsMgr: settingsMgr,
	}).SetupWithManager(ctx, k8sManager)
	Expect(err).ToNot(HaveOccurred())

	err = (&GitRepositoryReconciler{
		Client:      k8sManager.GetClient(),
		Scheme:      k8sManager.GetScheme(),
		Recorder:    k8sManager.GetEventRecorder("GitRepository"),
		SettingsMgr: settingsMgr,
	}).SetupWithManager(ctx, k8sManager)
	Expect(err).ToNot(HaveOccurred())

	err = (&ClusterScmProviderReconciler{
		Client:      k8sManager.GetClient(),
		Scheme:      k8sManager.GetScheme(),
		Recorder:    k8sManager.GetEventRecorder("ClusterScmProvider"),
		SettingsMgr: settingsMgr,
	}).SetupWithManager(ctx, k8sManager)
	Expect(err).ToNot(HaveOccurred())

	err = (&ArgoCDCommitStatusReconciler{
		Manager:            multiClusterManager,
		SettingsMgr:        settingsMgr,
		KubeConfigProvider: kubeconfigProvider,
		Recorder:           k8sManager.GetEventRecorder("ArgoCDCommitStatus"),
	}).SetupWithManager(ctx, multiClusterManager)
	Expect(err).ToNot(HaveOccurred())

	err = (&GitCommitStatusReconciler{
		Client:      k8sManager.GetClient(),
		Scheme:      k8sManager.GetScheme(),
		Recorder:    k8sManager.GetEventRecorder("GitCommitStatus"),
		SettingsMgr: settingsMgr,
	}).SetupWithManager(ctx, k8sManager)
	Expect(err).ToNot(HaveOccurred())

	err = (&WebRequestCommitStatusReconciler{
		Client:      k8sManager.GetClient(),
		Scheme:      k8sManager.GetScheme(),
		Recorder:    k8sManager.GetEventRecorder("WebRequestCommitStatus"),
		SettingsMgr: settingsMgr,
	}).SetupWithManager(ctx, k8sManager)
	Expect(err).ToNot(HaveOccurred())

	err = (&ScheduledCommitStatusReconciler{
		Client:      k8sManager.GetClient(),
		Scheme:      k8sManager.GetScheme(),
		Recorder:    k8sManager.GetEventRecorder("ScheduledCommitStatus"),
		SettingsMgr: settingsMgr,
	}).SetupWithManager(ctx, k8sManager)
	Expect(err).ToNot(HaveOccurred())

	// The gate controller resolves template kinds through the RESTMapper in SetupWithManager, so the wrapped
	// template CRDs must exist first (cmd/main.go generates them before the manager starts the same way).
	ensureTemplateCRDsForTests(ctx, cfg)
	err = (&KubernetesResourceCommitStatusReconciler{
		Client:      k8sManager.GetClient(),
		Scheme:      k8sManager.GetScheme(),
		Recorder:    k8sManager.GetEventRecorder("KubernetesResourceCommitStatus"),
		SettingsMgr: settingsMgr,
	}).SetupWithManager(ctx, k8sManager)
	Expect(err).ToNot(HaveOccurred())

	webhookReceiverPort = constants.WebhookReceiverPort + GinkgoParallelProcess()
	whr := webhookreceiver.NewWebhookReceiver(k8sManager, webhookreceiver.EnqueueFunc(ctpReconciler.GetEnqueueFunc()))
	go func() {
		err = whr.Start(ctx, fmt.Sprintf(":%d", webhookReceiverPort))
		Expect(err).ToNot(HaveOccurred(), "failed to start webhook receiver")
	}()

	By("configuring SCM test target")
	scmTarget = initSCMTargetFromEnv(ctx)

	go func() {
		defer GinkgoRecover()
		err = multiClusterManager.Start(ctx)
		Expect(err).ToNot(HaveOccurred(), "failed to run manager")
	}()

	// Wait for the manager's cache to sync before running tests
	// This ensures that watch handlers are ready and won't miss early resource creation events
	By("waiting for cache to sync")
	cache := k8sManager.GetCache()
	Eventually(func() bool {
		return cache.WaitForCacheSync(ctx)
	}, constants.EventuallyTimeout).Should(BeTrue(), "k8sManager cache should sync")

	cache = multiClusterManager.GetLocalManager().GetCache()
	Eventually(func() bool {
		return cache.WaitForCacheSync(ctx)
	}, constants.EventuallyTimeout).Should(BeTrue(), "local cache should sync")

	// Wait for kubeconfig provider to discover remote clusters
	Eventually(kubeconfigProvider.ListClusters, constants.EventuallyTimeout).Should(HaveLen(2))

	// Wait for remote cluster caches to sync as well
	By("waiting for remote cluster caches to sync")
	for _, clusterName := range kubeconfigProvider.ListClusters() {
		cluster, err := multiClusterManager.GetCluster(ctx, clusterName)
		Expect(err).ToNot(HaveOccurred(), "should be able to get cluster %s", clusterName)
		Eventually(func() bool {
			return cluster.GetCache().WaitForCacheSync(ctx)
		}, constants.EventuallyTimeout).Should(BeTrue(), "cache for cluster %s should sync", clusterName)
	}

	// Wait for ArgoCDCommitStatus informer to be ready
	// The general cache sync above only ensures Application informers are ready (from Watches()).
	// We need to explicitly verify the ArgoCDCommitStatus informer (from For()) is ready.
	// This informer is created during mgr.Engage(), which happens AFTER setCluster() adds
	// the cluster to ListClusters(). There's a small window where ListClusters() shows the
	// cluster but Engage() hasn't completed yet, meaning the ArgoCDCommitStatus informer
	// doesn't exist. This wait ensures Engage() has completed and the informer is usable.
	//
	// IMPORTANT: We must use the multiClusterManager's cached client here, not k8sClient.
	// k8sClient is a direct API client (created via client.New()) that bypasses caches entirely.
	// Using the cached client ensures List() only succeeds when the informer actually exists.
	By("waiting for ArgoCDCommitStatus informer to be ready")
	Eventually(func() error {
		list := &promoterv1alpha1.ArgoCDCommitStatusList{}
		return multiClusterManager.GetLocalManager().GetClient().List(ctx, list)
	}, constants.EventuallyTimeout, 100*time.Millisecond).Should(Succeed(),
		"ArgoCDCommitStatus informer should be ready before tests run")
})

var _ = BeforeEach(func() {
	skipIfFakeSCMOnly()
})

var _ = AfterSuite(func() {
	By("tearing down the test environment")

	cancel() // stops manager and anything else using the context
	err := testEnv.Stop()
	Expect(err).NotTo(HaveOccurred())

	err = testEnvDev.Stop()
	Expect(err).NotTo(HaveOccurred())

	err = testEnvStaging.Stop()
	Expect(err).NotTo(HaveOccurred())

	_ = gitServer.Shutdown(context.Background())

	err = os.RemoveAll(gitStoragePath)
	Expect(err).NotTo(HaveOccurred())
})

type filterLogger struct{}

func (f *filterLogger) Write(p []byte) (n int, err error) {
	if strings.Contains(string(p), "request:") {
		return len(p), nil
	}
	// Write directly to stdout instead of using log.Print to avoid recursive mutex lock
	_, _ = os.Stdout.Write(p)
	return len(p), nil
}

func startGitServer(gitStoragePath string) (string, *http.Server) {
	hooks := &gitkit.HookScripts{
		PreReceive: `echo "Hello World!"`,
	}

	// Configure git service
	service := gitkit.New(gitkit.Config{
		Dir:        gitStoragePath,
		AutoCreate: true,
		AutoHooks:  true,
		Hooks:      hooks,
	})

	if err := service.Setup(); err != nil {
		log.Fatal(err)
	}

	gitServerPort := 5000 + GinkgoParallelProcess()
	gitServerPortStr := strconv.Itoa(gitServerPort)
	server := &http.Server{Addr: ":" + gitServerPortStr, Handler: service}

	// Disables logging for gitkit
	// log.SetOutput(io.Discard)
	gitKitFilterLogger := &filterLogger{}
	log.SetOutput(gitKitFilterLogger)

	go func() {
		// Start HTTP server
		if err := server.ListenAndServe(); err != nil {
			fmt.Println(err)
		}
		fmt.Println("Git server exited")
	}()

	return gitServerPortStr, server
}

// testGitRepoCloneURL is the clone URL for the test repository. In fake mode it points at the
// in-process gitkit server; in scmserver mode it is an authenticated HTTPS URL for the selected provider.
func testGitRepoCloneURL(repo *promoterv1alpha1.GitRepository) string {
	return scmTarget.cloneURL(repo)
}

func setupInitialTestGitRepoWithoutActiveMetadata(repo *promoterv1alpha1.GitRepository) {
	gitPath, err := os.MkdirTemp("", "*")
	if err != nil {
		panic("could not make temp dir for repo server")
	}
	defer func() {
		err := os.RemoveAll(gitPath)
		if err != nil {
			fmt.Println(err, "failed to remove temp dir")
		}
	}()

	_, err = runGitCmd(ctx, gitPath, "clone", testGitRepoCloneURL(repo), ".")
	Expect(err).NotTo(HaveOccurred())

	_, err = runGitCmd(ctx, gitPath, "config", "user.name", "testuser")
	Expect(err).NotTo(HaveOccurred())
	_, err = runGitCmd(ctx, gitPath, "config", "user.email", "testemail@test.com")
	Expect(err).NotTo(HaveOccurred())

	_, err = runGitCmd(ctx, gitPath, "commit", "--allow-empty", "-m", "init commit")
	Expect(err).NotTo(HaveOccurred())
	_, err = runGitCmd(ctx, gitPath, "push")
	Expect(err).NotTo(HaveOccurred())

	defaultBranch, err := runGitCmd(ctx, gitPath, "rev-parse", "--abbrev-ref", "HEAD")
	Expect(err).NotTo(HaveOccurred())
	defaultBranch = strings.TrimSpace(defaultBranch)

	sha, err := runGitCmd(ctx, gitPath, "rev-parse", defaultBranch)
	Expect(err).NotTo(HaveOccurred())

	for _, environment := range []string{testBranchDevelopment, testBranchStaging, testBranchProduction} {
		_, err = runGitCmd(ctx, gitPath, "checkout", "--orphan", environment)
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(ctx, gitPath, "rm", "-rf", "--ignore-unmatch", ".")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(ctx, gitPath, "commit", "--allow-empty", "-m", "initial commit for "+environment)
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(ctx, gitPath, "push", "-u", "origin", environment)
		Expect(err).NotTo(HaveOccurred())

		_, err = runGitCmd(ctx, gitPath, "checkout", "-b", environment+"-next")
		Expect(err).NotTo(HaveOccurred())
		f, err := os.Create(path.Join(gitPath, "hydrator.metadata"))
		Expect(err).NotTo(HaveOccurred())
		str := fmt.Sprintf("{\"drySHA\": \"%s\"}", strings.TrimSpace(sha))
		_, err = f.WriteString(str)
		Expect(err).NotTo(HaveOccurred())
		err = f.Close()
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(ctx, gitPath, "add", "hydrator.metadata")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(ctx, gitPath, "commit", "-m", "initial commit next for "+environment)
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(ctx, gitPath, "push", "-u", "origin", environment+"-next")
		Expect(err).NotTo(HaveOccurred())
	}
}

func setupInitialTestGitRepoOnServer(ctx context.Context, repo *promoterv1alpha1.GitRepository) {
	gitPath, err := os.MkdirTemp("", "*")
	if err != nil {
		panic("could not make temp dir for repo server")
	}
	defer func() {
		err := os.RemoveAll(gitPath)
		if err != nil {
			fmt.Println(err, "failed to remove temp dir")
		}
	}()

	_, err = runGitCmd(ctx, gitPath, "clone", testGitRepoCloneURL(repo), ".")
	Expect(err).NotTo(HaveOccurred())

	_, err = runGitCmd(ctx, gitPath, "config", "user.name", "testuser")
	Expect(err).NotTo(HaveOccurred())
	_, err = runGitCmd(ctx, gitPath, "config", "user.email", "testemail@test.com")
	Expect(err).NotTo(HaveOccurred())

	f, err := os.Create(path.Join(gitPath, "hydrator.metadata"))
	Expect(err).NotTo(HaveOccurred())
	_, err = f.WriteString("{\"drySHA\": \"n/a\"}")
	Expect(err).NotTo(HaveOccurred())
	err = f.Close()
	Expect(err).NotTo(HaveOccurred())

	_, err = runGitCmd(ctx, gitPath, "add", "hydrator.metadata")
	Expect(err).NotTo(HaveOccurred())
	_, err = runGitCmd(ctx, gitPath, "commit", "-m", "init commit dry side n/a dry sha")
	Expect(err).NotTo(HaveOccurred())

	defaultBranch, err := runGitCmd(ctx, gitPath, "rev-parse", "--abbrev-ref", "HEAD")
	Expect(err).NotTo(HaveOccurred())
	defaultBranch = strings.TrimSpace(defaultBranch)

	sha, err := runGitCmd(ctx, gitPath, "rev-parse", defaultBranch)
	Expect(err).NotTo(HaveOccurred())
	f, err = os.Create(path.Join(gitPath, "hydrator.metadata"))
	Expect(err).NotTo(HaveOccurred())
	str := fmt.Sprintf("{\"drySHA\": \"%s\"}", strings.TrimSpace(sha))
	_, err = f.WriteString(str)
	Expect(err).NotTo(HaveOccurred())
	err = f.Close()
	Expect(err).NotTo(HaveOccurred())

	_, err = runGitCmd(ctx, gitPath, "add", "hydrator.metadata")
	Expect(err).NotTo(HaveOccurred())
	_, err = runGitCmd(ctx, gitPath, "commit", "-m", "second commit with real dry sha")
	Expect(err).NotTo(HaveOccurred())
	_, err = runGitCmd(ctx, gitPath, "push")
	Expect(err).NotTo(HaveOccurred())

	for _, environment := range []string{"environment/development-next", "environment/staging-next", "environment/production-next"} {
		_, err = runGitCmd(ctx, gitPath, "checkout", "--orphan", environment)
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(ctx, gitPath, "commit", "--allow-empty", "-m", "initial empty commit for "+environment)
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(ctx, gitPath, "push", "-u", "origin", environment)
		Expect(err).NotTo(HaveOccurred())

		activeB, _ := strings.CutSuffix(environment, "-next")
		_, err = runGitCmd(ctx, gitPath, "checkout", "-b", activeB)
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(ctx, gitPath, "push", "-u", "origin", activeB)
		Expect(err).NotTo(HaveOccurred())
	}
	GinkgoLogr.Info("Git repository initialized", "path", gitPath)
}

// setupInitialTestGitRepoForActivePath initializes the fake git server like
// setupInitialTestGitRepoOnServer but does not create flat *-next environment
// branches. Those refs would block path-suffixed proposed branches such as
// environment/development-next/apps/app-one required by activePath promotion.
func setupInitialTestGitRepoForActivePath(ctx context.Context, repo *promoterv1alpha1.GitRepository) {
	gitPath, err := os.MkdirTemp("", "*")
	if err != nil {
		panic("could not make temp dir for repo server")
	}
	defer func() {
		err := os.RemoveAll(gitPath)
		if err != nil {
			fmt.Println(err, "failed to remove temp dir")
		}
	}()

	_, err = runGitCmd(ctx, gitPath, "clone", testGitRepoCloneURL(repo), ".")
	Expect(err).NotTo(HaveOccurred())

	_, err = runGitCmd(ctx, gitPath, "config", "user.name", "testuser")
	Expect(err).NotTo(HaveOccurred())
	_, err = runGitCmd(ctx, gitPath, "config", "user.email", "testemail@test.com")
	Expect(err).NotTo(HaveOccurred())

	f, err := os.Create(path.Join(gitPath, "hydrator.metadata"))
	Expect(err).NotTo(HaveOccurred())
	_, err = f.WriteString("{\"drySha\": \"n/a\"}")
	Expect(err).NotTo(HaveOccurred())
	err = f.Close()
	Expect(err).NotTo(HaveOccurred())

	_, err = runGitCmd(ctx, gitPath, "add", "hydrator.metadata")
	Expect(err).NotTo(HaveOccurred())
	_, err = runGitCmd(ctx, gitPath, "commit", "-m", "init commit dry side n/a dry sha")
	Expect(err).NotTo(HaveOccurred())

	defaultBranch, err := runGitCmd(ctx, gitPath, "rev-parse", "--abbrev-ref", "HEAD")
	Expect(err).NotTo(HaveOccurred())
	defaultBranch = strings.TrimSpace(defaultBranch)

	sha, err := runGitCmd(ctx, gitPath, "rev-parse", defaultBranch)
	Expect(err).NotTo(HaveOccurred())
	f, err = os.Create(path.Join(gitPath, "hydrator.metadata"))
	Expect(err).NotTo(HaveOccurred())
	str := fmt.Sprintf("{\"drySha\": \"%s\"}", strings.TrimSpace(sha))
	_, err = f.WriteString(str)
	Expect(err).NotTo(HaveOccurred())
	err = f.Close()
	Expect(err).NotTo(HaveOccurred())

	_, err = runGitCmd(ctx, gitPath, "add", "hydrator.metadata")
	Expect(err).NotTo(HaveOccurred())
	_, err = runGitCmd(ctx, gitPath, "commit", "-m", "second commit with real dry sha")
	Expect(err).NotTo(HaveOccurred())
	_, err = runGitCmd(ctx, gitPath, "push")
	Expect(err).NotTo(HaveOccurred())

	for _, environment := range []string{testBranchDevelopment, testBranchStaging, testBranchProduction} {
		_, err = runGitCmd(ctx, gitPath, "checkout", "--orphan", environment)
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(ctx, gitPath, "commit", "--allow-empty", "-m", "initial empty commit for "+environment)
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(ctx, gitPath, "push", "-u", "origin", environment)
		Expect(err).NotTo(HaveOccurred())
	}
	GinkgoLogr.Info("Git repository initialized for activePath", "path", gitPath)
}

// makeChangeAndHydrateRepoWithReferences clones the repo, pushes a dry commit to the default branch,
// then for each proposed branch writes hydrator.metadata with the given references, commits, and pushes.
func makeChangeAndHydrateRepoWithReferences(gitPath string, repo *promoterv1alpha1.GitRepository, dryCommitMessage string, hydratedCommitMessage string, references []promoterv1alpha1.RevisionReference) (string, string) {
	repoURL := testGitRepoCloneURL(repo)
	_, err := runGitCmd(ctx, gitPath, "clone", "--verbose", "--progress", "--filter=blob:none", repoURL, ".")
	Expect(err).NotTo(HaveOccurred())

	_, err = runGitCmd(ctx, gitPath, "config", "user.name", "testuser")
	Expect(err).NotTo(HaveOccurred())
	_, err = runGitCmd(ctx, gitPath, "config", "user.email", "testmail@test.com")
	Expect(err).NotTo(HaveOccurred())
	_, err = runGitCmd(ctx, gitPath, "config", "pull.rebase", "false")
	Expect(err).NotTo(HaveOccurred())

	for _, environment := range []string{testBranchDevelopment, testBranchStaging, testBranchProduction, "environment/development-next", "environment/staging-next", "environment/production-next"} {
		_, err = runGitCmd(ctx, gitPath, "checkout", "-B", environment, "origin/"+environment)
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(ctx, gitPath, "pull")
		Expect(err).NotTo(HaveOccurred())
	}

	defaultBranch, err := runGitCmd(ctx, gitPath, "rev-parse", "--abbrev-ref", "origin/HEAD")
	Expect(err).NotTo(HaveOccurred())
	defaultBranch, _ = strings.CutPrefix(strings.TrimSpace(defaultBranch), "origin/")

	_, err = runGitCmd(ctx, gitPath, "checkout", defaultBranch)
	Expect(err).NotTo(HaveOccurred())

	beforeSha, err := runGitCmd(ctx, gitPath, "rev-parse", defaultBranch)
	Expect(err).NotTo(HaveOccurred())
	beforeSha = strings.TrimSpace(beforeSha)

	f, err := os.Create(path.Join(gitPath, "manifests-fake.yaml"))
	Expect(err).NotTo(HaveOccurred())
	str := fmt.Sprintf("{\"time\": \"%s\"}", time.Now().Format(time.RFC3339Nano))
	_, err = f.WriteString(str)
	Expect(err).NotTo(HaveOccurred())
	err = f.Close()
	Expect(err).NotTo(HaveOccurred())
	_, err = runGitCmd(ctx, gitPath, "add", "manifests-fake.yaml")
	Expect(err).NotTo(HaveOccurred())
	if dryCommitMessage == "" {
		dryCommitMessage = "added fake manifests commit with timestamp"
	}
	_, err = runGitCmd(ctx, gitPath, "commit", "-m", dryCommitMessage)
	Expect(err).NotTo(HaveOccurred())
	_, err = runGitCmd(ctx, gitPath, "push", "-u", "origin", defaultBranch)
	Expect(err).NotTo(HaveOccurred())

	sendWebhookForPush(ctx, beforeSha, defaultBranch)

	sha, err := runGitCmd(ctx, gitPath, "rev-parse", defaultBranch)
	Expect(err).NotTo(HaveOccurred())
	sha = strings.TrimSpace(sha)
	// Matches the shipped pullRequest.template's trunc 5 on the dry SHA. Not `git rev-parse --short=5`, which
	// lengthens the prefix when 5 characters are ambiguous in this clone.
	shortSha := sha[:5]

	var subject string
	var body string
	parts := strings.SplitN(dryCommitMessage, "\n\n", 2)
	subject = parts[0]
	if len(parts) > 1 {
		body = parts[1]
	}

	for _, environment := range []string{"environment/development-next", "environment/staging-next", "environment/production-next"} {
		_, err = runGitCmd(ctx, gitPath, "checkout", "-B", environment, "origin/"+environment)
		Expect(err).NotTo(HaveOccurred())

		beforeBranchSha, err := runGitCmd(ctx, gitPath, "rev-parse", environment)
		Expect(err).NotTo(HaveOccurred())
		beforeBranchSha = strings.TrimSpace(beforeBranchSha)

		metadata := git.HydratorMetadata{
			RepoURL:    "", // Not used; SCM provider's HTTPS URL is used instead
			DrySha:     sha,
			Author:     "testuser <testmail@test.com>",
			Date:       metav1.Now(),
			Subject:    subject,
			Body:       body,
			References: references,
		}
		m, err := json.MarshalIndent(metadata, "", "\t")
		Expect(err).NotTo(HaveOccurred())

		f, err = os.Create(path.Join(gitPath, "hydrator.metadata"))
		Expect(err).NotTo(HaveOccurred())
		_, err = f.Write(m)
		Expect(err).NotTo(HaveOccurred())
		err = f.Close()
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(ctx, gitPath, "add", "hydrator.metadata")
		Expect(err).NotTo(HaveOccurred())

		f, err = os.Create(path.Join(gitPath, "manifests-fake.yaml"))
		Expect(err).NotTo(HaveOccurred())
		str = fmt.Sprintf("{\"time\": \"%s\"}", time.Now().Format(time.RFC3339Nano))
		_, err = f.WriteString(str)
		Expect(err).NotTo(HaveOccurred())
		err = f.Close()
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(ctx, gitPath, "add", "manifests-fake.yaml")
		Expect(err).NotTo(HaveOccurred())
		if hydratedCommitMessage == "" {
			_, err = runGitCmd(ctx, gitPath, "commit", "-m", "added pending commit from dry sha, "+sha+" from environment "+strings.TrimRight(environment, "-next"))
		} else {
			_, err = runGitCmd(ctx, gitPath, "commit", "-m", hydratedCommitMessage)
		}
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(ctx, gitPath, "push", "-u", "origin", environment)
		Expect(err).NotTo(HaveOccurred())

		sendWebhookForPush(ctx, beforeBranchSha, environment)
	}

	return sha, shortSha
}

func defaultHydratorReferences() []promoterv1alpha1.RevisionReference {
	return []promoterv1alpha1.RevisionReference{
		{
			Commit: &promoterv1alpha1.CommitMetadata{
				Author:  "upstream <upstream@example.com>",
				Date:    new(metav1.Now()),
				Subject: "This is a fix for an upstream issue",
				Body:    "This is a body of the commit",
				Sha:     "c4c862564afe56abf8cc8ac683eee3dc8bf96108",
				RepoURL: "https://github.com/upstream/repo",
			},
		},
	}
}

func badHydratorReferences() []promoterv1alpha1.RevisionReference {
	return []promoterv1alpha1.RevisionReference{
		{
			Commit: &promoterv1alpha1.CommitMetadata{
				Sha:     "not-a-valid-sha",
				RepoURL: "ftp://invalid.example.com/repo",
				Subject: "Bad ref",
			},
		},
	}
}

func makeChangeAndHydrateRepo(gitPath string, repo *promoterv1alpha1.GitRepository, dryCommitMessage string, hydratedCommitMessage string) (string, string) {
	return makeChangeAndHydrateRepoWithReferences(gitPath, repo, dryCommitMessage, hydratedCommitMessage, defaultHydratorReferences())
}

func makeChangeAndHydrateRepoWithBadHydratorReferences(gitPath string, repo *promoterv1alpha1.GitRepository, dryCommitMessage string, hydratedCommitMessage string) (string, string) {
	return makeChangeAndHydrateRepoWithReferences(gitPath, repo, dryCommitMessage, hydratedCommitMessage, badHydratorReferences())
}

// controllerConfigurationForTests returns the shipped ControllerConfiguration for a test environment's controllers.
// With faults injected, the shipped 5m slow delay would stall a spec whose reconciles hit maxFastAttempts errors in a
// row, so it retries well within the specs' timeouts instead.
func controllerConfigurationForTests() *promoterv1alpha1.ControllerConfiguration {
	GinkgoHelper()
	cc, err := loadShippedControllerConfigurationForTests(settings.ControllerConfigurationName)
	Expect(err).NotTo(HaveOccurred())
	if faultsInjected {
		cc = withSlowDelay(cc, "5s")
	}
	// The shipped configuration lists no resource kinds; the KubernetesResourceCommitStatus specs need
	// batch/v1 Job (immutable, PerSha) and core/v1 ConfigMap (mutable, InPlace).
	cc.Spec.KubernetesResourceCommitStatus.Resources = kubernetesResourceCommitStatusResourcesForTests()
	return cc
}

// kubernetesResourceCommitStatusResourcesForTests is the resource kind list the test ControllerConfiguration
// exposes to KubernetesResourceCommitStatus gates.
func kubernetesResourceCommitStatusResourcesForTests() []promoterv1alpha1.ResourceGroupVersionKind {
	return []promoterv1alpha1.ResourceGroupVersionKind{
		{Group: "batch", Version: "v1", Kind: "Job"},
		{Group: "", Version: "v1", Kind: "ConfigMap"},
	}
}

// ensureTemplateCRDsForTests generates the wrapped template CRDs for kubernetesResourceCommitStatusResourcesForTests
// against the envtest API server, mirroring what cmd/main.go does before the manager starts.
func ensureTemplateCRDsForTests(ctx context.Context, restCfg *rest.Config) {
	GinkgoHelper()
	generator, err := resourcetemplate.NewCRDGenerator(restCfg, GinkgoLogr.WithName("template-crds"))
	Expect(err).NotTo(HaveOccurred())
	Expect(generator.Ensure(ctx, kubernetesResourceCommitStatusResourcesForTests())).To(Succeed())
}

// withSlowDelay returns cc with every fastSlow rate limiter's slowDelay set to delay.
func withSlowDelay(cc *promoterv1alpha1.ControllerConfiguration, delay string) *promoterv1alpha1.ControllerConfiguration {
	GinkgoHelper()
	data, err := json.Marshal(cc)
	Expect(err).NotTo(HaveOccurred())
	var obj map[string]any
	Expect(json.Unmarshal(data, &obj)).To(Succeed())
	var walk func(v any)
	walk = func(v any) {
		switch v := v.(type) {
		case map[string]any:
			if _, ok := v["slowDelay"]; ok {
				v["slowDelay"] = delay
			}
			for _, child := range v {
				walk(child)
			}
		case []any:
			for _, child := range v {
				walk(child)
			}
		default:
			// Scalars have no children.
		}
	}
	walk(obj)
	data, err = json.Marshal(obj)
	Expect(err).NotTo(HaveOccurred())
	out := &promoterv1alpha1.ControllerConfiguration{}
	Expect(json.Unmarshal(data, out)).To(Succeed())
	return out
}

func runGitCmd(ctx context.Context, directory string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	var stdoutBuf bytes.Buffer
	var stderrBuf bytes.Buffer
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf
	cmd.Dir = directory

	cmd.Env = []string{
		"GIT_TERMINAL_PROMPT=0",
		// Exempt fixture traffic from scmserver fault rules, which are meant for the controllers.
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=http.extraHeader",
		"GIT_CONFIG_VALUE_0=" + scmserver.NoFaultHeader + ": 1",
	}
	if ca := os.Getenv("GIT_SSL_CAINFO"); ca != "" {
		cmd.Env = append(cmd.Env, "GIT_SSL_CAINFO="+ca)
	}
	if ca := os.Getenv("SSL_CERT_FILE"); ca != "" {
		cmd.Env = append(cmd.Env, "SSL_CERT_FILE="+ca)
	}

	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("failed to start git command: %w", err)
	}

	if err := cmd.Wait(); err != nil {
		if strings.Contains(stderrBuf.String(), "already exists and is not an empty directory") ||
			strings.Contains(stdoutBuf.String(), "nothing to commit, working tree clean") {
			return "", nil
		}
		return "", fmt.Errorf("failed to run git command: %s", stderrBuf.String())
	}

	return stdoutBuf.String(), nil
}

//nolint:unparam // length parameter is intentionally flexible for future use
func randomString(length int) string {
	const charset = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	result := make([]byte, length)

	for i := range result {
		result[i] = charset[rand.Intn(len(charset))]
	}

	return string(result)
}

// buildGitHubWebhookPayload constructs a GitHub webhook payload for push events
func buildGitHubWebhookPayload(beforeSha, ref string) string {
	payload := map[string]any{
		"before": beforeSha,
		"ref":    ref,
		"pusher": map[string]any{
			"name":  "test-user",
			"email": "test@example.com",
		},
	}
	payloadBytes, err := json.Marshal(payload)
	Expect(err).NotTo(HaveOccurred())
	return string(payloadBytes)
}

// sendWebhookForPush sends a webhook after a git push to simulate SCM provider behavior.
// When the suite targets scmserver, the server already delivers real provider-shaped push
// webhooks on git-receive-pack, so this is a no-op.
func sendWebhookForPush(ctx context.Context, sha, branch string) {
	if scmTarget.sendsOwnWebhooks() {
		return
	}
	// Build GitHub-style webhook payload
	payload := buildGitHubWebhookPayload(sha, "refs/heads/"+branch)

	// Send the webhook request
	webhookURL := fmt.Sprintf("http://localhost:%d/", webhookReceiverPort)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, webhookURL, bytes.NewBufferString(payload))
	if err != nil {
		// Don't fail the test if webhook fails - log it instead
		fmt.Printf("Failed to create webhook request: %v\n", err)
		return
	}

	// Set GitHub webhook headers
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Github-Event", "push")
	req.Header.Set("X-Github-Delivery", fmt.Sprintf("test-delivery-%d", time.Now().Unix()))

	// Send the request
	httpClient := &http.Client{Timeout: 5 * time.Second}
	resp, err := httpClient.Do(req)
	if err != nil {
		// Don't fail the test if webhook fails - log it instead
		fmt.Printf("Failed to send webhook request: %v\n", err)
		return
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusNoContent {
		fmt.Printf("Webhook receiver returned unexpected status code: %d\n", resp.StatusCode)
	}
}

// cloneTestRepo clones the test repo for gitRepo.Spec.Fake and configures git user. Returns the temp directory path.
func cloneTestRepo(ctx context.Context, repo *promoterv1alpha1.GitRepository) (gitPath string, err error) {
	gitPath, err = os.MkdirTemp("", "*")
	if err != nil {
		return "", fmt.Errorf("failed to create temp dir: %w", err)
	}

	repoURL := testGitRepoCloneURL(repo)
	_, err = runGitCmd(ctx, gitPath, "clone", "--verbose", "--progress", "--filter=blob:none", repoURL, ".")
	if err != nil {
		_ = os.RemoveAll(gitPath)
		return "", fmt.Errorf("failed to clone: %w", err)
	}

	_, err = runGitCmd(ctx, gitPath, "config", "user.name", "testuser")
	if err != nil {
		_ = os.RemoveAll(gitPath)
		return "", fmt.Errorf("failed to set user.name: %w", err)
	}

	_, err = runGitCmd(ctx, gitPath, "config", "user.email", "testmail@test.com")
	if err != nil {
		_ = os.RemoveAll(gitPath)
		return "", fmt.Errorf("failed to set user.email: %w", err)
	}

	return gitPath, nil
}

// makeDryCommit creates a new commit on the default branch (main) and returns the dry SHA.
// This simulates a developer pushing a change to the dry/source branch.
func makeDryCommit(ctx context.Context, gitPath, commitMessage string) (drySha string, err error) {
	// Fetch latest
	_, err = runGitCmd(ctx, gitPath, "fetch", "origin")
	if err != nil {
		return "", fmt.Errorf("failed to fetch: %w", err)
	}

	// Get default branch
	defaultBranch, err := runGitCmd(ctx, gitPath, "rev-parse", "--abbrev-ref", "origin/HEAD")
	if err != nil {
		return "", fmt.Errorf("failed to get default branch: %w", err)
	}
	defaultBranch = strings.TrimSpace(strings.TrimPrefix(defaultBranch, "origin/"))

	_, err = runGitCmd(ctx, gitPath, "checkout", defaultBranch)
	if err != nil {
		return "", fmt.Errorf("failed to checkout %s: %w", defaultBranch, err)
	}

	// Get the SHA before we make changes - this is the "before" SHA for the webhook
	beforeSha, err := runGitCmd(ctx, gitPath, "rev-parse", defaultBranch)
	if err != nil {
		return "", fmt.Errorf("failed to get before SHA: %w", err)
	}
	beforeSha = strings.TrimSpace(beforeSha)

	// Create a unique change
	manifestContent := fmt.Sprintf("{\"time\": \"%s\"}", time.Now().Format(time.RFC3339Nano))
	manifestPath := path.Join(gitPath, "manifests-fake.yaml")
	if err := os.WriteFile(manifestPath, []byte(manifestContent), 0o644); err != nil {
		return "", fmt.Errorf("failed to write manifests-fake.yaml: %w", err)
	}

	_, err = runGitCmd(ctx, gitPath, "add", "manifests-fake.yaml")
	if err != nil {
		return "", fmt.Errorf("failed to add files: %w", err)
	}

	if commitMessage == "" {
		commitMessage = "dry commit with timestamp"
	}
	_, err = runGitCmd(ctx, gitPath, "commit", "-m", commitMessage)
	if err != nil {
		return "", fmt.Errorf("failed to commit: %w", err)
	}

	_, err = runGitCmd(ctx, gitPath, "push", "-u", "origin", defaultBranch)
	if err != nil {
		return "", fmt.Errorf("failed to push: %w", err)
	}

	// Get the new dry SHA
	drySha, err = runGitCmd(ctx, gitPath, "rev-parse", defaultBranch)
	if err != nil {
		return "", fmt.Errorf("failed to get dry SHA: %w", err)
	}
	drySha = strings.TrimSpace(drySha)

	// Send webhook for the branch
	sendWebhookForPush(ctx, beforeSha, defaultBranch)

	return drySha, nil
}

// BatchedHydrationTarget describes one parallel hydrator run in hydrateEnvironmentsBatchedTargets.
type BatchedHydrationTarget struct {
	// Branch is the proposed (or environment) branch to push the hydrated commit to.
	Branch string
	// ActivePath scopes app manifests under a repository subdirectory. Like the Argo CD
	// source hydrator, hydration still writes root hydrator.metadata plus
	// <activePath>/hydrator.metadata when this is set.
	ActivePath string
	// BootstrapBranch is the remote branch to base the first commit on when Branch does not
	// exist on origin yet (typical for activePath proposed branches).
	BootstrapBranch string
	// DrySha is the dry commit SHA recorded in hydrator.metadata and the git note.
	DrySha string
}

// pushHydratedBranch fetches origin, checks out `branch` from its remote counterpart,
// writes root hydrator.metadata and manifests-fake.yaml, commits, and pushes.
func pushHydratedBranch(ctx context.Context, gitPath, branch, drySha, commitMessage string) (beforeSha, hydratedSha string, err error) {
	return pushHydratedBranchForPath(ctx, gitPath, branch, "", "", drySha, commitMessage)
}

// writeHydratorMetadataFiles writes hydrator.metadata like the Argo CD source hydrator:
// always at the repository root, and also at <activePath>/hydrator.metadata when activePath
// is set. Returns repository-relative paths to pass to git add.
func writeHydratorMetadataFiles(gitPath, activePath string, metadata []byte) ([]string, error) {
	paths := make([]string, 0, 2)
	paths = append(paths, "hydrator.metadata")
	if err := os.WriteFile(path.Join(gitPath, "hydrator.metadata"), metadata, 0o644); err != nil {
		return nil, fmt.Errorf("failed to write root hydrator.metadata: %w", err)
	}
	if activePath == "" {
		return paths, nil
	}
	if err := os.MkdirAll(path.Join(gitPath, activePath), 0o755); err != nil {
		return nil, fmt.Errorf("failed to create activePath directory %q: %w", activePath, err)
	}
	pathMetadata := path.Join(activePath, "hydrator.metadata")
	if err := os.WriteFile(path.Join(gitPath, pathMetadata), metadata, 0o644); err != nil {
		return nil, fmt.Errorf("failed to write %q hydrator.metadata: %w", activePath, err)
	}
	paths = append(paths, pathMetadata)
	return paths, nil
}

// pushHydratedBranchForPath is like pushHydratedBranch but scopes app manifests under
// activePath when set. Metadata is written at the repo root and under activePath (when
// set), matching the Argo CD source hydrator. When the target branch is missing on
// origin, it is created from bootstrapBranch (for example the shared active branch).
func pushHydratedBranchForPath(ctx context.Context, gitPath, branch, activePath, bootstrapBranch, drySha, commitMessage string) (beforeSha, hydratedSha string, err error) {
	_, err = runGitCmd(ctx, gitPath, "fetch", "origin")
	if err != nil {
		return "", "", fmt.Errorf("failed to fetch: %w", err)
	}

	checkoutRef := "origin/" + branch
	if _, revErr := runGitCmd(ctx, gitPath, "rev-parse", checkoutRef); revErr != nil {
		if bootstrapBranch == "" {
			return "", "", fmt.Errorf("failed to resolve branch %q: %w", branch, revErr)
		}
		checkoutRef = "origin/" + bootstrapBranch
	}

	_, err = runGitCmd(ctx, gitPath, "checkout", "-B", branch, checkoutRef)
	if err != nil {
		return "", "", fmt.Errorf("failed to checkout branch %s from %s: %w", branch, checkoutRef, err)
	}

	beforeSha, err = runGitCmd(ctx, gitPath, "rev-parse", branch)
	if err != nil {
		return "", "", fmt.Errorf("failed to get before SHA: %w", err)
	}
	beforeSha = strings.TrimSpace(beforeSha)

	metadata := git.HydratorMetadata{
		DrySha:  drySha,
		Author:  "testuser <testmail@test.com>",
		Date:    metav1.Now(),
		Subject: commitMessage,
	}
	m, err := json.MarshalIndent(metadata, "", "\t")
	if err != nil {
		return "", "", fmt.Errorf("failed to marshal metadata: %w", err)
	}

	metadataPaths, err := writeHydratorMetadataFiles(gitPath, activePath, m)
	if err != nil {
		return "", "", err
	}

	manifestRelPath := "manifests-fake.yaml"
	if activePath != "" {
		if err := os.MkdirAll(path.Join(gitPath, activePath), 0o755); err != nil {
			return "", "", fmt.Errorf("failed to create activePath directory %q: %w", activePath, err)
		}
		manifestRelPath = path.Join(activePath, "manifests-fake.yaml")
	}

	manifestContent := fmt.Sprintf("{\"drySha\": \"%s\", \"time\": \"%s\"}", drySha, time.Now().Format(time.RFC3339Nano))
	if activePath != "" {
		manifestContent = fmt.Sprintf("{\"drySha\": \"%s\", \"activePath\": \"%s\", \"time\": \"%s\"}", drySha, activePath, time.Now().Format(time.RFC3339Nano))
	}
	if err := os.WriteFile(path.Join(gitPath, manifestRelPath), []byte(manifestContent), 0o644); err != nil {
		return "", "", fmt.Errorf("failed to write manifests-fake.yaml: %w", err)
	}

	addArgs := append([]string{"add"}, append(metadataPaths, manifestRelPath)...)
	_, err = runGitCmd(ctx, gitPath, addArgs...)
	if err != nil {
		return "", "", fmt.Errorf("failed to add hydrated files: %w", err)
	}

	if commitMessage == "" {
		commitMessage = fmt.Sprintf("hydrate %s for dry sha %s", branch, drySha)
	}
	_, err = runGitCmd(ctx, gitPath, "commit", "-m", commitMessage)
	if err != nil {
		return "", "", fmt.Errorf("failed to commit: %w", err)
	}

	_, err = runGitCmd(ctx, gitPath, "push", "-u", "origin", branch)
	if err != nil {
		return "", "", fmt.Errorf("failed to push: %w", err)
	}

	hydratedSha, err = runGitCmd(ctx, gitPath, "rev-parse", branch)
	if err != nil {
		return "", "", fmt.Errorf("failed to get hydrated SHA: %w", err)
	}
	hydratedSha = strings.TrimSpace(hydratedSha)
	return beforeSha, hydratedSha, nil
}

// pushHydratedBranchWithMetadataAtOnly hydrates a branch but writes hydrator.metadata only at
// metadataRelPath. Use this to simulate a hydrator that writes metadata outside the path
// promoter reads (repo root when activePath is unset, or activePath when it is set).
// The branch is always created from bootstrapBranch so an existing proposed branch cannot
// inherit root hydrator.metadata from test fixture setup.
func pushHydratedBranchWithMetadataAtOnly(ctx context.Context, gitPath, branch, bootstrapBranch, metadataRelPath, drySha, commitMessage string) (beforeSha, hydratedSha string, err error) {
	if bootstrapBranch == "" {
		return "", "", errors.New("bootstrapBranch is required")
	}

	_, err = runGitCmd(ctx, gitPath, "fetch", "origin")
	if err != nil {
		return "", "", fmt.Errorf("failed to fetch: %w", err)
	}

	_, err = runGitCmd(ctx, gitPath, "checkout", "-B", branch, "origin/"+bootstrapBranch)
	if err != nil {
		return "", "", fmt.Errorf("failed to checkout branch %s from origin/%s: %w", branch, bootstrapBranch, err)
	}

	// Bootstrap branches from setupInitialTestGitRepoOnServer can carry root hydrator.metadata
	// from the main branch when orphan environment branches were created. Drop it so the new
	// commit contains metadata only at metadataRelPath.
	if err := os.Remove(path.Join(gitPath, "hydrator.metadata")); err != nil && !os.IsNotExist(err) {
		return "", "", fmt.Errorf("failed to remove root hydrator.metadata: %w", err)
	}
	_, _ = runGitCmd(ctx, gitPath, "rm", "--cached", "-f", "hydrator.metadata")

	beforeSha, err = runGitCmd(ctx, gitPath, "rev-parse", branch)
	if err != nil {
		return "", "", fmt.Errorf("failed to get before SHA: %w", err)
	}
	beforeSha = strings.TrimSpace(beforeSha)

	metadata := git.HydratorMetadata{
		DrySha:  drySha,
		Author:  "testuser <testmail@test.com>",
		Date:    metav1.Now(),
		Subject: commitMessage,
	}
	m, err := json.MarshalIndent(metadata, "", "\t")
	if err != nil {
		return "", "", fmt.Errorf("failed to marshal metadata: %w", err)
	}

	if err := os.MkdirAll(path.Join(gitPath, path.Dir(metadataRelPath)), 0o755); err != nil {
		return "", "", fmt.Errorf("failed to create metadata directory: %w", err)
	}
	if err := os.WriteFile(path.Join(gitPath, metadataRelPath), m, 0o644); err != nil {
		return "", "", fmt.Errorf("failed to write %q: %w", metadataRelPath, err)
	}
	if err := os.WriteFile(path.Join(gitPath, "manifests-fake.yaml"), []byte("hydrated: true\n"), 0o644); err != nil {
		return "", "", fmt.Errorf("failed to write manifests-fake.yaml: %w", err)
	}

	_, err = runGitCmd(ctx, gitPath, "add", metadataRelPath, "manifests-fake.yaml")
	if err != nil {
		return "", "", fmt.Errorf("failed to add hydrated files: %w", err)
	}

	if commitMessage == "" {
		commitMessage = fmt.Sprintf("hydrate %s for dry sha %s", branch, drySha)
	}
	_, err = runGitCmd(ctx, gitPath, "commit", "-m", commitMessage)
	if err != nil {
		return "", "", fmt.Errorf("failed to commit: %w", err)
	}

	_, err = runGitCmd(ctx, gitPath, "push", "-u", "origin", branch)
	if err != nil {
		return "", "", fmt.Errorf("failed to push: %w", err)
	}

	hydratedSha, err = runGitCmd(ctx, gitPath, "rev-parse", branch)
	if err != nil {
		return "", "", fmt.Errorf("failed to get hydrated SHA: %w", err)
	}
	hydratedSha = strings.TrimSpace(hydratedSha)
	return beforeSha, hydratedSha, nil
}

// gitShowPathAtRef returns the contents of repoRelativePath at the given git revision (e.g. origin/branch).
func gitShowPathAtRef(ctx context.Context, gitPath, revision, repoRelativePath string) (string, error) {
	stdout, err := runGitCmd(ctx, gitPath, "show", revision+":"+repoRelativePath)
	if err != nil {
		return "", fmt.Errorf("failed to show %q at %q: %w", repoRelativePath, revision, err)
	}
	return strings.TrimSpace(stdout), nil
}

// hydrateEnvironment hydrates a single environment branch with a new commit containing
// hydrator.metadata and a git note. This simulates what a hydrator does.
//
// The note is pushed immediately after the branch and the controller-facing
// webhook is fired only once the note has landed, so observers never see an
// in-flight "new branch, stale note" state. Use hydrateEnvironmentsBatched if
// you want to expose that timing window.
func hydrateEnvironment(ctx context.Context, gitPath, branch, drySha, commitMessage string) error {
	beforeSha, hydratedSha, err := pushHydratedBranch(ctx, gitPath, branch, drySha, commitMessage)
	if err != nil {
		return err
	}

	if err := pushGitNote(ctx, gitPath, hydratedSha, drySha); err != nil {
		return err
	}

	sendWebhookForPush(ctx, beforeSha, branch)
	return nil
}

// hydrateEnvironmentsBatched hydrates each branch in two phases to simulate
// note-propagation lag observable by the controller:
//
//  1. In parallel (one goroutine per branch, each with its own clone): write
//     the new hydrated commit, push it, and fire the branch-push webhook. The
//     controller starts reconciling on each new branch but cannot yet read the
//     note for the new hydrated commit.
//  2. Sleep for noteDelay so the controller's reconciles in the gap operate on
//     the (now-stale) Note.DrySha from any previous hydration of the branch.
//  3. In parallel (reusing each goroutine's phase-1 clone): push the git note
//     for its new hydrated commit.
//
// This shape exposes ordering bugs (e.g. PR #1428 — stale Status.Proposed.Note
// retained when a new hydrated commit has no note yet) that the per-branch
// hydrateEnvironment helper masks because it always publishes the note before
// firing the webhook. The parallelism also models real-world hydrators that
// run independently per environment, firing their webhooks at roughly the same
// wall clock time rather than serialized by the test harness.
//
// Each goroutine is given its own clone of `repo` because git's working tree
// cannot safely host multiple concurrent checkouts/commits on the same path.
//
// noteDelay = 0 collapses phases 1 and 2 with no artificial pause but still
// delivers the controller a webhook before the matching note.
func hydrateEnvironmentsBatched(ctx context.Context, repo *promoterv1alpha1.GitRepository, branches []string, drySha, commitMessage string, noteDelay time.Duration) error {
	targets := make([]BatchedHydrationTarget, len(branches))
	for i, branch := range branches {
		targets[i] = BatchedHydrationTarget{
			Branch: branch,
			DrySha: drySha,
		}
	}
	return hydrateEnvironmentsBatchedTargets(ctx, repo, targets, commitMessage, noteDelay)
}

// hydrateEnvironmentsBatchedTargets hydrates each target in two phases (see hydrateEnvironmentsBatched).
// Each target may specify its own dry SHA, activePath, and bootstrap branch for first-time proposed refs.
func hydrateEnvironmentsBatchedTargets(ctx context.Context, repo *promoterv1alpha1.GitRepository, targets []BatchedHydrationTarget, commitMessage string, noteDelay time.Duration) error {
	type pushed struct {
		target      BatchedHydrationTarget
		beforeSha   string
		hydratedSha string
		gitPath     string
	}
	hydrated := make([]pushed, len(targets))

	g, gctx := errgroup.WithContext(ctx)
	for i := range targets {
		target := targets[i]
		g.Go(func() error {
			gp, err := cloneTestRepo(gctx, repo)
			if err != nil {
				return fmt.Errorf("failed to clone for branch %q: %w", target.Branch, err)
			}
			beforeSha, hydratedSha, err := pushHydratedBranchForPath(
				gctx, gp, target.Branch, target.ActivePath, target.BootstrapBranch, target.DrySha, commitMessage,
			)
			if err != nil {
				return fmt.Errorf("failed to push hydrated branch %q: %w", target.Branch, err)
			}
			hydrated[i] = pushed{target: target, beforeSha: beforeSha, hydratedSha: hydratedSha, gitPath: gp}
			sendWebhookForPush(gctx, beforeSha, target.Branch)
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return fmt.Errorf("failed to push hydrated branches: %w", err)
	}

	if noteDelay > 0 {
		time.Sleep(noteDelay)
	}

	g2, gctx2 := errgroup.WithContext(ctx)
	for _, h := range hydrated {
		g2.Go(func() error {
			if err := pushGitNoteWithRetry(gctx2, h.gitPath, h.hydratedSha, h.target.DrySha); err != nil {
				return fmt.Errorf("failed to push git note for branch %q: %w", h.target.Branch, err)
			}
			// Intentionally NO webhook here. Real SCMs do not emit webhooks when git
			// notes are pushed (only on ref/branch updates), so faking one would let
			// tests pass for the wrong reason and mask the controller's real note-sync
			// behavior. In production a freshly landed note becomes visible in status
			// only via (a) a later branch-push webhook, (b) PromotionStrategy's
			// enqueueOutOfSyncCTPs nudge, or (c) the periodic CTP requeue
			// (changeTransferPolicy.workQueue.requeueDuration, shipped default 5m).
			// Tests that need a note reflected promptly must nudge reconciliation
			// in-process via enqueueCTP (the same mechanism enqueueOutOfSyncCTPs uses),
			// rather than relying on a webhook that an SCM would never send.
			return nil
		})
	}
	if err := g2.Wait(); err != nil {
		return fmt.Errorf("failed to push git notes: %w", err)
	}
	return nil
}

// notePushBackoff is the backoff schedule for pushGitNoteWithRetry. 16 steps
// at ~50-100ms each (50ms base + uniform 0-50ms jitter, no exponential growth)
// gives roughly a 1s budget — long enough for concurrent hydrators to settle
// against the gitkit fake remote's ref lock, short enough to surface real
// failures quickly.
var notePushBackoff = wait.Backoff{
	Steps:    16,
	Duration: 50 * time.Millisecond,
	Factor:   1.0,
	Jitter:   1.0,
}

// pushGitNoteWithRetry wraps pushGitNote with bounded retries on the
// transient races that occur when multiple concurrent hydrators push to the
// same notes ref:
//
//   - "fetch first" / "non-fast-forward": the local ref is behind because
//     another writer pushed a competing note first.
//   - "remote rejected" + "cannot lock ref": the gitkit fake remote serializes
//     ref updates with a lock and rejects with this message when the lock is
//     contended.
//
// Each retry re-fetches the remote notes ref (inside pushGitNote) before
// re-adding the note locally, so the local ref converges with whatever the
// previous winner pushed.
func pushGitNoteWithRetry(ctx context.Context, gitPath, commitSha, drySha string) error {
	return retry.OnError(notePushBackoff, isRetryableNotePushError, func() error { //nolint:wrapcheck // OnError returns the last pushGitNote error which is already wrapped
		return pushGitNote(ctx, gitPath, commitSha, drySha)
	})
}

// isRetryableNotePushError returns true for the transient race conditions a
// concurrent notes-ref push can hit against the test git server. Anything
// else is treated as fatal so genuine bugs aren't masked by silent retries.
func isRetryableNotePushError(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "fetch first") ||
		strings.Contains(msg, "non-fast-forward") ||
		strings.Contains(msg, "cannot lock ref") ||
		strings.Contains(msg, "remote rejected")
}

// pushGitNote adds a git note to a commit and pushes it to origin.
//
// `git clone` does not fetch refs/notes/* by default, so a fresh clone will
// have an empty local notes ref even if the remote already has notes from a
// previous run. If we just `git notes add` and `git push`, the local ref
// becomes a brand-new commit chain unrelated to the remote, and the push is
// rejected ("fetch first" / non-fast-forward). To match what a well-behaved
// hydrator must do (and what the controller's FetchNotes already does), we
// force-fetch the notes ref into our local clone before mutating it.
//
// pushGitNote does not artificially delay; if you want to simulate
// note-propagation lag relative to the branch push, sleep in the caller (see
// hydrateEnvironmentsBatched) instead of inside this helper.
func pushGitNote(ctx context.Context, gitPath, commitSha, drySha string) error {
	err := fetchNotesRef(ctx, gitPath)
	if err != nil {
		return err
	}
	noteContent := fmt.Sprintf(`{"drySha": "%s"}`, drySha)
	_, err = runGitCmd(ctx, gitPath, "notes", "--ref="+git.HydratorNotesRef, "add", "-f", "-m", noteContent, commitSha)
	if err != nil {
		return fmt.Errorf("failed to add git note: %w", err)
	}
	_, err = runGitCmd(ctx, gitPath, "push", "origin", git.HydratorNotesRef)
	if err != nil {
		return fmt.Errorf("failed to push git notes: %w", err)
	}
	return nil
}

// restoreActiveBranchViaGit writes a restore commit the same way RestoreActiveBranch does, but
// only with git CLI: a new commit parented on the current active tip whose tree matches restoreTo,
// Promoter-restored-from in the message and promotion-history note, then note push + branch push.
// Fires a webhook with the pre-restore tip so CTP reconciles. Returns the restore commit SHA.
func restoreActiveBranchViaGit(ctx context.Context, gitPath, activeBranch, restoreTo string) string {
	GinkgoHelper()

	_, err := runGitCmd(ctx, gitPath, "fetch", "origin", activeBranch)
	Expect(err).NotTo(HaveOccurred())
	activeTip, err := runGitCmd(ctx, gitPath, "rev-parse", "origin/"+activeBranch)
	Expect(err).NotTo(HaveOccurred())
	activeTip = strings.TrimSpace(activeTip)

	tree, err := runGitCmd(ctx, gitPath, "rev-parse", restoreTo+"^{tree}")
	Expect(err).NotTo(HaveOccurred())
	tree = strings.TrimSpace(tree)

	short := restoreTo
	if len(short) > 7 {
		short = short[:7]
	}
	message := fmt.Sprintf("Restore %s to %s\n\n%s: %s\n", activeBranch, short, constants.TrailerRestoredFrom, restoreTo)
	restoreSha, err := runGitCmd(ctx, gitPath, "commit-tree", tree, "-p", activeTip, "-m", message)
	Expect(err).NotTo(HaveOccurred())
	restoreSha = strings.TrimSpace(restoreSha)

	notePayload, err := json.Marshal(map[string][]string{
		constants.TrailerRestoredFrom: {restoreTo},
	})
	Expect(err).NotTo(HaveOccurred())

	_, err = runGitCmd(ctx, gitPath, "fetch", "origin", "+"+git.PromoterHistoryNotesRef+":"+git.PromoterHistoryNotesRef)
	if err != nil && !strings.Contains(err.Error(), "couldn't find remote ref") {
		Expect(err).NotTo(HaveOccurred())
	}
	_, err = runGitCmd(ctx, gitPath, "notes", "--ref="+git.PromoterHistoryNotesRef, "add", "-f", "-m", string(notePayload), restoreSha)
	Expect(err).NotTo(HaveOccurred())
	_, err = runGitCmd(ctx, gitPath, "push", "origin", git.PromoterHistoryNotesRef+":"+git.PromoterHistoryNotesRef)
	Expect(err).NotTo(HaveOccurred())

	lease := "refs/heads/" + activeBranch + ":" + activeTip
	refspec := restoreSha + ":refs/heads/" + activeBranch
	_, err = runGitCmd(ctx, gitPath, "push", "--force-with-lease="+lease, "origin", refspec)
	Expect(err).NotTo(HaveOccurred())

	sendWebhookForPush(ctx, activeTip, activeBranch)
	return restoreSha
}

// unblockRestoreViaGit stamps Promoter-restore-unblocked-at on restoreSha's promotion-history note
// via git notes only (no RestoreActiveCommit, no UnblockRestore Go helper). Callers should enqueue
// CTP afterward: SCMs do not webhook on notes pushes.
func unblockRestoreViaGit(ctx context.Context, gitPath, restoreSha string, at time.Time) {
	GinkgoHelper()

	_, err := runGitCmd(ctx, gitPath, "fetch", "origin", "+"+git.PromoterHistoryNotesRef+":"+git.PromoterHistoryNotesRef)
	Expect(err).NotTo(HaveOccurred())

	trailers := map[string][]string{}
	raw, showErr := runGitCmd(ctx, gitPath, "notes", "--ref="+git.PromoterHistoryNotesRef, "show", restoreSha)
	if showErr == nil && strings.TrimSpace(raw) != "" {
		Expect(json.Unmarshal([]byte(raw), &trailers)).To(Succeed())
	}
	trailers[constants.TrailerRestoreUnblockedAt] = []string{at.UTC().Format(time.RFC3339)}
	payload, err := json.Marshal(trailers)
	Expect(err).NotTo(HaveOccurred())

	_, err = runGitCmd(ctx, gitPath, "notes", "--ref="+git.PromoterHistoryNotesRef, "add", "-f", "-m", string(payload), restoreSha)
	Expect(err).NotTo(HaveOccurred())
	_, err = runGitCmd(ctx, gitPath, "push", "origin", git.PromoterHistoryNotesRef+":"+git.PromoterHistoryNotesRef)
	Expect(err).NotTo(HaveOccurred())
}

// fetchNotesRef force-fetches the hydrator notes ref from origin into the
// local clone. It tolerates the case where the remote does not yet have the
// notes ref (first hydrator run on a brand-new repo).
func fetchNotesRef(ctx context.Context, gitPath string) error {
	refspec := "+" + git.HydratorNotesRef + ":" + git.HydratorNotesRef
	_, err := runGitCmd(ctx, gitPath, "fetch", "origin", refspec)
	if err != nil {
		// The remote may simply not have the notes ref yet; that is not an
		// error for a hydrator that is about to create the first note.
		if strings.Contains(err.Error(), "couldn't find remote ref") {
			return nil
		}
		return fmt.Errorf("failed to fetch git notes ref: %w", err)
	}
	return nil
}

// addNoteToEnvironment adds a git note to an existing hydrated commit without creating a new commit.
// This simulates the hydrator where manifests haven't changed.
// We do not send a webhook to trigger reconciliation, because github and other SCM providers do not support webhooks for git notes.
func addNoteToEnvironment(ctx context.Context, gitPath, branch, drySha string) (err error) {
	// Fetch latest
	_, err = runGitCmd(ctx, gitPath, "fetch", "origin")
	if err != nil {
		return fmt.Errorf("failed to fetch: %w", err)
	}

	// Get the current hydrated SHA from the branch
	hydratedSha, err := runGitCmd(ctx, gitPath, "rev-parse", "origin/"+branch)
	if err != nil {
		return fmt.Errorf("failed to get hydrated SHA: %w", err)
	}
	hydratedSha = strings.TrimSpace(hydratedSha)

	// Add git note to the existing commit
	return pushGitNote(ctx, gitPath, hydratedSha, drySha)
}

// rehydrateEnvironmentWithoutDryChange simulates a hydrator re-rendering the DRY commit it already
// hydrated (for example, Argo CD 3.7+ after an upgrade or a remote chart change): it pushes a new
// hydrated commit that changes manifests (writes relPath with content) but leaves hydrator.metadata
// untouched, so the commit still names the old dry SHA. The new commit gets a git note for that
// same dry SHA and a branch-push webhook. Returns the new hydrated commit SHA.
func rehydrateEnvironmentWithoutDryChange(ctx context.Context, gitPath, branch, relPath, content string) (hydratedSha string, err error) {
	if _, err = runGitCmd(ctx, gitPath, "fetch", "origin"); err != nil {
		return "", fmt.Errorf("failed to fetch: %w", err)
	}
	if _, err = runGitCmd(ctx, gitPath, "checkout", "-B", branch, "origin/"+branch); err != nil {
		return "", fmt.Errorf("failed to checkout branch %s: %w", branch, err)
	}
	beforeSha, err := runGitCmd(ctx, gitPath, "rev-parse", branch)
	if err != nil {
		return "", fmt.Errorf("failed to get before SHA: %w", err)
	}
	beforeSha = strings.TrimSpace(beforeSha)

	rawMetadata, err := os.ReadFile(path.Join(gitPath, "hydrator.metadata"))
	if err != nil {
		return "", fmt.Errorf("failed to read hydrator.metadata: %w", err)
	}
	var metadata git.HydratorMetadata
	if err = json.Unmarshal(rawMetadata, &metadata); err != nil {
		return "", fmt.Errorf("failed to parse hydrator.metadata: %w", err)
	}

	if err = os.WriteFile(path.Join(gitPath, relPath), []byte(content), 0o644); err != nil {
		return "", fmt.Errorf("failed to write %s: %w", relPath, err)
	}
	if _, err = runGitCmd(ctx, gitPath, "add", relPath); err != nil {
		return "", fmt.Errorf("failed to add %s: %w", relPath, err)
	}
	if _, err = runGitCmd(ctx, gitPath, "commit", "-m", "re-hydrate "+branch+" for unchanged dry sha "+metadata.DrySha); err != nil {
		return "", fmt.Errorf("failed to commit: %w", err)
	}
	if _, err = runGitCmd(ctx, gitPath, "push", "origin", branch); err != nil {
		return "", fmt.Errorf("failed to push: %w", err)
	}
	hydratedSha, err = runGitCmd(ctx, gitPath, "rev-parse", branch)
	if err != nil {
		return "", fmt.Errorf("failed to get hydrated SHA: %w", err)
	}
	hydratedSha = strings.TrimSpace(hydratedSha)

	if err = pushGitNote(ctx, gitPath, hydratedSha, metadata.DrySha); err != nil {
		return "", err
	}
	sendWebhookForPush(ctx, beforeSha, branch)
	return hydratedSha, nil
}

func createKubeConfig(cfg *rest.Config) ([]byte, error) {
	name := "cluster"
	apiConfig := api.Config{
		Clusters: map[string]*api.Cluster{
			name: {
				Server:                   cfg.Host,
				CertificateAuthorityData: cfg.CAData,
			},
		},
		AuthInfos: map[string]*api.AuthInfo{
			name: {
				ClientCertificateData: cfg.CertData,
				ClientKeyData:         cfg.KeyData,
				Token:                 cfg.BearerToken,
			},
		},
		Contexts: map[string]*api.Context{
			name: {
				Cluster:  name,
				AuthInfo: name,
			},
		},
		CurrentContext: name,
	}

	data, err := clientcmd.Write(apiConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to write kubeconfig: %w", err)
	}
	return data, nil
}

func createKubeconfigSecret(ctx context.Context, name string, namespace string, cfg *rest.Config, cl client.Client) error {
	kubeconfigData, err := createKubeConfig(cfg)
	if err != nil {
		return err
	}

	secret := &corev1.Secret{
		Name:      name,
		Namespace: namespace,
		Labels: map[string]string{
			constants.KubeconfigSecretLabel: "true",
		},
	}
	secret.Data = map[string][]byte{
		constants.KubeconfigSecretKey: kubeconfigData,
	}
	if err := cl.Create(ctx, secret); err != nil {
		return fmt.Errorf("failed to create kubeconfig secret %s/%s: %w", namespace, name, err)
	}
	return nil
}

func createAndStartTestEnv() (*envtest.Environment, *rest.Config, client.Client) {
	env, cfg := startTestEnv(
		filepath.Join("..", "..", "config", "crd", "bases"),
		filepath.Join("..", "..", "test", "external_crds"),
	)

	cl, err := client.New(cfg, client.Options{Scheme: scheme})
	Expect(err).NotTo(HaveOccurred())
	Expect(cl).NotTo(BeNil())

	return env, cfg, cl
}

// envtestStartAttempts is how many fresh control planes startTestEnv tries before failing the spec.
const envtestStartAttempts = 3

// startTestEnv starts an envtest control plane with the CRDs in crdPaths installed.
//
// envtest gives a new API server a fixed 5s to create the default namespace, and that limit is not
// configurable. On a loaded runner (several Ginkgo processes, each with its own control planes, plus
// the scmserver) a control plane started mid-suite can miss it. A failed Start may leave etcd and
// kube-apiserver running and leaves state on the Environment, so each retry stops the failed one and
// builds a fresh one.
func startTestEnv(crdPaths ...string) (*envtest.Environment, *rest.Config) {
	var err error
	for attempt := 1; attempt <= envtestStartAttempts; attempt++ {
		env := &envtest.Environment{
			UseExistingCluster:       new(false),
			CRDDirectoryPaths:        crdPaths,
			ErrorIfCRDPathMissing:    true,
			ControlPlaneStopTimeout:  1 * time.Minute,
			AttachControlPlaneOutput: false,

			// The BinaryAssetsDirectory is only required if you want to run the tests directly
			// without call the makefile target test. If not informed it will look for the
			// default path defined in controller-runtime which is /usr/local/kubebuilder/.
			// Note that you must have the required binaries setup under the bin directory to perform
			// the tests directly. When we run make test it will be setup and used automatically.
			BinaryAssetsDirectory: filepath.Join("..", "..", "bin", "k8s",
				fmt.Sprintf("1.31.0-%s-%s", goruntime.GOOS, goruntime.GOARCH)),
		}

		var cfg *rest.Config
		cfg, err = env.Start()
		if err == nil {
			Expect(cfg).NotTo(BeNil())
			return env, cfg
		}
		GinkgoWriter.Printf("envtest start attempt %d/%d failed: %v\n", attempt, envtestStartAttempts, err)
		if stopErr := env.Stop(); stopErr != nil {
			GinkgoWriter.Printf("stopping the failed envtest control plane: %v\n", stopErr)
		}
	}
	Expect(err).NotTo(HaveOccurred(), "envtest failed to start after %d attempts", envtestStartAttempts)
	return nil, nil
}

// unmarshalYaml unmarshals a YAML string into the target struct using JSON decoding. It disallows unknown fields. Using
// JSON decoding allows us to leverage the JSON decoder's DisallowUnknownFields feature. The YAML unmarshaller would
// require yaml tags on all structs, and we'd like to avoid adding those.
func unmarshalYamlStrict(yamlData string, target any) error {
	d := map[string]any{}
	err := yaml.Unmarshal([]byte(yamlData), &d)
	if err != nil {
		return fmt.Errorf("failed to unmarshal YAML: %w", err)
	}
	jsonData, err := json.Marshal(d)
	if err != nil {
		return fmt.Errorf("failed to marshal YAML to JSON: %w", err)
	}
	u := json.NewDecoder(bytes.NewBuffer(jsonData))
	u.DisallowUnknownFields()
	err = u.Decode(target)
	if err != nil {
		return fmt.Errorf("failed to unmarshal JSON to target: %w", err)
	}
	return nil
}
