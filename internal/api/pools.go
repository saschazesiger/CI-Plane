package api

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/saschazesiger/CI-Plane/internal/engine"
	"github.com/saschazesiger/CI-Plane/internal/model"
	"github.com/saschazesiger/CI-Plane/internal/provider"
	"github.com/saschazesiger/CI-Plane/internal/store"
)

// poolView is a pool with what the interface shows next to it.
type poolView struct {
	model.Pool
	Active int            `json:"active"` // runners on it right now
	Count  provider.Count `json:"count"`  // what it used this month
	// LimitMin is the number of minutes of its plan, when they are the
	// pool's limit (engine.PlanLimit); 0 = they are not.
	LimitMin int `json:"limitMin"`
	// BudgetStop says why its budget lets it take no jobs now; "" if it does.
	// BudgetWaits: because the usage it rests on has not been read for a
	// while.
	BudgetStop  string `json:"budgetStop"`
	BudgetWaits bool   `json:"budgetWaits"`
	Paused      bool   `json:"paused"` // pausing after failed starts
	Next        int    `json:"nextPauseSec"`
	// Connection is the name of its connection, "" if it has none.
	Connection  string `json:"connection"`
	Through     string `json:"through"` // where its runners start
	RunLimitMin int    `json:"runLimitMin"`
	// OwnerType is that of the account whose app starts its runs: "User" or
	// "Organization"; "" if there is none. HasUsageToken says whether a token
	// that reads the billing of a personal account is stored for it.
	OwnerType     string `json:"ownerType"`
	HasUsageToken bool   `json:"hasUsageToken"`
}

func poolName(tx *store.Tx, workerID int64) string {
	if p, err := tx.Pool(-workerID); err == nil {
		return p.Name
	}
	return "a pool that was removed"
}

// activeOn is how many runners are on a pool.
func activeOn(runners []model.Runner, p model.Pool) int {
	n := 0
	for _, x := range runners {
		if x.WorkerID == p.WorkerID() {
			n++
		}
	}
	return n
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
	connections, err := tx.Connections()
	if err != nil {
		return nil, err
	}
	out := make([]poolView, 0, len(pools))
	for _, p := range pools {
		c := provider.Counting{Pool: p, Pools: pools, Runners: runners, Now: now}
		a := s.d.Providers.About(p.Kind)
		v := poolView{Pool: p, Paused: p.PausedUntil > now, Next: model.PoolPauseSec(p.Fails + 1),
			Active: activeOn(runners, p), Count: s.d.Providers.CountOf(c),
			BudgetStop: engine.PoolBudget(s.d.Providers, c), BudgetWaits: engine.UsageMissing(p, now),
			Through: a.Through(p), RunLimitMin: a.RunLimit(p),
			HasUsageToken: s.hasUsageToken(tx, p.AccountID)}
		v.LimitMin = engine.PlanLimit(p, v.Count)
		for _, o := range connections {
			if o.ID == p.ConnectionID {
				v.Connection = o.Name
			}
		}
		if acc, ok := poolAccount(tx, p.AccountID); ok {
			v.OwnerType = acc.OwnerType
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

// poolAccount is the account whose app starts the runs of a pool. Pools use
// accounts for runners only; those of the repository integration are for the
// jobs CI-Plane runs.
func poolAccount(tx *store.Tx, id int64) (model.Account, bool) {
	if id == 0 {
		return model.Account{}, false
	}
	a, err := tx.RunnerAccount(id)
	return a, err == nil
}

// poolRepoView is a repository a pool can use, with the account for runners
// whose app starts the runs in it.
type poolRepoView struct {
	AccountID int64  `json:"accountId"`
	Owner     string `json:"owner"` // of the app
	FullName  string `json:"fullName"`
	Private   bool   `json:"private"`
	// OwnerType of the app's account, "User" or "Organization", and whether
	// a token that reads the billing of the personal account is stored.
	OwnerType     string `json:"ownerType"`
	HasUsageToken bool   `json:"hasUsageToken"`
}

// poolRepos are the repositories pools can use: those of the accounts for
// runners, never those of the repository integration.
func (s *Server) poolRepos(tx *store.Tx) ([]poolRepoView, error) {
	out := []poolRepoView{}
	accs, err := tx.RunnerAccounts()
	if err != nil {
		return nil, err
	}
	for _, a := range accs {
		repos, err := tx.RunnerRepos(a.ID)
		if err != nil {
			return nil, err
		}
		token := s.hasUsageToken(tx, a.ID)
		for _, p := range repos {
			out = append(out, poolRepoView{AccountID: a.ID, Owner: a.Owner, FullName: p.FullName, Private: p.Private, OwnerType: a.OwnerType, HasUsageToken: token})
		}
	}
	return out, nil
}

func (s *Server) listPools(w http.ResponseWriter, r *http.Request) {
	var resp struct {
		PublicURL   string           `json:"publicUrl"` // empty: machines could not reach CI-Plane
		Providers   []provider.About `json:"providers"`
		Connections []connectionView `json:"connections"`
		Repos       []poolRepoView   `json:"repos"` // repositories pools can use
		Pools       []poolView       `json:"pools"`
	}
	resp.PublicURL, resp.Providers = s.publicURL(), s.d.Providers.Kinds()
	if resp.Providers == nil {
		resp.Providers = []provider.About{}
	}
	err := s.d.Store.View(func(tx *store.Tx) error {
		var err error
		if resp.Pools, err = s.poolViews(tx, time.Now().UnixMilli()); err != nil {
			return err
		}
		if resp.Connections, err = connectionViews(tx); err != nil {
			return err
		}
		resp.Repos, err = s.poolRepos(tx)
		return err
	})
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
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
		if active = activeOn(runners, p); active > 0 {
			return nil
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

// checkPool asks the provider whether a pool would work.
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
	pr := s.d.Providers.Of(p.Kind)
	if pr == nil {
		writeError(w, http.StatusServiceUnavailable, "The provider of this pool is not available in this mode.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	c := pr.Check(ctx, p)
	if p.UsesBilling() && p.Usage.Error != "" {
		c.Problems = append(c.Problems, "CI-Plane cannot read the usage of "+p.Name+" from "+s.d.Providers.About(p.Kind).Counter+", on which its budget rests: "+p.Usage.Error)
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
