package depot

import (
	"strconv"
	"strings"

	"github.com/saschazesiger/CI-Plane/internal/model"
	"github.com/saschazesiger/CI-Plane/internal/provider"
)

// Kind is the kind of the pools on Depot.
const Kind = "depot"

const (
	// minuteUSD is what a minute of a sandbox with 2 CPUs costs on Depot
	// once the included ones are used up: $0.00005 per CPU and second.
	minuteUSD = 0.006
	// runLimitMin is how long a sandbox may live: a day.
	runLimitMin = 24 * 60
)

var (
	_ provider.Provider  = (*Service)(nil)
	_ provider.Connector = (*Service)(nil)
	_ provider.Reader    = (*Service)(nil)
)

// about describes the pools on Depot.
var about = provider.About{
	Kind: Kind, Label: "Depot", Name: "Depot", Icon: "box",
	Summary: "Sandboxes of Depot, which start within seconds. Uses the sandbox minutes of your plan; no repository needed.",
	Docs:    "https://depot.dev/docs/ci/overview#depot-ci-sandboxes",
	Connection: &provider.ConnectionForm{
		Label: "Organisation on Depot", TokenLabel: "API token of Depot",
		Hint: "An API token of the organisation, from API Tokens in its settings on Depot. A token of a project does not work.",
		URL:  "https://depot.dev/orgs/_/settings", Placeholder: "depot_org_...",
	},
	Machine: provider.MachineForm{
		Label: "Sandbox size", Standard: "2x8", Large: "4x16",
		Hint:  "CPUs x GB of memory, like 2x8 or 4x16; with -arm at the end on ARM, which needs a runner image for it.",
		Wrong: "Enter a size of Depot's sandboxes as CPUs x GB of memory, like 2x8 or 4x16: an even number of 2 to 64 CPUs, with up to 4 GB for each.",
		Valid: func(s string) bool { _, ok := parseMachine(s); return ok },
	},
	Plans: []provider.Plan{
		{ID: "developer", Label: "Developer", IncludedMin: 2000},
		{ID: "startup", Label: "Startup", IncludedMin: 20000},
		{ID: "business", Label: "Business", Contract: true},
	},
	Budgets: []provider.Budget{
		{Kind: model.BudgetFree, Label: "Only the included minutes", Plan: true,
			Hint: "Stops once the sandbox minutes of the plan are used up, by Depot CI and other sandboxes of the organisation too."},
		{Kind: model.BudgetDollars, Label: "US dollars", Plan: true, Amount: 10,
			Hint:       "Goes on beyond the included minutes, until this much is used at Depot's price. Credits you have on Depot pay for it.",
			AmountHint: "Beyond the minutes of the plan, for the whole organisation: $0.006 a minute with 2 CPUs."},
		{Kind: model.BudgetMinutes, Label: "Runner minutes", Amount: 2000,
			Hint: "CI-Plane counts the minutes of the runners it starts, whatever the plan includes.", AmountHint: "Per calendar month (UTC)."},
		{Kind: model.BudgetNone, Label: "No limit",
			Hint: "The pool never stops because of its usage: Depot bills everything beyond the plan. CI-Plane still shows the cost."},
	},
	Usage: "Depot counts the sandbox minutes of the whole organisation at 2 CPUs: a minute with 4 CPUs is two. Beyond those of the plan, one costs $0.006. " +
		"CI-Plane adds what its runners used since the last reading.",
	RunLimitMin: runLimitMin, Counter: "Depot", RunNoun: "sandbox on Depot",
	Look: func(model.Pool) string {
		return "The latest sandboxes of the organisation on Depot show what happened there"
	},
}

// About implements provider.Provider.
func (s *Service) About() []provider.About { return []provider.About{about} }

// Describe returns the description of the pools on Depot.
func Describe() provider.About { return about }

// machine is a size of Depot's sandboxes: 4x16 is 4 CPUs and 16 GB of
// memory, 4x16-arm the same on ARM.
type machine struct {
	CPUs, MemGB int
	ARM         bool
}

// parseMachine reads a size like 4x16 or 4x16-arm. Sandboxes have 2 to 64
// CPUs and up to 4 GB of memory for each.
func parseMachine(s string) (machine, bool) {
	var m machine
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
		return machine{}, false
	}
	return m, true
}

// rate is how many of the plan's sandbox minutes a minute on a machine
// uses: Depot counts them at 2 CPUs.
func rate(name string) float64 {
	if m, ok := parseMachine(name); ok {
		return float64(m.CPUs) / 2
	}
	return 1
}

// Count implements provider.Reader.
func (s *Service) Count(c provider.Counting) provider.Count { return Count(c) }

// Count is what the organisation of a pool has used now. All its pools share
// the minutes of its plan, and Depot counts them together: the newest
// reading of any of them holds, and the runners of each count on top since
// its own.
func Count(c provider.Counting) provider.Count {
	n := provider.Count{Minutes: float64(c.Seconds()) / 60, IncludedMin: about.Plan(c.Pool.Plan).IncludedMin}
	if !c.Read() {
		return n
	}
	u := c.Pool.Usage
	unread := since(c)
	for _, p := range c.Pools {
		if p.ID == c.Pool.ID || p.Kind != c.Pool.Kind || p.ConnectionID != c.Pool.ConnectionID {
			continue
		}
		other := c.Of(p)
		if other.Read() && p.Usage.At > u.At {
			u = p.Usage
		}
		unread += since(other)
	}
	n.Included = u.IncludedUsedMin + unread
	if n.IncludedMin > 0 {
		n.Priced, n.USD = true, max(n.Included-float64(n.IncludedMin), 0)*minuteUSD
		n.Billed = n.USD
	}
	return n
}

// since is how many minutes of the plan the runners of a pool used since
// its latest reading: those that ended, at the larger of the pool's
// machines, and those that run, at their own. Without a reading, only the
// latter are known to be new.
func since(c provider.Counting) float64 {
	used := 0.0
	if c.Read() {
		used = float64(c.EndedUnread()) / 60 * max(rate(c.Pool.Standard), rate(c.Pool.Large))
	}
	c.Running(func(r model.Runner, sec int64) { used += float64(sec) / 60 * rate(c.Pool.Machine(r.Size)) })
	return used
}
