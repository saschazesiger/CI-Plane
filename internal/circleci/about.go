package circleci

import (
	"github.com/saschazesiger/CI-Plane/internal/model"
	"github.com/saschazesiger/CI-Plane/internal/provider"
)

// Kind is the kind of the pools on CircleCI.
const Kind = "circleci"

// What a pool keeps in its config: what the person may enter, and the ids
// CI-Plane noted (Prepare).
const (
	fieldProject    = "project"
	fieldDefinition = "definitionId"
	fieldBranch     = "branch"
	noteOrg         = "orgId"
	noteProject     = "projectId"
)

// configPath is where CircleCI looks for the config of a project.
const configPath = ".circleci/config.yml"

var (
	_ provider.Provider  = (*Service)(nil)
	_ provider.Connector = (*Service)(nil)
	_ provider.Preparer  = (*Service)(nil)
	_ provider.Reader    = (*Service)(nil)
	_ provider.Webhook   = (*Service)(nil)
)

// about describes the pools on CircleCI.
var about = provider.About{
	Kind: Kind, Label: "CircleCI", Name: "CircleCI", Icon: "circleDot",
	Summary: "Machines of CircleCI, through a repository of yours. Uses the credits of its organisation there.",
	Docs:    "https://circleci.com/docs/reference/configuration-reference/#machine-executor-linux",
	Connection: &provider.ConnectionForm{
		Label: "CircleCI account", TokenLabel: "API token of CircleCI",
		Hint: "A personal API token from User Settings, Personal API Tokens on CircleCI, of somebody who sees the organisation of the repository.",
		URL:  "https://app.circleci.com/settings/user/tokens", Placeholder: "CCIPAT_...",
	},
	Repo: true, RepoOr: fieldProject, Tunnel: true,
	Machine: provider.MachineForm{
		Label: "Resource class", Standard: "medium", Large: "large",
		Hint:  "A resource class of CircleCI's machine executor, like large.",
		Wrong: "Enter a resource class of CircleCI's machine executor, like large.",
	},
	Plans: []provider.Plan{
		{ID: "free", Label: "Free", RunLimitMin: 60},
		{ID: "performance", Label: "Performance", RunLimitMin: 180},
		{ID: "scale", Label: "Scale", RunLimitMin: 300},
	},
	Fields: []provider.Field{
		{Key: fieldProject, Label: "Project (optional)", Placeholder: "gh/acme/ci-plane-relay", Where: true,
			Hint:    "CI-Plane fills this in. Only a project connected through CircleCI's GitHub App needs its slug here, circleci/..., from Project Settings, Overview.",
			Pattern: `^(gh|github|bb|bitbucket|gl|gitlab|circleci)/[A-Za-z0-9._-]{1,100}/[A-Za-z0-9._-]{1,100}$`,
			Wrong:   "Enter the project's slug as CircleCI shows it under Project Settings, Overview, like gh/acme/ci-plane-relay."},
		{Key: fieldDefinition, Label: "Pipeline definition (optional)", Where: true,
			Hint:    "Only for a project connected through CircleCI's GitHub App: the id from Project Settings, Pipelines.",
			Pattern: `^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`,
			Wrong:   "Enter the id of the pipeline definition from Project Settings, Pipelines on CircleCI, like 0e4b5b9a-1f0c-4a8d-9c1e-2b7a6d3f5e10."},
		{Key: fieldBranch, Label: "Branch (optional)", Where: true,
			Hint:    "The branch with .circleci/config.yml; empty: the default branch.",
			Pattern: `^[A-Za-z0-9_-]([A-Za-z0-9_/-]|\.[A-Za-z0-9_/-]){0,199}$`,
			Wrong:   "Enter the name of the branch with .circleci/config.yml, or leave it empty for the default branch."},
	},
	Budgets: []provider.Budget{
		{Kind: model.BudgetCredits, Label: "CircleCI credits", Amount: 30000,
			Hint: "What CircleCI counts for the pipelines of the project, as it bills them.",
			AmountHint: "Per calendar month (UTC). CircleCI's Free plan has 30,000 credits a month. " +
				"Other projects of the organisation use the same credits without CI-Plane seeing them."},
		{Kind: model.BudgetMinutes, Label: "Runner minutes", Amount: 2000,
			Hint: "CI-Plane counts the minutes of the runners it starts.", AmountHint: "Per calendar month (UTC)."},
		{Kind: model.BudgetNone, Label: "No limit",
			Hint: "The pool never stops because of its usage: CircleCI uses up the credits, or bills them."},
	},
	Usage: "CircleCI counts the credits of the pipelines of the pool's project, once they have ended. CI-Plane adds its runners since, at what a minute cost last.",
	File: &provider.File{Path: configPath, Content: ConfigYAML,
		Hint: "CI-Plane adds this config to the repository of a pool by itself if the app of its account may. Runners go only to pipelines that ran it unchanged."},
	Counter: "CircleCI", RunNoun: "pipeline on CircleCI",
	Where: func(p model.Pool) string {
		if project := targetOf(p).Project; project != "" {
			return project
		}
		return ""
	},
	Look: func(p model.Pool) string {
		return "The latest pipelines of the CircleCI project " + targetOf(p).Project + " show what happened there"
	},
}

// Describe returns the description of the pools on CircleCI.
func Describe() provider.About { return about }

// About implements provider.Provider.
func (s *Service) About() []provider.About { return []provider.About{about} }

// Path implements provider.Webhook.
func (s *Service) Path() string { return "circleci" }

// defaultCreditRate is what a minute costs before CircleCI has counted any:
// that of the resource class large, more than medium.
const defaultCreditRate = 20

// Count implements provider.Reader.
func (s *Service) Count(c provider.Counting) provider.Count { return Count(c) }

// Count is what a pool has used now: the credits CircleCI counts for the
// pipelines of its project, and, for the runner time since that reading,
// its credits at the rate of the latest reading.
func Count(c provider.Counting) provider.Count {
	rate := c.Pool.Usage.CreditRate
	if rate <= 0 {
		rate = defaultCreditRate
	}
	n := provider.Count{Minutes: float64(c.Seconds()) / 60, Credits: float64(c.Unread()) / 60 * rate}
	if c.Read() {
		n.Credits += c.Pool.Usage.Credits
		n.Minutes = max(n.Minutes, c.Pool.Usage.Minutes)
	}
	return n
}
