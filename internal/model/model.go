// Package model holds the domain types shared by every other package.
// Times are Unix milliseconds; zero means "not set".
package model

import (
	"sort"
	"strconv"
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
	RerunCheck  = "check"  // GitHub failed it while its worker was unreachable: lost, or failed by itself?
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
	CPUSettleSec     int    `json:"cpuSettleSec"`     // a new runner holds its CPUs until it worked this long
	ReserveMemMB     int    `json:"reserveMemMb"`     // memory kept for the system on top
	MinDiskFreeMB    int    `json:"minDiskFreeMb"`    // below: worker is disk-full
	MirrorCapMB      int    `json:"mirrorCapMb"`      // registry mirror is emptied above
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
		CPUSettleSec:     120,
		MinDiskFreeMB:    15000,
		MirrorCapMB:      20000,
		StartTimeoutSec:  120,
		IdleTimeoutSec:   600,
		SpareGraceSec:    60,
		JobTimeoutSec:    6 * 3600,
		FailureThreshold: 3,
		NoOvertakeSec:    300,
		HistoryDays:      30,
	}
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

// RelayWorkflow is the file name of the relay workflow, in .github/workflows
// of the relay repository of a pool.
const RelayWorkflow = "ci-plane-relay.yml"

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

// Pool kinds: who runs the machines of a pool. The first three run GitHub
// Actions jobs, so such a pool differs from another only in the machine
// labels of its relay workflow; the kind is the preset the person started
// from. CircleCI is a CI of its own: its runners start through a pipeline
// of a CircleCI project (CircleCIPool) instead of the relay workflow. Depot
// hands out machines through its API, its sandboxes: no repository and no
// workflow is in between (DepotPool).
const (
	PoolGitHub     = "github"     // GitHub-hosted runners, standard or larger
	PoolBlacksmith = "blacksmith" // Blacksmith runners
	PoolCustom     = "custom"     // any other provider with a runs-on label
	PoolCircleCI   = "circleci"   // machines of CircleCI, by resource class
	PoolDepot      = "depot"      // sandboxes of Depot, by CPUs and memory
)

// ValidPoolKind reports whether k is one of the pool kinds.
func ValidPoolKind(k string) bool {
	return k == PoolGitHub || k == PoolBlacksmith || k == PoolCustom || k == PoolCircleCI || k == PoolDepot
}

// CircleCIPool is where the runners of a CircleCI pool start: a pipeline of
// a CircleCI project whose .circleci/config.yml is the one CI-Plane shows.
// The pool's Standard and Large are resource classes of CircleCI's machine
// executor, like large.
type CircleCIPool struct {
	// Project is the project's slug as CircleCI's API names it, like
	// gh/acme/ci-plane-relay, or circleci/<organization id>/<project id>
	// for a project connected through CircleCI's GitHub App.
	Project string `json:"project"`
	// DefinitionID is the pipeline definition that starts the runners,
	// from the project's settings (Project Settings, Pipelines). Needed for
	// projects whose slug starts with circleci/; empty: the project's
	// default pipeline on its default branch.
	DefinitionID string `json:"definitionId"`
	// Branch is the branch with the config; empty: the default branch.
	Branch string `json:"branch"`
	// OrgID and ProjectID are CircleCI's ids of the project and its
	// organisation, read with the token when the pool is saved: the OIDC
	// tokens of its jobs name them.
	OrgID     string `json:"orgId"`
	ProjectID string `json:"projectId"`
	// AccountID is the account of CircleCI (api.CircleAccount) whose token
	// sets the project up and starts its pipelines; 0: the one that sees
	// the project's organisation.
	AccountID int64 `json:"accountId"`
}

// DepotPool is where the runners of a Depot pool start: in sandboxes of an
// organisation on Depot, one per runner. The pool's Standard and Large are
// sizes of sandboxes, like 2x8 (see DepotMachine).
type DepotPool struct {
	// AccountID is the organisation on Depot (api.DepotAccount) whose token
	// starts the sandboxes.
	AccountID int64 `json:"accountId"`
	// Plan is the plan of that organisation, one of the Depot plans: how
	// many sandbox minutes a month come with it. Depot does not say it
	// through its API.
	Plan string `json:"plan"`
}

// The plans of Depot.
const (
	DepotDeveloper = "developer"
	DepotStartup   = "startup"
	DepotBusiness  = "business" // minutes and prices by contract
)

// ValidDepotPlan reports whether s is one of Depot's plans.
func ValidDepotPlan(s string) bool {
	return s == DepotDeveloper || s == DepotStartup || s == DepotBusiness
}

// DepotIncluded is how many sandbox minutes a month come with a plan of
// Depot, counted at 2 CPUs; 0 for a plan by contract. Sandboxes and Depot CI
// share them.
func DepotIncluded(plan string) int {
	switch plan {
	case DepotDeveloper:
		return 2000
	case DepotStartup:
		return 20000
	}
	return 0
}

// DepotMinuteUSD is what a minute of a sandbox with 2 CPUs costs on Depot
// once the included ones are used up: $0.00005 per CPU and second.
const DepotMinuteUSD = 0.006

// DepotMachine is a size of Depot's sandboxes: 4x16 is 4 CPUs and 16 GB of
// memory, 4x16-arm the same on ARM.
type DepotMachine struct {
	CPUs, MemGB int
	ARM         bool
}

// ParseDepotMachine reads a size like 4x16 or 4x16-arm. Sandboxes have 2 to
// 64 CPUs and up to 4 GB of memory for each.
func ParseDepotMachine(s string) (DepotMachine, bool) {
	var m DepotMachine
	size, arm := strings.CutSuffix(s, "-arm")
	cpus, mem, ok := strings.Cut(size, "x")
	if !ok {
		return m, false
	}
	var err1, err2 error
	m.CPUs, err1 = strconv.Atoi(cpus)
	m.MemGB, err2 = strconv.Atoi(mem)
	m.ARM = arm
	if err1 != nil || err2 != nil || m.CPUs < 2 || m.CPUs > 64 || m.CPUs%2 != 0 || m.MemGB < 4 || m.MemGB > 4*m.CPUs {
		return DepotMachine{}, false
	}
	return m, true
}

// Rate is how many of the plan's sandbox minutes a minute on the machine
// uses: Depot counts them at 2 CPUs.
func (m DepotMachine) Rate() float64 { return float64(m.CPUs) / 2 }

// IsCircleCI reports whether the pool runs its runners on CircleCI.
func (p Pool) IsCircleCI() bool { return p.Kind == PoolCircleCI }

// IsDepot reports whether the pool runs its runners in sandboxes of Depot.
func (p Pool) IsDepot() bool { return p.Kind == PoolDepot }

// IsRelay reports whether the pool runs its runners through the relay
// workflow in a repository on GitHub.
func (p Pool) IsRelay() bool { return !p.IsCircleCI() && !p.IsDepot() }

// Through names where the pool starts its runners, for messages: the relay
// repository, the CircleCI project, or Depot.
func (p Pool) Through() string {
	switch {
	case p.IsCircleCI():
		return "the CircleCI project " + p.CircleCI.Project
	case p.IsDepot():
		return "Depot"
	}
	return p.Repo
}

// RunNoun is what runs one runner of the pool, for messages: a run of the
// relay workflow, a pipeline on CircleCI, or a sandbox on Depot.
func (p Pool) RunNoun() string {
	switch {
	case p.IsCircleCI():
		return "pipeline on CircleCI"
	case p.IsDepot():
		return "sandbox on Depot"
	}
	return "run of the relay workflow"
}

// Counter names who counts the pool's usage and keeps the logs of its
// runs, for messages.
func (p Pool) Counter() string {
	switch {
	case p.IsCircleCI():
		return "CircleCI"
	case p.IsDepot():
		return "Depot"
	}
	return "GitHub"
}

// Runs says where the person sees what happened to the runs of the pool.
func (p Pool) Runs() string {
	if p.IsCircleCI() {
		return "The latest pipelines of the CircleCI project " + p.CircleCI.Project + " show what happened there"
	}
	if p.IsDepot() {
		return "The latest sandboxes of the organisation on Depot show what happened there"
	}
	return "The latest runs of " + RelayWorkflow + " in " + p.Repo + " show what happened there"
}

// DefaultRunLimitMin is how long a run of the relay workflow may take
// (timeout-minutes): six hours, GitHub's own limit.
const DefaultRunLimitMin = 360

// depotRunLimitMin is how long a sandbox of Depot may live: a day.
const depotRunLimitMin = 24 * 60

// RunLimit is how many minutes a runner may live on the pool before the
// provider ends it: RunLimitMin, or six hours; a day on Depot.
func (p Pool) RunLimit() int {
	if p.IsDepot() {
		return depotRunLimitMin
	}
	if p.RunLimitMin <= 0 {
		return DefaultRunLimitMin
	}
	return p.RunLimitMin
}

// Pool is a source of runners that CI-Plane does not run itself: machines of
// GitHub or of another provider of GitHub Actions runners. CI-Plane starts a
// runner there by running the relay workflow in the pool's repository on a
// machine of the pool. To the scheduler a pool is one more worker with a
// tier: it is used when no worker or pool of a lower tier has room.
type Pool struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	Kind string `json:"kind"` // one of the pool kinds
	// AccountID is the app that starts the relay workflow: a runner account
	// as a rule, or an account of the repository integration. 0 (pools of
	// earlier versions): the integration account that sees Repo.
	AccountID int64  `json:"accountId"`
	Repo      string `json:"repo"`     // owner/name of the private repository with the relay workflow
	Tier      int    `json:"tier"`     // 1 is used first; workers of the same tier go first
	Position  int    `json:"position"` // order inside a tier
	Enabled   bool   `json:"enabled"`
	AfterSec  int    `json:"afterSec"` // only for jobs that have waited this long; 0 = at once
	Max       int    `json:"max"`      // runners at the same time
	Standard  string `json:"standard"` // runs-on label of the machine for standard jobs
	Large     string `json:"large"`    // the same for large jobs; empty = they do not go here
	// BudgetKind says what limits the pool per calendar month (UTC): one of
	// the budget kinds; empty is BudgetMinutes.
	BudgetKind string `json:"budgetKind"`
	// BudgetMin is how many minutes of runner time the pool may use per
	// month under BudgetMinutes; 0 = no limit.
	BudgetMin int `json:"budgetMin"`
	// BudgetUSD is how many US dollars the pool may cost per month under
	// BudgetDollars, as GitHub bills them.
	BudgetUSD int `json:"budgetUsd"`
	// BudgetCredits is how many credits of CircleCI the pool may use per
	// month under BudgetCredits, like the 30,000 of the Free plan.
	BudgetCredits int `json:"budgetCredits"`
	// Enterprise is the slug of the enterprise the relay repository's
	// organisation belongs to, for BudgetGitHub: such an organisation has
	// its budgets there. Empty: the budgets of the organisation itself.
	Enterprise string `json:"enterprise"`
	// RunLimitMin is how long the provider lets a run take, in minutes: on
	// CircleCI, the longest job of the plan. 0: six hours.
	RunLimitMin int `json:"runLimitMin"`
	// CircleCI is where a pool of kind PoolCircleCI starts its runners.
	CircleCI CircleCIPool `json:"circleci"`
	// Depot is where a pool of kind PoolDepot starts its runners.
	Depot DepotPool `json:"depot"`

	// Kept by the engine.
	Month       string `json:"month"`       // the month UsedSec belongs to, like 2026-11
	UsedSec     int64  `json:"usedSec"`     // runner time used in Month by runners that are gone
	Fails       int    `json:"fails"`       // failed starts in a row
	PausedUntil int64  `json:"pausedUntil"` // no runner is started before; 0 = not paused
	PauseReason string `json:"pauseReason"` // why the last start failed
	CreatedAt   int64  `json:"createdAt"`
	// Usage is what GitHub counts of the pool's Actions minutes, read now
	// and then; only for pools of GitHub-hosted runners.
	Usage PoolUsage `json:"usage"`
}

// The budget kinds of a pool. All but BudgetMinutes rest on what the
// provider counts, so they are for pools of GitHub-hosted runners, on
// CircleCI and on Depot only.
const (
	BudgetMinutes = "minutes" // runner minutes; CI-Plane counts them, GitHub's count too where it can read it
	BudgetDollars = "dollars" // US dollars billed for the relay repository's Actions minutes, or by Depot for sandboxes beyond the plan
	BudgetFree    = "free"    // only the minutes included in the plan of the owner, or of the organisation on Depot
	BudgetGitHub  = "github"  // the budgets set on GitHub that stop usage
	// BudgetCredits is CircleCI's credits, for pools on CircleCI: what
	// CircleCI counts for the pipelines of the pool's project.
	BudgetCredits = "credits"
)

// ValidBudgetKind reports whether k is one of the budget kinds.
func ValidBudgetKind(k string) bool {
	return k == BudgetMinutes || k == BudgetDollars || k == BudgetFree || k == BudgetGitHub || k == BudgetCredits
}

// Budget is the kind of the pool's budget, BudgetMinutes for pools of
// earlier versions.
func (p Pool) Budget() string {
	if p.BudgetKind == "" {
		return BudgetMinutes
	}
	return p.BudgetKind
}

// UsesBilling reports whether the pool's budget rests on what its provider
// counts (GitHub's billing, CircleCI's credits), so that it takes no jobs
// while CI-Plane cannot read it.
func (p Pool) UsesBilling() bool { return p.Budget() != BudgetMinutes }

// PoolUsage is GitHub's account of the Actions minutes of a pool in one
// month: those of its relay repository, priced per machine, and what the
// owner pays for Actions minutes as a whole.
type PoolUsage struct {
	Month string `json:"month"` // like 2026-11; the numbers belong to it
	At    int64  `json:"at"`    // when they were read; 0 = never
	Tried int64  `json:"tried"` // when the last reading began, whether it worked or not
	// Of the relay repository.
	Minutes float64 `json:"minutes"`
	// RateUSD is the list price of a minute of the relay repository in the
	// latest reading that had minutes, this month or before: the price of
	// the minutes GitHub does not show yet.
	RateUSD  float64        `json:"rateUsd"`
	GrossUSD float64        `json:"grossUsd"` // at the list price
	NetUSD   float64        `json:"netUsd"`   // billed, after the included minutes
	Machines []MachineUsage `json:"machines"` // per SKU, most minutes first
	// AccountNetUSD is what the owner is billed for Actions minutes this
	// month, over all repositories: above zero, the included minutes are
	// used up.
	AccountNetUSD float64 `json:"accountNetUsd"`
	// Plan is the plan of the relay repository's owner on GitHub, like
	// enterprise, and IncludedMin the Actions minutes a month that come
	// with it; 0 = not known. IncludedUsedMin is how many of them are used:
	// the minutes of private repositories that GitHub did not bill, of the
	// owner or, where the pool names one, of its whole enterprise. Public
	// repositories use none.
	Plan            string  `json:"plan"`
	IncludedMin     int     `json:"includedMin"`
	IncludedUsedMin float64 `json:"includedUsedMin"`
	// Budgets are the budgets on GitHub that cover the relay repository's
	// Actions minutes; read only for BudgetGitHub.
	Budgets []GitHubBudget `json:"budgets"`
	// Of a pool on CircleCI: the credits CircleCI counts for the pipelines
	// of its project this month (Minutes are their minutes), the credits a
	// minute cost in the latest reading that had any, this month or before,
	// and the runner time CI-Plane had counted for the pool's runners that
	// had ended when it was read, which CircleCI's credits already cover.
	Credits    float64 `json:"credits"`
	CreditRate float64 `json:"creditRate"`
	OwnSec     int64   `json:"ownSec"`
	// Of a pool on Depot, IncludedUsedMin is how many sandbox minutes the
	// whole organisation used in Depot's current billing period, beyond
	// IncludedMin too, and PeriodEnd when that period ends (Unix ms).
	PeriodEnd int64 `json:"periodEnd"`
	// Error says why the last reading failed, and since when readings fail;
	// the numbers above are those of the last one that worked.
	Error        string `json:"error"`
	FailingSince int64  `json:"failingSince"`
}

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

// IncludedMinutes is how many Actions minutes a month come with a plan of
// GitHub, by its name in the API; 0 for a plan CI-Plane does not know.
// GitHub publishes them, but not through its API.
func IncludedMinutes(plan string) int {
	switch strings.ToLower(plan) {
	case "free":
		return 2000
	case "pro", "team":
		return 3000
	case "enterprise":
		return 50000
	}
	return 0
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
