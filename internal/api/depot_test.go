package api

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/saschazesiger/CI-Plane/internal/model"
	"github.com/saschazesiger/CI-Plane/internal/secret"
	"github.com/saschazesiger/CI-Plane/internal/store"
)

// fakeDepot stands in for Depot: the token names the organisation.
type fakeDepot struct{ checked int64 }

func (f *fakeDepot) Check(_ context.Context, p model.Pool) RelayCheck {
	f.checked = p.Depot.AccountID
	return RelayCheck{}
}

func (f *fakeDepot) Org(_ context.Context, token string) (DepotAccount, error) {
	switch {
	case strings.HasPrefix(token, "depot_org_acme"):
		return DepotAccount{OrgID: "o-acme", Name: "Acme"}, nil
	case strings.HasPrefix(token, "depot_org_jo"):
		return DepotAccount{OrgID: "o-jo", Name: "Jo"}, nil
	case strings.HasPrefix(token, "depot_org_down"):
		return DepotAccount{}, errors.New("Depot could not be reached")
	}
	return DepotAccount{}, FieldError{Field: "depotToken", Message: "Depot does not accept this token"}
}

func TestDepotPools(t *testing.T) {
	r := newRig(t, false)
	depot := &fakeDepot{}
	r.srv.d.Depot = depot // no relay: pools on Depot need none
	box, err := secret.New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	r.srv.d.Box = box
	r.signIn()
	field := func(got resp, name string) string {
		f, _ := got.body["fields"].(map[string]any)
		v, _ := f[name].(string)
		return v
	}
	pool := func(change map[string]any) map[string]any {
		b := map[string]any{"kind": "depot"}
		for k, v := range change {
			b[k] = v
		}
		return b
	}
	const acme, acme2, jo = "depot_org_acme_0123456789", "depot_org_acme_9876543210", "depot_org_jo_0123456789"

	list := r.expect(r.local_("GET", "/api/pools", nil), 200)
	if list.body["depot"] != true || list.body["available"] != false || len(list.body["depotAccounts"].([]any)) != 0 {
		t.Fatalf("list: %s", list.raw)
	}
	for _, c := range []struct {
		body        map[string]any
		field, want string
	}{
		{pool(nil), "depotToken", "Enter an API token of your organisation"},
		{pool(map[string]any{"depotToken": "short"}), "depotToken", "does not look like"},
		{pool(map[string]any{"depotToken": "depot_org_bad_0123456789"}), "depotToken", "does not accept this token"},
		{pool(map[string]any{"depotToken": "depot_org_down_0123456789"}), "depotToken", "could not be reached"},
		{pool(map[string]any{"depotToken": acme, "depotPlan": "gold"}), "depotPlan", "plan"},
		{pool(map[string]any{"depotToken": acme, "standard": "large"}), "standard", "2x8"},
		{pool(map[string]any{"depotToken": acme, "large": "2x64"}), "large", "leave it empty"},
		{pool(map[string]any{"depotToken": acme, "budgetKind": "credits", "budgetCredits": 5}), "budgetKind", "US dollars beyond them"},
		{pool(map[string]any{"depotToken": acme, "budgetKind": "dollars"}), "budgetUsd", "whole number"},
		{pool(map[string]any{"depotToken": acme, "budgetKind": "free", "depotPlan": "business"}), "budgetKind", "Business plan"},
		{pool(map[string]any{"depotAccountId": 7}), "depotAccountId", "not connected any more"},
	} {
		if got := field(r.expect(r.local_("POST", "/api/pools", c.body), 400), c.field); !strings.Contains(got, c.want) {
			t.Errorf("%v: %s is %q, want %q", c.body, c.field, got, c.want)
		}
	}
	// A pool that was not saved leaves no organisation behind.
	if list = r.expect(r.local_("GET", "/api/pools", nil), 200); len(list.body["depotAccounts"].([]any)) != 0 {
		t.Fatalf("kept: %s", list.raw)
	}

	// A token is all a pool needs.
	added := r.expect(r.local_("POST", "/api/pools", pool(map[string]any{"depotToken": acme, "depotPlan": "startup"})), 200)
	p := added.body["pool"].(map[string]any)
	d := p["depot"].(map[string]any)
	if p["name"] != "Depot" || p["standard"] != "2x8" || p["large"] != "4x16" || p["budgetKind"] != "free" || p["repo"] != "" || p["tier"] != 9.0 ||
		d["accountId"] != 1.0 || d["plan"] != "startup" {
		t.Fatalf("added: %s", added.raw)
	}
	if strings.Contains(added.raw, acme) {
		t.Fatal("the answer shows the token")
	}
	token := func(id int64) string {
		var b []byte
		_ = r.st.View(func(tx *store.Tx) error { b, _ = box.Get(tx, DepotTokenName(id)); return nil })
		return string(b)
	}
	if token(1) != acme {
		t.Fatal("the token is not kept")
	}

	// The next pool uses the one organisation there is; the plan is the
	// smallest until it is chosen.
	second := r.expect(r.local_("POST", "/api/pools", pool(map[string]any{"standard": "8x32", "large": ""})), 200)
	p = second.body["pool"].(map[string]any)
	if p["name"] != "Depot 2" || p["depot"].(map[string]any)["accountId"] != 1.0 || p["depot"].(map[string]any)["plan"] != "developer" || p["large"] != "" {
		t.Fatalf("second: %s", second.raw)
	}

	// A new token of the same organisation replaces the old one; that of
	// another is another organisation.
	r.expect(r.local_("POST", "/api/depot-accounts", map[string]any{"token": acme2}), 200)
	if token(1) != acme2 {
		t.Fatal("the new token is not kept")
	}
	moved := r.expect(r.local_("PATCH", "/api/pools/2", map[string]any{"depotToken": jo}), 200)
	if moved.body["pool"].(map[string]any)["depot"].(map[string]any)["accountId"] != 2.0 || token(1) != acme2 || token(2) != jo {
		t.Fatalf("moved: %s", moved.raw)
	}
	list = r.expect(r.local_("GET", "/api/pools", nil), 200)
	if v := list.body["pools"].([]any)[1].(map[string]any); v["depotAccount"] != "Jo" || len(list.body["depotAccounts"].([]any)) != 2 {
		t.Fatalf("list: %s", list.raw)
	}
	r.expect(r.local_("POST", "/api/pools/2/check", nil), 200)
	if depot.checked != 2 {
		t.Fatalf("checked %d", depot.checked)
	}

	// Runners end where they were started.
	if err := r.st.Tx(func(tx *store.Tx) error {
		return tx.SaveRunner(model.Runner{ID: "r1", Name: "ci-plane-x-depot-r1", WorkerID: -2, State: model.RunnerBusy, StartedAt: 1})
	}); err != nil {
		t.Fatal(err)
	}
	if got := field(r.expect(r.local_("PATCH", "/api/pools/2", map[string]any{"depotAccountId": 1}), 400), "depotAccountId"); !strings.Contains(got, "Runners are on this pool") {
		t.Fatalf("with runners: %q", got)
	}
	r.expect(r.local_("PATCH", "/api/pools/2", map[string]any{"tier": 3, "depotPlan": "startup"}), 200)

	// An organisation in use stays.
	if got := r.expect(r.local_("DELETE", "/api/depot-accounts/2", nil), 409); !strings.Contains(got.raw, "Depot 2") {
		t.Fatalf("in use: %s", got.raw)
	}
	_ = r.st.Tx(func(tx *store.Tx) error {
		return tx.SaveRunner(model.Runner{ID: "r1", Name: "ci-plane-x-depot-r1", WorkerID: -2, State: model.RunnerRemoved})
	})
	r.expect(r.local_("DELETE", "/api/pools/2", nil), 200)
	r.expect(r.local_("DELETE", "/api/depot-accounts/2", nil), 200)
	r.expect(r.local_("DELETE", "/api/depot-accounts/2", nil), 404)
	if token(2) != "" || token(1) == "" {
		t.Fatal("the wrong token is gone")
	}
	for body, code := range map[string]int{"short": 400, "depot_org_bad_0123456789": 400, "depot_org_down_0123456789": 502} {
		r.expect(r.local_("POST", "/api/depot-accounts", map[string]any{"token": body}), code)
	}
}
