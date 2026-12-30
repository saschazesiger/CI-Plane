package node

import (
	"context"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/saschazesiger/CI-Plane/internal/engine"
	"github.com/saschazesiger/CI-Plane/internal/model"
	"github.com/saschazesiger/CI-Plane/internal/store"
)

// TestSetupOnFreshServer pastes the setup command into a clean Debian and
// Ubuntu (privileged containers with a real sshd), then connects over SSH
// like CI-Plane does, and finally removes everything with RemoveCommand. It
// installs Docker from get.docker.com and is skipped unless
// CI_PLANE_SETUP_TEST=1.
func TestSetupOnFreshServer(t *testing.T) {
	if os.Getenv("CI_PLANE_SETUP_TEST") != "1" {
		t.Skip("set CI_PLANE_SETUP_TEST=1 to install Docker in clean containers and test the setup command")
	}
	for _, image := range []string{"ubuntu:24.04", "debian:trixie-slim"} {
		t.Run(image, func(t *testing.T) { testSetupOn(t, image) })
	}
}

func testSetupOn(t *testing.T, image string) {
	m := newTestManager(t)
	m.every, m.staleAfter = time.Second, 4*time.Second
	set := model.DefaultSettings()
	set.DindImage = "alpine:3.22" // what Probe runs; small to pull
	if err := m.st.Tx(func(tx *store.Tx) error { return tx.SaveSettings(set) }); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// The "server". Its Docker keeps its data on a volume, as nested Docker
	// cannot use overlayfs on overlayfs.
	name := randName("ci-plane-test-server-")
	dockerOut(t, "run", "-d", "--privileged", "--name", name, "-v", "/var/lib/docker", image, "sleep", "infinity")
	defer exec.Command("docker", "rm", "-f", "-v", name).Run()
	// Only for the container: systemd would do the cgroup delegation and
	// start sshd on a real server.
	dockerOut(t, "exec", name, "sh", "-c", `set -e
mkdir -p /sys/fs/cgroup/init
xargs -rn1 < /sys/fs/cgroup/cgroup.procs > /sys/fs/cgroup/init/cgroup.procs 2>/dev/null || :
sed -e 's/ / +/g' -e 's/^/+/' < /sys/fs/cgroup/cgroup.controllers > /sys/fs/cgroup/cgroup.subtree_control
apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq openssh-server >/dev/null
mkdir -p /run/sshd && /usr/sbin/sshd`)
	ip := strings.TrimSpace(dockerOut(t, "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", name))

	if _, err := m.Check(ctx, ip, 22, ""); err == nil || err.Error() != refusedKey {
		t.Fatalf("before setup: %v", err)
	}
	paste := func(cmd string) string {
		out, err := exec.Command("docker", "exec", name, "bash", "-c", cmd).CombinedOutput()
		if err != nil {
			t.Fatalf("pasting the command failed: %v\n%s", err, out)
		}
		return string(out)
	}
	begin := time.Now()
	out := paste(m.SetupCommand())
	t.Logf("setup took %v; last line: %s", time.Since(begin).Round(time.Second), lastLines(out, 1))
	if !strings.Contains(out, "this server is ready") {
		t.Fatalf("setup output: %s", out)
	}
	if out := paste(m.SetupCommand()); !strings.Contains(out, "this server is ready") || strings.Contains(out, "Installing Docker") {
		t.Fatalf("second run: %s", out)
	}
	if keys := dockerOut(t, "exec", name, "cat", "/home/ci-plane/.ssh/authorized_keys"); strings.Count(keys, "\n") != 1 || !strings.HasPrefix(keys, "restrict ") {
		t.Fatalf("authorized_keys: %q", keys)
	}

	f, err := m.Check(ctx, ip, 22, "")
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	t.Logf("facts: %+v", f)
	if f.Docker == "" || f.DiskMB == 0 || f.HostKey == "" || !strings.HasPrefix(f.HostKey, "ssh-ed25519 ") {
		t.Fatalf("facts %+v", f)
	}

	w := addWorker(t, m, model.Worker{Name: "fresh", Host: ip, Port: 22, User: "ci-plane", HostKey: f.HostKey, Enabled: true})
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go m.Run(rctx)
	waitFor(t, 20*time.Second, "live values", func() bool { st := m.Status(w.ID); return st.Connected && st.At > 0 })
	t.Logf("live: %+v", m.Status(w.ID))
	if err := m.Probe(ctx, w); err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if list, err := m.List(ctx, w); err != nil || len(list) != 0 {
		t.Fatalf("List: %v %v", list, err)
	}
	if err := m.Remove(ctx, w, "ci-plane-fresh-1"); err != nil {
		t.Fatalf("Remove of nothing: %v", err)
	}

	out = paste(m.RemoveCommand())
	t.Logf("remove: %s", lastLines(out, 1))
	if !strings.Contains(out, "Docker and its images stay installed") {
		t.Fatalf("remove output: %s", out)
	}
	waitFor(t, 20*time.Second, "disconnected", func() bool { return !m.Status(w.ID).Connected })
	t.Logf("after removal: %s", m.Status(w.ID).Error)
	if _, err := m.Check(ctx, ip, 22, ""); err == nil || err.Error() != refusedKey {
		t.Fatalf("after removal: %v", err)
	}
	if out := dockerOut(t, "exec", name, "sh", "-c", "docker ps -aq; docker volume ls -q --filter label=ci-plane.role; id ci-plane 2>&1 || :"); !strings.Contains(out, "no such user") || strings.Count(strings.TrimSpace(out), "\n") != 0 {
		t.Fatalf("left after RemoveCommand: %s", out)
	}
}

// A runner never gets a CPU limit. Where the worker allows it, both
// containers go into the slice of their job, inside the slice of all
// runners, whose CPU weight is the priority and whose memory limit holds all
// runners; the slice of the job has its minimum and its limit. Elsewhere a
// priority is only shares, and the memory of the size is the limit.
func TestStartScriptPriority(t *testing.T) {
	spec := engine.RunnerSpec{Name: "ci-plane-w-1", Image: "runner:1", DindImage: "docker:dind", MemMB: 4096, MemMaxMB: 9000, SliceMemMB: 12000}
	for prio, shares := range map[string]string{"": "", model.PriorityNormal: "", model.PriorityLow: " --cpu-shares 256", model.PriorityBackground: " --cpu-shares 2"} {
		spec.CPUPriority = prio
		s := startScript(spec)
		want := `if [ -n "$cgp" ]; then lim="--cgroup-parent $js` + shares + `"; else lim="` + strings.TrimSpace(shares+" --memory 4096m") + `"; fi`
		if strings.Contains(s, "--cpus") || !strings.Contains(s, want) {
			t.Fatalf("priority %q: flags missing or a CPU limit set:\n%s", prio, s)
		}
		if strings.Count(s, " $lim") != 2 {
			t.Fatalf("priority %q: both containers need the limits", prio)
		}
		if prio == "" {
			prio = model.PriorityNormal
		}
		if !strings.Contains(s, "prio='"+prio+"'") || !strings.Contains(s, "smax=12582912000") || !strings.Contains(s, "jmax=9437184000") ||
			!strings.Contains(s, "jlow=4294967296") || !strings.Contains(s, "set-property --runtime") {
			t.Fatalf("priority %s and the memory limit are not applied to the slice", prio)
		}
	}
	m := newTestManager(t)
	spec.JITConfig, spec.CPUPriority = "x", "realtime"
	if err := m.Start(context.Background(), model.Worker{ID: 1}, spec); err == nil || !strings.Contains(err.Error(), "CPU priority") {
		t.Fatalf("unknown priority: %v", err)
	}
}

func TestSmoothedCPU(t *testing.T) {
	at := func(sec int64, pct, avg float64) engine.WorkerStatus {
		return engine.WorkerStatus{Connected: true, At: sec * 1000, CPUPct: pct, CPUAvgPct: avg}
	}
	if got := smooth(engine.WorkerStatus{}, at(5, 80, 0)); got != 80 {
		t.Fatalf("first sample: %v", got)
	}
	// One idle sample of five seconds barely moves a busy average ...
	prev := at(5, 100, 100)
	got := smooth(prev, at(10, 0, 0))
	if got < 85 || got > 95 {
		t.Fatalf("one idle sample after a busy minute: %v", got)
	}
	// ... two idle minutes do.
	for s := int64(15); s <= 130; s += 5 {
		cur := at(s, 0, 0)
		cur.CPUAvgPct = smooth(prev, cur)
		prev = cur
	}
	if prev.CPUAvgPct > 10 {
		t.Fatalf("after two idle minutes: %v", prev.CPUAvgPct)
	}
	// After a gap the old average says nothing.
	if got := smooth(at(5, 100, 100), at(600, 20, 0)); got != 20 {
		t.Fatalf("after a gap: %v", got)
	}
	// The scheduler takes the higher of both, so load that just began counts at once.
	if st := at(10, 90, 10); st.BusyCPUs(10) != 9 {
		t.Fatalf("busy CPUs: %v", st.BusyCPUs(10))
	}
}

func TestUsageOfEachRunner(t *testing.T) {
	line := func(rest string) string { return "stats 0.52 12.5 2048 8192 30000 100000 8" + rest }
	if st, ok := parseStats(line(" uses 100.00 ciplanea1:5000000:300")); !ok || st.CPUs != 8 {
		t.Fatalf("line with uses: %+v %v", st, ok)
	}
	var u usage
	u = u.next(line(" uses 100.00 a1:5000000:300"))
	if u.uses == nil || len(u.uses) != 0 {
		t.Fatalf("first line: %+v", u.uses)
	}
	u = u.next(line(" uses 105.00 a1:15000000:900 b2:1000000:50"))
	if got := u.uses["a1"]; got.CPUs != 2 || got.CPUsAvg != 2 || got.MemMB != 900 || len(u.uses) != 1 {
		t.Fatalf("second line: %+v", u.uses)
	}
	u = u.next(line(" uses 110.00 a1:15000000:400 b2:6000000:60"))
	if got := u.uses["a1"]; got.CPUs != 0 || got.CPUsAvg < 1.5 || got.MemMB != 400 || got.MemPeakMB != 900 {
		t.Fatalf("third line: %+v", got)
	}
	// The whole server uses 1 of its 8 CPUs. On the first line no runner was
	// known yet, on the next two the runners explain all of it.
	if u.other < 0.7 || u.other > 0.85 {
		t.Fatalf("other: %v", u.other)
	}
	if got := u.uses["b2"].CPUs; got != 1 {
		t.Fatalf("second runner: %v", got)
	}
	// A runner that ends tells what the next will need, if it ran long enough.
	if len(u.past) != 0 {
		t.Fatalf("past: %+v", u.past)
	}
	u = u.next(line(" uses 150.00 a1:55000000:400"))
	u = u.next(line(" uses 155.00"))
	if len(u.past) != 1 || u.past[0].CPUsAvg != 1 || u.past[0].MemPeakMB != 900 {
		t.Fatalf("past: %+v", u.past)
	}
	// A server without slices does not know, which is not the same as nothing.
	if u = u.next(line("")); u.uses != nil {
		t.Fatalf("without slices: %+v", u.uses)
	}
}

// lines is a worker that sends the given live values and nothing else.
type lines []string

func (l lines) run(ctx context.Context, _ string, _ io.Reader, out, _ io.Writer) error {
	for _, s := range l {
		if _, err := io.WriteString(out, s+"\n"); err != nil {
			return err
		}
	}
	<-ctx.Done()
	return ctx.Err()
}
func (lines) lost() <-chan struct{} { return nil }
func (lines) close() error          { return nil }

func TestPastRunnersOutliveARestart(t *testing.T) {
	m := newTestManager(t)
	w := addWorker(t, m, model.Worker{Name: "a", Host: "h", Port: 22, User: "u", CPUs: 8, MemMB: 16000})
	run := func(m *Manager, l lines) engine.WorkerStatus {
		m.dial = func(context.Context, model.Worker) (transport, error) { return l, nil }
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { m.Run(ctx); close(done) }()
		defer func() { cancel(); <-done }()
		for i := 0; i < 200; i++ {
			if st := m.Status(w.ID); st.At != 0 && len(st.Past) > 0 {
				return st
			}
			time.Sleep(10 * time.Millisecond)
		}
		return m.Status(w.ID)
	}
	const head = "stats 0.52 12.5 2048 8192 30000 100000 8 uses "
	run(m, lines{head + "100.00 a1:0:300", head + "140.00 a1:80000000:700", head + "145.00"})
	again, err := New(m.st, m.box, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	st := run(again, lines{head + "200.00"})
	if len(st.Past) != 1 || st.Past[0].CPUsAvg != 2 || st.Past[0].MemPeakMB != 700 {
		t.Fatalf("after a restart: %+v", st.Past)
	}
}
