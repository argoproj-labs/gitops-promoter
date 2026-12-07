// Command benchcompare prints a Markdown comparison of two sets of benchmark reports written by test/benchmark.
//
// Usage:
//
//	benchcompare -base DIR|FILE -head DIR|FILE
//
// A directory contributes every *.json report in it. Reports are matched by scenario.
package main

import (
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/argoproj-labs/gitops-promoter/test/benchmark"
)

func main() {
	base := flag.String("base", "", "baseline report file or directory")
	head := flag.String("head", "", "candidate report file or directory")
	flag.Parse()
	if *base == "" || *head == "" {
		fmt.Fprintln(os.Stderr, "usage: benchcompare -base DIR|FILE -head DIR|FILE")
		os.Exit(2)
	}
	if err := run(os.Stdout, *base, *head); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(w io.Writer, basePath, headPath string) error {
	baseReports, err := load(basePath)
	if err != nil {
		return err
	}
	headReports, err := load(headPath)
	if err != nil {
		return err
	}
	scenarios := make([]string, 0, len(baseReports))
	for s := range baseReports {
		if _, ok := headReports[s]; ok {
			scenarios = append(scenarios, s)
		}
	}
	if len(scenarios) == 0 {
		return fmt.Errorf("no scenario appears in both %s and %s", basePath, headPath)
	}
	slices.Sort(scenarios)
	for _, s := range scenarios {
		base, head := baseReports[s], headReports[s]
		if base == nil || head == nil {
			continue
		}
		writeScenario(w, base, head)
	}
	return nil
}

func load(p string) (map[string]*benchmark.Report, error) {
	info, err := os.Stat(p)
	if err != nil {
		return nil, fmt.Errorf("stat %s: %w", p, err)
	}
	files := []string{p}
	if info.IsDir() {
		files, err = filepath.Glob(filepath.Join(p, "*.json"))
		if err != nil {
			return nil, fmt.Errorf("list %s: %w", p, err)
		}
	}
	out := map[string]*benchmark.Report{}
	for _, f := range files {
		r, err := benchmark.ReadReport(f)
		if err != nil {
			return nil, fmt.Errorf("read report: %w", err)
		}
		out[r.Scenario] = r
	}
	return out, nil
}

// row is one metric line of the comparison table.
type row struct {
	value func(*benchmark.Report) float64
	name  string
	unit  string
}

const (
	mib     = 1 << 20
	unitMiB = "MiB"
	unitS   = "s"
)

func phaseValue(name string, f func(*benchmark.Phase) float64) func(*benchmark.Report) float64 {
	return func(r *benchmark.Report) float64 {
		p := r.Phase(name)
		if p == nil {
			return math.NaN()
		}
		return f(p)
	}
}

// roundsValue combines every round-N phase: sum adds the values, otherwise their mean is taken.
func roundsValue(sum bool, f func(*benchmark.Phase) float64) func(*benchmark.Report) float64 {
	return func(r *benchmark.Report) float64 {
		var total float64
		n := 0
		for i := range r.Phases {
			if strings.HasPrefix(r.Phases[i].Name, "round-") {
				total += f(&r.Phases[i])
				n++
			}
		}
		if n == 0 {
			return math.NaN()
		}
		if sum {
			return total
		}
		return total / float64(n)
	}
}

func lastPhase(f func(*benchmark.Phase) float64) func(*benchmark.Report) float64 {
	return func(r *benchmark.Report) float64 {
		if len(r.Phases) == 0 {
			return math.NaN()
		}
		return f(&r.Phases[len(r.Phases)-1])
	}
}

func p50(p *benchmark.Phase) float64 {
	if p.Latency == nil {
		return math.NaN()
	}
	return p.Latency.P50
}

func p90(p *benchmark.Phase) float64 {
	if p.Latency == nil {
		return math.NaN()
	}
	return p.Latency.P90
}

func gitOps(op string) func(*benchmark.Phase) float64 {
	return func(p *benchmark.Phase) float64 { return p.GitOperations[op].Count }
}

func scmRequests(kind string) func(*benchmark.Phase) float64 {
	return func(p *benchmark.Phase) float64 { return float64(p.SCM[kind].Requests) }
}

func scmMiB(kind string) func(*benchmark.Phase) float64 {
	return func(p *benchmark.Phase) float64 { return float64(p.SCM[kind].ResponseBytes) / mib }
}

func gitCommands(p *benchmark.Phase) float64 {
	var n int64
	for _, s := range p.GitSubprocesses {
		n += s.Count
	}
	return float64(n)
}

func serverGitCPU(p *benchmark.Phase) float64 { return p.CPU.Children - p.CPU.ControllerGit }

func wall(p *benchmark.Phase) float64 { return p.WallSeconds }

func controllerGitCPU(p *benchmark.Phase) float64 { return p.CPU.ControllerGit }

func machineCPU(p *benchmark.Phase) float64 { return p.CPU.Machine }

func cloneDirs(p *benchmark.Phase) float64 { return float64(p.Clones.Directories) }

func cloneMiB(p *benchmark.Phase) float64 { return float64(p.Clones.Bytes) / mib }

func rssMiB(p *benchmark.Phase) float64 { return float64(p.CPU.MaxRSSBytes) / mib }

func phaseRows(name, title string) []row {
	v := func(f func(*benchmark.Phase) float64) func(*benchmark.Report) float64 { return phaseValue(name, f) }
	return []row{
		{name: title + " wall time", unit: unitS, value: v(wall)},
		{name: title + " latency p50", unit: unitS, value: v(p50)},
		{name: title + " latency p90", unit: unitS, value: v(p90)},
		{name: title + " controller git commands", value: v(gitCommands)},
		{name: title + " fetches (controller)", value: v(gitOps("fetch"))},
		{name: title + " notes fetches (controller)", value: v(gitOps("fetch-notes"))},
		{name: title + " git fetch requests (server)", value: v(scmRequests("git:fetch"))},
		{name: title + " git fetch download", unit: unitMiB, value: v(scmMiB("git:fetch"))},
		{name: title + " controller git CPU", unit: unitS, value: v(controllerGitCPU)},
		{name: title + " server git CPU", unit: unitS, value: v(serverGitCPU)},
		{name: title + " machine CPU", unit: unitS, value: v(machineCPU)},
	}
}

func rows() []row {
	sum := func(f func(*benchmark.Phase) float64) func(*benchmark.Report) float64 { return roundsValue(true, f) }
	mean := func(f func(*benchmark.Phase) float64) func(*benchmark.Report) float64 { return roundsValue(false, f) }
	steady := func(f func(*benchmark.Phase) float64) func(*benchmark.Report) float64 { return phaseValue("steady", f) }
	out := phaseRows("cold-start", "Cold start")
	out = append(out,
		row{name: "Rounds wall time (sum)", unit: unitS, value: sum(wall)},
		row{name: "Rounds latency p50 (mean)", unit: unitS, value: mean(p50)},
		row{name: "Rounds latency p90 (mean)", unit: unitS, value: mean(p90)},
		row{name: "Rounds controller git commands (sum)", value: sum(gitCommands)},
		row{name: "Rounds fetches, controller (sum)", value: sum(gitOps("fetch"))},
		row{name: "Rounds notes fetches, controller (sum)", value: sum(gitOps("fetch-notes"))},
		row{name: "Rounds git fetch requests, server (sum)", value: sum(scmRequests("git:fetch"))},
		row{name: "Rounds git fetch download (sum)", unit: unitMiB, value: sum(scmMiB("git:fetch"))},
		row{name: "Rounds controller git CPU (sum)", unit: unitS, value: sum(controllerGitCPU)},
		row{name: "Rounds server git CPU (sum)", unit: unitS, value: sum(serverGitCPU)},
		row{name: "Rounds machine CPU (sum)", unit: unitS, value: sum(machineCPU)},
		row{name: "Steady pass wall time", unit: unitS, value: steady(wall)},
		row{name: "Steady pass controller git commands", value: steady(gitCommands)},
		row{name: "Steady pass controller git CPU", unit: unitS, value: steady(controllerGitCPU)},
		row{name: "Clone directories at end", value: lastPhase(cloneDirs)},
		row{name: "Clone disk at end", unit: unitMiB, value: lastPhase(cloneMiB)},
		row{name: "Peak controller RSS", unit: unitMiB, value: lastPhase(rssMiB)},
	)
	return out
}

func writeScenario(w io.Writer, base, head *benchmark.Report) {
	_, _ = fmt.Fprintf(w, "### Scenario %s: %d PromotionStrategies × %d environments\n\n",
		base.Scenario, base.Strategies, base.Environments)
	_, _ = fmt.Fprintf(w, "Base `%s` (%s), head `%s` (%s).\n\n", base.Commit, base.Label, head.Commit, head.Label)
	for _, r := range []*benchmark.Report{base, head} {
		for i := range r.Phases {
			if n := len(r.Phases[i].Unfinished); n > 0 {
				_, _ = fmt.Fprintf(w, "> **%s: phase %s left %d of %d promotions unfinished.**\n\n",
					r.Label, r.Phases[i].Name, n, r.Phases[i].Expected)
			}
		}
	}
	_, _ = fmt.Fprintln(w, "| Metric | Base | Head | Change |")
	_, _ = fmt.Fprintln(w, "|---|---:|---:|---:|")
	for _, r := range rows() {
		b, h := r.value(base), r.value(head)
		if math.IsNaN(b) && math.IsNaN(h) {
			continue
		}
		name := r.name
		if r.unit != "" {
			name += " (" + r.unit + ")"
		}
		_, _ = fmt.Fprintf(w, "| %s | %s | %s | %s |\n", name, format(b), format(h), change(b, h))
	}
	_, _ = fmt.Fprintln(w)
}

func format(v float64) string {
	switch {
	case math.IsNaN(v):
		return "–"
	case v == math.Trunc(v) && math.Abs(v) < 1e9:
		return fmt.Sprintf("%.0f", v)
	case math.Abs(v) >= 100:
		return fmt.Sprintf("%.0f", v)
	case math.Abs(v) >= 10:
		return fmt.Sprintf("%.1f", v)
	default:
		return fmt.Sprintf("%.2f", v)
	}
}

func change(b, h float64) string {
	if math.IsNaN(b) || math.IsNaN(h) {
		return "–"
	}
	if b == 0 {
		if h == 0 {
			return "0%"
		}
		return "new"
	}
	return fmt.Sprintf("%+.0f%%", (h-b)/math.Abs(b)*100)
}
