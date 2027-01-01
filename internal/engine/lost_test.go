package engine_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/saschazesiger/CI-Plane/internal/engine"
	"github.com/saschazesiger/CI-Plane/internal/model"
	"github.com/saschazesiger/CI-Plane/internal/provider"
	"github.com/saschazesiger/CI-Plane/internal/sim"
)

// bent is the world with single answers changed.
type bent struct {
	*sim.World
	job   func(id int64) error
	start func(ctx context.Context, w model.Worker) error
}

func (b *bent) Job(ctx context.Context, a int64, repo string, id int64) (engine.JobEvent, error) {
	if b.job != nil {
		if err := b.job(id); err != nil {
			return engine.JobEvent{}, err
		}
	}
	return b.World.Job(ctx, a, repo, id)
}

func (b *bent) Start(ctx context.Context, w model.Worker, s engine.RunnerSpec) error {
	if b.start != nil {
		if err := b.start(ctx, w); err != nil {
			return err
		}
	}
	return b.World.Start(ctx, w, s)
}

func (r *rig) bend(b *bent) {
	b.World = r.world
	r.eng = engine.New(r.st, b, b)
	r.eng.SetClock(r.clock.Load)
	eng := r.eng
	r.world.Deliver = func(ev engine.JobEvent) { _ = eng.HandleJob(ev) }
}

func (r *rig) passes(n, sec int) {
	for range n {
		r.advance(sec)
		r.pass(2)
	}
}

func (r *rig) wantReruns(id int64, n int) {
	r.t.Helper()
	if len(r.world.Reruns) != n {
		r.t.Fatalf("run again %d times, want %d; rerun=%q\n%s", len(r.world.Reruns), n, r.job(id).Rerun, r.timeline(id))
	}
}

// The worker and CI-Plane go away together, and GitHub fails the job before
// CI-Plane is back: since when the worker is away is not known any more.
func TestWorkerLostWhileCIPlaneWasDown(t *testing.T) {
	r := newRig(t)
	a := r.worker("alpha", 1)
	b := r.worker("beta", 2)
	id, run := r.running("acme/api", 1000)
	r.world.Disconnect(a.ID)
	r.world.DropWebhooks = true
	r.world.Lose(run.Name)
	r.advance(900)
	r.world.DropWebhooks = false
	r.boot()
	r.pass(2)
	r.passes(20, 60)
	r.wantReruns(id, 1)
	if j := r.job(r.world.Reruns[id]); r.runner(j.RunnerID).WorkerID != b.ID {
		t.Fatalf("the new attempt is on worker %d", r.runner(j.RunnerID).WorkerID)
	}
}

// GitHub knows that the runner is gone before CI-Plane has looked.
func TestCrashThatGitHubSawFirst(t *testing.T) {
	for _, lost := range []bool{false, true} {
		t.Run(fmt.Sprintf("webhook lost %v", lost), func(t *testing.T) {
			r := newRig(t)
			r.worker("alpha", 1)
			id, run := r.running("acme/api", 1000)
			r.world.Kill(run.Name, 137)
			r.world.DropWebhooks = lost
			r.world.Lose(run.Name)
			r.world.DropWebhooks = false
			r.passes(20, 5)
			r.wantReruns(id, 1)
		})
	}
}

// The runner exits with 0 whatever stopped it. A step that never ended
// tells; without one the job failed by itself.
func TestRunnerThatDisappearedButExitedNormally(t *testing.T) {
	for _, c := range []struct {
		name       string
		unfinished bool
		oom        bool
		want       int
	}{{"unfinished", true, false, 1}, {"finished", false, false, 0}, {"at its own limit", true, true, 0}} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t)
			r.worker("alpha", 1)
			id, run := r.running("acme/api", 1000)
			if c.oom {
				r.world.OutOfMemory(run.Name, false)
			}
			r.world.Kill(run.Name, 0)
			r.passes(1, 5)
			if c.unfinished {
				r.world.LoseUnfinished(run.Name)
			} else {
				r.world.Lose(run.Name)
			}
			r.passes(20, 10)
			r.wantReruns(id, c.want)
		})
	}
}

// The new attempt of a lost job starts on another worker, although the one
// it was lost on is there and first in turn.
func TestNewAttemptAvoidsTheWorkerOfTheLostOne(t *testing.T) {
	r := newRig(t)
	a := r.worker("alpha", 1)
	b := r.worker("beta", 2)
	id, run := r.running("acme/api", 1000)
	if run.WorkerID != a.ID {
		t.Fatal("not on the first tier")
	}
	r.world.Kill(run.Name, 137)
	r.passes(1, 5)
	r.world.Lose(run.Name)
	r.passes(3, 5)
	r.wantReruns(id, 1)
	if j := r.job(r.world.Reruns[id]); r.runner(j.RunnerID).WorkerID != b.ID {
		t.Fatalf("the new attempt is on worker %d\n%s", r.runner(j.RunnerID).WorkerID, r.timeline(j.ID))
	}
}

// GitHub does not find a job for a moment: the job stays. When it says so
// for long, the job was deleted.
func TestJobGitHubDoesNotFind(t *testing.T) {
	r := newRig(t)
	n := 1
	w := &bent{job: func(int64) error {
		if n--; n >= 0 {
			return engine.ErrGone
		}
		return nil
	}}
	r.bend(w)
	id := r.queue("acme/api", 2)
	r.pass(1)
	r.passes(2, 61)
	if j := r.job(id); j.State != model.JobQueued {
		t.Fatalf("after one 404: %s %s", j.State, j.Conclusion)
	}
	n = 1000
	r.passes(13, 61)
	if j := r.job(id); j.State != model.JobCompleted || j.Conclusion != "deleted" {
		t.Fatalf("after many: %s %s", j.State, j.Conclusion)
	}
}

// GitHub shows a job as running without saying where: it keeps its runner.
func TestRunningWithoutARunnerName(t *testing.T) {
	r := newRig(t)
	r.worker("alpha", 1)
	id := r.queue("acme/api", 1000)
	r.pass(2)
	rid := r.job(id).RunnerID
	must(t, r.eng.HandleJob(engine.JobEvent{Action: "in_progress", ID: id, AccountID: orgID, RepoID: 1, Repo: "acme/api"}))
	if r.runner(rid).JobID != id || r.job(id).RunnerID != rid {
		t.Fatal("its runner was given away")
	}
}

// An ended runner whose job is known to be over is removed at once, and
// GitHub is asked nothing about the other jobs.
func TestEndedRunnerAsksNothingNeedless(t *testing.T) {
	r := newRig(t)
	for i := range 8 {
		r.worker(fmt.Sprintf("w%d", i), 1)
	}
	for range 20 {
		r.queue("acme/api", 100000)
	}
	id, run := r.running("acme/api", 8)
	asked := func() (n int) {
		for _, c := range r.world.JobCalls {
			n += c
		}
		return n
	}
	before := asked()
	for r.job(id).State != model.JobCompleted {
		r.world.Step()
	}
	r.advance(5)
	r.pass(2)
	if got := r.runner(run.ID).State; got != model.RunnerRemoved {
		t.Errorf("after one listing the runner is %s", got)
	}
	if n := asked() - before; n != 0 {
		t.Errorf("GitHub was asked %d times", n)
	}
}

// Neither a lost connection nor CI-Plane being stopped is the fault of the
// worker.
func TestStartsThatSayNothingAboutTheWorker(t *testing.T) {
	r := newRig(t)
	wk := r.worker("alpha", 1)
	n := 5
	w := &bent{start: func(context.Context, model.Worker) error {
		if n--; n >= 0 {
			return fmt.Errorf("%w: the SSH connection was lost", provider.ErrPassing)
		}
		return nil
	}}
	r.bend(w)
	id := r.queue("acme/api", 1000)
	r.passes(4, 40)
	if x := r.workerRow(wk.ID); x.Failures != 0 || x.State != model.WorkerOnline {
		t.Fatalf("lost connections: %d failures, %s", x.Failures, x.State)
	}
	n = 0

	ctx, cancel := context.WithCancel(context.Background())
	w.start = func(ctx context.Context, _ model.Worker) error {
		cancel()
		<-ctx.Done()
		return errors.New("the worker did not finish in time")
	}
	for range 20 {
		r.advance(400)
		r.eng.Tick(ctx)
		r.eng.Wait()
	}
	if ctx.Err() == nil {
		t.Fatal("nothing was started")
	}
	if strings.Contains(r.timeline(id), "did not finish") || r.workerRow(wk.ID).Failures != 0 {
		t.Fatalf("the stop counts as a failed start:\n%s", r.timeline(id))
	}
	w.start = nil
	r.boot()
	for i := 0; i < 6 && r.job(id).State != model.JobRunning; i++ {
		r.passes(1, 5)
		r.world.Step()
	}
	if j := r.job(id); j.State != model.JobRunning {
		t.Fatalf("after the restart: %s %q", j.State, j.Reason)
	}
}

// A restart connects to every worker anew: that is no interruption. One that
// stays away is shown as unreachable, and gets no jobs from the first moment.
func TestConnectingAfterARestartIsNoOutage(t *testing.T) {
	r := newRig(t)
	w := r.worker("alpha", 1)
	r.pass(2)
	r.world.Disconnect(w.ID)
	r.boot()
	id := r.queue("acme/api", 1000)
	r.pass(2)
	if x := r.workerRow(w.ID); x.State != model.WorkerOnline || r.job(id).State != model.JobQueued {
		t.Fatalf("just started: worker %s, job %s", x.State, r.job(id).State)
	}
	r.advance(6)
	r.pass(2)
	if x := r.workerRow(w.ID); x.State != model.WorkerUnreachable {
		t.Fatalf("after a while: %s", x.State)
	}
	r.world.Connect(w.ID)
	r.pass(2)
	if x := r.workerRow(w.ID); x.State != model.WorkerOnline || r.job(id).State != model.JobAssigned {
		t.Fatalf("back: worker %s, job %s", x.State, r.job(id).State)
	}
}
