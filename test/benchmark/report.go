package benchmark

import (
	"encoding/json"
	"fmt"
	"os"
	"time"
)

// SchemaVersion is the version of the Report JSON layout.
const SchemaVersion = 1

// Report is the result of one benchmark run: one scenario on one build.
type Report struct {
	StartedAt               time.Time         `json:"startedAt"`
	Params                  map[string]string `json:"params"`
	Host                    Host              `json:"host"`
	ControllerConfiguration json.RawMessage   `json:"controllerConfiguration,omitempty"`
	Label                   string            `json:"label"`
	Commit                  string            `json:"commit"`
	Scenario                string            `json:"scenario"`
	Phases                  []Phase           `json:"phases"`
	SchemaVersion           int               `json:"schemaVersion"`
	Strategies              int               `json:"strategies"`
	Environments            int               `json:"environments"`
}

// Host describes the machine and toolchain a run used.
type Host struct {
	OS         string `json:"os"`
	Arch       string `json:"arch"`
	GoVersion  string `json:"goVersion"`
	GitVersion string `json:"gitVersion"`
	CPUs       int    `json:"cpus"`
}

// Phase is one measured interval of a run, such as the cold start or a promotion round.
type Phase struct {
	GitOperations   map[string]GitOperation `json:"gitOperations"`
	GitSubprocesses map[string]Subprocess   `json:"gitSubprocesses"`
	SCM             map[string]SCMTraffic   `json:"scm"`
	Reconciles      map[string]Reconciles   `json:"reconciles"`
	Webhooks        map[string]float64      `json:"webhooks"`
	Latency         *Latency                `json:"latencySeconds,omitempty"`
	LatencyByEnv    map[string]Latency      `json:"latencySecondsByEnvironment,omitempty"`
	Name            string                  `json:"name"`
	Unfinished      []string                `json:"unfinished,omitempty"`
	CPU             CPU                     `json:"cpu"`
	Clones          Clones                  `json:"clones"`
	WallSeconds     float64                 `json:"wallSeconds"`
	Expected        int                     `json:"expected"`
	Completed       int                     `json:"completed"`
}

// Latency summarizes per-item completion times in seconds.
type Latency struct {
	P50  float64 `json:"p50"`
	P90  float64 `json:"p90"`
	P99  float64 `json:"p99"`
	Max  float64 `json:"max"`
	Mean float64 `json:"mean"`
}

// GitOperation is the change in the controller's git_operations_* metrics for one operation during a phase.
type GitOperation struct {
	Count    float64 `json:"count"`
	Failures float64 `json:"failures"`
	Seconds  float64 `json:"seconds"`
}

// Subprocess is the change in the git subprocesses the controller ran for one git subcommand during a phase.
type Subprocess struct {
	Count       int64   `json:"count"`
	Failures    int64   `json:"failures"`
	WallSeconds float64 `json:"wallSeconds"`
	CPUSeconds  float64 `json:"cpuSeconds"`
}

// SCMTraffic is the change in requests the test SCM server handled for one request kind during a phase.
type SCMTraffic struct {
	Requests      int64   `json:"requests"`
	RequestBytes  int64   `json:"requestBytes"`
	ResponseBytes int64   `json:"responseBytes"`
	Seconds       float64 `json:"seconds"`
}

// Reconciles is the change in controller-runtime reconcile metrics for one controller during a phase.
type Reconciles struct {
	Total   float64 `json:"total"`
	Errors  float64 `json:"errors"`
	Seconds float64 `json:"seconds"`
}

// CPU is CPU time used during a phase, in seconds.
type CPU struct {
	// Process is this test process: the controllers, the in-process SCM server and the load driver.
	Process float64 `json:"process"`
	// Children is reaped child processes: the controller's git commands and the SCM server's git http-backend and
	// git commands.
	Children float64 `json:"children"`
	// ControllerGit is the part of Children spent in the controller's git commands.
	ControllerGit float64 `json:"controllerGit"`
	// ControlPlane is envtest's etcd and kube-apiserver.
	ControlPlane float64 `json:"controlPlane"`
	// Machine is busy CPU time of the whole machine, which also covers processes that are not reaped, such as git's
	// detached automatic gc.
	Machine float64 `json:"machine"`
	// MaxRSSBytes is the peak resident set size of this process so far.
	MaxRSSBytes int64 `json:"maxRSSBytes"`
}

// Clones describes the controller's on-disk git repositories at the end of a phase.
type Clones struct {
	Directories  int   `json:"directories"`
	Bytes        int64 `json:"bytes"`
	Packs        int   `json:"packs"`
	LooseObjects int   `json:"looseObjects"`
	LooseRefs    int   `json:"looseRefs"`
	PackedRefs   int   `json:"packedRefs"`
}

// ReadReport reads a Report written by the benchmark.
func ReadReport(path string) (*Report, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read report: %w", err)
	}
	r := &Report{}
	if err := json.Unmarshal(data, r); err != nil {
		return nil, fmt.Errorf("parse report %s: %w", path, err)
	}
	if r.SchemaVersion != SchemaVersion {
		return nil, fmt.Errorf("report %s has schema version %d, want %d", path, r.SchemaVersion, SchemaVersion)
	}
	return r, nil
}

// Phase returns the phase with the given name, or nil.
func (r *Report) Phase(name string) *Phase {
	for i := range r.Phases {
		if r.Phases[i].Name == name {
			return &r.Phases[i]
		}
	}
	return nil
}
