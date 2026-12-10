// Package provider is the contract between CI-Plane and the places that run
// runners for it: GitHub-hosted machines, CircleCI, Depot, and whatever
// comes next. A provider is one package that describes itself (About) and
// implements Provider; it is added to the Registry in cmd/ci-plane. The
// engine, the HTTP API and the interface work from the description alone
// and know no provider by name.
//
// docs/providers.md says how to add one.
package provider

import (
	"context"
	"net/http"
	"time"

	"github.com/saschazesiger/CI-Plane/internal/model"
)

// Provider runs the runners of pools. What it can do beyond that, it says
// by implementing Connector, Preparer, Reader, Validator or Webhook.
type Provider interface {
	Hosts
	// About describes the kinds of pools the provider runs; most have one.
	About() []About
	// Check says what keeps a pool from working.
	Check(ctx context.Context, p model.Pool) Check
}

// Connector is a provider that is used with an API token of the person
// (About.Connection is set).
type Connector interface {
	// Connect checks a token and returns whose it is: ExternalID, Name and
	// Scopes. A FieldError of FieldToken says what is wrong with it.
	Connect(ctx context.Context, token string) (model.Connection, error)
}

// Preparer is a provider that sets something up for a pool before it is
// saved: a project, for example. It is called when the pool is new, when
// it changes where its runners start, and with a new token. It returns the
// pool with all of its Config: the fields it keeps, and what it learned.
// Errors of a field are FieldErrors.
// It must be safe to repeat: the pool may not be saved after all.
type Preparer interface {
	Prepare(ctx context.Context, p model.Pool, token string) (model.Pool, error)
}

// Reader is a provider that counts the usage of its pools itself. CI-Plane
// reads it every few minutes; the budget of a pool can rest on it.
type Reader interface {
	// Usage reads the usage of a month (UTC). ErrNotCounted: there is
	// nothing to read for this pool. Any other error says what to do.
	Usage(ctx context.Context, p model.Pool, year int, month time.Month) (model.PoolUsage, error)
	// Count is what a pool has used now: the latest reading, and what came
	// since. It only calculates.
	Count(c Counting) Count
}

// Validator is a provider with rules for its pools that their description
// does not say. others are all other pools. It returns an error for each
// wrong field, by its JSON name.
type Validator interface {
	Validate(p model.Pool, others []model.Pool) map[string]string
}

// Webhook is a provider whose machines ask CI-Plane for their runner, at
// Path on the Cloudflare tunnel. It is reachable from the internet and
// checks itself who asks.
type Webhook interface {
	http.Handler
	Path() string // below /webhook/
}

// Check is what keeps a pool from working.
type Check struct {
	Problems []string `json:"problems"` // one sentence each; none if it is ready
	// AddURL is a page that adds what is missing, if there is one.
	AddURL string `json:"addUrl,omitempty"`
}

// FieldError is an error that belongs to one field of the form of a pool,
// by its JSON name.
type FieldError struct {
	Field   string
	Message string
}

func (e FieldError) Error() string { return e.Message }

// FieldToken is the field with the token of a connection. ConfigField names
// a field of the provider's own (About.Fields).
const FieldToken = "connectionToken"

// FieldEnterprise is the key of the field with the enterprise on GitHub that
// keeps the budgets of the pool's organisation.
const FieldEnterprise = "enterprise"

// ConfigField is the JSON name of a field of the provider's own.
func ConfigField(key string) string { return "config." + key }

// About describes a kind of pool: what the person chooses, and how CI-Plane
// speaks about it. It is all the interface knows of a provider.
type About struct {
	Kind  string `json:"kind"`  // stored with the pool; never changes
	Label string `json:"label"` // in the list of providers
	Name  string `json:"name"`  // the suggested name of a pool
	Icon  string `json:"icon"`
	// Summary says in one sentence whose minutes a pool uses; Hint what
	// the person has to know beyond it, if anything.
	Summary string `json:"summary"`
	Hint    string `json:"hint"`
	Docs    string `json:"docs"` // where the machines are listed
	// Retired kinds stay editable but are not offered for new pools.
	Retired bool `json:"retired"`

	// Connection describes the API token the provider is used with; nil if
	// it needs none.
	Connection *ConnectionForm `json:"connection"`
	// Repo: the runners start from a private repository on GitHub, through
	// the app of an account for runners. RepoOr is the key of a field that
	// may stand in for it, for what the person set up by hand.
	Repo   bool   `json:"repo"`
	RepoOr string `json:"-"`
	// Tunnel: the machines ask CI-Plane for their runner, so they need the
	// Cloudflare tunnel.
	Tunnel  bool        `json:"tunnel"`
	Machine MachineForm `json:"machine"`
	// Plans of the provider the person chooses from; nil if it has none or
	// CI-Plane reads the plan itself. New pools get the first.
	Plans  []Plan  `json:"plans"`
	Fields []Field `json:"fields"`
	// Budgets are the budgets a pool can have. New pools get the first one
	// that fits their plan.
	Budgets []Budget `json:"budgets"`
	// Usage explains the numbers CI-Plane shows for the month.
	Usage string `json:"usage"`
	// File is what a repository needs for the pool.
	File *File `json:"file"`
	// BillingToken: the billing of a personal account on GitHub, and that
	// of the enterprise named in FieldEnterprise, is read with a token of
	// the person.
	BillingToken bool `json:"billingToken"`

	// RunLimitMin is how long the provider lets a runner live, in minutes,
	// unless the plan says it.
	RunLimitMin int `json:"runLimitMin"`
	// Counter is who counts the usage: "Depot". RunNoun is what runs one
	// runner: "sandbox on Depot".
	Counter string `json:"counter"`
	RunNoun string `json:"runNoun"`
	// Where says where a pool starts its runners, short: a repository, a
	// project. Nil: Counter. Look says where the person sees what happened
	// to them, as a sentence; nil: nothing to look at.
	Where func(model.Pool) string `json:"-"`
	Look  func(model.Pool) string `json:"-"`
}

// ConnectionForm describes the API token of a provider.
type ConnectionForm struct {
	Label       string `json:"label"`       // what it is: "Organisation on Depot"
	TokenLabel  string `json:"tokenLabel"`  // "API token of Depot"
	Hint        string `json:"hint"`        // how to create one, in words
	URL         string `json:"url"`         // where to create one
	Placeholder string `json:"placeholder"` // how one begins
}

// MachineForm describes the machines of a provider.
type MachineForm struct {
	Label    string `json:"label"`    // "Sandbox size"
	Hint     string `json:"hint"`     // how they are written
	Standard string `json:"standard"` // for a new pool
	Large    string `json:"large"`    // for a new pool; empty: none
	// Valid says whether a machine is written right; nil: any label is.
	// Wrong is what to say if it is not.
	Valid func(string) bool `json:"-"`
	Wrong string            `json:"-"`
	// RunsOn: they are runs-on labels of GitHub Actions. One CI-Plane
	// itself answers to would send the run back to CI-Plane.
	RunsOn bool `json:"-"`
}

// Plan is a plan of a provider.
type Plan struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	// IncludedMin is how many minutes a month come with it; 0: not known.
	IncludedMin int `json:"includedMin"`
	// Contract: its minutes and prices are the person's own, so no budget
	// can rest on them.
	Contract    bool `json:"contract"`
	RunLimitMin int  `json:"runLimitMin"` // the longest job; 0: About's
}

// Field is a setting of the provider's own, kept in model.Pool.Config.
type Field struct {
	Key         string `json:"key"`
	Label       string `json:"label"`
	Hint        string `json:"hint"`
	Placeholder string `json:"placeholder"`
	Prefix      string `json:"prefix"` // shown before the input
	// Pattern the value must match if it is not empty, and what to say if
	// it does not.
	Pattern string `json:"-"`
	Wrong   string `json:"-"`
	// Where: it decides where the runners start, so it cannot change while
	// some run.
	Where bool `json:"-"`
	// Budget: it only belongs to the budget of that kind.
	Budget string `json:"budget"`
}

// Budget is a budget a pool can have.
type Budget struct {
	Kind  string `json:"kind"` // model.BudgetNone and so on
	Label string `json:"label"`
	Hint  string `json:"hint"`
	// AmountHint explains the amount of a kind that has one; Amount is the
	// one a new pool gets.
	AmountHint string `json:"amountHint"`
	Amount     int    `json:"amount"`
	// Plan: it rests on the minutes or the price of the plan, so it does
	// not go with a plan by contract.
	Plan bool `json:"plan"`
	// Org: only for repositories of an organisation.
	Org bool `json:"org"`
}

// File is a file of CI-Plane's in the repository of a pool.
type File struct {
	Path    string `json:"path"`
	Content string `json:"content"`
	Hint    string `json:"hint"`
}

// Plan returns the plan of a pool, the zero one if it has none.
func (a About) Plan(id string) Plan {
	for _, p := range a.Plans {
		if p.ID == id {
			return p
		}
	}
	return Plan{}
}

// Budget returns the description of a budget, false if pools of this kind
// cannot have it.
func (a About) Budget(kind string) (Budget, bool) {
	for _, b := range a.Budgets {
		if b.Kind == kind {
			return b, true
		}
	}
	return Budget{}, false
}

// defaultRunLimitMin is how long a run may take where neither the provider
// nor the plan says it: six hours, as on GitHub.
const defaultRunLimitMin = 360

// RunLimit is how many minutes a runner may live on a pool before the
// provider ends it.
func (a About) RunLimit(p model.Pool) int {
	if m := a.Plan(p.Plan).RunLimitMin; m > 0 {
		return m
	}
	if a.RunLimitMin > 0 {
		return a.RunLimitMin
	}
	return defaultRunLimitMin
}

// Through says where a pool starts its runners.
func (a About) Through(p model.Pool) string {
	if a.Where != nil {
		if s := a.Where(p); s != "" {
			return s
		}
	}
	if a.Counter != "" {
		return a.Counter
	}
	return "another provider"
}

// LookAt says where the person sees what happened to the runners of a pool;
// "" if there is nothing to look at.
func (a About) LookAt(p model.Pool) string {
	if a.Look == nil {
		return ""
	}
	return a.Look(p)
}
