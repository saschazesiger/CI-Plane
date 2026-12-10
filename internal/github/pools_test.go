package github

import (
	"errors"
	"testing"
	"time"

	"github.com/saschazesiger/CI-Plane/internal/model"
	"github.com/saschazesiger/CI-Plane/internal/provider"
	"github.com/saschazesiger/CI-Plane/internal/store"
)

// GitHub's numbers, and the minutes CI-Plane counted beyond them at the
// price GitHub listed last.
func TestCountPool(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC).UnixMilli()
	p := model.Pool{ID: 1, Kind: KindGitHub, Month: "2026-12", UsedSec: 600}
	c := provider.Counting{Pool: p, Now: now}
	if got := CountPool(c); got != (provider.Count{Minutes: 10}) {
		t.Fatalf("not read: %+v", got)
	}
	p.Usage = model.PoolUsage{Month: "2026-12", At: now, Minutes: 8, NetUSD: 1, RateUSD: 0.5, IncludedMin: 2000, IncludedUsedMin: 1500, AccountNetUSD: 3}
	if got := CountPool(c.Of(p)); got != (provider.Count{Minutes: 10, Priced: true, USD: 2, Included: 1502, IncludedMin: 2000, Billed: 3}) {
		t.Fatalf("CI-Plane counts more: %+v", got)
	}
	p.Usage.Minutes = 12
	if got := CountPool(c.Of(p)); got != (provider.Count{Minutes: 12, Priced: true, USD: 1, Included: 1500, IncludedMin: 2000, Billed: 3}) {
		t.Fatalf("GitHub counts more: %+v", got)
	}
}

// GitHub bills by repository: two pools in one cannot be told apart.
func TestPoolsThatShareARepository(t *testing.T) {
	re := newRelayEnv(t, true)
	pool := func(id int64) model.Pool {
		var p model.Pool
		must(t, re.st.View(func(tx *store.Tx) error {
			var err error
			p, err = tx.Pool(id)
			return err
		}))
		return p
	}
	for kind, want := range map[string]bool{KindBlacksmith: true, KindCustom: true} {
		_, err := re.relay.Usage(ctx, pool(re.pool(kind, 1)), 2026, time.December)
		if errors.Is(err, provider.ErrNotCounted) != want {
			t.Errorf("%s: %v", kind, err)
		}
	}
	a := pool(re.pool(KindGitHub, 1))
	if _, err := re.relay.Usage(ctx, a, 2026, time.December); !errors.Is(err, provider.ErrNotCounted) {
		t.Errorf("shared, by minutes: %v", err)
	}
	b := a
	b.ID, b.Name, b.BudgetKind = 99, "Other", model.BudgetDollars
	if got := ValidatePool(a, []model.Pool{b}); got["repo"] == "" {
		t.Errorf("another pool rests on the billing: %v", got)
	}
	if got := ValidatePool(b, []model.Pool{a}); got["budgetKind"] == "" {
		t.Errorf("this one does: %v", got)
	}
	if got := ValidatePool(a, []model.Pool{a}); len(got) != 0 {
		t.Errorf("itself: %v", got)
	}
	b.Repo = "acme/other"
	if got := ValidatePool(b, []model.Pool{a}); len(got) != 0 {
		t.Errorf("two repositories: %v", got)
	}
}
