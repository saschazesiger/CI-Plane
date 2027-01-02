package github

import (
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/saschazesiger/CI-Plane/internal/engine"
	"github.com/saschazesiger/CI-Plane/internal/model"
	"github.com/saschazesiger/CI-Plane/internal/provider"
	"github.com/saschazesiger/CI-Plane/internal/store"
)

// RelayWorkflowYAML is the relay workflow the person adds to the repository
// of a pool, as .github/workflows/ci-plane-relay.yml. It only calls the
// relay runner workflow of CI-Plane's own repository.
//
//go:embed relay-workflow.yml
var RelayWorkflowYAML string

// relayRunnerRefs are the versions of the relay runner workflow whose runs
// may collect a runner, as the OIDC claim job_workflow_ref names them. The
// workflow is pinned by a tag of CI-Plane's repository, so whoever may change
// ci-plane-relay.yml in a repository can call it, but cannot change what
// runs: a run of anything else is refused.
var relayRunnerRefs = []string{
	"saschazesiger/CI-Plane/.github/workflows/ci-plane-relay-runner.yml@refs/tags/relay-v2",
}

// Relay runs the runners of the pools (model.Pool) on machines of GitHub
// and of other providers of GitHub Actions runners. Starting a runner
// dispatches the relay workflow in the pool's repository with the runner's
// name and the label of the machine; the run proves with its OIDC token who
// it is and collects the runner's configuration and the script that starts
// its containers (ServeHTTP). Its runs are what containers are on a worker.
type Relay struct {
	s *Service
	// PublicURL returns the address under which GitHub reaches CI-Plane,
	// or "" while there is none (no tunnel, or it is down).
	PublicURL func() string
	// Script returns the shell script that starts the containers of a
	// runner, the same one a worker gets. It reads the runner's
	// configuration as the first line of its input.
	Script func(provider.RunnerSpec) string

	oidc *oidcVerifier

	mu       sync.Mutex
	recent   map[string]time.Time // dispatched, by runner name, until its run shows
	branches map[string]string    // default branch, by repository
}

const (
	// relayRecent is how long a dispatched run counts as running while
	// GitHub does not list it yet.
	relayRecent = 2 * time.Minute
	// relayWindow is how far back the runs of the relay workflow are
	// looked at. A run is queued for at most a day and runs for at most
	// six hours (timeout-minutes of the workflow).
	relayWindow = 31 * time.Hour
	// relayRecollect is how long the run that collected a runner may
	// collect it again, in case the answer was lost on the way.
	relayRecollect = 5 * time.Minute
	// relayIdleMinutes is how long the runner on GitHub waits for a job
	// before it stops by itself, so that a runner nobody needs does not
	// use minutes for hours while CI-Plane is away.
	relayIdleMinutes = 20
)

// NewRelay creates the relay on top of the service.
func NewRelay(s *Service, publicURL func() string) *Relay {
	return &Relay{
		s: s, PublicURL: publicURL,
		oidc:     newOIDCVerifier(actionsIssuer, s.HTTP, s.now),
		recent:   map[string]time.Time{},
		branches: map[string]string{},
	}
}

func pendingName(runner string) string { return "relay:" + runner }

// relayPending is a runner of the relay, stored sealed from its dispatch
// until it is removed.
type relayPending struct {
	JITConfig   string `json:"jitconfig"`
	At          int64  `json:"at"`        // when the workflow was dispatched, Unix ms
	Machine     string `json:"machine"`   // runs-on label of the machine it was dispatched for
	Hosted      bool   `json:"hosted"`    // the machine must be one of GitHub's own
	Image       string `json:"image"`     // of the runner
	DindImage   string `json:"dindImage"` // of its Docker daemon
	RepoID      int64  `json:"repoId"`    // the repository of the pool it was dispatched in
	Repo        string `json:"repo"`
	AccountID   int64  `json:"accountId"`   // the app that dispatched it; 0 before runner accounts
	CollectedBy string `json:"collectedBy"` // run id that collected it
	CollectedAt int64  `json:"collectedAt"`
}

// relayRepo is a repository with the app that starts runs in it.
type relayRepo struct {
	model.Repo
	account model.Account
}

// apps lists the apps that may start the relay workflow with the
// repositories each one sees: the runner accounts first, then the accounts
// of the repository integration.
func apps(tx *store.Tx) ([]relayRepo, error) {
	var out []relayRepo
	runnerAccs, err := tx.RunnerAccounts()
	if err != nil {
		return nil, err
	}
	for _, a := range runnerAccs {
		repos, err := tx.RunnerRepos(a.ID)
		if err != nil {
			return nil, err
		}
		for _, p := range repos {
			out = append(out, relayRepo{Repo: p, account: a})
		}
	}
	accs, err := tx.Accounts()
	if err != nil {
		return nil, err
	}
	byID := map[int64]model.Account{}
	for _, a := range accs {
		byID[a.ID] = a
	}
	repos, err := tx.Repos(0)
	if err != nil {
		return nil, err
	}
	for _, p := range repos {
		if a, ok := byID[p.AccountID]; ok {
			out = append(out, relayRepo{Repo: p, account: a})
		}
	}
	return out, nil
}

// find looks a repository up among those the app of an account sees: by
// id, or by name if id is 0. A pool of an earlier version has no account
// (0): then any app that sees the repository will do, those of the
// repository integration first, as before. Its errors say what the person
// has to do.
func (r *Relay) find(accountID, id int64, name string) (relayRepo, error) {
	var out relayRepo
	err := r.s.st.View(func(tx *store.Tx) error {
		all, err := apps(tx)
		if err != nil {
			return err
		}
		match := func(p relayRepo) bool {
			return (id != 0 && p.ID == id) || (id == 0 && strings.EqualFold(p.FullName, name))
		}
		if accountID == 0 {
			// The integration first: before runner accounts existed, its
			// apps started the runs of every pool.
			for i := len(all) - 1; i >= 0; i-- {
				if match(all[i]) {
					out = all[i]
					break
				}
			}
		} else {
			for _, p := range all {
				if p.account.ID == accountID && match(p) {
					out = p
					break
				}
			}
		}
		if out.ID == 0 {
			var acc model.Account
			if accountID != 0 {
				if acc, err = tx.RunnerAccount(accountID); errors.Is(err, store.ErrNotFound) {
					acc, err = tx.Account(accountID)
				}
				if err != nil {
					return errors.New("the account that starts the runners of this pool is not connected any more; choose another one for the pool on the Pools page")
				}
			}
			switch {
			case acc.ID != 0 && acc.InstallationID == 0:
				return fmt.Errorf("the GitHub App %s is not installed; install it on %s under Pools", acc.Slug, acc.Owner)
			case acc.ID != 0 && name != "":
				return fmt.Errorf("the GitHub App %s does not see the repository %s; choose it for the app with \"Choose repositories on GitHub\" on the Pools page", acc.Slug, name)
			case acc.ID != 0:
				return fmt.Errorf("the GitHub App %s does not see this repository any more; choose it for the app again with \"Choose repositories on GitHub\" on the Pools page", acc.Slug)
			case name == "":
				return errors.New("CI-Plane does not see this repository any more: install the GitHub App on it again")
			}
			return fmt.Errorf("CI-Plane does not see the repository %s any more: install the GitHub App of %s on it", name, ownerOf(name))
		}
		if out.account.InstallationID == 0 {
			return fmt.Errorf("the GitHub App of %s is not installed any more; install it again", out.account.Owner)
		}
		return nil
	})
	return out, err
}

// repo is the repository of a pool, checked for starting runners in it.
// Pools start their runners only through the apps of accounts for runners,
// never through those of the repository integration, which are for the
// jobs CI-Plane runs: a pool of another app, or of an earlier version
// without one, uses the account for runners that sees its repository.
func (r *Relay) repo(accountID int64, name string) (relayRepo, error) {
	if name == "" {
		return relayRepo{}, errors.New("the pool has no repository; choose one on the Pools page")
	}
	rr, err := r.find(accountID, 0, name)
	switch {
	case err == nil && rr.account.Runners:
	case err != nil && r.isRunnerAccount(accountID):
		return rr, err
	default:
		alt, ok := r.runnerApp(name)
		if ok {
			// The pool moves there for good, with what reads its billing.
			if err := r.s.adoptPools(); err != nil {
				r.s.logf("relay: move pools to accounts for runners: %v", err)
			}
		}
		if !ok {
			return relayRepo{}, fmt.Errorf("pools start their runners only through an account for runners: connect %s under Pools, Connections, and install its app on %s; the pool moves to it by itself",
				ownerOf(name), name)
		}
		rr = alt
	}
	if !rr.Private {
		return rr, fmt.Errorf("the repository %s is public; use a private one for a pool, because its runs show the names of your runners", rr.FullName)
	}
	return rr, nil
}

func (r *Relay) isRunnerAccount(id int64) bool {
	if id == 0 {
		return false
	}
	err := r.s.st.View(func(tx *store.Tx) error {
		_, err := tx.RunnerAccount(id)
		return err
	})
	return err == nil
}

// runnerApp finds the account for runners whose app sees a repository.
func (r *Relay) runnerApp(name string) (relayRepo, bool) {
	var out relayRepo
	_ = r.s.st.View(func(tx *store.Tx) error {
		accs, err := tx.RunnerAccounts()
		if err != nil {
			return err
		}
		for _, a := range accs {
			repos, err := tx.RunnerRepos(a.ID)
			if err != nil {
				return err
			}
			for _, p := range repos {
				if strings.EqualFold(p.FullName, name) && a.InstallationID != 0 && out.ID == 0 {
					out = relayRepo{Repo: p, account: a}
				}
			}
		}
		return nil
	})
	return out, out.ID != 0
}

func ownerOf(full string) string {
	owner, _, _ := strings.Cut(full, "/")
	return owner
}

func (r *Relay) workflowPath(repo string) (string, error) {
	p, err := repoPath(repo)
	if err != nil {
		return "", err
	}
	return p + "/actions/workflows/" + url.PathEscape(WorkflowFile), nil
}

// defaultBranch is the branch the workflow is dispatched on.
func (r *Relay) defaultBranch(ctx context.Context, rr relayRepo) (string, error) {
	r.mu.Lock()
	b := r.branches[rr.FullName]
	r.mu.Unlock()
	if b != "" {
		return b, nil
	}
	p, err := repoPath(rr.FullName)
	if err != nil {
		return "", err
	}
	var out struct {
		DefaultBranch string `json:"default_branch"`
	}
	if _, err := r.s.getJSON(ctx, call{method: http.MethodGet, path: p, auth: authInstallation, account: rr.AccountID}, &out); err != nil {
		return "", passing(err)
	}
	if out.DefaultBranch == "" {
		return "", fmt.Errorf("the repository %s has no default branch; push the relay workflow to it first", rr.FullName)
	}
	r.mu.Lock()
	r.branches[rr.FullName] = out.DefaultBranch
	r.mu.Unlock()
	return out.DefaultBranch, nil
}

// passing marks err as passing if it says nothing about the pool: GitHub's
// rate limit, a network error, an error of GitHub's own.
func passing(err error) error {
	var rl *RateLimitError
	if errors.As(err, &rl) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return provider.Passing(err)
	}
	if st := statusOf(err); st == 0 || st >= 500 || st == http.StatusTooManyRequests {
		return provider.Passing(err)
	}
	return err
}

// Start implements provider.Hosts: it dispatches the relay workflow for the
// runner. A run left of an earlier start under the same name is stopped
// first, so it can be repeated.
func (r *Relay) Start(ctx context.Context, _ model.Worker, spec provider.RunnerSpec) error {
	var pool model.Pool
	if err := r.s.st.View(func(tx *store.Tx) error {
		var err error
		pool, err = tx.Pool(spec.Pool)
		return err
	}); err != nil {
		return fmt.Errorf("the pool of the runner is gone: %w", err)
	}
	rr, err := r.repo(pool.AccountID, pool.Repo)
	if err != nil {
		return err
	}
	if spec.Machine == "" {
		return errors.New("the pool has no machine for a job of this size; enter one on the Pools page")
	}
	base := ""
	if r.PublicURL != nil {
		base = strings.TrimRight(r.PublicURL(), "/")
	}
	if !strings.HasPrefix(base, "https://") {
		return provider.Passing(errors.New("the Cloudflare tunnel is not connected, so the relay workflow could not reach CI-Plane; check it under Settings"))
	}
	// A run left of an earlier start of this runner is stopped first.
	if old, ok := r.pending(spec.Name); ok {
		if err := r.stop(ctx, rr, spec.Name, time.UnixMilli(old.At), false); err != nil {
			return err
		}
	}
	branch, err := r.defaultBranch(ctx, rr)
	if err != nil {
		return err
	}
	now := r.s.now()
	b, _ := json.Marshal(relayPending{JITConfig: spec.JITConfig, At: now.UnixMilli(), Machine: spec.Machine, Hosted: pool.Kind == KindGitHub,
		Image: spec.Image, DindImage: spec.DindImage, RepoID: rr.ID, Repo: rr.FullName, AccountID: rr.account.ID})
	if err := r.s.st.Tx(func(tx *store.Tx) error { return r.s.box.Put(tx, pendingName(spec.Name), b) }); err != nil {
		return err
	}
	wf, err := r.workflowPath(rr.FullName)
	if err != nil {
		return err
	}
	// Once: a dispatch that is repeated starts two runs. If the answer is
	// lost, the engine starts again, which stops what this one started.
	_, err = r.s.do(ctx, call{
		method: http.MethodPost, path: wf + "/dispatches", auth: authInstallation, account: rr.AccountID, once: true,
		body: map[string]any{"ref": branch, "inputs": map[string]string{"runner": spec.Name, "url": base, "machine": spec.Machine}},
	})
	if err != nil {
		r.drop(spec.Name)
		switch statusOf(err) {
		case http.StatusNotFound:
			if added, ierr := r.installWorkflow(ctx, rr); ierr != nil {
				return ierr
			} else if added {
				// GitHub takes a moment before it starts a workflow that
				// was just added: the engine starts again.
				return provider.Passing(fmt.Errorf("CI-Plane added the relay workflow to %s; the runner starts again in a moment", rr.FullName))
			}
			return fmt.Errorf("the relay workflow .github/workflows/%s is not on the branch %s of %s: add it as the pool shows on the Pools page%s",
				WorkflowFile, branch, rr.FullName, letAdd(rr))
		case http.StatusUnprocessableEntity:
			return fmt.Errorf("GitHub did not start the relay workflow in %s: %w. Replace the workflow with the one the pool shows on the Pools page", rr.FullName, err)
		case http.StatusForbidden:
			if strings.Contains(strings.ToLower(err.Error()), "not accessible by integration") {
				return fmt.Errorf("the GitHub App of %s may not start workflows: give it \"Actions: Read and write\" at %s and accept the new permission on its installation", rr.account.Owner, appPermissionsURL(rr.account))
			}
		}
		return passing(fmt.Errorf("GitHub did not start the relay workflow in %s: %w", rr.FullName, err))
	}
	r.mu.Lock()
	r.recent[spec.Name] = now
	r.mu.Unlock()
	return nil
}

func (r *Relay) pending(name string) (relayPending, bool) {
	var p relayPending
	ok := false
	_ = r.s.st.View(func(tx *store.Tx) error {
		b, err := r.s.box.Get(tx, pendingName(name))
		if err == nil && json.Unmarshal(b, &p) == nil {
			ok = true
		}
		return nil
	})
	return p, ok
}

// drop forgets a runner.
func (r *Relay) drop(name string) {
	_ = r.s.st.Tx(func(tx *store.Tx) error { return r.s.box.Drop(tx, pendingName(name)) })
}

// Remove implements provider.Hosts: the run of the runner is cancelled if it
// still runs, in the repository it was started in, and the runner is
// forgotten.
func (r *Relay) Remove(ctx context.Context, _ model.Worker, name string) error {
	p, ok := r.pending(name)
	if !ok {
		// Never dispatched, removed already, or a run nobody knows: look
		// for it where the pools run theirs.
		return r.stopAnywhere(ctx, name)
	}
	rr, err := r.find(p.AccountID, p.RepoID, p.Repo)
	if err != nil {
		// Neither repository is known any more: there is no run CI-Plane
		// could stop. The runner's registration is gone, so a run that
		// still starts has nothing to run, and it stops by itself.
		r.drop(name)
		return nil
	}
	if err := r.stop(ctx, rr, name, time.UnixMilli(p.At), true); err != nil {
		return err
	}
	r.drop(name)
	r.mu.Lock()
	delete(r.recent, name)
	r.mu.Unlock()
	return nil
}

// stopAnywhere cancels the runs of a name in the repositories of all pools.
func (r *Relay) stopAnywhere(ctx context.Context, name string) error {
	var pools []model.Pool
	if err := r.s.st.View(func(tx *store.Tx) error {
		var err error
		pools, err = tx.Pools()
		return err
	}); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, p := range pools {
		key := strconv.FormatInt(p.AccountID, 10) + "/" + strings.ToLower(p.Repo)
		if p.Repo == "" || !relayed(p) || seen[key] {
			continue
		}
		seen[key] = true
		rr, err := r.find(p.AccountID, 0, p.Repo)
		if err != nil {
			continue
		}
		if err := r.stop(ctx, rr, name, r.s.now().Add(-relayWindow), false); err != nil {
			return err
		}
	}
	return nil
}

// stop cancels the runs of a runner since a time that have not ended. With
// wait, a run dispatched at since that GitHub does not list yet makes stop
// fail, so that it is tried again: such a run cannot be cancelled yet.
func (r *Relay) stop(ctx context.Context, rr relayRepo, name string, since time.Time, wait bool) error {
	runs, err := r.runs(ctx, rr, since)
	if errors.Is(err, errNoWorkflow) {
		return nil // without the workflow there is no run of it
	}
	if err != nil {
		return err
	}
	p, err := repoPath(rr.FullName)
	if err != nil {
		return err
	}
	seen := false
	for _, run := range runs {
		if run.Title != name {
			continue
		}
		if !run.created().Before(since.Add(-time.Minute)) {
			seen = true
		}
		if run.Status == "completed" {
			continue
		}
		_, err := r.s.do(ctx, call{method: http.MethodPost, path: p + "/actions/runs/" + strconv.FormatInt(run.ID, 10) + "/cancel", auth: authInstallation, account: rr.AccountID})
		if err != nil && statusOf(err) != http.StatusConflict { // 409: it ended meanwhile
			return passing(fmt.Errorf("cannot stop the run of %s in %s: %w", name, rr.FullName, err))
		}
	}
	if wait && !seen && r.s.now().Sub(since) < relayRecent {
		return provider.Passing(fmt.Errorf("the run of %s in %s does not show on GitHub yet", name, rr.FullName))
	}
	return nil
}

// relayRun is a run of the relay workflow.
type relayRun struct {
	ID         int64  `json:"id"`
	Title      string `json:"display_title"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	CreatedAt  string `json:"created_at"`
}

func (x relayRun) created() time.Time {
	t, _ := time.Parse(time.RFC3339, x.CreatedAt)
	return t
}

// runs lists the runs of the relay workflow of the last relayWindow,
// newest first. The address stays the same from call to call, so an
// unchanged first page costs nothing of the rate limit.
func (r *Relay) runs(ctx context.Context, rr relayRepo, from time.Time) ([]relayRun, error) {
	wf, err := r.workflowPath(rr.FullName)
	if err != nil {
		return nil, err
	}
	since := r.s.now().Add(-relayWindow)
	// Only runs since the oldest runner that is still there, rounded down to
	// the hour: the address stays the same between listings, so an
	// unchanged answer costs nothing of the rate limit, and the listing
	// stays short in a repository with many runs.
	if !from.IsZero() && from.After(since) {
		since = from.Add(-2 * time.Minute).Truncate(time.Hour)
	}
	created := ">=" + since.UTC().Format("2006-01-02T15:04:05Z")
	r.s.dropConditional(rr.AccountID, wf+"/runs?", "created="+url.QueryEscape(created))
	var all []relayRun
	for page := 1; page <= 20; page++ {
		var out struct {
			Runs []relayRun `json:"workflow_runs"`
		}
		q := url.Values{"event": {"workflow_dispatch"}, "per_page": {"100"}, "page": {strconv.Itoa(page)}, "created": {created}}
		_, err := r.s.getJSON(ctx, call{method: http.MethodGet, path: wf + "/runs?" + q.Encode(), auth: authInstallation, account: rr.AccountID, conditional: true}, &out)
		if err != nil {
			if statusOf(err) == http.StatusNotFound {
				return nil, fmt.Errorf("%w: .github/workflows/%s is not in %s", errNoWorkflow, WorkflowFile, rr.FullName)
			}
			return nil, passing(err)
		}
		all = append(all, out.Runs...)
		if len(out.Runs) < 100 {
			return all, nil
		}
		if c := out.Runs[len(out.Runs)-1].created(); !c.IsZero() && c.Before(since) {
			return all, nil
		}
	}
	return nil, fmt.Errorf("the relay workflow in %s has more than 2000 runs in %d hours; CI-Plane cannot follow them all", rr.FullName, int(relayWindow.Hours()))
}

// List implements provider.Hosts: the runs of the relay workflow, as the
// runners they run. A run that ended successfully is a runner that exited
// by itself.
func (r *Relay) List(ctx context.Context, _ model.Worker) ([]provider.Container, error) {
	// The repositories with runners of the relay: those of the runners
	// that were dispatched and not removed yet.
	type group struct {
		account int64
		id      int64
		name    string
		oldest  int64 // the earliest dispatch, Unix ms
		names   []string
	}
	groups := map[string]*group{}
	var keys []string
	if err := r.s.st.View(func(tx *store.Tx) error {
		var err error
		keys, err = tx.Keys("secret:" + pendingName(""))
		return err
	}); err != nil {
		return nil, err
	}
	for _, k := range keys {
		name := strings.TrimPrefix(k, "secret:"+pendingName(""))
		p, ok := r.pending(name)
		if !ok {
			continue
		}
		key := strings.ToLower(p.Repo)
		if p.RepoID != 0 {
			key = strconv.FormatInt(p.RepoID, 10)
		}
		key = strconv.FormatInt(p.AccountID, 10) + "/" + key
		g := groups[key]
		if g == nil {
			g = &group{account: p.AccountID, id: p.RepoID, name: p.Repo, oldest: p.At}
			groups[key] = g
		}
		g.oldest = min(g.oldest, p.At)
		g.names = append(g.names, name)
	}
	var runs []relayRun
	unknown := map[string]bool{} // runners whose runs cannot be seen right now
	for _, g := range groups {
		rr, err := r.find(g.account, g.id, g.name)
		var more []relayRun
		if err == nil {
			more, err = r.runs(ctx, rr, time.UnixMilli(g.oldest))
		}
		if err != nil {
			// One repository that cannot be asked must neither hide the
			// runs of the others nor have its own runners judged gone:
			// their state is unknown, and they end like any runner whose
			// job is over, or by the timeouts of the engine.
			r.s.logf("relay: runs of %s: %v", g.name, err)
			for _, n := range g.names {
				unknown[n] = true
			}
			continue
		}
		runs = append(runs, more...)
	}
	r.mu.Lock()
	recent := make(map[string]time.Time, len(r.recent))
	for k, v := range r.recent {
		recent[k] = v
	}
	r.mu.Unlock()
	by := map[string]provider.Container{}
	for _, run := range runs {
		if !strings.HasPrefix(run.Title, engine.NamePrefix) {
			continue
		}
		// A run older than the latest dispatch of its name was stopped by
		// that dispatch; it says nothing about the runner.
		if at, ok := recent[run.Title]; ok && run.created().Before(at.Add(-time.Minute)) {
			continue
		}
		c := provider.Container{Runner: run.Title, Running: run.Status != "completed"}
		if !c.Running && run.Conclusion != "success" {
			c.ExitCode = 1
		}
		// The run that still runs counts; of ended ones, a successful one.
		if old, ok := by[run.Title]; ok && (old.Running || (!c.Running && old.ExitCode == 0)) {
			continue
		}
		by[run.Title] = c
	}
	for n := range unknown {
		by[n] = provider.Container{Runner: n, Running: true}
	}
	// A run GitHub does not list yet was only just dispatched.
	now := r.s.now()
	r.mu.Lock()
	for name, at := range r.recent {
		_, listed := by[name]
		switch {
		case listed || now.Sub(at) > relayRecent:
			delete(r.recent, name)
		default:
			by[name] = provider.Container{Runner: name, Running: true}
		}
	}
	r.mu.Unlock()
	out := make([]provider.Container, 0, len(by))
	for _, c := range by {
		out = append(out, c)
	}
	return out, nil
}

// Status implements provider.Hosts. The relay is there while CI-Plane can be
// reached from outside; whether GitHub runs the workflow shows when it is
// tried.
func (r *Relay) Status(int64) provider.Status {
	if r.PublicURL == nil || !strings.HasPrefix(r.PublicURL(), "https://") {
		return provider.Status{Error: "the Cloudflare tunnel is not connected, so the relay workflow could not reach CI-Plane"}
	}
	return provider.Status{Connected: true, At: r.s.now().UnixMilli()}
}

// Check implements provider.Provider: it says what keeps a pool from
// working, and where the relay workflow can be added if it is missing.
func (r *Relay) Check(ctx context.Context, p model.Pool) provider.Check {
	out := provider.Check{Problems: []string{}}
	if r.PublicURL == nil || !strings.HasPrefix(r.PublicURL(), "https://") {
		out.Problems = append(out.Problems, "The Cloudflare tunnel is not set up or not connected, so the relay workflow could not reach CI-Plane. Check it under Settings.")
	}
	rr, err := r.repo(p.AccountID, p.Repo)
	if err != nil {
		out.Problems = append(out.Problems, upper(err.Error())+".")
		return out
	}
	// The app must be allowed to start workflows; apps created by early
	// versions of CI-Plane may only read Actions.
	var inst struct {
		Permissions map[string]string `json:"permissions"`
	}
	ip, _ := repoPath(rr.FullName)
	if _, err := r.s.getJSON(ctx, call{method: http.MethodGet, path: ip + "/installation", auth: authApp, account: rr.AccountID}, &inst); err == nil && inst.Permissions["actions"] != "write" {
		out.Problems = append(out.Problems, fmt.Sprintf("The GitHub App of %s may not start workflows. Give it \"Actions: Read and write\" at %s and accept the new permission on its installation.", rr.account.Owner, appPermissionsURL(rr.account)))
	}
	wf, err := r.workflowPath(rr.FullName)
	if err != nil {
		out.Problems = append(out.Problems, upper(err.Error())+".")
		return out
	}
	var info struct {
		State string `json:"state"`
	}
	_, err = r.s.getJSON(ctx, call{method: http.MethodGet, path: wf, auth: authInstallation, account: rr.AccountID}, &info)
	switch {
	case statusOf(err) == http.StatusNotFound:
		added, ierr := r.installWorkflow(ctx, rr)
		if added {
			break // CI-Plane added it just now
		}
		if ierr != nil {
			out.Problems = append(out.Problems, upper(ierr.Error())+".")
		}
		out.Problems = append(out.Problems, fmt.Sprintf("The relay workflow is not in %s. Add it as .github/workflows/%s on the default branch%s.", rr.FullName, WorkflowFile, letAdd(rr)))
		if branch, err := r.defaultBranch(ctx, rr); err == nil {
			segs := strings.Split(branch, "/")
			for i := range segs {
				segs[i] = url.PathEscape(segs[i])
			}
			out.AddURL = r.s.WebURL + "/" + rr.FullName + "/new/" + strings.Join(segs, "/") + "?" + url.Values{
				"filename": {".github/workflows/" + WorkflowFile}, "value": {workflowBody()},
			}.Encode()
		}
	case err != nil:
		out.Problems = append(out.Problems, "GitHub could not be asked about the relay workflow: "+err.Error()+".")
	case info.State != "active":
		out.Problems = append(out.Problems, fmt.Sprintf("The relay workflow in %s is disabled (%s). Enable it under Actions in the repository.", rr.FullName, info.State))
	}
	return out
}

// letAdd says how the app of a runner account may add the relay workflow
// itself; "" for an app of the repository integration, which is installed
// on more than the relay repository and gets no such right.
func letAdd(rr relayRepo) string {
	if !rr.account.Runners {
		return ""
	}
	return fmt.Sprintf(", or give the GitHub App of %s \"Contents\" and \"Workflows\" (Read and write) at %s and accept them on its installation, so that CI-Plane adds it itself",
		rr.account.Owner, appPermissionsURL(rr.account))
}

// installWorkflow writes the relay workflow into the repository of a pool,
// on its default branch, when the app that starts its runs may: an app of a
// runner account created now may write contents and workflows, and is
// installed on the relay repository only. A file that is there already is
// replaced if it is not CI-Plane's. It reports whether CI-Plane added or
// replaced it; false without an error when the app may not.
func (r *Relay) installWorkflow(ctx context.Context, rr relayRepo) (bool, error) {
	return r.writeFile(ctx, rr, ".github/workflows/"+WorkflowFile, RelayWorkflowYAML, "CI-Plane's relay workflow", func(string) bool { return true })
}

// errMayNotWrite is an app that may not write files into a repository.
var errMayNotWrite = errors.New("the app may not write files")

// writeFile writes a file of CI-Plane's into the repository of a pool, on
// its default branch, when the app may. A different file at the path is
// replaced only if replace says so; otherwise writeFile fails. It reports
// whether it wrote the file; false without an error when the file is as
// it should be, or the app may not write it.
func (r *Relay) writeFile(ctx context.Context, rr relayRepo, path, content, what string, replace func(old string) bool) (bool, error) {
	p, err := repoPath(rr.FullName)
	if err != nil {
		return false, err
	}
	var inst struct {
		Permissions map[string]string `json:"permissions"`
	}
	if _, err := r.s.getJSON(ctx, call{method: http.MethodGet, path: p + "/installation", auth: authApp, account: rr.AccountID}, &inst); err != nil {
		return false, passing(err)
	}
	if inst.Permissions["contents"] != "write" || inst.Permissions["workflows"] != "write" {
		return false, nil
	}
	segs := strings.Split(path, "/")
	for i := range segs {
		segs[i] = url.PathEscape(segs[i])
	}
	api := p + "/contents/" + strings.Join(segs, "/")
	var cur struct {
		SHA     string `json:"sha"`
		Content string `json:"content"`
	}
	_, err = r.s.getJSON(ctx, call{method: http.MethodGet, path: api, auth: authInstallation, account: rr.AccountID}, &cur)
	switch {
	case statusOf(err) == http.StatusNotFound:
		cur.SHA = "" // not there, or the repository is empty
	case err != nil:
		return false, passing(fmt.Errorf("GitHub could not say whether %s is in %s: %w", path, rr.FullName, err))
	default:
		have, _ := base64.StdEncoding.DecodeString(strings.ReplaceAll(cur.Content, "\n", ""))
		if string(have) == content {
			return false, nil
		}
		if !replace(string(have)) {
			return false, fmt.Errorf("%s has a %s of its own that is not CI-Plane's; use a repository of its own for CI-Plane", rr.FullName, path)
		}
	}
	// Without a branch: the default branch, also in an empty repository.
	body := map[string]any{"message": "Add " + what, "content": base64.StdEncoding.EncodeToString([]byte(content))}
	if cur.SHA != "" {
		body["message"], body["sha"] = "Update "+what, cur.SHA
	}
	if _, err := r.s.do(ctx, call{method: http.MethodPut, path: api, auth: authInstallation, account: rr.AccountID, body: body}); err != nil {
		return false, passing(fmt.Errorf("CI-Plane could not add %s to %s: %w", path, rr.FullName, err))
	}
	r.mu.Lock()
	delete(r.branches, rr.FullName) // an empty repository has its first branch now
	r.mu.Unlock()
	r.s.logf("relay: added %s to %s", path, rr.FullName)
	return true, nil
}

// WriteFile writes a file of CI-Plane's into a
// private repository through the app of accountID, which must be allowed
// to; replace says whether a different file there may be replaced.
func (r *Relay) WriteFile(ctx context.Context, accountID int64, repo, path, content, what string, replace func(old string) bool) error {
	rr, err := r.repo(accountID, repo)
	if err != nil {
		return err
	}
	if _, err := r.writeFile(ctx, rr, path, content, what, replace); err != nil {
		return err
	}
	// Written, or as it should be already: unless the app may not.
	var inst struct {
		Permissions map[string]string `json:"permissions"`
	}
	p, _ := repoPath(rr.FullName)
	if _, err := r.s.getJSON(ctx, call{method: http.MethodGet, path: p + "/installation", auth: authApp, account: rr.AccountID}, &inst); err != nil {
		return passing(err)
	}
	if inst.Permissions["contents"] != "write" || inst.Permissions["workflows"] != "write" {
		return fmt.Errorf("%w: give the GitHub App of %s \"Contents\" and \"Workflows\" (Read and write) at %s and accept them on its installation, so that CI-Plane can add %s to %s",
			errMayNotWrite, rr.account.Owner, appPermissionsURL(rr.account), path, rr.FullName)
	}
	return nil
}

// appPermissionsURL is the page where the permissions of an app are edited.
func appPermissionsURL(a model.Account) string {
	if a.IsOrg() {
		return "https://github.com/organizations/" + url.PathEscape(a.Owner) + "/settings/apps/" + url.PathEscape(a.Slug) + "/permissions"
	}
	return "https://github.com/settings/apps/" + url.PathEscape(a.Slug) + "/permissions"
}

func upper(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// workflowBody is the relay workflow without its leading comment, short
// enough to travel in an address.
func workflowBody() string {
	lines := strings.SplitAfter(RelayWorkflowYAML, "\n")
	i := 0
	for i < len(lines) && strings.HasPrefix(lines[i], "#") {
		i++
	}
	return strings.Join(lines[i:], "")
}

// ServeHTTP hands the configuration of its runner to a run of the relay
// workflow: POST with the run's OIDC token as bearer token. It is reachable
// from the internet, so it trusts nothing but the token: it must come from
// the relay workflow on the default branch of the repository the runner was
// started for, started by its GitHub App, and the run's title names the
// runner. Only that run
// gets the configuration, and it may ask again for a few minutes in case
// the answer was lost.
func (r *Relay) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	fail := func(status int, msg string) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
	}
	if req.Method != http.MethodPost {
		fail(http.StatusMethodNotAllowed, "use POST")
		return
	}
	token, ok := strings.CutPrefix(req.Header.Get("Authorization"), "Bearer ")
	if !ok || strings.TrimSpace(token) == "" {
		fail(http.StatusUnauthorized, "send the OIDC token of the run as bearer token")
		return
	}
	ctx := req.Context()
	// The token must be made for this address: a token a run made for
	// another address (given to it by a changed workflow) is no good here.
	base := ""
	if r.PublicURL != nil {
		base = strings.TrimRight(r.PublicURL(), "/")
	}
	if base == "" {
		fail(http.StatusServiceUnavailable, "CI-Plane does not know its public address right now; try again")
		return
	}
	claims, err := r.oidc.verify(ctx, strings.TrimSpace(token), base)
	if err != nil {
		var bad errToken
		if errors.As(err, &bad) {
			fail(http.StatusUnauthorized, bad.msg)
			return
		}
		r.s.logf("relay: verify a token: %v", err)
		fail(http.StatusServiceUnavailable, "CI-Plane cannot check the token right now; try again")
		return
	}
	// Anybody can show a token of some repository: say nothing about ours.
	// The run was started by the app that dispatched it, which the token
	// names as its actor; more than one app may see the repository.
	repoID, _ := strconv.ParseInt(claims.RepositoryID, 10, 64)
	var rr relayRepo
	if repoID != 0 {
		_ = r.s.st.View(func(tx *store.Tx) error {
			all, err := apps(tx)
			for _, p := range all {
				if p.ID != repoID || p.account.InstallationID == 0 {
					continue
				}
				if strings.EqualFold(claims.Actor, p.account.Slug+"[bot]") {
					rr = p
					break
				}
				if rr.ID == 0 {
					rr = p // a run started by someone else: refused below, with the reason
				}
			}
			return err
		})
	}
	if rr.ID == 0 {
		r.s.logf("relay: run %s of %s (%s) by %s asked for a runner of no app CI-Plane knows", claims.RunID, claims.Repository, claims.RepositoryID, claims.Actor)
		fail(http.StatusForbidden, "CI-Plane hands out no runners to this repository")
		return
	}
	if !strings.EqualFold(claims.Repository, rr.FullName) {
		r.s.logf("relay: refused a token of %s (%s)", claims.Repository, claims.RepositoryID)
		fail(http.StatusForbidden, "CI-Plane hands out no runners to this repository")
		return
	}
	branch, err := r.defaultBranch(ctx, rr)
	if err != nil {
		r.s.logf("relay: default branch of %s: %v", rr.FullName, err)
		fail(http.StatusServiceUnavailable, "CI-Plane cannot ask GitHub about the repository right now; try again")
		return
	}
	switch {
	case !strings.EqualFold(claims.WorkflowRef, rr.FullName+"/.github/workflows/"+WorkflowFile+"@refs/heads/"+branch):
		fail(http.StatusForbidden, "only the workflow "+WorkflowFile+" on the branch "+branch+" may collect runners")
		return
	case claims.EventName != "workflow_dispatch" || !strings.EqualFold(claims.Actor, rr.account.Slug+"[bot]"):
		fail(http.StatusForbidden, "only runs that CI-Plane started may collect runners")
		return
	case !slices.Contains(relayRunnerRefs, claims.JobWorkflowRef):
		r.s.logf("relay: refused a run of %s from %s", rr.FullName, claims.JobWorkflowRef)
		fail(http.StatusForbidden, "only the relay runner workflow of CI-Plane may collect runners; replace "+WorkflowFile+" with the one CI-Plane shows")
		return
	}
	// The run's title is the runner's name: GitHub says which run this is.
	p, _ := repoPath(rr.FullName)
	var run relayRun
	if _, err := r.s.getJSON(ctx, call{method: http.MethodGet, path: p + "/actions/runs/" + url.PathEscape(claims.RunID), auth: authInstallation, account: rr.AccountID}, &run); err != nil {
		if statusOf(err) == http.StatusNotFound {
			fail(http.StatusNotFound, "GitHub does not know this run")
			return
		}
		r.s.logf("relay: run %s of %s: %v", claims.RunID, rr.FullName, err)
		fail(http.StatusServiceUnavailable, "CI-Plane cannot ask GitHub about this run right now; try again")
		return
	}
	name := run.Title
	if !strings.HasPrefix(name, engine.NamePrefix) {
		fail(http.StatusNotFound, "no runner waits for this run")
		return
	}
	// The machine is an input of the run, so whoever may change the
	// calling workflow could name another one: the job must run on the
	// machine the runner was dispatched for.
	var jobs struct {
		Jobs []struct {
			Labels []string `json:"labels"`
		} `json:"jobs"`
	}
	if _, err := r.s.getJSON(ctx, call{method: http.MethodGet, path: p + "/actions/runs/" + url.PathEscape(claims.RunID) + "/jobs?per_page=30", auth: authInstallation, account: rr.AccountID}, &jobs); err != nil {
		r.s.logf("relay: jobs of run %s of %s: %v", claims.RunID, rr.FullName, err)
		fail(http.StatusServiceUnavailable, "CI-Plane cannot ask GitHub about this run right now; try again")
		return
	}
	now := r.s.now()
	// A re-run of the run (by a person, with the same run id) is another
	// attempt and gets nothing.
	by := claims.RunID + "/" + claims.RunAttempt
	var cfg relayPending
	err = r.s.st.Tx(func(tx *store.Tx) error {
		b, err := r.s.box.Get(tx, pendingName(name))
		if err != nil {
			return err
		}
		if err := json.Unmarshal(b, &cfg); err != nil {
			return err
		}
		switch {
		case cfg.RepoID != rr.ID && !(cfg.RepoID == 0 && strings.EqualFold(cfg.Repo, rr.FullName)):
			return store.ErrNotFound // a runner of another repository
		case cfg.AccountID != 0 && cfg.AccountID != rr.account.ID:
			return store.ErrNotFound // dispatched by another app
		case !onMachine(jobs.Jobs, cfg.Machine) || (cfg.Hosted && claims.RunnerEnvironment != "github-hosted"):
			return errMachine
		case cfg.CollectedBy == by && now.UnixMilli()-cfg.CollectedAt < relayRecollect.Milliseconds():
			return nil // the same run again: its first answer was lost
		case cfg.CollectedBy != "" || cfg.JITConfig == "":
			return store.ErrNotFound
		case !run.created().IsZero() && run.created().UnixMilli() < cfg.At-5*60_000:
			// Older than the dispatch: not the run CI-Plane started, but a
			// re-run of an earlier one, for instance.
			return errStale
		}
		cfg.CollectedBy, cfg.CollectedAt = by, now.UnixMilli()
		b, _ = json.Marshal(cfg)
		return r.s.box.Put(tx, pendingName(name), b)
	})
	switch {
	case errors.Is(err, store.ErrNotFound):
		fail(http.StatusNotFound, "no runner waits for this run: it was handed out already, or CI-Plane gave it up")
		return
	case errors.Is(err, errMachine):
		r.s.logf("relay: run %s of %s does not run on %s", claims.RunID, rr.FullName, cfg.Machine)
		fail(http.StatusForbidden, "this run is not on the machine CI-Plane started it for")
		return
	case errors.Is(err, errStale):
		fail(http.StatusConflict, "this run is older than the runner it names; CI-Plane started another run for it")
		return
	case err != nil:
		r.s.logf("relay: hand out %s: %v", name, err)
		fail(http.StatusInternalServerError, "CI-Plane could not read the runner's configuration")
		return
	}
	r.s.logf("relay: run %s of %s collected the runner %s", claims.RunID, rr.FullName, name)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	script := ""
	if r.Script != nil {
		script = r.Script(provider.RunnerSpec{Name: name, Image: cfg.Image, DindImage: cfg.DindImage})
		if cfg.Hosted {
			script = makeRoom + script
		}
	}
	_ = json.NewEncoder(w).Encode(map[string]string{"runner": name, "jitconfig": cfg.JITConfig, "script": script})
}

// makeRoom removes the tools GitHub installs on its own machines, in the
// background while the runner starts. They fill most of the disk, no job of
// CI-Plane sees them (it runs in the runner image), and the machine is thrown
// away after the job. Without this a build of a large image runs out of
// disk here and nowhere else. The file is one only GitHub's machines have:
// nothing is removed from any other.
const makeRoom = `if [ -e /imagegeneration ] && sudo -n true 2>/dev/null; then
  nohup sudo -n nice -n 19 ionice -c 3 rm -rf /usr/share/swift /usr/local/.ghcup /usr/share/dotnet /opt/hostedtoolcache /usr/local/lib/android </dev/null >/dev/null 2>&1 &
fi
`

var (
	errStale      = errors.New("stale run")
	errMachine    = errors.New("another machine")
	errNoWorkflow = errors.New("the relay workflow is missing")
)

// onMachine reports whether the jobs of a run ask for the machine with that
// runs-on label and nothing else. A runner dispatched by an earlier
// version has no machine on record and passes.
func onMachine(jobs []struct {
	Labels []string `json:"labels"`
}, machine string) bool {
	if machine == "" {
		return true
	}
	if len(jobs) == 0 {
		return false
	}
	for _, j := range jobs {
		if len(j.Labels) != 1 || j.Labels[0] != machine {
			return false
		}
	}
	return true
}
