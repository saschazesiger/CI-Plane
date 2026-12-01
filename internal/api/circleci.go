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

// circleAccount is the connected account of CircleCI: the pools on CircleCI
// set up projects and start pipelines with its token.
type circleAccount struct {
	Connected bool   `json:"connected"`
	Login     string `json:"login"`
}

func (s *Server) circleAccount(tx *store.Tx) circleAccount {
	var a circleAccount
	if s.d.Box == nil {
		return a
	}
	if b, err := s.d.Box.Get(tx, CircleCIAccountName); err == nil && len(b) > 0 {
		a.Connected = true
		if l, err := tx.Get(CircleCIAccountKey); err == nil {
			a.Login = string(l)
		}
	}
	return a
}

// saveCircleAccount stores the token of the CircleCI account, and the login
// it belongs to.
func (s *Server) saveCircleAccount(tx *store.Tx, token, login string) error {
	if err := s.d.Box.Put(tx, CircleCIAccountName, []byte(token)); err != nil {
		return err
	}
	return tx.Set(CircleCIAccountKey, []byte(login))
}

// connectCircle checks a token of CircleCI and keeps it as the account's.
func (s *Server) connectCircle(w http.ResponseWriter, r *http.Request) {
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
	login, err := s.d.CircleCI.Me(ctx, token)
	if err != nil {
		var fe FieldError
		if errors.As(err, &fe) {
			writeJSON(w, http.StatusBadRequest, apiError{Error: fe.Message + ".", Fields: map[string]string{"token": fe.Message + "."}})
			return
		}
		writeError(w, http.StatusBadGateway, upperFirst(err.Error())+".")
		return
	}
	if err := s.d.Store.Tx(func(tx *store.Tx) error { return s.saveCircleAccount(tx, token, login) }); err != nil {
		s.fail(w, err)
		return
	}
	s.changedWorkers()
	writeJSON(w, http.StatusOK, circleAccount{Connected: true, Login: login})
}

// disconnectCircle forgets the token of the CircleCI account, unless a pool
// on CircleCI still needs it.
func (s *Server) disconnectCircle(w http.ResponseWriter, r *http.Request) {
	if s.d.Box == nil {
		writeJSON(w, http.StatusOK, circleAccount{})
		return
	}
	var using []string
	err := s.d.Store.Tx(func(tx *store.Tx) error {
		pools, err := tx.Pools()
		if err != nil {
			return err
		}
		for _, p := range pools {
			if p.IsCircleCI() && !s.hasCircleToken(tx, p.ID) {
				using = append(using, p.Name)
			}
		}
		if len(using) > 0 {
			return nil
		}
		if err := s.d.Box.Drop(tx, CircleCIAccountName); err != nil {
			return err
		}
		return tx.Delete(CircleCIAccountKey)
	})
	switch {
	case err != nil:
		s.fail(w, err)
		return
	case len(using) > 0:
		writeError(w, http.StatusConflict, fmt.Sprintf("The pools %s use CircleCI. Remove them first.", strings.Join(using, ", ")))
		return
	}
	s.changedWorkers()
	writeJSON(w, http.StatusOK, circleAccount{})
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
		case p.Kind == model.PoolGitHub && known && a.IsOrg():
			// The minutes of the plan only: never a bill nobody wanted.
			p.BudgetKind = model.BudgetFree
		}
	}
	if p.IsCircleCI() && q.RunLimitMin == nil && p.RunLimitMin == 0 {
		p.RunLimitMin = 60 // CircleCI's Free plan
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
