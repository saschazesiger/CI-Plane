package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/saschazesiger/CI-Plane/internal/model"
)

// Earlier versions kept the settings of CircleCI and of Depot in columns of
// their own, their accounts as lists in kv, and "no limit" as a budget of 0
// minutes. migrateProviders turns all of it into what every provider has:
// connections, and a plan and a config per pool. It runs once, in one
// transaction, and leaves the old columns as they were.
func migrateProviders(t *Tx) error {
	const done = "migrated.providers"
	if _, err := t.Get(done); !errors.Is(err, ErrNotFound) {
		return err
	}
	ids, err := migrateConnections(t)
	if err != nil {
		return err
	}
	type old struct {
		id            int64
		enterprise    string
		runLimit      int
		circle, depot string
		budgetKind    string
		budgetMin     int
	}
	rows, err := t.q.Query(`SELECT id, enterprise, run_limit_min, circleci, depot, budget_kind, budget_min FROM pools`)
	if err != nil {
		return err
	}
	var pools []old
	for rows.Next() {
		var p old
		if err := rows.Scan(&p.id, &p.enterprise, &p.runLimit, &p.circle, &p.depot, &p.budgetKind, &p.budgetMin); err != nil {
			rows.Close()
			return err
		}
		pools = append(pools, p)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, p := range pools {
		config, plan, connection := map[string]string{}, "", int64(0)
		set := func(key, value string) {
			if value != "" {
				config[key] = value
			}
		}
		set("enterprise", p.enterprise)
		switch {
		case p.circle != "":
			var c struct {
				Project, DefinitionID, Branch, OrgID, ProjectID string
				AccountID                                       int64
			}
			if err := json.Unmarshal([]byte(p.circle), &c); err != nil {
				return fmt.Errorf("the project of pool %d: %w", p.id, err)
			}
			set("project", c.Project)
			set("definitionId", c.DefinitionID)
			set("branch", c.Branch)
			set("orgId", c.OrgID)
			set("projectId", c.ProjectID)
			if connection, err = ids.circleOf(t, p.id, c.AccountID, c.Project); err != nil {
				return err
			}
			// The plan with the longest job that covers the one it had; 0 was
			// "as long as it likes".
			switch {
			case p.runLimit > 180 || p.runLimit == 0:
				plan = "scale"
			case p.runLimit > 60:
				plan = "performance"
			default:
				plan = "free"
			}
		case p.depot != "":
			var d struct {
				AccountID int64
				Plan      string
			}
			if err := json.Unmarshal([]byte(p.depot), &d); err != nil {
				return fmt.Errorf("the organisation of pool %d: %w", p.id, err)
			}
			connection, plan = ids.depot[d.AccountID], d.Plan
		}
		if p.budgetKind == "" {
			p.budgetKind = model.BudgetMinutes
		}
		if p.budgetKind == model.BudgetMinutes && p.budgetMin == 0 {
			p.budgetKind = model.BudgetNone
		}
		// What was read stays: it is of the same pool.
		if _, err := t.q.Exec(`UPDATE pools SET connection_id=?, plan=?, config=?, budget_kind=? WHERE id=?`,
			connection, plan, configText(config), p.budgetKind, p.id); err != nil {
			return err
		}
	}
	// A runner on Depot notes whose token created its sandbox.
	keys, err := t.Keys("depot:runner:")
	if err != nil {
		return err
	}
	for _, k := range keys {
		var v map[string]any
		if err := t.GetJSON(k, &v); err != nil {
			return err
		}
		account, _ := v["accountId"].(float64)
		delete(v, "accountId")
		v["connectionId"] = ids.depot[int64(account)]
		if err := t.SetJSON(k, v); err != nil {
			return err
		}
	}
	return t.Set(done, []byte("1"))
}

// oldIDs are the connections that the accounts of earlier versions became,
// by the old ids.
type oldIDs struct {
	circle, depot map[int64]int64
	accounts      []model.Connection // of CircleCI, oldest first
}

func migrateConnections(t *Tx) (oldIDs, error) {
	ids := oldIDs{circle: map[int64]int64{}, depot: map[int64]int64{}}
	list := func(key string, out any) error {
		b, err := t.Get(key)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		return json.Unmarshal(b, out)
	}
	var circle []struct {
		ID    int64
		Login string
		Orgs  []string
	}
	if err := list("circleci.accounts", &circle); err != nil {
		return ids, fmt.Errorf("the accounts of CircleCI: %w", err)
	}
	for _, a := range circle {
		c, err := migrateConnection(t, model.Connection{Kind: "circleci", ExternalID: a.Login, Name: a.Login, Scopes: a.Orgs},
			fmt.Sprintf("circleci:account:%d:token", a.ID))
		if err != nil {
			return ids, err
		}
		ids.circle[a.ID], ids.accounts = c.ID, append(ids.accounts, c)
	}
	// The one account of CircleCI there was before the list.
	if _, err := t.Get("secret:circleci:account:token"); err == nil {
		login, _ := t.Get("circleci.account")
		c, err := migrateConnection(t, model.Connection{Kind: "circleci", ExternalID: string(login), Name: string(login)}, "circleci:account:token")
		if err != nil {
			return ids, err
		}
		ids.accounts = append(ids.accounts, c)
		if err := t.Delete("circleci.account"); err != nil {
			return ids, err
		}
	}
	var depot []struct {
		ID          int64
		OrgID, Name string
	}
	if err := list("depot.accounts", &depot); err != nil {
		return ids, fmt.Errorf("the organisations on Depot: %w", err)
	}
	for _, a := range depot {
		c, err := migrateConnection(t, model.Connection{Kind: "depot", ExternalID: a.OrgID, Name: a.Name}, fmt.Sprintf("depot:account:%d:token", a.ID))
		if err != nil {
			return ids, err
		}
		ids.depot[a.ID] = c.ID
	}
	for _, key := range []string{"circleci.accounts", "depot.accounts"} {
		if err := t.Delete(key); err != nil {
			return ids, err
		}
	}
	return ids, nil
}

// migrateConnection stores a connection and moves its token there. A sealed
// secret does not depend on its name, so it moves as it is.
func migrateConnection(t *Tx, c model.Connection, token string) (model.Connection, error) {
	if c.ExternalID == "" {
		c.ExternalID = model.UnknownOwner + token
	}
	if c.Name == "" {
		c.Name = c.ExternalID
	}
	// The same one twice: the later token holds.
	if have, err := t.ConnectionTo(c.Kind, c.ExternalID); err == nil {
		c.ID, c.CreatedAt = have.ID, have.CreatedAt
	}
	c, err := t.SaveConnection(c)
	if err != nil {
		return c, err
	}
	sealed, err := t.Get("secret:" + token)
	if errors.Is(err, ErrNotFound) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	if err := t.Set(fmt.Sprintf("secret:connection:%d:token", c.ID), sealed); err != nil {
		return c, err
	}
	return c, t.Delete("secret:" + token)
}

// circleOf is the connection of a pool on CircleCI: the one of a token of
// its own, that of the account it named, or the one CI-Plane used because
// it sees the organisation of the project, else the first.
func (ids oldIDs) circleOf(t *Tx, pool, account int64, project string) (int64, error) {
	own := fmt.Sprintf("circleci:pool:%d:token", pool)
	sealed, err := t.Get("secret:" + own)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return 0, err
	}
	if err == nil {
		// The same sealed token as an account's: it was copied there.
		for _, c := range ids.accounts {
			if b, err := t.Get(fmt.Sprintf("secret:connection:%d:token", c.ID)); err == nil && bytes.Equal(b, sealed) {
				return c.ID, t.Delete("secret:" + own)
			}
		}
		c, err := migrateConnection(t, model.Connection{Kind: "circleci", Name: fmt.Sprintf("Token of the pool %d", pool)}, own)
		return c.ID, err
	}
	if account != 0 {
		return ids.circle[account], nil
	}
	owner := ""
	if parts := strings.Split(project, "/"); len(parts) > 2 {
		owner = parts[1]
	}
	for _, c := range ids.accounts {
		if c.Sees(owner) {
			return c.ID, nil
		}
	}
	if len(ids.accounts) > 0 {
		return ids.accounts[0].ID, nil
	}
	return 0, nil
}
