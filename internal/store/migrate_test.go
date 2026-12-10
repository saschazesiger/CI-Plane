package store

import (
	"fmt"
	"reflect"
	"testing"

	"github.com/saschazesiger/CI-Plane/internal/model"
)

func TestPoolRoundTrip(t *testing.T) {
	st := open(t, "")
	want := model.Pool{Name: "Pool", Kind: "circleci", AccountID: 7, Repo: "acme/relay", ConnectionID: 3, Plan: "scale", Config: map[string]string{"project": "gh/acme/relay"},
		Tier: 2, Position: 1, Enabled: true, AfterSec: 60, Max: 3, Standard: "large", Large: "xlarge", BudgetKind: model.BudgetCredits, BudgetMin: 1, BudgetUSD: 2, BudgetCredits: 3,
		Month: "2026-12", UsedSec: 4, Fails: 5, PausedUntil: 6, PauseReason: "x", CreatedAt: 8, Usage: model.PoolUsage{Month: "2026-12", At: 9, Credits: 10}}
	check := func() {
		t.Helper()
		_ = st.View(func(tx *Tx) error {
			got, err := tx.Pool(want.ID)
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("got %+v %v", got, err)
			}
			return nil
		})
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(st.Tx(func(tx *Tx) error {
		p, err := tx.AddPool(want)
		want.ID = p.ID
		return err
	}))
	check()
	want.Config, want.Plan, want.Usage, want.Enabled = nil, "free", model.PoolUsage{}, false
	must(st.Tx(func(tx *Tx) error { return tx.SavePool(want) }))
	check()
}

func TestConnections(t *testing.T) {
	st := open(t, "")
	err := st.Tx(func(tx *Tx) error {
		c, err := tx.SaveConnection(model.Connection{Kind: "depot", ExternalID: "o1", Name: "Acme"})
		if err != nil {
			return err
		}
		if _, err := tx.SaveConnection(model.Connection{Kind: "circleci", ExternalID: "jane", Name: "jane", Scopes: []string{"gh/jane", "gh/acme"}}); err != nil {
			return err
		}
		c.Name = "Acme Inc"
		if _, err := tx.SaveConnection(c); err != nil {
			return err
		}
		if got, err := tx.ConnectionTo("depot", "o1"); err != nil || got.ID != c.ID || got.Name != "Acme Inc" || got.CreatedAt == 0 {
			t.Errorf("found: %+v %v", got, err)
		}
		if _, err := tx.ConnectionTo("circleci", "o1"); err != ErrNotFound {
			t.Errorf("of another kind: %v", err)
		}
		list, err := tx.Connections()
		if len(list) != 2 || !list[1].Sees("ACME") || list[1].Sees("") || list[0].Sees("acme") {
			t.Errorf("list: %+v", list)
		}
		if err := tx.DeleteConnection(c.ID); err != nil {
			return err
		}
		if _, err := tx.Connection(c.ID); err != ErrNotFound {
			t.Errorf("deleted: %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// A database of the version that kept CircleCI and Depot apart: everything
// its pools need to go on is where every provider has it now.
func TestDatabaseWithoutConnectionsIsMovedOn(t *testing.T) {
	dir := t.TempDir()
	st := open(t, dir)
	err := st.Tx(func(tx *Tx) error {
		for k, v := range map[string]string{
			"circleci.accounts": `[{"id":1,"login":"jane","orgs":["gh/jane"]},{"id":4,"login":"joe","orgs":["gh/acme"]}]`,
			"depot.accounts":    `[{"id":1,"orgId":"o1","name":""}]`,
			// What is sealed does not matter here: it moves as it is.
			"secret:circleci:account:1:token": "sealed-jane",
			"secret:circleci:account:4:token": "sealed-joe",
			"secret:depot:account:1:token":    "sealed-depot",
			"secret:circleci:pool:2:token":    "sealed-jane", // of its own, but the same
			"secret:circleci:pool:3:token":    "sealed-own",
			"depot:runner:ci-plane-x-1":       `{"at":5,"accountId":1,"sandboxId":"sb","started":true}`,
		} {
			if err := tx.Set(k, []byte(v)); err != nil {
				return err
			}
		}
		for _, q := range []string{
			`DELETE FROM kv WHERE key='migrated.providers'`,
			`INSERT INTO pools(id,name,kind,account_id,repo,enterprise,budget_kind,created_at) VALUES(1,'GitHub','github',7,'acme/relay','acme-inc','github',1)`,
			`INSERT INTO pools(id,name,kind,account_id,repo,run_limit_min,circleci,budget_kind,budget_credits,usage,created_at) VALUES(2,'Own, known','circleci',7,'acme/circle',60,
			  '{"project":"gh/acme/circle","definitionId":"","branch":"","orgId":"O","projectId":"P","accountId":0}','credits',30000,'{"month":"2026-12","at":9,"credits":5}',1)`,
			`INSERT INTO pools(id,name,kind,run_limit_min,circleci,budget_min,created_at) VALUES(3,'Own','circleci',300,
			  '{"project":"circleci/O/P","definitionId":"D","branch":"main","orgId":"O","projectId":"P","accountId":0}',500,1)`,
			`INSERT INTO pools(id,name,kind,run_limit_min,circleci,created_at) VALUES(4,'Automatic','circleci',0,'{"project":"gh/Acme/x","accountId":0}',1)`,
			`INSERT INTO pools(id,name,kind,run_limit_min,circleci,created_at) VALUES(5,'Chosen','circleci',120,'{"project":"gh/acme/x","accountId":1}',1)`,
			`INSERT INTO pools(id,name,kind,depot,budget_kind,budget_usd,created_at) VALUES(6,'Depot','depot','{"accountId":1,"plan":"startup"}','dollars',200,1)`,
			`INSERT INTO pools(id,name,kind,repo,budget_kind,budget_min,created_at) VALUES(7,'Blacksmith','blacksmith','acme/relay','minutes',0,1)`,
		} {
			if _, err := tx.q.Exec(q); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	st.Close()

	for range 2 { // a second start changes nothing more
		st = open(t, dir)
		_ = st.View(func(tx *Tx) error {
			to := func(kind, external, name, sealed string) int64 {
				t.Helper()
				c, err := tx.ConnectionTo(kind, external)
				if err != nil || c.Name != name {
					t.Fatalf("%s %s: %+v %v", kind, external, c, err)
				}
				if b, err := tx.Get(fmt.Sprintf("secret:connection:%d:token", c.ID)); err != nil || string(b) != sealed {
					t.Fatalf("token of %s: %q %v", external, b, err)
				}
				return c.ID
			}
			jane, joe, depot := to("circleci", "jane", "jane", "sealed-jane"), to("circleci", "joe", "joe", "sealed-joe"), to("depot", "o1", "o1", "sealed-depot")
			own := to("circleci", model.UnknownOwner+"circleci:pool:3:token", "Token of the pool 3", "sealed-own")
			if list, _ := tx.Connections(); len(list) != 4 {
				t.Errorf("connections: %+v", list)
			}
			pools, err := tx.Pools()
			if err != nil || len(pools) != 7 {
				t.Fatalf("pools: %+v %v", pools, err)
			}
			for _, p := range pools {
				type pool struct {
					connection int64
					plan       string
					config     map[string]string
					budget     string
				}
				want := map[int64]pool{
					1: {0, "", map[string]string{"enterprise": "acme-inc"}, "github"},
					2: {jane, "free", map[string]string{"project": "gh/acme/circle", "orgId": "O", "projectId": "P"}, "credits"},
					3: {own, "scale", map[string]string{"project": "circleci/O/P", "definitionId": "D", "branch": "main", "orgId": "O", "projectId": "P"}, "minutes"},
					4: {joe, "scale", map[string]string{"project": "gh/Acme/x"}, "none"},
					5: {jane, "performance", map[string]string{"project": "gh/acme/x"}, "none"},
					6: {depot, "startup", nil, "dollars"},
					7: {0, "", nil, "none"},
				}[p.ID]
				if got := (pool{p.ConnectionID, p.Plan, p.Config, p.BudgetKind}); !reflect.DeepEqual(got, want) {
					t.Errorf("pool %d: %+v, want %+v", p.ID, got, want)
				}
				if p.ID == 2 && (p.Usage.Credits != 5 || p.BudgetCredits != 30000) || p.ID == 6 && p.BudgetUSD != 200 {
					t.Errorf("pool %d lost something: %+v", p.ID, p)
				}
			}
			var run map[string]any
			if err := tx.GetJSON("depot:runner:ci-plane-x-1", &run); err != nil || run["connectionId"] != float64(depot) || run["sandboxId"] != "sb" || run["accountId"] != nil {
				t.Errorf("runner on Depot: %v %v", run, err)
			}
			for _, prefix := range []string{"secret:circleci:", "secret:depot:", "circleci.accounts", "depot.accounts"} {
				if keys, _ := tx.Keys(prefix); len(keys) != 0 {
					t.Errorf("left behind: %v", keys)
				}
			}
			return nil
		})
		st.Close()
	}
}

// The oldest version with CircleCI had one account, without a list.
func TestOneAccountOfCircleCIIsMovedOn(t *testing.T) {
	st := open(t, "")
	err := st.Tx(func(tx *Tx) error {
		for k, v := range map[string]string{"circleci.account": "jane", "secret:circleci:account:token": "sealed"} {
			if err := tx.Set(k, []byte(v)); err != nil {
				return err
			}
		}
		if err := tx.Delete("migrated.providers"); err != nil {
			return err
		}
		if _, err := tx.q.Exec(`INSERT INTO pools(id,name,kind,run_limit_min,circleci,created_at) VALUES(1,'CircleCI','circleci',60,'{"project":"gh/acme/x"}',1)`); err != nil {
			return err
		}
		if err := migrateProviders(tx); err != nil {
			return err
		}
		c, err := tx.ConnectionTo("circleci", "jane")
		if err != nil {
			return err
		}
		if p, _ := tx.Pool(1); p.ConnectionID != c.ID {
			t.Errorf("pool: %+v", p)
		}
		if b, _ := tx.Get(fmt.Sprintf("secret:connection:%d:token", c.ID)); string(b) != "sealed" {
			t.Errorf("token: %q", b)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
