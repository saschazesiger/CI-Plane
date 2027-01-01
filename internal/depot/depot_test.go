package depot

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/saschazesiger/CI-Plane/internal/model"
	"github.com/saschazesiger/CI-Plane/internal/provider"
	"github.com/saschazesiger/CI-Plane/internal/secret"
	"github.com/saschazesiger/CI-Plane/internal/store"
)

const orgToken = "depot_org_0123456789abcdef"

// box is a sandbox on the simulated Depot.
type box struct {
	ID, Name, Status string
	ExitCode         int
	Error            string
	Create           map[string]any
	Files            map[string]string
	Commands         []map[string]any
	Logs             []string
	Timeout          any
	gets             int
}

// fake is Depot's API as far as CI-Plane uses it.
type fake struct {
	t  *testing.T
	mu sync.Mutex
	// boxes are the sandboxes, oldest first.
	boxes []*box
	// projects are the organisations of the projects.
	projects []string
	minutes  string
	// fail answers a method with an error instead: "code message", with
	// lost, after it was carried out.
	fail map[string]string
	lost map[string]bool
	dead bool // sandboxes fail to boot
	page int  // sandboxes a page
}

func (f *fake) find(id string) *box {
	for _, b := range f.boxes {
		if b.ID == id {
			return b
		}
	}
	return nil
}

func (b *box) view() map[string]any {
	v := map[string]any{"sandboxId": b.ID, "name": b.Name, "status": b.Status}
	if b.ExitCode != 0 {
		v["exitCode"] = b.ExitCode
	}
	if b.Error != "" {
		v["errorMessage"] = b.Error
	}
	return v
}

var httpStatus = map[string]int{"not_found": 404, "failed_precondition": 400, "unauthenticated": 401, "permission_denied": 403,
	"invalid_argument": 400, "unavailable": 503, "resource_exhausted": 429}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	method := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	streaming := r.Header.Get("Content-Type") == "application/connect+json"
	raw, _ := io.ReadAll(r.Body)
	var in []map[string]any
	if streaming {
		for len(raw) > 0 {
			n := binary.BigEndian.Uint32(raw[1:5])
			var m map[string]any
			_ = json.Unmarshal(raw[5:5+n], &m)
			in, raw = append(in, m), raw[5+n:]
		}
	} else {
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		in = append(in, m)
	}
	var messages []any
	answer := func(code, msg string) {
		if streaming {
			w.Header().Set("Content-Type", "application/connect+json")
			send := func(flag byte, v any) {
				b, _ := json.Marshal(v)
				_, _ = w.Write([]byte{flag})
				_ = binary.Write(w, binary.BigEndian, uint32(len(b)))
				_, _ = w.Write(b)
			}
			for _, m := range messages {
				send(0, m)
			}
			end := map[string]any{}
			if code != "" {
				end["error"] = map[string]string{"code": code, "message": msg}
			}
			send(2, end)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if code != "" {
			w.WriteHeader(httpStatus[code])
			_ = json.NewEncoder(w).Encode(map[string]string{"code": code, "message": msg})
			return
		}
		_ = json.NewEncoder(w).Encode(messages[0])
	}
	if r.Header.Get("Authorization") != "Bearer "+orgToken {
		answer("unauthenticated", "Invalid token")
		return
	}
	if bad, ok := f.fail[method]; ok && !f.lost[method] {
		code, msg, _ := strings.Cut(bad, " ")
		answer(code, msg)
		return
	}
	id := func(m map[string]any) string {
		s, _ := m["sandbox"].(map[string]any)
		v, _ := s["id"].(string)
		return v
	}
	code, msg := "", ""
	switch method {
	case "CreateSandbox":
		b := &box{ID: fmt.Sprintf("sb-%d", len(f.boxes)+1), Name: in[0]["name"].(string), Status: "SANDBOX_STATUS_CREATED", Create: in[0], Files: map[string]string{}}
		f.boxes = append(f.boxes, b)
		messages = []any{map[string]any{"sandbox": b.view()}}
	case "GetSandbox":
		b := f.find(in[0]["id"].(string))
		if b == nil {
			code, msg = "not_found", "no such sandbox"
			break
		}
		b.gets++
		switch {
		case b.Status != "SANDBOX_STATUS_CREATED" && b.Status != "SANDBOX_STATUS_STARTING":
		case f.dead:
			b.Status, b.Error = "SANDBOX_STATUS_FAILED", "no capacity."
		case b.gets == 1:
			b.Status = "SANDBOX_STATUS_STARTING"
		default:
			b.Status = "SANDBOX_STATUS_RUNNING"
		}
		messages = []any{map[string]any{"sandbox": b.view()}}
	case "ListSandboxes":
		var all []any
		for _, b := range f.boxes {
			// Those that ended are not listed, whatever the filter.
			if !(sandbox{Status: b.Status}).ended() {
				all = append([]any{b.view()}, all...)
			}
		}
		from := 0
		if tok, _ := in[0]["pageToken"].(string); tok != "" {
			_, _ = fmt.Sscan(tok, &from)
		}
		to := min(from+max(f.page, 1), len(all))
		out := map[string]any{"sandboxes": all[from:to]}
		if to < len(all) {
			out["nextPageToken"] = fmt.Sprint(to)
		}
		messages = []any{out}
	case "KillSandbox":
		b := f.find(id(in[0]))
		switch {
		case b == nil:
			code, msg = "not_found", "no such sandbox"
		case strings.HasSuffix(b.Status, "ED"): // FINISHED, CANCELLED, FAILED; also CREATED, which can be killed
			if b.Status != "SANDBOX_STATUS_CREATED" {
				code, msg = "failed_precondition", "already stopped"
				break
			}
			fallthrough
		default:
			b.Status = "SANDBOX_STATUS_CANCELLED"
			messages = []any{map[string]any{"sandbox": b.view()}}
		}
	case "SetSandboxTimeout":
		b := f.find(id(in[0]))
		b.Timeout = in[0]["timeoutMinutes"]
		messages = []any{map[string]any{"sandbox": b.view()}}
	case "TailSandboxLogs":
		b := f.find(id(in[0]))
		if c := in[0]["commandId"]; c != "c1" && c != "" {
			f.t.Errorf("logs of %v", in[0])
		}
		for _, line := range b.Logs {
			messages = append(messages, map[string]any{"message": line, "source": "stdout"})
		}
	case "ReadFile":
		b := f.find(id(in[0]))
		data, ok := b.Files[in[0]["path"].(string)]
		if !ok {
			code, msg = "not_found", "ENOENT"
			break
		}
		messages = []any{map[string]any{"data": []byte(data)}}
	case "RunCommand":
		b := f.find(id(in[0]))
		b.Commands = append(b.Commands, in[0])
		b.Files[resultPath] = "running\n"
		messages = []any{map[string]any{"started": map[string]string{"cmdId": "c1"}}}
	case "GetCurrentPeriodUsage":
		messages = []any{map[string]any{"periodStart": "2026-12-05T00:00:00Z", "periodEnd": "2027-01-05T00:00:00Z", "sandboxMinutes": f.minutes}}
	case "ListProjects":
		list := []any{}
		for _, org := range f.projects {
			list = append(list, map[string]string{"projectId": "p", "organizationId": org, "name": "default"})
		}
		messages = []any{map[string]any{"projects": list}}
	default:
		f.t.Errorf("unexpected method %s", r.URL.Path)
	}
	if bad, ok := f.fail[method]; ok && f.lost[method] {
		code, msg, _ = strings.Cut(bad, " ")
	}
	answer(code, msg)
}

type rig struct {
	*Service
	t    *testing.T
	fake *fake
	pool model.Pool
	w    model.Worker
	now  time.Time
}

func newRig(t *testing.T) *rig {
	t.Helper()
	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	st.CheckNesting()
	t.Cleanup(func() { st.Close() })
	bx, _ := secret.New(make([]byte, 32))
	f := &fake{t: t, projects: []string{"o1", "o1"}, fail: map[string]string{}, lost: map[string]bool{}, page: 2, minutes: "0"}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	r := &rig{Service: New(st, bx, t.Logf), t: t, fake: f, now: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)}
	r.Service.APIURL, r.Service.poll, r.Service.now = srv.URL, time.Millisecond, func() time.Time { return r.now }
	r.Service.Script = func(spec provider.RunnerSpec) string { return "start " + spec.Name + " " + spec.Image }
	if err := st.Tx(func(tx *store.Tx) error {
		if err := bx.Put(tx, provider.TokenName(1), []byte(orgToken)); err != nil {
			return err
		}
		r.pool, err = tx.AddPool(model.Pool{Name: "Depot", Kind: Kind, Tier: 1, Max: 5, Standard: "2x8", Large: "4x16-arm", ConnectionID: 1, Plan: "startup"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	r.w = model.Worker{ID: r.pool.WorkerID()}
	return r
}

func (r *rig) spec(name, machine string) provider.RunnerSpec {
	return provider.RunnerSpec{Name: name, JITConfig: "jit-of-" + name, Image: "runner:1", DindImage: "dind:1", Machine: machine, Pool: r.pool.ID}
}

func (r *rig) list() map[string]provider.Container {
	r.t.Helper()
	list, err := r.List(r.t.Context(), r.w)
	if err != nil {
		r.t.Fatal(err)
	}
	out := map[string]provider.Container{}
	for _, c := range list {
		out[c.Runner] = c
	}
	return out
}

func (r *rig) alive() int {
	r.fake.mu.Lock()
	defer r.fake.mu.Unlock()
	n := 0
	for _, b := range r.fake.boxes {
		if !(sandbox{Status: b.Status}).ended() {
			n++
		}
	}
	return n
}

func TestRunnerInASandbox(t *testing.T) {
	r := newRig(t)
	if err := r.Start(t.Context(), r.w, r.spec("ci-plane-x-1", "4x16-arm")); err != nil {
		t.Fatal(err)
	}
	b := r.fake.boxes[0]
	res, _ := b.Create["resources"].(map[string]any)
	if b.Name != "ci-plane-x-1" || res["vcpus"] != 4.0 || res["memoryMb"] != 16384.0 || b.Create["architecture"] != "ARCHITECTURE_ARM64" ||
		b.Create["timeoutMinutes"] != 15.0 || b.Timeout != 1440.0 || b.Create["disableTailnet"] != true || b.Create["disableDepotCache"] != true {
		t.Fatalf("created: %v", b.Create)
	}
	if len(b.Commands) != 1 || b.Commands[0]["sudo"] != true || b.Commands[0]["detached"] != true {
		t.Fatalf("commands: %v", b.Commands)
	}
	args, _ := json.Marshal(b.Commands[0]["args"])
	if !strings.Contains(string(args), "start ci-plane-x-1 runner:1") || strings.Contains(string(args), "jit-of-") {
		t.Fatalf("command: %s", args)
	}
	if env := b.Commands[0]["env"].(map[string]any); env[configEnv] != "jit-of-ci-plane-x-1" {
		t.Fatalf("environment: %v", env)
	}
	// What is stored does not hold the configuration.
	_ = r.st.View(func(tx *store.Tx) error {
		v, err := tx.Get(pendingName("ci-plane-x-1"))
		if err != nil || strings.Contains(string(v), "jit") {
			t.Errorf("stored: %s %v", v, err)
		}
		return nil
	})

	if c := r.list()["ci-plane-x-1"]; !c.Running {
		t.Fatalf("running: %+v", c)
	}
	// The runner ended, its sandbox not yet.
	b.Files[resultPath] = "3\n"
	b.Logs = []string{"it broke", "The runner ci-plane-x-1 ended with code 3"}
	if c := r.list()["ci-plane-x-1"]; c.Running || c.ExitCode != 3 || c.Why != "it broke" {
		t.Fatalf("ended: %+v", c)
	}
	// Removing ends the sandbox; again is fine.
	for range 2 {
		if err := r.Remove(t.Context(), r.w, "ci-plane-x-1"); err != nil {
			t.Fatal(err)
		}
	}
	if r.alive() != 0 || len(r.list()) != 0 {
		t.Fatalf("left: %d sandboxes, %v", r.alive(), r.list())
	}
}

// A sandbox that has ended is not listed. One that powers itself off counts
// as failed on Depot: how its runner ended stands in the logs.
func TestSandboxThatEnded(t *testing.T) {
	r := newRig(t)
	line := "The runner ci-plane-x-%d ended with code %d"
	for i, c := range []struct {
		status string
		logs   []string
		want   int
		why    string
	}{
		{statusFailed, []string{"The runner ci-plane-x-0 started.", fmt.Sprintf(line, 0, 0)}, 0, ""},
		{statusFailed, []string{fmt.Sprintf(line, 1, 0), "no such image", "", fmt.Sprintf(line, 1, 7)}, 7, "no such image"},
		{statusCancelled, []string{"The runner ci-plane-x-2 started."}, 1, ""},
		{statusFailed, nil, 1, ""},
	} {
		name := fmt.Sprintf("ci-plane-x-%d", i)
		if err := r.Start(t.Context(), r.w, r.spec(name, "2x8")); err != nil {
			t.Fatal(err)
		}
		r.fake.boxes[i].Status, r.fake.boxes[i].Logs = c.status, c.logs
		for _, method := range []string{"GetSandbox", "TailSandboxLogs"} {
			r.fake.fail[method] = "unavailable later"
			if got := r.list()[name]; !got.Running {
				t.Errorf("judged although %s fails: %+v", method, got)
			}
			delete(r.fake.fail, method)
		}
		if got := r.list()[name]; got.Running || got.ExitCode != c.want || got.Why != c.why {
			t.Errorf("%s %q: %+v", c.status, c.logs, got)
		}
		// Ending one that has ended is fine.
		if err := r.Remove(t.Context(), r.w, name); err != nil {
			t.Errorf("remove: %v", err)
		}
	}
}

// A sandbox Depot does not list counts as running for a moment, then as
// gone; runners are found over several pages.
func TestSandboxThatIsNotListed(t *testing.T) {
	r := newRig(t)
	for i := range 5 {
		if err := r.Start(t.Context(), r.w, r.spec(fmt.Sprintf("ci-plane-x-%d", i), "2x8")); err != nil {
			t.Fatal(err)
		}
	}
	for name, c := range r.list() {
		if !c.Running {
			t.Errorf("%s: %+v", name, c)
		}
	}
	r.fake.boxes = r.fake.boxes[1:]
	if c := r.list()["ci-plane-x-0"]; !c.Running {
		t.Fatalf("just created: %+v", c)
	}
	r.now = r.now.Add(3 * time.Minute)
	if c := r.list()["ci-plane-x-0"]; c.Running || c.ExitCode == 0 {
		t.Fatalf("gone: %+v", c)
	}
	if c := r.list()["ci-plane-x-1"]; !c.Running {
		t.Fatalf("still there: %+v", c)
	}
}

func TestDepotDownJudgesNothing(t *testing.T) {
	r := newRig(t)
	if err := r.Start(t.Context(), r.w, r.spec("ci-plane-x-1", "2x8")); err != nil {
		t.Fatal(err)
	}
	r.now = r.now.Add(time.Hour)
	r.fake.fail["ListSandboxes"] = "unavailable down"
	if c := r.list()["ci-plane-x-1"]; !c.Running {
		t.Fatalf("listing fails: %+v", c)
	}
	delete(r.fake.fail, "ListSandboxes")
	r.fake.fail["ReadFile"] = "unavailable down"
	if c := r.list()["ci-plane-x-1"]; !c.Running {
		t.Fatalf("reading fails: %+v", c)
	}
	r.fake.fail["KillSandbox"] = "unavailable down"
	if err := r.Remove(t.Context(), r.w, "ci-plane-x-1"); !errors.Is(err, provider.ErrPassing) {
		t.Fatalf("remove: %v", err)
	}
	if len(r.list()) != 1 {
		t.Fatal("forgotten although its sandbox runs")
	}
	delete(r.fake.fail, "KillSandbox")
	if err := r.Remove(t.Context(), r.w, "ci-plane-x-1"); err != nil || r.alive() != 0 {
		t.Fatalf("remove: %v, %d left", err, r.alive())
	}
}

// Whatever step of a start fails, no sandbox is left running, and the error
// says whether the pool is to blame.
func TestFailedStartLeavesNothing(t *testing.T) {
	for _, c := range []struct {
		method, fail string
		lost         bool
		passing      bool
		want         string
	}{
		{"CreateSandbox", "unavailable try again", false, true, "created no sandbox"},
		{"CreateSandbox", "unavailable answer lost", true, true, "created no sandbox"},
		{"CreateSandbox", "permission_denied no", false, false, "enter a new API token"},
		{"CreateSandbox", "invalid_argument memory too large", false, false, "memory too large"},
		{"GetSandbox", "unavailable x", false, true, "could not be asked"},
		{"SetSandboxTimeout", "unavailable x", false, true, "as long as a job may take"},
		{"RunCommand", "unavailable x", true, true, "could not be started"},
	} {
		r := newRig(t)
		r.fake.fail[c.method], r.fake.lost[c.method] = c.fail, c.lost
		err := r.Start(t.Context(), r.w, r.spec("ci-plane-x-1", "2x8"))
		if err == nil || errors.Is(err, provider.ErrPassing) != c.passing || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s %q: %v (passing %v)", c.method, c.fail, err, errors.Is(err, provider.ErrPassing))
		}
		if c.method == "CreateSandbox" && c.passing && !c.lost {
			// Nothing is there, but it could still appear: not forgotten
			// before that is out of the question.
			if x, ok := r.list()["ci-plane-x-1"]; !ok || x.Running {
				t.Errorf("%q: forgotten too early", c.fail)
			}
			if err := r.Remove(t.Context(), r.w, "ci-plane-x-1"); !errors.Is(err, provider.ErrPassing) {
				t.Errorf("%q: removed too early: %v", c.fail, err)
			}
			r.now = r.now.Add(3 * time.Minute)
			if err := r.Remove(t.Context(), r.w, "ci-plane-x-1"); err != nil {
				t.Errorf("%q: %v", c.fail, err)
			}
		}
		if r.alive() != 0 || len(r.list()) != 0 {
			t.Errorf("%s %q: %d sandboxes left, %v", c.method, c.fail, r.alive(), r.list())
		}
	}
	r := newRig(t)
	r.fake.dead = true
	if err := r.Start(t.Context(), r.w, r.spec("ci-plane-x-1", "2x8")); err == nil || errors.Is(err, provider.ErrPassing) || !strings.Contains(err.Error(), "no capacity") {
		t.Errorf("failed boot: %v", err)
	}
	if err := r.Start(t.Context(), r.w, r.spec("ci-plane-x-1", "large")); err == nil || !strings.Contains(err.Error(), "2x8") {
		t.Errorf("machine: %v", err)
	}
}

// CI-Plane went away in the middle of a start: the runner does not count as
// running, and starting it again ends what was left, also when only the
// name of the sandbox is known.
func TestInterruptedStart(t *testing.T) {
	for _, known := range []bool{true, false} {
		r := newRig(t)
		name := "ci-plane-x-1"
		r.fake.boxes = append(r.fake.boxes, &box{ID: "old", Name: name, Status: statusRunning, Files: map[string]string{}},
			&box{ID: "other", Name: "somebody", Status: statusRunning, Files: map[string]string{}})
		p := pending{At: r.now.UnixMilli(), ConnectionID: 1}
		if known {
			p.SandboxID = "old"
		}
		if err := r.savePending(name, p); err != nil {
			t.Fatal(err)
		}
		if c, ok := r.list()[name]; !ok || c.Running {
			t.Fatalf("interrupted: %+v %v", c, ok)
		}
		if err := r.Start(t.Context(), r.w, r.spec(name, "2x8")); err != nil {
			t.Fatal(err)
		}
		if r.fake.find("old").Status != statusCancelled || r.fake.find("other").Status != statusRunning || r.alive() != 2 {
			t.Fatalf("known %v: %d alive", known, r.alive())
		}
		if c := r.list()[name]; !c.Running {
			t.Fatalf("started again: %+v", c)
		}
	}
}

// The answer to the creation is lost and the sandbox appears only after
// CI-Plane has looked for it: it is found and ended later.
func TestSandboxThatAppearsLate(t *testing.T) {
	r := newRig(t)
	r.fake.fail["CreateSandbox"] = "unavailable timeout"
	if err := r.Start(t.Context(), r.w, r.spec("ci-plane-x-1", "2x8")); err == nil {
		t.Fatal("no error")
	}
	r.fake.boxes = append(r.fake.boxes, &box{ID: "late", Name: "ci-plane-x-1", Status: statusRunning, Files: map[string]string{}})
	if err := r.Remove(t.Context(), r.w, "ci-plane-x-1"); err != nil || r.alive() != 0 || len(r.list()) != 0 {
		t.Fatalf("%v, %d left", err, r.alive())
	}
}

// CI-Plane went away right when it started the script: whether the runner
// runs shows in the sandbox, so that a job in it is not ended.
func TestInterruptedLaunch(t *testing.T) {
	r := newRig(t)
	name := "ci-plane-x-1"
	b := &box{ID: "b", Name: name, Status: statusRunning, Files: map[string]string{}}
	r.fake.boxes = []*box{b}
	if err := r.savePending(name, pending{At: r.now.UnixMilli(), ConnectionID: 1, SandboxID: "b", Launching: true}); err != nil {
		t.Fatal(err)
	}
	if c := r.list()[name]; c.Running {
		t.Fatal("the script never ran")
	}
	b.Files[resultPath] = resultRuns // what the script does first
	if c := r.list()[name]; !c.Running {
		t.Fatal("the runner runs")
	}
	b.Files[resultPath] = "0"
	if c := r.list()[name]; c.Running || c.ExitCode != 0 {
		t.Fatalf("ended: %+v", c)
	}
}

func TestRemoveWithoutTheOrganisation(t *testing.T) {
	r := newRig(t)
	if err := r.Start(t.Context(), r.w, r.spec("ci-plane-x-1", "2x8")); err != nil {
		t.Fatal(err)
	}
	_ = r.st.Tx(func(tx *store.Tx) error { return r.box.Drop(tx, provider.TokenName(1)) })
	if c := r.list()["ci-plane-x-1"]; !c.Running {
		t.Fatalf("without a token: %+v", c)
	}
	if err := r.Remove(t.Context(), r.w, "ci-plane-x-1"); err != nil || len(r.list()) != 0 {
		t.Fatalf("remove: %v", err)
	}
	if got := r.Check(t.Context(), r.pool); len(got.Problems) != 1 || !strings.HasPrefix(got.Problems[0], "The connection of the pool is missing") {
		t.Fatalf("check: %q", got.Problems)
	}
}

func TestConnect(t *testing.T) {
	r := newRig(t)
	org, err := r.Connect(t.Context(), orgToken)
	if err != nil || org.ExternalID != "o1" {
		t.Fatalf("%+v %v", org, err)
	}
	for token, want := range map[string]string{
		"depot_project_0123456789": "token of a project",
		"depot_org_wrong":          "does not accept this token",
	} {
		_, err := r.Connect(t.Context(), token)
		var fe provider.FieldError
		if !errors.As(err, &fe) || fe.Field != provider.FieldToken || !strings.Contains(fe.Message, want) {
			t.Errorf("%s: %v", token, err)
		}
	}
	// Without a project Depot does not say whose token it is, but the pools
	// that use it go on.
	r.fake.projects = nil
	if _, err := r.Connect(t.Context(), orgToken); err == nil || !strings.Contains(err.Error(), "once it has a project") {
		t.Errorf("no project: %v", err)
	}
	if got := r.Check(t.Context(), r.pool); len(got.Problems) != 0 {
		t.Errorf("check without a project: %q", got.Problems)
	}
	r.fake.projects = []string{"o1"}
	r.fake.fail["GetCurrentPeriodUsage"] = "permission_denied reader"
	if _, err := r.Connect(t.Context(), orgToken); err == nil || !strings.Contains(err.Error(), "read the usage") {
		t.Errorf("no usage: %v", err)
	}
	r.fake.fail["GetCurrentPeriodUsage"] = "unavailable later"
	var fe provider.FieldError
	if _, err := r.Connect(t.Context(), orgToken); err == nil || errors.As(err, &fe) {
		t.Errorf("Depot down blames the token: %v", err)
	}
	r.fake.fail = map[string]string{}
	if got := r.Check(t.Context(), r.pool); len(got.Problems) != 0 {
		t.Errorf("check: %q", got.Problems)
	}
}

func TestUsage(t *testing.T) {
	r := newRig(t)
	r.fake.minutes = "1234"
	u, err := r.Usage(t.Context(), r.pool, 2026, time.December)
	if err != nil || u.Month != "2026-12" || u.IncludedMin != 20000 || u.IncludedUsedMin != 1234 || u.Plan != "startup" ||
		u.PeriodEnd != time.Date(2027, 1, 5, 0, 0, 0, 0, time.UTC).UnixMilli() {
		t.Fatalf("%+v %v", u, err)
	}
	r.fake.fail["GetCurrentPeriodUsage"] = "unavailable later"
	if _, err := r.Usage(t.Context(), r.pool, 2026, time.December); err == nil {
		t.Fatal("no error")
	}
}

// The script in the sandbox must not name the configuration in a command
// line, and must end the sandbox whatever happened.
func TestRunScript(t *testing.T) {
	lines := strings.Split(strings.TrimSpace(runScript), "\n")
	if !strings.HasPrefix(lines[len(lines)-1], "poweroff") || !slices.Contains(lines, "run") {
		t.Fatalf("end of the script: %q", lines[len(lines)-1])
	}
	if strings.Contains(runScript, `env -i`) && !strings.Contains(runScript, `printf '%s\n' "$jit" | env -i`) {
		t.Fatal("the configuration does not go through the input")
	}
}

func TestParseMachine(t *testing.T) {
	for s, want := range map[string]machine{
		"2x4": {CPUs: 2, MemGB: 4}, "4x16": {CPUs: 4, MemGB: 16}, "64x256": {CPUs: 64, MemGB: 256}, "8x32-arm": {CPUs: 8, MemGB: 32, ARM: true},
	} {
		if got, ok := parseMachine(s); !ok || got != want {
			t.Errorf("%s: %+v %v", s, got, ok)
		}
	}
	for _, s := range []string{"", "large", "1x4", "3x8", "66x64", "2x9", "2x2", "4x", "x16", "4x16-x86", "-arm", "ubuntu-latest"} {
		if got, ok := parseMachine(s); ok {
			t.Errorf("%q is taken as %+v", s, got)
		}
	}
}

// Pools of one organisation share the minutes of its plan: what the runners
// of one used since the last reading counts for the other too.
func TestPoolsOfOneOrganisationShareItsMinutes(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC).UnixMilli()
	pool := func(id, connection, used int64) model.Pool {
		return model.Pool{ID: id, Name: "Depot", Kind: Kind, Standard: "2x8", Large: "4x16", ConnectionID: connection, Plan: "startup", Month: "2026-12", UsedSec: used,
			Usage: model.PoolUsage{Month: "2026-12", At: now - 60_000, IncludedUsedMin: 19980}}
	}
	a, b, other := pool(1, 1, 0), pool(2, 1, 300), pool(3, 2, 6000)
	runners := []model.Runner{{WorkerID: b.WorkerID(), State: model.RunnerBusy, Size: model.SizeStandard, OnlineAt: now - 6*60_000}}
	count := func(now int64) provider.Count {
		return Count(provider.Counting{Pool: a, Pools: []model.Pool{a, b, other}, Runners: runners, Now: now})
	}
	// 5 ended minutes at 4 CPUs are 10 of the plan, and 6 run on 2 CPUs.
	if got := count(now); got.Included != 19996 || got.IncludedMin != 20000 || !got.Priced || got.USD != 0 || got.Minutes != 0 {
		t.Fatalf("used: %+v", got)
	}
	// Beyond the plan it costs, for the whole organisation.
	if got := count(now + 504*60_000); got.Included != 20500 || got.USD != 3 || got.Billed != 3 {
		t.Fatalf("beyond the plan: %+v", got)
	}
	// What the reading had already counted is not counted again.
	b.Usage.OwnSec = 300
	if got := count(now); got.Included != 19986 {
		t.Fatalf("used after the reading: %+v", got)
	}
	// The other pool was read later: its reading holds.
	b.Usage.At, b.Usage.IncludedUsedMin = now, 19990
	if got := count(now); got.Included != 19996 {
		t.Fatalf("newer reading: %+v", got)
	}
	// A pool without a reading adds what runs, not what may be counted.
	b.Usage = model.PoolUsage{}
	if got := count(now); got.Included != 19986 {
		t.Fatalf("without a reading: %+v", got)
	}
	// The minutes of a contract are not known, so nothing has a price.
	a.Plan = "business"
	if got := count(now); got.Priced || got.IncludedMin != 0 || got.Included == 0 {
		t.Fatalf("contract: %+v", got)
	}
}
