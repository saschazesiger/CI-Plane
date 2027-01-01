package node

import (
	"context"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/saschazesiger/CI-Plane/internal/model"
)

// pulling plays a server that pulls from a registry all servers share.
type pulling struct {
	local
	mu     *sync.Mutex
	newest *string
	have   string
	pulls  int
	broken bool
}

func (p *pulling) run(_ context.Context, script string, _ io.Reader, out, _ io.Writer) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if strings.Contains(script, "docker pull") {
		if p.broken {
			return io.ErrUnexpectedEOF
		}
		old := p.have
		p.have = *p.newest
		p.pulls++
		_, err := io.WriteString(out, old+"\n"+p.have+"\n")
		return err
	}
	return nil
}

// A worker that finds a newer image has the others pull it too, instead of
// each on its own day; and that comes to an end.
func TestANewImageReachesEveryWorkerAtOnce(t *testing.T) {
	m := newTestManager(t)
	var mu sync.Mutex
	newest := "sha256:a"
	hosts := map[int64]*pulling{}
	for id := int64(1); id <= 3; id++ {
		hosts[id] = &pulling{mu: &mu, newest: &newest, have: newest}
	}
	m.dial = func(_ context.Context, w model.Worker) (transport, error) { return hosts[w.ID], nil }
	pass := func() {
		for id := int64(1); id <= 3; id++ {
			_, _ = m.Cleanup(context.Background(), model.Worker{ID: id, CacheMB: -1})
		}
	}
	pass() // the first pass after a start pulls
	pass()
	for id, h := range hosts {
		if h.pulls != 3 {
			t.Fatalf("worker %d pulled %d times, want the three images once", id, h.pulls)
		}
	}
	newest = "sha256:b"
	m.janitorOf(2).refreshed = m.janitorOf(2).refreshed.Add(-2 * refreshEvery)
	for range 4 {
		pass()
	}
	m.janitorOf(3).stale.Store(true)
	hosts[3].broken = true
	pass()
	if m.janitorOf(3).stale.Load() || !m.janitorOf(3).refreshed.IsZero() {
		t.Error("a pull that fails is not left to the next regular pass")
	}
	n := 0
	for id, h := range hosts {
		if h.have != newest {
			t.Errorf("worker %d still has %s", id, h.have)
		}
		n += h.pulls
	}
	if n > 9+5*3 {
		t.Errorf("%d pulls: the workers keep waking each other", n)
	}
}
