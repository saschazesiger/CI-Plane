package engine

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/saschazesiger/CI-Plane/internal/model"
	"github.com/saschazesiger/CI-Plane/internal/provider"
	"github.com/saschazesiger/CI-Plane/internal/store"
)

// A pool is a source of runners that CI-Plane does not run itself: machines
// of GitHub, or of another provider (package provider). To start a runner
// there, CI-Plane registers it as usual and has the provider start the same
// containers a worker would. GitHub then gives the job to the runner like to
// any runner with the job's labels: the job's workflow does not change.
//
// To the engine a pool is one more worker (its id below zero, see
// model.Pool.WorkerID) with a tier, and its provider is its Hosts. It has no
// CPUs to measure: it has room while fewer runners than its limit are on it,
// its budget of the month is not used up (budget.go), and it is not pausing
// after failed starts.

// poolStartLimit is how long a runner on a pool may take to come online.
// The provider may take minutes to hand out a machine, and the images of
// the runner are pulled on it first.
const poolStartLimit = 10 * time.Minute

// allPools stands for the pools as one host where their runners are compared
// with what runs: one listing covers all of them.
var allPools = model.Worker{ID: -1 << 62, Name: "pools"}

// poolRunMargin is how much earlier than the provider CI-Plane ends a
// runner on a pool: the relay workflow ends its run after six hours, so a
// runner lives 350 minutes there.
const poolRunMargin = 10 * time.Minute

// runNoun is what runs one runner on the pool with that worker id, and
// where its log is, for messages.
func (e *Engine) runNoun(workerID int64) (noun, where string) {
	var p model.Pool
	_ = e.st.View(func(tx *store.Tx) error {
		var err error
		p, err = tx.Pool(-workerID)
		return err
	})
	a := e.Providers.About(p.Kind)
	return a.RunNoun, a.Counter
}

// poolRunLimitMin is how many minutes the provider of the pool with that
// worker id lets a run take.
func (s *snapshot) poolRunLimitMin(workerID int64) int {
	for _, p := range s.pools {
		if p.WorkerID() == workerID {
			return s.providers.About(p.Kind).RunLimit(p)
		}
	}
	return provider.About{}.RunLimit(model.Pool{})
}

// poolRunLimit is how long a runner may live on the pool with that worker
// id: a little less than the provider lets a run take.
func (s *snapshot) poolRunLimit(workerID int64) time.Duration {
	return time.Duration(s.poolRunLimitMin(workerID))*time.Minute - poolRunMargin
}

// poolRunLimitText says the limit of a run on a pool in words.
func (s *snapshot) poolRunLimitText(workerID int64) string {
	return "just under " + span(s.poolRunLimitMin(workerID)*60)
}

// poolWorker is the stand-in worker of a pool.
func poolWorker(p model.Pool) model.Worker {
	return model.Worker{ID: p.WorkerID(), Name: p.Name, Tier: p.Tier, Position: p.Position, Enabled: p.Enabled, State: model.WorkerOnline}
}

// sameHost reports whether a runner is on the host w stands for.
func sameHost(r model.Runner, w model.Worker) bool {
	if w.ID == allPools.ID {
		return model.IsPool(r.WorkerID)
	}
	return r.WorkerID == w.ID
}

// fleetOf returns what runs the runners of a worker or a pool.
func (e *Engine) fleetOf(workerID int64) Hosts {
	if !model.IsPool(workerID) {
		return e.fleet
	}
	if workerID == allPools.ID {
		return anyPool{e}
	}
	var p model.Pool
	if err := e.st.View(func(tx *store.Tx) error {
		var err error
		p, err = tx.Pool(-workerID)
		return err
	}); err != nil {
		// A pool that was removed, or a store that cannot be read: ask
		// every provider, each of which knows its own runners.
		return anyPool{e}
	}
	return e.hostsOf(p.Kind)
}

// hostsOf returns the provider of the pools of a kind.
func (e *Engine) hostsOf(kind string) Hosts {
	if h := e.Providers.Of(kind); h != nil {
		return h
	}
	return noProvider{}
}

// anyPool stands for the pools of all providers as one host: its listing
// is that of all of them, and a runner is removed from the one that knows
// it. Each provider lists only the runners it started, and answers for
// those it cannot ask right now that they are running, so one provider
// that cannot be reached never makes the runners of another look gone.
type anyPool struct{ e *Engine }

func (a anyPool) Start(context.Context, model.Worker, RunnerSpec) error { return errNoProvider }

func (a anyPool) Remove(ctx context.Context, w model.Worker, runner string) error {
	// Every provider is asked, also when one fails: each removes only what
	// it started.
	var first error
	for _, h := range a.e.Providers.All() {
		if err := h.Remove(ctx, w, runner); err != nil && first == nil {
			first = err
		}
	}
	return first
}

func (a anyPool) List(ctx context.Context, w model.Worker) ([]Container, error) {
	all := a.e.Providers.All()
	if len(all) == 0 {
		return nil, errNoProvider
	}
	var out []Container
	failed := map[provider.Provider]bool{}
	for _, h := range all {
		list, err := h.List(ctx, w)
		if err != nil {
			failed[h] = true
			continue
		}
		out = append(out, list...)
	}
	if len(failed) == len(all) {
		return nil, errors.New("no provider of pools could be asked")
	}
	if len(failed) > 0 {
		// The runners of a provider that cannot be asked are not gone: they
		// count as running until it answers again.
		var runners []model.Runner
		var pools []model.Pool
		if err := a.e.st.View(func(tx *store.Tx) error {
			var err error
			if runners, err = tx.ActiveRunners(); err != nil {
				return err
			}
			pools, err = tx.Pools()
			return err
		}); err != nil {
			return nil, err
		}
		unknown := map[int64]bool{} // by worker id
		for _, p := range pools {
			unknown[p.WorkerID()] = failed[a.e.Providers.Of(p.Kind)]
		}
		for _, r := range runners {
			if unknown[r.WorkerID] {
				out = append(out, Container{Runner: r.Name, Running: true})
			}
		}
	}
	return out, nil
}

func (a anyPool) Status(workerID int64) WorkerStatus {
	for _, h := range a.e.Providers.All() {
		if st := h.Status(workerID); st.Connected {
			return st
		}
	}
	return WorkerStatus{Error: errNoProvider.Error()}
}

// workerOf reads a worker, or the stand-in of a pool.
func workerOf(tx *store.Tx, id int64) (model.Worker, error) {
	if !model.IsPool(id) {
		return tx.Worker(id)
	}
	p, err := tx.Pool(-id)
	if err != nil {
		return model.Worker{}, err
	}
	return poolWorker(p), nil
}

// poolRunners are the runners on a pool that are not gone.
func poolRunners(runners []model.Runner, p model.Pool) []model.Runner {
	var out []model.Runner
	for _, r := range runners {
		if r.WorkerID == p.WorkerID() && r.Active() {
			out = append(out, r)
		}
	}
	return out
}

// pickPool chooses the pool for a job of size z: of the pools that have a
// machine for the size and room, those of the lowest tier take turns. If a
// worker was found (workerTier > 0), pools of a higher tier are left out.
// Without a pool, note says what the job waits for there, to be added to
// its reason.
func (s *snapshot) pickPool(j model.Job, z model.Size, active map[int64]int, workerTier int) (model.Pool, bool, string) {
	note := ""
	say := func(text string) {
		if note == "" {
			note = "; " + text
		}
	}
	var best, avoided *model.Pool
	for i, p := range s.pools {
		if !p.Enabled || p.Machine(z.Name) == "" {
			continue
		}
		if workerTier > 0 && p.Tier > workerTier || best != nil && p.Tier > best.Tier {
			break // ordered by tier: the one found goes first from here on
		}
		switch {
		case !s.status[p.WorkerID()].Connected:
			say(p.Name + " cannot be used: " + strings.TrimRight(s.status[p.WorkerID()].Error, "."))
		case p.PausedUntil > s.now:
			say(fmt.Sprintf("%s pauses until %s after %s", p.Name, clock(p.PausedUntil), failedStarts(p.Fails)))
		case s.budget(p) != "":
			say(s.budget(p))
		case active[p.ID] >= p.Max:
			say(inUse(p.Max, p.Name))
		case p.Fails > 0 && active[p.ID] > 0:
			// After failed starts one runner shows whether the pool works
			// again; the others wait for it instead of failing with it.
			say(p.Name + " is being tried again after " + failedStarts(p.Fails))
		// A job queued while this pass read the store is newer than s.now;
		// "at once" must not make it wait for that.
		case p.AfterSec > 0 && s.now-j.WaitingSince < int64(p.AfterSec)*1000:
			say(fmt.Sprintf("it goes to %s once it has waited %s", p.Name, span(p.AfterSec)))
		case j.AvoidWorker == p.WorkerID() && avoided == nil:
			// Its last start failed there: anything else goes first.
			avoided = &s.pools[i]
		case best == nil || s.turns[p.WorkerID()] < s.turns[best.WorkerID()]:
			best = &s.pools[i]
		}
	}
	if best != nil {
		return *best, true, ""
	}
	if avoided != nil && workerTier == 0 {
		return *avoided, true, ""
	}
	return model.Pool{}, false, note
}

// count says a number of things: 1 minute, 3 minutes.
func count(n int, thing string) string {
	if n == 1 {
		return "1 " + thing
	}
	return fmt.Sprintf("%d %ss", n, thing)
}

// inUse says that every runner of a pool is taken.
func inUse(n int, pool string) string {
	if n == 1 {
		return "the 1 runner of " + pool + " is in use"
	}
	return fmt.Sprintf("all %d runners of %s are in use", n, pool)
}

func failedStarts(n int) string {
	if n == 1 {
		return "a failed start"
	}
	return fmt.Sprintf("%d failed starts in a row", n)
}

// clock says a time of day in UTC.
func clock(ms int64) string { return time.UnixMilli(ms).UTC().Format("15:04 UTC") }

// span says a number of seconds in words.
func span(sec int) string {
	switch {
	case sec < 60 || sec%60 != 0 && sec < 600:
		return fmt.Sprintf("%d seconds", sec)
	case sec < 120:
		return "1 minute"
	case sec < 2*3600:
		return fmt.Sprintf("%d minutes", (sec+30)/60)
	}
	return fmt.Sprintf("%d hours", (sec+1800)/3600)
}

// poolFailed counts a start on a pool that failed because of the pool: its
// workflow did not run, or its runner did not come online. The pool then
// pauses, longer after every failure in a row (model.PoolPauseSec), and is
// tried again by itself: jobs go to the other workers and pools meanwhile.
// created is when the failed runner was placed: a runner that was placed
// before the last failure became known belongs to that failure.
func (e *Engine) poolFailed(poolID int64, created int64, reason string) {
	err := e.st.Tx(func(tx *store.Tx) error {
		p, err := tx.Pool(poolID)
		if err != nil {
			return ignoreMissing(err)
		}
		if p.Fails > 0 && created <= p.PausedUntil-int64(model.PoolPauseSec(p.Fails))*1000 {
			return nil
		}
		p.Fails++
		pause := model.PoolPauseSec(p.Fails)
		p.PausedUntil, p.PauseReason = e.now()+int64(pause)*1000, reason
		event(tx, model.LevelWarn, "pool.paused", fmt.Sprintf("%s pauses for %s after %s: %s. Jobs go to the other workers and pools meanwhile; then it is tried again. %s",
			p.Name, span(pause), failedStarts(p.Fails), reason, e.Providers.About(p.Kind).LookAt(p)), 0, "", p.WorkerID())
		return tx.SavePool(p)
	})
	if err != nil {
		e.logf("engine: failed start on pool %d: %v", poolID, err)
	}
	e.changed()
}

// poolWorks ends the pause of a pool: one of its runners came online.
func poolWorks(tx *store.Tx, workerID int64) error {
	if !model.IsPool(workerID) {
		return nil
	}
	p, err := tx.Pool(-workerID)
	if err != nil || (p.Fails == 0 && p.PausedUntil == 0) {
		return ignoreMissing(err)
	}
	p.Fails, p.PausedUntil, p.PauseReason = 0, 0, ""
	event(tx, model.LevelInfo, "pool.works", p.Name+" works again", 0, "", p.WorkerID())
	return tx.SavePool(p)
}

// noProvider stands in for the provider of a pool where there is none, as in
// a test without pools: it starts nothing and has nothing left to remove.
type noProvider struct{}

var errNoProvider = errors.New("the provider of this pool is not available here")

func (noProvider) Start(context.Context, model.Worker, RunnerSpec) error { return errNoProvider }
func (noProvider) Remove(context.Context, model.Worker, string) error    { return nil }
func (noProvider) List(context.Context, model.Worker) ([]Container, error) {
	return nil, errNoProvider
}
func (noProvider) Status(int64) WorkerStatus { return WorkerStatus{Error: errNoProvider.Error()} }

// watchPools lists what runs on the pools, like the containers of a worker:
// a runner whose run ended has ended. Only while runners are on a pool: each
// listing is requests to the providers.
func (e *Engine) watchPools(ctx context.Context, s *snapshot) {
	if len(e.Providers.All()) == 0 {
		return
	}
	busy := false
	for _, r := range s.runners {
		if model.IsPool(r.WorkerID) {
			busy = true
		}
	}
	if !busy {
		return
	}
	e.spawn(ctx, "list:pools", time.Minute, func(ctx context.Context) time.Duration {
		started := e.now()
		list, err := anyPool{e}.List(ctx, allPools)
		if err != nil {
			return 15 * time.Second
		}
		e.compareContainers(ctx, allPools, list, started)
		return 10 * time.Second
	})
}

// migrate moves a database of an earlier version on: the sizes become the
// two there are now, and the failover of earlier versions (one relay
// repository, then a switch per repository) gives way to the pools, with a
// note that says where they are.
func migrate(tx *store.Tx) error {
	const version = 2
	if b, err := tx.Get("version"); err == nil {
		if have, err := strconv.Atoi(string(b)); err == nil && have >= version {
			return nil
		}
	}
	if err := tx.Set("version", []byte(strconv.Itoa(version))); err != nil {
		return err
	}
	var old struct {
		RelayEnabled bool   `json:"relayEnabled"`
		RelayRepo    string `json:"relayRepo"`
	}
	if err := tx.GetJSON("settings", &old); err != nil {
		return nil // a fresh database
	}
	set, err := tx.Settings()
	if err != nil {
		return err
	}
	set, sized := set.TwoSizes()
	if sized {
		std, large := set.Sizes[0], set.Sizes[1]
		event(tx, model.LevelInfo, "settings.sizes", fmt.Sprintf("There are two sizes now: standard (%g CPUs, %g GB) and large (%g CPUs, %g GB, label \"large\"). "+
			"The labels of the earlier sizes keep working. Change the values under Settings", std.CPUs, float64(std.MemMB)/1024, large.CPUs, float64(large.MemMB)/1024), 0, "", 0)
	}
	if old.RelayEnabled || old.RelayRepo != "" {
		event(tx, model.LevelWarn, "pool.moved", "The failover to GitHub-hosted runners is now a pool on the Workers page, with a repository and a tier of its own. "+
			"Add one there to use GitHub-hosted runners again", 0, "", 0)
	}
	if !sized && !old.RelayEnabled && old.RelayRepo == "" {
		return nil
	}
	if err := tx.Delete("relay.off"); err != nil {
		return err
	}
	return tx.SaveSettings(set) // also drops the fields that are gone
}
