package node

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/saschazesiger/CI-Plane/internal/engine"
	"github.com/saschazesiger/CI-Plane/internal/model"
)

// Runs real runners with real configurations from GitHub, one after the
// other, and shows what the job cache did. CI_PLANE_TEST_JIT names a file with
// one just-in-time configuration per line, each for a job that is waiting.
func TestLiveJobsWithTheCache(t *testing.T) {
	file := os.Getenv("CI_PLANE_TEST_JIT")
	if file == "" {
		t.Skip("set CI_PLANE_TEST_JIT to run jobs of GitHub")
	}
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	m, set := dockerTest(t)
	m.dial = func(context.Context, model.Worker) (transport, error) { return local{}, nil }
	ctx := context.Background()
	w := model.Worker{ID: 1, Name: "local"}
	if err := m.Prepare(ctx, w, nil); err != nil {
		t.Fatal(err)
	}
	for _, jit := range strings.Fields(string(b)) {
		name := randName("ci-plane-test-")
		if err := m.Start(ctx, w, engine.RunnerSpec{Name: name, JITConfig: jit, Image: set.RunnerImage, DindImage: set.DindImage, MemMB: 4096}); err != nil {
			t.Fatal(err)
		}
		waitFor(t, 8*time.Minute, "the job", func() bool {
			list, err := m.List(ctx, w)
			return err == nil && len(list) == 1 && !list[0].Running
		})
		if err := m.Remove(ctx, w, name); err != nil {
			t.Fatal(err)
		}
		assertGone(t, name)
		use, err := m.syncCache(ctx, w)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("after the job: %+v", *use)
	}
}
