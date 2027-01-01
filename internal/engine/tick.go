package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/saschazesiger/CI-Plane/internal/model"
	"github.com/saschazesiger/CI-Plane/internal/provider"
	"github.com/saschazesiger/CI-Plane/internal/store"
)

// snapshot is the state one pass works on.
type snapshot struct {
	now       int64
	providers *provider.Registry
	set       model.Settings
	accounts  map[int64]model.Account
	repos     map[int64]model.Repo
	workers   []model.Worker
	worker    map[int64]model.Worker
	status    map[int64]WorkerStatus
	runners   []model.Runner
	jobs      []model.Job
	job       map[int64]model.Job
	pools     []model.Pool // by tier, then position
	// turns is when a worker or pool was last given a job, by worker id:
	// in a tier, the one for which it is the longest ago goes next.
	turns map[int64]int64
}

func (e *Engine) load() (*snapshot, error) {
	s := &snapshot{now: e.now(), providers: e.Providers, accounts: map[int64]model.Account{}, repos: map[int64]model.Repo{},
		worker: map[int64]model.Worker{}, status: map[int64]WorkerStatus{}, job: map[int64]model.Job{}}
	err := e.st.View(func(tx *store.Tx) error {
		var err error
		if s.set, err = tx.Settings(); err != nil {
			return err
		}
		accs, err := tx.Accounts()
		if err != nil {
			return err
		}
		for _, a := range accs {
			s.accounts[a.ID] = a
		}
		repos, err := tx.Repos(0)
		if err != nil {
			return err
		}
		for _, r := range repos {
			s.repos[r.ID] = r
		}
		if s.workers, err = tx.Workers(); err != nil {
			return err
		}
		if s.runners, err = tx.ActiveRunners(); err != nil {
			return err
		}
		if s.jobs, err = tx.OpenJobs(); err != nil {
			return err
		}
		if e.turns == nil {
			// After a start, the runners tell whose turn it is.
			if e.turns, err = tx.LastRunners(); err != nil {
				return err
			}
		}
		s.pools, err = tx.Pools()
		return err
	})
	if err != nil {
		return nil, err
	}
	s.turns = e.turns
	for _, w := range s.workers {
		s.worker[w.ID] = w
		s.status[w.ID] = e.fleet.Status(w.ID)
	}
	for _, p := range s.pools {
		// Not in s.workers: a pool has no load to measure and is picked by
		// rules of its own (pickPool).
		s.worker[p.WorkerID()] = poolWorker(p)
		s.status[p.WorkerID()] = e.hostsOf(p.Kind).Status(p.WorkerID())
	}
	for _, j := range s.jobs {
		s.job[j.ID] = j
	}
	return s, nil
}

// Tick makes one pass. Slow work (SSH, GitHub) runs in the background; Tick
// itself only reads and writes the store.
func (e *Engine) Tick(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	s, err := e.load()
	if err != nil {
		e.logf("engine: load state: %v", err)
		return
	}
	dirty := e.workerStates(ctx, s)
	dirty = e.superviseRunners(ctx, s) || dirty
	e.watchContainers(ctx, s)
	if dirty {
		// Supervision changed runners and jobs; schedule on fresh state.
		if s, err = e.load(); err != nil {
			e.logf("engine: load state: %v", err)
			return
		}
	}
	e.readUsage(ctx, s)
	dirty = e.schedule(s) || dirty
	e.rerunLost(ctx)
	e.reconcileForge(ctx, s)
	e.housekeeping(s)
	if dirty {
		e.changed()
		e.Kick()
	}
}

// --- workers ---------------------------------------------------------------

// workerStates derives the state of every worker from its live status.
func (e *Engine) workerStates(ctx context.Context, s *snapshot) bool {
	dirty := false
	for i, w := range s.workers {
		st := s.status[w.ID]
		e.mu.Lock()
		if st.Connected {
			delete(e.downSince, w.ID)
		} else if _, ok := e.downSince[w.ID]; !ok {
			e.downSince[w.ID] = s.now
		}
		e.mu.Unlock()
		state, reason := w.State, w.StateReason
		switch {
		case !st.Connected && w.LastSeenAt == 0:
			state, reason = model.WorkerSetup, st.Error
		case !st.Connected && w.State == model.WorkerOnline && !e.down(w.ID, connectGrace):
			// CI-Plane has just started, or the connection blinks: nothing to
			// report yet. Such a worker gets no jobs all the same (available).
		case !st.Connected:
			state, reason = model.WorkerUnreachable, st.Error
		case w.Failures >= s.set.FailureThreshold:
			state = model.WorkerUnhealthy
			reason = fmt.Sprintf("%d runners in a row failed to start; checking again every 30 seconds", w.Failures)
		case st.At > 0 && st.DiskFreeMB < s.set.MinDiskFreeMB:
			state = model.WorkerDiskFull
			reason = fmt.Sprintf("%.1f GB of disk free, %.1f GB are needed", float64(st.DiskFreeMB)/1024, float64(s.set.MinDiskFreeMB)/1024)
		default:
			state, reason = model.WorkerOnline, ""
		}
		if state == model.WorkerUnhealthy {
			e.probe(ctx, w)
		}
		e.mu.Lock()
		stale := st.Connected && s.now-e.seen[w.ID] > 60_000
		e.mu.Unlock()
		resized := sizeChanged(w, st)
		if state == w.State && reason == w.StateReason && !stale && !resized {
			continue
		}
		was := w.State
		err := e.st.Tx(func(tx *store.Tx) error {
			cur, err := tx.Worker(w.ID)
			if err != nil {
				return err
			}
			cur.State, cur.StateReason = state, reason
			if st.Connected {
				cur.LastSeenAt = s.now
			}
			if sizeChanged(cur, st) {
				// The server was given other CPUs, memory or disk since it
				// was added: plan with what it has. A few megabytes more or
				// less, as after a new kernel, are not worth a line.
				if st.CPUs != cur.CPUs || abs(st.MemTotalMB-cur.MemMB)*20 > cur.MemMB {
					event(tx, model.LevelInfo, "worker.size", fmt.Sprintf("The server has %s and %.1f GB of memory now (%s and %.1f GB before); jobs are planned with them",
						count(st.CPUs, "CPU"), float64(st.MemTotalMB)/1024, count(cur.CPUs, "CPU"), float64(cur.MemMB)/1024), 0, "", w.ID)
				}
				cur.CPUs, cur.MemMB, cur.DiskMB = st.CPUs, st.MemTotalMB, st.DiskMB
			}
			if state != was {
				level := model.LevelInfo
				if state != model.WorkerOnline {
					level = model.LevelWarn
				}
				msg := "Worker is " + state
				if reason != "" {
					msg += ": " + reason
				}
				event(tx, level, "worker."+state, msg, 0, "", w.ID)
			}
			w = cur
			return tx.SaveWorker(cur)
		})
		if err != nil {
			e.logf("engine: save worker %s: %v", w.Name, err)
			continue
		}
		e.mu.Lock()
		e.seen[w.ID] = s.now
		e.mu.Unlock()
		s.workers[i], s.worker[w.ID] = w, w
		if state != was || resized {
			dirty = true
		}
	}
	return dirty
}

// sizeChanged reports whether a worker says it has other CPUs, memory or
// disk than is stored for it. Only a status that reports all of them counts.
func sizeChanged(w model.Worker, st WorkerStatus) bool {
	if !st.Connected || st.At == 0 || st.CPUs <= 0 || st.MemTotalMB <= 0 || st.DiskMB <= 0 {
		return false
	}
	return st.CPUs != w.CPUs || st.MemTotalMB != w.MemMB || st.DiskMB != w.DiskMB
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

// probe tests an unhealthy worker; success takes it back into rotation.
func (e *Engine) probe(ctx context.Context, w model.Worker) {
	e.spawn(ctx, fmt.Sprintf("probe:%d", w.ID), 2*time.Minute, func(ctx context.Context) time.Duration {
		if err := e.fleet.Probe(ctx, w); err != nil {
			return 30 * time.Second
		}
		_ = e.st.Tx(func(tx *store.Tx) error {
			cur, err := tx.Worker(w.ID)
			if err != nil {
				return err
			}
			cur.Failures = 0
			event(tx, model.LevelInfo, "worker.recovered", "A test container ran; the worker takes jobs again", 0, "", w.ID)
			return tx.SaveWorker(cur)
		})
		e.changed()
		return 30 * time.Second
	})
}

// --- runners ---------------------------------------------------------------

// superviseRunners applies timeouts and starts the next step of each runner.
func (e *Engine) superviseRunners(ctx context.Context, s *snapshot) bool {
	dirty := false
	sec := func(n int) int64 { return int64(n) * 1000 }
	// A job waits for room: spare runners give up their slot at once.
	e.mu.Lock()
	pressure := e.pressure
	e.mu.Unlock()
	var starting []model.Runner
	defer func() { e.watchOnline(ctx, s, starting) }()
	for _, r := range s.runners {
		r := r
		// A runner that was still starting on a worker that went away does
		// not wait for its start timeout: its job moves to another worker
		// now, and the worker is not blamed for a start it never saw. What
		// is left of the runner is removed when the worker is back.
		if (r.State == model.RunnerProvisioning || r.State == model.RunnerStarting) && e.down(r.WorkerID, downGrace) {
			if _, ok := s.worker[r.WorkerID]; ok {
				// Through GitHub, like a start that timed out: the runner
				// may have come online and taken a job in the meantime.
				e.giveUpStart(ctx, r, "its worker went offline before the runner was online", s.set.StartTimeoutSec, false)
				continue
			}
		}
		switch r.State {
		case model.RunnerProvisioning:
			e.spawn(ctx, r.ID, 10*time.Minute, func(ctx context.Context) time.Duration { return e.provision(ctx, r) })

		case model.RunnerStarting:
			limit := s.set.StartTimeoutSec
			if model.IsPool(r.WorkerID) {
				limit = max(limit, int(poolStartLimit.Seconds()))
			}
			if s.now-r.StartedAt > sec(limit) {
				// A run that cannot reach CI-Plane says nothing about its pool.
				blame := !model.IsPool(r.WorkerID) || s.status[r.WorkerID].Connected
				e.giveUpStart(ctx, r, fmt.Sprintf("the runner did not connect to GitHub within %d seconds", limit), limit, blame)
			} else if r.JobID == 0 && (pressure || s.now-r.SpareAt > sec(s.set.SpareGraceSec)) {
				e.retire(ctx, r, "no job is waiting for it")
			} else {
				starting = append(starting, r)
			}

		case model.RunnerIdle:
			switch {
			case r.JobID == 0 && (pressure || s.now-r.SpareAt > sec(s.set.SpareGraceSec)):
				e.retire(ctx, r, "no job is waiting for it")
			case s.now-r.OnlineAt > sec(s.set.IdleTimeoutSec):
				e.retire(ctx, r, fmt.Sprintf("no job arrived within %d minutes", s.set.IdleTimeoutSec/60))
			}

		case model.RunnerBusy:
			job, open := s.job[r.JobID]
			switch {
			case !open || job.State == model.JobCompleted:
				// The job is over; the container normally exits by itself.
				done := e.jobCompletedAt(r.JobID)
				if done == 0 || s.now-done > 30_000 {
					e.toCleaning(r.ID, "", "The job is over; removing the runner")
					dirty = true
				}
			case s.now-r.BusyAt > sec(s.set.JobTimeoutSec):
				e.toCleaningAtLimit(r.ID, fmt.Sprintf("the job ran longer than the limit of %d hours", s.set.JobTimeoutSec/3600),
					"Job exceeded the time limit; removing the runner")
				dirty = true
			case model.IsPool(r.WorkerID) && s.now-r.StartedAt > s.poolRunLimit(r.WorkerID).Milliseconds():
				// Ended here, as a job that ran too long: the run would
				// end by itself a little later, which would look like a
				// lost machine and have the job run again.
				e.toCleaningAtLimit(r.ID, "the job ran into the limit of a run on a pool, "+s.poolRunLimitText(r.WorkerID),
					"Job exceeded the time a run on a pool may take; removing the runner")
				dirty = true
			}

		case model.RunnerCleaning:
			e.spawn(ctx, r.ID, 5*time.Minute, func(ctx context.Context) time.Duration { return e.clean(ctx, r) })
		}
	}
	return dirty
}

func (e *Engine) jobCompletedAt(id int64) int64 {
	var at int64
	_ = e.st.View(func(tx *store.Tx) error {
		j, err := tx.Job(id)
		if err == nil {
			at = j.CompletedAt
		}
		return nil
	})
	return at
}

// provision registers the runner at GitHub and starts it on its worker.
func (e *Engine) provision(ctx context.Context, r model.Runner) time.Duration {
	var acc model.Account
	var w model.Worker
	var set model.Settings
	var pool model.Pool
	err := e.st.View(func(tx *store.Tx) error {
		var err error
		if set, err = tx.Settings(); err != nil {
			return err
		}
		if acc, err = tx.Account(r.AccountID); err != nil {
			return fmt.Errorf("account: %w", err)
		}
		if w, err = workerOf(tx, r.WorkerID); err != nil {
			return fmt.Errorf("worker: %w", err)
		}
		if model.IsPool(r.WorkerID) {
			pool, err = tx.Pool(-r.WorkerID)
		}
		return err
	})
	if errors.Is(err, store.ErrNotFound) {
		e.failStart(r.ID, "its worker or account was removed", false)
		return 0
	}
	if err != nil {
		return 5 * time.Second
	}
	target := targetOf(acc, r.Repo)
	fleet := e.fleetOf(w.ID)

	// A registration is stored before the containers are started. If one is
	// there, an earlier start was interrupted, perhaps by a restart of
	// CI-Plane right after the containers came up. Then the runner may be
	// online and even run a job by now: it is taken over as it is, because
	// starting it again would remove its containers in the middle of a job.
	if r.ForgeID != 0 {
		list, err := fleet.List(ctx, w)
		if err != nil {
			// Docker on the worker does not answer. A few tries, then the
			// start fails like any other, so the job is not stuck here.
			e.mu.Lock()
			e.fails["adopt:"+r.ID]++
			n := e.fails["adopt:"+r.ID]
			e.mu.Unlock()
			if n < 6 {
				return 5 * time.Second
			}
			e.failStart(r.ID, "the worker could not say whether the runner is running: "+err.Error(), fleet.Status(w.ID).Connected)
			return 0
		}
		for _, c := range list {
			if c.Runner == r.Name && c.Running {
				e.adopt(r, w)
				return 0
			}
		}
	}

	reg, err := e.forge.CreateRunner(ctx, target, r.Name, r.Labels)
	if errors.Is(err, ErrRunnerExists) {
		// Left over from a start that was interrupted: its configuration is
		// lost, so register again.
		if err = e.deleteByName(ctx, target, r.Name); err == nil {
			reg, err = e.forge.CreateRunner(ctx, target, r.Name, r.Labels)
		} else if errors.Is(err, ErrRunnerBusy) {
			e.adopt(r, w) // it runs a job: see above
			return 0
		}
	}
	// CI-Plane is being stopped: nobody failed. The intent is stored, and the
	// next start of CI-Plane takes the runner over or starts it again.
	stopping := func() bool { return errors.Is(ctx.Err(), context.Canceled) }
	if err != nil && stopping() {
		return 0
	}
	if err != nil {
		if !errors.Is(err, ErrThisRunner) {
			e.forgeFailed(acc.ID, err)
		}
		e.failStart(r.ID, "GitHub did not register the runner: "+err.Error(), false)
		return 0
	}
	e.forgeWorks(acc.ID)
	if err := e.st.Tx(func(tx *store.Tx) error {
		cur, err := tx.Runner(r.ID)
		if err != nil {
			return err
		}
		cur.ForgeID = reg.ID
		return tx.SaveRunner(cur)
	}); err != nil {
		e.failStart(r.ID, "could not store the registration: "+err.Error(), false)
		return 0
	}

	spec := RunnerSpec{Name: r.Name, JITConfig: reg.JITConfig, Image: set.RunnerImage, DindImage: set.DindImage, MemMB: r.MemMB, CPUs: set.CPUsOf(r.CPUs), CPUPriority: w.CPUPriority, NoCache: w.CacheMB < 0}
	spec.SliceMemMB, spec.MemMaxMB = MemoryLimits(set, w, r.MemMB)
	if model.IsPool(w.ID) {
		// The machine is all the job gets there: nothing to limit or rank.
		spec.MemMB, spec.MemMaxMB, spec.SliceMemMB, spec.CPUs, spec.CPUPriority = 0, 0, 0, 0, ""
		spec.Pool, spec.Machine = pool.ID, pool.Machine(sizeName(set, r.Size))
	}
	if err := fleet.Start(ctx, w, spec); err != nil {
		if stopping() {
			return 0
		}
		// A worker that is not reachable did not fail to start anything.
		what := "the worker could not start the runner: "
		if model.IsPool(w.ID) {
			what = ""
		}
		e.failStart(r.ID, what+err.Error(), fleet.Status(w.ID).Connected && !errors.Is(err, provider.ErrPassing))
		return 0
	}
	_ = e.st.Tx(func(tx *store.Tx) error {
		cur, err := tx.Runner(r.ID)
		if err != nil || cur.State != model.RunnerProvisioning {
			return err
		}
		cur.State, cur.StartedAt = model.RunnerStarting, e.now()
		event(tx, model.LevelInfo, "runner.started", "Runner "+cur.Name+" started on "+w.Name, cur.JobID, cur.ID, cur.WorkerID)
		return tx.SaveRunner(cur)
	})
	e.changed()
	return 0
}

// adopt takes over a runner whose containers run although the store still
// says it is being started.
func (e *Engine) adopt(r model.Runner, w model.Worker) {
	_ = e.st.Tx(func(tx *store.Tx) error {
		cur, err := tx.Runner(r.ID)
		if err != nil || cur.State != model.RunnerProvisioning {
			return err
		}
		cur.State, cur.StartedAt = model.RunnerStarting, e.now()
		event(tx, model.LevelInfo, "runner.started", "Runner "+cur.Name+" was already running on "+w.Name+" after an interrupted start; it is kept", cur.JobID, cur.ID, cur.WorkerID)
		return tx.SaveRunner(cur)
	})
	e.changed()
}

func (e *Engine) deleteByName(ctx context.Context, t Target, name string) error {
	list, err := e.forge.ListRunners(ctx, t)
	if err != nil {
		return err
	}
	for _, fr := range list {
		if fr.Name == name {
			return e.forge.DeleteRunner(ctx, t, fr.ID)
		}
	}
	return nil
}

// watchOnline moves starting runners to idle once GitHub sees them online.
// One listing per place of registration serves all runners there.
func (e *Engine) watchOnline(ctx context.Context, s *snapshot, starting []model.Runner) {
	byTarget := map[Target][]model.Runner{}
	for _, r := range starting {
		acc, ok := s.accounts[r.AccountID]
		if !ok {
			continue
		}
		t := targetOf(acc, r.Repo)
		byTarget[t] = append(byTarget[t], r)
	}
	for t, runners := range byTarget {
		t, runners := t, runners
		e.spawn(ctx, "online:"+t.Owner+"/"+t.Repo, time.Minute, func(ctx context.Context) time.Duration {
			list, err := e.forge.ListRunners(ctx, t)
			if err != nil {
				return 5 * time.Second
			}
			online := map[int64]bool{}
			for _, fr := range list {
				if fr.Online {
					online[fr.ID] = true
				}
			}
			for _, r := range runners {
				if !online[r.ForgeID] {
					continue
				}
				_ = e.st.Tx(func(tx *store.Tx) error {
					cur, err := tx.Runner(r.ID)
					if err != nil || cur.State != model.RunnerStarting {
						return err
					}
					cur.State, cur.OnlineAt = model.RunnerIdle, e.now()
					event(tx, model.LevelInfo, "runner.online", "Runner "+cur.Name+" is online and waits for the job", cur.JobID, cur.ID, cur.WorkerID)
					return tx.SaveRunner(cur)
				})
				if model.IsPool(r.WorkerID) {
					_ = e.st.Tx(func(tx *store.Tx) error { return poolWorks(tx, r.WorkerID) })
				}
				e.changed()
			}
			// Nothing waits for this: GitHub hands a job to the runner
			// the moment it is online, and "in_progress" marks it busy.
			// The listing is conditional, so asking while nothing changed
			// does not use up the rate limit.
			return 5 * time.Second
		})
	}
}

// giveUpStart gives up a runner that did not come online, but asks GitHub
// first by deleting its registration: if the listing of runners failed or
// the webhook was lost, the runner may be online and even running a job,
// and then it stays. Once the registration is deleted it cannot take one.
func (e *Engine) giveUpStart(ctx context.Context, r model.Runner, reason string, limitSec int, blame bool) {
	e.spawn(ctx, "giveup:"+r.ID, time.Minute, func(ctx context.Context) time.Duration {
		var acc model.Account
		if err := e.st.View(func(tx *store.Tx) error {
			var err error
			acc, err = tx.Account(r.AccountID)
			return err
		}); err != nil || r.ForgeID == 0 {
			e.failStart(r.ID, reason, blame)
			return 0
		}
		err := e.forge.DeleteRunner(ctx, targetOf(acc, r.Repo), r.ForgeID)
		switch {
		case errors.Is(err, ErrRunnerBusy):
			// It runs a job we did not hear of: learn which one.
			e.refreshAccount(ctx, r.AccountID)
			return 15 * time.Second
		case err != nil && e.now()-max(r.StartedAt, r.CreatedAt) < int64(limitSec)*5000:
			return 10 * time.Second // GitHub does not answer: do not judge yet
		case err != nil:
			e.failStart(r.ID, reason+", and GitHub could not be asked: "+err.Error(), false)
		default:
			e.failStart(r.ID, reason, blame)
		}
		return 0
	})
}

// failStart gives up a runner that did not start and puts its job back in
// the queue. blame counts the failure against the worker.
func (e *Engine) failStart(runnerID, reason string, blame bool) {
	e.fail(runnerID, reason, blame, false)
}

// fail gives up a runner that is of no use to its job: it did not start,
// or (idle) it stopped before it took a job. The job goes back to the queue
// and waits longer after every attempt, so a runner that cannot work does
// not start in a tight loop.
func (e *Engine) fail(runnerID, reason string, blame, idle bool) {
	var onPool, created int64 // the pool whose start failed
	err := e.st.Tx(func(tx *store.Tx) error {
		r, err := tx.Runner(runnerID)
		if err != nil {
			return err
		}
		if r.State != model.RunnerProvisioning && r.State != model.RunnerStarting && !(idle && r.State == model.RunnerIdle) {
			return nil
		}
		if blame && model.IsPool(r.WorkerID) {
			onPool, created = -r.WorkerID, r.CreatedAt
		}
		r.State, r.Failed, r.Error, r.EndedAt = model.RunnerCleaning, true, reason, e.now()
		if err := tx.SaveRunner(r); err != nil {
			return err
		}
		if blame {
			if w, err := tx.Worker(r.WorkerID); err == nil {
				w.Failures++
				if err := tx.SaveWorker(w); err != nil {
					return err
				}
			}
		}
		job, err := tx.Job(r.JobID)
		if err != nil || job.State != model.JobAssigned || job.RunnerID != r.ID {
			event(tx, model.LevelError, "runner.failed", "Runner failed: "+reason, 0, r.ID, r.WorkerID)
			return nil
		}
		job.State, job.RunnerID = model.JobQueued, ""
		job.Attempts++
		wait := backoff(job.Attempts)
		job.NextTryAt = e.now() + wait.Milliseconds()
		if blame || model.IsPool(r.WorkerID) {
			// A pool also after a failure that is not its fault (a rate
			// limit, an outage): a worker that has room goes first then.
			job.AvoidWorker = r.WorkerID
		}
		event(tx, model.LevelError, "runner.failed",
			fmt.Sprintf("Attempt %d failed: %s. Trying again in %d s", job.Attempts, reason, int(wait.Seconds())), job.ID, r.ID, r.WorkerID)
		return tx.SaveJob(job)
	})
	if err != nil {
		e.logf("engine: fail start of %s: %v", runnerID, err)
	}
	if onPool != 0 {
		e.poolFailed(onPool, created, reason)
	}
	e.changed()
}

// toCleaning ends a runner normally (errMsg empty) or because of a problem.
func (e *Engine) toCleaning(runnerID, errMsg, note string) {
	e.endRunner(runnerID, errMsg, note, false)
}

// toCleaningAtLimit ends a runner whose job took longer than it may. GitHub
// will fail the job with a step that never ended, as if the runner had been
// lost; run again, it would only take as long.
func (e *Engine) toCleaningAtLimit(runnerID, errMsg, note string) {
	e.endRunner(runnerID, errMsg, note, true)
}

func (e *Engine) endRunner(runnerID, errMsg, note string, atLimit bool) {
	err := e.st.Tx(func(tx *store.Tx) error {
		r, err := tx.Runner(runnerID)
		if err != nil || r.State == model.RunnerCleaning || r.State == model.RunnerRemoved {
			return err
		}
		r.State, r.EndedAt = model.RunnerCleaning, e.now()
		level := model.LevelInfo
		if errMsg != "" {
			r.Error, level = errMsg, model.LevelWarn
		}
		// A job that was still waiting for this runner needs a new one.
		if job, err := tx.Job(r.JobID); err == nil && job.State == model.JobAssigned && job.RunnerID == r.ID {
			job.State, job.RunnerID = model.JobQueued, ""
			if err := tx.SaveJob(job); err != nil {
				return err
			}
		}
		if atLimit {
			if job, err := tx.Job(r.JobID); err == nil && job.State == model.JobRunning && job.RunnerID == r.ID {
				job.Rerun = model.RerunLimit
				if err := tx.SaveJob(job); err != nil {
					return err
				}
			}
		}
		event(tx, level, "runner.ending", note, r.JobID, r.ID, r.WorkerID)
		return tx.SaveRunner(r)
	})
	if err != nil {
		e.logf("engine: end runner %s: %v", runnerID, err)
	}
	e.changed()
}

// retire removes a waiting runner that is not needed. The registration is
// deleted first: GitHub refuses that when the runner has just taken a job,
// and then the runner stays.
func (e *Engine) retire(ctx context.Context, r model.Runner, why string) {
	e.spawn(ctx, r.ID, time.Minute, func(ctx context.Context) time.Duration {
		if r.ForgeID != 0 {
			var acc model.Account
			if err := e.st.View(func(tx *store.Tx) error {
				var err error
				acc, err = tx.Account(r.AccountID)
				return err
			}); err == nil {
				err := e.forge.DeleteRunner(ctx, targetOf(acc, r.Repo), r.ForgeID)
				if errors.Is(err, ErrRunnerBusy) {
					return 15 * time.Second // GitHub will tell us which job it took
				}
				if err != nil {
					// GitHub cannot be asked (app uninstalled, outage). After
					// a few tries remove the runner anyway: without a
					// registration that works it is of no use.
					e.mu.Lock()
					e.fails["retire:"+r.ID]++
					n := e.fails["retire:"+r.ID]
					e.mu.Unlock()
					if n < 6 {
						return 10 * time.Second
					}
				}
			}
		}
		// The registration is gone, so the runner is useless now, even if a
		// job was designated to it meanwhile (toCleaning queues that again).
		e.toCleaning(r.ID, "", "Removing the runner: "+why)
		return 0
	})
}

// clean removes the runner from its worker and from GitHub.
func (e *Engine) clean(ctx context.Context, r model.Runner) time.Duration {
	var acc model.Account
	var w model.Worker
	haveAcc, haveWorker := false, false
	_ = e.st.View(func(tx *store.Tx) error {
		var err error
		if acc, err = tx.Account(r.AccountID); err == nil {
			haveAcc = true
		}
		if w, err = workerOf(tx, r.WorkerID); err == nil {
			haveWorker = true
		} else if model.IsPool(r.WorkerID) {
			// Its pool was removed: its run is stopped all the same.
			w, haveWorker = model.Worker{ID: r.WorkerID}, true
		}
		return nil
	})
	// Whether its job was lost with the worker is still to be decided, and
	// the exit code of the container is the evidence.
	if e.awaitsVerdict(r.JobID) {
		return 5 * time.Second
	}
	retry := func(what string, err error) time.Duration {
		e.mu.Lock()
		e.fails[r.ID]++
		n := e.fails[r.ID]
		e.mu.Unlock()
		if n == 3 {
			_ = e.st.Tx(func(tx *store.Tx) error {
				event(tx, model.LevelWarn, "runner.cleanup", "Cleanup is delayed ("+what+"): "+err.Error()+". It is retried until it succeeds", r.JobID, r.ID, r.WorkerID)
				return nil
			})
		}
		d := backoff(n)
		if d > time.Minute {
			d = time.Minute
		}
		return d
	}
	// The registration goes first and does not wait for the worker: a
	// worker that is gone for good must not leave a runner on GitHub.
	// Busy: GitHub has not noticed yet that the runner is gone. It drops
	// the registration itself; the sweep in reconcile is the backstop.
	var forgeErr error
	forgeKey := "forge:" + r.ID
	e.mu.Lock()
	gone := e.fails[forgeKey] < 0
	e.mu.Unlock()
	if haveAcc && r.ForgeID != 0 && !gone {
		forgeErr = e.forge.DeleteRunner(ctx, targetOf(acc, r.Repo), r.ForgeID)
		e.mu.Lock()
		switch {
		case forgeErr == nil:
			e.fails[forgeKey] = -1 // deleted: not asked again
		case errors.Is(forgeErr, ErrRunnerBusy):
			forgeErr = nil
		default:
			e.fails[forgeKey]++
			// Do not hold the worker's capacity for a registration
			// GitHub will not let us delete (app uninstalled, outage).
			if e.fails[forgeKey] >= 6 {
				forgeErr = nil
			}
		}
		e.mu.Unlock()
	}
	if haveWorker && !model.IsPool(w.ID) && r.BusyAt != 0 && !e.memoryChecked(r.ID) {
		// Whether the kernel stopped a process of its job for lack of
		// memory, and why, goes with its containers and its slice. The
		// runner may be removed before a listing saw it end: its job was
		// over on GitHub, or its worker was away.
		list, err := e.fleetOf(w.ID).List(ctx, w)
		if err != nil {
			return retry("worker", err)
		}
		c := Container{Runner: r.Name}
		for _, x := range list {
			if x.Runner == r.Name {
				c = x
			}
		}
		if err := e.memoryEvidence(r, w, c); err != nil {
			return retry("store", err)
		}
	}
	if haveWorker {
		if err := e.fleetOf(w.ID).Remove(ctx, w, r.Name); err != nil {
			return retry("worker", err)
		}
	}
	if forgeErr != nil {
		return retry("GitHub", forgeErr)
	}
	err := e.st.Tx(func(tx *store.Tx) error {
		cur, err := tx.Runner(r.ID)
		if err != nil {
			return err
		}
		if cur.State == model.RunnerRemoved {
			return nil // removed by an earlier step: its time is counted
		}
		cur.State, cur.RemovedAt = model.RunnerRemoved, e.now()
		event(tx, model.LevelInfo, "runner.removed", "Runner "+cur.Name+" and everything it created were removed", cur.JobID, cur.ID, cur.WorkerID)
		if err := e.poolUsed(tx, cur, e.now()); err != nil {
			return err
		}
		return tx.SaveRunner(cur)
	})
	if err != nil {
		return 5 * time.Second
	}
	e.forget(r.ID)
	e.changed()
	return 0
}

// --- containers ------------------------------------------------------------

// watchContainers looks at the containers of each worker: a runner whose
// container is gone has ended, and a container without a runner is removed.
func (e *Engine) watchContainers(ctx context.Context, s *snapshot) {
	e.watchPools(ctx, s)
	for _, w := range s.workers {
		w := w
		if !s.status[w.ID].Connected {
			continue
		}
		e.spawn(ctx, fmt.Sprintf("list:%d", w.ID), time.Minute, func(ctx context.Context) time.Duration {
			started := e.now()
			list, err := e.fleet.List(ctx, w)
			if err != nil {
				return 10 * time.Second
			}
			e.compareContainers(ctx, w, list, started)
			return 5 * time.Second
		})
	}
}

func (e *Engine) compareContainers(ctx context.Context, w model.Worker, list []Container, listedAt int64) {
	have := map[string]Container{}
	for _, c := range list {
		have[c.Runner] = c
	}
	var runners []model.Runner
	if err := e.st.View(func(tx *store.Tx) error {
		var err error
		runners, err = tx.ActiveRunners()
		return err
	}); err != nil {
		return
	}
	known := map[string]bool{}
	for _, r := range runners {
		if !sameHost(r, w) {
			continue
		}
		known[r.Name] = true
		if r.State != model.RunnerStarting && r.State != model.RunnerIdle && r.State != model.RunnerBusy {
			continue
		}
		c, ok := have[r.Name]
		if ok && c.Running {
			e.mu.Lock()
			delete(e.absent, r.ID)
			e.mu.Unlock()
			continue
		}
		if r.StartedAt >= listedAt {
			continue // started after this listing
		}
		// Two listings in a row must agree before a runner is given up.
		e.mu.Lock()
		e.absent[r.ID]++
		n := e.absent[r.ID]
		e.mu.Unlock()
		// A container that is there and has exited stays that way; the
		// listing of a provider may lag behind.
		if n < 2 && (!ok || model.IsPool(w.ID)) {
			continue
		}
		what := "its container is gone"
		run, where := "", ""
		if model.IsPool(w.ID) {
			run, where = e.runNoun(r.WorkerID)
		}
		switch {
		case model.IsPool(w.ID) && !ok:
			what = "its " + run + " is gone"
		case model.IsPool(w.ID) && c.ExitCode == 0:
			what = "its " + run + " ended"
		case model.IsPool(w.ID) && c.Why != "":
			what = "its " + run + " said: " + c.Why
		case model.IsPool(w.ID):
			what = "its " + run + " failed or was cancelled; its log on " + where + " says why"
		case ok:
			what = fmt.Sprintf("its container exited with code %d", c.ExitCode)
		}
		// A runner exits after its one job. If the webhooks about that job
		// were late or lost, GitHub knows more than the store: ask first.
		// A job that is known to be over needs no question.
		if r.JobID == 0 || e.jobCompletedAt(r.JobID) == 0 {
			e.refreshAccount(ctx, r.AccountID)
		}
		_ = e.st.View(func(tx *store.Tx) error {
			if cur, err := tx.Runner(r.ID); err == nil {
				r = cur
			}
			return nil
		})
		// A runner that ends by itself exits with 0. Anything else was a
		// crash, a kill or a reboot of the worker.
		crashed := !ok || c.ExitCode != 0
		switch r.State {
		case model.RunnerStarting:
			e.failStart(r.ID, "the runner stopped before it was online: "+what, true)
		case model.RunnerIdle:
			// Its job needs another runner, but not at once and not here:
			// an image that connects and exits would otherwise start over
			// and over. A clean exit is not held against the worker; the
			// runner may have served a job CI-Plane does not know.
			e.fail(r.ID, "the runner stopped without taking a job: "+what, crashed, true)
		case model.RunnerBusy:
			if ok {
				// A failed write leaves it to the cleanup to look again.
				_ = e.memoryEvidence(r, w, c)
			}
			if crashed {
				// A job that reached a limit inside itself would only fail
				// again, however its runner ended.
				if !c.OverLimit {
					e.lost(r, what)
				}
				e.toCleaning(r.ID, "the runner stopped while its job ran: "+what, "The runner stopped while its job ran; removing what is left of it")
			} else {
				e.toCleaning(r.ID, "", "The runner finished its job and exited")
			}
		}
	}
	// Containers nobody knows: left over from a lost database or a bug.
	for name, c := range have {
		if known[name] || !strings.HasPrefix(name, e.prefix) {
			continue
		}
		if model.IsPool(w.ID) && !c.Running {
			continue // an ended run leaves nothing behind
		}
		name := name
		e.spawn(ctx, "orphan:"+name, 5*time.Minute, func(ctx context.Context) time.Duration {
			// Decide again on fresh state: a runner may have been created meanwhile.
			fresh := false
			_ = e.st.View(func(tx *store.Tx) error {
				// A run that was only just cancelled may still show as
				// running: its runner is known, and was removed a moment ago.
				if r, err := tx.RunnerByName(name); err == nil && (r.Active() || e.now()-r.RemovedAt < 2*60_000) {
					fresh = true
				}
				return nil
			})
			if fresh {
				return 0
			}
			if err := e.fleetOf(w.ID).Remove(ctx, w, name); err != nil {
				return time.Minute
			}
			_ = e.st.Tx(func(tx *store.Tx) error {
				if model.IsPool(w.ID) {
					event(tx, model.LevelWarn, "pool.orphan", "Stopped "+name+" on a pool: no runner belongs to it", 0, "", 0)
					return nil
				}
				event(tx, model.LevelWarn, "worker.orphan", "Removed leftover containers of "+name+", which no runner belongs to", 0, "", w.ID)
				return nil
			})
			return 0
		})
	}
}

// sizeName is the name of the size a runner was placed with; runners of
// earlier versions carry one of its aliases.
func sizeName(set model.Settings, size string) string {
	if z, ok := set.SizeByName(size); ok {
		return z.Name
	}
	return size
}
