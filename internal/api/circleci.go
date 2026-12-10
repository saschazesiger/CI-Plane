package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/saschazesiger/CI-Plane/internal/model"
	"github.com/saschazesiger/CI-Plane/internal/store"
)

// circleAccounts reads the accounts of CircleCI; none where no tokens can
// be kept.
func (s *Server) circleAccounts(tx *store.Tx) ([]CircleAccount, error) {
	if s.d.Box == nil {
		return []CircleAccount{}, nil
	}
	return CircleAccounts(tx)
}

// saveCircleAccount stores an account of CircleCI with its token: a new one,
// or the one of the same person again, with a new token. It returns its id.
func (s *Server) saveCircleAccount(tx *store.Tx, token string, who CircleAccount) (int64, error) {
	list, err := CircleAccounts(tx)
	if err != nil {
		return 0, err
	}
	id := int64(0)
	next := int64(1)
	for i, a := range list {
		next = max(next, a.ID+1)
		if strings.EqualFold(a.Login, who.Login) && who.Login != "" {
			id = a.ID
			list[i].Login, list[i].Orgs = who.Login, who.Orgs
		}
	}
	if id == 0 {
		id = next
		list = append(list, CircleAccount{ID: id, Login: who.Login, Orgs: who.Orgs})
	}
	if err := s.d.Box.Put(tx, CircleCIAccountTokenName(id), []byte(token)); err != nil {
		return 0, err
	}
	return id, SaveCircleAccounts(tx, list)
}

// addCircleAccount checks a token of CircleCI and keeps it as an account:
// a person's token, with the organisations it sees.
func (s *Server) addCircleAccount(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Token string `json:"token"`
	}
	if !decode(w, r, &req) {
		return
	}
	token := strings.TrimSpace(req.Token)
	switch {
	case s.d.CircleCI == nil || s.d.Box == nil:
		writeError(w, http.StatusServiceUnavailable, "Pools on CircleCI are not available in this mode.")
		return
	case len(token) < minTokenLen || len(token) > maxTokenLen || strings.ContainsAny(token, " \t\r\n"):
		writeJSON(w, http.StatusBadRequest, apiError{Error: "This does not look like an API token of CircleCI.",
			Fields: map[string]string{"token": "Copy it again from User Settings, Personal API Tokens on CircleCI."}})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	who, err := s.d.CircleCI.Me(ctx, token)
	if err != nil {
		var fe FieldError
		if errors.As(err, &fe) {
			writeJSON(w, http.StatusBadRequest, apiError{Error: fe.Message + ".", Fields: map[string]string{"token": fe.Message + "."}})
			return
		}
		writeError(w, http.StatusBadGateway, upperFirst(err.Error())+".")
		return
	}
	var id int64
	if err := s.d.Store.Tx(func(tx *store.Tx) error {
		var err error
		id, err = s.saveCircleAccount(tx, token, who)
		return err
	}); err != nil {
		s.fail(w, err)
		return
	}
	s.changedWorkers()
	who.ID = id
	writeJSON(w, http.StatusOK, map[string]any{"account": who})
}

// removeCircleAccount forgets an account of CircleCI, unless a pool on
// CircleCI starts its pipelines with it.
func (s *Server) removeCircleAccount(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var using []string
	found := false
	err := s.d.Store.Tx(func(tx *store.Tx) error {
		list, err := s.circleAccounts(tx)
		if err != nil {
			return err
		}
		pools, err := tx.Pools()
		if err != nil {
			return err
		}
		keep := []CircleAccount{}
		for _, a := range list {
			if a.ID == id {
				found = true
				continue
			}
			keep = append(keep, a)
		}
		if !found {
			return nil
		}
		for _, p := range pools {
			if !p.IsCircleCI() || s.hasCircleToken(tx, p.ID) {
				continue
			}
			if a, ok := CircleAccountFor(list, p.CircleCI.AccountID, p.CircleCI.Project); ok && a.ID == id {
				using = append(using, p.Name)
			}
		}
		if len(using) > 0 {
			return nil
		}
		if err := s.d.Box.Drop(tx, CircleCIAccountTokenName(id)); err != nil {
			return err
		}
		return SaveCircleAccounts(tx, keep)
	})
	switch {
	case err != nil:
		s.fail(w, err)
		return
	case !found:
		writeError(w, http.StatusNotFound, "This account of CircleCI is not connected any more.")
		return
	case len(using) > 0:
		writeError(w, http.StatusConflict, fmt.Sprintf("The pools %s start their pipelines with this account. Choose another account for them, or remove them, first.", strings.Join(using, ", ")))
		return
	}
	s.changedWorkers()
	writeJSON(w, http.StatusOK, map[string]any{})
}

// poolDefaults fills in what a new pool was given no value for: a name, the
// machines, the budget and, on CircleCI, the plan. So a pool needs nothing
// but its kind and its repository.
func poolDefaults(tx *store.Tx, p *model.Pool, q poolReq) error {
	if q.Kind == nil {
		return nil
	}
	pre := poolPreset{}
	for _, x := range poolPresets {
		if x.Kind == p.Kind {
			pre = x
		}
	}
	if q.Standard == nil && p.Standard == "" {
		p.Standard = pre.Standard
	}
	if q.Large == nil && p.Large == "" {
		p.Large = pre.Large
	}
	a, known := poolAccount(tx, p.AccountID)
	if q.BudgetKind == nil {
		switch {
		case p.IsCircleCI():
			p.BudgetKind, p.BudgetCredits = model.BudgetCredits, 30000
		case p.IsDepot() && p.Depot.Plan != model.DepotBusiness:
			p.BudgetKind = model.BudgetFree
		case p.Kind == model.PoolGitHub && known && a.IsOrg():
			// The minutes of the plan only: never a bill nobody wanted.
			p.BudgetKind = model.BudgetFree
		}
	}
	if p.IsCircleCI() && q.RunLimitMin == nil && p.RunLimitMin == 0 {
		p.RunLimitMin = 60 // CircleCI's Free plan
	}
	if p.IsDepot() && q.DepotPlan == nil && p.Depot.Plan == "" {
		p.Depot.Plan = model.DepotDeveloper // the one with the fewest minutes
	}
	if p.IsDepot() && q.DepotAccountID == nil && p.Depot.AccountID == 0 {
		// The only organisation there is.
		if list, err := DepotAccounts(tx); err != nil {
			return err
		} else if len(list) == 1 {
			p.Depot.AccountID = list[0].ID
		}
	}
	if q.Name != nil && strings.TrimSpace(*q.Name) != "" {
		return nil
	}
	base := pre.Name
	if base == "" {
		base = "Pool"
	}
	if owner, _, ok := strings.Cut(p.Repo, "/"); ok && owner != "" {
		base += " (" + owner + ")"
	}
	pools, err := tx.Pools()
	if err != nil {
		return err
	}
	workers, err := tx.Workers()
	if err != nil {
		return err
	}
	taken := map[string]bool{}
	for _, o := range pools {
		taken[strings.ToLower(o.Name)] = true
	}
	for _, o := range workers {
		taken[strings.ToLower(o.Name)] = true
	}
	p.Name = base
	for i := 2; taken[strings.ToLower(p.Name)]; i++ {
		p.Name = fmt.Sprintf("%s %d", base, i)
	}
	if len(p.Name) > 40 {
		p.Name = p.Name[:40]
	}
	return nil
}
