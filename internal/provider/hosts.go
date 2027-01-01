package provider

import (
	"context"
	"errors"
	"strings"

	"github.com/saschazesiger/CI-Plane/internal/model"
)

// Hosts runs runners: the workers do, and every provider.
type Hosts interface {
	// Start starts a runner. It first removes anything left under the same
	// name, so it can be repeated.
	Start(ctx context.Context, w model.Worker, spec RunnerSpec) error
	// Remove removes everything of a runner. nil if nothing is left.
	Remove(ctx context.Context, w model.Worker, runner string) error
	// List lists the runners, running or ended, including ones the engine
	// does not know. A provider lists only those it started, and says of
	// those it cannot ask about that they run: nothing is lost because a
	// provider does not answer.
	List(ctx context.Context, w model.Worker) ([]Container, error)
	// Status returns the live view of a worker or a pool; it never blocks.
	Status(workerID int64) Status
}

// ErrPassing marks a failed start that says nothing about where it was
// tried: a rate limit, a network error, an error of GitHub's own. It is not
// counted against the host.
var ErrPassing = errors.New("a passing failure")

// Passing marks err as ErrPassing; nil stays nil.
func Passing(err error) error {
	if err == nil {
		return nil
	}
	return passing{err}
}

type passing struct{ error }

func (p passing) Unwrap() error        { return p.error }
func (p passing) Is(target error) bool { return target == ErrPassing }

// RunnerSpec is what a worker needs to start a runner.
type RunnerSpec struct {
	Name      string // also the prefix of every Docker object of the runner
	JITConfig string
	Image     string
	DindImage string
	// MemMB is the memory of the size: the minimum of the job where the
	// worker holds each job in a slice of its own, and the limit of each
	// container where it cannot. 0 = none.
	MemMB int
	// MemMaxMB is the most the job may use in its slice, all its containers
	// together, and SliceMemMB what all runners of the worker together may
	// use. 0 = no limit.
	MemMaxMB   int
	SliceMemMB int
	// CPUs is how many CPUs the job sees and may use, so that build tools and
	// test runners start as many processes on every worker; 0 = all.
	CPUs int
	// CPUPriority is one of model.CPUPriorities; empty means normal. It
	// decides who gets the CPUs when they are contended.
	CPUPriority string
	// NoCache: the worker keeps nothing for later jobs, so the runner gets
	// neither the job cache nor the registry mirror.
	NoCache bool
	// On a pool: its id, and the machine the runner runs on.
	Pool    int64
	Machine string
}

// Container is the runner container of one runner on a worker.
type Container struct {
	Runner   string // runner name
	Running  bool
	ExitCode int
	// Why is what a runner on a pool said last before it failed, where
	// CI-Plane can read it and the person could not look it up.
	Why string
	// OOMKilled says that the kernel stopped a process of the runner for
	// lack of memory. Where the job had a slice of its own, its counters
	// tell why: OverLimit, a limit inside the job was reached (its own, or
	// one it set on a container it started); MemoryFull, none was, so the
	// runners of the worker together, or the server itself, were out of
	// memory. Without the slice neither is known. InnerLimit: only limits
	// the job set itself on containers it started were reached, which its
	// own tests may well be about; it says nothing about the worker.
	OOMKilled  bool
	OverLimit  bool
	InnerLimit bool
	MemoryFull bool
}

// Status is the live view of a worker or a pool.
type Status struct {
	Connected  bool
	Error      string  // why it is not connected
	At         int64   // time of the values below; 0 = none yet
	Load1      float64 // load average over one minute
	CPUPct     float64 // CPU in use, 0..100, over the last few seconds
	CPUAvgPct  float64 // the same, smoothed over about a minute; 0 = not measured
	MemAvailMB int
	MemTotalMB int
	CPUs       int // how many CPUs the server has; 0 = not reported
	DiskFreeMB int
	DiskMB     int
	// Uses is what each runner on the server uses, by UseKey of its name.
	// nil = the server cannot tell its runners apart.
	Uses map[string]Use
	// OtherCPUs is how many CPUs everything but the runners in Uses uses,
	// smoothed like CPUAvgPct. Only with Uses.
	OtherCPUs float64
	// Past is the MemPeakMB of the latest runners that ended.
	Past []Use
	// Cache is what the server keeps for later jobs; nil = not known yet.
	Cache *CacheUse
}

// CacheUse is the cache of a worker: what it holds, and what the jobs of the
// last 24 hours got from it (hits) and from GitHub (misses).
type CacheUse struct {
	UsedMB  int `json:"usedMb"`
	LimitMB int `json:"limitMb"`
	Hits    int `json:"hits"`
	Misses  int `json:"misses"`
	HitMB   int `json:"hitMb"`
	MissMB  int `json:"missMb"`
	// Problem says why there is none although there should be, for the
	// person in front of the interface.
	Problem string `json:"problem,omitempty"`
}

// Use is what one runner really uses, its containers and everything they
// started.
type Use struct {
	CPUs      float64 // over the last few seconds
	CPUsAvg   float64 // the same, smoothed over about a minute
	MemMB     int     // memory that cannot be taken back: without the cache of files
	MemPeakMB int     // the most MemMB was so far
}

// UseKey is the key of a runner in Uses: its name without what a cgroup of
// systemd gives another meaning.
func UseKey(name string) string {
	return strings.Map(func(c rune) rune {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' {
			return c
		}
		return -1
	}, name)
}

// Use returns what the runner of that name uses, if the server knows.
func (st Status) Use(name string) (Use, bool) {
	u, ok := st.Uses[UseKey(name)]
	return u, ok
}

// BusyCPUs is how many of n CPUs are in use by anything on the server: the
// higher of the current and the smoothed value, so that neither a short
// pause of a busy server nor load that has only just begun is missed.
func (st Status) BusyCPUs(n int) float64 {
	if st.At == 0 {
		return 0
	}
	return float64(n) * min(max(st.CPUPct, st.CPUAvgPct, 0), 100) / 100
}
