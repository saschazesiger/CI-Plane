package api

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/saschazesiger/CI-Plane/internal/engine"
	"github.com/saschazesiger/CI-Plane/internal/model"
	"github.com/saschazesiger/CI-Plane/internal/store"
)

// machineRe is a runs-on label as providers name their machines.
var machineRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)

// poolPreset is what a new pool of a kind starts with.
type poolPreset struct {
	Kind     string `json:"kind"`
	Label    string `json:"label"`
	Name     string `json:"name"`     // suggested name of the pool
	Standard string `json:"standard"` // machine for standard jobs
	Large    string `json:"large"`    // machine for large jobs; empty = none
	Hint     string `json:"hint"`     // what the person has to know
	Docs     string `json:"docs"`     // where the machines are listed
}

var poolPresets = []poolPreset{
	{Kind: model.PoolGitHub, Label: "GitHub-hosted runners", Name: "GitHub", Standard: "ubuntu-latest",
		Hint: "Uses the GitHub Actions minutes of the repository's owner. For large jobs, enter the label of a larger runner of your plan, if you have one.",
		Docs: "https://docs.github.com/en/actions/reference/runners/github-hosted-runners"},
	{Kind: model.PoolBlacksmith, Label: "Blacksmith", Name: "Blacksmith", Standard: "blacksmith-4vcpu-ubuntu-2404", Large: "blacksmith-8vcpu-ubuntu-2404",
		Hint: "Blacksmith works in organisations only: its GitHub App must be installed on the organisation of the repository.",
		Docs: "https://docs.blacksmith.sh/blacksmith-runners/overview"},
	{Kind: model.PoolCustom, Label: "Another provider", Name: "",
		Hint: "Any provider whose machines run GitHub Actions jobs by a runs-on label, set up for the repository."},
	{Kind: model.PoolCircleCI, Label: "CircleCI", Name: "CircleCI", Standard: "medium", Large: "large",
		Hint: "Runs the runners on machines of CircleCI's machine executor, by resource class, through a pipeline of a CircleCI project. Uses the credits of the project's organisation.",
		Docs: "https://circleci.com/docs/reference/configuration-reference/#machine-executor-linux"},
	{Kind: model.PoolDepot, Label: "Depot", Name: "Depot", Standard: "2x8", Large: "4x16",
		Hint: "Runs the runners in sandboxes of Depot, machines of their own that start within seconds. Needs an API token of an organisation on Depot and no repository. Uses the sandbox minutes of its plan.",
		Docs: "https://depot.dev/docs/ci/overview#depot-ci-sandboxes"},
}

// circleRunLimits are the longest jobs of CircleCI's plans, in minutes.
var circleRunLimits = []int{60, 180, 300}

// poolView is a pool with what the interface shows next to it.
type poolView struct {
	model.Pool
	Active   int     `json:"active"`   // runners on it right now
	UsedMin  int64   `json:"usedMin"`  // runner minutes used this month: CI-Plane's count or GitHub's, whichever is higher
	OwnMin   int64   `json:"ownMin"`   // CI-Plane's own count, running runners included
	SpentUSD float64 `json:"spentUsd"` // what it cost this month as far as known; 0 without GitHub's billing
	// Credits is what a pool on CircleCI used this month in credits:
	// CircleCI's count, and CI-Plane's estimate of what it does not count
	// yet.
	Credits int64 `json:"credits"`
	// LimitMin is the number of minutes the owner's plan includes, when
	// that is the pool's limit (engine.IncludedLimit), and IncludedUsed how
	// many of them are used, by all private repositories; 0 = no such limit.
	LimitMin     int   `json:"limitMin"`
	IncludedUsed int64 `json:"includedUsedMin"`
	// BudgetStop says why its budget lets it take no jobs now; "" if it does.
	// BudgetWaits: because GitHub's billing, on which it rests, has not
	// been read for a while.
	BudgetStop  string `json:"budgetStop"`
	BudgetWaits bool   `json:"budgetWaits"`
	Paused      bool   `json:"paused"` // pausing after failed starts
	Next        int    `json:"nextPauseSec"`
	// OwnerType is that of the account that starts its runs: "User" or
	// "Organization"; "" if unknown. HasUsageToken says whether a token
	// that reads the billing of a personal account is stored for it.
	OwnerType     string `json:"ownerType"`
	HasUsageToken bool   `json:"hasUsageToken"`
	// HasCircleToken says whether an API token of CircleCI is stored for a
	// pool on CircleCI.
	HasCircleToken bool `json:"hasCircleToken"`
	// CircleAccount is the login of the account of CircleCI a pool on
	// CircleCI uses.
	CircleAccount string `json:"circleAccount"`
	// DepotAccount is the name of the organisation on Depot a pool on Depot
	// uses; "" if it is not connected.
	DepotAccount string `json:"depotAccount"`
}

func poolName(tx *store.Tx, workerID int64) string {
	if p, err := tx.Pool(-workerID); err == nil {
		return p.Name
	}
	return "a pool that was removed"
}

func (s *Server) poolViews(tx *store.Tx, now int64) ([]poolView, error) {
	pools, err := tx.Pools()
	if err != nil {
		return nil, err
	}
	runners, err := tx.ActiveRunners()
	if err != nil {
		return nil, err
	}
	month := time.UnixMilli(now).UTC().Format("2006-01")
	out := make([]poolView, 0, len(pools))
	for _, p := range pools {
		v := poolView{Pool: p, Paused: p.PausedUntil > now, Next: model.PoolPauseSec(p.Fails + 1)}
		used := int64(0)
		if p.Month == month {
			used = p.UsedSec
		}
		for _, x := range runners {
			if x.WorkerID != p.WorkerID() {
				continue
			}
			v.Active++
			if x.OnlineAt > 0 && now > x.OnlineAt {
				used += (now - x.OnlineAt) / 1000
			}
		}
		v.OwnMin = (used + 59) / 60
		v.UsedMin = int64(math.Ceil(engine.PoolMinutes(p, runners, now) - 1e-9))
		v.SpentUSD = math.Round(engine.PoolSpent(p, pools, runners, now)*100) / 100
		if p.IsCircleCI() {
			v.Credits = int64(math.Ceil(engine.PoolCredits(p, runners, now) - 1e-9))
		}
		v.LimitMin = engine.IncludedLimit(p, now)
		v.IncludedUsed = int64(math.Ceil(engine.PoolIncluded(p, pools, runners, now) - 1e-9))
		v.BudgetStop = engine.PoolBudget(p, pools, runners, now)
		v.BudgetWaits = engine.UsageMissing(p, now)
		if a, ok := poolAccount(tx, p.AccountID); ok {
			v.OwnerType = a.OwnerType
		}
		v.HasUsageToken = s.hasUsageToken(tx, p.AccountID)
		if p.IsCircleCI() {
			list, err := s.circleAccounts(tx)
			if err != nil {
				return nil, err
			}
			a, ok := CircleAccountFor(list, p.CircleCI.AccountID, circleProject(p))
			v.HasCircleToken = s.hasCircleToken(tx, p.ID) || ok
			v.CircleAccount = a.Login
		}
		if p.IsDepot() {
			list, err := s.depotAccounts(tx)
			if err != nil {
				return nil, err
			}
			if a, ok := depotAccountByID(list, p.Depot.AccountID); ok {
				if v.DepotAccount = a.Name; a.Name == "" {
					v.DepotAccount = a.OrgID
				}
			}
		}
		if v.Usage.Machines == nil {
			v.Usage.Machines = []model.MachineUsage{}
		}
		if v.Usage.Budgets == nil {
			v.Usage.Budgets = []model.GitHubBudget{}
		}
		out = append(out, v)
	}
	return out, nil
}

// poolAccount is the account whose app starts the runs of a pool: a runner
// account or one of the repository integration.
func poolAccount(tx *store.Tx, id int64) (model.Account, bool) {
	if id == 0 {
		return model.Account{}, false
	}
	// Pools use accounts for runners only; those of the repository
	// integration are for the jobs CI-Plane runs.
	a, err := tx.RunnerAccount(id)
	if err != nil {
		return model.Account{}, false
	}
	return a, true
}

func (s *Server) hasUsageToken(tx *store.Tx, accountID int64) bool {
	if s.d.Box == nil || accountID == 0 {
		return false
	}
	b, err := s.d.Box.Get(tx, UsageTokenName(accountID))
	return err == nil && len(b) > 0
}

func (s *Server) hasCircleToken(tx *store.Tx, poolID int64) bool {
	if s.d.Box == nil || poolID == 0 {
		return false
	}
	b, err := s.d.Box.Get(tx, CircleCITokenName(poolID))
	return err == nil && len(b) > 0
}

// relayRepoView is a repository a pool can use, with the app that would
// start the runs in it.
type relayRepoView struct {
	AccountID int64  `json:"accountId"`
	Owner     string `json:"owner"`   // of the app
	Runners   bool   `json:"runners"` // the app is a runner account
	FullName  string `json:"fullName"`
	Private   bool   `json:"private"`
	// OwnerType of the app's account, "User" or "Organization", and whether
	// a token that reads the billing of the personal account is stored.
	OwnerType     string `json:"ownerType"`
	HasUsageToken bool   `json:"hasUsageToken"`
}

// relayRepos are the repositories pools can use: those of the accounts for
// runners, never those of the repository integration.
func relayRepos(tx *store.Tx) ([]relayRepoView, error) {
	out := []relayRepoView{}
	runnerAccs, err := tx.RunnerAccounts()
	if err != nil {
		return nil, err
	}
	for _, a := range runnerAccs {
		repos, err := tx.RunnerRepos(a.ID)
		if err != nil {
			return nil, err
		}
		for _, p := range repos {
			out = append(out, relayRepoView{AccountID: a.ID, Owner: a.Owner, Runners: true, FullName: p.FullName, Private: p.Private})
		}
	}
	return out, nil
}

func (s *Server) listPools(w http.ResponseWriter, r *http.Request) {
	var resp struct {
		Available bool   `json:"available"`
		Workflow  string `json:"workflow"` // the file to add to the repository of a pool
		// CircleCI says whether pools on CircleCI can run here, and
		// CircleCIConfig is the file to add to the project of one.
		CircleCI       bool            `json:"circleci"`
		CircleCIConfig string          `json:"circleciConfig"`
		CircleAccounts []CircleAccount `json:"circleciAccounts"`
		RunLimits      []int           `json:"circleciRunLimits"`
		// Depot says whether pools on Depot can run here.
		Depot         bool            `json:"depot"`
		DepotAccounts []DepotAccount  `json:"depotAccounts"`
		PublicURL     string          `json:"publicUrl"` // empty: runs could not reach CI-Plane
		Presets       []poolPreset    `json:"presets"`
		Repos         []relayRepoView `json:"repos"` // repositories pools can use
		Pools         []poolView      `json:"pools"`
	}
	resp.Available = s.d.Relay != nil
	if s.d.Relay != nil {
		resp.Workflow = s.d.Relay.Workflow()
	}
	resp.CircleCI, resp.RunLimits = s.d.CircleCI != nil, circleRunLimits
	resp.Depot = s.d.Depot != nil
	if s.d.CircleCI != nil {
		resp.CircleCIConfig = s.d.CircleCI.Config()
	}
	resp.PublicURL, resp.Presets, resp.Repos = s.publicURL(), poolPresets, []relayRepoView{}
	err := s.d.Store.View(func(tx *store.Tx) error {
		var err error
		if resp.Pools, err = s.poolViews(tx, time.Now().UnixMilli()); err != nil {
			return err
		}
		if resp.Repos, err = relayRepos(tx); err != nil {
			return err
		}
		if resp.CircleAccounts, err = s.circleAccounts(tx); err != nil {
			return err
		}
		if resp.DepotAccounts, err = s.depotAccounts(tx); err != nil {
			return err
		}
		for i, o := range resp.Repos {
			if a, ok := poolAccount(tx, o.AccountID); ok {
				resp.Repos[i].OwnerType = a.OwnerType
			}
			resp.Repos[i].HasUsageToken = s.hasUsageToken(tx, o.AccountID)
		}
		return nil
	})
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// poolReq is what the interface sends to add or change a pool; a field
// that is left out stays as it is.
type poolReq struct {
	Name       *string `json:"name"`
	Kind       *string `json:"kind"`
	AccountID  *int64  `json:"accountId"`
	Repo       *string `json:"repo"`
	Tier       *int    `json:"tier"`
	Enabled    *bool   `json:"enabled"`
	AfterSec   *int    `json:"afterSec"`
	Max        *int    `json:"max"`
	Standard   *string `json:"standard"`
	Large      *string `json:"large"`
	BudgetKind *string `json:"budgetKind"`
	BudgetMin  *int    `json:"budgetMin"`
	BudgetUSD  *int    `json:"budgetUsd"`
	// BudgetCredits is the credits of CircleCI a month, for a pool on
	// CircleCI under the budget kind credits.
	BudgetCredits *int    `json:"budgetCredits"`
	Enterprise    *string `json:"enterprise"`
	// UsageToken, if not empty, is a new token of a person that reads the
	// billing of the personal account the pool's runs are billed to, or
	// the budgets of the enterprise its organisation belongs to.
	UsageToken *string `json:"usageToken"`
	// For a pool on CircleCI: the project, the pipeline definition, the
	// branch with the config, the plan's longest job in minutes, and, if
	// not empty, a new personal API token.
	Project      *string `json:"project"`
	DefinitionID *string `json:"definitionId"`
	Branch       *string `json:"branch"`
	RunLimitMin  *int    `json:"runLimitMin"`
	CircleToken  *string `json:"circleToken"`
	// CircleAccountID is the account of CircleCI the pool uses; 0: the one
	// that sees the organisation of its project.
	CircleAccountID *int64 `json:"circleAccountId"`
	// For a pool on Depot: the organisation there, its plan, and, if not
	// empty, the API token of another organisation, or a new one of it.
	DepotAccountID *int64  `json:"depotAccountId"`
	DepotPlan      *string `json:"depotPlan"`
	DepotToken     *string `json:"depotToken"`
}

func (q poolReq) apply(p *model.Pool) {
	str := func(dst *string, src *string) {
		if src != nil {
			*dst = strings.TrimSpace(*src)
		}
	}
	num := func(dst *int, src *int) {
		if src != nil {
			*dst = *src
		}
	}
	str(&p.Name, q.Name)
	str(&p.Kind, q.Kind)
	str(&p.Repo, q.Repo)
	str(&p.Standard, q.Standard)
	str(&p.Large, q.Large)
	num(&p.Tier, q.Tier)
	num(&p.AfterSec, q.AfterSec)
	num(&p.Max, q.Max)
	str(&p.BudgetKind, q.BudgetKind)
	str(&p.Enterprise, q.Enterprise)
	num(&p.BudgetMin, q.BudgetMin)
	num(&p.BudgetUSD, q.BudgetUSD)
	num(&p.BudgetCredits, q.BudgetCredits)
	if q.Enabled != nil {
		p.Enabled = *q.Enabled
	}
	if q.AccountID != nil {
		p.AccountID = *q.AccountID
	}
	p.Repo = strings.Trim(p.Repo, "/")
	str(&p.CircleCI.Project, q.Project)
	str(&p.CircleCI.DefinitionID, q.DefinitionID)
	str(&p.CircleCI.Branch, q.Branch)
	num(&p.RunLimitMin, q.RunLimitMin)
	if q.CircleAccountID != nil {
		p.CircleCI.AccountID = *q.CircleAccountID
	}
	p.CircleCI.Project = strings.Trim(p.CircleCI.Project, "/")
	p.CircleCI.DefinitionID = strings.ToLower(p.CircleCI.DefinitionID)
	if !p.IsCircleCI() {
		p.CircleCI, p.RunLimitMin = model.CircleCIPool{}, 0
	}
	if q.DepotAccountID != nil {
		p.Depot.AccountID = *q.DepotAccountID
	}
	str(&p.Depot.Plan, q.DepotPlan)
	if p.IsDepot() {
		p.AccountID, p.Repo = 0, "" // its runners start from no repository
	} else {
		p.Depot = model.DepotPool{}
	}
}

// circleSlugRe is the slug of a project on CircleCI: gh/owner/name,
// bb/owner/name, or circleci/<organization id>/<project id>.
var circleSlugRe = regexp.MustCompile(`^(gh|github|bb|bitbucket|gl|gitlab|circleci)/[A-Za-z0-9._-]{1,100}/[A-Za-z0-9._-]{1,100}$`)

// uuidRe is an id of CircleCI.
var uuidRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// branchRe is a branch name as git allows it, roughly.
var branchRe = regexp.MustCompile(`^[A-Za-z0-9._/-]{1,200}$`)

func validRepoName(s string) bool {
	owner, name, ok := strings.Cut(s, "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") || len(s) > 140 {
		return false
	}
	for _, c := range s {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_', c == '.', c == '/':
		default:
			return false
		}
	}
	return true
}

// checkPool returns an error per field of a pool, keyed by its JSON name.
func checkPool(tx *store.Tx, p model.Pool) (map[string]string, error) {
	errs := map[string]string{}
	pools, err := tx.Pools()
	if err != nil {
		return nil, err
	}
	workers, err := tx.Workers()
	if err != nil {
		return nil, err
	}
	switch {
	case p.Name == "" || len(p.Name) > 40:
		errs["name"] = "Give the pool a name of up to 40 characters, like GitHub."
	default:
		for _, o := range pools {
			if o.ID != p.ID && strings.EqualFold(o.Name, p.Name) {
				errs["name"] = "Another pool has this name."
			}
		}
		for _, o := range workers {
			if strings.EqualFold(o.Name, p.Name) {
				errs["name"] = "A worker has this name."
			}
		}
	}
	if !model.ValidPoolKind(p.Kind) {
		errs["kind"] = "Choose who runs the machines."
	}
	switch {
	case p.IsDepot():
		if err := checkDepotPool(tx, p, errs); err != nil {
			return nil, err
		}
	case p.IsCircleCI():
		c := p.CircleCI
		if p.Repo != "" || c.Project == "" {
			// Chosen as a repository: CI-Plane sets the project up.
			if err := checkRepo(tx, p, errs); err != nil {
				return nil, err
			}
		}
		switch {
		case c.Project == "":
		case !circleSlugRe.MatchString(c.Project):
			errs["project"] = "Enter the project's slug as CircleCI shows it under Project Settings, Overview, like gh/acme/ci-plane-relay."
		}
		switch {
		case c.DefinitionID != "" && !uuidRe.MatchString(c.DefinitionID):
			errs["definitionId"] = "Enter the id of the pipeline definition from Project Settings, Pipelines on CircleCI, like 0e4b5b9a-1f0c-4a8d-9c1e-2b7a6d3f5e10."
		case c.DefinitionID == "" && strings.HasPrefix(c.Project, "circleci/"):
			errs["definitionId"] = "A project connected through CircleCI's GitHub App starts its pipelines by their definition: enter its id from Project Settings, Pipelines."
		}
		if c.Branch != "" && (!branchRe.MatchString(c.Branch) || strings.Contains(c.Branch, "..")) {
			errs["branch"] = "Enter the name of the branch with .circleci/config.yml, or leave it empty for the default branch."
		}
		if p.RunLimitMin < 30 || p.RunLimitMin > model.DefaultRunLimitMin {
			errs["runLimitMin"] = "Choose the plan of the CircleCI organisation: it decides how long a job may run there."
		}
	default:
		if err := checkRepo(tx, p, errs); err != nil {
			return nil, err
		}
	}
	if p.Tier < 1 || p.Tier > maxTier {
		errs["tier"] = fmt.Sprintf("The tier is a number from 1 to %d; 1 is used first.", maxTier)
	}
	if p.AfterSec < 0 || p.AfterSec > 24*3600 {
		errs["afterSec"] = "Enter a waiting time from 0 minutes to 24 hours; 0 means at once."
	}
	if p.Max < 1 || p.Max > 100 {
		errs["max"] = "Enter a number from 1 to 100 runners."
	}
	set, err := tx.Settings()
	if err != nil {
		return nil, err
	}
	// A label CI-Plane itself answers to would send the run of the relay
	// workflow back to CI-Plane.
	own := func(label string) bool {
		l := strings.ToLower(label)
		_, size := set.SizeByName(l)
		return size || l == "self-hosted" || l == strings.ToLower(set.BaseLabel)
	}
	switch {
	case p.IsDepot():
	case p.IsCircleCI():
		// Resource classes of CircleCI; that one is called like a size of
		// CI-Plane's own runners does not matter there.
		if !machineRe.MatchString(p.Standard) {
			errs["standard"] = "Enter the resource class of CircleCI's machine executor, like large."
		}
		if p.Large != "" && !machineRe.MatchString(p.Large) {
			errs["large"] = "Enter the resource class of CircleCI's machine executor, like xlarge, or leave it empty if large jobs should not go here."
		}
	case !machineRe.MatchString(p.Standard):
		errs["standard"] = "Enter the runs-on label of the machine, like ubuntu-latest."
	case own(p.Standard):
		errs["standard"] = "This is a label of CI-Plane's own runners. Enter the label of a machine of the provider, like ubuntu-latest."
	}
	switch {
	case !p.IsRelay():
	case p.Large != "" && !machineRe.MatchString(p.Large):
		errs["large"] = "Enter the runs-on label of the machine, or leave it empty if large jobs should not go here."
	case p.Large != "" && own(p.Large):
		errs["large"] = "This is a label of CI-Plane's own runners. Enter the label of a machine of the provider, or leave it empty."
	}
	switch p.Budget() {
	case model.BudgetMinutes:
		if p.BudgetMin < 0 || p.BudgetMin > 10_000_000 {
			errs["budgetMin"] = "Enter the minutes per month, or 0 for no limit."
		}
	case model.BudgetCredits:
		if p.BudgetCredits < 1 || p.BudgetCredits > 100_000_000 {
			errs["budgetCredits"] = "Enter the credits per month, like 30000 for CircleCI's Free plan."
		}
	case model.BudgetDollars:
		if p.BudgetUSD < 1 || p.BudgetUSD > 1_000_000 {
			errs["budgetUsd"] = "Enter the US dollars per month, a whole number from 1 to 1,000,000."
		}
	}
	a, known := poolAccount(tx, p.AccountID)
	switch {
	case !model.ValidBudgetKind(p.Budget()):
		errs["budgetKind"] = "Choose what limits the pool each month."
	case !p.UsesBilling(), p.IsDepot():
	case p.IsCircleCI() && p.Budget() != model.BudgetCredits:
		errs["budgetKind"] = "A pool on CircleCI is limited by runner minutes or by CircleCI's credits."
	case p.IsCircleCI():
	case p.Budget() == model.BudgetCredits:
		errs["budgetKind"] = "Only pools on CircleCI count credits. Limit this pool by minutes or by what GitHub bills."
	case p.Kind != model.PoolGitHub:
		errs["budgetKind"] = "Only GitHub-hosted runners have their usage on GitHub. Limit this pool by minutes."
	case !known:
		if errs["repo"] == "" {
			errs["repo"] = "Choose the repository again, with the account whose app starts its runs: CI-Plane reads the usage with that app."
		}
	case p.Budget() == model.BudgetGitHub && !a.IsOrg():
		errs["budgetKind"] = "GitHub has no way to read the budgets of a personal account. Choose a budget in dollars, or included minutes only."
	}
	switch {
	case p.Budget() != model.BudgetGitHub:
	case p.Enterprise != "" && !enterpriseRe.MatchString(p.Enterprise):
		errs["enterprise"] = "Enter the short name of the enterprise as in its address on GitHub, github.com/enterprises/NAME, or leave it empty."
	}
	// GitHub bills by repository: a pool whose budget rests on it needs a
	// relay repository of its own, or it would count another pool's minutes.
	for _, o := range pools {
		if o.ID == p.ID || p.Repo == "" || !p.IsRelay() || !o.IsRelay() || !strings.EqualFold(o.Repo, p.Repo) || errs["budgetKind"] != "" {
			continue
		}
		switch {
		case p.UsesBilling():
			errs["budgetKind"] = fmt.Sprintf("The pool %s uses this repository too, and GitHub bills by repository. Give this pool a relay repository of its own, or limit it by minutes.", o.Name)
		case o.UsesBilling():
			errs["repo"] = fmt.Sprintf("The budget of the pool %s rests on GitHub's billing of this repository. Choose another repository for this pool.", o.Name)
		}
	}
	return errs, nil
}

// checkRepo checks the repository of a pool: one the app of its account
// sees, and private.
func checkRepo(tx *store.Tx, p model.Pool, errs map[string]string) error {
	switch {
	case p.Repo == "" && p.IsCircleCI():
		errs["repo"] = "Choose the private repository that CircleCI runs the runners from."
	case p.Repo == "":
		errs["repo"] = "Choose the private repository that runs the relay workflow."
	case !validRepoName(p.Repo):
		errs["repo"] = "Enter the repository as owner/name, like acme/ci-plane-relay."
	default:
		repos, err := relayRepos(tx)
		if err != nil {
			return err
		}
		var app string
		for _, o := range repos {
			if o.AccountID == p.AccountID {
				app = o.Owner
			}
		}
		owner, _, _ := strings.Cut(p.Repo, "/")
		switch {
		case p.AccountID == 0:
			errs["repo"] = fmt.Sprintf("Connect %s under Pools, Accounts for runners, and choose this repository for its app, then try again.", owner)
		case app == "":
			errs["repo"] = fmt.Sprintf("Connect %s under Pools, Accounts for runners, and choose this repository for its app, then try again.", owner)
		default:
			errs["repo"] = fmt.Sprintf("The app of %s does not see this repository. Choose it for the app with \"Choose repositories on GitHub\", then try again.", app)
		}
		for _, o := range repos {
			// A pool without an account takes the account for runners that
			// sees the repository (storePool notes which).
			if !strings.EqualFold(o.FullName, p.Repo) || (o.AccountID != p.AccountID && p.AccountID != 0) {
				continue
			}
			delete(errs, "repo")
			if !o.Private {
				errs["repo"] = "This repository is public. Use a private one: its runs show the names of your runners."
			}
			break
		}
	}
	return nil
}

// enterpriseRe is the slug of an enterprise on GitHub.
var enterpriseRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,99}$`)

// needsToken reports whether GitHub's billing of a pool is read with a
// token of a person: that of a personal account, and the budgets of an
// enterprise. Everything else of an organisation is read by its app.
func needsToken(a model.Account, p model.Pool) bool {
	return !a.IsOrg() || p.Budget() == model.BudgetGitHub && p.Enterprise != ""
}

// usageTokenOf names the other account whose stored billing token is that
// token, "" if none: a browser fills a saved password into any password
// field, and the token of one account read with another's is no good.
func (s *Server) usageTokenOf(tx *store.Tx, token string, accountID int64) (string, error) {
	if s.d.Box == nil {
		return "", nil
	}
	runners, err := tx.RunnerAccounts()
	if err != nil {
		return "", err
	}
	accs, err := tx.Accounts()
	if err != nil {
		return "", err
	}
	for _, a := range append(runners, accs...) {
		if a.ID == accountID {
			continue
		}
		if b, err := s.d.Box.Get(tx, UsageTokenName(a.ID)); err == nil && subtle.ConstantTimeCompare(b, []byte(token)) == 1 {
			return a.Owner, nil
		}
	}
	return "", nil
}

// minTokenLen and maxTokenLen bound what is taken as a token of GitHub.
const minTokenLen, maxTokenLen = 20, 400

// checkUsageToken says what is wrong with the token of a person that reads
// the billing of a pool's personal account, or the budgets of its
// enterprise; "" if nothing is.
func (s *Server) checkUsageToken(tx *store.Tx, p model.Pool, token string) string {
	a, known := poolAccount(tx, p.AccountID)
	if !known || !needsToken(a, p) || !p.IsRelay() {
		return "" // the app reads the billing of an organisation; CircleCI and Depot count their own
	}
	owner, _, _ := strings.Cut(p.Repo, "/")
	switch {
	case a.IsOrg() && token == "" && !s.hasUsageToken(tx, p.AccountID):
		return fmt.Sprintf("Enter a classic token of an owner or billing manager of the enterprise %s with the scope manage_billing:enterprise. GitHub shows the budgets of an enterprise to a person only.", p.Enterprise)
	case token == "" && !p.UsesBilling():
		// A budget of minutes needs no token; with one, the pool shows
		// GitHub's numbers too.
	case token != "" && (len(token) < minTokenLen || len(token) > maxTokenLen || strings.ContainsAny(token, " \t\r\n")):
		return "This does not look like a token of GitHub. Copy it again from GitHub, like github_pat_... or ghp_..."
	case token != "" && s.d.Box == nil:
		return "This mode cannot keep tokens."
	case token == "" && !s.hasUsageToken(tx, p.AccountID):
		return fmt.Sprintf("Enter a token of %s with the permission Plan: read-only. GitHub lets no app read the billing of a personal account.", owner)
	}
	return ""
}

var errPoolFields = errors.New("fields need attention")

func (s *Server) addPool(w http.ResponseWriter, r *http.Request) {
	var req poolReq
	if !decode(w, r, &req) {
		return
	}
	s.storePool(w, r, 0, req)
}

func (s *Server) editPool(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var req poolReq
	if !decode(w, r, &req) {
		return
	}
	s.storePool(w, r, id, req)
}

// newPool is what a new pool starts with.
func newPool() model.Pool {
	return model.Pool{Kind: model.PoolGitHub, Tier: maxTier, Enabled: true, AfterSec: 180, Max: 5}
}

// circleLookup is what CircleCI said about the project of a pool before it
// is saved: its ids, or what is wrong.
type circleLookup struct {
	project model.CircleCIPool
	token   string        // a new token to store, as an account of CircleCI
	who     CircleAccount // the person of CircleCI of that token
	field   string        // the field an error belongs to
	err     string
	done    bool
}

// circleProject is the slug of the project of a pool on CircleCI, also
// before it is set up: that of its repository.
func circleProject(p model.Pool) string {
	if p.CircleCI.Project == "" && p.Repo != "" {
		return "gh/" + p.Repo
	}
	return p.CircleCI.Project
}

// circleConfigOurs reports whether a CircleCI config is one CI-Plane wrote,
// of this version or an earlier one, which it may replace.
func circleConfigOurs(old string) bool {
	return strings.HasPrefix(strings.TrimSpace(old), "# CI-Plane relay for CircleCI")
}

// lookupCircle sets up the project of a pool on CircleCI and reads its ids,
// with the new token, the pool's own or that of the connected account,
// when the repository, the project or the token changes or the pool does
// not know the project's ids yet. A pool chosen by its repository gets
// CI-Plane's config committed there by the app of its account, and the
// repository set up as a project on CircleCI. It runs before the pool is
// stored: nothing waits for GitHub or CircleCI inside a transaction.
func (s *Server) lookupCircle(ctx context.Context, id int64, req poolReq) circleLookup {
	var out circleLookup
	p, before := newPool(), model.Pool{}
	if id != 0 {
		if err := s.d.Store.View(func(tx *store.Tx) error {
			var err error
			p, err = tx.Pool(id)
			return err
		}); err != nil {
			return out
		}
		before = p
	}
	req.apply(&p)
	byRepo := p.Repo != "" && validRepoName(p.Repo)
	if !p.IsCircleCI() || (!byRepo && (p.CircleCI.Project == "" || !circleSlugRe.MatchString(p.CircleCI.Project))) {
		return out
	}
	if s.d.CircleCI == nil || (byRepo && s.d.Relay == nil) {
		out.field, out.err = "kind", "Pools on CircleCI are not available in this mode."
		return out
	}
	if req.CircleToken != nil {
		out.token = strings.TrimSpace(*req.CircleToken)
	}
	token := out.token
	switch {
	case token != "" && (len(token) < minTokenLen || len(token) > maxTokenLen || strings.ContainsAny(token, " \t\r\n")):
		out.field, out.err = "circleToken", "This does not look like an API token of CircleCI. Copy it again from User Settings, Personal API Tokens on CircleCI."
		return out
	case token == "" && s.d.Box != nil:
		_ = s.d.Store.View(func(tx *store.Tx) error {
			if b, err := s.d.Box.Get(tx, CircleCITokenName(id)); err == nil && id != 0 && len(b) > 0 {
				token = string(b) // of an earlier version: the pool's own
				return nil
			}
			list, err := CircleAccounts(tx)
			if err != nil {
				return err
			}
			if a, ok := CircleAccountFor(list, p.CircleCI.AccountID, circleProject(p)); ok {
				if b, err := s.d.Box.Get(tx, CircleCIAccountTokenName(a.ID)); err == nil {
					token = string(b)
				}
			}
			return nil
		})
	}
	if token == "" {
		out.field, out.err = "circleToken", "Enter a personal API token of CircleCI, from User Settings, Personal API Tokens. CI-Plane sets up the project and starts the pipelines with it."
		return out
	}
	c, b := p.CircleCI, before.CircleCI
	same := before.IsCircleCI() && b.ProjectID != "" && c.DefinitionID == b.DefinitionID && c.Branch == b.Branch && c.AccountID == b.AccountID
	if byRepo {
		same = same && p.Repo == before.Repo && p.AccountID == before.AccountID
	} else {
		same = same && c.Project == b.Project
	}
	if out.token == "" && same {
		return out // nothing changed that CircleCI would have to say
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	fail := func(field string, err error) circleLookup {
		out.field, out.err = field, upperFirst(strings.TrimRight(err.Error(), "."))+"."
		var fe FieldError
		if errors.As(err, &fe) {
			out.field = fe.Field
		}
		return out
	}
	if out.token != "" {
		who, err := s.d.CircleCI.Me(ctx, out.token)
		if err != nil {
			return fail("circleToken", err)
		}
		out.who = who
	}
	var looked model.CircleCIPool
	var err error
	if byRepo {
		// The config first: following the repository on CircleCI starts a
		// pipeline of what is there.
		if err := s.d.Relay.WriteFile(ctx, p.AccountID, p.Repo, ".circleci/config.yml", s.d.CircleCI.Config(), "CI-Plane's config for CircleCI", circleConfigOurs); err != nil {
			return fail("repo", err)
		}
		looked, err = s.d.CircleCI.Setup(ctx, p.Repo, token)
		looked.DefinitionID, looked.Branch = c.DefinitionID, c.Branch
	} else {
		looked, err = s.d.CircleCI.Lookup(ctx, c, token)
	}
	if err != nil {
		return fail("project", err)
	}
	out.project, out.done = looked, true
	return out
}

func upperFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// storePool checks and stores a new pool (id 0) or a change to one. A
// change made by the person is a reason to try a pausing pool again.
func (s *Server) storePool(w http.ResponseWriter, r *http.Request, id int64, req poolReq) {
	var errs map[string]string
	var p model.Pool
	circle, depot := s.lookupCircle(r.Context(), id, req), s.lookupDepot(r.Context(), id, req)
	err := s.d.Store.Tx(func(tx *store.Tx) error {
		var err error
		if id == 0 {
			p = newPool()
		} else if p, err = tx.Pool(id); err != nil {
			return err
		}
		tier, before := p.Tier, p
		req.apply(&p)
		if p.AccountID == 0 && p.Repo != "" {
			// The account for runners whose app sees the repository.
			repos, err := relayRepos(tx)
			if err != nil {
				return err
			}
			for _, o := range repos {
				if strings.EqualFold(o.FullName, p.Repo) {
					p.AccountID = o.AccountID
					break
				}
			}
		}
		if id == 0 {
			if err := poolDefaults(tx, &p, req); err != nil {
				return err
			}
		}
		if depot.token != "" && depot.err == "" {
			// A token entered in a pool is an organisation on Depot, which
			// other pools may use too. Undone if the pool is not saved.
			if p.Depot.AccountID, err = s.saveDepotAccount(tx, depot.token, depot.org); err != nil {
				return err
			}
		}
		if errs, err = checkPool(tx, p); err != nil {
			return err
		}
		switch {
		case !p.IsDepot():
		case s.d.Depot == nil:
			errs["kind"] = "Pools on Depot are not available in this mode."
		case depot.err != "":
			errs["depotToken"] = depot.err
		}
		if id != 0 && (p.Kind != before.Kind || p.Depot.AccountID != before.Depot.AccountID || p.CircleCI.Project != before.CircleCI.Project ||
			p.CircleCI.DefinitionID != before.CircleCI.DefinitionID || p.CircleCI.Branch != before.CircleCI.Branch) {
			// Its runners were started there and are removed from there.
			runners, err := tx.ActiveRunners()
			if err != nil {
				return err
			}
			active := 0
			for _, x := range runners {
				if x.WorkerID == p.WorkerID() {
					active++
				}
			}
			if active > 0 {
				field := "project"
				if p.IsDepot() {
					field = "depotAccountId"
				}
				if p.Kind != before.Kind {
					field = "kind"
				}
				errs[field] = "Runners are on this pool right now. Switch it off, wait until they are done, then change where it starts them."
			}
		}
		if p.IsCircleCI() {
			switch {
			case circle.err != "" && errs[circle.field] == "":
				errs[circle.field] = circle.err
			case circle.done:
				// The account chosen; 0 stays automatic.
				acc := p.CircleCI.AccountID
				p.CircleCI = circle.project
				p.CircleCI.AccountID = acc
			case p.CircleCI.ProjectID == "" && len(errs) == 0:
				errs["project"] = "CircleCI could not be asked about the project. Try again."
			}
			if circle.token != "" && s.d.Box == nil {
				errs["circleToken"] = "This mode cannot keep tokens."
			}
		}
		token := ""
		if req.UsageToken != nil {
			token = strings.TrimSpace(*req.UsageToken)
		}
		if msg := s.checkUsageToken(tx, p, token); msg != "" && errs["usageToken"] == "" {
			errs["usageToken"] = msg
		}
		if token != "" && errs["usageToken"] == "" {
			other, err := s.usageTokenOf(tx, token, p.AccountID)
			if err != nil {
				return err
			}
			if other != "" {
				errs["usageToken"] = fmt.Sprintf("This is the token that reads the billing of %s. Enter the one of this pool's account; "+
					"if your browser filled it in, clear the field and leave it empty to keep the stored one.", other)
			}
		}
		if len(errs) > 0 {
			return errPoolFields
		}
		if a, ok := poolAccount(tx, p.AccountID); !ok || !needsToken(a, p) || !p.IsRelay() {
			token = ""
		}
		if p.Budget() != model.BudgetGitHub {
			p.Enterprise = "" // only the budgets on GitHub are an enterprise's
		}
		if token != "" {
			if err := s.d.Box.Put(tx, UsageTokenName(p.AccountID), []byte(token)); err != nil {
				return err
			}
		}
		if token != "" || p.AccountID != before.AccountID || p.Repo != before.Repo || p.Budget() != before.Budget() || p.Enterprise != before.Enterprise || p.Kind != before.Kind || p.Depot != before.Depot {
			// What was read belongs to another repository, account or kind
			// of budget: the engine reads it again at once.
			p.Usage = model.PoolUsage{}
		}
		if id == 0 || p.Tier != tier {
			// The last one of its tier.
			pools, err := tx.Pools()
			if err != nil {
				return err
			}
			p.Position = 0
			for _, o := range pools {
				if o.ID != p.ID && o.Tier == p.Tier && o.Position >= p.Position {
					p.Position = o.Position + 1
				}
			}
		}
		if id == 0 {
			if p, err = tx.AddPool(p); err != nil {
				return err
			}
		} else {
			p.Fails, p.PausedUntil, p.PauseReason = 0, 0, ""
			if err := tx.SavePool(p); err != nil {
				return err
			}
		}
		switch {
		case p.IsCircleCI() && circle.token != "":
			// A token entered in a pool is an account of CircleCI, which
			// other pools may use too.
			if err := s.d.Box.Drop(tx, CircleCITokenName(p.ID)); err != nil {
				return err
			}
			acc, err := s.saveCircleAccount(tx, circle.token, circle.who)
			if err != nil {
				return err
			}
			if p.CircleCI.AccountID != acc {
				p.CircleCI.AccountID = acc
				return tx.SavePool(p)
			}
			return nil
		case !p.IsCircleCI() && s.d.Box != nil:
			return s.d.Box.Drop(tx, CircleCITokenName(p.ID))
		}
		return nil
	})
	switch {
	case errors.Is(err, errPoolFields):
		writeJSON(w, http.StatusBadRequest, apiError{Error: "The pool was not saved: " + firstOf(errs), Fields: errs})
		return
	case err != nil:
		s.fail(w, err)
		return
	}
	s.changedWorkers()
	if s.d.Engine != nil {
		s.d.Engine.Kick()
	}
	writeJSON(w, http.StatusOK, map[string]any{"pool": p})
}

func (s *Server) removePool(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	active := 0
	err := s.d.Store.Tx(func(tx *store.Tx) error {
		p, err := tx.Pool(id)
		if err != nil {
			return err
		}
		runners, err := tx.ActiveRunners()
		if err != nil {
			return err
		}
		for _, x := range runners {
			if x.WorkerID == p.WorkerID() {
				active++
			}
		}
		if active > 0 {
			return nil
		}
		if s.d.Box != nil {
			if err := s.d.Box.Drop(tx, CircleCITokenName(id)); err != nil {
				return err
			}
		}
		return tx.DeletePool(id)
	})
	switch {
	case err != nil:
		s.fail(w, err)
		return
	case active > 0:
		on := fmt.Sprintf("%d runners are", active)
		if active == 1 {
			on = "1 runner is"
		}
		writeError(w, http.StatusConflict, on+" on this pool right now. Switch it off, wait until they are done, then remove it.")
		return
	}
	s.changedWorkers()
	writeJSON(w, http.StatusOK, map[string]any{})
}

// checkPool asks GitHub whether a pool would work.
func (s *Server) checkPool(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var p model.Pool
	if err := s.d.Store.View(func(tx *store.Tx) error {
		var err error
		p, err = tx.Pool(id)
		return err
	}); err != nil {
		s.fail(w, err)
		return
	}
	if (p.IsCircleCI() && s.d.CircleCI == nil) || (p.IsDepot() && s.d.Depot == nil) || (p.IsRelay() && s.d.Relay == nil) {
		writeError(w, http.StatusServiceUnavailable, "Pools of other providers are not available in this mode.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	var c RelayCheck
	switch {
	case p.IsCircleCI():
		c = s.d.CircleCI.Check(ctx, p)
	case p.IsDepot():
		c = s.d.Depot.Check(ctx, p)
	default:
		c = s.d.Relay.Check(ctx, p.AccountID, p.Repo)
	}
	if p.UsesBilling() && p.Usage.Error != "" {
		c.Problems = append(c.Problems, "CI-Plane cannot read the usage of "+p.Name+" from "+p.Counter()+", on which its budget rests: "+p.Usage.Error)
	}
	if c.Problems == nil {
		c.Problems = []string{}
	}
	writeJSON(w, http.StatusOK, c)
}

// resumePool ends the pause of a pool, so that it is tried at once.
func (s *Server) resumePool(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var p model.Pool
	err := s.d.Store.Tx(func(tx *store.Tx) error {
		var err error
		if p, err = tx.Pool(id); err != nil {
			return err
		}
		p.Fails, p.PausedUntil, p.PauseReason = 0, 0, ""
		return tx.SavePool(p)
	})
	if err != nil {
		s.fail(w, err)
		return
	}
	s.changedWorkers()
	if s.d.Engine != nil {
		s.d.Engine.Kick()
	}
	writeJSON(w, http.StatusOK, map[string]any{"pool": p})
}
