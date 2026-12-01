package api

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/saschazesiger/CI-Plane/internal/model"
	"github.com/saschazesiger/CI-Plane/internal/secret"
	"github.com/saschazesiger/CI-Plane/internal/store"
)

type fakeRelay struct {
	written  []string
	writeErr error
	hits     int
	check    RelayCheck
	asked    string
}

func (f *fakeRelay) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.hits++
	io.WriteString(w, `{"jitconfig":"x"}`)
}
func (f *fakeRelay) Check(_ context.Context, _ int64, repo string) RelayCheck {
	f.asked = repo
	return f.check
}
func (f *fakeRelay) Workflow() string { return "name: CI-Plane relay\n" }
func (f *fakeRelay) WriteFile(_ context.Context, accountID int64, repo, path, content, _ string, _ func(string) bool) error {
	f.written = append(f.written, fmt.Sprintf("%d %s %s", accountID, repo, path))
	return f.writeErr
}

func TestRelayPathPassesTheTunnelWithoutAccess(t *testing.T) {
	r := newRig(t, false)
	relay := &fakeRelay{}
	r.relay = relay
	tun := r.app.TunnelHandler()
	// No Access token: only the relay path is let through, and only to the relay.
	if got := r.do(tun, "POST", "/webhook/relay", nil); got.code != 200 || relay.hits != 1 {
		t.Fatalf("relay path: %d %s, %d hits", got.code, got.raw, relay.hits)
	}
	for _, p := range []string{"/webhook/relay/", "/webhook/relayx", "/api/pools"} {
		if got := r.do(tun, "POST", p, nil); got.code == 200 || relay.hits != 1 {
			t.Errorf("%s: %d, %d hits", p, got.code, relay.hits)
		}
	}
}

func TestPools(t *testing.T) {
	r := newRig(t, false)
	relay := &fakeRelay{check: RelayCheck{Problems: []string{"The relay workflow is not in acme/relay."}, AddURL: "https://github.com/acme/relay/new/main"}}
	r.srv.d.Relay = relay
	r.signIn()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(r.st.Tx(func(tx *store.Tx) error {
		if err := tx.SaveRunnerAccount(model.Account{ID: 1, Slug: "ci-plane-runners-acme", Owner: "acme", OwnerType: "Organization", InstallationID: 5}); err != nil {
			return err
		}
		if err := tx.SetRunnerRepos(1, []model.Repo{{ID: 7, FullName: "acme/relay", Private: true}, {ID: 8, FullName: "acme/site", Private: false}}); err != nil {
			return err
		}
		_, err := tx.AddWorker(model.Worker{Name: "alpha", Host: "alpha.test", Port: 22, User: "ci-plane", Tier: 1, Enabled: true})
		return err
	}))

	// What the page starts with: presets, the workflow, the repositories.
	list := r.expect(r.local_("GET", "/api/pools", nil), 200)
	if presets, _ := list.body["presets"].([]any); len(presets) != 4 || list.body["workflow"] == "" || len(list.body["repos"].([]any)) != 2 {
		t.Fatalf("list: %s", list.raw)
	}

	// Field errors say what to do.
	bad := r.expect(r.local_("POST", "/api/pools", map[string]any{"name": "alpha", "repo": "acme/site", "tier": 12, "max": 0, "standard": "not a label", "budgetMin": -1}), 400)
	fields := bad.body["fields"].(map[string]any)
	for k, want := range map[string]string{"name": "worker has this name", "repo": "public", "tier": "1 to 9", "max": "1 to 100", "standard": "runs-on label", "budgetMin": "minutes"} {
		if got, _ := fields[k].(string); !strings.Contains(got, want) {
			t.Errorf("%s: %q, want %q", k, got, want)
		}
	}
	bad = r.expect(r.local_("POST", "/api/pools", map[string]any{"name": "GitHub", "repo": "acme/other", "standard": "ci-plane", "large": "size-l"}), 400)
	if !strings.Contains(bad.raw, "Connect acme under Pools, Accounts for runners") || strings.Count(bad.raw, "CI-Plane's own runners") < 2 {
		t.Fatalf("unknown repository, own labels: %s", bad.raw)
	}

	// Add one: the last tier and a waiting time unless said otherwise.
	added := r.expect(r.local_("POST", "/api/pools", map[string]any{"name": "GitHub", "kind": "github", "repo": "acme/relay", "standard": "ubuntu-latest"}), 200)
	pool := added.body["pool"].(map[string]any)
	if pool["tier"] != float64(9) || pool["afterSec"] != float64(180) || pool["max"] != float64(5) || pool["enabled"] != true {
		t.Fatalf("added: %s", added.raw)
	}
	bad = r.expect(r.local_("POST", "/api/pools", map[string]any{"name": "github", "repo": "acme/relay", "standard": "ubuntu-latest"}), 400)
	if !strings.Contains(bad.raw, "Another pool has this name") {
		t.Fatalf("same name: %s", bad.raw)
	}

	// The engine paused it and counted its time; a change keeps the time
	// and ends the pause.
	must(r.st.Tx(func(tx *store.Tx) error {
		p, err := tx.Pool(1)
		if err != nil {
			return err
		}
		p.Fails, p.PausedUntil, p.PauseReason, p.Month, p.UsedSec = 3, 1<<60, "no minutes left", "2026-11", 600
		return tx.SavePool(p)
	}))
	list = r.expect(r.local_("GET", "/api/pools", nil), 200)
	if v := list.body["pools"].([]any)[0].(map[string]any); v["paused"] != true || v["nextPauseSec"] != float64(3600) {
		t.Fatalf("paused view: %s", list.raw)
	}
	changed := r.expect(r.local_("PATCH", "/api/pools/1", map[string]any{"tier": 1, "afterSec": 0, "large": "ubuntu-latest-8-cores", "budgetMin": 2000}), 200)
	pool = changed.body["pool"].(map[string]any)
	if pool["tier"] != float64(1) || pool["large"] != "ubuntu-latest-8-cores" || pool["fails"] != float64(0) || pool["pausedUntil"] != float64(0) ||
		pool["usedSec"] != float64(600) || pool["name"] != "GitHub" {
		t.Fatalf("changed: %s", changed.raw)
	}

	// Try again now.
	must(r.st.Tx(func(tx *store.Tx) error {
		p, _ := tx.Pool(1)
		p.Fails, p.PausedUntil = 2, 1<<60
		return tx.SavePool(p)
	}))
	resumed := r.expect(r.local_("POST", "/api/pools/1/resume", nil), 200)
	if p := resumed.body["pool"].(map[string]any); p["fails"] != float64(0) || p["pausedUntil"] != float64(0) {
		t.Fatalf("resumed: %s", resumed.raw)
	}

	check := r.expect(r.local_("POST", "/api/pools/1/check", nil), 200)
	if relay.asked != "acme/relay" || !strings.Contains(check.raw, "not in acme/relay") || check.body["addUrl"] == "" {
		t.Fatalf("check: %s", check.raw)
	}

	// A pool with runners on it stays; then it goes.
	must(r.st.Tx(func(tx *store.Tx) error {
		return tx.SaveRunner(model.Runner{ID: "r1", Name: "ci-plane-x-github-r1", WorkerID: -1, AccountID: 1, State: model.RunnerBusy, StartedAt: 1})
	}))
	if got := r.expect(r.local_("DELETE", "/api/pools/1", nil), 409); !strings.Contains(got.raw, "1 runner is on this pool") {
		t.Fatalf("delete with runners: %s", got.raw)
	}
	// A job on it names the pool as its worker.
	must(r.st.Tx(func(tx *store.Tx) error {
		return tx.SaveJob(model.Job{ID: 50, AccountID: 1, RepoID: 7, Repo: "acme/relay", State: model.JobRunning, RunnerID: "r1", Size: "standard"})
	}))
	if job := r.expect(r.local_("GET", "/api/jobs/50", nil), 200); !strings.Contains(job.raw, `"worker":"GitHub"`) || !strings.Contains(job.raw, `"workerId":-1`) {
		t.Fatalf("job: %s", job.raw)
	}
	must(r.st.Tx(func(tx *store.Tx) error {
		x, _ := tx.Runner("r1")
		x.State = model.RunnerRemoved
		return tx.SaveRunner(x)
	}))
	r.expect(r.local_("DELETE", "/api/pools/1", nil), 200)
	r.expect(r.local_("PATCH", "/api/pools/1", map[string]any{"tier": 2}), 404)
}

func TestRunnerAccountsAndTheirPools(t *testing.T) {
	r := newRig(t, false)
	r.srv.d.Relay = &fakeRelay{}
	r.signIn()
	if err := r.st.Tx(func(tx *store.Tx) error {
		// The integration sees acme/site; the runner app of acme sees acme/relay.
		if err := tx.SaveAccount(model.Account{ID: 1, Slug: "ci-plane-acme", Owner: "acme", OwnerType: "Organization", InstallationID: 5, Enabled: true}); err != nil {
			return err
		}
		if err := tx.UpsertRepo(model.Repo{ID: 8, AccountID: 1, FullName: "acme/site", Private: true}); err != nil {
			return err
		}
		if err := tx.SaveRunnerAccount(model.Account{ID: 2, Slug: "ci-plane-runners-acme", Owner: "acme", OwnerType: "Organization", InstallationID: 6}); err != nil {
			return err
		}
		return tx.SetRunnerRepos(2, []model.Repo{{ID: 7, FullName: "acme/relay", Private: true}})
	}); err != nil {
		t.Fatal(err)
	}

	// A repository the runner app does not see: the integration does, but
	// the pool would be started by the runner app.
	bad := r.expect(r.local_("POST", "/api/pools", map[string]any{"name": "Minutes", "kind": "github", "accountId": 2, "repo": "acme/site", "standard": "ubuntu-latest"}), 400)
	if got, _ := bad.body["fields"].(map[string]any)["repo"].(string); !strings.Contains(got, "The app of acme does not see this repository") {
		t.Fatalf("repo the app does not see: %s", bad.raw)
	}
	bad = r.expect(r.local_("POST", "/api/pools", map[string]any{"name": "Minutes", "kind": "github", "accountId": 2, "repo": "acme/unknown", "standard": "ubuntu-latest"}), 400)
	if _, ok := bad.body["fields"].(map[string]any)["repo"]; !ok {
		t.Fatalf("unknown repository: %s", bad.raw)
	}
	added := r.expect(r.local_("POST", "/api/pools", map[string]any{"name": "Minutes", "kind": "github", "accountId": 2, "repo": "acme/relay", "standard": "ubuntu-latest"}), 200)
	if p := added.body["pool"].(map[string]any); p["accountId"] != float64(2) || p["repo"] != "acme/relay" {
		t.Fatalf("added: %s", added.raw)
	}

	// The runner account with its repositories and the pools it starts;
	// the integration account is not among them.
	list := r.expect(r.local_("GET", "/api/runner-accounts", nil), 200)
	accs := list.body["accounts"].([]any)
	if len(accs) != 1 {
		t.Fatalf("runner accounts: %s", list.raw)
	}
	a := accs[0].(map[string]any)
	repos, _ := a["repos"].([]any)
	pools, _ := a["pools"].([]any)
	if a["id"] != float64(2) || a["runners"] != true || a["installUrl"] != "https://github.com/apps/ci-plane-runners-acme/installations/new" ||
		len(repos) != 1 || repos[0].(map[string]any)["fullName"] != "acme/relay" || repos[0].(map[string]any)["accountId"] != float64(2) ||
		len(pools) != 1 || pools[0] != "Minutes" {
		t.Fatalf("runner account: %s", list.raw)
	}
	// The pools page offers the repositories of the accounts for runners
	// only: those of the repository integration are for its jobs.
	pl := r.expect(r.local_("GET", "/api/pools", nil), 200)
	if rs := pl.body["repos"].([]any); len(rs) != 1 || rs[0].(map[string]any)["runners"] != true || rs[0].(map[string]any)["accountId"] != float64(2) {
		t.Fatalf("pool repos: %s", pl.raw)
	}

	// The runner-accounts routes are not a way to remove an account of the integration.
	r.expect(r.local_("DELETE", "/api/runner-accounts/1", nil), 404)
	r.expect(r.local_("POST", "/api/runner-accounts/1/sync", nil), 404)
	if err := r.st.View(func(tx *store.Tx) error { _, err := tx.Account(1); return err }); err != nil {
		t.Fatalf("integration account after DELETE on runner-accounts: %v", err)
	}
	r.expect(r.local_("DELETE", "/api/runner-accounts/99", nil), 404)
}

func TestPoolBudgetKinds(t *testing.T) {
	r := newRig(t, false)
	r.srv.d.Relay = &fakeRelay{}
	box, err := secret.New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	r.srv.d.Box = box
	r.signIn()
	if err := r.st.Tx(func(tx *store.Tx) error {
		if err := tx.SaveRunnerAccount(model.Account{ID: 2, Slug: "ci-plane-runners-acme", Owner: "acme", OwnerType: "Organization", InstallationID: 6}); err != nil {
			return err
		}
		if err := tx.SetRunnerRepos(2, []model.Repo{{ID: 7, FullName: "acme/relay", Private: true}}); err != nil {
			return err
		}
		if err := tx.SaveRunnerAccount(model.Account{ID: 3, Slug: "ci-plane-runners-jo", Owner: "jo", OwnerType: "User", InstallationID: 8}); err != nil {
			return err
		}
		return tx.SetRunnerRepos(3, []model.Repo{{ID: 9, FullName: "jo/relay", Private: true}})
	}); err != nil {
		t.Fatal(err)
	}
	pool := func(name string, accountID int64, repo string, more map[string]any) map[string]any {
		b := map[string]any{"name": name, "kind": "github", "accountId": accountID, "repo": repo, "standard": "ubuntu-latest"}
		for k, v := range more {
			b[k] = v
		}
		return b
	}
	field := func(got resp, name string) string {
		t.Helper()
		f, _ := got.body["fields"].(map[string]any)
		s, _ := f[name].(string)
		return s
	}

	bad := r.expect(r.local_("POST", "/api/pools", pool("A", 2, "acme/relay", map[string]any{"budgetKind": "euros"})), 400)
	if !strings.Contains(field(bad, "budgetKind"), "Choose what limits") {
		t.Fatalf("unknown kind: %s", bad.raw)
	}
	bad = r.expect(r.local_("POST", "/api/pools", pool("A", 2, "acme/relay", map[string]any{"budgetKind": "dollars", "budgetUsd": 0})), 400)
	if !strings.Contains(field(bad, "budgetUsd"), "1 to 1,000,000") {
		t.Fatalf("no dollars: %s", bad.raw)
	}
	b := pool("A", 2, "acme/relay", map[string]any{"budgetKind": "free"})
	b["kind"] = "blacksmith"
	bad = r.expect(r.local_("POST", "/api/pools", b), 400)
	if !strings.Contains(field(bad, "budgetKind"), "Only GitHub-hosted runners") {
		t.Fatalf("billing of another provider: %s", bad.raw)
	}

	// An organisation: the app reads its billing, no token needed (and none kept).
	added := r.expect(r.local_("POST", "/api/pools", pool("Org", 2, "acme/relay", map[string]any{"budgetKind": "github", "usageToken": "github_pat_0123456789abcdefghij"})), 200)
	org := added.body["pool"].(map[string]any)
	if org["budgetKind"] != "github" {
		t.Fatalf("org: %s", added.raw)
	}

	// A personal account: no budgets on GitHub to follow, and a token is needed.
	bad = r.expect(r.local_("POST", "/api/pools", pool("Jo", 3, "jo/relay", map[string]any{"budgetKind": "github"})), 400)
	if !strings.Contains(field(bad, "budgetKind"), "budgets of a personal account") {
		t.Fatalf("budgets of a person: %s", bad.raw)
	}
	bad = r.expect(r.local_("POST", "/api/pools", pool("Jo", 3, "jo/relay", map[string]any{"budgetKind": "dollars", "budgetUsd": 20})), 400)
	if !strings.Contains(field(bad, "usageToken"), "Enter a token of jo with the permission Plan: read-only") {
		t.Fatalf("without a token: %s", bad.raw)
	}
	bad = r.expect(r.local_("POST", "/api/pools", pool("Jo", 3, "jo/relay", map[string]any{"budgetKind": "dollars", "budgetUsd": 20, "usageToken": "github pat"})), 400)
	if !strings.Contains(field(bad, "usageToken"), "does not look like a token") {
		t.Fatalf("not a token: %s", bad.raw)
	}
	// A budget of minutes needs none.
	minutes := r.expect(r.local_("POST", "/api/pools", pool("Minutes", 3, "jo/relay", map[string]any{"budgetMin": 100})), 200)
	r.expect(r.local_("DELETE", "/api/pools/"+strconv.FormatInt(int64(minutes.body["pool"].(map[string]any)["id"].(float64)), 10), nil), 200)
	added = r.expect(r.local_("POST", "/api/pools", pool("Jo", 3, "jo/relay", map[string]any{"budgetKind": "dollars", "budgetUsd": 20, "usageToken": " github_pat_0123456789abcdefghij "})), 200)
	jo := added.body["pool"].(map[string]any)
	if strings.Contains(added.raw, "github_pat_") {
		t.Fatalf("the token is shown: %s", added.raw)
	}
	if err := r.st.View(func(tx *store.Tx) error {
		if tok, err := box.Get(tx, UsageTokenName(3)); err != nil || string(tok) != "github_pat_0123456789abcdefghij" {
			t.Errorf("token of jo: %q %v", tok, err)
		}
		if _, err := box.Get(tx, UsageTokenName(2)); err == nil {
			t.Error("a token kept for an organisation")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// What the engine read shows; the pool waits while it cannot be read.
	id := int64(jo["id"].(float64))
	if err := r.st.Tx(func(tx *store.Tx) error {
		p, err := tx.Pool(id)
		if err != nil {
			return err
		}
		p.Usage = model.PoolUsage{Month: time.Now().UTC().Format("2006-01"), At: time.Now().UnixMilli(), Minutes: 300, GrossUSD: 1.8, NetUSD: 1.234,
			Machines: []model.MachineUsage{{SKU: "actions_linux", Minutes: 300, GrossUSD: 1.8, NetUSD: 1.234}}}
		return tx.SavePool(p)
	}); err != nil {
		t.Fatal(err)
	}
	list := r.expect(r.local_("GET", "/api/pools", nil), 200)
	var v map[string]any
	for _, x := range list.body["pools"].([]any) {
		if x.(map[string]any)["name"] == "Jo" {
			v = x.(map[string]any)
		}
	}
	if v["usedMin"] != float64(300) || v["ownMin"] != float64(0) || v["spentUsd"] != 1.23 || v["budgetStop"] != "" ||
		v["ownerType"] != "User" || v["hasUsageToken"] != true || v["usage"].(map[string]any)["machines"].([]any)[0].(map[string]any)["sku"] != "actions_linux" {
		t.Fatalf("view: %v", v)
	}
	// A change of the kind drops what was read: the engine reads it anew.
	changed := r.expect(r.local_("PATCH", "/api/pools/"+strconv.FormatInt(id, 10), map[string]any{"budgetKind": "free"}), 200)
	if u := changed.body["pool"].(map[string]any)["usage"].(map[string]any); u["at"] != float64(0) {
		t.Fatalf("usage kept: %s", changed.raw)
	}
	list = r.expect(r.local_("GET", "/api/pools", nil), 200)
	for _, x := range list.body["pools"].([]any) {
		if x := x.(map[string]any); x["name"] == "Jo" && !strings.Contains(x["budgetStop"].(string), "waits for its usage from GitHub") {
			t.Fatalf("stop: %v", x["budgetStop"])
		}
	}
}

func TestABillingBudgetNeedsARepositoryOfItsOwn(t *testing.T) {
	r := newRig(t, false)
	r.srv.d.Relay = &fakeRelay{}
	r.signIn()
	if err := r.st.Tx(func(tx *store.Tx) error {
		if err := tx.SaveRunnerAccount(model.Account{ID: 2, Slug: "ci-plane-runners-acme", Owner: "acme", OwnerType: "Organization", InstallationID: 6}); err != nil {
			return err
		}
		return tx.SetRunnerRepos(2, []model.Repo{{ID: 7, FullName: "acme/relay", Private: true}})
	}); err != nil {
		t.Fatal(err)
	}
	body := func(name, kind string) map[string]any {
		return map[string]any{"name": name, "kind": "github", "accountId": 2, "repo": "acme/relay", "standard": "ubuntu-latest", "budgetKind": kind, "budgetUsd": 5}
	}
	r.expect(r.local_("POST", "/api/pools", body("Small", "minutes")), 200)
	bad := r.expect(r.local_("POST", "/api/pools", body("Large", "dollars")), 400)
	if !strings.Contains(bad.raw, "The pool Small uses this repository too") {
		t.Fatalf("second pool in dollars: %s", bad.raw)
	}
	r.expect(r.local_("POST", "/api/pools", body("Large", "minutes")), 200)
	r.expect(r.local_("PATCH", "/api/pools/1", map[string]any{"name": "Small"}), 200)
}

func TestPoolFollowsTheBudgetsOfAnEnterprise(t *testing.T) {
	r := newRig(t, false)
	r.srv.d.Relay = &fakeRelay{}
	box, err := secret.New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	r.srv.d.Box = box
	r.signIn()
	if err := r.st.Tx(func(tx *store.Tx) error {
		if err := tx.SaveRunnerAccount(model.Account{ID: 2, Slug: "ci-plane-runners-acme", Owner: "acme", OwnerType: "Organization", InstallationID: 6}); err != nil {
			return err
		}
		return tx.SetRunnerRepos(2, []model.Repo{{ID: 7, FullName: "acme/relay", Private: true}})
	}); err != nil {
		t.Fatal(err)
	}
	body := func(more map[string]any) map[string]any {
		b := map[string]any{"name": "GitHub", "kind": "github", "accountId": 2, "repo": "acme/relay", "standard": "ubuntu-latest", "budgetKind": "github"}
		for k, v := range more {
			b[k] = v
		}
		return b
	}
	bad := r.expect(r.local_("POST", "/api/pools", body(map[string]any{"enterprise": "acme inc"})), 400)
	if f := bad.body["fields"].(map[string]any); !strings.Contains(f["enterprise"].(string), "github.com/enterprises/NAME") {
		t.Fatalf("not a slug: %s", bad.raw)
	}
	bad = r.expect(r.local_("POST", "/api/pools", body(map[string]any{"enterprise": "acme-inc"})), 400)
	if f := bad.body["fields"].(map[string]any); !strings.Contains(f["usageToken"].(string), "manage_billing:enterprise") {
		t.Fatalf("without a token: %s", bad.raw)
	}
	added := r.expect(r.local_("POST", "/api/pools", body(map[string]any{"enterprise": "acme-inc", "usageToken": "ghp_0123456789abcdefghijklmnop"})), 200)
	p := added.body["pool"].(map[string]any)
	if p["enterprise"] != "acme-inc" || strings.Contains(added.raw, "ghp_") {
		t.Fatalf("added: %s", added.raw)
	}
	stored := func() string {
		var tok []byte
		_ = r.st.View(func(tx *store.Tx) error { tok, _ = box.Get(tx, UsageTokenName(2)); return nil })
		return string(tok)
	}
	if stored() != "ghp_0123456789abcdefghijklmnop" {
		t.Fatalf("token: %q", stored())
	}
	list := r.expect(r.local_("GET", "/api/pools", nil), 200)
	if v := list.body["pools"].([]any)[0].(map[string]any); v["hasUsageToken"] != true || v["ownerType"] != "Organization" {
		t.Fatalf("view: %s", list.raw)
	}
	// Another change keeps the token; another kind of budget forgets the enterprise.
	r.expect(r.local_("PATCH", "/api/pools/1", map[string]any{"max": 7}), 200)
	changed := r.expect(r.local_("PATCH", "/api/pools/1", map[string]any{"budgetKind": "dollars", "budgetUsd": 50}), 200)
	if p := changed.body["pool"].(map[string]any); p["enterprise"] != "" {
		t.Fatalf("enterprise kept: %s", changed.raw)
	}
}

// fakeCircle stands in for CircleCI.
type fakeCircle struct {
	setups  []string
	lookups int
	checked string
}

func (f *fakeCircle) ServeHTTP(w http.ResponseWriter, r *http.Request) {}
func (f *fakeCircle) Check(_ context.Context, p model.Pool) RelayCheck {
	f.checked = p.CircleCI.Project
	return RelayCheck{Problems: []string{}}
}
func (f *fakeCircle) Lookup(_ context.Context, c model.CircleCIPool, token string) (model.CircleCIPool, error) {
	f.lookups++
	switch {
	case token != "CCIPAT_good_0123456789abcdef" && token != "CCIPAT_jo_0123456789abcdefgh":
		return c, FieldError{Field: "circleToken", Message: "CircleCI does not accept this token"}
	case c.Project == "gh/acme/missing":
		return c, FieldError{Field: "project", Message: "CircleCI does not show the project gh/acme/missing"}
	}
	c.OrgID, c.ProjectID = "11111111-2222-3333-4444-555555555555", "66666666-7777-8888-9999-000000000000"
	return c, nil
}
func (f *fakeCircle) Config() string { return "version: 2.1\n" }
func (f *fakeCircle) Me(_ context.Context, token string) (CircleAccount, error) {
	switch token {
	case "CCIPAT_good_0123456789abcdef":
		return CircleAccount{Login: "mia", Orgs: []string{"gh/acme"}}, nil
	case "CCIPAT_jo_0123456789abcdefgh":
		return CircleAccount{Login: "jo", Orgs: []string{"gh/jo"}}, nil
	}
	return CircleAccount{}, FieldError{Field: "circleToken", Message: "CircleCI does not accept this token"}
}
func (f *fakeCircle) Setup(ctx context.Context, repo, token string) (model.CircleCIPool, error) {
	f.setups = append(f.setups, repo)
	return f.Lookup(ctx, model.CircleCIPool{Project: "gh/" + repo}, token)
}

func TestCircleCIPools(t *testing.T) {
	r := newRig(t, false)
	circle := &fakeCircle{}
	r.srv.d.Relay, r.srv.d.CircleCI = &fakeRelay{}, circle
	box, err := secret.New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	r.srv.d.Box = box
	r.signIn()
	const good = "CCIPAT_good_0123456789abcdef"
	pool := func(more map[string]any) map[string]any {
		b := map[string]any{"name": "CircleCI", "kind": "circleci", "project": "gh/acme/relay", "standard": "large", "large": "xlarge", "runLimitMin": 60}
		for k, v := range more {
			b[k] = v
		}
		return b
	}
	field := func(got resp, name string) string {
		t.Helper()
		f, _ := got.body["fields"].(map[string]any)
		s, _ := f[name].(string)
		return s
	}
	list := r.expect(r.local_("GET", "/api/pools", nil), 200)
	if list.body["circleci"] != true || list.body["circleciConfig"] != "version: 2.1\n" {
		t.Fatalf("list: %s", list.raw)
	}

	for _, c := range []struct {
		body  map[string]any
		field string
		want  string
	}{
		{pool(nil), "circleToken", "Enter a personal API token"},
		{pool(map[string]any{"circleToken": "short"}), "circleToken", "does not look like an API token"},
		{pool(map[string]any{"circleToken": "CCIPAT_bad_0123456789abcdef"}), "circleToken", "does not accept"},
		{pool(map[string]any{"circleToken": good, "project": "acme/relay"}), "project", "slug"},
		{pool(map[string]any{"circleToken": good, "project": "gh/acme/missing"}), "project", "does not show the project"},
		{pool(map[string]any{"circleToken": good, "project": "circleci/x/y"}), "definitionId", "definition"},
		{pool(map[string]any{"circleToken": good, "definitionId": "nope"}), "definitionId", "id of the pipeline definition"},
		{pool(map[string]any{"circleToken": good, "runLimitMin": 0}), "runLimitMin", "plan"},
		{pool(map[string]any{"circleToken": good, "standard": "not a class"}), "standard", "resource class"},
		{pool(map[string]any{"circleToken": good, "budgetKind": "dollars", "budgetUsd": 5}), "budgetKind", "runner minutes or by CircleCI's credits"},
		{pool(map[string]any{"circleToken": good, "budgetKind": "credits"}), "budgetCredits", "30000"},
	} {
		bad := r.expect(r.local_("POST", "/api/pools", c.body), 400)
		if !strings.Contains(field(bad, c.field), c.want) {
			t.Errorf("%v: %s, want %s: %q", c.body, c.field, c.want, bad.raw)
		}
	}

	// Credits are CircleCI's.
	b := map[string]any{"name": "GitHub", "kind": "github", "accountId": 1, "repo": "acme/relay", "standard": "ubuntu-latest", "budgetKind": "credits", "budgetCredits": 100}
	if bad := r.expect(r.local_("POST", "/api/pools", b), 400); !strings.Contains(field(bad, "budgetKind"), "Only pools on CircleCI count credits") {
		t.Fatalf("credits on GitHub: %s", bad.raw)
	}

	// A resource class may be called like a size of CI-Plane's runners.
	added := r.expect(r.local_("POST", "/api/pools", pool(map[string]any{"circleToken": good,
		"budgetKind": "credits", "budgetCredits": 30000})), 200)
	if strings.Contains(added.raw, good) {
		t.Fatal("the token came back")
	}
	p := added.body["pool"].(map[string]any)
	c := p["circleci"].(map[string]any)
	if p["kind"] != "circleci" || p["repo"] != "" || p["accountId"] != 0.0 || p["standard"] != "large" || p["runLimitMin"] != 60.0 ||
		p["budgetKind"] != "credits" || p["budgetCredits"] != 30000.0 ||
		c["projectId"] != "66666666-7777-8888-9999-000000000000" || c["orgId"] != "11111111-2222-3333-4444-555555555555" {
		t.Fatalf("added: %s", added.raw)
	}
	id := int64(p["id"].(float64))
	// The token entered is an account of CircleCI, which the pool uses.
	_ = r.st.View(func(tx *store.Tx) error {
		b, err := box.Get(tx, CircleCIAccountTokenName(1))
		if err != nil || string(b) != good {
			t.Errorf("stored token: %q %v", b, err)
		}
		return nil
	})
	if c["accountId"] != 1.0 {
		t.Fatalf("account of the pool: %v", c)
	}
	list = r.expect(r.local_("GET", "/api/pools", nil), 200)
	if v := list.body["pools"].([]any)[0].(map[string]any); v["hasCircleToken"] != true {
		t.Fatalf("list: %s", list.raw)
	}

	// A change that CircleCI need not know about asks it nothing; a new
	// project does, with the stored token.
	n := circle.lookups
	path := "/api/pools/" + strconv.FormatInt(id, 10)
	r.expect(r.local_("PATCH", path, map[string]any{"max": 3}), 200)
	if circle.lookups != n {
		t.Fatal("asked CircleCI about an unchanged project")
	}
	r.expect(r.local_("PATCH", path, map[string]any{"project": "gh/acme/missing"}), 400)
	if circle.lookups != n+1 {
		t.Fatal("did not ask CircleCI about the new project")
	}
	r.expect(r.local_("POST", path+"/check", nil), 200)
	if circle.checked != "gh/acme/relay" {
		t.Fatalf("checked %q", circle.checked)
	}

	// Its runners are removed from where they were started: while one is
	// on it, the pool keeps its provider and project.
	if err := r.st.Tx(func(tx *store.Tx) error {
		return tx.SaveRunner(model.Runner{ID: "r1", Name: "ci-plane-x-circleci-r1", WorkerID: -id, State: model.RunnerBusy, CreatedAt: 1})
	}); err != nil {
		t.Fatal(err)
	}
	bad := r.expect(r.local_("PATCH", path, map[string]any{"kind": "github", "accountId": 1, "repo": "acme/relay", "standard": "ubuntu-latest"}), 400)
	if !strings.Contains(field(bad, "kind"), "Runners are on this pool") {
		t.Fatalf("kind with runners: %s", bad.raw)
	}
	bad = r.expect(r.local_("PATCH", path, map[string]any{"project": "gh/acme/other"}), 400)
	if !strings.Contains(field(bad, "project"), "Runners are on this pool") {
		t.Fatalf("project with runners: %s", bad.raw)
	}
	r.expect(r.local_("PATCH", path, map[string]any{"max": 4}), 200)
	if err := r.st.Tx(func(tx *store.Tx) error {
		return tx.SaveRunner(model.Runner{ID: "r1", Name: "ci-plane-x-circleci-r1", WorkerID: -id, State: model.RunnerRemoved, CreatedAt: 1})
	}); err != nil {
		t.Fatal(err)
	}

	// Removed with its token.
	r.expect(r.local_("DELETE", path, nil), 200)
	_ = r.st.View(func(tx *store.Tx) error {
		if _, err := box.Get(tx, CircleCITokenName(id)); err == nil {
			t.Error("the token outlived its pool")
		}
		return nil
	})
}

// A browser fills a saved token into the token field of another pool: the
// token of one account is refused for another.
func TestUsageTokenOfAnotherAccount(t *testing.T) {
	r := newRig(t, false)
	r.srv.d.Relay = &fakeRelay{}
	box, err := secret.New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	r.srv.d.Box = box
	r.signIn()
	if err := r.st.Tx(func(tx *store.Tx) error {
		if err := tx.SaveRunnerAccount(model.Account{ID: 2, Slug: "ci-plane-runners-acme", Owner: "acme", OwnerType: "Organization", InstallationID: 6}); err != nil {
			return err
		}
		if err := tx.SetRunnerRepos(2, []model.Repo{{ID: 7, FullName: "acme/relay", Private: true}}); err != nil {
			return err
		}
		if err := tx.SaveRunnerAccount(model.Account{ID: 3, Slug: "ci-plane-runners-jo", Owner: "jo", OwnerType: "User", InstallationID: 8}); err != nil {
			return err
		}
		return tx.SetRunnerRepos(3, []model.Repo{{ID: 9, FullName: "jo/relay", Private: true}})
	}); err != nil {
		t.Fatal(err)
	}
	const jos = "github_pat_0123456789abcdefghij_jo"
	r.expect(r.local_("POST", "/api/pools", map[string]any{"name": "Jo", "kind": "github", "accountId": 3, "repo": "jo/relay", "standard": "ubuntu-latest",
		"budgetKind": "free", "usageToken": jos}), 200)
	bad := r.expect(r.local_("POST", "/api/pools", map[string]any{"name": "Acme", "kind": "github", "accountId": 2, "repo": "acme/relay", "standard": "ubuntu-latest",
		"budgetKind": "github", "enterprise": "acme-ent", "usageToken": jos}), 400)
	if !strings.Contains(bad.raw, "This is the token that reads the billing of jo") {
		t.Fatalf("token of another account: %s", bad.raw)
	}
	// The same account may enter its token again.
	r.expect(r.local_("PATCH", "/api/pools/1", map[string]any{"usageToken": jos}), 200)
}

// A pool needs nothing but its kind and its repository: CI-Plane fills in the
// rest, commits CircleCI's config and sets the project up.
func TestPoolByRepositoryOnly(t *testing.T) {
	r := newRig(t, false)
	relay, circle := &fakeRelay{}, &fakeCircle{}
	r.srv.d.Relay, r.srv.d.CircleCI = relay, circle
	box, err := secret.New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	r.srv.d.Box = box
	r.signIn()
	if err := r.st.Tx(func(tx *store.Tx) error {
		if err := tx.SaveRunnerAccount(model.Account{ID: 2, Slug: "ci-plane-runners-acme", Owner: "acme", OwnerType: "Organization", InstallationID: 6}); err != nil {
			return err
		}
		if err := tx.SaveRunnerAccount(model.Account{ID: 3, Slug: "ci-plane-runners-jo", Owner: "jo", OwnerType: "User", InstallationID: 8}); err != nil {
			return err
		}
		if err := tx.SetRunnerRepos(3, []model.Repo{{ID: 9, FullName: "jo/circle", Private: true}}); err != nil {
			return err
		}
		return tx.SetRunnerRepos(2, []model.Repo{{ID: 7, FullName: "acme/relay", Private: true}, {ID: 8, FullName: "acme/circle", Private: true}})
	}); err != nil {
		t.Fatal(err)
	}
	const good = "CCIPAT_good_0123456789abcdef"

	gh := r.expect(r.local_("POST", "/api/pools", map[string]any{"kind": "github", "accountId": 2, "repo": "acme/relay"}), 200).body["pool"].(map[string]any)
	if gh["name"] != "GitHub (acme)" || gh["standard"] != "ubuntu-latest" || gh["budgetKind"] != "free" || gh["tier"] != 9.0 || gh["max"] != 5.0 {
		t.Fatalf("GitHub pool: %v", gh)
	}

	// CircleCI without a token says so; with one, the config goes into the
	// repository and the project is set up.
	bad := r.expect(r.local_("POST", "/api/pools", map[string]any{"kind": "circleci", "accountId": 2, "repo": "acme/circle"}), 400)
	if !strings.Contains(bad.raw, "circleToken") || len(relay.written) != 0 {
		t.Fatalf("without a token: %s %v", bad.raw, relay.written)
	}
	cc := r.expect(r.local_("POST", "/api/pools", map[string]any{"kind": "circleci", "accountId": 2, "repo": "acme/circle", "circleToken": good}), 200).body["pool"].(map[string]any)
	c := cc["circleci"].(map[string]any)
	if cc["name"] != "CircleCI (acme)" || cc["repo"] != "acme/circle" || cc["accountId"] != 2.0 || c["project"] != "gh/acme/circle" || c["projectId"] == "" ||
		cc["budgetKind"] != "credits" || cc["budgetCredits"] != 30000.0 || cc["runLimitMin"] != 60.0 || cc["standard"] != "medium" || cc["large"] != "large" {
		t.Fatalf("CircleCI pool: %v", cc)
	}
	if fmt.Sprint(relay.written) != "[2 acme/circle .circleci/config.yml]" || fmt.Sprint(circle.setups) != "[acme/circle]" {
		t.Fatalf("written %v, set up %v", relay.written, circle.setups)
	}
	list := r.expect(r.local_("GET", "/api/pools", nil), 200)
	if as := list.body["circleciAccounts"].([]any); len(as) != 1 || as[0].(map[string]any)["login"] != "mia" || as[0].(map[string]any)["id"] != 1.0 {
		t.Fatalf("accounts: %v", as)
	}

	// A personal account needs no token of GitHub for a pool on CircleCI,
	// whose budget is CircleCI's.
	jo := r.expect(r.local_("POST", "/api/pools", map[string]any{"kind": "circleci", "accountId": 3, "repo": "jo/circle"}), 200).body["pool"].(map[string]any)
	r.expect(r.local_("DELETE", fmt.Sprintf("/api/pools/%v", jo["id"]), nil), 200)

	// A second one needs no token, and gets a name of its own.
	cc2 := r.expect(r.local_("POST", "/api/pools", map[string]any{"kind": "circleci", "accountId": 2, "repo": "acme/circle"}), 200).body["pool"].(map[string]any)
	if cc2["name"] != "CircleCI (acme) 2" {
		t.Fatalf("second: %v", cc2)
	}
	// One repository serves a pool of GitHub-hosted runners and one on
	// CircleCI at once: each has its file there, and only GitHub bills
	// GitHub's minutes.
	both := r.expect(r.local_("POST", "/api/pools", map[string]any{"kind": "circleci", "accountId": 2, "repo": "acme/relay"}), 200).body["pool"].(map[string]any)
	if both["repo"] != "acme/relay" || gh["repo"] != "acme/relay" {
		t.Fatalf("both on one repository: %v %v", gh, both)
	}
	r.expect(r.local_("DELETE", fmt.Sprintf("/api/pools/%v", both["id"]), nil), 200)

	// A repository whose config CI-Plane may not write says why.
	relay.writeErr = FieldError{Field: "repo", Message: "give the GitHub App of acme Contents and Workflows"}
	bad = r.expect(r.local_("POST", "/api/pools", map[string]any{"kind": "circleci", "accountId": 2, "repo": "acme/relay"}), 400)
	if !strings.Contains(bad.raw, "Contents and Workflows") {
		t.Fatalf("may not write: %s", bad.raw)
	}

	// A second account of CircleCI, of another person: a pool whose
	// repository is in an organisation that account sees takes it, and a
	// pool may name the account it uses.
	relay.writeErr = nil
	if got := r.expect(r.local_("POST", "/api/circleci-accounts", map[string]any{"token": "CCIPAT_jo_0123456789abcdefgh"}), 200); got.body["account"].(map[string]any)["id"] != 2.0 {
		t.Fatalf("second account: %s", got.raw)
	}
	r.expect(r.local_("POST", "/api/circleci-accounts", map[string]any{"token": "CCIPAT_bad_0123456789abcdef"}), 400)
	jo2 := r.expect(r.local_("POST", "/api/pools", map[string]any{"kind": "circleci", "accountId": 3, "repo": "jo/circle"}), 200).body["pool"].(map[string]any)
	if a := jo2["circleci"].(map[string]any)["accountId"]; a != 2.0 {
		t.Fatalf("jo's pool uses account %v, want jo's 2", a)
	}
	chosen := r.expect(r.local_("POST", "/api/pools", map[string]any{"kind": "circleci", "accountId": 3, "repo": "jo/circle", "circleAccountId": 1}), 200).body["pool"].(map[string]any)
	if a := chosen["circleci"].(map[string]any)["accountId"]; a != 1.0 {
		t.Fatalf("chosen account: %v", a)
	}
	list = r.expect(r.local_("GET", "/api/pools", nil), 200)
	for _, x := range list.body["pools"].([]any) {
		v := x.(map[string]any)
		if v["id"] == jo2["id"] && v["circleAccount"] != "jo" {
			t.Fatalf("view: %v", v)
		}
	}

	// An account stays while a pool needs it.
	r.expect(r.local_("DELETE", "/api/circleci-accounts/2", nil), 409)
	r.expect(r.local_("DELETE", "/api/circleci-accounts/1", nil), 409)
	for _, p := range []map[string]any{cc, cc2, jo2, chosen} {
		r.expect(r.local_("DELETE", fmt.Sprintf("/api/pools/%v", p["id"]), nil), 200)
	}
	r.expect(r.local_("DELETE", "/api/circleci-accounts/2", nil), 200)
	r.expect(r.local_("DELETE", "/api/circleci-accounts/1", nil), 200)
	r.expect(r.local_("DELETE", "/api/circleci-accounts/1", nil), 404)
}

// The one account of CircleCI of earlier versions becomes the first of the
// list, with its token.
func TestMigrateCircleAccounts(t *testing.T) {
	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	box, _ := secret.New(make([]byte, 32))
	if err := st.Tx(func(tx *store.Tx) error {
		if err := box.Put(tx, "circleci:account:token", []byte("tok")); err != nil {
			return err
		}
		return tx.Set("circleci.account", []byte("mia"))
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.Tx(MigrateCircleAccounts); err != nil {
		t.Fatal(err)
	}
	if err := st.Tx(MigrateCircleAccounts); err != nil {
		t.Fatal(err)
	}
	_ = st.View(func(tx *store.Tx) error {
		list, err := CircleAccounts(tx)
		if err != nil || len(list) != 1 || list[0].ID != 1 || list[0].Login != "mia" {
			t.Fatalf("accounts: %+v %v", list, err)
		}
		if b, err := box.Get(tx, CircleCIAccountTokenName(1)); err != nil || string(b) != "tok" {
			t.Fatalf("token: %q %v", b, err)
		}
		return nil
	})
}
