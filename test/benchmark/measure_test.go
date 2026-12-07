package benchmark

import (
	"bufio"
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	dto "github.com/prometheus/client_model/go"
	toolscache "k8s.io/client-go/tools/cache"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/git"
	"github.com/argoproj-labs/gitops-promoter/internal/utils/gitpaths"
	"github.com/argoproj-labs/gitops-promoter/test/scmserver"
)

// clockTicks is USER_HZ, the unit of CPU times in /proc. It is 100 on every Linux architecture Go supports.
const clockTicks = 100

// target is a state a ChangeTransferPolicy must reach.
type target struct {
	start           time.Time
	label           string
	wantActiveDry   string
	wantProposedDry string
}

// tracker records when ChangeTransferPolicies reach their targets, from the manager's informer.
type tracker struct {
	targets map[string]*target
	done    map[string]time.Duration
	mu      sync.Mutex
}

func newTracker() *tracker {
	return &tracker{targets: map[string]*target{}, done: map[string]time.Duration{}}
}

func (tr *tracker) handler() toolscache.ResourceEventHandler {
	return toolscache.ResourceEventHandlerFuncs{
		AddFunc:    func(obj any) { tr.observe(obj) },
		UpdateFunc: func(_, obj any) { tr.observe(obj) },
	}
}

func (tr *tracker) observe(obj any) {
	ctp, ok := obj.(*promoterv1alpha1.ChangeTransferPolicy)
	if !ok {
		return
	}
	now := time.Now()
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tg := tr.targets[ctp.Name]
	if tg == nil {
		return
	}
	if _, finished := tr.done[ctp.Name]; finished {
		return
	}
	if ctp.Status.Active.Dry.Sha != tg.wantActiveDry {
		return
	}
	if tg.wantProposedDry != "" && ctp.Status.Proposed.Dry.Sha != tg.wantProposedDry {
		return
	}
	tr.done[ctp.Name] = now.Sub(tg.start)
}

// reset forgets every target.
func (tr *tracker) reset() {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.targets = map[string]*target{}
	tr.done = map[string]time.Duration{}
}

// add registers a target for a ChangeTransferPolicy, replacing an earlier one.
func (tr *tracker) add(ctpName, label, wantActiveDry, wantProposedDry string, start time.Time) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.targets[ctpName] = &target{
		start: start, label: label, wantActiveDry: wantActiveDry, wantProposedDry: wantProposedDry,
	}
	delete(tr.done, ctpName)
}

// wait blocks until every target is reached, expected targets are registered, or the timeout passes. It returns the
// latency of each reached target by label and the labels of the targets not reached.
func (tr *tracker) wait(ctx context.Context, expected int, timeout time.Duration) (map[string]time.Duration, []string) {
	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		tr.mu.Lock()
		finished := len(tr.done) >= expected && len(tr.done) == len(tr.targets)
		tr.mu.Unlock()
		if finished || time.Now().After(deadline) || ctx.Err() != nil {
			break
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
	tr.mu.Lock()
	defer tr.mu.Unlock()
	latencies := make(map[string]time.Duration, len(tr.done))
	var unfinished []string
	for name, tg := range tr.targets {
		if d, ok := tr.done[name]; ok {
			latencies[tg.label] = d
		} else {
			unfinished = append(unfinished, tg.label)
		}
	}
	slices.Sort(unfinished)
	return latencies, unfinished
}

// snapshot is the cumulative state of every measured counter at one instant.
type snapshot struct {
	at        time.Time
	families  map[string]*dto.MetricFamily
	git       map[string]git.CommandStat
	scm       []scmserver.RequestStat
	self      syscall.Rusage
	children  syscall.Rusage
	plane     float64
	machine   float64
	gatherErr error
}

func takeSnapshot(srv *scmserver.Server) snapshot {
	s := snapshot{at: time.Now(), git: git.Stats(), scm: srv.Stats(), families: map[string]*dto.MetricFamily{}}
	families, err := ctrlmetrics.Registry.Gather()
	s.gatherErr = err
	for _, f := range families {
		s.families[f.GetName()] = f
	}
	_ = syscall.Getrusage(syscall.RUSAGE_SELF, &s.self)
	_ = syscall.Getrusage(syscall.RUSAGE_CHILDREN, &s.children)
	s.plane = controlPlaneCPU()
	s.machine = machineBusyCPU()
	return s
}

// diff fills the counters of phase with the change from before to after.
func diff(phase *Phase, before, after snapshot) {
	phase.WallSeconds = after.at.Sub(before.at).Seconds()

	phase.GitOperations = map[string]GitOperation{}
	count := counterDelta(before, after, "git_operations_total", "operation", "result")
	seconds := histogramSumDelta(before, after, "git_operations_duration_seconds", "operation")
	for key, v := range count {
		op, result, _ := strings.Cut(key, "/")
		g := phase.GitOperations[op]
		g.Count += v
		if result == "failure" {
			g.Failures += v
		}
		phase.GitOperations[op] = g
	}
	for op, v := range seconds {
		g := phase.GitOperations[op]
		g.Seconds = v
		phase.GitOperations[op] = g
	}

	phase.GitSubprocesses = map[string]Subprocess{}
	var controllerGitCPU time.Duration
	for name, a := range after.git {
		b := before.git[name]
		if a.Count == b.Count {
			continue
		}
		cpu := (a.User + a.System) - (b.User + b.System)
		controllerGitCPU += cpu
		phase.GitSubprocesses[name] = Subprocess{
			Count:       a.Count - b.Count,
			Failures:    a.Failures - b.Failures,
			WallSeconds: (a.Wall - b.Wall).Seconds(),
			CPUSeconds:  cpu.Seconds(),
		}
	}

	phase.SCM = map[string]SCMTraffic{}
	beforeSCM := map[scmserver.RequestKind]scmserver.RequestStat{}
	for _, st := range before.scm {
		beforeSCM[st.Kind] = st
	}
	for _, a := range after.scm {
		b := beforeSCM[a.Kind]
		if a.Requests == b.Requests {
			continue
		}
		phase.SCM[string(a.Kind)] = SCMTraffic{
			Requests:      a.Requests - b.Requests,
			RequestBytes:  a.RequestBytes - b.RequestBytes,
			ResponseBytes: a.ResponseBytes - b.ResponseBytes,
			Seconds:       (a.Duration.Duration - b.Duration.Duration).Seconds(),
		}
	}

	phase.Reconciles = map[string]Reconciles{}
	for key, v := range counterDelta(before, after, "controller_runtime_reconcile_total", "controller", "result") {
		ctrl, result, _ := strings.Cut(key, "/")
		r := phase.Reconciles[ctrl]
		r.Total += v
		if result == "error" {
			r.Errors += v
		}
		phase.Reconciles[ctrl] = r
	}
	for ctrl, v := range histogramSumDelta(before, after, "controller_runtime_reconcile_time_seconds", "controller") {
		r := phase.Reconciles[ctrl]
		r.Seconds = v
		phase.Reconciles[ctrl] = r
	}
	for ctrl, r := range phase.Reconciles {
		if r.Total == 0 {
			delete(phase.Reconciles, ctrl)
		}
	}

	phase.Webhooks = map[string]float64{}
	webhooks := histogramCountDelta(before, after, "webhook_processing_duration_seconds", "ctp_found", "response_code")
	for key, v := range webhooks {
		if v != 0 {
			phase.Webhooks["ctp_found="+strings.Replace(key, "/", ",code=", 1)] = v
		}
	}

	phase.CPU = CPU{
		Process:       rusageSeconds(after.self) - rusageSeconds(before.self),
		Children:      rusageSeconds(after.children) - rusageSeconds(before.children),
		ControllerGit: controllerGitCPU.Seconds(),
		ControlPlane:  after.plane - before.plane,
		Machine:       after.machine - before.machine,
		MaxRSSBytes:   after.self.Maxrss * 1024,
	}
	phase.Clones = measureClones()
}

func rusageSeconds(r syscall.Rusage) float64 {
	return float64(r.Utime.Sec+r.Stime.Sec) + float64(r.Utime.Usec+r.Stime.Usec)/1e6
}

// labelKey joins the values of the given labels with "/".
func labelKey(m *dto.Metric, labels []string) string {
	values := make([]string, len(labels))
	for i, name := range labels {
		for _, lp := range m.GetLabel() {
			if lp.GetName() == name {
				values[i] = lp.GetValue()
			}
		}
	}
	return strings.Join(values, "/")
}

func sumBy(s snapshot, name string, labels []string, value func(*dto.Metric) float64) map[string]float64 {
	out := map[string]float64{}
	f := s.families[name]
	if f == nil {
		return out
	}
	for _, m := range f.GetMetric() {
		out[labelKey(m, labels)] += value(m)
	}
	return out
}

func deltaBy(before, after snapshot, name string, labels []string, value func(*dto.Metric) float64) map[string]float64 {
	a := sumBy(after, name, labels, value)
	b := sumBy(before, name, labels, value)
	out := make(map[string]float64, len(a))
	for k, v := range a {
		if d := v - b[k]; d != 0 {
			out[k] = d
		}
	}
	return out
}

func counterDelta(before, after snapshot, name string, labels ...string) map[string]float64 {
	return deltaBy(before, after, name, labels, func(m *dto.Metric) float64 { return m.GetCounter().GetValue() })
}

func histogramSumDelta(before, after snapshot, name string, labels ...string) map[string]float64 {
	return deltaBy(before, after, name, labels, func(m *dto.Metric) float64 { return m.GetHistogram().GetSampleSum() })
}

func histogramCountDelta(before, after snapshot, name string, labels ...string) map[string]float64 {
	return deltaBy(before, after, name, labels, func(m *dto.Metric) float64 {
		return float64(m.GetHistogram().GetSampleCount())
	})
}

// gaugeValue returns the sum of a gauge over the series whose label matches value.
func gaugeValue(name, label, value string) float64 {
	families, err := ctrlmetrics.Registry.Gather()
	if err != nil {
		return -1
	}
	var total float64
	for _, f := range families {
		if f.GetName() != name {
			continue
		}
		for _, m := range f.GetMetric() {
			if labelKey(m, []string{label}) == value {
				total += m.GetGauge().GetValue()
			}
		}
	}
	return total
}

// sumGauge returns the sum of every series of a gauge.
func sumGauge(name string) float64 {
	families, err := ctrlmetrics.Registry.Gather()
	if err != nil {
		return -1
	}
	var total float64
	for _, f := range families {
		if f.GetName() == name {
			for _, m := range f.GetMetric() {
				total += m.GetGauge().GetValue()
			}
		}
	}
	return total
}

// counterValue returns the sum of a counter over the series whose label matches value.
func counterValue(name, label, value string) float64 {
	families, err := ctrlmetrics.Registry.Gather()
	if err != nil {
		return -1
	}
	var total float64
	for _, f := range families {
		if f.GetName() != name {
			continue
		}
		for _, m := range f.GetMetric() {
			if labelKey(m, []string{label}) == value {
				total += m.GetCounter().GetValue()
			}
		}
	}
	return total
}

// controlPlaneCPU returns the CPU seconds used so far by this process's etcd and kube-apiserver children.
func controlPlaneCPU() float64 {
	self := strconv.Itoa(os.Getpid())
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0
	}
	var total float64
	for _, e := range entries {
		if _, err := strconv.Atoi(e.Name()); err != nil {
			continue
		}
		data, err := os.ReadFile(filepath.Join("/proc", e.Name(), "stat"))
		if err != nil {
			continue
		}
		// pid (comm) state ppid ... utime(14) stime(15); comm may contain spaces, so split after the last ")".
		stat := string(data)
		end := strings.LastIndexByte(stat, ')')
		start := strings.IndexByte(stat, '(')
		if end < 0 || start < 0 {
			continue
		}
		comm := stat[start+1 : end]
		fields := strings.Fields(stat[end+1:])
		if len(fields) < 13 || fields[1] != self || (comm != "etcd" && comm != "kube-apiserver") {
			continue
		}
		utime, _ := strconv.ParseFloat(fields[11], 64)
		stime, _ := strconv.ParseFloat(fields[12], 64)
		total += (utime + stime) / clockTicks
	}
	return total
}

// machineBusyCPU returns the busy CPU seconds of the whole machine since boot, from /proc/stat.
func machineBusyCPU() float64 {
	f, err := os.Open("/proc/stat")
	if err != nil {
		return 0
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	if !sc.Scan() {
		return 0
	}
	fields := strings.Fields(sc.Text())
	if len(fields) < 5 || fields[0] != "cpu" {
		return 0
	}
	var busy float64
	for i, v := range fields[1:] {
		// user nice system idle iowait irq softirq steal guest guest_nice; guest time is already in user.
		if i == 3 || i == 4 || i >= 8 {
			continue
		}
		n, _ := strconv.ParseFloat(v, 64)
		busy += n
	}
	return busy / clockTicks
}

// measureClones inspects the controller's registered on-disk repositories.
func measureClones() Clones {
	var c Clones
	for _, dir := range gitpaths.GetValues() {
		c.Directories++
		_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil //nolint:nilerr // A file removed during the walk (a lock, a temporary pack) is not an error here.
			}
			rel, _ := filepath.Rel(dir, p)
			if d.IsDir() {
				return nil
			}
			if info, err := d.Info(); err == nil {
				c.Bytes += info.Size()
			}
			switch {
			case strings.HasPrefix(rel, "objects/pack/") && strings.HasSuffix(rel, ".pack"):
				c.Packs++
			case strings.HasPrefix(rel, "objects/") && len(rel) == len("objects/xx/")+38:
				c.LooseObjects++
			case strings.HasPrefix(rel, "refs/"):
				c.LooseRefs++
			case rel == "packed-refs":
				c.PackedRefs += countPackedRefs(p)
			default:
				// Config, hooks, index and other bookkeeping files only count towards Bytes.
			}
			return nil
		})
	}
	return c
}

func countPackedRefs(p string) int {
	data, err := os.ReadFile(p)
	if err != nil {
		return 0
	}
	n := 0
	for line := range strings.SplitSeq(string(data), "\n") {
		if line != "" && line[0] != '#' && line[0] != '^' {
			n++
		}
	}
	return n
}

// summarize returns latency percentiles of ds, or nil when ds is empty.
func summarize(ds []time.Duration) *Latency {
	if len(ds) == 0 {
		return nil
	}
	slices.Sort(ds)
	pct := func(q float64) float64 {
		i := int(q*float64(len(ds)-1) + 0.5)
		return ds[i].Seconds()
	}
	var sum time.Duration
	for _, d := range ds {
		sum += d
	}
	return &Latency{
		P50:  pct(0.50),
		P90:  pct(0.90),
		P99:  pct(0.99),
		Max:  ds[len(ds)-1].Seconds(),
		Mean: (sum / time.Duration(len(ds))).Seconds(),
	}
}
