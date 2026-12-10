package api

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"regexp"
	"strings"
	"time"

	"github.com/saschazesiger/CI-Plane/internal/model"
	"github.com/saschazesiger/CI-Plane/internal/provider"
	"github.com/saschazesiger/CI-Plane/internal/store"
)

// Saving a pool. What a pool needs and may have, its provider describes
// (provider.About); nothing here knows a provider by name. A save takes
// these steps:
//
//  1. draft: the pool as it is, with what the person sent and the defaults.
//  2. check: every field, without asking anyone outside.
//  3. The provider: whose the new token is (Connector), and what it sets up
//     for the pool (Preparer). Nothing waits for it inside a transaction.
//  4. draft and check again, and store, in one transaction.

// poolReq is what the interface sends to add or change a pool; a field
// that is left out stays as it is, or gets its default in a new pool.
type poolReq struct {
	Name          *string `json:"name"`
	Kind          *string `json:"kind"`
	AccountID     *int64  `json:"accountId"`
	Repo          *string `json:"repo"`
	ConnectionID  *int64  `json:"connectionId"`
	Plan          *string `json:"plan"`
	Tier          *int    `json:"tier"`
	Enabled       *bool   `json:"enabled"`
	AfterSec      *int    `json:"afterSec"`
	Max           *int    `json:"max"`
	Standard      *string `json:"standard"`
	Large         *string `json:"large"`
	BudgetKind    *string `json:"budgetKind"`
	BudgetMin     *int    `json:"budgetMin"`
	BudgetUSD     *int    `json:"budgetUsd"`
	BudgetCredits *int    `json:"budgetCredits"`
	// Config holds fields of the provider's own (provider.About.Fields).
	Config map[string]string `json:"config"`
	// ConnectionToken, if not empty, is a token the pool uses from now on:
	// a new connection, named ConnectionName, or a new token of one.
	ConnectionToken string `json:"connectionToken"`
	ConnectionName  string `json:"connectionName"`
	// UsageToken, if not empty, is a new token that reads the billing (see
	// billingtoken.go).
	UsageToken string `json:"usageToken"`
}

// onlySwitchesOff reports whether the request does nothing but switch a pool
// off, which must work however broken the pool is.
func (q poolReq) onlySwitchesOff() bool {
	off := q.Enabled != nil && !*q.Enabled
	q.Enabled = nil
	return off && reflect.DeepEqual(q, poolReq{})
}

// set takes over a value that was sent, and reports whether one was.
func set[T any](dst *T, src *T) bool {
	if src != nil {
		*dst = *src
	}
	return src != nil
}

func setText(dst, src *string) bool {
	if src != nil {
		*dst = strings.TrimSpace(*src)
	}
	return src != nil
}

// draft is the pool a request makes of what is stored: the pool with that
// id, or a new one if id is 0. before is what is stored.
func (s *Server) draft(tx *store.Tx, id int64, q poolReq) (p, before model.Pool, err error) {
	p = model.Pool{Tier: maxTier, Enabled: true, AfterSec: 180, Max: 5}
	if id != 0 {
		if p, err = tx.Pool(id); err != nil {
			return p, p, err
		}
	}
	before = p
	if setText(&p.Kind, q.Kind) && p.Kind != before.Kind {
		// Another provider: nothing of the old one fits.
		p.ConnectionID, p.Plan, p.Config, p.Standard, p.Large, p.BudgetKind = 0, "", nil, "", "", ""
	}
	a := s.d.Providers.About(p.Kind)
	fresh := p.Kind != before.Kind

	set(&p.Tier, q.Tier)
	set(&p.Enabled, q.Enabled)
	set(&p.AfterSec, q.AfterSec)
	set(&p.Max, q.Max)
	set(&p.BudgetMin, q.BudgetMin)
	set(&p.BudgetUSD, q.BudgetUSD)
	set(&p.BudgetCredits, q.BudgetCredits)

	// Where its runners start.
	set(&p.AccountID, q.AccountID)
	if setText(&p.Repo, q.Repo) {
		p.Repo = strings.Trim(p.Repo, "/")
	}
	if !a.Repo {
		p.AccountID, p.Repo = 0, ""
	}
	if p.AccountID == 0 && p.Repo != "" {
		// The account for runners whose app sees the repository.
		repos, err := s.poolRepos(tx)
		if err != nil {
			return p, before, err
		}
		for _, o := range repos {
			if strings.EqualFold(o.FullName, p.Repo) {
				p.AccountID = o.AccountID
				break
			}
		}
	}
	if !set(&p.ConnectionID, q.ConnectionID) && fresh && a.Connection != nil {
		list, err := tx.Connections()
		if err != nil {
			return p, before, err
		}
		if c, ok := provider.Pick(list, p); ok {
			p.ConnectionID = c.ID
		}
	}
	if a.Connection == nil {
		p.ConnectionID = 0
	}
	if !setText(&p.Plan, q.Plan) && fresh && len(a.Plans) > 0 {
		p.Plan = a.Plans[0].ID
	}
	if !setText(&p.Standard, q.Standard) && fresh {
		p.Standard = a.Machine.Standard
	}
	if !setText(&p.Large, q.Large) && fresh {
		p.Large = a.Machine.Large
	}
	if !setText(&p.BudgetKind, q.BudgetKind) && fresh {
		p.BudgetKind = s.defaultBudget(tx, a, p, q.UsageToken != "")
	}
	if b, ok := a.Budget(p.BudgetKind); ok && fresh {
		// The amount that goes with it.
		for kind, amount := range map[string]*int{model.BudgetMinutes: &p.BudgetMin, model.BudgetDollars: &p.BudgetUSD, model.BudgetCredits: &p.BudgetCredits} {
			if kind == b.Kind && *amount == 0 {
				*amount = b.Amount
			}
		}
	}
	// What the provider noted for itself stays.
	p.Config = maps.Clone(p.Config)
	for _, f := range a.Fields {
		v, sent := q.Config[f.Key]
		if sent {
			if p.Config == nil {
				p.Config = map[string]string{}
			}
			p.Config[f.Key] = strings.TrimSpace(v)
		}
		if p.Config[f.Key] == "" || f.Budget != "" && f.Budget != p.Budget() {
			delete(p.Config, f.Key)
		}
	}
	if setText(&p.Name, q.Name); p.Name == "" && fresh {
		p.Name, err = freeName(tx, a, p)
	}
	return p, before, err
}

// defaultBudget is the budget of a new pool: the first one that fits, and
// that CI-Plane can read. A pool never costs more than the person knows of.
func (s *Server) defaultBudget(tx *store.Tx, a provider.About, p model.Pool, token bool) string {
	owner, known := poolAccount(tx, p.AccountID)
	for _, b := range a.Budgets {
		p.BudgetKind = b.Kind
		switch {
		case b.Plan && a.Plan(p.Plan).Contract:
		case b.Org && !(known && owner.IsOrg()):
		case p.UsesBilling() && a.BillingToken && !token && !(known && (owner.IsOrg() || s.hasUsageToken(tx, owner.ID))):
		default:
			return b.Kind
		}
	}
	return model.BudgetNone
}

// freeName is a name for a new pool that no pool and no worker has.
func freeName(tx *store.Tx, a provider.About, p model.Pool) (string, error) {
	taken, err := takenNames(tx, p.ID)
	if err != nil {
		return "", err
	}
	base := a.Name
	if base == "" {
		base = "Pool"
	}
	if p.Owner() != "" {
		base += " (" + p.Owner() + ")"
	}
	if len(base) > maxPoolName-3 {
		base = base[:maxPoolName-3]
	}
	name := base
	for i := 2; taken[strings.ToLower(name)] != ""; i++ {
		name = fmt.Sprintf("%s %d", base, i)
	}
	return name, nil
}

const maxPoolName = 40

// takenNames are the names of the workers and of the other pools, in lower
// case, with what has them.
func takenNames(tx *store.Tx, pool int64) (map[string]string, error) {
	taken := map[string]string{}
	pools, err := tx.Pools()
	if err != nil {
		return nil, err
	}
	for _, o := range pools {
		if o.ID != pool {
			taken[strings.ToLower(o.Name)] = "Another pool"
		}
	}
	workers, err := tx.Workers()
	for _, o := range workers {
		taken[strings.ToLower(o.Name)] = "A worker"
	}
	return taken, err
}

// place is where the runners of a pool start. Runners are stopped where they
// were started, so it does not change under them; and when it changes, the
// provider prepares the pool again.
func place(a provider.About, p model.Pool) string {
	parts := []string{p.Kind, strings.ToLower(p.Repo), fmt.Sprint(p.AccountID, p.ConnectionID)}
	for _, f := range a.Fields {
		if f.Where {
			parts = append(parts, p.Config[f.Key])
		}
	}
	return strings.Join(parts, "\n")
}

// machineRe is a machine as providers name theirs.
var machineRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)

// checkDraft returns an error per field of a pool, keyed by its JSON name.
// connecting: a token was entered whose connection is not stored yet.
func (s *Server) checkDraft(tx *store.Tx, p, before model.Pool, connecting bool) (map[string]string, error) {
	errs := map[string]string{}
	if s.d.Providers.Of(p.Kind) == nil {
		return map[string]string{"kind": "Choose who runs the machines."}, nil
	}
	a := s.d.Providers.About(p.Kind)
	taken, err := takenNames(tx, p.ID)
	if err != nil {
		return nil, err
	}
	switch who := taken[strings.ToLower(p.Name)]; {
	case p.Name == "" || len(p.Name) > maxPoolName:
		errs["name"] = fmt.Sprintf("Give the pool a name of up to %d characters, like GitHub.", maxPoolName)
	case who != "":
		errs["name"] = who + " has this name."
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

	if a.Connection != nil && !connecting {
		c, err := tx.Connection(p.ConnectionID)
		switch {
		case err != nil && !errors.Is(err, store.ErrNotFound):
			return nil, err
		case err == nil && c.Kind == p.Kind:
		case p.ConnectionID == 0:
			errs[provider.FieldToken] = "Enter the " + a.Connection.TokenLabel + ". CI-Plane starts the runners with it."
		default:
			errs["connectionId"] = "This connection is gone. Choose another one, or enter its token."
		}
	}
	if len(a.Plans) > 0 && a.Plan(p.Plan).ID == "" {
		errs["plan"] = "Choose the plan you have there."
	}
	if a.Repo && (p.Repo != "" || a.RepoOr == "" || p.Config[a.RepoOr] == "") {
		msg, err := s.checkRepo(tx, p)
		if err != nil {
			return nil, err
		}
		if msg != "" {
			errs["repo"] = msg
		}
	}
	for _, f := range a.Fields {
		if v := p.Config[f.Key]; v != "" && (len(v) > 400 || f.Pattern != "" && !regexp.MustCompile(f.Pattern).MatchString(v)) {
			errs[provider.ConfigField(f.Key)] = f.Wrong
		}
	}
	if err := checkMachines(tx, a, p, errs); err != nil {
		return nil, err
	}
	checkBudget(tx, a, p, errs)

	others, err := tx.Pools()
	if err != nil {
		return nil, err
	}
	if v, ok := s.d.Providers.Of(p.Kind).(provider.Validator); ok {
		for field, msg := range v.Validate(p, others) {
			if errs[field] == "" {
				errs[field] = msg
			}
		}
	}
	if p.ID != 0 && !connecting && place(a, p) != place(a, before) {
		runners, err := tx.ActiveRunners()
		if err != nil {
			return nil, err
		}
		if activeOn(runners, p) > 0 {
			field := "repo"
			switch {
			case p.Kind != before.Kind:
				field = "kind"
			case p.ConnectionID != before.ConnectionID:
				field = "connectionId"
			default:
				for _, f := range a.Fields {
					if f.Where && p.Config[f.Key] != before.Config[f.Key] {
						field = provider.ConfigField(f.Key)
					}
				}
			}
			errs[field] = "Runners are on this pool right now. Switch it off, wait until they are done, then change where it starts them."
		}
	}
	return errs, nil
}

// checkMachines checks the machines of a pool as its provider names them.
func checkMachines(tx *store.Tx, a provider.About, p model.Pool, errs map[string]string) error {
	set, err := tx.Settings()
	if err != nil {
		return err
	}
	for field, m := range map[string]string{"standard": p.Standard, "large": p.Large} {
		if m == "" && field == "large" {
			continue // large jobs do not go here
		}
		ok := machineRe.MatchString(m)
		if ok && a.Machine.Valid != nil {
			ok = a.Machine.Valid(m)
		}
		_, size := set.SizeByName(strings.ToLower(m))
		switch {
		case !ok && field == "large":
			errs[field] = a.Machine.Wrong + " Leave it empty if large jobs should not go here."
		case !ok:
			errs[field] = a.Machine.Wrong
		case a.Machine.RunsOn && (size || strings.EqualFold(m, "self-hosted") || strings.EqualFold(m, set.BaseLabel)):
			errs[field] = "This is a label of CI-Plane's own runners. Enter the label of a machine of the provider."
		}
	}
	return nil
}

// checkBudget checks the budget of a pool: one its provider has, that fits
// its plan and its owner, with an amount.
func checkBudget(tx *store.Tx, a provider.About, p model.Pool, errs map[string]string) {
	b, ok := a.Budget(p.Budget())
	owner, known := poolAccount(tx, p.AccountID)
	switch {
	case !ok:
		errs["budgetKind"] = "Choose what limits the pool each month."
	case b.Plan && a.Plan(p.Plan).Contract:
		errs["budgetKind"] = fmt.Sprintf("The plan %s has minutes and prices of its own, which CI-Plane does not know. Choose another limit.", a.Plan(p.Plan).Label)
	case b.Org && known && !owner.IsOrg():
		errs["budgetKind"] = "This budget is only there for repositories of an organisation. Choose another one."
	}
	switch p.Budget() {
	case model.BudgetMinutes:
		if p.BudgetMin < 1 || p.BudgetMin > 10_000_000 {
			errs["budgetMin"] = "Enter the minutes per month, or choose No limit."
		}
	case model.BudgetDollars:
		if p.BudgetUSD < 1 || p.BudgetUSD > 1_000_000 {
			errs["budgetUsd"] = "Enter the US dollars per month, a whole number from 1 to 1,000,000."
		}
	case model.BudgetCredits:
		if p.BudgetCredits < 1 || p.BudgetCredits > 100_000_000 {
			errs["budgetCredits"] = "Enter the credits per month, like 30000."
		}
	}
}

// repoRe is a repository on GitHub, owner/name.
var repoRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,39}/[A-Za-z0-9._-]{1,100}$`)

// checkRepo says what is wrong with the repository of a pool, "" if it is
// private and the app of its account sees it.
func (s *Server) checkRepo(tx *store.Tx, p model.Pool) (string, error) {
	switch {
	case p.Repo == "":
		return "Choose the private repository the runners start from.", nil
	case !repoRe.MatchString(p.Repo):
		return "Enter the repository as owner/name, like acme/ci-plane-relay.", nil
	}
	repos, err := s.poolRepos(tx)
	if err != nil {
		return "", err
	}
	for _, o := range repos {
		if o.AccountID == p.AccountID && strings.EqualFold(o.FullName, p.Repo) {
			if !o.Private {
				return "This repository is public. Use a private one: its runs show the names of your runners.", nil
			}
			return "", nil
		}
	}
	if acc, ok := poolAccount(tx, p.AccountID); ok {
		return fmt.Sprintf("The app of %s does not see this repository. Choose it for the app with \"Choose repositories on GitHub\", then try again.", acc.Owner), nil
	}
	return fmt.Sprintf("Connect %s as a GitHub account for runners on the Pools page, and choose this repository for its app, then try again.", p.Owner()), nil
}

// errFields are errors of fields: the pool is not saved.
type errFields map[string]string

func (errFields) Error() string { return "fields need attention" }

// askProvider has the provider say whose a new token is, and set up the pool.
func (s *Server) askProvider(ctx context.Context, id int64, q poolReq) (connection model.Connection, config map[string]string, err error) {
	var p, before model.Pool
	var token string
	if err = s.d.Store.View(func(tx *store.Tx) error {
		if p, before, err = s.draft(tx, id, q); err != nil {
			return err
		}
		errs, err := s.checkDraft(tx, p, before, q.ConnectionToken != "")
		if err != nil {
			return err
		}
		if _, wrong, err := s.usageToken(tx, p, q.UsageToken); err != nil {
			return err
		} else if wrong != "" {
			errs["usageToken"] = wrong
		}
		if len(q.ConnectionName) > maxConnectionName {
			errs["connectionName"] = fmt.Sprintf("Use a name of up to %d characters.", maxConnectionName)
		}
		if len(errs) > 0 {
			return errFields(errs)
		}
		return nil
	}); err != nil {
		return connection, nil, err
	}
	a := s.d.Providers.About(p.Kind)
	if a.Connection != nil && q.ConnectionToken != "" {
		token = q.ConnectionToken
		if connection, err = s.connect(ctx, p.Kind, token); err != nil {
			return connection, nil, err
		}
	}
	pr, ok := s.d.Providers.Of(p.Kind).(provider.Preparer)
	if !ok || token == "" && place(a, p) == place(a, before) {
		return connection, nil, nil // nothing changed that the provider would have to say
	}
	if a.Connection != nil && token == "" {
		if token, err = provider.Token(s.d.Store, s.d.Box, p.ConnectionID); err != nil {
			return connection, nil, err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	p, err = pr.Prepare(ctx, p, token)
	if p.Config == nil {
		p.Config = map[string]string{}
	}
	return connection, p.Config, err
}

// refused answers the errors of fields of a pool; false if err is another
// one.
func refused(w http.ResponseWriter, err error) bool {
	var fields errFields
	var one provider.FieldError
	if errors.As(err, &one) {
		fields = errFields{one.Field: sentence(one.Message)}
	} else if !errors.As(err, &fields) {
		return false
	}
	writeJSON(w, http.StatusBadRequest, apiError{Error: "The pool was not saved: " + firstOf(fields), Fields: fields})
	return true
}

// storePool checks and stores a new pool (id 0) or a change to one. A
// change made by the person is a reason to try a pausing pool again.
func (s *Server) storePool(w http.ResponseWriter, r *http.Request, id int64, q poolReq) {
	q.ConnectionToken, q.ConnectionName, q.UsageToken = strings.TrimSpace(q.ConnectionToken), strings.TrimSpace(q.ConnectionName), strings.TrimSpace(q.UsageToken)
	off := id != 0 && q.onlySwitchesOff()
	var connection model.Connection // of a token that was entered
	var config map[string]string    // as the provider prepared it
	if !off {
		var err error
		connection, config, err = s.askProvider(r.Context(), id, q)
		switch {
		case err == nil:
		case refused(w, err):
			return
		case errors.Is(err, store.ErrNotFound):
			s.fail(w, err)
			return
		default:
			writeError(w, http.StatusBadGateway, "The pool was not saved: "+sentence(err.Error()))
			return
		}
	}
	var p model.Pool
	err := s.d.Store.Tx(func(tx *store.Tx) error {
		var before model.Pool
		var err error
		if off {
			// As it is, whatever is wrong with it.
			if p, err = tx.Pool(id); err != nil {
				return err
			}
			p.Enabled = false
			return tx.SavePool(p)
		}
		if p, before, err = s.draft(tx, id, q); err != nil {
			return err
		}
		if q.ConnectionToken != "" && connection.ExternalID != "" {
			if connection, err = s.keepConnection(tx, connection, q.ConnectionName, q.ConnectionToken); err != nil {
				return err
			}
			p.ConnectionID = connection.ID
		}
		errs, err := s.checkDraft(tx, p, before, false)
		if err != nil {
			return err
		}
		usageToken, wrong, err := s.usageToken(tx, p, q.UsageToken)
		if err != nil {
			return err
		}
		if wrong != "" {
			errs["usageToken"] = wrong
		}
		if len(errs) > 0 {
			return errFields(errs) // undoes the connection too
		}
		if config != nil {
			p.Config = config
		}
		if usageToken != "" {
			if err := s.d.Box.Put(tx, UsageTokenName(p.AccountID), []byte(usageToken)); err != nil {
				return err
			}
		}
		if usageToken != "" || connection.ID != 0 || provider.Basis(p) != provider.Basis(before) {
			// What was read is of something else: the engine reads it again
			// at once.
			p.Usage = model.PoolUsage{}
		}
		if id == 0 || p.Tier != before.Tier {
			if p.Position, err = endOfTier(tx, p); err != nil {
				return err
			}
		}
		if id == 0 {
			p, err = tx.AddPool(p)
			return err
		}
		p.Fails, p.PausedUntil, p.PauseReason = 0, 0, ""
		return tx.SavePool(p)
	})
	switch {
	case err == nil:
		s.changedWorkers()
		writeJSON(w, http.StatusOK, map[string]any{"pool": p})
	case !refused(w, err):
		s.fail(w, err)
	}
}

// endOfTier is the position behind the other pools of a pool's tier.
func endOfTier(tx *store.Tx, p model.Pool) (int, error) {
	pools, err := tx.Pools()
	at := 0
	for _, o := range pools {
		if o.ID != p.ID && o.Tier == p.Tier {
			at = max(at, o.Position+1)
		}
	}
	return at, err
}

func (s *Server) addPool(w http.ResponseWriter, r *http.Request) {
	var req poolReq
	if decode(w, r, &req) {
		s.storePool(w, r, 0, req)
	}
}

func (s *Server) editPool(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var req poolReq
	if decode(w, r, &req) {
		s.storePool(w, r, id, req)
	}
}
