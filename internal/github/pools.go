package github

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/saschazesiger/CI-Plane/internal/model"
	"github.com/saschazesiger/CI-Plane/internal/provider"
	"github.com/saschazesiger/CI-Plane/internal/store"
)

// The relay workflow runs the runners of these kinds of pools: GitHub runs
// it on any machine that has a runs-on label, its own ones and those of
// providers that plug into GitHub Actions.
const (
	KindGitHub     = "github"
	KindBlacksmith = "blacksmith"
	KindCustom     = "custom"
)

// WorkflowFile is the file name of the relay workflow, in .github/workflows
// of the repository of a pool.
const WorkflowFile = "ci-plane-relay.yml"

var (
	_ provider.Provider  = (*Relay)(nil)
	_ provider.Reader    = (*Relay)(nil)
	_ provider.Validator = (*Relay)(nil)
	_ provider.Webhook   = (*Relay)(nil)
)

// PoolKinds describes the pools of the relay workflow.
func PoolKinds() []provider.About {
	const machines = "The runs-on label of the machine, as the provider names it."
	minutes := provider.Budget{Kind: model.BudgetMinutes, Label: "Runner minutes", Hint: "CI-Plane counts the minutes of the runners it starts.", AmountHint: "Per calendar month (UTC).", Amount: 2000}
	about := provider.About{
		Repo: true, Tunnel: true,
		RunLimitMin: 360, // timeout-minutes of the workflow: GitHub's own limit
		Counter:     "GitHub", RunNoun: "run of the relay workflow",
		Machine: provider.MachineForm{Label: "Machine", Hint: machines, RunsOn: true,
			Wrong: "Enter the runs-on label of the machine, like ubuntu-latest."},
		Budgets: []provider.Budget{minutes,
			{Kind: model.BudgetNone, Label: "No limit", Hint: "The pool never stops because of its usage."}},
		Usage: "CI-Plane counts the minutes its runners ran this month. What they cost, only the provider knows.",
		File: &provider.File{Path: ".github/workflows/" + WorkflowFile, Content: RelayWorkflowYAML,
			Hint: "CI-Plane adds this relay workflow to the repository of a pool by itself if the app of its account may. Otherwise add it on the default branch."},
		Where: func(p model.Pool) string { return p.Repo },
		Look: func(p model.Pool) string {
			return "The latest runs of " + WorkflowFile + " in " + p.Repo + " show what happened there"
		},
	}

	hosted := about
	hosted.Kind, hosted.Label, hosted.Name, hosted.Icon = KindGitHub, "GitHub-hosted runners", "GitHub", "cloud"
	hosted.Summary = "Machines of GitHub. Uses the Actions minutes of the repository's owner."
	hosted.Hint = "For large jobs, enter the name of a larger runner of your organisation, or leave the field empty so that they go elsewhere. ubuntu-latest has 2 CPUs in a private repository."
	hosted.Docs = "https://docs.github.com/en/actions/reference/runners/github-hosted-runners"
	hosted.Machine.Standard = "ubuntu-latest"
	hosted.BillingToken = true
	minutes.Hint = "CI-Plane counts them, and takes GitHub's count where it is higher."
	hosted.Budgets = []provider.Budget{
		{Kind: model.BudgetFree, Label: "Only the included minutes", Hint: "Stops once the minutes of the plan are used up, or GitHub bills anything for the Actions minutes of the account this month."},
		{Kind: model.BudgetDollars, Label: "US dollars", Hint: "What GitHub bills for the minutes of the repository, priced per machine.", AmountHint: "What GitHub bills after the included minutes.", Amount: 10},
		{Kind: model.BudgetGitHub, Label: "The budgets set on GitHub", Hint: "Stops when a budget on GitHub that stops usage is used up. Organisations only.", Org: true},
		minutes,
		{Kind: model.BudgetNone, Label: "No limit", Hint: "The pool never stops because of its usage: GitHub bills what the plan does not include."},
	}
	hosted.Fields = []provider.Field{{
		Key: provider.FieldEnterprise, Label: "Enterprise (optional)", Prefix: "github.com/enterprises/", Budget: model.BudgetGitHub,
		Hint:    "Only if the organisation belongs to an enterprise: the enterprise keeps the budgets then, and GitHub shows them to a person, not to the app. Empty: the budgets of the organisation itself.",
		Pattern: `^[A-Za-z0-9][A-Za-z0-9-]{0,99}$`,
		Wrong:   "Enter the short name of the enterprise as in its address on GitHub, github.com/enterprises/NAME, or leave it empty.",
	}}
	hosted.Usage = "GitHub counts the minutes of the repository and prices them per machine; its numbers are up to a few hours old. CI-Plane adds the minutes of its runners that GitHub does not show yet."

	blacksmith := about
	blacksmith.Kind, blacksmith.Label, blacksmith.Name, blacksmith.Icon = KindBlacksmith, "Blacksmith", "Blacksmith", "wrench"
	blacksmith.Summary = "Machines of Blacksmith, through the relay workflow."
	blacksmith.Hint = "Blacksmith works in organisations only: its GitHub App must be installed on the organisation of the repository."
	blacksmith.Docs = "https://docs.blacksmith.sh/blacksmith-runners/overview"
	blacksmith.Machine.Standard, blacksmith.Machine.Large = "blacksmith-4vcpu-ubuntu-2404", "blacksmith-8vcpu-ubuntu-2404"
	blacksmith.Retired = true

	custom := about
	custom.Kind, custom.Label, custom.Icon = KindCustom, "Another provider", "plug"
	custom.Summary = "Any machines that run GitHub Actions jobs by a runs-on label."
	custom.Hint = "Any provider whose machines run GitHub Actions jobs by a runs-on label, set up for the repository."
	custom.Retired = true

	return []provider.About{hosted, blacksmith, custom}
}

// About implements provider.Provider.
func (r *Relay) About() []provider.About { return PoolKinds() }

// Path implements provider.Webhook.
func (r *Relay) Path() string { return "relay" }

// Validate implements provider.Validator.
func (r *Relay) Validate(p model.Pool, others []model.Pool) map[string]string {
	return ValidatePool(p, others)
}

// ValidatePool keeps the pools apart that GitHub counts together: it bills
// by repository, so a pool whose budget rests on the billing needs a
// repository of its own, or it would count another pool's minutes.
func ValidatePool(p model.Pool, others []model.Pool) map[string]string {
	for _, o := range sharing(p, others) {
		switch {
		case p.UsesBilling():
			return map[string]string{"budgetKind": fmt.Sprintf("The pool %s uses this repository too, and GitHub bills by repository. Give this pool a repository of its own, or limit it by minutes.", o.Name)}
		case o.UsesBilling():
			return map[string]string{"repo": fmt.Sprintf("The budget of the pool %s rests on GitHub's billing of this repository. Choose another repository for this pool.", o.Name)}
		}
	}
	return nil
}

// sharing are the other pools whose relay workflow runs in the repository
// of p.
func sharing(p model.Pool, pools []model.Pool) []model.Pool {
	var out []model.Pool
	for _, o := range pools {
		if o.ID != p.ID && p.Repo != "" && strings.EqualFold(o.Repo, p.Repo) && relayed(o) {
			out = append(out, o)
		}
	}
	return out
}

// relayed reports whether the relay workflow runs the runners of a pool.
func relayed(p model.Pool) bool {
	return p.Kind == KindGitHub || p.Kind == KindBlacksmith || p.Kind == KindCustom
}

// Usage implements provider.Reader: what GitHub bills for the Actions
// minutes of the pool's repository.
func (r *Relay) Usage(ctx context.Context, p model.Pool, year int, month time.Month) (model.PoolUsage, error) {
	if p.Kind != KindGitHub || p.AccountID == 0 && !p.UsesBilling() {
		return model.PoolUsage{}, provider.ErrNotCounted
	}
	if !p.UsesBilling() {
		// With two pools in a repository, each would count the other's
		// minutes too.
		var pools []model.Pool
		if err := r.s.st.View(func(tx *store.Tx) error {
			var err error
			pools, err = tx.Pools()
			return err
		}); err != nil {
			return model.PoolUsage{}, err
		}
		if len(sharing(p, pools)) > 0 {
			return model.PoolUsage{}, provider.ErrNotCounted
		}
	}
	return r.s.PoolUsage(ctx, p, year, month)
}

// Count implements provider.Reader.
func (r *Relay) Count(c provider.Counting) provider.Count { return CountPool(c) }

// CountPool is what a pool has used this month: GitHub's numbers, and, for
// the minutes CI-Plane counted that GitHub does not show yet, their price
// as GitHub listed it last (before included minutes: better a little early
// than a little late). GitHub's count lags by up to a few hours, but also
// has what CI-Plane does not see, like the time a machine takes to start.
func CountPool(c provider.Counting) provider.Count {
	n := provider.Count{Minutes: float64(c.Seconds()) / 60}
	if !c.Read() {
		return n
	}
	u := c.Pool.Usage
	late := max(n.Minutes-u.Minutes, 0)
	return provider.Count{
		Minutes: u.Minutes + late,
		Priced:  true, USD: u.NetUSD + late*u.RateUSD,
		Included: u.IncludedUsedMin + late, IncludedMin: u.IncludedMin,
		Billed: u.AccountNetUSD,
	}
}

// includedMinutes is how many Actions minutes a month come with a plan of
// GitHub, by its name in the API; 0 for a plan CI-Plane does not know.
// GitHub publishes them, but not through its API.
func includedMinutes(plan string) int {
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
