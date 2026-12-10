package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/saschazesiger/CI-Plane/internal/model"
	"github.com/saschazesiger/CI-Plane/internal/provider"
	"github.com/saschazesiger/CI-Plane/internal/store"
)

// fakeProvider is a provider made up for the tests: the API knows none by
// name.
type fakeProvider struct {
	provider.Hosts
	about    provider.About
	hits     int      // requests of its machines
	prepared []string // pools it prepared: repository, project and token
	refuse   error    // what preparing fails with
	checked  model.Pool
}

func (f *fakeProvider) About() []provider.About { return []provider.About{f.about} }

func (f *fakeProvider) Check(_ context.Context, p model.Pool) provider.Check {
	f.checked = p
	return provider.Check{Problems: []string{"Something is missing."}, AddURL: "https://example.com/add"}
}

func (f *fakeProvider) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	f.hits++
	_, _ = io.WriteString(w, `{"jitconfig":"x"}`)
}

func (f *fakeProvider) Path() string { return f.about.Kind }

func (f *fakeProvider) Usage(context.Context, model.Pool, int, time.Month) (model.PoolUsage, error) {
	return model.PoolUsage{}, nil
}

func (f *fakeProvider) Count(c provider.Counting) provider.Count {
	u := c.Pool.Usage
	return provider.Count{Minutes: max(u.Minutes, float64(c.Seconds())/60), Priced: c.Read(), USD: u.NetUSD, Included: u.IncludedUsedMin, IncludedMin: u.IncludedMin}
}

// Connect takes tokens like tok_acme_..., of the owner they name.
func (f *fakeProvider) Connect(_ context.Context, token string) (model.Connection, error) {
	parts := strings.Split(token, "_")
	switch {
	case parts[1] == "down":
		return model.Connection{}, errors.New("cloud could not be reached")
	case parts[1] == "bad":
		return model.Connection{}, provider.FieldError{Field: provider.FieldToken, Message: "cloud does not accept this token"}
	}
	return model.Connection{ExternalID: "id-" + parts[1], Name: parts[1], Scopes: []string{"gh/" + parts[1]}}, nil
}

func (f *fakeProvider) Prepare(_ context.Context, p model.Pool, token string) (model.Pool, error) {
	if f.about.Connection == nil {
		return p, nil
	}
	f.prepared = append(f.prepared, strings.Join([]string{p.Repo, p.Config["project"], token[:8]}, " "))
	if p.Repo != "" {
		p.Config = map[string]string{"project": "gh/" + p.Repo, "note": "kept"}
	}
	return p, f.refuse
}

func (f *fakeProvider) Validate(p model.Pool, others []model.Pool) map[string]string {
	for _, o := range others {
		if o.ID != p.ID && o.Kind == p.Kind && p.Repo != "" && o.Repo == p.Repo && p.UsesBilling() && o.UsesBilling() {
			return map[string]string{"budgetKind": "The pool " + o.Name + " uses this repository too."}
		}
	}
	return nil
}

func hostedProvider() *fakeProvider {
	return &fakeProvider{about: provider.About{
		Kind: "hosted", Label: "Hosted", Name: "Hosted", Repo: true, Tunnel: true, BillingToken: true, Counter: "GitHub", RunNoun: "run",
		Machine: provider.MachineForm{Standard: "ubuntu-latest", RunsOn: true, Wrong: "Enter the runs-on label of the machine."},
		Budgets: []provider.Budget{{Kind: model.BudgetFree}, {Kind: model.BudgetDollars, Amount: 10}, {Kind: model.BudgetGitHub, Org: true},
			{Kind: model.BudgetMinutes, Amount: 2000}, {Kind: model.BudgetNone}},
		Fields: []provider.Field{{Key: provider.FieldEnterprise, Pattern: `^[a-z-]+$`, Wrong: "Enter the name of the enterprise.", Budget: model.BudgetGitHub}},
		Where:  func(p model.Pool) string { return p.Repo },
	}}
}

func cloudProvider() *fakeProvider {
	return &fakeProvider{about: provider.About{
		Kind: "cloud", Label: "Cloud", Name: "Cloud", Repo: true, RepoOr: "project", Counter: "Cloud", RunNoun: "box",
		Connection: &provider.ConnectionForm{Label: "Organisation", TokenLabel: "API token of Cloud"},
		Machine: provider.MachineForm{Standard: "2x8", Large: "4x16", Wrong: "Enter a size like 2x8.",
			Valid: func(s string) bool { return strings.Contains(s, "x") }},
		Plans:  []provider.Plan{{ID: "small", IncludedMin: 100, RunLimitMin: 60}, {ID: "deal", Label: "Deal", Contract: true}},
		Fields: []provider.Field{{Key: "project", Where: true, Pattern: `^gh/.+$`, Wrong: "Enter the project like gh/acme/relay."}, {Key: "colour"}},
		Budgets: []provider.Budget{{Kind: model.BudgetFree, Plan: true}, {Kind: model.BudgetCredits, Amount: 30000},
			{Kind: model.BudgetNone}},
		RunLimitMin: 1440,
	}}
}

// newPoolRig is a rig signed in, with the accounts for runners acme (2, an
// organisation) and jo (3, a person) and their repositories.
func newPoolRig(t *testing.T) *rig {
	r := newRig(t, false)
	r.signIn()
	r.tx(func(tx *store.Tx) error {
		for _, a := range []model.Account{
			{ID: 2, Slug: "ci-plane-runners-acme", Owner: "acme", OwnerType: "Organization", InstallationID: 6},
			{ID: 3, Slug: "ci-plane-runners-jo", Owner: "jo", OwnerType: "User", InstallationID: 8},
		} {
			if err := tx.SaveRunnerAccount(a); err != nil {
				return err
			}
		}
		if err := tx.SetRunnerRepos(3, []model.Repo{{ID: 9, FullName: "jo/relay", Private: true}}); err != nil {
			return err
		}
		return tx.SetRunnerRepos(2, []model.Repo{{ID: 7, FullName: "acme/relay", Private: true}, {ID: 8, FullName: "acme/site"}, {ID: 10, FullName: "acme/cloud", Private: true}})
	})
	return r
}

func (r *rig) tx(fn func(tx *store.Tx) error) {
	r.t.Helper()
	if err := r.st.Tx(fn); err != nil {
		r.t.Fatal(err)
	}
}

type obj = map[string]any

// pool sends a pool that must be saved, and returns it.
func (r *rig) pool(method, path string, body obj) obj {
	r.t.Helper()
	return r.expect(r.local_(method, path, body), 200).body["pool"].(obj)
}

// refuses sends a pool that must not be saved, and checks the errors of its
// fields: a part of each text.
func (r *rig) refuses(method, path string, body obj, want map[string]string) {
	r.t.Helper()
	got := r.expect(r.local_(method, path, body), 400)
	fields, _ := got.body["fields"].(obj)
	for k, text := range want {
		if s, _ := fields[k].(string); text == "" || !strings.Contains(s, text) {
			r.t.Errorf("%s: %q, want %q", k, s, text)
		}
	}
	if len(fields) != len(want) {
		r.t.Errorf("fields: %v, want %v", fields, want)
	}
}

// view is a pool as the list shows it, with the whole list.
func (r *rig) view(id any) (pool, list obj) {
	r.t.Helper()
	list = r.expect(r.local_("GET", "/api/pools", nil), 200).body
	for _, x := range list["pools"].([]any) {
		if x.(obj)["id"] == id {
			return x.(obj), list
		}
	}
	return nil, list
}

func with(base obj, more obj) obj {
	out := maps.Clone(base)
	maps.Copy(out, more)
	return out
}

func TestMachinesReachTheirProviderWithoutAccess(t *testing.T) {
	r := newRig(t, false)
	tun := r.app.TunnelHandler()
	// No Access token: only the paths of the providers are let through, each
	// to its own.
	if got := r.do(tun, "POST", "/webhook/hosted", nil); got.code != 200 || r.hosted.hits != 1 || r.cloud.hits != 0 {
		t.Fatalf("%d %s, %d and %d hits", got.code, got.raw, r.hosted.hits, r.cloud.hits)
	}
	for _, p := range []string{"/webhook/hosted/", "/webhook/hostedx", "/webhook/other", "/api/pools"} {
		if got := r.do(tun, "POST", p, nil); got.code == 200 || r.hosted.hits != 1 {
			t.Errorf("%s: %d, %d hits", p, got.code, r.hosted.hits)
		}
	}
	if got := r.do(tun, "POST", "/webhook", nil); got.code != http.StatusAccepted || len(r.hooks) != 1 {
		t.Errorf("GitHub's own webhook: %d", got.code)
	}
}

func TestPools(t *testing.T) {
	r := newPoolRig(t)
	r.tx(func(tx *store.Tx) error {
		_, err := tx.AddWorker(model.Worker{Name: "alpha", Host: "alpha.test", Port: 22, User: "ci-plane", Tier: 1, Enabled: true})
		return err
	})

	// What the page starts with.
	_, list := r.view(nil)
	if len(list["providers"].([]any)) != 2 || len(list["repos"].([]any)) != 4 || len(list["connections"].([]any)) != 0 || len(list["pools"].([]any)) != 0 {
		t.Fatalf("list: %v", list)
	}

	// Errors of fields say what to do.
	r.refuses("POST", "/api/pools", obj{"name": "x"}, map[string]string{"kind": "Choose who runs the machines"})
	r.refuses("POST", "/api/pools", obj{"kind": "nobody"}, map[string]string{"kind": "Choose who runs the machines"})
	r.refuses("POST", "/api/pools", obj{"kind": "hosted", "name": "alpha", "repo": "acme/site", "tier": 12, "max": 0, "afterSec": -1, "standard": "not a label",
		"budgetKind": "minutes", "budgetMin": -1}, map[string]string{"name": "A worker has this name", "repo": "public", "tier": "1 to 9", "max": "1 to 100", "afterSec": "waiting time",
		"standard": "Enter the runs-on label", "budgetMin": "or choose No limit"})
	r.refuses("POST", "/api/pools", obj{"kind": "hosted", "repo": "acme/unknown", "accountId": 2, "standard": "ci-plane", "large": "size-l"},
		map[string]string{"repo": "The app of acme does not see this repository", "standard": "CI-Plane's own runners", "large": "CI-Plane's own runners"})
	r.refuses("POST", "/api/pools", obj{"kind": "hosted", "repo": "eve/x"}, map[string]string{"repo": "Connect eve as a GitHub account for runners"})
	r.refuses("POST", "/api/pools", obj{"kind": "hosted", "repo": "x"}, map[string]string{"repo": "owner/name"})
	r.refuses("POST", "/api/pools", obj{"kind": "hosted"}, map[string]string{"repo": "Choose the private repository"})

	// A pool needs nothing but its kind and what it starts from.
	p := r.pool("POST", "/api/pools", obj{"kind": "hosted", "repo": "acme/relay"})
	if p["name"] != "Hosted (acme)" || p["accountId"] != 2.0 || p["tier"] != 9.0 || p["afterSec"] != 180.0 || p["max"] != 5.0 || p["enabled"] != true ||
		p["standard"] != "ubuntu-latest" || p["budgetKind"] != "free" {
		t.Fatalf("added: %v", p)
	}
	r.refuses("POST", "/api/pools", obj{"kind": "hosted", "name": "hosted (ACME)", "repo": "acme/relay", "budgetKind": "none"}, map[string]string{"name": "Another pool has this name"})
	if second := r.pool("POST", "/api/pools", obj{"kind": "hosted", "repo": "acme/relay", "budgetKind": "minutes"}); second["name"] != "Hosted (acme) 2" || second["budgetMin"] != 2000.0 || second["position"] != 1.0 {
		t.Fatalf("second: %v", second)
	}
	// What only the provider knows to be wrong.
	r.refuses("PATCH", "/api/pools/2", obj{"budgetKind": "dollars", "budgetUsd": 5}, map[string]string{"budgetKind": "uses this repository too"})

	// The engine paused it and counted its time; a change keeps the time
	// and ends the pause.
	pause := func() {
		r.tx(func(tx *store.Tx) error {
			p, err := tx.Pool(1)
			p.Fails, p.PausedUntil, p.PauseReason, p.Month, p.UsedSec = 3, 1<<60, "no minutes left", "2026-11", 600
			return errors.Join(err, tx.SavePool(p))
		})
	}
	pause()
	if v, _ := r.view(1.0); v["paused"] != true || v["nextPauseSec"] != 3600.0 || v["through"] != "acme/relay" || v["runLimitMin"] != 360.0 || v["ownerType"] != "Organization" {
		t.Fatalf("view: %v", v)
	}
	p = r.pool("PATCH", "/api/pools/1", obj{"tier": 1, "afterSec": 0, "large": "ubuntu-latest-8-cores"})
	if p["tier"] != 1.0 || p["position"] != 0.0 || p["large"] != "ubuntu-latest-8-cores" || p["fails"] != 0.0 || p["pausedUntil"] != 0.0 || p["usedSec"] != 600.0 || p["name"] != "Hosted (acme)" {
		t.Fatalf("changed: %v", p)
	}
	pause()
	if p = r.pool("POST", "/api/pools/1/resume", nil); p["fails"] != 0.0 || p["pausedUntil"] != 0.0 {
		t.Fatalf("resumed: %v", p)
	}
	check := r.expect(r.local_("POST", "/api/pools/1/check", nil), 200)
	if r.hosted.checked.Repo != "acme/relay" || fmt.Sprint(check.body["problems"]) != "[Something is missing.]" || check.body["addUrl"] == "" {
		t.Fatalf("check: %s", check.raw)
	}

	// With runners on it, it stays, and starts them where it did.
	runner := model.Runner{ID: "r1", Name: "ci-plane-x-github-r1", WorkerID: -1, AccountID: 1, State: model.RunnerBusy, StartedAt: 1}
	r.tx(func(tx *store.Tx) error { return tx.SaveRunner(runner) })
	if got := r.expect(r.local_("DELETE", "/api/pools/1", nil), 409); !strings.Contains(got.raw, "1 runner is on this pool") {
		t.Fatalf("delete with runners: %s", got.raw)
	}
	r.refuses("PATCH", "/api/pools/1", obj{"repo": "acme/cloud"}, map[string]string{"repo": "Runners are on this pool right now"})
	r.pool("PATCH", "/api/pools/1", obj{"max": 3, "repo": "acme/relay", "accountId": 2})
	// A job on it names the pool as its worker.
	r.tx(func(tx *store.Tx) error {
		return tx.SaveJob(model.Job{ID: 50, AccountID: 1, RepoID: 7, Repo: "acme/relay", State: model.JobRunning, RunnerID: "r1", Size: "standard"})
	})
	if job := r.expect(r.local_("GET", "/api/jobs/50", nil), 200); !strings.Contains(job.raw, `"worker":"Hosted (acme)"`) || !strings.Contains(job.raw, `"workerId":-1`) {
		t.Fatalf("job: %s", job.raw)
	}

	// A pool that is broken by now can still be switched off.
	r.tx(func(tx *store.Tx) error { return tx.SetRunnerRepos(2, nil) })
	r.refuses("PATCH", "/api/pools/1", obj{"max": 4}, map[string]string{"repo": "does not see this repository"})
	if p = r.pool("PATCH", "/api/pools/1", obj{"enabled": false}); p["enabled"] != false || p["max"] != 3.0 {
		t.Fatalf("switched off: %v", p)
	}

	runner.State = model.RunnerRemoved
	r.tx(func(tx *store.Tx) error { return tx.SaveRunner(runner) })
	r.expect(r.local_("DELETE", "/api/pools/1", nil), 200)
	r.expect(r.local_("PATCH", "/api/pools/1", obj{"tier": 2}), 404)
	r.expect(r.local_("PATCH", "/api/pools/1", obj{"enabled": false}), 404)

	// One whose provider is not there any more keeps all it has.
	r.tx(func(tx *store.Tx) error {
		_, err := tx.AddPool(model.Pool{Name: "Gone", Kind: "gone", Repo: "acme/relay", AccountID: 2, ConnectionID: 7, Enabled: true, Max: 1})
		return err
	})
	if p = r.pool("PATCH", "/api/pools/3", obj{"enabled": false}); p["enabled"] != false || p["repo"] != "acme/relay" || p["accountId"] != 2.0 || p["connectionId"] != 7.0 {
		t.Fatalf("switched off without its provider: %v", p)
	}
}

// A provider used with a token: entered in the pool or before, it becomes a
// connection, which the pools share.
func TestPoolsWithAConnection(t *testing.T) {
	r := newPoolRig(t)
	const acme, acme2, jo = "tok_acme_0123456789abcdef", "tok_acme_fedcba9876543210", "tok_jo_0123456789abcdef"
	cloud := obj{"kind": "cloud", "repo": "acme/cloud"}

	r.refuses("POST", "/api/pools", cloud, map[string]string{"connectionToken": "Enter the API token of Cloud"})
	r.refuses("POST", "/api/pools", with(cloud, obj{"connectionToken": "tok short"}), map[string]string{"connectionToken": "does not look like the API token of Cloud"})
	r.refuses("POST", "/api/pools", with(cloud, obj{"connectionToken": "tok_bad_0123456789abcdef"}), map[string]string{"connectionToken": "Cloud does not accept this token."})
	if got := r.expect(r.local_("POST", "/api/pools", with(cloud, obj{"connectionToken": "tok_down_0123456789abcdef"})), 502); !strings.Contains(got.raw, "Cloud could not be reached.") {
		t.Fatalf("provider down: %s", got.raw)
	}
	// A wrong field is told before anything is set up.
	r.refuses("POST", "/api/pools", with(cloud, obj{"connectionToken": acme, "standard": "big", "plan": "gold", "config": obj{"project": "x"}}),
		map[string]string{"standard": "like 2x8", "plan": "Choose the plan", "config.project": "like gh/acme/relay"})
	if len(r.cloud.prepared) != 0 {
		t.Fatalf("prepared: %v", r.cloud.prepared)
	}

	p := r.pool("POST", "/api/pools", with(cloud, obj{"connectionToken": " " + acme + " ", "config": obj{"colour": "red", "note": "mine", "other": "x"}}))
	if p["name"] != "Cloud (acme)" || p["connectionId"] != 1.0 || p["plan"] != "small" || p["standard"] != "2x8" || p["large"] != "4x16" || p["budgetKind"] != "free" ||
		fmt.Sprint(p["config"]) != "map[note:kept project:gh/acme/cloud]" {
		t.Fatalf("added: %v", p)
	}
	if fmt.Sprint(r.cloud.prepared) != "[acme/cloud  tok_acme]" {
		t.Fatalf("prepared: %v", r.cloud.prepared)
	}
	v, list := r.view(1.0)
	c := list["connections"].([]any)[0].(obj)
	if v["connection"] != "acme" || v["runLimitMin"] != 60.0 || c["name"] != "acme" || c["externalId"] != "id-acme" || fmt.Sprint(c["pools"]) != "[Cloud (acme)]" {
		t.Fatalf("view: %v, connection %v", v, c)
	}
	if raw := r.local_("GET", "/api/pools", nil).raw; strings.Contains(raw, "tok_acme") {
		t.Fatal("the token is shown")
	}

	// Only what changes where the runners start asks the provider again.
	r.pool("PATCH", "/api/pools/1", obj{"max": 2, "repo": "acme/cloud", "config": obj{"project": "gh/acme/cloud"}})
	if len(r.cloud.prepared) != 1 {
		t.Fatalf("prepared again: %v", r.cloud.prepared)
	}
	p = r.pool("PATCH", "/api/pools/1", obj{"repo": "acme/relay"})
	if len(r.cloud.prepared) != 2 || p["config"].(obj)["project"] != "gh/acme/relay" {
		t.Fatalf("another repository: %v %v", r.cloud.prepared, p)
	}
	r.cloud.refuse = provider.FieldError{Field: "repo", Message: "the app may not write there"}
	r.refuses("PATCH", "/api/pools/1", obj{"repo": "acme/cloud"}, map[string]string{"repo": "The app may not write there."})
	r.cloud.refuse = nil

	// The next pool takes the connection there is; a project of the
	// person's own stands in for a repository.
	p = r.pool("POST", "/api/pools", obj{"kind": "cloud", "plan": "deal", "config": obj{"project": "gh/x/y"}})
	if p["connectionId"] != 1.0 || p["repo"] != "" || p["name"] != "Cloud" || p["budgetKind"] != "credits" || p["budgetCredits"] != 30000.0 {
		t.Fatalf("second: %v", p)
	}
	if v, _ := r.view(2.0); v["runLimitMin"] != 1440.0 {
		t.Fatalf("limit of a run without one in the plan: %v", v)
	}
	r.refuses("PATCH", "/api/pools/2", obj{"budgetKind": "free"}, map[string]string{"budgetKind": "The plan Deal has minutes and prices of its own"})
	r.refuses("PATCH", "/api/pools/2", obj{"budgetKind": "dollars", "budgetUsd": 1}, map[string]string{"budgetKind": "Choose what limits"})
	r.refuses("PATCH", "/api/pools/2", obj{"connectionId": 99}, map[string]string{"connectionId": "This connection is gone"})

	// What was read of the usage is dropped with a new token, and a pause
	// ends: the pools that use it go on.
	r.tx(func(tx *store.Tx) error {
		p, err := tx.Pool(1)
		p.Usage, p.Fails, p.PausedUntil = model.PoolUsage{At: 5, Month: "2026-12"}, 2, 1<<60
		return errors.Join(err, tx.SavePool(p))
	})
	if got := r.expect(r.local_("POST", "/api/connections", obj{"kind": "cloud", "token": acme2}), 200).body["connection"].(obj); got["id"] != 1.0 {
		t.Fatalf("the same again: %v", got)
	}
	if v, _ := r.view(1.0); v["paused"] != false || v["usage"].(obj)["at"] != 0.0 {
		t.Fatalf("after a new token: %v", v)
	}
	if tok, err := provider.Token(r.st, r.box, 1); err != nil || tok != acme2 {
		t.Fatalf("token: %q %v", tok, err)
	}

	// Another owner is another connection; the one that sees the owner of
	// the repository is taken by itself.
	r.expect(r.local_("POST", "/api/connections", obj{"kind": "cloud", "token": jo, "name": "Jo's"}), 200)
	if p = r.pool("POST", "/api/pools", obj{"kind": "cloud", "repo": "jo/relay"}); p["connectionId"] != 2.0 {
		t.Fatalf("picked: %v", p)
	}
	// It does not change under runners.
	r.tx(func(tx *store.Tx) error {
		return tx.SaveRunner(model.Runner{ID: "r1", Name: "ci-plane-x-1", WorkerID: -3, State: model.RunnerBusy})
	})
	r.refuses("PATCH", "/api/pools/3", obj{"connectionId": 1}, map[string]string{"connectionId": "Runners are on this pool right now"})
	r.refuses("PATCH", "/api/pools/3", obj{"connectionToken": acme}, map[string]string{"connectionId": "Runners are on this pool right now"})
	if tok, _ := provider.Token(r.st, r.box, 1); tok != acme2 {
		t.Fatal("a token was kept of a pool that was not saved")
	}
	r.pool("PATCH", "/api/pools/3", obj{"connectionToken": jo})

	// Another provider: nothing of the old one stays.
	p = r.pool("PATCH", "/api/pools/1", obj{"kind": "hosted"})
	if p["connectionId"] != 0.0 || p["plan"] != "" || len(p["config"].(obj)) != 0 || p["standard"] != "ubuntu-latest" || p["large"] != "" || p["repo"] != "acme/relay" || p["budgetKind"] != "free" {
		t.Fatalf("another provider: %v", p)
	}
}

func TestConnections(t *testing.T) {
	r := newPoolRig(t)
	add := func(body obj, code int) resp {
		t.Helper()
		return r.expect(r.local_("POST", "/api/connections", body), code)
	}
	for _, c := range []struct {
		body obj
		code int
		want string
	}{
		{obj{"kind": "hosted", "token": "tok_acme_0123456789abcdef"}, 400, "takes no token"},
		{obj{"kind": "nobody", "token": "tok_acme_0123456789abcdef"}, 400, "takes no token"},
		{obj{"kind": "cloud"}, 400, "does not look like"},
		{obj{"kind": "cloud", "token": "tok_bad_0123456789abcdef"}, 400, "does not accept"},
		{obj{"kind": "cloud", "token": "tok_down_0123456789abcdef"}, 502, "could not be reached"},
		{obj{"kind": "cloud", "token": "tok_acme_0123456789abcdef", "name": strings.Repeat("x", 61)}, 400, "up to 60"},
	} {
		if got := add(c.body, c.code); !strings.Contains(got.raw, c.want) {
			t.Errorf("%v: %s", c.body, got.raw)
		}
	}
	add(obj{"kind": "cloud", "token": "tok_acme_0123456789abcdef", "name": "Work"}, 200)
	add(obj{"kind": "cloud", "token": "tok_jo_0123456789abcdef"}, 200)
	// The same owner again keeps the name.
	if c := add(obj{"kind": "cloud", "token": "tok_acme_other_0123456789"}, 200).body["connection"].(obj); c["id"] != 1.0 || c["name"] != "Work" {
		t.Fatalf("again: %v", c)
	}

	if c := r.expect(r.local_("PATCH", "/api/connections/1", obj{"name": "Acme"}), 200).body["connection"].(obj); c["name"] != "Acme" {
		t.Fatalf("renamed: %v", c)
	}
	if tok, _ := provider.Token(r.st, r.box, 1); tok != "tok_acme_other_0123456789" {
		t.Fatalf("token after renaming: %q", tok)
	}
	r.expect(r.local_("PATCH", "/api/connections/1", obj{"token": "tok_acme_newer_0123456789"}), 200)
	if got := r.expect(r.local_("PATCH", "/api/connections/1", obj{"token": "tok_jo_0123456789abcdef"}), 400); !strings.Contains(got.raw, "belongs to jo, not to Acme") {
		t.Fatalf("token of another owner: %s", got.raw)
	}
	if tok, _ := provider.Token(r.st, r.box, 1); tok != "tok_acme_newer_0123456789" {
		t.Fatalf("token: %q", tok)
	}
	r.expect(r.local_("PATCH", "/api/connections/9", obj{"name": "x"}), 404)

	// One of an earlier version that does not know its owner learns it.
	r.tx(func(tx *store.Tx) error {
		_, err := tx.SaveConnection(model.Connection{Kind: "cloud", ExternalID: model.UnknownOwner + "x", Name: "Old"})
		return err
	})
	if got := r.expect(r.local_("PATCH", "/api/connections/3", obj{"token": "tok_jo_0123456789abcdef"}), 409); !strings.Contains(got.raw, "connected already") {
		t.Fatalf("owner connected already: %s", got.raw)
	}
	if c := r.expect(r.local_("PATCH", "/api/connections/3", obj{"token": "tok_eve_0123456789abcdef"}), 200).body["connection"].(obj); c["externalId"] != "id-eve" || c["name"] != "Old" {
		t.Fatalf("learnt: %v", c)
	}

	r.pool("POST", "/api/pools", obj{"kind": "cloud", "repo": "acme/cloud", "name": "Mine"})
	if got := r.expect(r.local_("DELETE", "/api/connections/1", nil), 409); !strings.Contains(got.raw, "Mine") {
		t.Fatalf("in use: %s", got.raw)
	}
	r.expect(r.local_("DELETE", "/api/pools/1", nil), 200)
	r.expect(r.local_("DELETE", "/api/connections/1", nil), 200)
	if _, err := provider.Token(r.st, r.box, 1); !errors.Is(err, provider.ErrNoToken) {
		t.Fatalf("token left: %v", err)
	}
	r.expect(r.local_("DELETE", "/api/connections/1", nil), 404)
}

func TestRunnerAccountsAndTheirPools(t *testing.T) {
	r := newPoolRig(t)
	// The integration sees acme/web, the apps for runners do not.
	r.tx(func(tx *store.Tx) error {
		if err := tx.SaveAccount(model.Account{ID: 1, Slug: "ci-plane-acme", Owner: "acme", OwnerType: "Organization", InstallationID: 5, Enabled: true}); err != nil {
			return err
		}
		return tx.UpsertRepo(model.Repo{ID: 18, AccountID: 1, FullName: "acme/web", Private: true})
	})
	r.refuses("POST", "/api/pools", obj{"kind": "hosted", "accountId": 2, "repo": "acme/web"}, map[string]string{"repo": "The app of acme does not see this repository"})
	r.pool("POST", "/api/pools", obj{"name": "Minutes", "kind": "hosted", "accountId": 2, "repo": "acme/relay"})

	// The account for runners with its repositories and the pools it starts;
	// the integration account is not among them.
	list := r.expect(r.local_("GET", "/api/runner-accounts", nil), 200)
	accs := list.body["accounts"].([]any)
	if len(accs) != 2 {
		t.Fatalf("runner accounts: %s", list.raw)
	}
	a := accs[0].(obj)
	if a["id"] != 2.0 || a["runners"] != true || a["installUrl"] != "https://github.com/apps/ci-plane-runners-acme/installations/new" ||
		len(a["repos"].([]any)) != 3 || fmt.Sprint(a["pools"]) != "[Minutes]" {
		t.Fatalf("runner account: %s", list.raw)
	}
	_, pools := r.view(nil)
	for _, x := range pools["repos"].([]any) {
		if x.(obj)["fullName"] == "acme/web" {
			t.Fatalf("a repository of the integration is offered: %v", x)
		}
	}

	// The runner-accounts routes are not a way to remove an account of the integration.
	r.expect(r.local_("DELETE", "/api/runner-accounts/1", nil), 404)
	r.expect(r.local_("POST", "/api/runner-accounts/1/sync", nil), 404)
	if err := r.st.View(func(tx *store.Tx) error { _, err := tx.Account(1); return err }); err != nil {
		t.Fatalf("integration account after DELETE on runner-accounts: %v", err)
	}
	r.expect(r.local_("DELETE", "/api/runner-accounts/99", nil), 404)
}

// The billing of a person, and the budgets of an enterprise, are read with a
// token of the person.
func TestBillingToken(t *testing.T) {
	r := newPoolRig(t)
	stored := func(account int64) string {
		var tok []byte
		_ = r.st.View(func(tx *store.Tx) error { tok, _ = r.box.Get(tx, UsageTokenName(account)); return nil })
		return string(tok)
	}
	const jos, owners = "github_pat_0123456789abcdefghij", "ghp_0123456789abcdefghijklmnop"
	org, person := obj{"kind": "hosted", "repo": "acme/relay"}, obj{"kind": "hosted", "repo": "jo/relay"}

	// An organisation: the app reads its billing, so no token is kept.
	r.pool("POST", "/api/pools", with(org, obj{"budgetKind": "github", "usageToken": owners, "name": "Org"}))
	if stored(2) != "" {
		t.Fatal("a token kept for an organisation")
	}

	// A person: a budget CI-Plane can read without a token unless another is
	// wanted.
	if p := r.pool("POST", "/api/pools", person); p["budgetKind"] != "minutes" || p["budgetMin"] != 2000.0 {
		t.Fatalf("default of a person: %v", p)
	}
	r.refuses("PATCH", "/api/pools/2", obj{"budgetKind": "github"}, map[string]string{"budgetKind": "only there for repositories of an organisation", "usageToken": "Enter a token of jo"})
	dollars := obj{"budgetKind": "dollars", "budgetUsd": 20}
	r.refuses("PATCH", "/api/pools/2", dollars, map[string]string{"usageToken": "Enter a token of jo with the permission Plan: read-only"})
	r.refuses("PATCH", "/api/pools/2", with(dollars, obj{"usageToken": "github pat"}), map[string]string{"usageToken": "does not look like a token"})
	if got := r.local_("PATCH", "/api/pools/2", with(dollars, obj{"usageToken": " " + jos + " "})); got.code != 200 || strings.Contains(got.raw, "github_pat_") || stored(3) != jos {
		t.Fatalf("with a token: %s, stored %q", got.raw, stored(3))
	}

	// What the engine read shows; a change of the budget drops it.
	r.tx(func(tx *store.Tx) error {
		p, err := tx.Pool(2)
		p.Usage = model.PoolUsage{Month: time.Now().UTC().Format("2006-01"), At: time.Now().UnixMilli(), Minutes: 300, NetUSD: 1.234,
			IncludedMin: 2000, IncludedUsedMin: 900, Machines: []model.MachineUsage{{SKU: "actions_linux", Minutes: 300}}}
		return errors.Join(err, tx.SavePool(p))
	})
	v, _ := r.view(2.0)
	if n := v["count"].(obj); n["minutes"] != 300.0 || n["usd"] != 1.234 || n["priced"] != true || n["included"] != 900.0 || v["limitMin"] != 0.0 || v["budgetStop"] != "" ||
		v["ownerType"] != "User" || v["hasUsageToken"] != true {
		t.Fatalf("view: %v", v)
	}
	if p := r.pool("PATCH", "/api/pools/2", obj{"budgetKind": "free"}); p["usage"].(obj)["at"] != 0.0 || p["budgetUsd"] != 20.0 {
		t.Fatalf("another budget: %v", p)
	}
	if v, _ := r.view(2.0); v["budgetWaits"] != true || !strings.Contains(v["budgetStop"].(string), "waits for its usage from GitHub") {
		t.Fatalf("stop: %v", v["budgetStop"])
	}

	// The enterprise of an organisation.
	enterprise := func(name string) obj { return obj{"config": obj{"enterprise": name}} }
	r.refuses("PATCH", "/api/pools/1", enterprise("acme inc"), map[string]string{"config.enterprise": "name of the enterprise", "usageToken": "manage_billing:enterprise"})
	r.refuses("PATCH", "/api/pools/1", with(enterprise("acme-inc"), obj{"usageToken": jos}), map[string]string{"usageToken": "reads the billing of jo"})
	p := r.pool("PATCH", "/api/pools/1", with(enterprise("acme-inc"), obj{"usageToken": owners}))
	if p["config"].(obj)["enterprise"] != "acme-inc" || stored(2) != owners {
		t.Fatalf("enterprise: %v, stored %q", p, stored(2))
	}
	// Another change keeps both; another kind of budget forgets the name.
	if p = r.pool("PATCH", "/api/pools/1", obj{"max": 7}); p["config"].(obj)["enterprise"] != "acme-inc" {
		t.Fatalf("enterprise lost: %v", p)
	}
	if p = r.pool("PATCH", "/api/pools/1", with(dollars, enterprise("acme-inc"))); p["config"] != nil && p["config"].(obj)["enterprise"] != nil {
		t.Fatalf("enterprise kept: %v", p)
	}
}
