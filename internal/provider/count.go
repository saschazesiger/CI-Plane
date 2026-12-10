package provider

import (
	"encoding/json"
	"errors"
	"time"

	"github.com/saschazesiger/CI-Plane/internal/model"
)

// ErrNotCounted says that a provider counts nothing for a pool.
var ErrNotCounted = errors.New("the provider does not count this pool")

// Counting is what a count is made from. Pools are all pools, the counted
// one too, and Runners those that are not gone.
type Counting struct {
	Pool    model.Pool
	Pools   []model.Pool
	Runners []model.Runner
	Now     int64 // Unix ms
}

// Count is what a pool has used this month, as far as known now.
type Count struct {
	// Minutes of its runners, whatever the size of their machines.
	Minutes float64 `json:"minutes"`
	// Priced: USD is what it cost. Else the provider says no price.
	Priced bool    `json:"priced"`
	USD    float64 `json:"usd"`
	// Included is how many minutes of the plan are used, by everything that
	// shares them, of IncludedMin; 0 = not known. Billed is what the whole
	// account is billed beyond them, in US dollars.
	Included    float64 `json:"included"`
	IncludedMin int     `json:"includedMin"`
	Billed      float64 `json:"billed"`
	Credits     float64 `json:"credits"`
}

// Month is the calendar month of a time, in UTC: budgets start anew with it.
func Month(ms int64) string { return time.UnixMilli(ms).UTC().Format("2006-01") }

// Read reports whether the usage of the pool was read this month.
func (c Counting) Read() bool {
	return c.Pool.Usage.At != 0 && c.Pool.Usage.Month == Month(c.Now)
}

// Ended is the runner time of the pool's finished runners this month, in
// seconds.
func (c Counting) Ended() int64 {
	if c.Pool.Month != Month(c.Now) {
		return 0
	}
	return c.Pool.UsedSec
}

// Running calls fn with every runner that runs on the pool and for how many
// seconds it has been online. Time counts from there: a runner that never
// came online ran on no machine, or failed before it cost anything worth
// counting.
func (c Counting) Running(fn func(r model.Runner, sec int64)) {
	for _, r := range c.Runners {
		if r.WorkerID == c.Pool.WorkerID() && r.Active() && r.OnlineAt > 0 && c.Now > r.OnlineAt {
			fn(r, (c.Now-r.OnlineAt)/1000)
		}
	}
}

// Seconds is the runner time of the pool this month, as CI-Plane counts it.
func (c Counting) Seconds() int64 {
	sec := c.Ended()
	c.Running(func(_ model.Runner, s int64) { sec += s })
	return sec
}

// EndedUnread is the runner time of the runners that ended since the latest
// reading, in seconds: what the provider has not counted yet.
func (c Counting) EndedUnread() int64 {
	if !c.Read() {
		return c.Ended()
	}
	return max(c.Ended()-c.Pool.Usage.OwnSec, 0)
}

// Unread is the runner time since the latest reading: of the runners that
// ended since, and of those that run, from their start. The provider may
// have counted a part of the latter already: better a little early than a
// little late.
func (c Counting) Unread() int64 {
	sec := c.EndedUnread()
	c.Running(func(_ model.Runner, s int64) { sec += s })
	return sec
}

// Of is the same counting for another pool.
func (c Counting) Of(p model.Pool) Counting {
	c.Pool = p
	return c
}

// CountOf counts a pool with its provider, or, where that counts nothing,
// the minutes of its runners alone.
func (r *Registry) CountOf(c Counting) Count {
	if reader, ok := r.Of(c.Pool.Kind).(Reader); ok {
		return reader.Count(c)
	}
	return Count{Minutes: float64(c.Seconds()) / 60}
}

// Basis is what a reading of a pool's usage depends on: when it changes,
// the reading is of another pool.
func Basis(p model.Pool) string {
	var config map[string]string
	if len(p.Config) > 0 {
		config = p.Config
	}
	b, _ := json.Marshal([]any{p.Kind, p.AccountID, p.Repo, p.ConnectionID, p.Plan, config, p.Budget()})
	return string(b)
}
