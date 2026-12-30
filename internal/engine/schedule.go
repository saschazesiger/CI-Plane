package engine

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"math"
	"strings"

	"github.com/saschazesiger/CI-Plane/internal/model"
	"github.com/saschazesiger/CI-Plane/internal/provider"
	"github.com/saschazesiger/CI-Plane/internal/store"
)

// Capacity is what a worker can give to runners and what is taken. CPU is
// measured, memory is both: the memory of a size is set aside for a new
// runner, and later what its job turned out to need. A job that gets too little CPU is only slower, a job that gets too
// little memory is killed.
type Capacity struct {
	CPUs     float64 `json:"cpus"`     // the worker's CPUs minus the reserve
	MemMB    int     `json:"memMb"`    // the worker's memory minus the reserve
	BusyCPUs float64 `json:"busyCpus"` // in use right now by anything on the server
	HeldCPUs float64 `json:"heldCpus"` // held for runners whose load does not show yet
	UsedCPUs float64 `json:"usedCpus"` // BusyCPUs + HeldCPUs
	// LentCPUs is the part of BusyCPUs that jobs use beyond the CPUs of
	// their sizes, because nothing else wanted them. The kernel shares the
	// CPUs evenly between jobs, so a new runner gets them back.
	LentCPUs  float64 `json:"lentCpus"`
	UsedMemMB int     `json:"usedMemMb"` // set aside for runners
	// AvailMemMB is the memory available right now for new runners: what
	// the server reports as available, minus the reserve and the memory
	// held for runners whose use does not show yet. -1 = not measured.
	AvailMemMB int `json:"availMemMb"`
	HeldMemMB  int `json:"heldMemMb"`
	Runners    int `json:"runners"`

	past []provider.Use // runners that ended on the worker, see expect
}

// FreeCPUs is what a new runner would find.
func (c Capacity) FreeCPUs() float64 { return max(c.CPUs-c.UsedCPUs, 0) }

// FreeMemMB is the memory a new runner would find: not set aside for other
// runners, and available right now.
func (c Capacity) FreeMemMB() int {
	free := c.MemMB - c.UsedMemMB
	if c.AvailMemMB >= 0 {
		free = min(free, c.AvailMemMB)
	}
	return max(free, 0)
}

// FreeShare is the smaller of the free shares of CPU and memory, 0..1.
func (c Capacity) FreeShare() float64 {
	if c.CPUs <= 0 || c.MemMB <= 0 {
		return 0
	}
	cpu := c.FreeCPUs() / c.CPUs
	mem := float64(c.FreeMemMB()) / float64(c.MemMB)
	return max(min(cpu, mem), 0)
}

// Fits reports whether a size can start: its CPUs are free, and so is its
// memory.
func (c Capacity) Fits(z model.Size) bool {
	return c.CPUs-c.UsedCPUs >= z.CPUs && c.FreeMemMB() >= z.MemMB
}

// takeBack returns the capacity as a new runner finds it that takes back
// what the jobs use beyond their sizes.
func (c Capacity) takeBack() Capacity {
	c.UsedCPUs -= c.LentCPUs
	return c
}

// hold adds a runner of size z that was just placed.
func (c *Capacity) hold(z model.Size) {
	n, mem := c.expect(z.CPUs, z.MemMB)
	c.HeldCPUs += n
	c.UsedCPUs += n
	c.UsedMemMB += mem
	c.HeldMemMB += mem
	if c.AvailMemMB >= 0 {
		c.AvailMemMB -= mem
	}
	c.Runners++
}

// Allocatable is the capacity of an idle, empty worker: what was detected
// minus the reserve for the system.
func Allocatable(set model.Settings, w model.Worker) Capacity {
	keep := float64(100-set.ReservePct) / 100
	c := Capacity{CPUs: float64(w.CPUs) * keep, MemMB: int(float64(w.MemMB)*keep) - set.ReserveMemMB, AvailMemMB: -1}
	if c.MemMB < 0 {
		c.MemMB = 0
	}
	return c
}

// jobMemShare is the share of what all runners of a worker may use that one
// job may use. A job that leaks memory reaches it before it can push the
// others to their minimum.
const jobMemShare = 0.75

// MemoryLimits returns what all runners of a worker may use together, and
// the most the job of a runner with memMB may use, both in MB. 0 = unknown,
// no limit.
func MemoryLimits(set model.Settings, w model.Worker, memMB int) (slice, perJob int) {
	slice = Allocatable(set, w).MemMB
	if slice <= 0 || memMB <= 0 {
		return 0, 0
	}
	return slice, max(memMB, int(float64(slice)*jobMemShare))
}

// heldShare is how much of what a runner asked for still counts as taken on
// top of what is measured. The measurement cannot show a runner that has
// not worked yet, so ten jobs arriving in one second would all see the same
// idle worker. A runner therefore holds its size until its job begins, and
// then lets go of it evenly while its real use builds up and reaches the
// measurement. From then on only what it really uses counts, like any other
// load on the server.
func heldShare(set model.Settings, r model.Runner, now int64) float64 {
	switch r.State {
	case model.RunnerProvisioning, model.RunnerStarting, model.RunnerIdle:
		return 1
	case model.RunnerBusy:
		settle := float64(set.CPUSettleSec) * 1000
		if r.BusyAt == 0 {
			return 1
		}
		if age := float64(now - r.BusyAt); age >= 0 && age < settle {
			return 1 - age/settle
		}
	}
	return 0
}

const (
	// minPast is how many runners must have ended on a worker before they
	// tell what the next ones will need.
	minPast = 10
	// minExpect is the smallest share of its size a runner is expected to
	// need, whatever the ones before it did.
	minExpect = 0.5
)

// expect returns the CPUs and the memory a runner of a size will probably
// need on this worker, going by the runners that ended there: how much jobs
// use depends on the jobs, and on the server, as one with a slow line waits
// for its downloads. It is never more than the size, and all of it as long
// as too few runners ended.
//
// For the CPUs that is the average, as one job that needs more meets others
// that need less and too little CPU only slows them down. For the memory it
// is the average and the usual distance from it on top.
func (c Capacity) expect(cpus float64, memMB int) (float64, int) {
	n := float64(len(c.past))
	if n < minPast {
		return cpus, memMB
	}
	var cpu, mem, sq float64
	for _, u := range c.past {
		cpu += min(u.CPUsAvg, cpus)
		m := float64(u.MemPeakMB)
		mem += m
		sq += m * m
	}
	mem /= n
	mem += math.Sqrt(max(sq/n-mem*mem, 0))
	size := float64(memMB)
	return max(cpu/n, cpus*minExpect), int(min(max(mem, size*minExpect), size))
}

// CapacityOf returns the capacity of a worker: the CPU load and the
// available memory st measured on it, and what the given runners set aside
// and hold.
//
// Where the server tells what each runner uses, a runner counts with the
// larger of what it holds and what it uses, never with both. Elsewhere its
// use is somewhere in the load of the server, and what it holds comes on top.
func CapacityOf(set model.Settings, w model.Worker, runners []model.Runner, st WorkerStatus, now int64) Capacity {
	c := Allocatable(set, w)
	if st.Connected {
		c.BusyCPUs = st.BusyCPUs(w.CPUs)
	}
	if st.Uses != nil {
		c.past = st.Past
	}
	var cur, avg float64 // CPUs in use by runners whose use is known
	for _, r := range runners {
		if r.WorkerID != w.ID || !r.Active() {
			continue
		}
		c.Runners++
		share := heldShare(set, r, now)
		cpus, memMB := c.expect(r.CPUs, r.MemMB)
		use, known := st.Use(r.Name)
		if !st.Connected || !known {
			c.UsedMemMB += memMB
			c.HeldCPUs += cpus * share
			c.HeldMemMB += int(float64(memMB) * share)
			continue
		}
		cur += use.CPUs
		avg += use.CPUsAvg
		c.HeldCPUs += max(cpus*share-use.CPUsAvg, 0)
		c.LentCPUs += max(use.CPUsAvg-r.CPUs, 0)
		// A job that needs little so far may still grow, and memory it once
		// needed it may need again.
		mem := max(memMB, use.MemPeakMB)
		c.UsedMemMB += mem
		c.HeldMemMB += max(mem-use.MemMB, 0)
	}
	if avg > 0 || cur > 0 {
		// Jobs go up and down all the time and count with their average;
		// for the rest of the server the higher value counts, as ever.
		n := float64(w.CPUs)
		other := max(n*st.CPUPct/100-cur, n*st.CPUAvgPct/100-avg, 0)
		c.BusyCPUs = min(avg+other, n)
	}
	c.UsedCPUs = c.BusyCPUs + c.HeldCPUs
	if st.Connected && st.At > 0 {
		// What the server's own work uses is no longer available; the
		// memory kept on top stays free for it to grow into.
		c.AvailMemMB = max(st.MemAvailMB-set.ReserveMemMB-c.HeldMemMB, 0)
	}
	return c
}

// available reports whether a worker takes new jobs at all.
func (s *snapshot) available(w model.Worker) bool {
	// Without a first measurement nobody knows how busy it is: a worker that
	// has just connected waits the few seconds until its load is known.
	st := s.status[w.ID]
	return w.Enabled && !w.Draining && w.State == model.WorkerOnline && st.Connected && st.At > 0
}

// pick chooses the worker for a job of a size: the lowest tier that has
// room, and in it the worker whose last job is the longest ago, so that the
// workers of a tier take turns. Between two that never had one, it is the
// one with the larger free share. Workers in skip are left out. Without a
// worker it says why.
//
// Only when no worker of any tier has the CPUs idle, it is one where jobs
// use more than the CPUs of their sizes: they have to share them then.
func (s *snapshot) pick(z model.Size, caps map[int64]Capacity, skip map[int64]bool) (model.Worker, bool, string) {
	w, found, why := s.pickIdle(z, caps, skip)
	if found {
		return w, true, ""
	}
	shared := map[int64]Capacity{}
	for id, c := range caps {
		shared[id] = c.takeBack()
	}
	if w, found, _ := s.pickIdle(z, shared, skip); found {
		return w, true, ""
	}
	return w, false, why
}

func (s *snapshot) pickIdle(z model.Size, caps map[int64]Capacity, skip map[int64]bool) (model.Worker, bool, string) {
	var best model.Worker
	found := false
	anyAvailable, anyLargeEnough, memShort := false, false, false
	for _, w := range s.workers { // ordered by tier, then position
		if !s.available(w) {
			continue
		}
		anyAvailable = true
		c := caps[w.ID]
		if !(Capacity{CPUs: c.CPUs, MemMB: c.MemMB, AvailMemMB: -1}).Fits(z) {
			continue
		}
		anyLargeEnough = true
		if skip[w.ID] {
			continue
		}
		if !c.Fits(z) {
			// Set aside, CPUs and all, it would fit; only what the server
			// has available right now is too little.
			if (Capacity{CPUs: c.CPUs, UsedCPUs: c.UsedCPUs, MemMB: c.MemMB, UsedMemMB: c.UsedMemMB, AvailMemMB: -1}).Fits(z) {
				memShort = true
			}
			continue
		}
		if found && w.Tier > best.Tier {
			break
		}
		mine, others := s.turns[w.ID], s.turns[best.ID]
		if !found || mine < others || mine == others && c.FreeShare() > caps[best.ID].FreeShare() {
			best, found = w, true
		}
	}
	switch {
	case found:
		return best, true, ""
	case len(s.workers) == 0:
		return best, false, "No worker has been added yet"
	case !anyAvailable:
		return best, false, "No worker is available: all are switched off, draining or offline"
	case !anyLargeEnough:
		return best, false, fmt.Sprintf("No worker is large enough for %s (%g free CPUs, %g GB)", z.Name, z.CPUs, float64(z.MemMB)/1024)
	}
	if memShort {
		return best, false, fmt.Sprintf("No worker has %g GB of memory available right now: jobs that use more than their minimum, or other work on the servers, use it; the job starts when one does", float64(z.MemMB)/1024)
	}
	return best, false, fmt.Sprintf("No worker has %g free CPUs and %g GB right now; the job starts when one does", z.CPUs, float64(z.MemMB)/1024)
}

// schedule gives every queued job a runner: a spare one if there is one,
// otherwise a new one on the best worker.
func (e *Engine) schedule(s *snapshot) bool {
	caps := map[int64]Capacity{}
	for _, w := range s.workers {
		caps[w.ID] = CapacityOf(s.set, w, s.runners, s.status[w.ID], s.now)
	}
	perRepo, perAcc := map[int64]int{}, map[int64]int{}
	for _, j := range s.jobs {
		if j.State == model.JobAssigned || j.State == model.JobRunning {
			perRepo[j.RepoID]++
			perAcc[j.AccountID]++
		}
	}
	var spares []model.Runner
	onPool := map[int64]int{} // runners by pool id
	for _, r := range s.runners {
		if r.JobID == 0 && r.Waiting() {
			spares = append(spares, r)
		}
		if model.IsPool(r.WorkerID) && r.Active() {
			onPool[-r.WorkerID]++
		}
	}
	held := map[int64]bool{} // workers kept free for a job that waits long
	dirty, full := false, false
	defer func() {
		e.mu.Lock()
		e.pressure = full && len(spares) > 0
		e.mu.Unlock()
	}()

	for _, j := range s.jobs {
		acc, ok := s.accounts[j.AccountID]
		if !ok {
			// Its GitHub account was removed from CI-Plane: nothing can
			// start a runner for it or learn how it ended.
			_ = e.HandleJob(JobEvent{Action: "completed", ID: j.ID, Conclusion: "account removed"})
			continue
		}
		if j.State != model.JobQueued {
			continue
		}
		if acc.InstallationID == 0 {
			// Nothing can register a runner. The job stays; it starts when
			// the app is installed again, or expires with GitHub's own limit.
			e.setReason(j, "Waiting: the GitHub App of "+acc.Owner+" is not installed on the account any more; install it again under Repositories")
			continue
		}
		if why := e.forgeBlocked(acc.ID); why != "" {
			e.setReason(j, "Waiting: GitHub does not register runners for "+acc.Owner+" right now ("+why+"); trying again shortly")
			continue
		}
		if j.NextTryAt > s.now {
			e.setReason(j, "Waiting to try again after a failed start")
			continue
		}
		if acc.MaxParallel > 0 && perAcc[j.AccountID] >= acc.MaxParallel {
			e.setReason(j, fmt.Sprintf("Waiting: %s is limited to %d parallel jobs", acc.Owner, acc.MaxParallel))
			continue
		}
		if repo := s.repos[j.RepoID]; repo.MaxParallel > 0 && perRepo[j.RepoID] >= repo.MaxParallel {
			e.setReason(j, fmt.Sprintf("Waiting: %s is limited to %d parallel jobs", j.Repo, repo.MaxParallel))
			continue
		}

		// A spare runner that fits?
		adopted := false
		for i, r := range spares {
			if !inScope(acc, r, j) || !model.Serves(r.Labels, j.Labels) {
				continue
			}
			if e.designate(j.ID, r.ID) {
				spares = append(spares[:i], spares[i+1:]...)
				adopted = true
			}
			break
		}
		if adopted {
			perRepo[j.RepoID]++
			perAcc[j.AccountID]++
			dirty = true
			continue
		}

		z, ok := s.set.SizeByName(j.Size)
		if !ok {
			e.setReason(j, "The size "+j.Size+" no longer exists in the settings")
			continue
		}
		skip := map[int64]bool{}
		for id := range held {
			skip[id] = true
		}
		w, found, why := model.Worker{}, false, ""
		if j.AvoidWorker != 0 && !skip[j.AvoidWorker] {
			// After a failed start, try another worker first.
			skip[j.AvoidWorker] = true
			w, found, _ = s.pick(z, caps, skip)
			delete(skip, j.AvoidWorker)
		}
		if !found {
			w, found, why = s.pick(z, caps, skip)
		}
		if len(e.Providers.All()) > 0 {
			// A pool of a lower tier than the worker goes first, and in
			// the same tier the one whose turn it is; without a worker,
			// any pool that has room.
			tier := 0
			if found {
				tier = max(w.Tier, 1)
			}
			p, ok, note := s.pickPool(j, z, onPool, tier)
			if ok && found && p.Tier == tier && w.ID != j.AvoidWorker && s.turns[w.ID] <= s.turns[p.WorkerID()] {
				ok = false
			}
			if ok {
				if e.place(s, j, poolWorker(p), z, Capacity{}) {
					onPool[p.ID]++
					perRepo[j.RepoID]++
					perAcc[j.AccountID]++
					dirty = true
				}
				continue
			}
			why += note
		}
		if !found {
			e.setReason(j, why)
			full = true
			if s.now-j.WaitingSince > int64(s.set.NoOvertakeSec)*1000 {
				// Nothing overtakes it on a worker that could hold it once
				// the runners there are done. A worker without runners is
				// busy with other work, which may never end: keeping
				// smaller jobs away from it would only stop the queue.
				for _, c := range s.workers {
					if s.available(c) && Allocatable(s.set, c).Fits(z) && caps[c.ID].Runners > 0 {
						held[c.ID] = true
					}
				}
			}
			continue
		}
		if e.place(s, j, w, z, caps[w.ID]) {
			c := caps[w.ID]
			c.hold(z)
			caps[w.ID] = c
			perRepo[j.RepoID]++
			perAcc[j.AccountID]++
			dirty = true
		}
	}
	return dirty
}

// setReason stores why a job waits, if that changed.
func (e *Engine) setReason(j model.Job, reason string) {
	if j.Reason == reason {
		return
	}
	_ = e.st.Tx(func(tx *store.Tx) error {
		cur, err := tx.Job(j.ID)
		if err != nil || cur.State != model.JobQueued || cur.Reason == reason {
			return err
		}
		cur.Reason = reason
		return tx.SaveJob(cur)
	})
	e.changed()
}

// designate gives a spare runner to a queued job.
func (e *Engine) designate(jobID int64, runnerID string) bool {
	ok := false
	err := e.st.Tx(func(tx *store.Tx) error {
		job, err := tx.Job(jobID)
		if err != nil || job.State != model.JobQueued {
			return err
		}
		r, err := tx.Runner(runnerID)
		if err != nil || r.JobID != 0 || !r.Waiting() {
			return err
		}
		r.JobID, r.SpareAt = job.ID, 0
		job.State, job.RunnerID, job.Reason = model.JobAssigned, r.ID, ""
		if err := tx.SaveRunner(r); err != nil {
			return err
		}
		event(tx, model.LevelInfo, "job.assigned", "Uses the runner "+r.Name+", which was already starting", job.ID, r.ID, r.WorkerID)
		ok = true
		return tx.SaveJob(job)
	})
	return ok && err == nil
}

// place creates a runner for a job on a worker. Only the intent is stored
// here; the next pass carries it out.
func (e *Engine) place(s *snapshot, j model.Job, w model.Worker, z model.Size, c Capacity) bool {
	id := newID()
	r := model.Runner{
		ID: id, Name: e.prefix + slug(w.Name) + "-" + id, WorkerID: w.ID, AccountID: j.AccountID, RepoID: j.RepoID, Repo: j.Repo,
		JobID: j.ID, Labels: s.set.RunnerLabels(z.Name), Size: z.Name, CPUs: z.CPUs, MemMB: z.MemMB,
		State: model.RunnerProvisioning, CreatedAt: s.now,
	}
	msg := fmt.Sprintf("Worker %s chosen (tier %d, %.1f CPUs and %.0f GB free); starting the runner %s",
		w.Name, w.Tier, c.FreeCPUs(), float64(c.FreeMemMB())/1024, r.Name)
	if c.FreeCPUs() < z.CPUs {
		msg = fmt.Sprintf("Worker %s chosen (tier %d, %.1f CPUs free and %.1f that other jobs use beyond their size, %.0f GB free); starting the runner %s",
			w.Name, w.Tier, c.FreeCPUs(), c.LentCPUs, float64(c.FreeMemMB())/1024, r.Name)
	}
	if model.IsPool(w.ID) {
		for _, p := range s.pools {
			if p.WorkerID() == w.ID {
				msg = fmt.Sprintf("Pool %s chosen (tier %d, %d of %d runners in use); starting the runner %s on a %s machine through %s",
					p.Name, p.Tier, len(poolRunners(s.runners, p)), p.Max, r.Name, p.Machine(z.Name), e.Providers.About(p.Kind).Through(p))
			}
		}
	}
	ok := false
	err := e.st.Tx(func(tx *store.Tx) error {
		job, err := tx.Job(j.ID)
		if err != nil || job.State != model.JobQueued {
			return err
		}
		job.State, job.RunnerID, job.Reason = model.JobAssigned, r.ID, ""
		if err := tx.SaveRunner(r); err != nil {
			return err
		}
		event(tx, model.LevelInfo, "job.assigned", msg, job.ID, r.ID, w.ID)
		ok = true
		return tx.SaveJob(job)
	})
	if err != nil {
		e.logf("engine: place job %d: %v", j.ID, err)
	}
	if ok && err == nil {
		// Jobs placed in one pass have the same time, but each is a turn.
		last := s.now
		for _, at := range s.turns {
			last = max(last, at+1)
		}
		s.turns[w.ID] = last
	}
	return ok && err == nil
}

func newID() string {
	b := make([]byte, 5)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// slug makes a worker name safe for runner and container names.
func slug(name string) string {
	var b strings.Builder
	for _, c := range strings.ToLower(name) {
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
			b.WriteRune(c)
		case b.Len() > 0 && !strings.HasSuffix(b.String(), "-"):
			b.WriteByte('-')
		}
		if b.Len() >= 24 {
			break
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		out = "worker"
	}
	return out
}
