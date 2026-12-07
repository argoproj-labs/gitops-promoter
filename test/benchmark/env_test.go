package benchmark

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.uber.org/zap/zapcore"
	"gopkg.in/yaml.v3"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	promotercache "github.com/argoproj-labs/gitops-promoter/internal/cache"
	"github.com/argoproj-labs/gitops-promoter/internal/controller"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
	"github.com/argoproj-labs/gitops-promoter/internal/utils/gitpaths"
	"github.com/argoproj-labs/gitops-promoter/internal/webhookreceiver"
	"github.com/argoproj-labs/gitops-promoter/test/scmserver"
)

const (
	benchNamespace = "default"
	benchToken     = "bench-token"
	benchProvider  = scmserver.Gitea
)

// bench is one running benchmark environment: the SCM server, the API server and the controllers.
type bench struct {
	t          *testing.T
	srv        *scmserver.Server
	env        *envtest.Environment
	cfg        *rest.Config
	k8s        client.Client
	mgr        ctrl.Manager
	enqueueCTP controller.CTPEnqueueFunc
	cc         *promoterv1alpha1.ControllerConfiguration
	tracker    *tracker
	caFile     string
	logFile    *os.File
	webhookURL string
	p          params
}

// newBench starts the SCM server, envtest and the controllers. Everything is stopped by t.Cleanup.
func newBench(ctx context.Context, t *testing.T, p params) *bench {
	t.Helper()
	b := &bench{t: t, p: p}

	// The controller image has no global or system git configuration. Ignore the developer's, which may sign
	// commits or turn on push negotiation and change what every git command costs.
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

	logPath := filepath.Join(p.out, p.label+"-"+p.scenario+".log")
	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatalf("create log file: %v", err)
	}
	b.logFile = logFile
	t.Cleanup(func() { _ = logFile.Close() })
	logf.SetLogger(zap.New(zap.WriteTo(logFile), zap.Level(p.logLevel), func(o *zap.Options) {
		o.TimeEncoder = zapcore.RFC3339NanoTimeEncoder
	}))

	b.startSCMServer(ctx)
	b.startControlPlane()
	b.startControllers(ctx)
	return b
}

func (b *bench) startSCMServer(ctx context.Context) {
	t := b.t
	srv, err := scmserver.New(ctx, scmserver.Options{})
	if err != nil {
		t.Fatalf("create scm server: %v", err)
	}
	// Trust the server the way the controller does: SSL_CERT_FILE feeds Go's HTTP clients and GIT_SSL_CAINFO the git
	// subprocesses. Keep whatever bundle was configured before so other TLS (none is expected) keeps working.
	bundle := srv.CAPEM()
	if prev := os.Getenv("SSL_CERT_FILE"); prev != "" {
		if data, err := os.ReadFile(prev); err == nil {
			bundle = append(append(data, '\n'), bundle...)
		}
	}
	b.caFile = filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(b.caFile, bundle, 0o600); err != nil {
		t.Fatalf("write CA bundle: %v", err)
	}
	t.Setenv("SSL_CERT_FILE", b.caFile)
	t.Setenv("GIT_SSL_CAINFO", b.caFile)
	if err := utils.ConfigureDefaultHTTPTransport(); err != nil {
		t.Fatalf("configure HTTP transport: %v", err)
	}

	if err := srv.Start(ctx); err != nil {
		t.Fatalf("start scm server: %v", err)
	}
	t.Cleanup(func() {
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	})
	if err := srv.AddCredential(scmserver.Credential{Provider: benchProvider, Token: benchToken}); err != nil {
		t.Fatalf("add credential: %v", err)
	}
	behavior := scmserver.DefaultBehavior(benchProvider)
	behavior.MergeabilityDelay = scmserver.D(0)
	behavior.RateLimit = 0
	behavior.Latency = scmserver.D(b.p.scmLatency)
	srv.SetBehavior(benchProvider, behavior)
	b.srv = srv
}

func (b *bench) startControlPlane() {
	t := b.t
	b.env = &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := b.env.Start()
	if err != nil {
		t.Fatalf("start envtest (is KUBEBUILDER_ASSETS set? use make benchmark): %v", err)
	}
	t.Cleanup(func() { _ = b.env.Stop() })
	// Match the controller binary: ctrl.GetConfigOrDie leaves QPS at -1, which turns off client-side throttling and
	// leaves flow control to the API server. envtest's config would otherwise get client-go's default of 5 QPS.
	cfg.QPS = -1
	b.cfg = cfg
	k8s, err := client.New(cfg, client.Options{Scheme: utils.GetScheme()})
	if err != nil {
		t.Fatalf("create client: %v", err)
	}
	b.k8s = k8s
}

func (b *bench) startControllers(ctx context.Context) {
	t := b.t

	cc, err := b.controllerConfiguration()
	if err != nil {
		t.Fatalf("controller configuration: %v", err)
	}
	b.cc = cc
	if err := b.k8s.Create(ctx, cc.DeepCopy()); err != nil {
		t.Fatalf("create ControllerConfiguration: %v", err)
	}
	if err := settings.BootstrapControllerInstanceID(ctx, b.cfg, benchNamespace); err != nil {
		t.Fatalf("bootstrap instance ID: %v", err)
	}

	mgr, err := ctrl.NewManager(b.cfg, ctrl.Options{
		Scheme:                 utils.GetScheme(),
		Client:                 promotercache.ClientOptions(),
		Cache:                  promotercache.OptionsForInstanceID(settings.ControllerInstanceID(), benchNamespace),
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
	})
	if err != nil {
		t.Fatalf("create manager: %v", err)
	}
	b.mgr = mgr
	settingsMgr := settings.NewManager(mgr.GetClient(), mgr.GetAPIReader(),
		settings.ManagerConfig{ControllerNamespace: benchNamespace})
	kc, scheme := mgr.GetClient(), mgr.GetScheme()
	rec := mgr.GetEventRecorder

	prReconciler := &controller.PullRequestReconciler{
		Client: kc, Scheme: scheme, Recorder: rec("PullRequest"), SettingsMgr: settingsMgr,
	}
	must(t, prReconciler.SetupWithManager(ctx, mgr))
	ctphReconciler := &controller.ChangeTransferPolicyHistoryReconciler{
		Client: kc, Scheme: scheme, Recorder: rec("ChangeTransferPolicyHistory"), SettingsMgr: settingsMgr,
	}
	must(t, ctphReconciler.SetupWithManager(ctx, mgr))
	ctpReconciler := &controller.ChangeTransferPolicyReconciler{
		Client: kc, Scheme: scheme, Recorder: rec("ChangeTransferPolicy"), SettingsMgr: settingsMgr,
		EnqueuePR: prReconciler.GetEnqueueFunc(), EnqueueCTPH: ctphReconciler.GetEnqueueFunc(),
	}
	must(t, ctpReconciler.SetupWithManager(ctx, mgr))
	b.enqueueCTP = ctpReconciler.GetEnqueueFunc()
	must(t, (&controller.CommitStatusReconciler{
		Client: kc, Scheme: scheme, Recorder: rec("CommitStatus"), SettingsMgr: settingsMgr,
		EnqueueCTP: ctpReconciler.GetEnqueueFunc(),
	}).SetupWithManager(ctx, mgr))
	must(t, (&controller.DependentsSuccessfulCommitStatusReconciler{
		Client: kc, Scheme: scheme, Recorder: rec("DependentsSuccessfulCommitStatus"), SettingsMgr: settingsMgr,
	}).SetupWithManager(ctx, mgr))
	must(t, (&controller.PromotionStrategyReconciler{
		Client: kc, Scheme: scheme, RESTMapper: mgr.GetRESTMapper(), Recorder: rec("PromotionStrategy"),
		SettingsMgr: settingsMgr, EnqueueCTP: ctpReconciler.GetEnqueueFunc(),
	}).SetupWithManager(ctx, mgr))
	must(t, (&controller.ScmProviderReconciler{
		Client: kc, Scheme: scheme, Recorder: rec("ScmProvider"), SettingsMgr: settingsMgr,
	}).SetupWithManager(ctx, mgr))
	must(t, (&controller.GitRepositoryReconciler{
		Client: kc, Scheme: scheme, Recorder: rec("GitRepository"), SettingsMgr: settingsMgr,
	}).SetupWithManager(ctx, mgr))

	addr := freeLocalAddr(ctx, t)
	whr := webhookreceiver.NewWebhookReceiver(mgr, webhookreceiver.EnqueueFunc(ctpReconciler.GetEnqueueFunc()))
	go func() {
		if err := whr.Start(ctx, addr); err != nil && !errors.Is(ctx.Err(), context.Canceled) {
			logf.Log.Error(err, "webhook receiver stopped")
		}
	}()
	b.webhookURL = "http://" + addr + "/"

	b.tracker = newTracker()
	informer, err := mgr.GetCache().GetInformer(ctx, &promoterv1alpha1.ChangeTransferPolicy{})
	if err != nil {
		t.Fatalf("get ChangeTransferPolicy informer: %v", err)
	}
	if _, err := informer.AddEventHandler(b.tracker.handler()); err != nil {
		t.Fatalf("add ChangeTransferPolicy handler: %v", err)
	}

	mgrCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := mgr.Start(mgrCtx); err != nil {
			logf.Log.Error(err, "manager stopped")
		}
	}()
	t.Cleanup(func() {
		cancel()
		<-done
		if !b.p.keep {
			for _, dir := range gitpaths.GetValues() {
				_ = os.RemoveAll(dir)
			}
		}
	})
	if !mgr.GetCache().WaitForCacheSync(ctx) {
		t.Fatal("manager cache did not sync")
	}
}

// controllerConfiguration loads the shipped ControllerConfiguration and applies the benchmark's overrides.
func (b *bench) controllerConfiguration() (*promoterv1alpha1.ControllerConfiguration, error) {
	data, err := os.ReadFile(filepath.Join("..", "..", "config", "config", "controllerconfiguration.yaml"))
	if err != nil {
		return nil, fmt.Errorf("read shipped controller configuration: %w", err)
	}
	var obj map[string]any
	if err := yaml.Unmarshal(data, &obj); err != nil {
		return nil, fmt.Errorf("parse shipped controller configuration: %w", err)
	}
	spec, ok := obj["spec"].(map[string]any)
	if !ok {
		return nil, errors.New("shipped controller configuration has no spec")
	}
	if b.p.slowDelay != "" {
		setKey(spec, "slowDelay", b.p.slowDelay)
	}
	if b.p.ccPatch != "" {
		var patch map[string]any
		if err := json.Unmarshal([]byte(b.p.ccPatch), &patch); err != nil {
			return nil, fmt.Errorf("BENCH_CC_PATCH is not a JSON object: %w", err)
		}
		mergePatch(spec, patch)
	}
	specJSON, err := json.Marshal(spec)
	if err != nil {
		return nil, fmt.Errorf("marshal controller configuration spec: %w", err)
	}
	cc := &promoterv1alpha1.ControllerConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: settings.ControllerConfigurationName, Namespace: benchNamespace},
	}
	if err := json.Unmarshal(specJSON, &cc.Spec); err != nil {
		return nil, fmt.Errorf("decode controller configuration spec: %w", err)
	}
	return cc, nil
}

// setKey sets key to value in every map nested anywhere under v that already has key.
func setKey(v any, key string, value any) {
	switch v := v.(type) {
	case map[string]any:
		if _, ok := v[key]; ok {
			v[key] = value
		}
		for _, child := range v {
			setKey(child, key, value)
		}
	case []any:
		for _, child := range v {
			setKey(child, key, value)
		}
	default:
		// Scalars have no children.
	}
}

// mergePatch applies an RFC 7386 JSON merge patch to target.
func mergePatch(target, patch map[string]any) {
	for k, pv := range patch {
		if pv == nil {
			delete(target, k)
			continue
		}
		pm, pIsMap := pv.(map[string]any)
		tm, tIsMap := target[k].(map[string]any)
		if pIsMap && tIsMap {
			mergePatch(tm, pm)
			continue
		}
		target[k] = pv
	}
}

func freeLocalAddr(ctx context.Context, t *testing.T) string {
	t.Helper()
	l, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("find free port: %v", err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	return addr
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
