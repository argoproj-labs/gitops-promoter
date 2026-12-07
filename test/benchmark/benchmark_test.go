package benchmark

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap/zapcore"
)

// params are the benchmark's knobs, read from BENCH_* environment variables.
type params struct {
	scenario      string
	out           string
	label         string
	slowDelay     string
	ccPatch       string
	strategies    int
	rounds        int
	history       int
	manifestBytes int
	injectWorkers int
	phaseTimeout  time.Duration
	scmLatency    time.Duration
	logLevel      zapcore.Level
	keep          bool
}

func (p params) asMap() map[string]string {
	return map[string]string{
		"BENCH_SCENARIO":       p.scenario,
		"BENCH_STRATEGIES":     strconv.Itoa(p.strategies),
		"BENCH_ROUNDS":         strconv.Itoa(p.rounds),
		"BENCH_HISTORY":        strconv.Itoa(p.history),
		"BENCH_MANIFEST_BYTES": strconv.Itoa(p.manifestBytes),
		"BENCH_INJECT_WORKERS": strconv.Itoa(p.injectWorkers),
		"BENCH_PHASE_TIMEOUT":  p.phaseTimeout.String(),
		"BENCH_SCM_LATENCY":    p.scmLatency.String(),
		"BENCH_SLOW_DELAY":     p.slowDelay,
		"BENCH_CC_PATCH":       p.ccPatch,
	}
}

func loadParams(t *testing.T) params {
	t.Helper()
	p := params{
		scenario:      envString("BENCH_SCENARIO", scenarioSmallRepos),
		out:           envString("BENCH_OUT", filepath.Join("..", "..", "bin", "benchmark")),
		label:         envString("BENCH_LABEL", "run"),
		slowDelay:     envString("BENCH_SLOW_DELAY", "10s"),
		ccPatch:       os.Getenv("BENCH_CC_PATCH"),
		strategies:    envInt(t, "BENCH_STRATEGIES", 100),
		rounds:        envInt(t, "BENCH_ROUNDS", 3),
		history:       envInt(t, "BENCH_HISTORY", 10),
		manifestBytes: envInt(t, "BENCH_MANIFEST_BYTES", 2048),
		injectWorkers: envInt(t, "BENCH_INJECT_WORKERS", 8),
		phaseTimeout:  envDuration(t, "BENCH_PHASE_TIMEOUT", 20*time.Minute),
		scmLatency:    envDuration(t, "BENCH_SCM_LATENCY", 0),
		keep:          os.Getenv("BENCH_KEEP") == "1",
		logLevel:      zapcore.ErrorLevel,
	}
	if level := os.Getenv("BENCH_LOG_LEVEL"); level != "" {
		if err := p.logLevel.Set(level); err != nil {
			t.Fatalf("BENCH_LOG_LEVEL: %v", err)
		}
	}
	if p.strategies < 1 {
		t.Fatal("BENCH_STRATEGIES must be at least 1")
	}
	if err := os.MkdirAll(p.out, 0o750); err != nil {
		t.Fatalf("create %s: %v", p.out, err)
	}
	return p
}

// TestBenchmark runs one scenario and writes <BENCH_OUT>/<BENCH_LABEL>-<BENCH_SCENARIO>.json.
//
// Phases:
//   - seed: create the repositories and push their history (not controller work; reported for context).
//   - cold-start: create every PromotionStrategy at once and wait until each ChangeTransferPolicy reports the seed
//     dry SHA as both active and proposed. Every clone starts empty, as after a controller restart.
//   - round-N: push a dry commit and three hydrated commits per PromotionStrategy and wait until every environment's
//     active dry SHA is the new commit. Latency runs from each hydrated push to its promotion.
//   - steady: enqueue every ChangeTransferPolicy once with nothing to do and wait for the queue to drain.
//
//nolint:paralleltest // It sets process-wide environment variables and measures the whole process.
func TestBenchmark(t *testing.T) {
	if os.Getenv("PROMOTER_BENCH") != "1" {
		t.Skip("set PROMOTER_BENCH=1 to run the benchmark; see docs/contributing/benchmarking.md")
	}
	p := loadParams(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	l, err := newLayout(p.scenario, p.strategies)
	if err != nil {
		t.Fatal(err)
	}
	b := newBench(ctx, t, p)
	report := &Report{
		SchemaVersion: SchemaVersion,
		StartedAt:     time.Now().UTC(),
		Label:         p.label,
		Commit:        gitDescribe(ctx),
		Scenario:      p.scenario,
		Strategies:    p.strategies,
		Environments:  len(environments),
		Params:        p.asMap(),
		Host:          host(ctx),
	}
	if spec, err := json.Marshal(b.cc.Spec); err == nil {
		report.ControllerConfiguration = spec
	}
	ctpCount := len(l.apps) * len(environments)

	t.Logf("scenario %s: %d strategies in %d repositories", p.scenario, len(l.apps), len(l.repos))
	report.Phases = append(report.Phases, b.measure("seed", 0, func() {
		if err := b.seed(ctx, l); err != nil {
			t.Fatal(err)
		}
	}))

	b.settle()
	b.tracker.reset()
	start := time.Now()
	for _, a := range l.apps {
		for i, env := range environments {
			b.tracker.add(a.ctpName(i), a.name+"/"+env, a.seedDry, a.seedDry, start)
		}
	}
	report.Phases = append(report.Phases, b.measureTracked(ctx, "cold-start", ctpCount, func() {
		if err := b.createObjects(ctx, l); err != nil {
			t.Fatal(err)
		}
	}))

	for round := 1; round <= p.rounds; round++ {
		b.settle()
		b.tracker.reset()
		report.Phases = append(report.Phases, b.measureTracked(ctx, fmt.Sprintf("round-%d", round), ctpCount, func() {
			if err := b.promote(ctx, l, round); err != nil {
				t.Fatal(err)
			}
		}))
	}

	b.settle()
	report.Phases = append(report.Phases, b.measureSteady(l))

	path := filepath.Join(p.out, p.label+"-"+p.scenario+".json")
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, ph := range report.Phases {
		line := fmt.Sprintf("%-10s wall=%7.1fs completed=%d/%d", ph.Name, ph.WallSeconds, ph.Completed, ph.Expected)
		if ph.Latency != nil {
			line += fmt.Sprintf(" p50=%.1fs p90=%.1fs max=%.1fs", ph.Latency.P50, ph.Latency.P90, ph.Latency.Max)
		}
		line += fmt.Sprintf(" fetches=%d clones=%d disk=%.1fMiB",
			ph.SCM["git:fetch"].Requests, ph.Clones.Directories, float64(ph.Clones.Bytes)/(1<<20))
		t.Log(line)
	}
	t.Logf("report written to %s", path)
	for _, ph := range report.Phases {
		if len(ph.Unfinished) > 0 {
			t.Errorf("phase %s: %d of %d targets unfinished, for example %s",
				ph.Name, len(ph.Unfinished), ph.Expected, ph.Unfinished[0])
		}
	}
}

// measure runs fn and returns a phase with every counter's change while it ran.
func (b *bench) measure(name string, expected int, fn func()) Phase {
	before := takeSnapshot(b.srv)
	fn()
	after := takeSnapshot(b.srv)
	phase := Phase{Name: name, Expected: expected}
	diff(&phase, before, after)
	return phase
}

// measureTracked runs fn, then waits for the tracker's targets, and returns the phase with completion latencies.
func (b *bench) measureTracked(ctx context.Context, name string, expected int, fn func()) Phase {
	before := takeSnapshot(b.srv)
	fn()
	latencies, unfinished := b.tracker.wait(ctx, expected, b.p.phaseTimeout)
	after := takeSnapshot(b.srv)
	phase := Phase{Name: name, Expected: expected, Completed: len(latencies), Unfinished: unfinished}
	diff(&phase, before, after)
	all := make([]time.Duration, 0, len(latencies))
	byEnv := map[string][]time.Duration{}
	for label, d := range latencies {
		all = append(all, d)
		_, env, _ := strings.Cut(label, "/")
		byEnv[env] = append(byEnv[env], d)
	}
	phase.Latency = summarize(all)
	phase.LatencyByEnv = map[string]Latency{}
	for env, ds := range byEnv {
		if s := summarize(ds); s != nil {
			phase.LatencyByEnv[env] = *s
		}
	}
	b.t.Logf("%s: %d/%d done in %.1fs", name, len(latencies), expected, phase.WallSeconds)
	return phase
}

// settle waits, unmeasured, until every controller's work queue has been empty with no reconcile running for two
// seconds, so the work a phase triggers is not counted in the next one. It gives up after two minutes.
func (b *bench) settle() {
	const quiet = 2 * time.Second
	deadline := time.Now().Add(2 * time.Minute)
	var idleSince time.Time
	for time.Now().Before(deadline) {
		busy := sumGauge("workqueue_depth") + sumGauge("controller_runtime_active_workers")
		switch {
		case busy != 0:
			idleSince = time.Time{}
		case idleSince.IsZero():
			idleSince = time.Now()
		case time.Since(idleSince) >= quiet:
			return
		default:
			// Idle, but not for long enough yet.
		}
		time.Sleep(100 * time.Millisecond)
	}
	b.t.Log("settle: controllers still busy after 2m; starting the next phase anyway")
}

// measureSteady enqueues every ChangeTransferPolicy once and waits until each has reconciled and the queue is empty.
func (b *bench) measureSteady(l *layout) Phase {
	const ctpController = "changetransferpolicy"
	expected := len(l.apps) * len(environments)
	drained := false
	phase := b.measure("steady", expected, func() {
		startCount := counterValue("controller_runtime_reconcile_total", "controller", ctpController)
		for _, a := range l.apps {
			for i := range environments {
				b.enqueueCTP(benchNamespace, a.ctpName(i))
			}
		}
		deadline := time.Now().Add(b.p.phaseTimeout)
		for time.Now().Before(deadline) {
			reconciled := counterValue("controller_runtime_reconcile_total", "controller", ctpController) - startCount
			done := reconciled >= float64(expected)
			idle := gaugeValue("workqueue_depth", "name", ctpController) == 0 &&
				gaugeValue("controller_runtime_active_workers", "controller", ctpController) == 0
			if done && idle {
				drained = true
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		b.t.Errorf("steady: queue did not drain within %s", b.p.phaseTimeout)
	})
	if drained {
		phase.Completed = expected
	}
	return phase
}

func host(ctx context.Context) Host {
	h := Host{OS: runtime.GOOS, Arch: runtime.GOARCH, GoVersion: runtime.Version(), CPUs: runtime.NumCPU()}
	if out, err := exec.CommandContext(ctx, "git", "version").Output(); err == nil {
		h.GitVersion = strings.TrimSpace(string(out))
	}
	return h
}

// gitDescribe returns the commit the benchmark was built from, with "-dirty" when the work tree has changes.
func gitDescribe(ctx context.Context) string {
	out, err := exec.CommandContext(ctx, "git", "describe", "--always", "--dirty", "--abbrev=12").Output()
	if err != nil {
		return "unknown"
	}
	return strings.TrimSpace(string(out))
}

func envString(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

func envInt(t *testing.T, name string, def int) int {
	t.Helper()
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		t.Fatalf("%s=%q is not an integer", name, v)
	}
	return n
}

func envDuration(t *testing.T, name string, def time.Duration) time.Duration {
	t.Helper()
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		t.Fatalf("%s=%q is not a duration", name, v)
	}
	return d
}
