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

// The budget of a pool rests on what it has used this month. CI-Plane counts
// the minutes of its runners itself; its provider may count more, and is
// read now and then (provider.Reader). How the latest reading and what came
// since make the numbers of now is the provider's matter (Count); what they
// mean for the budget is decided here, alike for every provider.

// How often the usage is read from the providers. They update it a few
// times an hour at most, so more often would show nothing new.
const (
	usageEvery = 15 * time.Minute
	usageRetry = 5 * time.Minute
	// usageStale is how old the last reading may be before a budget that
	// rests on it stops the pool: long enough for an outage of the provider
	// to pass, short enough not to run far past a budget.
	usageStale = 3 * time.Hour
)

// PoolBudget says why the budget of a pool lets it take no jobs now, or ""
// if it does. A budget that rests on what the provider counts also stops the
// pool while CI-Plane has no recent reading of it: better a pool that waits
// than a bill nobody wanted.
func PoolBudget(providers *provider.Registry, c provider.Counting) string {
	p := c.Pool
	if UsageMissing(p, c.Now) {
		why := "it has not been read this month yet"
		if p.Usage.Error != "" {
			why = "CI-Plane cannot read it: " + strings.TrimRight(p.Usage.Error, ".")
		}
		return fmt.Sprintf("%s waits for its usage from %s, as its budget rests on it; %s", p.Name, providers.About(p.Kind).Counter, why)
	}
	n := providers.CountOf(c)
	switch p.Budget() {
	case model.BudgetMinutes:
		if n.Minutes >= float64(p.BudgetMin) {
			return fmt.Sprintf("%s has used its %s of this month", p.Name, count(p.BudgetMin, "minute"))
		}
	case model.BudgetCredits:
		if n.Credits >= float64(p.BudgetCredits) {
			return fmt.Sprintf("%s has used %s of its %s credits this month", p.Name, thousands(int(n.Credits)), thousands(p.BudgetCredits))
		}
	case model.BudgetDollars:
		if n.USD >= float64(p.BudgetUSD) {
			return fmt.Sprintf("%s has used %s of its %s this month", p.Name, dollars(n.USD), dollars(float64(p.BudgetUSD)))
		}
	case model.BudgetFree:
		switch {
		case n.IncludedMin > 0 && n.Included >= float64(n.IncludedMin):
			return fmt.Sprintf("%s only uses included minutes, and the %s of the plan are used up this month", p.Name, thousands(n.IncludedMin))
		case n.Billed >= 0.005:
			return fmt.Sprintf("%s only uses included minutes, and those of the plan are used up this month (%s billed)", p.Name, dollars(n.Billed))
		}
	case model.BudgetGitHub:
		for _, b := range p.Usage.Budgets {
			if b.UsedUp() {
				return fmt.Sprintf("%s follows the budgets on GitHub, and the budget of %s for %s is used up (%s of %s)",
					p.Name, b.Entity, b.SKU, dollars(b.ConsumedUSD), dollars(float64(b.AmountUSD)))
			}
		}
		if limit := PlanLimit(p, n); limit > 0 && n.Included >= float64(limit) {
			return fmt.Sprintf("%s follows the budgets on GitHub: they allow no paid usage, and the %s included minutes of the plan are used up this month", p.Name, thousands(limit))
		}
	}
	return ""
}

// PlanLimit is how many minutes the plan of a pool includes when they are
// its limit this month: its budget is the included minutes only, or a budget
// set on GitHub lets nothing be billed, so that GitHub stops the runs once
// they are used up. 0 if they are not, or the number is not known.
func PlanLimit(p model.Pool, n provider.Count) int {
	switch p.Budget() {
	case model.BudgetFree:
		return n.IncludedMin
	case model.BudgetGitHub:
		for _, b := range p.Usage.Budgets {
			if b.NoPaidUsage() {
				return n.IncludedMin
			}
		}
	}
	return 0
}

// UsageMissing reports whether a pool's budget rests on what its provider
// counts and CI-Plane has no recent reading of it.
func UsageMissing(p model.Pool, now int64) bool {
	u := p.Usage
	return p.UsesBilling() && (u.Month != provider.Month(now) || u.At == 0 || now-u.At > usageStale.Milliseconds())
}

// budget is PoolBudget in a pass.
func (s *snapshot) budget(p model.Pool) string {
	return PoolBudget(s.providers, provider.Counting{Pool: p, Pools: s.pools, Runners: s.runners, Now: s.now})
}

// readUsage reads what the providers count for the pools now and then, and
// at once for a pool that is new, was changed, or begins a month. A reading
// is only shown and compared: nothing changes at the provider, so it needs
// no intent.
func (e *Engine) readUsage(ctx context.Context, s *snapshot) {
	month := provider.Month(s.now)
	for _, p := range s.pools {
		reader, ok := e.Providers.Of(p.Kind).(provider.Reader)
		if !ok {
			continue
		}
		// The key changes with what the reading depends on, so that a
		// changed pool and a new month are read at once.
		base := fmt.Sprintf("usage:%d:%s:%s", p.ID, month, provider.Basis(p))
		key, fresh := base, p.Usage.None()
		if fresh {
			key += ":new" // the reading was dropped, as when a token was entered
		}
		e.spawn(ctx, key, time.Minute, func(ctx context.Context) time.Duration {
			at := e.now()
			t := time.UnixMilli(at).UTC()
			u, err := reader.Usage(ctx, p, t.Year(), t.Month())
			if errors.Is(err, provider.ErrNotCounted) {
				if !fresh {
					e.dropUsage(p.ID)
				}
				return usageEvery
			}
			e.saveUsage(p, u, err, at)
			next := usageEvery
			if err != nil && p.UsesBilling() {
				next = usageRetry
			}
			if !fresh {
				return next
			}
			// The next reading is the regular one; a reading that is
			// dropped again is due at once.
			e.mu.Lock()
			e.notBefore[base] = at + next.Milliseconds()
			e.mu.Unlock()
			return 0
		})
	}
}

// dropUsage forgets what was read of a pool's usage.
func (e *Engine) dropUsage(poolID int64) {
	err := e.st.Tx(func(tx *store.Tx) error {
		p, err := tx.Pool(poolID)
		if err != nil {
			return ignoreMissing(err)
		}
		p.Usage = model.PoolUsage{}
		return tx.SavePool(p)
	})
	if err != nil {
		e.logf("engine: usage of pool %d: %v", poolID, err)
	}
}

// saveUsage stores a reading of a pool's usage, unless the pool changed
// meanwhile in what the reading depends on, and says when it changes
// whether the pool takes jobs.
func (e *Engine) saveUsage(read model.Pool, u model.PoolUsage, readErr error, at int64) {
	err := e.st.Tx(func(tx *store.Tx) error {
		p, err := tx.Pool(read.ID)
		if err != nil {
			return ignoreMissing(err)
		}
		if provider.Basis(p) != provider.Basis(read) {
			return nil
		}
		// A reading that began before a newer one, or before the person
		// dropped the last one (a new token), is no news.
		if p.Usage.Tried >= at || p.Usage.None() && !read.Usage.None() {
			return nil
		}
		c, err := counting(tx, p, at)
		if err != nil {
			return err
		}
		// Only the budget itself is told: a missing reading has an event
		// of its own.
		spent := func() string {
			if UsageMissing(p, at) {
				return ""
			}
			return PoolBudget(e.Providers, c.Of(p))
		}
		before := spent()
		if readErr != nil {
			if p.Usage.Error == "" && p.UsesBilling() {
				event(tx, model.LevelWarn, "pool.usage", fmt.Sprintf("CI-Plane cannot read the usage of %s from %s: %s. "+
					"Its budget rests on it, so it takes no jobs once the last reading is %s old", p.Name, e.Providers.About(p.Kind).Counter,
					strings.TrimRight(readErr.Error(), "."), span(int(usageStale.Seconds()))), 0, "", p.WorkerID())
			}
			if p.Usage.FailingSince == 0 {
				p.Usage.FailingSince = at
			}
			p.Usage.Error, p.Usage.Tried = readErr.Error(), at
		} else {
			u.At, u.Tried, u.Error, u.FailingSince = at, at, "", 0
			// The prices of a minute outlive a month without any.
			u.RateUSD, u.CreditRate = p.Usage.RateUSD, p.Usage.CreditRate
			if u.Minutes > 0 {
				u.RateUSD = u.GrossUSD / u.Minutes
				if u.Credits > 0 {
					u.CreditRate = u.Credits / u.Minutes
				}
			}
			// What the ended runners took is in the reading; what runs, and
			// ends later, is not yet.
			u.OwnSec = c.Ended()
			p.Usage = u
		}
		switch after := spent(); {
		case before == "" && after != "":
			event(tx, model.LevelWarn, "pool.budget", after+"; it takes jobs again next month, or when its budget allows it", 0, "", p.WorkerID())
		case before != "" && after == "":
			event(tx, model.LevelInfo, "pool.budget", p.Name+" takes jobs again: its budget allows it", 0, "", p.WorkerID())
		}
		return tx.SavePool(p)
	})
	if err != nil {
		e.logf("engine: usage of pool %d: %v", read.ID, err)
	}
	e.changed()
}

// counting reads what a pool is counted from.
func counting(tx *store.Tx, p model.Pool, now int64) (provider.Counting, error) {
	runners, err := tx.ActiveRunners()
	if err != nil {
		return provider.Counting{}, err
	}
	pools, err := tx.Pools()
	return provider.Counting{Pool: p, Pools: pools, Runners: runners, Now: now}, err
}

// poolUsed adds the time of a runner that is gone to what its pool has used
// this month.
func (e *Engine) poolUsed(tx *store.Tx, r model.Runner, now int64) error {
	if !model.IsPool(r.WorkerID) || r.OnlineAt == 0 {
		return nil // it never ran on a machine
	}
	p, err := tx.Pool(-r.WorkerID)
	if err != nil {
		return ignoreMissing(err)
	}
	c, err := counting(tx, p, now)
	if err != nil {
		return err
	}
	c.Runners = nil // a budget is used up by what ended
	end := r.EndedAt
	if end == 0 {
		end = now
	}
	// Providers bill every started minute.
	sec := max((end-r.OnlineAt+59_999)/60_000, 1) * 60
	if month := provider.Month(now); p.Month != month {
		p.Month, p.UsedSec = month, 0
	}
	before := PoolBudget(e.Providers, c.Of(p))
	p.UsedSec += sec
	if after := PoolBudget(e.Providers, c.Of(p)); before == "" && after != "" {
		event(tx, model.LevelWarn, "pool.budget", after+"; it takes jobs again next month, or when you raise its budget", 0, "", p.WorkerID())
	}
	return tx.SavePool(p)
}

// thousands says a number with separators: 50,000.
func thousands(n int) string {
	s := strconv.Itoa(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// dollars says an amount of US dollars.
func dollars(v float64) string {
	if v == float64(int64(v)) {
		return fmt.Sprintf("$%d", int64(v))
	}
	return fmt.Sprintf("$%.2f", v)
}
