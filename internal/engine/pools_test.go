package engine_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/saschazesiger/CI-Plane/internal/engine"
	"github.com/saschazesiger/CI-Plane/internal/model"
	"github.com/saschazesiger/CI-Plane/internal/store"
)

// newPoolRig is a rig with the two sizes of today and the pools run by the
// simulated world.
func newPoolRig(t *testing.T) *rig {
	r := newRig(t)
	r.settings(func(s *model.Settings) {
		def := model.DefaultSettings()
		s.Sizes, s.DefaultSize = def.Sizes, def.DefaultSize
	})
	r.eng.Relay = r.world
	return r
}

// pool adds a pool of GitHub-hosted runners in the given tier.
func (r *rig) pool(name string, tier int, change ...func(*model.Pool)) model.Pool {
	r.t.Helper()
	p := model.Pool{Name: name, Kind: model.PoolGitHub, AccountID: 77, Repo: "acme/relay", Tier: tier, Enabled: true, Max: 5, Standard: "ubuntu-latest"}
	for _, c := range change {
		c(&p)
	}
	must(r.t, r.st.Tx(func(tx *store.Tx) error {
		var err error
		p, err = tx.AddPool(p)
		return err
	}))
	r.world.Connect(p.WorkerID())
	return p
}

func (r *rig) poolRow(id int64) model.Pool {
	r.t.Helper()
	var p model.Pool
	must(r.t, r.st.View(func(tx *store.Tx) error {
		var err error
		p, err = tx.Pool(id)
		return err
	}))
	return p
}

func (r *rig) settings(change func(*model.Settings)) model.Settings {
	r.t.Helper()
	var set model.Settings
	must(r.t, r.st.Tx(func(tx *store.Tx) error {
		var err error
		if set, err = tx.Settings(); err != nil {
			return err
		}
		if change != nil {
			change(&set)
			return tx.SaveSettings(set)
		}
		return nil
	}))
	return set
}

// on returns the runners that are on a pool and not gone.
func (r *rig) on(p model.Pool) []model.Runner {
	var out []model.Runner
	for _, x := range r.active() {
		if x.WorkerID == p.WorkerID() {
			out = append(out, x)
		}
	}
	return out
}

func (r *rig) events(kind string) []string {
	var out []string
	_ = r.st.View(func(tx *store.Tx) error {
		evs, _ := tx.Events(store.EventFilter{})
		for _, e := range evs {
			if e.Kind == kind {
				out = append(out, e.Message)
			}
		}
		return nil
	})
	return out
}

func TestPoolTakesAJobThatWaitedLongEnough(t *testing.T) {
	r := newPoolRig(t)
	w := r.worker("alpha", 1)
	r.world.SetLoad(w.ID, 100) // busy with other work
	p := r.pool("GitHub", 9, func(p *model.Pool) { p.AfterSec = 180 })
	id := r.queue("acme/api", 2)

	r.pass(2)
	j := r.job(id)
	if j.State != model.JobQueued || !strings.Contains(j.Reason, "it goes to GitHub once it has waited 3 minutes") {
		t.Fatalf("before the wait: %s %q", j.State, j.Reason)
	}
	r.advance(120)
	r.pass(2)
	if j = r.job(id); j.State != model.JobQueued {
		t.Fatalf("went to the pool before the wait was over: %s", j.State)
	}
	r.advance(61)
	r.pass(1)
	if j = r.job(id); j.State != model.JobAssigned {
		t.Fatalf("after the wait: %s %q", j.State, j.Reason)
	}
	x := r.runner(j.RunnerID)
	if x.WorkerID != p.WorkerID() || !strings.Contains(x.Name, "-github-") {
		t.Fatalf("runner: %+v", x)
	}
	if got := strings.Join(x.Labels, ","); got != "self-hosted,linux,x64,ci-plane,standard,size-s,size-m" {
		t.Fatalf("labels: %s", got)
	}
	r.pass(1)
	if spec := r.world.Specs[x.Name]; spec.Machine != "ubuntu-latest" || spec.Repo != "acme/relay" || spec.RelayAccount != 77 || spec.MemMB != 0 {
		t.Fatalf("spec: %+v", spec)
	}

	r.run(10)
	if j = r.job(id); j.State != model.JobCompleted || j.Conclusion != "success" {
		t.Fatalf("job: %s %s\n%s", j.State, j.Conclusion, r.timeline(id))
	}
	if x = r.runner(x.ID); x.State != model.RunnerRemoved || x.Failed {
		t.Fatalf("runner: %+v\n%s", x, r.timeline(id))
	}
	if c := r.world.Containers(p.WorkerID()); len(c) != 0 {
		t.Errorf("runs left: %v", c)
	}
	r.clean(w)
	if tl := r.timeline(id); !strings.Contains(tl, "Pool GitHub chosen (tier 9") || !strings.Contains(tl, "ubuntu-latest machine through acme/relay") {
		t.Errorf("timeline does not say where the job went:\n%s", tl)
	}
	// Its time counts against the month, in whole minutes.
	if got := r.poolRow(p.ID); got.UsedSec != 60 || got.Month == "" {
		t.Errorf("used: %+v", got)
	}
}

func TestTiersOrderWorkersAndPools(t *testing.T) {
	r := newPoolRig(t)
	first := r.pool("Free minutes", 1, func(p *model.Pool) { p.Max = 1 })
	w := r.worker("alpha", 2)
	same := r.pool("Same tier", 2)
	last := r.pool("Overflow", 3)

	a := r.queue("acme/api", 50)
	b := r.queue("acme/api", 50)
	r.pass(1)
	// The pool of the lowest tier first, although the worker has room.
	if x := r.runner(r.job(a).RunnerID); x.WorkerID != first.WorkerID() {
		t.Fatalf("first job: %+v", x)
	}
	// It is full: tier 2 next, where nobody had a job yet: the worker first.
	if x := r.runner(r.job(b).RunnerID); x.WorkerID != w.ID {
		t.Fatalf("second job: %+v", x)
	}
	// The worker is busy with other work: the pool of its tier, then the last.
	r.world.SetLoad(w.ID, 100)
	c := r.queue("acme/api", 50)
	r.pass(1)
	if x := r.runner(r.job(c).RunnerID); x.WorkerID != same.WorkerID() {
		t.Fatalf("third job: %+v", x)
	}
	must(t, r.st.Tx(func(tx *store.Tx) error {
		p, _ := tx.Pool(same.ID)
		p.Enabled = false
		return tx.SavePool(p)
	}))
	d := r.queue("acme/api", 50)
	r.pass(1)
	if x := r.runner(r.job(d).RunnerID); x.WorkerID != last.WorkerID() {
		t.Fatalf("fourth job: %+v", x)
	}
	// One listing follows the runs of all pools.
	r.run(60)
	for _, id := range []int64{a, b, c, d} {
		if j := r.job(id); j.State != model.JobCompleted {
			t.Fatalf("job %d: %s\n%s", id, j.State, r.timeline(id))
		}
	}
	if n := len(r.active()); n != 0 {
		t.Fatalf("%d runners left", n)
	}
}

// A job that arrives while a pass reads the store is newer than the pass's
// clock. A pool used at once must still come before a worker of a later
// tier; it once went to the worker, as if it had to wait.
func TestPoolUsedAtOnceTakesAJobNewerThanThePass(t *testing.T) {
	r := newPoolRig(t)
	w := r.worker("late", 3)
	p := r.pool("GitHub", 2)
	id := r.queue("acme/api", 5)
	must(t, r.st.Tx(func(tx *store.Tx) error {
		j, err := tx.Job(id)
		if err != nil {
			return err
		}
		j.WaitingSince = r.clock.Load() + 20
		return tx.SaveJob(j)
	}))
	r.pass(1)
	j := r.job(id)
	if j.State != model.JobAssigned {
		t.Fatalf("job: %s %q", j.State, j.Reason)
	}
	if x := r.runner(j.RunnerID); x.WorkerID != p.WorkerID() {
		t.Fatalf("went to %d, not to the pool (worker %d):\n%s", x.WorkerID, w.ID, r.timeline(id))
	}
}

func TestPoolLimitAndLargeJobs(t *testing.T) {
	r := newPoolRig(t)
	p := r.pool("GitHub", 1, func(p *model.Pool) { p.Max = 1 })
	a := r.queue("acme/api", 3)
	b := r.queue("acme/api", 3)
	large := r.queue("acme/web", 3, "large")
	old := r.queue("acme/web", 3, "size-xl") // a label of earlier versions that means large
	r.pass(2)

	if j := r.job(a); j.State != model.JobAssigned {
		t.Fatalf("first job: %s %q", j.State, j.Reason)
	}
	if j := r.job(b); j.State != model.JobQueued || !strings.Contains(j.Reason, "the 1 runner of GitHub is in use") {
		t.Fatalf("second job: %s %q", j.State, j.Reason)
	}
	// The pool has no machine for large jobs.
	for _, id := range []int64{large, old} {
		if j := r.job(id); j.State != model.JobQueued || j.Size != model.SizeLarge || strings.Contains(j.Reason, "GitHub") {
			t.Fatalf("large job: %s %s %q", j.State, j.Size, j.Reason)
		}
	}
	r.run(20)
	if r.job(a).State != model.JobCompleted || r.job(b).State != model.JobCompleted {
		t.Fatalf("jobs: %s %s\n%s", r.job(a).State, r.job(b).State, r.timeline(b))
	}
	// With a machine for them, large jobs go there, on that machine.
	must(t, r.st.Tx(func(tx *store.Tx) error {
		cur, _ := tx.Pool(p.ID)
		cur.Large, cur.Max = "ubuntu-latest-8-cores", 2
		return tx.SavePool(cur)
	}))
	r.pass(2)
	for _, id := range []int64{large, old} {
		j := r.job(id)
		if j.State != model.JobAssigned {
			t.Fatalf("large job with a machine: %s %q", j.State, j.Reason)
		}
		if spec := r.world.Specs[r.runner(j.RunnerID).Name]; spec.Machine != "ubuntu-latest-8-cores" {
			t.Fatalf("machine: %+v", spec)
		}
	}
}

func TestPoolPausesLongerAfterEveryFailedStart(t *testing.T) {
	r := newPoolRig(t)
	p := r.pool("GitHub", 1)
	r.world.FailStart[p.WorkerID()] = 100 // the workflow does not run
	id := r.queue("acme/api", 1)
	tried := func() int { return 100 - r.world.FailStart[p.WorkerID()] }

	r.pass(3)
	got := r.poolRow(p.ID)
	if tried() != 1 || got.Fails != 1 || got.PausedUntil != r.clock.Load()+60_000 || got.PauseReason == "" {
		t.Fatalf("after the first failure: %d tries, %+v", tried(), got)
	}
	if j := r.job(id); j.State != model.JobQueued {
		t.Fatalf("job: %s", j.State)
	}
	// While it pauses nothing is tried, and the job says why it waits.
	r.advance(30)
	r.pass(3)
	if j := r.job(id); tried() != 1 || !strings.Contains(j.Reason, "GitHub pauses until") || !strings.Contains(j.Reason, "a failed start") {
		t.Fatalf("during the pause: %d tries, %q", tried(), j.Reason)
	}
	// Each further failure: 5 minutes, 15 minutes, 1 hour, ... up to 12 hours.
	want := []int{300, 900, 3600, 3 * 3600, 6 * 3600, 12 * 3600, 12 * 3600}
	for i, pause := range want {
		r.advance(int((r.poolRow(p.ID).PausedUntil-r.clock.Load())/1000) + 1)
		r.pass(3)
		got = r.poolRow(p.ID)
		if tried() != i+2 || got.Fails != i+2 || got.PausedUntil != r.clock.Load()+int64(pause)*1000 {
			t.Fatalf("failure %d: %d tries, fails %d, pause %d s, want %d s", i+2, tried(), got.Fails, (got.PausedUntil-r.clock.Load())/1000, pause)
		}
	}
	if n := len(r.events("pool.paused")); n != 8 {
		t.Errorf("%d pause events", n)
	}
	// It works again: the next try succeeds, and the count starts anew.
	r.world.FailStart[p.WorkerID()] = 0
	r.advance(12*3600 + 1)
	r.run(10)
	if j := r.job(id); j.State != model.JobCompleted {
		t.Fatalf("job: %s\n%s", j.State, r.timeline(id))
	}
	if got = r.poolRow(p.ID); got.Fails != 0 || got.PausedUntil != 0 || got.PauseReason != "" {
		t.Fatalf("after it worked: %+v", got)
	}
	if n := len(r.events("pool.works")); n != 1 {
		t.Errorf("%d works events", n)
	}
}

func TestJobsGoElsewhereWhileAPoolPauses(t *testing.T) {
	r := newPoolRig(t)
	bad := r.pool("Broken", 1)
	good := r.pool("Other", 2)
	r.world.FailStart[bad.WorkerID()] = 100
	// Three jobs placed together fail together: one failure, not three.
	var ids []int64
	for i := 0; i < 3; i++ {
		ids = append(ids, r.queue("acme/api", 1))
	}
	r.pass(2)
	if got := r.poolRow(bad.ID); got.Fails != 1 {
		t.Fatalf("fails: %d", got.Fails)
	}
	r.run(20)
	for _, id := range ids {
		j := r.job(id)
		if j.State != model.JobCompleted {
			t.Fatalf("job %d: %s %q\n%s", id, j.State, j.Reason, r.timeline(id))
		}
		if x := r.runner(j.RunnerID); x.WorkerID != good.WorkerID() {
			t.Fatalf("job %d ran on %d", id, x.WorkerID)
		}
	}
}

// passingRelay fails starts for reasons that say nothing about the pool,
// like GitHub's rate limit.
type passingRelay struct {
	engine.Hosts
	fails int
}

func (p *passingRelay) Start(ctx context.Context, w model.Worker, spec engine.RunnerSpec) error {
	if p.fails > 0 {
		p.fails--
		return fmt.Errorf("%w: GitHub's API limit is used up", engine.ErrPassing)
	}
	return p.Hosts.Start(ctx, w, spec)
}

func TestPassingFailuresDoNotPauseAPool(t *testing.T) {
	r := newPoolRig(t)
	p := r.pool("GitHub", 1)
	r.eng.Relay = &passingRelay{Hosts: r.world, fails: 6}
	id := r.queue("acme/api", 1)
	r.run(60)
	if got := r.poolRow(p.ID); got.Fails != 0 || got.PausedUntil != 0 {
		t.Fatalf("paused by passing failures: %+v\n%s", got, r.timeline(id))
	}
	if j := r.job(id); j.State != model.JobCompleted {
		t.Fatalf("job: %s\n%s", j.State, r.timeline(id))
	}
}

func TestPoolBudgetOfTheMonth(t *testing.T) {
	r := newPoolRig(t)
	p := r.pool("GitHub", 1, func(p *model.Pool) { p.BudgetMin = 3 })
	a := r.queue("acme/api", 30) // about two and a half minutes
	r.run(40)
	if j := r.job(a); j.State != model.JobCompleted {
		t.Fatalf("job: %s\n%s", j.State, r.timeline(a))
	}
	got := r.poolRow(p.ID)
	if got.UsedSec < 180 || got.UsedSec > 240 {
		t.Fatalf("used %d s", got.UsedSec)
	}
	if ev := r.events("pool.budget"); len(ev) != 1 || !strings.Contains(ev[0], "3 minutes") {
		t.Fatalf("budget events: %v", ev)
	}
	b := r.queue("acme/api", 1)
	r.pass(2)
	if j := r.job(b); j.State != model.JobQueued || !strings.Contains(j.Reason, "GitHub has used its 3 minutes of this month") {
		t.Fatalf("over budget: %s %q", j.State, j.Reason)
	}
	// A new month: it takes jobs again.
	now := time.UnixMilli(r.clock.Load()).UTC()
	next := time.Date(now.Year(), now.Month()+1, 1, 0, 0, 1, 0, time.UTC)
	r.clock.Store(next.UnixMilli())
	r.run(10)
	if j := r.job(b); j.State != model.JobCompleted {
		t.Fatalf("next month: %s %q", j.State, j.Reason)
	}
	if got = r.poolRow(p.ID); got.UsedSec != 60 || got.Month != next.Format("2006-01") {
		t.Fatalf("next month: %+v", got)
	}
}

func TestBudgetCountsRunnersThatStillRun(t *testing.T) {
	r := newPoolRig(t)
	r.pool("GitHub", 1, func(p *model.Pool) { p.BudgetMin = 1 })
	r.queue("acme/api", 1000)
	r.run(15) // more than a minute
	b := r.queue("acme/api", 1)
	r.pass(2)
	if j := r.job(b); j.State != model.JobQueued || !strings.Contains(j.Reason, "has used its 1 minute of this month") {
		t.Fatalf("second job: %s %q", j.State, j.Reason)
	}
}

func TestPoolRunnerHasLongerToComeOnline(t *testing.T) {
	r := newPoolRig(t)
	p := r.pool("GitHub", 1)
	r.world.NeverConnect[p.WorkerID()] = true
	id := r.queue("acme/api", 1)
	r.pass(2)
	x := r.runner(r.job(id).RunnerID)
	if x.State != model.RunnerStarting {
		t.Fatalf("runner: %s", x.State)
	}
	// Longer than the start timeout of a worker, shorter than the pool's.
	for i := 0; i < 10; i++ {
		r.advance(30)
		r.pass(2)
	}
	if x = r.runner(x.ID); x.State != model.RunnerStarting {
		t.Fatalf("given up after 5 minutes: %s %q", x.State, x.Error)
	}
	for i := 0; i < 12; i++ {
		r.advance(30)
		r.pass(2)
	}
	if x = r.runner(x.ID); !x.Failed {
		t.Fatalf("not given up after 11 minutes: %+v", x)
	}
	if got := r.poolRow(p.ID); got.Fails != 1 {
		t.Fatalf("pool: %+v", got)
	}
}

func TestPoolRunLostWhileItsJobRuns(t *testing.T) {
	r := newPoolRig(t)
	r.pool("GitHub", 1)
	id := r.queue("acme/api", 50)
	for i := 0; i < 6 && r.job(id).State != model.JobRunning; i++ {
		r.pass(2)
		r.world.Step()
		r.advance(5)
	}
	j := r.job(id)
	if j.State != model.JobRunning {
		t.Fatalf("job: %s\n%s", j.State, r.timeline(id))
	}
	x := r.runner(j.RunnerID)
	// GitHub cancels the run of the relay workflow, or the machine dies.
	r.world.Kill(x.Name, 1)
	for i := 0; i < 4; i++ {
		r.pass(2)
		r.advance(11)
	}
	if j = r.job(id); j.State != model.JobRunning || j.Rerun != model.RerunLost {
		t.Fatalf("after the run ended: %s rerun %q\n%s", j.State, j.Rerun, r.timeline(id))
	}
	r.world.Lose(x.Name)
	r.pass(4)
	if j = r.job(id); j.State != model.JobCompleted || j.Rerun != model.RerunDone {
		t.Fatalf("lost job: %s rerun %q\n%s", j.State, j.Rerun, r.timeline(id))
	}
}

func TestRunsNobodyKnowsAreStopped(t *testing.T) {
	r := newPoolRig(t)
	p := r.pool("GitHub", 1)
	other := r.pool("Other", 2)
	// Runs are only looked at while a runner is on a pool.
	r.queue("acme/api", 1000)
	r.pass(2)
	name := r.eng.Prefix() + "other-0123456789"
	r.world.AddContainer(other.WorkerID(), name)
	r.advance(15)
	r.pass(3)
	if c := r.world.Containers(other.WorkerID()); len(c) != 0 {
		t.Fatalf("unknown run left: %v", c)
	}
	if n := len(r.on(p)); n != 1 {
		t.Fatalf("%d runners on the pool", n)
	}
}

func TestPoolsWithoutARelayAreLeftAlone(t *testing.T) {
	r := newPoolRig(t)
	r.eng.Relay = nil
	r.pool("GitHub", 1)
	w := r.worker("alpha", 2)
	id := r.queue("acme/api", 1)
	r.run(8)
	if j := r.job(id); j.State != model.JobCompleted || r.runner(j.RunnerID).WorkerID != w.ID {
		t.Fatalf("job: %s", j.State)
	}
}

func TestRemovedPoolLeavesNothingBehind(t *testing.T) {
	r := newPoolRig(t)
	p := r.pool("GitHub", 1)
	id := r.queue("acme/api", 1000)
	r.run(3)
	if j := r.job(id); j.State != model.JobRunning {
		t.Fatalf("job: %s", j.State)
	}
	must(t, r.st.Tx(func(tx *store.Tx) error { return tx.DeletePool(p.ID) }))
	r.world.Cancel(id)
	must(t, r.eng.HandleJob(engine.JobEvent{Action: "completed", ID: id, AccountID: orgID, RepoID: 1, Repo: "acme/api", Conclusion: "cancelled"}))
	r.advance(40)
	r.run(6)
	if n := len(r.active()); n != 0 {
		t.Fatalf("%d runners left", n)
	}
	if c := r.world.Containers(p.WorkerID()); len(c) != 0 {
		t.Fatalf("runs left: %v", c)
	}
}

func TestDatabaseOfAnEarlierVersionIsMovedOn(t *testing.T) {
	r := newRig(t)
	must(t, r.st.Tx(func(tx *store.Tx) error {
		if err := tx.Delete("version"); err != nil {
			return err
		}
		if err := tx.Set("relay.off", []byte(`{"at":1,"reason":"x"}`)); err != nil {
			return err
		}
		return tx.Set("settings", []byte(`{"baseLabel":"ci-plane","sizes":[{"name":"size-s","cpus":1,"memMb":4096},{"name":"size-m","cpus":2,"memMb":6144},`+
			`{"name":"size-l","cpus":3,"memMb":8192},{"name":"size-xl","cpus":6,"memMb":16384}],"defaultSize":"size-m","relayEnabled":true,"relayAfterSec":180,"historyDays":7}`))
	}))
	// A job of the earlier version waits across the upgrade.
	id := r.queue("acme/api", 1, "size-l")
	r.boot()
	r.boot() // a second start changes nothing more
	set := r.settings(nil)
	if len(set.Sizes) != 2 || set.Sizes[0].MemMB != 6144 || set.Sizes[1].MemMB != 16384 || set.HistoryDays != 7 {
		t.Fatalf("settings: %+v", set)
	}
	must(t, r.st.View(func(tx *store.Tx) error {
		if b, err := tx.Get("settings"); err != nil || strings.Contains(string(b), "relay") {
			t.Errorf("settings still carry the failover: %s %v", b, err)
		}
		if _, err := tx.Get("relay.off"); err == nil {
			t.Error("relay.off is still there")
		}
		return nil
	}))
	if n, m := len(r.events("pool.moved")), len(r.events("settings.sizes")); n != 1 || m != 1 {
		t.Fatalf("%d and %d notes", n, m)
	}
	w := r.workerSized("alpha", 1, 16, 64*1024)
	r.run(8)
	if j := r.job(id); j.State != model.JobCompleted {
		t.Fatalf("job of the earlier version: %s %q", j.State, j.Reason)
	}
	r.clean(w)
}

// A failure that is not the pool's fault (GitHub's rate limit) does not
// pause it, but a worker that has room goes first afterwards: the job must
// not keep trying the pool while a worker is free.
func TestJobLeavesAPoolThatCannotStartItForAWorker(t *testing.T) {
	r := newPoolRig(t)
	p := r.pool("Free minutes", 1)
	w := r.worker("alpha", 2)
	r.eng.Relay = &passingRelay{Hosts: r.world, fails: 1000}
	id := r.queue("acme/api", 1)
	r.run(12)
	j := r.job(id)
	if j.State != model.JobCompleted {
		t.Fatalf("job: %s %q\n%s", j.State, j.Reason, r.timeline(id))
	}
	if x := r.runner(j.RunnerID); x.WorkerID != w.ID {
		t.Fatalf("ran on %d", x.WorkerID)
	}
	if got := r.poolRow(p.ID); got.Fails != 0 {
		t.Fatalf("pool: %+v", got)
	}
}

// After failed starts one runner shows whether the pool works again; the
// other jobs do not fail with it.
func TestOneRunnerTriesAPoolAgain(t *testing.T) {
	r := newPoolRig(t)
	p := r.pool("GitHub", 1)
	w := r.worker("alpha", 2)
	r.world.NeverConnect[p.WorkerID()] = true
	must(t, r.st.Tx(func(tx *store.Tx) error {
		cur, _ := tx.Pool(p.ID)
		cur.Fails, cur.PausedUntil, cur.PauseReason = 2, r.clock.Load()-1, "the runner did not connect"
		return tx.SavePool(cur)
	}))
	var ids []int64
	for i := 0; i < 4; i++ {
		ids = append(ids, r.queue("acme/api", 1))
	}
	r.pass(2)
	if n := len(r.on(p)); n != 1 {
		t.Fatalf("%d runners try the pool again", n)
	}
	onWorker := 0
	for _, id := range ids {
		if j := r.job(id); j.State == model.JobAssigned && r.runner(j.RunnerID).WorkerID == w.ID {
			onWorker++
		}
	}
	if onWorker != 3 {
		t.Fatalf("%d jobs went to the worker", onWorker)
	}
}

// A runner that never came online ran on no machine: it uses no budget.
func TestBudgetLeavesOutRunnersThatNeverRan(t *testing.T) {
	r := newPoolRig(t)
	p := r.pool("GitHub", 1, func(p *model.Pool) { p.BudgetMin = 100 })
	r.world.NeverConnect[p.WorkerID()] = true
	r.queue("acme/api", 1)
	for i := 0; i < 30; i++ {
		r.pass(2)
		r.advance(30)
	}
	if got := r.poolRow(p.ID); got.UsedSec != 0 || got.Fails == 0 {
		t.Fatalf("pool: %+v", got)
	}
}

// The relay workflow ends its run after six hours. CI-Plane ends the
// runner a little earlier, as a job that ran too long: the end of the run
// would look like a lost machine and have the job run again.
func TestJobOnAPoolEndsBeforeItsRunDoes(t *testing.T) {
	r := newPoolRig(t)
	r.pool("GitHub", 1)
	r.settings(func(s *model.Settings) { s.JobTimeoutSec = 24 * 3600 })
	id := r.queue("acme/api", 1_000_000)
	r.run(3)
	j := r.job(id)
	if j.State != model.JobRunning {
		t.Fatalf("job: %s", j.State)
	}
	x := r.runner(j.RunnerID)
	r.advance(349 * 60)
	r.pass(2)
	if x = r.runner(x.ID); x.State != model.RunnerBusy {
		t.Fatalf("ended too early: %s", x.State)
	}
	r.advance(2 * 60)
	r.pass(2)
	if x = r.runner(x.ID); x.State == model.RunnerBusy || !strings.Contains(x.Error, "limit of a run on a pool") {
		t.Fatalf("not ended: %s %q", x.State, x.Error)
	}
	if j = r.job(id); j.Rerun != "" {
		t.Fatalf("marked to run again: %q", j.Rerun)
	}
}

// billingRig is a pool rig whose pools of GitHub-hosted runners have their
// usage read from the simulated GitHub.
func billingRig(t *testing.T) *rig {
	r := newPoolRig(t)
	r.eng.Billing = r.world
	return r
}

func TestBudgetInDollarsFollowsWhatGitHubBills(t *testing.T) {
	r := billingRig(t)
	p := r.pool("GitHub", 1, func(p *model.Pool) { p.BudgetKind, p.BudgetUSD = model.BudgetDollars, 5 })
	r.world.SetUsage(p.ID, model.PoolUsage{Minutes: 100, GrossUSD: 3, NetUSD: 2}, nil)
	a := r.queue("acme/api", 1)
	r.run(10)
	if j := r.job(a); j.State != model.JobCompleted {
		t.Fatalf("within the budget: %s %q", j.State, j.Reason)
	}
	if got := r.poolRow(p.ID).Usage; got.At == 0 || got.NetUSD != 2 || got.Month == "" {
		t.Fatalf("usage stored: %+v", got)
	}
	if n := r.world.Reads(p.ID); n != 1 {
		t.Fatalf("read %d times within a minute", n)
	}

	// GitHub bills more than the budget: the pool stops at the next reading.
	r.world.SetUsage(p.ID, model.PoolUsage{Minutes: 900, GrossUSD: 7, NetUSD: 5.5}, nil)
	r.advance(16 * 60)
	r.pass(2)
	b := r.queue("acme/api", 1)
	r.pass(2)
	if j := r.job(b); j.State != model.JobQueued || !strings.Contains(j.Reason, "GitHub has cost $5.50 of its $5 this month") {
		t.Fatalf("over the budget: %s %q", j.State, j.Reason)
	}
	if ev := r.events("pool.budget"); len(ev) != 1 || !strings.Contains(ev[0], "$5.50 of its $5") {
		t.Fatalf("budget events: %v", ev)
	}

	// A new month is read at once and starts at nothing.
	r.world.SetUsage(p.ID, model.PoolUsage{}, nil)
	now := time.UnixMilli(r.clock.Load()).UTC()
	r.clock.Store(time.Date(now.Year(), now.Month()+1, 1, 0, 0, 1, 0, time.UTC).UnixMilli())
	r.run(10)
	if j := r.job(b); j.State != model.JobCompleted {
		t.Fatalf("next month: %s %q", j.State, j.Reason)
	}
}

func TestDollarsCountMinutesGitHubDoesNotShowYet(t *testing.T) {
	r := billingRig(t)
	// $0.01 a minute so far; GitHub shows 1 minute, CI-Plane counted more.
	p := r.pool("GitHub", 1, func(p *model.Pool) { p.BudgetKind, p.BudgetUSD = model.BudgetDollars, 1 })
	r.world.SetUsage(p.ID, model.PoolUsage{Minutes: 1, GrossUSD: 0.01, NetUSD: 0.99}, nil)
	r.queue("acme/api", 30) // two and a half minutes: 3 minutes counted
	r.run(40)
	b := r.queue("acme/api", 1)
	r.pass(2)
	if j := r.job(b); j.State != model.JobQueued || !strings.Contains(j.Reason, "has cost $1.01 of its $1") {
		t.Fatalf("with the minutes not billed yet: %s %q", j.State, j.Reason)
	}
}

func TestFreeMinutesOnly(t *testing.T) {
	r := billingRig(t)
	p := r.pool("GitHub", 1, func(p *model.Pool) { p.BudgetKind = model.BudgetFree })
	r.world.SetUsage(p.ID, model.PoolUsage{Minutes: 1500, GrossUSD: 12, NetUSD: 0}, nil)
	a := r.queue("acme/api", 1)
	r.run(10)
	if j := r.job(a); j.State != model.JobCompleted {
		t.Fatalf("with included minutes left: %s %q", j.State, j.Reason)
	}
	// Another repository of the owner used up what was left.
	r.world.SetUsage(p.ID, model.PoolUsage{Minutes: 1500, GrossUSD: 12, AccountNetUSD: 0.02}, nil)
	r.advance(16 * 60)
	r.pass(2) // GitHub is read in the background
	b := r.queue("acme/api", 1)
	r.pass(3)
	if j := r.job(b); j.State != model.JobQueued || !strings.Contains(j.Reason, "only uses included minutes, and those of acme are used up this month ($0.02 billed)") {
		t.Fatalf("included minutes used up: %s %q", j.State, j.Reason)
	}
}

func TestPoolFollowsTheBudgetsOnGitHub(t *testing.T) {
	r := billingRig(t)
	p := r.pool("GitHub", 1, func(p *model.Pool) { p.BudgetKind = model.BudgetGitHub })
	budgets := []model.GitHubBudget{
		{Scope: "organization", Entity: "acme", SKU: "actions", AmountUSD: 50, ConsumedUSD: 60, Stop: false}, // only alerts
		{Scope: "repository", Entity: "acme/relay", SKU: "actions", AmountUSD: 10, ConsumedUSD: 9.5, Stop: true},
	}
	r.world.SetUsage(p.ID, model.PoolUsage{Budgets: budgets}, nil)
	a := r.queue("acme/api", 1)
	r.run(10)
	if j := r.job(a); j.State != model.JobCompleted {
		t.Fatalf("budgets not used up: %s %q", j.State, j.Reason)
	}
	budgets[1].ConsumedUSD = 10
	r.world.SetUsage(p.ID, model.PoolUsage{Budgets: budgets}, nil)
	r.advance(16 * 60)
	r.pass(2)
	b := r.queue("acme/api", 1)
	r.pass(3)
	if j := r.job(b); j.State != model.JobQueued || !strings.Contains(j.Reason, "the budget of acme/relay for actions is used up ($10 of $10)") {
		t.Fatalf("budget used up: %s %q", j.State, j.Reason)
	}
	// Raised on GitHub: it takes jobs again with the next reading.
	budgets[1].AmountUSD = 20
	r.world.SetUsage(p.ID, model.PoolUsage{Budgets: budgets}, nil)
	r.advance(16 * 60)
	r.run(10)
	if j := r.job(b); j.State != model.JobCompleted {
		t.Fatalf("budget raised: %s %q", j.State, j.Reason)
	}
	if ev := r.events("pool.budget"); len(ev) != 2 || !strings.Contains(ev[1], "takes jobs again") {
		t.Fatalf("budget events: %v", ev)
	}
}

func TestBillingBudgetWaitsWhileGitHubCannotBeRead(t *testing.T) {
	r := billingRig(t)
	p := r.pool("GitHub", 1, func(p *model.Pool) { p.BudgetKind, p.BudgetUSD = model.BudgetDollars, 100 })
	r.world.SetUsage(p.ID, model.PoolUsage{}, fmt.Errorf("the app may not read the billing of acme"))
	a := r.queue("acme/api", 1)
	r.pass(3)
	if j := r.job(a); j.State != model.JobQueued || !strings.Contains(j.Reason, "GitHub waits for its usage from GitHub, as its budget rests on it; CI-Plane cannot read it: the app may not read the billing of acme") {
		t.Fatalf("never read: %s %q", j.State, j.Reason)
	}
	if ev := r.events("pool.usage"); len(ev) != 1 || !strings.Contains(ev[0], "may not read the billing") {
		t.Fatalf("usage events: %v", ev)
	}
	if ev := r.events("pool.budget"); len(ev) != 0 {
		t.Fatalf("budget events: %v", ev)
	}
	// Tried again after a while, and it works.
	r.world.SetUsage(p.ID, model.PoolUsage{NetUSD: 1}, nil)
	r.advance(4 * 60)
	r.pass(2)
	if n := r.world.Reads(p.ID); n != 1 {
		t.Fatalf("read again before the retry was due: %d", n)
	}
	r.advance(60)
	r.run(10)
	if j := r.job(a); j.State != model.JobCompleted {
		t.Fatalf("read: %s %q", j.State, j.Reason)
	}
	// A reading that fails for a while is no reason to stop ...
	r.world.SetUsage(p.ID, model.PoolUsage{}, fmt.Errorf("cannot reach GitHub"))
	r.advance(2 * 3600)
	b := r.queue("acme/api", 1)
	r.run(10)
	if j := r.job(b); j.State != model.JobCompleted {
		t.Fatalf("after two hours without a reading: %s %q", j.State, j.Reason)
	}
	if got := r.poolRow(p.ID).Usage; got.NetUSD != 1 || got.Error != "cannot reach GitHub" || got.FailingSince == 0 {
		t.Fatalf("usage kept: %+v", got)
	}
	// ... but one that fails for longer is.
	r.advance(3600)
	c := r.queue("acme/api", 1)
	r.pass(3)
	if j := r.job(c); j.State != model.JobQueued || !strings.Contains(j.Reason, "cannot reach GitHub") {
		t.Fatalf("after three hours without a reading: %s %q", j.State, j.Reason)
	}
}

func TestMinutesBudgetTakesGitHubsCountWhenItIsHigher(t *testing.T) {
	r := billingRig(t)
	p := r.pool("GitHub", 1, func(p *model.Pool) { p.BudgetMin = 100 })
	r.world.SetUsage(p.ID, model.PoolUsage{Minutes: 120}, nil)
	r.pass(2)
	a := r.queue("acme/api", 1)
	r.pass(3)
	if j := r.job(a); j.State != model.JobQueued || !strings.Contains(j.Reason, "GitHub has used its 100 minutes of this month") {
		t.Fatalf("GitHub counted more: %s %q", j.State, j.Reason)
	}
	// Without the reading the pool goes on by its own count: a budget of
	// minutes does not rest on GitHub's billing.
	r.world.SetUsage(p.ID, model.PoolUsage{}, fmt.Errorf("no permission"))
	must(t, r.st.Tx(func(tx *store.Tx) error {
		q, err := tx.Pool(p.ID)
		q.Usage = model.PoolUsage{}
		if err == nil {
			err = tx.SavePool(q)
		}
		return err
	}))
	r.run(10)
	if j := r.job(a); j.State != model.JobCompleted {
		t.Fatalf("own count only: %s %q", j.State, j.Reason)
	}
	if ev := r.events("pool.usage"); len(ev) != 0 {
		t.Fatalf("a failed reading of a budget of minutes is no event: %v", ev)
	}
}

func TestUsageOfOtherProvidersIsNotRead(t *testing.T) {
	r := billingRig(t)
	p := r.pool("Blacksmith", 1, func(p *model.Pool) { p.Kind = model.PoolBlacksmith })
	r.pass(3)
	if n := r.world.Reads(p.ID); n != 0 {
		t.Fatalf("read %d times", n)
	}
}

// slowBilling holds the first reading until it is let go.
type slowBilling struct {
	started, release chan struct{}
	calls            int
	mu               sync.Mutex
}

func (b *slowBilling) PoolUsage(_ context.Context, p model.Pool, year int, month time.Month) (model.PoolUsage, error) {
	b.mu.Lock()
	b.calls++
	first := b.calls == 1
	b.mu.Unlock()
	if first {
		close(b.started)
		<-b.release
		return model.PoolUsage{}, fmt.Errorf("the old token is not accepted")
	}
	return model.PoolUsage{NetUSD: 1}, nil
}

func TestAReadingThatBeganBeforeANewTokenIsDropped(t *testing.T) {
	r := newPoolRig(t)
	b := &slowBilling{started: make(chan struct{}), release: make(chan struct{})}
	r.eng.Billing = b
	p := r.pool("GitHub", 1, func(p *model.Pool) { p.BudgetKind, p.BudgetUSD = model.BudgetDollars, 5 })
	must(t, r.st.Tx(func(tx *store.Tx) error {
		q, err := tx.Pool(p.ID)
		if err != nil {
			return err
		}
		q.Usage = model.PoolUsage{Month: "2023-11", At: 1, Tried: 1} // an earlier reading
		return tx.SavePool(q)
	}))
	r.eng.Tick(context.Background())
	<-b.started
	// Meanwhile the person enters a new token: the reading is dropped.
	must(t, r.st.Tx(func(tx *store.Tx) error {
		q, err := tx.Pool(p.ID)
		if err != nil {
			return err
		}
		q.Usage = model.PoolUsage{}
		return tx.SavePool(q)
	}))
	r.eng.Tick(context.Background()) // reads with the new token at once
	for i := 0; ; i++ {
		b.mu.Lock()
		n := b.calls
		b.mu.Unlock()
		if n >= 2 {
			break
		}
		if i > 500 {
			t.Fatal("not read again after the token changed")
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond) // the second reading is stored
	close(b.release)
	r.eng.Wait()
	got := r.poolRow(p.ID).Usage
	if got.Error != "" || got.NetUSD != 1 || got.At == 0 {
		t.Fatalf("usage: %+v", got)
	}
}

func TestPoolsThatShareARepositoryCountTheirMinutesThemselves(t *testing.T) {
	r := billingRig(t)
	a := r.pool("Small", 1)
	b := r.pool("Large", 1)
	r.world.SetUsage(a.ID, model.PoolUsage{Minutes: 5000}, nil)
	r.pass(3)
	if r.world.Reads(a.ID)+r.world.Reads(b.ID) != 0 {
		t.Fatal("the billing of a shared repository was read for a budget of minutes")
	}
}

func TestDollarsPriceMinutesGitHubDoesNotShowWithTheLastKnownPrice(t *testing.T) {
	r := billingRig(t)
	p := r.pool("GitHub", 1, func(p *model.Pool) { p.BudgetKind, p.BudgetUSD = model.BudgetDollars, 1 })
	r.world.SetUsage(p.ID, model.PoolUsage{Minutes: 100, GrossUSD: 50, NetUSD: 0}, nil) // $0.50 a minute
	r.pass(2)
	// A new month: GitHub shows nothing yet, CI-Plane counts 3 minutes at the price it knows.
	r.world.SetUsage(p.ID, model.PoolUsage{}, nil)
	now := time.UnixMilli(r.clock.Load()).UTC()
	r.clock.Store(time.Date(now.Year(), now.Month()+1, 1, 0, 0, 1, 0, time.UTC).UnixMilli())
	r.pass(2)
	r.queue("acme/api", 30)
	r.run(40)
	if got := r.poolRow(p.ID).Usage; got.RateUSD != 0.5 || got.Minutes != 0 {
		t.Fatalf("usage: %+v", got)
	}
	c := r.queue("acme/api", 1)
	r.pass(2)
	if j := r.job(c); j.State != model.JobQueued || !strings.Contains(j.Reason, "has cost $1.50 of its $1 this month") {
		t.Fatalf("priced at the last known price: %s %q", j.State, j.Reason)
	}
}

func TestIncludedMinutesAreTheLimitUnderABudgetOfNothing(t *testing.T) {
	r := billingRig(t)
	p := r.pool("GitHub", 1, func(p *model.Pool) { p.BudgetKind, p.Enterprise = model.BudgetGitHub, "acme-inc" })
	budget := []model.GitHubBudget{{Scope: "organization", Entity: "Acme Labs", SKU: "actions", AmountUSD: 0, Stop: true}}
	r.world.SetUsage(p.ID, model.PoolUsage{Minutes: 30000, Plan: "enterprise", IncludedMin: 50000, IncludedUsedMin: 49998, Budgets: budget}, nil)
	a := r.queue("acme/api", 30) // three minutes: over the 50,000
	r.run(40)
	if j := r.job(a); j.State != model.JobCompleted {
		t.Fatalf("with included minutes left: %s %q", j.State, j.Reason)
	}
	if got := r.poolRow(p.ID); engine.IncludedLimit(got, r.clock.Load()) != 50000 {
		t.Fatalf("limit: %+v", got.Usage)
	}
	// GitHub does not show the pool's last minutes yet: CI-Plane adds its own.
	must(t, r.st.Tx(func(tx *store.Tx) error {
		q, err := tx.Pool(p.ID)
		if err != nil {
			return err
		}
		q.Usage.Minutes = 0
		return tx.SavePool(q)
	}))
	b := r.queue("acme/api", 1)
	r.pass(2)
	if j := r.job(b); j.State != model.JobQueued || !strings.Contains(j.Reason, "they allow no paid usage, and the 50,000 included minutes of the plan are used up this month") {
		t.Fatalf("included minutes used up: %s %q", j.State, j.Reason)
	}
	// A budget that allows paid usage is no limit of minutes.
	budget[0].AmountUSD = 100
	r.world.SetUsage(p.ID, model.PoolUsage{Minutes: 30003, Plan: "enterprise", IncludedMin: 50000, IncludedUsedMin: 50001, Budgets: budget}, nil)
	r.advance(16 * 60)
	r.run(10)
	if j := r.job(b); j.State != model.JobCompleted {
		t.Fatalf("with a budget of $100: %s %q", j.State, j.Reason)
	}
}

func TestOnlyIncludedMinutesStopsAtThePlansMinutes(t *testing.T) {
	r := billingRig(t)
	p := r.pool("GitHub", 1, func(p *model.Pool) { p.BudgetKind = model.BudgetFree })
	r.world.SetUsage(p.ID, model.PoolUsage{Minutes: 1500, Plan: "free", IncludedMin: 2000, IncludedUsedMin: 2000}, nil)
	r.pass(2)
	a := r.queue("acme/api", 1)
	r.pass(2)
	if j := r.job(a); j.State != model.JobQueued || !strings.Contains(j.Reason, "only uses included minutes, and the 2,000 of the plan of acme are used up this month") {
		t.Fatalf("plan's minutes used up: %s %q", j.State, j.Reason)
	}
}

// countingHosts counts the runners started through it.
type countingHosts struct {
	engine.Hosts
	mu     sync.Mutex
	starts []engine.RunnerSpec
}

func (c *countingHosts) Start(ctx context.Context, w model.Worker, spec engine.RunnerSpec) error {
	c.mu.Lock()
	c.starts = append(c.starts, spec)
	c.mu.Unlock()
	return c.Hosts.Start(ctx, w, spec)
}

func (c *countingHosts) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.starts)
}

// circlePool adds a pool on CircleCI in the given tier.
func (r *rig) circlePool(name string, tier int, change ...func(*model.Pool)) model.Pool {
	return r.pool(name, tier, append([]func(*model.Pool){func(p *model.Pool) {
		p.Kind, p.AccountID, p.Repo, p.Standard, p.Large, p.RunLimitMin = model.PoolCircleCI, 0, "", "large", "xlarge", 60
		p.CircleCI = model.CircleCIPool{Project: "gh/acme/relay", OrgID: "o", ProjectID: "p"}
	}}, change...)...)
}

// A pool on CircleCI starts its runners through CircleCI, the others
// through the relay workflow; the job is the same on both.
func TestPoolOnCircleCIStartsThroughCircleCI(t *testing.T) {
	r := newPoolRig(t)
	relay := &countingHosts{Hosts: r.world}
	circle := &countingHosts{Hosts: r.world}
	r.eng.Relay, r.eng.CircleCI = relay, circle
	p := r.circlePool("CircleCI", 1)
	gh := r.pool("GitHub", 9)
	id := r.queue("acme/api", 2)
	r.run(10)
	j := r.job(id)
	if j.State != model.JobCompleted || j.Conclusion != "success" {
		t.Fatalf("job: %s %s\n%s", j.State, j.Conclusion, r.timeline(id))
	}
	if circle.count() != 1 || relay.count() != 0 {
		t.Fatalf("starts: %d through CircleCI, %d through the relay", circle.count(), relay.count())
	}
	spec := circle.starts[0]
	if spec.Pool != p.ID || spec.Machine != "large" || spec.GitHubHosted || spec.Repo != "" || spec.MemMB != 0 {
		t.Fatalf("spec: %+v", spec)
	}
	if tl := r.timeline(id); !strings.Contains(tl, "Pool CircleCI chosen (tier 1") || !strings.Contains(tl, "large machine through the CircleCI project gh/acme/relay") {
		t.Fatalf("timeline:\n%s", tl)
	}
	if x := r.runner(j.RunnerID); x.WorkerID != p.WorkerID() || x.State != model.RunnerRemoved || x.Failed {
		t.Fatalf("runner: %+v", x)
	}

	// The next job goes to the relay once the pool on CircleCI is off.
	off := r.poolRow(p.ID)
	off.Enabled = false
	must(t, r.st.Tx(func(tx *store.Tx) error { return tx.SavePool(off) }))
	id = r.queue("acme/api", 2)
	r.advance(200)
	r.run(10)
	if j := r.job(id); j.State != model.JobCompleted || relay.count() != 1 || r.runner(j.RunnerID).WorkerID != gh.WorkerID() {
		t.Fatalf("job: %s, %d through the relay\n%s", j.State, relay.count(), r.timeline(id))
	}
}

// Without CircleCI here, a pool on CircleCI takes no jobs.
func TestPoolOnCircleCIWithoutCircleCI(t *testing.T) {
	r := newPoolRig(t)
	r.circlePool("CircleCI", 1)
	id := r.queue("acme/api", 2)
	r.pass(3)
	if j := r.job(id); j.State != model.JobQueued {
		t.Fatalf("job: %s\n%s", j.State, r.timeline(id))
	}
}

// CircleCI ends a job after the longest time of the plan: CI-Plane ends
// the runner a little earlier, as a job that ran too long.
func TestJobOnCircleCIEndsBeforeThePlanDoes(t *testing.T) {
	r := newPoolRig(t)
	r.eng.CircleCI = r.world
	r.circlePool("CircleCI", 1)
	r.settings(func(s *model.Settings) { s.JobTimeoutSec = 24 * 3600 })
	id := r.queue("acme/api", 1_000_000)
	r.run(3)
	j := r.job(id)
	if j.State != model.JobRunning {
		t.Fatalf("job: %s", j.State)
	}
	x := r.runner(j.RunnerID)
	r.advance(49 * 60)
	r.pass(2)
	if x = r.runner(x.ID); x.State != model.RunnerBusy {
		t.Fatalf("ended too early: %s", x.State)
	}
	r.advance(2 * 60)
	r.pass(2)
	if x = r.runner(x.ID); x.State == model.RunnerBusy || !strings.Contains(x.Error, "limit of a run on a pool, just under 60 minutes") {
		t.Fatalf("runner: %s %q", x.State, x.Error)
	}
}

// onlyHosts lists only the runners whose names hold a part, and cannot list
// at all while down.
type onlyHosts struct {
	engine.Hosts
	part string
	down bool
}

func (o *onlyHosts) List(ctx context.Context, w model.Worker) ([]engine.Container, error) {
	if o.down {
		return nil, fmt.Errorf("%w: GitHub is down", engine.ErrPassing)
	}
	list, err := o.Hosts.List(ctx, w)
	var out []engine.Container
	for _, c := range list {
		if strings.Contains(c.Runner, o.part) {
			out = append(out, c)
		}
	}
	return out, err
}

// One provider that cannot be asked does not make its runners look gone,
// nor keep the runners of the other from being watched.
func TestPoolProviderDownKeepsItsRunners(t *testing.T) {
	r := newPoolRig(t)
	relay := &onlyHosts{Hosts: r.world, part: "-github-"}
	r.eng.Relay, r.eng.CircleCI = relay, &onlyHosts{Hosts: r.world, part: "-circleci-"}
	r.pool("GitHub", 1)
	r.settings(func(s *model.Settings) { s.JobTimeoutSec = 24 * 3600 })
	id := r.queue("acme/api", 1_000_000)
	r.run(3)
	j := r.job(id)
	if j.State != model.JobRunning {
		t.Fatalf("job: %s", j.State)
	}
	relay.down = true
	for i := 0; i < 6; i++ {
		r.advance(30)
		r.pass(2)
	}
	if x := r.runner(j.RunnerID); x.State != model.RunnerBusy {
		t.Fatalf("judged gone while GitHub could not be asked: %s %q", x.State, x.Error)
	}
}

// A pool on CircleCI with a budget in credits follows what CircleCI counts,
// and counts the runners that ran since at the rate CircleCI charged.
func TestBudgetInCreditsFollowsCircleCI(t *testing.T) {
	r := newPoolRig(t)
	r.eng.CircleCI, r.eng.CircleCIBilling = r.world, r.world
	p := r.circlePool("CircleCI", 1, func(p *model.Pool) { p.BudgetKind, p.BudgetCredits = model.BudgetCredits, 310 })
	// 250 credits in 25 minutes: 10 a minute.
	r.world.SetUsage(p.ID, model.PoolUsage{Credits: 250, Minutes: 25}, nil)
	a := r.queue("acme/api", 48) // four minutes of job (5 seconds a step), five started minutes of runner: 50 credits more
	r.run(60)
	if j := r.job(a); j.State != model.JobCompleted {
		t.Fatalf("within the budget: %s %q\n%s", j.State, j.Reason, r.timeline(a))
	}
	got := r.poolRow(p.ID)
	if got.Usage.At == 0 || got.Usage.Credits != 250 || got.Usage.CreditRate != 10 || got.Usage.OwnSec != 0 {
		t.Fatalf("usage stored: %+v", got.Usage)
	}
	used := engine.PoolCredits(got, nil, r.clock.Load())
	if used != 300 {
		t.Fatalf("credits: %v (used %d s)", used, got.UsedSec)
	}
	b := r.queue("acme/api", 12)
	r.run(25)
	if j := r.job(b); j.State != model.JobCompleted {
		t.Fatalf("still within the budget: %s %q", j.State, j.Reason)
	}
	// Now over it, by CI-Plane's own count, before CircleCI shows it.
	c := r.queue("acme/api", 1)
	r.pass(2)
	if j := r.job(c); j.State != model.JobQueued || !strings.Contains(j.Reason, "of its 310 credits of CircleCI this month") {
		t.Fatalf("over the budget: %s %q", j.State, j.Reason)
	}

	// CircleCI's next reading covers those runs: what CI-Plane counted is
	// not counted twice.
	r.world.SetUsage(p.ID, model.PoolUsage{Credits: 280, Minutes: 28}, nil)
	r.advance(16 * 60)
	r.pass(2)
	got = r.poolRow(p.ID)
	if used := engine.PoolCredits(got, nil, r.clock.Load()); used != 280 {
		t.Fatalf("credits after the reading: %v (%+v)", used, got.Usage)
	}
	r.run(20)
	if j := r.job(c); j.State != model.JobCompleted {
		t.Fatalf("after the reading: %s %q", j.State, j.Reason)
	}
}

// depotPool adds a pool on Depot in the given tier.
func (r *rig) depotPool(name string, tier int, change ...func(*model.Pool)) model.Pool {
	return r.pool(name, tier, append([]func(*model.Pool){func(p *model.Pool) {
		p.Kind, p.AccountID, p.Repo, p.Standard, p.Large = model.PoolDepot, 0, "", "2x8", "8x32"
		p.Depot = model.DepotPool{AccountID: 1, Plan: model.DepotStartup}
	}}, change...)...)
}

// A pool on Depot starts its runners through Depot, next to the pools of
// the other providers.
func TestPoolOnDepotStartsThroughDepot(t *testing.T) {
	r := newPoolRig(t)
	relay, circle, depot := &countingHosts{Hosts: r.world}, &countingHosts{Hosts: r.world}, &countingHosts{Hosts: r.world}
	r.eng.Relay, r.eng.CircleCI, r.eng.Depot = relay, circle, depot
	p := r.depotPool("Depot", 1)
	r.circlePool("CircleCI", 8)
	r.pool("GitHub", 9)
	id := r.queue("acme/api", 2)
	r.run(10)
	j := r.job(id)
	if j.State != model.JobCompleted || j.Conclusion != "success" {
		t.Fatalf("job: %s %s\n%s", j.State, j.Conclusion, r.timeline(id))
	}
	if depot.count() != 1 || circle.count() != 0 || relay.count() != 0 {
		t.Fatalf("starts: %d on Depot, %d on CircleCI, %d through the relay", depot.count(), circle.count(), relay.count())
	}
	if spec := depot.starts[0]; spec.Pool != p.ID || spec.Machine != "2x8" || spec.GitHubHosted || spec.MemMB != 0 {
		t.Fatalf("spec: %+v", spec)
	}
	if tl := r.timeline(id); !strings.Contains(tl, "on a 2x8 machine through Depot") {
		t.Fatalf("timeline:\n%s", tl)
	}
}

// Without Depot here, a pool on Depot takes no jobs, even if it is the
// only provider there could be.
func TestPoolOnDepotWithoutDepot(t *testing.T) {
	r := newPoolRig(t)
	r.depotPool("Depot", 1)
	id := r.queue("acme/api", 2)
	r.pass(3)
	if j := r.job(id); j.State != model.JobQueued {
		t.Fatalf("job: %s\n%s", j.State, r.timeline(id))
	}
}

// Depot that cannot be asked does not make its runners look gone while the
// other providers answer.
func TestDepotDownKeepsItsRunners(t *testing.T) {
	r := newPoolRig(t)
	depot := &onlyHosts{Hosts: r.world, part: "-depot-"}
	r.eng.Relay, r.eng.Depot = &onlyHosts{Hosts: r.world, part: "-github-"}, depot
	r.depotPool("Depot", 1)
	r.settings(func(s *model.Settings) { s.JobTimeoutSec = 24 * 3600 })
	id := r.queue("acme/api", 1_000_000)
	r.run(3)
	j := r.job(id)
	if j.State != model.JobRunning {
		t.Fatalf("job: %s", j.State)
	}
	depot.down = true
	for i := 0; i < 6; i++ {
		r.advance(30)
		r.pass(2)
	}
	if x := r.runner(j.RunnerID); x.State != model.RunnerBusy {
		t.Fatalf("judged gone while Depot could not be asked: %s %q", x.State, x.Error)
	}
}

// Only the included minutes: the pool follows the sandbox minutes of the
// whole organisation on Depot, and adds what its own runners used since the
// last reading, larger machines at their rate.
func TestBudgetOfIncludedMinutesOnDepot(t *testing.T) {
	r := newPoolRig(t)
	r.eng.Depot, r.eng.DepotBilling = r.world, r.world
	p := r.depotPool("Depot", 1, func(p *model.Pool) { p.BudgetKind = model.BudgetFree })
	// 19,990 of 20,000, by other sandboxes of the organisation too.
	r.world.SetUsage(p.ID, model.PoolUsage{IncludedMin: 20000, IncludedUsedMin: 19990}, nil)
	a := r.queue("acme/api", 12)
	r.run(25)
	if j := r.job(a); j.State != model.JobCompleted {
		t.Fatalf("within the budget: %s %q\n%s", j.State, j.Reason, r.timeline(a))
	}
	got := r.poolRow(p.ID)
	// Two started minutes, at the rate of the larger machine (8 CPUs: 4).
	if used := engine.PoolIncluded(got, nil, nil, r.clock.Load()); used != 19990+float64(got.UsedSec)/60*4 {
		t.Fatalf("included minutes used: %v (%d s of its own)", used, got.UsedSec)
	}
	b := r.queue("acme/api", 12)
	r.run(25)
	_ = b
	c := r.queue("acme/api", 1)
	r.pass(2)
	if j := r.job(c); j.State != model.JobQueued || !strings.Contains(j.Reason, "the 20,000 sandbox minutes of the plan on Depot are used up") {
		t.Fatalf("over the budget: %s %q", j.State, j.Reason)
	}
	// A new billing period on Depot.
	r.world.SetUsage(p.ID, model.PoolUsage{IncludedMin: 20000, IncludedUsedMin: 3}, nil)
	r.advance(16 * 60)
	r.run(20)
	if j := r.job(c); j.State != model.JobCompleted {
		t.Fatalf("after the reading: %s %q", j.State, j.Reason)
	}
}

// A budget in dollars on Depot is what the sandboxes cost beyond the plan.
func TestBudgetInDollarsOnDepot(t *testing.T) {
	r := newPoolRig(t)
	r.eng.Depot, r.eng.DepotBilling = r.world, r.world
	p := r.depotPool("Depot", 1, func(p *model.Pool) { p.BudgetKind, p.BudgetUSD = model.BudgetDollars, 6 })
	r.world.SetUsage(p.ID, model.PoolUsage{IncludedMin: 20000, IncludedUsedMin: 20500}, nil)
	a := r.queue("acme/api", 1)
	r.run(10)
	if j := r.job(a); j.State != model.JobCompleted {
		t.Fatalf("within the budget: %s %q", j.State, j.Reason)
	}
	r.world.SetUsage(p.ID, model.PoolUsage{IncludedMin: 20000, IncludedUsedMin: 21000}, nil)
	r.advance(16 * 60)
	r.pass(2)
	if got := engine.PoolSpent(r.poolRow(p.ID), nil, nil, r.clock.Load()); got != 6 {
		t.Fatalf("spent: %v", got)
	}
	b := r.queue("acme/api", 1)
	r.pass(2)
	if j := r.job(b); j.State != model.JobQueued || !strings.Contains(j.Reason, "have cost $6 beyond the plan, and the budget of Depot is $6") {
		t.Fatalf("over the budget: %s %q", j.State, j.Reason)
	}
	// Without a reading its budget rests on nothing: it waits.
	r.world.SetUsage(p.ID, model.PoolUsage{}, fmt.Errorf("depot does not answer"))
	r.advance(4 * 3600)
	r.pass(3)
	if j := r.job(b); !strings.Contains(j.Reason, "waits for its usage from Depot") {
		t.Fatalf("without a reading: %q", j.Reason)
	}
}

// Pools of one organisation on Depot share the minutes of its plan: what the
// runners of one used since the last reading counts for the other too.
func TestPoolsOfOneOrganisationOnDepotShareItsMinutes(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC).UnixMilli()
	pool := func(id, account, used int64) model.Pool {
		return model.Pool{ID: id, Name: "Depot", Kind: model.PoolDepot, Standard: "2x8", Large: "4x16", BudgetKind: model.BudgetFree,
			Depot: model.DepotPool{AccountID: account, Plan: "startup"}, Month: "2026-12", UsedSec: used,
			Usage: model.PoolUsage{Month: "2026-12", At: now - 60_000, IncludedMin: 20000, IncludedUsedMin: 19980}}
	}
	a, b, other := pool(1, 1, 0), pool(2, 1, 300), pool(3, 2, 6000)
	runners := []model.Runner{{WorkerID: b.WorkerID(), State: model.RunnerBusy, Size: model.SizeStandard, OnlineAt: now - 6*60_000}}
	pools := []model.Pool{a, b, other}
	// 5 ended minutes at 4 CPUs are 10 of the plan, and 6 run on 2 CPUs.
	if got := engine.PoolIncluded(a, pools, runners, now); got != 19996 {
		t.Fatalf("used: %v", got)
	}
	if why := engine.PoolBudget(a, pools, runners, now); why != "" {
		t.Fatal(why)
	}
	if why := engine.PoolBudget(a, pools, runners, now+4*60_000); !strings.Contains(why, "are used up") {
		t.Fatalf("not used up: %q", why)
	}
	// What the reading had already counted is not counted again.
	a.Usage.OwnSec = 600
	if got := engine.PoolIncluded(a, pools, runners, now); got != 19986 {
		t.Fatalf("used after the reading: %v", got)
	}
}

// Inside a tier everyone with room takes turns, workers and pools alike, and
// a restart does not start the round anew. A higher tier gets nothing while
// the tier has room.
func TestWorkersAndPoolsOfATierTakeTurns(t *testing.T) {
	r := newPoolRig(t)
	w := r.workerSized("alpha", 1, 64, 256*1024)
	v := r.workerSized("beta", 1, 64, 256*1024)
	p := r.pool("First", 1, func(p *model.Pool) { p.Max = 50 })
	q := r.pool("Second", 1, func(p *model.Pool) { p.Max = 50 })
	waits := r.pool("Waits", 1, func(p *model.Pool) { p.Max, p.AfterSec = 50, 3600 })
	later := r.pool("Later", 2, func(p *model.Pool) { p.Max = 50 })
	count := func() map[int64]int {
		n := map[int64]int{}
		for _, x := range r.active() {
			n[x.WorkerID]++
		}
		return n
	}
	// Twelve at once, in one pass.
	for range 12 {
		r.queue("acme/api", 10_000)
	}
	r.pass(1)
	for _, id := range []int64{w.ID, v.ID, p.WorkerID(), q.WorkerID()} {
		if got := count()[id]; got != 3 {
			t.Fatalf("%d has %d of 12 jobs: %v", id, got, count())
		}
	}
	// One by one, with restarts between them.
	for range 8 {
		r.advance(1)
		r.boot()
		r.eng.Relay = r.world
		r.queue("acme/api", 10_000)
		r.pass(1)
	}
	for _, id := range []int64{w.ID, v.ID, p.WorkerID(), q.WorkerID()} {
		if got := count()[id]; got != 5 {
			t.Fatalf("%d has %d of 20 jobs: %v", id, got, count())
		}
	}
	if n := count(); n[waits.WorkerID()] != 0 || n[later.WorkerID()] != 0 {
		t.Fatalf("too early: %v", n)
	}
}

// Whoever has no room misses its turn; the others go on evenly, and it does
// not get a pile of jobs when it has room again.
func TestFullPoolMissesItsTurn(t *testing.T) {
	r := newPoolRig(t)
	p := r.pool("First", 1, func(p *model.Pool) { p.Max = 50 })
	q := r.pool("Second", 1, func(p *model.Pool) { p.Max = 1 })
	s := r.pool("Third", 1, func(p *model.Pool) { p.Max = 50 })
	queue := func(n int) {
		for range n {
			r.queue("acme/api", 10_000)
		}
		r.pass(1)
	}
	queue(9)
	if a, b, c := len(r.on(p)), len(r.on(q)), len(r.on(s)); a != 4 || b != 1 || c != 4 {
		t.Fatalf("%d, %d, %d", a, b, c)
	}
	must(t, r.st.Tx(func(tx *store.Tx) error {
		row, _ := tx.Pool(q.ID)
		row.Max = 50
		return tx.SavePool(row)
	}))
	queue(6)
	if a, b, c := len(r.on(p)), len(r.on(q)), len(r.on(s)); a != 6 || b != 3 || c != 6 {
		t.Fatalf("with room again: %d, %d, %d", a, b, c)
	}
}
