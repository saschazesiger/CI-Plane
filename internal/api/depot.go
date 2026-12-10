package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/saschazesiger/CI-Plane/internal/model"
	"github.com/saschazesiger/CI-Plane/internal/store"
)

// Depot runs the runners of the pools of kind model.PoolDepot in sandboxes
// of Depot.
type Depot interface {
	// Check says what keeps a pool from working.
	Check(ctx context.Context, pool model.Pool) RelayCheck
	// Org checks an API token and returns the organisation on Depot it
	// belongs to (OrgID, Name); its error says what to do.
	Org(ctx context.Context, token string) (DepotAccount, error)
}

// DepotAccount is an organisation on Depot: its API token, kept sealed as
// DepotTokenName(ID), starts the sandboxes of pools.
type DepotAccount struct {
	ID    int64  `json:"id"`
	OrgID string `json:"orgId"`
	Name  string `json:"name"`
}

// depotAccountsKey keeps the organisations on Depot, without their tokens.
const depotAccountsKey = "depot.accounts"

// DepotTokenName is the name of the secret with the token of an organisation
// on Depot.
func DepotTokenName(id int64) string { return "depot:account:" + strconv.FormatInt(id, 10) + ":token" }

// DepotAccounts reads the organisations on Depot, oldest first.
func DepotAccounts(tx *store.Tx) ([]DepotAccount, error) {
	out := []DepotAccount{}
	b, err := tx.Get(depotAccountsKey)
	if errors.Is(err, store.ErrNotFound) {
		return out, nil
	}
	if err == nil {
		err = json.Unmarshal(b, &out)
	}
	return out, err
}

func saveDepotAccounts(tx *store.Tx, list []DepotAccount) error {
	b, err := json.Marshal(list)
	if err != nil {
		return err
	}
	return tx.Set(depotAccountsKey, b)
}

// depotAccounts reads the organisations on Depot; none where no tokens can
// be kept.
func (s *Server) depotAccounts(tx *store.Tx) ([]DepotAccount, error) {
	if s.d.Box == nil {
		return []DepotAccount{}, nil
	}
	return DepotAccounts(tx)
}

func depotAccountByID(list []DepotAccount, id int64) (DepotAccount, bool) {
	for _, a := range list {
		if a.ID == id {
			return a, true
		}
	}
	return DepotAccount{}, false
}

// saveDepotAccount stores an organisation on Depot with its token: a new
// one, or the same again with a new token. It returns its id.
func (s *Server) saveDepotAccount(tx *store.Tx, token string, org DepotAccount) (int64, error) {
	list, err := DepotAccounts(tx)
	if err != nil {
		return 0, err
	}
	next := int64(1)
	found := false
	for i, a := range list {
		next = max(next, a.ID+1)
		if a.OrgID == org.OrgID {
			org.ID, found = a.ID, true
			list[i] = org
		}
	}
	if !found {
		org.ID = next
		list = append(list, org)
	}
	if err := s.d.Box.Put(tx, DepotTokenName(org.ID), []byte(token)); err != nil {
		return 0, err
	}
	return org.ID, saveDepotAccounts(tx, list)
}

// checkDepotToken asks Depot which organisation a token belongs to. msg says
// what is wrong with the token, for its field; err is any other failure.
func (s *Server) checkDepotToken(ctx context.Context, token string) (org DepotAccount, msg string, err error) {
	if len(token) < minTokenLen || len(token) > maxTokenLen || strings.ContainsAny(token, " \t\r\n") {
		return org, "This does not look like an API token of Depot. Copy it again from Settings, API Tokens of the organisation on Depot.", nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	org, err = s.d.Depot.Org(ctx, token)
	var fe FieldError
	if errors.As(err, &fe) {
		return org, strings.TrimRight(fe.Message, ".") + ".", nil
	}
	return org, "", err
}

// addDepotAccount checks a token of Depot and keeps it as an organisation.
func (s *Server) addDepotAccount(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Token string `json:"token"`
	}
	if !decode(w, r, &req) {
		return
	}
	if s.d.Depot == nil || s.d.Box == nil {
		writeError(w, http.StatusServiceUnavailable, "Pools on Depot are not available in this mode.")
		return
	}
	token := strings.TrimSpace(req.Token)
	org, msg, err := s.checkDepotToken(r.Context(), token)
	switch {
	case msg != "":
		writeJSON(w, http.StatusBadRequest, apiError{Error: msg, Fields: map[string]string{"token": msg}})
		return
	case err != nil:
		writeError(w, http.StatusBadGateway, upperFirst(strings.TrimRight(err.Error(), "."))+".")
		return
	}
	if err := s.d.Store.Tx(func(tx *store.Tx) error {
		var err error
		org.ID, err = s.saveDepotAccount(tx, token, org)
		return err
	}); err != nil {
		s.fail(w, err)
		return
	}
	s.changedWorkers()
	writeJSON(w, http.StatusOK, map[string]any{"account": org})
}

// removeDepotAccount forgets an organisation on Depot, unless a pool starts
// its sandboxes there.
func (s *Server) removeDepotAccount(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var using []string
	found := false
	err := s.d.Store.Tx(func(tx *store.Tx) error {
		list, err := s.depotAccounts(tx)
		if err != nil {
			return err
		}
		keep := []DepotAccount{}
		for _, a := range list {
			if a.ID != id {
				keep = append(keep, a)
			}
		}
		if found = len(keep) < len(list); !found {
			return nil
		}
		pools, err := tx.Pools()
		if err != nil {
			return err
		}
		for _, p := range pools {
			if p.IsDepot() && p.Depot.AccountID == id {
				using = append(using, p.Name)
			}
		}
		if len(using) > 0 {
			return nil
		}
		if err := s.d.Box.Drop(tx, DepotTokenName(id)); err != nil {
			return err
		}
		return saveDepotAccounts(tx, keep)
	})
	switch {
	case err != nil:
		s.fail(w, err)
		return
	case !found:
		writeError(w, http.StatusNotFound, "This organisation on Depot is not connected any more.")
		return
	case len(using) > 0:
		writeError(w, http.StatusConflict, fmt.Sprintf("Pools start their runners there: %s. Remove them first, or choose another organisation for them.", strings.Join(using, ", ")))
		return
	}
	s.changedWorkers()
	writeJSON(w, http.StatusOK, map[string]any{})
}

// depotLookup is what Depot said about the token entered in a pool before
// the pool is saved.
type depotLookup struct {
	token string
	org   DepotAccount
	err   string // what is wrong with the token
}

// lookupDepot checks the new token of a pool on Depot, if one was entered.
// It runs before the pool is stored: nothing waits for Depot inside a
// transaction.
func (s *Server) lookupDepot(ctx context.Context, id int64, req poolReq) depotLookup {
	var out depotLookup
	if req.DepotToken == nil {
		return out
	}
	out.token = strings.TrimSpace(*req.DepotToken)
	p := newPool()
	if id != 0 {
		_ = s.d.Store.View(func(tx *store.Tx) error {
			cur, err := tx.Pool(id)
			if err == nil {
				p = cur
			}
			return err
		})
	}
	req.apply(&p)
	if !p.IsDepot() || out.token == "" || s.d.Depot == nil {
		out.token = ""
		return out
	}
	if s.d.Box == nil {
		out.err = "This mode cannot keep tokens."
		return out
	}
	org, msg, err := s.checkDepotToken(ctx, out.token)
	out.org, out.err = org, msg
	if err != nil {
		out.err = upperFirst(strings.TrimRight(err.Error(), ".")) + "."
	}
	return out
}

// checkDepotPool checks the fields of a pool on Depot.
func checkDepotPool(tx *store.Tx, p model.Pool, errs map[string]string) error {
	list, err := DepotAccounts(tx)
	if err != nil {
		return err
	}
	if _, ok := depotAccountByID(list, p.Depot.AccountID); !ok {
		errs["depotToken"] = "Enter an API token of your organisation on Depot, from its Settings, API Tokens. CI-Plane starts the sandboxes with it."
		if p.Depot.AccountID != 0 {
			errs["depotAccountId"] = "This organisation on Depot is not connected any more. Choose another one, or enter its token."
		}
	}
	if !model.ValidDepotPlan(p.Depot.Plan) {
		errs["depotPlan"] = "Choose the plan of the organisation on Depot: it decides how many sandbox minutes are included."
	}
	const sizes = "Enter a size of Depot's sandboxes as CPUs x GB of memory, like 2x8, 4x16 or 4x16-arm: an even number of 2 to 64 CPUs, with up to 4 GB for each"
	if _, ok := model.ParseDepotMachine(p.Standard); !ok {
		errs["standard"] = sizes + "."
	}
	if _, ok := model.ParseDepotMachine(p.Large); !ok && p.Large != "" {
		errs["large"] = sizes + ", or leave it empty if large jobs should not go here."
	}
	switch b := p.Budget(); {
	case b == model.BudgetMinutes:
	case b != model.BudgetFree && b != model.BudgetDollars:
		errs["budgetKind"] = "A pool on Depot is limited by runner minutes, by the minutes of the plan, or by US dollars beyond them."
	case p.Depot.Plan == model.DepotBusiness:
		errs["budgetKind"] = "The Business plan has minutes and prices of its own, which CI-Plane does not know. Limit this pool by runner minutes."
	}
	return nil
}
