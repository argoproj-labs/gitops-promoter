package git

import (
	"os"
	"sync"
	"time"

	"github.com/argoproj-labs/gitops-promoter/internal/metrics"
)

// CommandStat aggregates the git subprocesses this process ran for one git subcommand (the first git argument, for
// example "fetch" or "cat-file").
type CommandStat struct {
	// Count is the number of subprocesses started.
	Count int64
	// Failures is the number of subprocesses that failed to start or exited non-zero.
	Failures int64
	// Wall is the total time from start to exit.
	Wall time.Duration
	// User and System are the total CPU time of the subprocesses, including the helpers each one started and waited
	// for (for example git-remote-https and index-pack under git fetch).
	User   time.Duration
	System time.Duration
}

type commandStatSet struct {
	stats map[string]*CommandStat
	mu    sync.Mutex
}

var commandStats = &commandStatSet{stats: map[string]*CommandStat{}}

func (s *commandStatSet) record(subcommand string, wall time.Duration, state *os.ProcessState, failed bool) {
	var user, system time.Duration
	if state != nil {
		user, system = state.UserTime(), state.SystemTime()
	}
	result := metrics.GitOperationResultSuccess
	if failed {
		result = metrics.GitOperationResultFailure
	}
	metrics.RecordGitSubprocess(subcommand, result, wall, user, system)

	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.stats[subcommand]
	if !ok {
		st = &CommandStat{}
		s.stats[subcommand] = st
	}
	st.Count++
	if failed {
		st.Failures++
	}
	st.Wall += wall
	st.User += user
	st.System += system
}

// Stats returns cumulative counts, wall time and CPU time of the git subprocesses this process has run, keyed by git
// subcommand. The same values are exported as the git_subprocess* Prometheus metrics; Stats lets tests read them
// without a metrics registry. The values only grow; callers measuring an interval take two snapshots and subtract.
//
// Stats is concurrency-safe.
func Stats() map[string]CommandStat {
	commandStats.mu.Lock()
	defer commandStats.mu.Unlock()
	out := make(map[string]CommandStat, len(commandStats.stats))
	for k, v := range commandStats.stats {
		out[k] = *v
	}
	return out
}
