// Package model holds the domain types shared by every other package.
// Times are Unix milliseconds; zero means "not set".
package model

import (
	"math"
	"sort"
	"strings"
)

// Job states.
const (
	JobQueued    = "queued"    // waiting for a runner
	JobAssigned  = "assigned"  // a runner is being started for it
	JobRunning   = "running"   // a runner took it
	JobCompleted = "completed" // finished on GitHub
	JobIgnored   = "ignored"   // labels do not match; Reason says why
)

// Runner states.
const (
	RunnerProvisioning = "provisioning" // registering at GitHub and starting containers
	RunnerStarting     = "starting"     // containers run, runner not online yet
	RunnerIdle         = "idle"         // online, waiting for a job
	RunnerBusy         = "busy"         // runs a job
	RunnerCleaning     = "cleaning"     // being removed from the worker and from GitHub
	RunnerRemoved      = "removed"      // gone; kept as history
)

// Worker states (derived by the engine; Enabled and Draining are set by the user).
const (
	WorkerSetup       = "setup"       // added, never connected
	WorkerOnline      = "online"      // connected and healthy
	WorkerUnreachable = "unreachable" // SSH connection lost
	WorkerUnhealthy   = "unhealthy"   // too many failed starts in a row
	WorkerDiskFull    = "disk-full"   // free disk under the threshold
)

// CPU priorities of a worker: how the runners on it compete for CPU with
// everything else on the server.
const (
	PriorityNormal     = "normal"     // like any other container
	PriorityLow        = "low"        // a quarter of the weight of everything else on the server
	PriorityBackground = "background" // only the CPU nothing else on the server wants
)

// CPUPriorities lists the priorities, highest first.
var CPUPriorities = []string{PriorityNormal, PriorityLow, PriorityBackground}

// ValidPriority reports whether p is one of CPUPriorities.
func ValidPriority(p string) bool {
	return p == PriorityNormal || p == PriorityLow || p == PriorityBackground
}

// CPUShares is the Docker --cpu-shares value of a priority; 0 leaves
// Docker's default (1024). The weight only matters while the CPUs are
// contended: it is never a limit.
func CPUShares(priority string) int {
	switch priority {
	case PriorityLow:
		return 256
	case PriorityBackground:
		return 2
	}
	return 0
}

// What happens to a job whose runner was lost while it ran (Job.Rerun).
const (
	RerunLost   = "lost"   // its runner disappeared; GitHub has not said yet how the job ended
	RerunMemory = "memory" // its worker ran out of memory while it ran; GitHub has not said yet how the job ended
	RerunLimit  = "limit"  // it reached a limit of its own (memory, time) while it ran: never run again, however its runner ended
	RerunCheck  = "check"  // GitHub failed it while its worker was unreachable: lost, or failed by itself?
	RerunGone   = "gone"   // GitHub failed it before its steps ended: lost, unless it reached a memory limit of its own
	RerunWanted = "wanted" // GitHub failed it because of that: ask GitHub to run it again
	RerunDone   = "done"   // GitHub runs it again, as a new job
	RerunFailed = "failed" // GitHub could not be made to run it again
)

// MaxRunAttempts is how often a job is run at most when its worker is lost
// again and again: the first run and two more.
const MaxRunAttempts = 3

// Event levels.
const (
	LevelInfo  = "info"
	LevelWarn  = "warn"
	LevelError = "error"
)

// Account is one GitHub App, owned by and installed on one user or organisation.
type Account struct {
	ID             int64  `json:"id"` // GitHub App id
	Slug           string `json:"slug"`
	Owner          string `json:"owner"`
	OwnerType      string `json:"ownerType"` // "User" or "Organization"
	HTMLURL        string `json:"htmlUrl"`
	InstallationID int64  `json:"installationId"` // 0 until the app is installed
	Enabled        bool   `json:"enabled"`
	MaxParallel    int    `json:"maxParallel"` // 0 = unlimited
	CreatedAt      int64  `json:"createdAt"`
	// Runners marks a runner account: an app that only starts the runners
	// of pools in its relay repositories. It receives no jobs, registers
	// no runners, and its repositories are not CI-Plane's repositories.
	Runners bool `json:"runners"`
}

// IsOrg reports whether runners are registered on the organisation.
func (a Account) IsOrg() bool { return a.OwnerType == "Organization" }

// Repo is a repository the app of an account is installed on.
type Repo struct {
	ID          int64  `json:"id"` // GitHub repository id
	AccountID   int64  `json:"accountId"`
	FullName    string `json:"fullName"` // owner/name
	Private     bool   `json:"private"`
	Enabled     bool   `json:"enabled"`
	MaxParallel int    `json:"maxParallel"` // 0 = unlimited
	LastJobAt   int64  `json:"lastJobAt"`
}

// NewRepo is a repository seen for the first time. It takes no jobs until
// someone activates it under Repositories: an app installed on all
// repositories of an account should not hand the workers every one of
// them, and a public one least of all (anyone can open a pull request
// against it, and its workflows would then run that person's code).
func NewRepo(id, accountID int64, fullName string, private bool) Repo {
	return Repo{ID: id, AccountID: accountID, FullName: fullName, Private: private}
}

// Worker is a host that runs runners.
type Worker struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Host        string `json:"host"`
	Port        int    `json:"port"`
	User        string `json:"user"`
	HostKey     string `json:"hostKey"` // authorized_keys format, pinned at first contact
	Tier        int    `json:"tier"`    // 1 is filled first
	Position    int    `json:"position"`
	Enabled     bool   `json:"enabled"`
	Draining    bool   `json:"draining"`
	CPUPriority string `json:"cpuPriority"` // one of CPUPriorities
	CacheMB     int    `json:"cacheMb"`     // see CacheLimitMB; 0 = automatic, CacheOff = none
	State       string `json:"state"`
	StateReason string `json:"stateReason"`
	CPUs        int    `json:"cpus"`
	MemMB       int    `json:"memMb"`
	DiskMB      int    `json:"diskMb"`
	Docker      string `json:"docker"` // Docker version
	Failures    int    `json:"failures"`
	LastSeenAt  int64  `json:"lastSeenAt"`
	CreatedAt   int64  `json:"createdAt"`
}

// CacheOff as the CacheMB of a worker: it keeps nothing for later jobs.
const CacheOff = -1

// The automatic size of the cache of a worker: a tenth of its disk, but
// enough to be of use and not more than helps.
const (
	minAutoCacheMB = 5 << 10
	maxAutoCacheMB = 50 << 10
)

// CacheLimitMB is the most this worker keeps for later jobs, all of it
// together: entries of the Actions cache and images of Docker Hub.
func (w Worker) CacheLimitMB() int {
	switch {
	case w.CacheMB > 0:
		return w.CacheMB
	case w.CacheMB < 0:
		return 0
	}
	return min(max(w.DiskMB/10, minAutoCacheMB), maxAutoCacheMB)
}

// Job is a workflow job seen on GitHub.
type Job struct {
	ID           int64    `json:"id"` // GitHub job id
	RunID        int64    `json:"runId"`
	AccountID    int64    `json:"accountId"`
	RepoID       int64    `json:"repoId"`
	Repo         string   `json:"repo"` // owner/name
	Name         string   `json:"name"`
	Workflow     string   `json:"workflow"`
	Branch       string   `json:"branch"`
	HTMLURL      string   `json:"htmlUrl"`
	Labels       []string `json:"labels"`
	Size         string   `json:"size"`
	State        string   `json:"state"`
	Reason       string   `json:"reason"`
	Conclusion   string   `json:"conclusion"`
	RunnerID     string   `json:"runnerId"` // designated or bound runner
	Attempts     int      `json:"attempts"`
	NextTryAt    int64    `json:"nextTryAt"`
	AvoidWorker  int64    `json:"avoidWorker"` // worker of the last failed start
	QueuedAt     int64    `json:"queuedAt"`
	StartedAt    int64    `json:"startedAt"`
	CompletedAt  int64    `json:"completedAt"`
	UpdatedAt    int64    `json:"updatedAt"`
	WaitingSince int64    `json:"waitingSince"` // when it last became queued in CI-Plane
	RunAttempt   int      `json:"runAttempt"`   // attempt of its run on GitHub; 0 = not known
	Rerun        string   `json:"rerun"`        // one of the Rerun constants, or empty
}

// Runner is one ephemeral runner on a worker.
type Runner struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"` // name on GitHub and prefix of its containers
	WorkerID  int64    `json:"workerId"`
	AccountID int64    `json:"accountId"`
	RepoID    int64    `json:"repoId"`
	Repo      string   `json:"repo"`
	JobID     int64    `json:"jobId"`   // job it serves (designated, later bound); 0 = none
	ForgeID   int64    `json:"forgeId"` // runner id on GitHub; 0 = not registered
	Labels    []string `json:"labels"`
	Size      string   `json:"size"`
	CPUs      float64  `json:"cpus"`  // free CPUs its size asked for; held until its real load shows
	MemMB     int      `json:"memMb"` // reserved, and the limit of its containers
	State     string   `json:"state"`
	Error     string   `json:"error"`
	Failed    bool     `json:"failed"` // the start failed (as opposed to a normal end)
	CreatedAt int64    `json:"createdAt"`
	StartedAt int64    `json:"startedAt"` // containers started
	OnlineAt  int64    `json:"onlineAt"`
	BusyAt    int64    `json:"busyAt"`
	SpareAt   int64    `json:"spareAt"` // since when it has no job to serve
	EndedAt   int64    `json:"endedAt"` // cleaning began
	RemovedAt int64    `json:"removedAt"`
}

// Active reports whether the runner still holds capacity on its worker.
func (r Runner) Active() bool { return r.State != RunnerRemoved }

// Waiting reports whether the runner could still take a job.
func (r Runner) Waiting() bool {
	return r.State == RunnerProvisioning || r.State == RunnerStarting || r.State == RunnerIdle
}

// Event is one line of a timeline.
type Event struct {
	ID       int64  `json:"id"`
	At       int64  `json:"at"`
	Level    string `json:"level"`
	Kind     string `json:"kind"`
	Message  string `json:"message"`
	JobID    int64  `json:"jobId,omitempty"`
	RunnerID string `json:"runnerId,omitempty"`
	WorkerID int64  `json:"workerId,omitempty"`
}

// The two sizes. A job is standard unless its runs-on names the large one.
const (
	SizeStandard = "standard"
	SizeLarge    = "large"
)

// Size is what a job of that size needs on a worker: CPUs that must be free
// for it to start there (never a limit), and memory that is reserved for it
// and is the limit of its containers. On a pool it chooses the machine.
type Size struct {
	Name  string  `json:"name"`
	CPUs  float64 `json:"cpus"`
	MemMB int     `json:"memMb"`
	// Aliases are other labels that mean this size, kept so that workflows
	// written for earlier versions (size-s, size-m, ...) keep running.
	Aliases []string `json:"aliases,omitempty"`
}

// Is reports whether a label means this size.
func (z Size) Is(label string) bool {
	if z.Name == label {
		return true
	}
	for _, a := range z.Aliases {
		if a == label {
			return true
		}
	}
	return false
}

// Settings are the values editable in the interface.
type Settings struct {
	BaseLabel        string `json:"baseLabel"`
	Sizes            []Size `json:"sizes"` // standard and large
	DefaultSize      string `json:"defaultSize"`
	RunnerImage      string `json:"runnerImage"`
	DindImage        string `json:"dindImage"`
	MirrorImage      string `json:"mirrorImage"`
	ReservePct       int    `json:"reservePct"`       // share of CPU and memory kept for the system
	JobCPUs          int    `json:"jobCpus"`          // how many CPUs a job sees and may use on a worker; 0 = all
	CPUSettleSec     int    `json:"cpuSettleSec"`     // a new runner holds its CPUs until it worked this long
	ReserveMemMB     int    `json:"reserveMemMb"`     // memory kept for the system on top
	MinDiskFreeMB    int    `json:"minDiskFreeMb"`    // below: worker is disk-full
	StartTimeoutSec  int    `json:"startTimeoutSec"`  // runner must be online within
	IdleTimeoutSec   int    `json:"idleTimeoutSec"`   // idle runner is removed after
	SpareGraceSec    int    `json:"spareGraceSec"`    // runner without a job to serve is removed after
	JobTimeoutSec    int    `json:"jobTimeoutSec"`    // hard limit of a job
	FailureThreshold int    `json:"failureThreshold"` // failed starts in a row until unhealthy
	NoOvertakeSec    int    `json:"noOvertakeSec"`    // a job waiting this long is not overtaken
	HistoryDays      int    `json:"historyDays"`      // finished jobs and events are kept for
}

// DefaultRunnerImage is CI-Plane's own runner image (runner/Dockerfile).
// FormerDefaultRunnerImage, the bare official image, was the default before
// it; an installation that still has it stored gets the new default.
const (
	DefaultRunnerImage       = "ghcr.io/saschazesiger/ci-plane-runner:latest"
	FormerDefaultRunnerImage = "ghcr.io/actions/actions-runner:latest"
)

// DefaultSettings returns the values of a fresh installation.
func DefaultSettings() Settings {
	return Settings{
		BaseLabel: "ci-plane",
		Sizes: []Size{
			{Name: SizeStandard, CPUs: 4, MemMB: 8192, Aliases: []string{"size-s", "size-m"}},
			{Name: SizeLarge, CPUs: 8, MemMB: 16384, Aliases: []string{"size-l", "size-xl"}},
		},
		DefaultSize:      SizeStandard,
		RunnerImage:      DefaultRunnerImage,
		DindImage:        "docker:dind",
		MirrorImage:      "registry:2",
		ReservePct:       10,
		ReserveMemMB:     1024,
		JobCPUs:          4,
		CPUSettleSec:     120,
		MinDiskFreeMB:    15000,
		StartTimeoutSec:  120,
		IdleTimeoutSec:   600,
		SpareGraceSec:    60,
		JobTimeoutSec:    6 * 3600,
		FailureThreshold: 3,
		NoOvertakeSec:    300,
		HistoryDays:      30,
	}
}

// CPUsOf is how many CPUs a job of a runner with cpus sees and may use on a
// worker: never fewer than its size asks for. 0 = all of the worker.
func (s Settings) CPUsOf(cpus float64) int {
	if s.JobCPUs <= 0 {
		return 0
	}
	return max(s.JobCPUs, int(math.Ceil(cpus)))
}

// TwoSizes turns the sizes of an earlier version, any number of them with
// names of the person's choice, into the two there are now. Standard is what
// the default size was; large is the largest one, so no job gets less memory
// than before. The old names stay as aliases of the size they became part
// of. It reports whether anything changed.
func (s Settings) TwoSizes() (Settings, bool) {
	if len(s.Sizes) == 2 && s.Sizes[0].Name == SizeStandard && s.Sizes[1].Name == SizeLarge && s.DefaultSize == SizeStandard {
		return s, false
	}
	def := DefaultSettings()
	std, large := def.Sizes[0], def.Sizes[1]
	std.Aliases, large.Aliases = nil, nil
	if len(s.Sizes) > 0 {
		base := s.Sizes[0]
		for _, z := range s.Sizes {
			if z.Is(s.DefaultSize) {
				base = z
			}
		}
		std.CPUs, std.MemMB = base.CPUs, base.MemMB
		large.CPUs, large.MemMB = base.CPUs*2, base.MemMB*2
		bigger := false
		for _, z := range s.Sizes {
			names := append([]string{z.Name}, z.Aliases...)
			if z.MemMB > base.MemMB || (z.MemMB == base.MemMB && z.CPUs > base.CPUs) {
				if !bigger || z.MemMB > large.MemMB {
					large.CPUs, large.MemMB = z.CPUs, z.MemMB
				}
				bigger = true
				large.Aliases = append(large.Aliases, names...)
			} else {
				std.Aliases = append(std.Aliases, names...)
			}
		}
	}
	drop := func(list []string) []string {
		var out []string
		for _, a := range list {
			if a != SizeStandard && a != SizeLarge {
				out = append(out, a)
			}
		}
		return out
	}
	std.Aliases, large.Aliases = drop(std.Aliases), drop(large.Aliases)
	s.Sizes, s.DefaultSize = []Size{std, large}, SizeStandard
	return s, true
}

// SizeByName returns the size that a name or an alias means.
func (s Settings) SizeByName(name string) (Size, bool) {
	for _, z := range s.Sizes {
		if z.Is(name) {
			return z, true
		}
	}
	return Size{}, false
}

// Match decides whether a job with these runs-on labels is handled. It
// returns the size name, or a reason why the job is ignored.
func (s Settings) Match(labels []string) (size string, reason string) {
	hasBase := false
	for _, raw := range labels {
		l := strings.ToLower(strings.TrimSpace(raw))
		switch {
		case l == strings.ToLower(s.BaseLabel):
			hasBase = true
		case l == "self-hosted" || l == "linux" || l == "x64":
		default:
			if z, ok := s.SizeByName(l); ok {
				if size != "" && size != z.Name {
					return "", "runs-on names two sizes: " + size + " and " + l
				}
				size = z.Name
				continue
			}
			return "", "unknown label \"" + raw + "\" in runs-on"
		}
	}
	if !hasBase {
		return "", "runs-on does not contain the label \"" + s.BaseLabel + "\""
	}
	if size == "" {
		size = s.DefaultSize
	}
	z, ok := s.SizeByName(size)
	if !ok {
		return "", "the default size \"" + size + "\" does not exist"
	}
	return z.Name, ""
}

// RunnerLabels are the labels a runner of that size registers with. GitHub
// gives a job to any idle runner that has all of the job's labels, so a job
// without a size label may land on a runner of any size.
func (s Settings) RunnerLabels(size string) []string {
	out := []string{"self-hosted", "linux", "x64", s.BaseLabel, size}
	if z, ok := s.SizeByName(size); ok {
		out = append(out[:4], z.Name)
		out = append(out, z.Aliases...)
	}
	return out
}

// LabelKey is a canonical form of a label set.
func LabelKey(labels []string) string {
	c := make([]string, 0, len(labels))
	for _, l := range labels {
		c = append(c, strings.ToLower(strings.TrimSpace(l)))
	}
	sort.Strings(c)
	return strings.Join(c, ",")
}

// Serves reports whether a runner with runnerLabels may take a job with
// jobLabels: GitHub requires every job label on the runner.
func Serves(runnerLabels, jobLabels []string) bool {
	have := map[string]bool{}
	for _, l := range runnerLabels {
		have[strings.ToLower(strings.TrimSpace(l))] = true
	}
	for _, l := range jobLabels {
		if !have[strings.ToLower(strings.TrimSpace(l))] {
			return false
		}
	}
	return true
}

// Connection is an API token of the person at a provider of runners, kept
// sealed under provider.TokenName(ID), and what it belongs to. Pools of its
// kind start their runners with it.
type Connection struct {
	ID   int64  `json:"id"`
	Kind string `json:"kind"` // the kind of pools it is for
	// ExternalID is the provider's own name of what the token belongs to:
	// an organisation, a person. The same one again is the same connection.
	ExternalID string `json:"externalId"`
	Name       string `json:"name"`
	// Scopes are the organisations the token sees, where the provider says
	// it, like gh/acme.
	Scopes    []string `json:"scopes"`
	CreatedAt int64    `json:"createdAt"`
}

// UnknownOwner starts the ExternalID of a connection of an earlier version
// that did not keep whose token it is. Its next token says it.
const UnknownOwner = "unknown:"

// Sees reports whether the token sees an organisation of that name.
func (c Connection) Sees(owner string) bool {
	for _, s := range c.Scopes {
		if owner != "" && strings.EqualFold(s[strings.LastIndex(s, "/")+1:], owner) {
			return true
		}
	}
	return false
}

// Pool is a source of runners that CI-Plane does not run itself: machines of
// a provider (package provider). To the scheduler a pool is one more worker
// with a tier: it is used when nothing of a lower tier has room.
type Pool struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	Kind string `json:"kind"` // who runs its machines: provider.About.Kind
	// AccountID is the account for runners whose app sees Repo; both empty
	// where a provider needs no repository.
	AccountID int64  `json:"accountId"`
	Repo      string `json:"repo"` // owner/name of the private repository its runners start from
	// ConnectionID is the Connection it uses; 0 where a provider needs none.
	ConnectionID int64  `json:"connectionId"`
	Plan         string `json:"plan"` // of the provider (provider.About.Plans)
	// Config holds the settings of the provider's own (provider.About.Fields)
	// and what the provider noted for itself. Nil if there are none.
	Config map[string]string `json:"config"`

	Tier     int    `json:"tier"`     // 1 is used first; a tier takes turns
	Position int    `json:"position"` // order inside a tier, for the eye
	Enabled  bool   `json:"enabled"`
	AfterSec int    `json:"afterSec"` // only for jobs that have waited this long; 0 = at once
	Max      int    `json:"max"`      // runners at the same time
	Standard string `json:"standard"` // machine for standard jobs, as the provider names it
	Large    string `json:"large"`    // the same for large jobs; empty = they do not go here
	// BudgetKind says what limits the pool per calendar month (UTC): one of
	// the budget kinds. Each kind has its own amount, and keeps it while
	// another one is chosen.
	BudgetKind    string `json:"budgetKind"`
	BudgetMin     int    `json:"budgetMin"`
	BudgetUSD     int    `json:"budgetUsd"`
	BudgetCredits int    `json:"budgetCredits"`

	// Kept by the engine.
	Month       string `json:"month"`       // the month UsedSec belongs to, like 2026-11
	UsedSec     int64  `json:"usedSec"`     // runner time used in Month by runners that are gone
	Fails       int    `json:"fails"`       // failed starts in a row
	PausedUntil int64  `json:"pausedUntil"` // no runner is started before; 0 = not paused
	PauseReason string `json:"pauseReason"` // why the last start failed
	CreatedAt   int64  `json:"createdAt"`
	// Usage is what its provider counts, read now and then.
	Usage PoolUsage `json:"usage"`
}

// Owner is the owner of the pool's repository, "" without one.
func (p Pool) Owner() string {
	owner, _, _ := strings.Cut(p.Repo, "/")
	return owner
}

// The budget kinds of a pool. Which of them a pool can have, its provider
// says (provider.About.Budgets).
const (
	BudgetNone    = "none"    // no limit
	BudgetMinutes = "minutes" // minutes of its runners, as CI-Plane counts them
	// The others rest on what the provider counts.
	BudgetFree    = "free"    // only the minutes its plan includes
	BudgetDollars = "dollars" // US dollars beyond them
	BudgetCredits = "credits" // credits of the provider
	BudgetGitHub  = "github"  // the budgets set on GitHub that stop usage
)

// Budget is the kind of the pool's budget, BudgetNone if none is set.
func (p Pool) Budget() string {
	if p.BudgetKind == "" {
		return BudgetNone
	}
	return p.BudgetKind
}

// UsesBilling reports whether the pool's budget rests on what its provider
// counts, so that it takes no jobs while CI-Plane cannot read it.
func (p Pool) UsesBilling() bool { b := p.Budget(); return b != BudgetNone && b != BudgetMinutes }

// PoolUsage is what a provider counts of a pool in one month. A provider
// fills in what it knows.
type PoolUsage struct {
	Month string `json:"month"` // like 2026-11; the numbers belong to it
	At    int64  `json:"at"`    // when they were read; 0 = never
	Tried int64  `json:"tried"` // when the last reading began, whether it worked or not
	// OwnSec is the runner time of the pool's finished runners when it was
	// read: what comes on top since is not in the numbers yet.
	OwnSec int64 `json:"ownSec"`

	// Of the pool: its minutes, and what they cost at the list price and
	// after the included minutes, per machine too.
	Minutes  float64        `json:"minutes"`
	GrossUSD float64        `json:"grossUsd"`
	NetUSD   float64        `json:"netUsd"`
	Machines []MachineUsage `json:"machines"` // most minutes first
	Credits  float64        `json:"credits"`
	// RateUSD and CreditRate are the price of a minute in the latest
	// reading that had minutes, this month or before.
	RateUSD    float64 `json:"rateUsd"`
	CreditRate float64 `json:"creditRate"`

	// Of the account the pool uses, with everything else that uses it: its
	// plan, the minutes a month that come with it (0 = not known), how many
	// of them are used, and what is billed beyond them.
	Plan            string  `json:"plan"`
	IncludedMin     int     `json:"includedMin"`
	IncludedUsedMin float64 `json:"includedUsedMin"`
	AccountNetUSD   float64 `json:"accountNetUsd"`
	// PeriodEnd is when the minutes start anew (Unix ms), where that is not
	// the first of the month.
	PeriodEnd int64 `json:"periodEnd"`
	// Budgets are the budgets set on GitHub that cover the pool; read only
	// for BudgetGitHub.
	Budgets []GitHubBudget `json:"budgets"`

	// Error says why the last reading failed, and since when readings fail;
	// the numbers above are those of the last one that worked.
	Error        string `json:"error"`
	FailingSince int64  `json:"failingSince"`
}

// None reports whether there is no reading, not even a failed one: the pool
// is new, or was changed.
func (u PoolUsage) None() bool { return u.At == 0 && u.Error == "" }

// MachineUsage is the Actions minutes of one SKU, like actions_linux.
type MachineUsage struct {
	SKU      string  `json:"sku"`
	Minutes  float64 `json:"minutes"`
	GrossUSD float64 `json:"grossUsd"`
	NetUSD   float64 `json:"netUsd"`
}

// GitHubBudget is a budget set on GitHub.
type GitHubBudget struct {
	ID          string  `json:"id"`
	Scope       string  `json:"scope"`  // organization, repository, enterprise
	Entity      string  `json:"entity"` // the organisation or repository it is for
	SKU         string  `json:"sku"`    // the product or SKU, like actions
	AmountUSD   int     `json:"amountUsd"`
	ConsumedUSD float64 `json:"consumedUsd"`
	Stop        bool    `json:"stop"` // GitHub stops usage once it is used up
}

// NoPaidUsage reports whether the budget lets nothing be billed: it stops
// usage at 0 dollars, so what is left is what the plan includes.
func (b GitHubBudget) NoPaidUsage() bool { return b.Stop && b.AmountUSD == 0 }

// UsedUp reports whether GitHub stops usage under this budget now. A
// budget of 0 dollars stops at the first cent billed.
func (b GitHubBudget) UsedUp() bool {
	return b.Stop && b.ConsumedUSD > 0 && b.ConsumedUSD >= float64(b.AmountUSD)
}

// WorkerID is the id the runners of the pool carry as their worker: pools
// share the numbers below zero, workers the ones above.
func (p Pool) WorkerID() int64 { return -p.ID }

// IsPool reports whether a worker id is that of a pool.
func IsPool(workerID int64) bool { return workerID < 0 }

// Machine is the runs-on label of the machine for a job of that size, or ""
// if the pool has none for it.
func (p Pool) Machine(size string) string {
	if size == SizeLarge {
		return p.Large
	}
	return p.Standard
}

// poolPauses are the waits after the first, second, ... failed start in a
// row on a pool. Short at first: most failures are a hiccup of the provider
// that is over in minutes. Long in the end: a pool that fails for hours
// (workflow removed, minutes used up) waits for the person or the next
// month, and trying twice a day costs nothing while it notices the fix.
var poolPauses = []int{60, 5 * 60, 15 * 60, 3600, 3 * 3600, 6 * 3600, 12 * 3600}

// PoolPauseSec is how long a pool pauses after its n-th failed start in a row.
func PoolPauseSec(n int) int {
	if n < 1 {
		return 0
	}
	if n > len(poolPauses) {
		n = len(poolPauses)
	}
	return poolPauses[n-1]
}
