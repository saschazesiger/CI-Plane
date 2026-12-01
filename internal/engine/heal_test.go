package engine_test

import (
	"strings"
	"testing"

	"github.com/saschazesiger/CI-Plane/internal/engine"
	"github.com/saschazesiger/CI-Plane/internal/model"
	"github.com/saschazesiger/CI-Plane/internal/store"
)

// running queues a job and lets it start; it returns the job and its runner.
func (r *rig) running(repo string, steps int, labels ...string) (int64, model.Runner) {
	r.t.Helper()
	id := r.queue(repo, steps, labels...)
	for i := 0; i < 3; i++ {
		r.pass(2)
		r.world.Step()
	}
	r.pass(2)
	j := r.job(id)
	if j.State != model.JobRunning {
		r.t.Fatalf("job %d did not start: %s %q", id, j.State, j.Reason)
	}
	return id, r.runner(j.RunnerID)
}

// A worker that goes away while a job runs: GitHub fails the job, CI-Plane
// has it run again, and the new attempt starts on a worker that is there.
func TestJobOfALostWorkerRunsAgainElsewhere(t *testing.T) {
	r := newRig(t)
	a := r.worker("alpha", 1)
	b := r.worker("beta", 2)
	id, run := r.running("acme/api", 1000)
	if run.WorkerID != a.ID {
		t.Fatalf("job on worker %d, want %d", run.WorkerID, a.ID)
	}

	r.world.Disconnect(a.ID)
	r.pass(2)
	r.advance(120)
	r.pass(2)
	// CI-Plane cannot reach the worker, but the worker may still reach
	// GitHub and finish: nothing is decided before GitHub has spoken.
	if j := r.job(id); j.State != model.JobRunning || j.Rerun != "" {
		t.Fatalf("while GitHub has not spoken: %s rerun=%q", j.State, j.Rerun)
	}

	r.world.FailRerun = 2 // other jobs of the run are still going on
	r.world.Lose(run.Name)
	r.pass(2)
	// Lost, or failed by itself while only the way to the worker was down?
	// That is open until the worker is back or has stayed away long enough.
	if j := r.job(id); j.State != model.JobCompleted || j.Rerun != model.RerunCheck || len(r.world.Reruns) != 0 {
		t.Fatalf("after GitHub failed it: %s rerun=%q\n%s", j.State, j.Rerun, r.timeline(id))
	}
	r.advance(301)
	r.pass(2)
	if j := r.job(id); j.Rerun != model.RerunWanted {
		t.Fatalf("after the worker stayed away: rerun=%q\n%s", j.Rerun, r.timeline(id))
	}
	for i := 0; i < 6 && r.job(id).Rerun == model.RerunWanted; i++ {
		r.advance(60)
		r.pass(2)
	}
	if j := r.job(id); j.Rerun != model.RerunDone {
		t.Fatalf("rerun=%q\n%s", j.Rerun, r.timeline(id))
	}
	again := r.world.Reruns[id]
	if again == 0 {
		t.Fatal("GitHub was not asked to run the job again")
	}
	r.pass(2)
	j := r.job(again)
	if j.State != model.JobAssigned || j.RunAttempt != 2 || r.runner(j.RunnerID).WorkerID != b.ID {
		t.Fatalf("new attempt: %s attempt %d %q", j.State, j.RunAttempt, j.Reason)
	}
	if !strings.Contains(r.timeline(id), "went offline while it ran and did not come back") {
		t.Fatalf("timeline does not say why:\n%s", r.timeline(id))
	}
	// A restart in between changes nothing: the intent is stored.
	r.boot()
	r.pass(2)
	if len(r.world.Reruns) != 1 {
		t.Fatalf("run again %d times", len(r.world.Reruns))
	}
}

// Only the way to the worker was down: it still reached GitHub and the job
// failed by itself. When the worker is back, the runner turns out to have
// ended normally, and the job is not run again.
func TestFailedJobBehindABrokenConnectionIsNotRunAgain(t *testing.T) {
	r := newRig(t)
	w := r.worker("alpha", 1)
	id, run := r.running("acme/api", 1000)
	r.world.Disconnect(w.ID)
	r.pass(1)
	r.advance(60)
	r.world.Lose(run.Name)    // GitHub: failure
	r.world.Kill(run.Name, 0) // the runner reported it and exited
	r.pass(2)
	if j := r.job(id); j.Rerun != model.RerunCheck {
		t.Fatalf("rerun=%q", j.Rerun)
	}
	r.advance(60)
	r.pass(2)
	// The containers are the evidence: they stay until the verdict.
	if len(r.world.Containers(w.ID)) != 1 {
		t.Fatal("the containers were removed before the verdict")
	}
	r.world.Connect(w.ID)
	for i := 0; i < 6; i++ {
		r.pass(2)
		r.advance(6)
	}
	if j := r.job(id); j.Rerun != "" || len(r.world.Reruns) != 0 || !strings.Contains(r.timeline(id), "failed by itself") {
		t.Fatalf("rerun=%q reruns=%v\n%s", j.Rerun, r.world.Reruns, r.timeline(id))
	}
	r.clean(w)
}

// The worker comes back, but the runner did not end normally (it lost
// GitHub, or was killed with a reboot): the job is run again.
func TestJobLostBehindABrokenConnectionRunsAgain(t *testing.T) {
	r := newRig(t)
	w := r.worker("alpha", 1)
	id, run := r.running("acme/api", 1000)
	r.world.Disconnect(w.ID)
	r.pass(1)
	r.advance(60)
	r.world.Lose(run.Name)
	r.world.Kill(run.Name, 137)
	r.pass(2)
	r.world.Connect(w.ID)
	for i := 0; i < 4; i++ {
		r.pass(2)
		r.advance(6)
	}
	if j := r.job(id); j.Rerun != model.RerunDone || r.world.Reruns[id] == 0 {
		t.Fatalf("rerun=%q\n%s", j.Rerun, r.timeline(id))
	}
}

// The runner came online and took a job just while its worker could not be
// reached. It is not given up as "still starting": that would remove its
// containers in the middle of the job once the worker is back.
func TestRunnerThatTookAJobBehindABrokenConnectionStays(t *testing.T) {
	r := newRig(t)
	w := r.worker("alpha", 1)
	id := r.queue("acme/api", 1000)
	r.pass(2)
	run := r.runner(r.job(id).RunnerID)
	r.world.Disconnect(w.ID)
	r.world.DropWebhooks = true
	r.world.Step() // online
	r.world.Step() // takes the job; CI-Plane hears nothing
	r.world.DropWebhooks = false
	r.pass(1)
	r.advance(40)
	for i := 0; i < 4; i++ {
		r.pass(2)
		r.advance(16)
	}
	if got, j := r.runner(run.ID), r.job(id); got.State != model.RunnerBusy || j.State != model.JobRunning {
		t.Fatalf("runner %s, job %s\n%s", got.State, j.State, r.timeline(id))
	}
	r.world.Connect(w.ID)
	r.pass(3)
	if len(r.world.Containers(w.ID)) != 1 || r.world.JobState(id) != "in_progress" {
		t.Fatal("the running job was removed")
	}
}

// A job that fails by itself is the job's business.
func TestFailedJobOnAHealthyWorkerIsNotRunAgain(t *testing.T) {
	r := newRig(t)
	r.worker("alpha", 1)
	id, run := r.running("acme/api", 1000)
	r.world.Lose(run.Name) // GitHub reports "failure" while the worker is fine
	r.pass(3)
	if j := r.job(id); j.State != model.JobCompleted || j.Rerun != "" || len(r.world.Reruns) != 0 {
		t.Fatalf("%s rerun=%q, reruns %v", j.State, j.Rerun, r.world.Reruns)
	}
}

// A worker that reboots is back within a minute, but the job is gone with
// its containers all the same.
func TestJobKilledWithItsRunnerRunsAgain(t *testing.T) {
	r := newRig(t)
	w := r.worker("alpha", 1)
	id, run := r.running("acme/api", 1000)
	r.world.Kill(run.Name, 137)
	for i := 0; i < 4; i++ {
		r.pass(2)
		r.advance(6)
	}
	if j := r.job(id); j.State != model.JobRunning || j.Rerun != model.RerunLost {
		t.Fatalf("after the runner was killed: %s rerun=%q\n%s", j.State, j.Rerun, r.timeline(id))
	}
	r.world.Lose(run.Name)
	r.pass(4)
	if j := r.job(id); j.Rerun != model.RerunDone || r.world.Reruns[id] == 0 {
		t.Fatalf("rerun=%q\n%s", j.Rerun, r.timeline(id))
	}
	_ = w
}

// A worker that keeps dying must not run the same job for ever.
func TestLostJobIsRunAgainOnlyTwice(t *testing.T) {
	r := newRig(t)
	w := r.worker("alpha", 1)
	id, run := r.running("acme/api", 1000)
	must(t, r.st.Tx(func(tx *store.Tx) error {
		j, err := tx.Job(id)
		if err != nil {
			return err
		}
		j.RunAttempt = model.MaxRunAttempts
		return tx.SaveJob(j)
	}))
	r.world.Disconnect(w.ID)
	r.pass(1)
	r.advance(60)
	r.world.Lose(run.Name)
	r.pass(2)
	r.advance(301)
	r.pass(3)
	if j := r.job(id); j.Rerun != model.RerunFailed || len(r.world.Reruns) != 0 || !strings.Contains(r.timeline(id), "not run again") {
		t.Fatalf("rerun=%q\n%s", j.Rerun, r.timeline(id))
	}
}

// A runner that was still starting on a worker that goes away moves at
// once, and the worker is not blamed for it.
func TestStartingRunnerMovesWhenItsWorkerGoesOffline(t *testing.T) {
	r := newRig(t)
	a := r.worker("alpha", 1)
	b := r.worker("beta", 2)
	r.world.NeverConnect[a.ID] = true
	id := r.queue("acme/api", 5)
	r.pass(2)
	if got := r.runner(r.job(id).RunnerID); got.WorkerID != a.ID || got.State != model.RunnerStarting {
		t.Fatalf("runner on %d in %s", got.WorkerID, got.State)
	}
	r.world.Disconnect(a.ID)
	r.pass(1)
	r.advance(10)
	r.pass(2)
	if j := r.job(id); j.State != model.JobAssigned || r.runner(j.RunnerID).WorkerID != a.ID {
		t.Fatalf("a short interruption moved the job: %s", j.State)
	}
	r.advance(25)
	for i := 0; i < 4; i++ {
		r.pass(2)
		r.advance(3)
	}
	j := r.job(id)
	if j.State != model.JobAssigned || r.runner(j.RunnerID).WorkerID != b.ID {
		t.Fatalf("job did not move to the other worker: %s %q\n%s", j.State, j.Reason, r.timeline(id))
	}
	if w := r.workerRow(a.ID); w.Failures != 0 {
		t.Fatalf("the unreachable worker was blamed: %d failures", w.Failures)
	}
}

// CI-Plane restarts right after the containers of a runner came up, before
// it could store that. The runner is kept as it is: starting it again would
// remove its containers, perhaps in the middle of a job.
func TestInterruptedStartKeepsTheRunner(t *testing.T) {
	r := newRig(t)
	w := r.worker("alpha", 1)
	id := r.queue("acme/api", 3)
	r.pass(2)
	run := r.runner(r.job(id).RunnerID)
	if run.State != model.RunnerStarting || run.ForgeID == 0 {
		t.Fatalf("runner: %s forge %d", run.State, run.ForgeID)
	}
	// The state as it was just before the last write.
	must(t, r.st.Tx(func(tx *store.Tx) error {
		run.State, run.StartedAt = model.RunnerProvisioning, 0
		return tx.SaveRunner(run)
	}))
	r.world.Step() // the runner is online ...
	r.world.Step() // ... and has taken the job; the webhook is lost in the restart
	r.boot()
	r.pass(3)
	if r.world.Starts[w.ID] != 1 {
		t.Fatalf("the runner was started %d times", r.world.Starts[w.ID])
	}
	if got := r.runner(run.ID); got.State == model.RunnerProvisioning || got.State == model.RunnerCleaning || got.Failed {
		t.Fatalf("runner after the restart: %s failed=%v error=%q", got.State, got.Failed, got.Error)
	}
	r.run(8)
	if j := r.job(id); j.State != model.JobCompleted || j.Conclusion != "success" {
		t.Fatalf("job: %s %s\n%s", j.State, j.Conclusion, r.timeline(id))
	}
	r.clean(w)
}

// A runner that connects and then exits without a job must not start over
// and over: the job waits longer each time and prefers another worker.
func TestRunnerThatExitsIdleBacksOff(t *testing.T) {
	r := newRig(t)
	w := r.worker("alpha", 1)
	id := r.queue("acme/api", 5)
	r.pass(2)
	name := r.runner(r.job(id).RunnerID).Name
	r.world.Kill(name, 1)
	// Online on GitHub for a moment, then gone.
	must(t, r.st.Tx(func(tx *store.Tx) error {
		run, err := tx.RunnerByName(name)
		if err != nil {
			return err
		}
		run.State, run.OnlineAt = model.RunnerIdle, r.clock.Load()
		return tx.SaveRunner(run)
	}))
	for i := 0; i < 3 && r.job(id).Attempts == 0; i++ {
		r.advance(6)
		r.pass(1)
	}
	j := r.job(id)
	if j.State != model.JobQueued || j.Attempts != 1 || j.NextTryAt <= r.clock.Load() || j.AvoidWorker != w.ID {
		t.Fatalf("job: %s attempts %d avoid %d\n%s", j.State, j.Attempts, j.AvoidWorker, r.timeline(id))
	}
	if got := r.workerRow(w.ID); got.Failures != 1 {
		t.Fatalf("worker failures: %d", got.Failures)
	}
}

// With more open jobs than one pass may ask about, every job gets its turn,
// and none is asked more often than it is due.
func TestEveryOpenJobIsRefreshedInTurn(t *testing.T) {
	r := newRig(t)
	var ids []int64
	for i := 0; i < 45; i++ { // no worker: they stay queued
		ids = append(ids, r.queue("acme/api", 5))
	}
	r.pass(1)
	for i := 0; i < 4; i++ {
		r.advance(61)
		r.pass(1)
	}
	for _, id := range ids {
		if n := r.world.JobCalls[id]; n < 2 || n > 4 {
			t.Fatalf("job %d was asked about %d times in four passes; calls: %v", id, n, r.world.JobCalls)
		}
	}
}

// GitHub registers no runners for an account (app suspended, outage). The
// first failure is enough: no further runner is started for that account
// until the wait is over, and afterwards everything continues by itself.
func TestNoRunnersAreStartedWhileGitHubRefuses(t *testing.T) {
	r := newRig(t)
	w := r.worker("alpha", 1)
	r.world.FailCreate = 1
	j1 := r.queue("acme/api", 3)
	r.pass(2)
	j2 := r.queue("acme/web", 3)
	r.pass(2)
	if j := r.job(j2); j.State != model.JobQueued || !strings.Contains(j.Reason, "does not register runners") {
		t.Fatalf("second job: %s %q", j.State, j.Reason)
	}
	if n := len(r.active()); n > 1 {
		t.Fatalf("%d runners while GitHub refuses", n)
	}
	r.advance(10)
	r.run(12)
	for _, id := range []int64{j1, j2} {
		if j := r.job(id); j.State != model.JobCompleted {
			t.Fatalf("job %d after GitHub answered again: %s %q", id, j.State, j.Reason)
		}
	}
	r.clean(w)
}

// The app was uninstalled: its jobs wait without a runner being tried, and
// are closed once GitHub itself would have given them up.
func TestJobsOfAnUninstalledAppWaitAndExpire(t *testing.T) {
	r := newRig(t)
	r.worker("alpha", 1)
	must(t, r.st.Tx(func(tx *store.Tx) error {
		a, err := tx.Account(orgID)
		if err != nil {
			return err
		}
		a.InstallationID = 0
		return tx.SaveAccount(a)
	}))
	r.world.FailJobs = true
	id := r.queue("acme/api", 3)
	r.pass(3)
	if j := r.job(id); j.State != model.JobQueued || !strings.Contains(j.Reason, "not installed") || len(r.active()) != 0 {
		t.Fatalf("%s %q, %d runners", j.State, j.Reason, len(r.active()))
	}
	r.advance(26 * 3600)
	r.pass(2) // GitHub does not answer: noted, nothing closed on one failure
	if j := r.job(id); j.State != model.JobQueued {
		t.Fatalf("closed after one failed request: %s", j.State)
	}
	r.advance(3700)
	r.pass(2)
	if j := r.job(id); j.State != model.JobCompleted || j.Conclusion != "expired" {
		t.Fatalf("after a day: %s %s", j.State, j.Conclusion)
	}
}

// A repository takes no jobs until it is activated; the reason of a public
// one says why it should stay off.
func TestNewRepositoryIsOffUntilActivated(t *testing.T) {
	r := newRig(t)
	r.worker("alpha", 1)
	ev := engine.JobEvent{Action: "queued", ID: 9001, RunID: 9001, AccountID: orgID, RepoID: 77, Repo: "acme/open", Name: "build",
		Labels: []string{"self-hosted", "ci-plane"}}
	must(t, r.eng.HandleJob(ev))
	if j := r.job(9001); j.State != model.JobIgnored || !strings.Contains(j.Reason, "public") {
		t.Fatalf("job of a new public repository: %s %q", j.State, j.Reason)
	}
	ev.ID, ev.RepoID, ev.Repo, ev.Private = 9002, 78, "acme/closed", true
	must(t, r.eng.HandleJob(ev))
	if j := r.job(9002); j.State != model.JobIgnored || !strings.Contains(j.Reason, "not activated") {
		t.Fatalf("job of a new private repository: %s %q", j.State, j.Reason)
	}
	must(t, r.st.Tx(func(tx *store.Tx) error {
		p, err := tx.Repo(78)
		if err != nil {
			return err
		}
		p.Enabled = true
		return tx.SaveRepo(p)
	}))
	ev.ID = 9003
	must(t, r.eng.HandleJob(ev))
	if j := r.job(9003); j.State != model.JobQueued {
		t.Fatalf("job of an activated repository: %s %q", j.State, j.Reason)
	}
}

// The runners of a worker together used all the memory they may, and the
// kernel stopped a process of a job. The runner reports the failure and
// exits normally; the job is run again, whichever CI-Plane learns first.
func TestJobKilledBecauseTheWorkerWasFullRunsAgain(t *testing.T) {
	for _, githubFirst := range []bool{true, false} {
		r := newRig(t)
		r.worker("alpha", 1)
		id, run := r.running("acme/api", 1000)
		r.world.OutOfMemory(run.Name, true)
		if githubFirst {
			r.world.Lose(run.Name) // the runner reports the failed step
			r.pass(1)
			if j := r.job(id); j.State != model.JobCompleted || j.Rerun != "" {
				t.Fatalf("failure before the listing: %s rerun=%q", j.State, j.Rerun)
			}
		}
		r.world.Kill(run.Name, 0)
		for i := 0; i < 3; i++ {
			r.pass(2)
			r.advance(6)
		}
		if !githubFirst {
			if j := r.job(id); j.State != model.JobRunning || j.Rerun != model.RerunMemory {
				t.Fatalf("before GitHub has spoken: %s rerun=%q\n%s", j.State, j.Rerun, r.timeline(id))
			}
			r.world.Lose(run.Name)
			r.pass(2)
		}
		for i := 0; i < 4 && r.job(id).Rerun != model.RerunDone; i++ {
			r.advance(6)
			r.pass(2)
		}
		if j := r.job(id); j.Rerun != model.RerunDone || r.world.Reruns[id] == 0 {
			t.Fatalf("github first %v: rerun=%q\n%s", githubFirst, j.Rerun, r.timeline(id))
		}
		if tl := r.timeline(id); !strings.Contains(tl, "ran out of memory, and the kernel") || !strings.Contains(tl, "ran out of memory") {
			t.Fatalf("timeline does not say why:\n%s", tl)
		}
		if x := r.runner(run.ID); x.State != model.RunnerRemoved {
			t.Fatalf("the runner that ran it is %s", x.State)
		}
	}
}

// A job that reached the memory one job may use would only fail again: it
// is not run again, and its timeline says what to do.
func TestJobOverItsOwnMemoryIsNotRunAgain(t *testing.T) {
	r := newRig(t)
	w := r.worker("alpha", 1)
	id, run := r.running("acme/api", 1000)
	r.world.OutOfMemory(run.Name, false)
	r.world.Lose(run.Name)
	r.world.Kill(run.Name, 0)
	for i := 0; i < 3; i++ {
		r.pass(2)
		r.advance(6)
	}
	if j := r.job(id); j.Rerun != "" || len(r.world.Reruns) != 0 {
		t.Fatalf("rerun=%q reruns=%v", j.Rerun, r.world.Reruns)
	}
	if tl := r.timeline(id); !strings.Contains(tl, "a memory limit inside the job was reached: the 42.4 GB the job may use on alpha") {
		t.Fatalf("timeline does not say why:\n%s", tl)
	}
	r.clean(w)
}

// The runner is removed before a listing saw it end (its job has been over
// on GitHub for half a minute): the evidence is read before its containers
// go, and the job is run again all the same.
func TestMemoryEvidenceIsReadBeforeCleanup(t *testing.T) {
	r := newRig(t)
	r.worker("alpha", 1)
	id, run := r.running("acme/api", 1000)
	r.world.OutOfMemory(run.Name, true)
	r.world.Lose(run.Name) // the container is still running
	r.pass(2)
	r.advance(31)
	for i := 0; i < 4 && r.job(id).Rerun != model.RerunDone; i++ {
		r.pass(2)
		r.advance(6)
	}
	if j := r.job(id); j.Rerun != model.RerunDone || r.world.Reruns[id] == 0 {
		t.Fatalf("rerun=%q\n%s", j.Rerun, r.timeline(id))
	}
	if x := r.runner(run.ID); x.State != model.RunnerRemoved {
		t.Fatalf("runner %s", x.State)
	}
	if n := strings.Count(r.timeline(id), "ran out of memory, and the kernel"); n != 1 {
		t.Fatalf("said %d times:\n%s", n, r.timeline(id))
	}
}

// A job over its own limit is not run again, even when its runner crashed
// with it.
func TestJobOverItsOwnMemoryWithACrashedRunnerIsNotRunAgain(t *testing.T) {
	r := newRig(t)
	r.worker("alpha", 1)
	id, run := r.running("acme/api", 1000)
	r.world.OutOfMemory(run.Name, false)
	r.world.Kill(run.Name, 137)
	for i := 0; i < 3; i++ {
		r.pass(2)
		r.advance(6)
	}
	r.world.Lose(run.Name)
	for i := 0; i < 3; i++ {
		r.pass(2)
		r.advance(6)
	}
	if j := r.job(id); j.Rerun != "" || len(r.world.Reruns) != 0 {
		t.Fatalf("rerun=%q\n%s", j.Rerun, r.timeline(id))
	}
}

// Running out of memory is what makes a worker stop answering. When it is
// back, the runner had ended normally, but the kernel had stopped a process
// of the job while the runners were at their limit: the job is run again.
func TestJobBehindABrokenConnectionThatRanOutOfMemoryRunsAgain(t *testing.T) {
	r := newRig(t)
	w := r.worker("alpha", 1)
	id, run := r.running("acme/api", 1000)
	r.world.Disconnect(w.ID)
	r.pass(1)
	r.advance(60)
	r.world.OutOfMemory(run.Name, true)
	r.world.Lose(run.Name)
	r.world.Kill(run.Name, 0)
	r.pass(2)
	r.world.Connect(w.ID)
	for i := 0; i < 6 && r.job(id).Rerun != model.RerunDone; i++ {
		r.pass(2)
		r.advance(6)
	}
	if j := r.job(id); j.Rerun != model.RerunDone || !strings.Contains(r.timeline(id), "ran out of memory, and the kernel") {
		t.Fatalf("rerun=%q\n%s", j.Rerun, r.timeline(id))
	}
}

// On a worker without slices only Docker says that the kernel stopped a
// process, not why. A runner that crashed with it is lost as before, and the
// timeline says what may help.
func TestOutOfMemoryWithoutSliceKeepsTheCrashRule(t *testing.T) {
	r := newRig(t)
	r.worker("alpha", 1)
	id, run := r.running("acme/api", 1000)
	r.world.OutOfMemoryWithoutSlice(run.Name)
	r.world.Kill(run.Name, 137)
	for i := 0; i < 3; i++ {
		r.pass(2)
		r.advance(6)
	}
	if j := r.job(id); j.Rerun != model.RerunLost {
		t.Fatalf("rerun=%q\n%s", j.Rerun, r.timeline(id))
	}
	if tl := r.timeline(id); !strings.Contains(tl, "If the job reached the 8 GB of its size") {
		t.Fatalf("timeline:\n%s", tl)
	}
}

// A runner over its own limit whose worker was unreachable when GitHub
// failed the job is not run again either.
func TestJobOverItsOwnMemoryBehindABrokenConnectionIsNotRunAgain(t *testing.T) {
	r := newRig(t)
	w := r.worker("alpha", 1)
	id, run := r.running("acme/api", 1000)
	r.world.Disconnect(w.ID)
	r.pass(1)
	r.advance(60)
	r.world.OutOfMemory(run.Name, false)
	r.world.Lose(run.Name)
	r.world.Kill(run.Name, 137)
	r.pass(2)
	r.world.Connect(w.ID)
	for i := 0; i < 6; i++ {
		r.pass(2)
		r.advance(6)
	}
	if j := r.job(id); j.Rerun != "" || len(r.world.Reruns) != 0 {
		t.Fatalf("rerun=%q\n%s", j.Rerun, r.timeline(id))
	}
	if n := strings.Count(r.timeline(id), "job.memory"); n != 1 {
		t.Fatalf("said %d times:\n%s", n, r.timeline(id))
	}
}
