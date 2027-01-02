package node

import (
	"context"
	"io"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/saschazesiger/CI-Plane/internal/engine"
	"github.com/saschazesiger/CI-Plane/internal/model"
	"github.com/saschazesiger/CI-Plane/internal/store"
)

func TestScriptsOfTheCacheAreValidShell(t *testing.T) {
	spec := engine.RunnerSpec{Name: "ci-plane-w-1", Image: "runner:1", DindImage: "docker:dind", MemMB: 4096}
	off := spec
	off.NoCache = true
	for name, s := range map[string]string{"start": startScript(spec), "start without": startScript(off), "hosted": HostedStartScript(spec),
		"cache": "img=x\nknown=\ncap=1\nfree=1\n" + cacheScript, "no cache": noCacheScript} {
		cmd := exec.Command("sh", "-n")
		cmd.Stdin = strings.NewReader(s)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("%s: %v\n%s", name, err, out)
		}
	}
	if s := startScript(off); strings.Contains(s, mirrorName+":5000") || strings.Contains(s, cacheRole+" --format '{{.Names}}'); do\n  docker network connect") {
		t.Error("a runner on a worker without a cache still gets one")
	}
	if s := startScript(spec); !strings.Contains(s, "max_user_instances=8192") || !strings.Contains(s, "CI_PLANE_CACHE=$cache") {
		t.Error("the runner of a worker lacks its limits or its cache")
	}
	if s := HostedStartScript(spec); !strings.Contains(s, "max_user_instances=8192") || strings.Contains(s, "network connect") {
		t.Error("the runner of a pool has what only a worker has")
	}
}

// A worker may still run the cache of an older image, which does not know
// Playwright: a job must not be sent there.
func TestPlaywrightOnlyFromACacheThatHasIt(t *testing.T) {
	const docker = `docker() {
  case "$1" in
    ps) echo c1 ;;
    exec) [ "$can" != none ] && printf '%s' "$can" ;;
    inspect) echo 172.20.0.3 ;;
  esac
}
n=x
`
	for can, want := range map[string]string{
		"'playwright\n'": "http://172.20.0.3:8380/ http://172.20.0.3:8380/ci-plane/playwright",
		"''":             "http://172.20.0.3:8380/ -",
		"none":           "- -",
	} {
		out, err := exec.Command("sh", "-ec", docker+"can="+can+"\n"+connectCache+`echo "${cache:--} ${pw:--}"`).CombinedOutput()
		if got := strings.TrimSpace(string(out)); err != nil || got != want {
			t.Errorf("a cache that answers %s: %q, %v; want %q", can, got, err, want)
		}
	}
	spec := engine.RunnerSpec{Name: "ci-plane-w-1", Image: "runner:1", DindImage: "docker:dind", MemMB: 4096}
	if s := HostedStartScript(spec); !strings.Contains(s, "pw=\n") {
		t.Error("the script of a pool does not set pw, so one from outside would count")
	}
}

func TestParseCache(t *testing.T) {
	use, image, err := parseCache("image sha256:ab 0123456789ab\n" + `{"usedBytes":3145728,"capBytes":10,"entries":2,"hits":5,"misses":1,"hitBytes":10485760,"missBytes":2097152}` + "\n")
	if err != nil || image != "sha256:ab 0123456789ab" || use.UsedMB != 3 || use.Hits != 5 || use.Misses != 1 || use.HitMB != 10 || use.MissMB != 2 {
		t.Fatalf("%+v %q %v", use, image, err)
	}
	if use, _, err := parseCache("waiting\n"); use != nil || err != nil {
		t.Fatalf("without the image: %+v %v", use, err)
	}
	if use, _, err := parseCache("missing\n"); err != nil || use == nil || !strings.Contains(use.Problem, model.DefaultRunnerImage) {
		t.Fatalf("an image without the cache: %+v %v", use, err)
	}
	if _, _, err := parseCache("image a b\n"); err == nil {
		t.Fatal("no state is not an error")
	}
}

// The limit of the worker reaches the cache, without what the mirror holds,
// and a change of it does not wait for the next round.
func TestCacheFollowsTheWorker(t *testing.T) {
	m := newTestManager(t)
	m.every, m.cacheEvery = time.Second, time.Hour
	s := newTestServer(t, m.signer.PublicKey())
	scripts := make(chan string, 20)
	s.exec = func(cmd string, stdin io.Reader, stdout, stderr io.Writer) int {
		switch {
		case strings.Contains(cmd, "stats $("):
			for i := 0; i < 60; i++ {
				if _, err := io.WriteString(stdout, "stats 0.5 10 2048 8192 30000 100000 8\n"); err != nil {
					return 1
				}
				time.Sleep(200 * time.Millisecond)
			}
		case strings.Contains(cmd, cacheVolume):
			scripts <- cmd
			io.WriteString(stdout, "image sha256:1 abc\n{\"usedBytes\":1048576}\n")
		}
		return 0
	}
	var w model.Worker
	if err := m.st.Tx(func(tx *store.Tx) (err error) {
		w, err = tx.AddWorker(model.Worker{Name: "w", Host: "127.0.0.1", Port: s.port(), User: "ci-plane", HostKey: s.hostKeyLine(), DiskMB: 200 << 10, CacheMB: 30 << 10})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	m.janitorOf(w.ID).mirrorMB.Store(1000)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go m.Run(ctx)
	waitFor(t, 5*time.Second, "live values", func() bool { return m.Status(w.ID).At != 0 })
	set := func(mb int) string {
		t.Helper()
		w.CacheMB = mb
		if err := m.st.Tx(func(tx *store.Tx) error { return tx.SaveWorker(w) }); err != nil {
			t.Fatal(err)
		}
		m.Changed()
		select {
		case c := <-scripts:
			return c
		case <-time.After(5 * time.Second):
			t.Fatal("the change did not reach the worker")
			return ""
		}
	}
	if c := set(20 << 10); !strings.Contains(c, "cap=19480\n") {
		t.Fatalf("limit: %.200s", c)
	}
	waitFor(t, 2*time.Second, "the state", func() bool {
		u := m.Status(w.ID).Cache
		return u != nil && u.UsedMB == 1001 && u.LimitMB == 20<<10
	})
	if c := set(model.CacheOff); !strings.Contains(c, "docker volume rm "+cacheVolume) {
		t.Fatalf("switched off: %.200s", c)
	}
	if c := set(0); !strings.Contains(c, "cap=19480\n") || !strings.Contains(c, "known='sha256:1 abc'") {
		t.Fatalf("automatic: %.300s", c)
	}
}

func TestMirrorTooBig(t *testing.T) {
	for _, c := range []struct {
		mb, limit, free, minFree int
		want                     bool
	}{
		{900, 1000, 50_000, 15_000, false},
		{1001, 1000, 50_000, 15_000, true},
		{5000, 90_000, 15_000, 15_000, false},
		{5000, 90_000, 14_999, 15_000, true},
		{500, 90_000, 1_000, 15_000, false}, // would not help
		{5000, 90_000, 0, 15_000, false},    // not known
	} {
		if got := mirrorTooBig(c.mb, c.limit, c.free, c.minFree); got != c.want {
			t.Errorf("%+v: %v", c, got)
		}
	}
}
