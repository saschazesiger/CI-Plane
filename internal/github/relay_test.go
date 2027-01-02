package github

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/saschazesiger/CI-Plane/internal/api"
	"github.com/saschazesiger/CI-Plane/internal/model"
	"github.com/saschazesiger/CI-Plane/internal/provider"
	"github.com/saschazesiger/CI-Plane/internal/store"
)

// relayFake is a repository with the relay workflow on GitHub and the issuer of Actions
// tokens; everything else goes to the fake GitHub of the env.
type relayFake struct {
	t   *testing.T
	srv *httptest.Server
	key *rsa.PrivateKey

	mu           sync.Mutex
	nextRun      int64
	runs         []*relayRun // newest last
	dispatches   []map[string]any
	cancels      int
	machines     map[int64]string // what a run really runs on, if not what was asked for
	noWorkflow   bool
	canWrite     bool   // the app may write contents and workflows
	circleConfig string // .circleci/config.yml in the repository
	written      []map[string]any
	readOnly     bool
	disabled     bool
	failDispatch int
	dispatchAuth []string          // Authorization of each dispatch
	tokenInst    map[string]string // installation token -> installation id it was issued for
}

func newRelayFake(t *testing.T, e *env) *relayFake {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f := &relayFake{t: t, key: k, nextRun: 9000, machines: map[int64]string{}, tokenInst: map[string]string{}}
	target, _ := url.Parse(e.gh.srv.URL)
	proxy := httputil.NewSingleHostReverseProxy(target)
	// The tokens of the fake GitHub do not say whose they are: note which
	// installation each was issued for, to tell which app dispatched.
	proxy.ModifyResponse = func(resp *http.Response) error {
		inst, ok := strings.CutPrefix(resp.Request.URL.Path, "/app/installations/")
		if !ok || !strings.HasSuffix(inst, "/access_tokens") || resp.StatusCode != http.StatusCreated {
			return nil
		}
		b, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return err
		}
		resp.Body = io.NopCloser(bytes.NewReader(b))
		var out struct {
			Token string `json:"token"`
		}
		_ = json.Unmarshal(b, &out)
		f.mu.Lock()
		f.tokenInst[out.Token] = strings.TrimSuffix(inst, "/access_tokens")
		f.mu.Unlock()
		return nil
	}
	const repo = "/repos/acme/relay"
	const wf = repo + "/actions/workflows/ci-plane-relay.yml"
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		p := r.URL.Path
		switch {
		case p == "/.well-known/jwks":
			n := base64.RawURLEncoding.EncodeToString(k.PublicKey.N.Bytes())
			eb := base64.RawURLEncoding.EncodeToString(big.NewInt(int64(k.PublicKey.E)).Bytes())
			json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{"kty": "RSA", "kid": "k1", "n": n, "e": eb, "alg": "RS256"}}})
		case p == repo+"/installation" && r.Method == "GET":
			perm := "write"
			if f.readOnly {
				perm = "read"
			}
			perms := map[string]string{"actions": perm, "metadata": "read"}
			if f.canWrite {
				perms["contents"], perms["workflows"] = "write", "write"
			}
			json.NewEncoder(w).Encode(map[string]any{"id": 77, "permissions": perms})
		case p == repo+"/contents/.github/workflows/ci-plane-relay.yml" && r.Method == "GET":
			apiErr(w, 404, "Not Found")
		case p == repo+"/contents/.circleci/config.yml" && r.Method == "GET":
			if f.circleConfig == "" {
				apiErr(w, 404, "Not Found")
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"sha": "old", "content": base64.StdEncoding.EncodeToString([]byte(f.circleConfig))})
		case p == repo+"/contents/.circleci/config.yml" && r.Method == "PUT":
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			f.written = append(f.written, body)
			w.WriteHeader(201)
			json.NewEncoder(w).Encode(map[string]any{"content": map[string]any{"sha": "new"}})
		case p == repo+"/contents/.github/workflows/ci-plane-relay.yml" && r.Method == "PUT":
			if !f.canWrite {
				apiErr(w, 403, "Resource not accessible by integration")
				return
			}
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			f.written = append(f.written, body)
			f.noWorkflow = false
			w.WriteHeader(201)
			json.NewEncoder(w).Encode(map[string]any{"content": map[string]any{"sha": "abc"}})
		case p == wf+"/dispatches" && r.Method == "POST" && f.readOnly:
			apiErr(w, 403, "Resource not accessible by integration")
		case p == repo && r.Method == "GET":
			json.NewEncoder(w).Encode(map[string]any{"default_branch": "main"})
		case p == wf && r.Method == "GET":
			if f.noWorkflow {
				apiErr(w, 404, "Not Found")
				return
			}
			state := "active"
			if f.disabled {
				state = "disabled_manually"
			}
			json.NewEncoder(w).Encode(map[string]any{"state": state, "path": ".github/workflows/ci-plane-relay.yml"})
		case p == wf+"/dispatches" && r.Method == "POST":
			if f.noWorkflow {
				apiErr(w, 404, "Not Found")
				return
			}
			if f.failDispatch > 0 {
				f.failDispatch--
				apiErr(w, 422, "Workflow does not have 'workflow_dispatch' trigger")
				return
			}
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			f.dispatches = append(f.dispatches, body)
			f.dispatchAuth = append(f.dispatchAuth, r.Header.Get("Authorization"))
			inputs, _ := body["inputs"].(map[string]any)
			f.nextRun++
			f.runs = append(f.runs, &relayRun{ID: f.nextRun, Title: fmt.Sprint(inputs["runner"]), Status: "queued", CreatedAt: e.clock().UTC().Format(time.RFC3339)})
			w.WriteHeader(204)
		case p == wf+"/runs" && r.Method == "GET":
			if f.noWorkflow {
				apiErr(w, 404, "Not Found")
				return
			}
			out := []relayRun{}
			for i := len(f.runs) - 1; i >= 0; i-- {
				out = append(out, *f.runs[i])
			}
			json.NewEncoder(w).Encode(map[string]any{"total_count": len(out), "workflow_runs": out})
		case strings.HasPrefix(p, repo+"/actions/runs/") && strings.HasSuffix(p, "/jobs"):
			id, _ := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(p, repo+"/actions/runs/"), "/jobs"), 10, 64)
			machine := f.machines[id]
			if machine == "" {
				machine = "ubuntu-latest"
			}
			json.NewEncoder(w).Encode(map[string]any{"total_count": 1, "jobs": []map[string]any{{"labels": []string{machine}}}})
		case strings.HasPrefix(p, repo+"/actions/runs/"):
			rest := strings.TrimPrefix(p, repo+"/actions/runs/")
			id, _ := strconv.ParseInt(strings.TrimSuffix(rest, "/cancel"), 10, 64)
			for _, run := range f.runs {
				if run.ID != id {
					continue
				}
				if strings.HasSuffix(rest, "/cancel") {
					if run.Status == "completed" {
						apiErr(w, 409, "Cannot cancel a workflow run that is completed.")
						return
					}
					run.Status, run.Conclusion = "completed", "cancelled"
					f.cancels++
					w.WriteHeader(202)
					return
				}
				json.NewEncoder(w).Encode(run)
				return
			}
			apiErr(w, 404, "Not Found")
		default:
			f.mu.Unlock()
			proxy.ServeHTTP(w, r)
			f.mu.Lock()
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

// token mints an Actions OIDC token for a run of the relay workflow.
func (f *relayFake) token(change func(map[string]any)) string {
	now := time.Now().Unix()
	claims := map[string]any{
		"iss": f.srv.URL, "aud": "https://ci.example", "exp": now + 300, "nbf": now - 5, "iat": now - 5,
		"repository": "acme/relay", "repository_id": "555", "run_id": "9001", "run_attempt": "1",
		"workflow_ref": "acme/relay/.github/workflows/ci-plane-relay.yml@refs/heads/main", "event_name": "workflow_dispatch",
		"actor":            "ci-plane-acme[bot]",
		"job_workflow_ref": relayRunnerRefs[0], "runner_environment": "github-hosted",
	}
	if change != nil {
		change(claims)
	}
	return f.sign(map[string]any{"alg": "RS256", "kid": "k1", "typ": "JWT"}, claims, f.key)
}

func (f *relayFake) sign(head, claims map[string]any, k *rsa.PrivateKey) string {
	h, _ := json.Marshal(head)
	c, _ := json.Marshal(claims)
	in := base64.RawURLEncoding.EncodeToString(h) + "." + base64.RawURLEncoding.EncodeToString(c)
	sum := sha256.Sum256([]byte(in))
	sig, err := rsa.SignPKCS1v15(rand.Reader, k, crypto.SHA256, sum[:])
	if err != nil {
		f.t.Fatal(err)
	}
	return in + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func (f *relayFake) run(id int64) *relayRun {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.runs {
		if r.ID == id {
			return r
		}
	}
	return nil
}

// dispatchedBy is the installation whose token started dispatch i.
func (f *relayFake) dispatchedBy(i int) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if i >= len(f.dispatchAuth) {
		return ""
	}
	return f.tokenInst[strings.TrimPrefix(f.dispatchAuth[i], "Bearer ")]
}

type relayEnv struct {
	*env
	fake  *relayFake
	relay *Relay
	url   string
}

// pool adds a pool in acme/relay that the app of an account starts, and
// returns its id.
func (re *relayEnv) pool(kind string, account int64) int64 {
	var p model.Pool
	must(re.t, re.st.Tx(func(tx *store.Tx) error {
		var err error
		p, err = tx.AddPool(model.Pool{Name: fmt.Sprint("Pool ", time.Now().UnixNano()), Kind: kind, AccountID: account, Repo: "acme/relay", Enabled: true, Max: 5, Standard: "ubuntu-latest"})
		return err
	}))
	return p.ID
}

func newRelayEnv(t *testing.T, private bool) *relayEnv {
	e := newEnv(t)
	e.addRunnerApp(1, "acme", "ci-plane-acme", 77, model.Repo{ID: 555, FullName: "acme/relay", Private: private})
	f := newRelayFake(t, e)
	e.s.APIURL = f.srv.URL
	re := &relayEnv{env: e, fake: f, url: "https://ci.example"}
	re.relay = NewRelay(e.s, func() string { return re.url })
	re.relay.oidc = newOIDCVerifier(f.srv.URL, http.DefaultClient, time.Now)
	return re
}

// collect asks for a runner like the relay workflow does.
func (re *relayEnv) collect(token string) (int, map[string]string) {
	req := httptest.NewRequest("POST", "/webhook/relay", nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	re.relay.ServeHTTP(rec, req)
	out := map[string]string{}
	body, _ := io.ReadAll(rec.Body)
	_ = json.Unmarshal(body, &out)
	return rec.Code, out
}

func TestRelayWriteFile(t *testing.T) {
	re := newRelayEnv(t, true)
	ours := func(old string) bool { return strings.HasPrefix(old, "# CI-Plane") }
	err := re.relay.WriteFile(ctx, 1, "acme/relay", ".circleci/config.yml", "# CI-Plane config\n", "CI-Plane's config", ours)
	if !errors.Is(err, errMayNotWrite) || !strings.Contains(err.Error(), "github.com/organizations/acme/settings/apps/ci-plane-acme/permissions") {
		t.Fatalf("may not write: %v", err)
	}
	re.fake.canWrite = true
	if err := re.relay.WriteFile(ctx, 1, "acme/relay", ".circleci/config.yml", "# CI-Plane config\n", "CI-Plane's config", ours); err != nil || len(re.fake.written) != 1 {
		t.Fatalf("write: %v %v", err, re.fake.written)
	}
	// A config of the repository's own stays.
	re.fake.circleConfig = "version: 2.1\njobs: {}\n"
	if err := re.relay.WriteFile(ctx, 1, "acme/relay", ".circleci/config.yml", "# CI-Plane config\n", "CI-Plane's config", ours); err == nil || !strings.Contains(err.Error(), "of its own") {
		t.Fatalf("foreign config: %v", err)
	}
	// An earlier one of CI-Plane is replaced; the same one is left.
	re.fake.circleConfig = "# CI-Plane config, older\n"
	if err := re.relay.WriteFile(ctx, 1, "acme/relay", ".circleci/config.yml", "# CI-Plane config\n", "CI-Plane's config", ours); err != nil || len(re.fake.written) != 2 || re.fake.written[1]["sha"] != "old" {
		t.Fatalf("replace: %v %v", err, re.fake.written)
	}
	re.fake.circleConfig = "# CI-Plane config\n"
	if err := re.relay.WriteFile(ctx, 1, "acme/relay", ".circleci/config.yml", "# CI-Plane config\n", "CI-Plane's config", ours); err != nil || len(re.fake.written) != 2 {
		t.Fatalf("unchanged: %v %v", err, re.fake.written)
	}
}

func TestRelayStartCollectAndEnd(t *testing.T) {
	re := newRelayEnv(t, true)
	name := "ci-plane-abc123-github-hosted-01"
	spec := provider.RunnerSpec{Pool: re.pool(KindCustom, 0), Machine: "ubuntu-latest", Name: name, JITConfig: "SECRETJIT-1", Image: "runner:img", DindImage: "dind:img"}
	if err := re.relay.Start(ctx, model.Worker{ID: -1}, spec); err != nil {
		t.Fatal(err)
	}
	if n := len(re.fake.dispatches); n != 1 {
		t.Fatalf("%d dispatches", n)
	}
	d := re.fake.dispatches[0]
	inputs := d["inputs"].(map[string]any)
	if d["ref"] != "main" || inputs["runner"] != name || inputs["url"] != "https://ci.example" || inputs["machine"] != "ubuntu-latest" {
		t.Fatalf("dispatch: %v", d)
	}
	if strings.Contains(fmt.Sprint(d), "SECRETJIT") {
		t.Fatal("the configuration went to GitHub with the dispatch")
	}
	// Not stored in the clear.
	_ = re.st.View(func(tx *store.Tx) error {
		b, err := tx.Get("secret:" + pendingName(name))
		if err != nil || strings.Contains(string(b), "SECRETJIT") {
			t.Errorf("stored configuration: %q %v", b, err)
		}
		return nil
	})

	list, err := re.relay.List(ctx, model.Worker{})
	if err != nil || len(list) != 1 || list[0].Runner != name || !list[0].Running {
		t.Fatalf("list: %+v %v", list, err)
	}

	// The run collects its runner, once.
	// The run collects its runner and the script that starts its containers.
	re.relay.Script = func(spec provider.RunnerSpec) string {
		return "start " + spec.Name + " " + spec.Image + " " + spec.DindImage + " " + spec.JITConfig
	}
	code, out := re.collect(re.fake.token(nil))
	if code != 200 || out["jitconfig"] != "SECRETJIT-1" || out["runner"] != name || out["script"] != "start "+name+" runner:img dind:img " {
		t.Fatalf("collect: %d %v", code, out)
	}
	// The same run may ask again (its answer may have been lost), another may not.
	if code, out = re.collect(re.fake.token(nil)); code != 200 || out["jitconfig"] != "SECRETJIT-1" {
		t.Fatalf("second collect of the same run: %d %v", code, out)
	}
	re.fake.mu.Lock()
	re.fake.runs = append(re.fake.runs, &relayRun{ID: 9050, Title: name, Status: "queued", CreatedAt: re.clock().UTC().Format(time.RFC3339)})
	re.fake.mu.Unlock()
	if code, out = re.collect(re.fake.token(func(c map[string]any) { c["run_id"] = "9050" })); code != 404 {
		t.Fatalf("collect by another run of the same name: %d %v", code, out)
	}
	if code, out = re.collect(re.fake.token(func(c map[string]any) { c["run_id"] = "9999" })); code != 404 {
		t.Fatalf("collect by a run GitHub does not know: %d %v", code, out)
	}
	re.fake.mu.Lock()
	re.fake.runs = re.fake.runs[:1]
	re.fake.mu.Unlock()
	if code, out = re.collect(re.fake.token(func(c map[string]any) { c["run_attempt"] = "2" })); code != 404 {
		t.Fatalf("collect by a re-run of the same run: %d %v", code, out)
	}
	re.advance(6 * time.Minute)
	if code, out = re.collect(re.fake.token(nil)); code != 404 {
		t.Fatalf("collect of the same run much later: %d %v", code, out)
	}

	// The run ends after its job: the runner exited normally.
	run := re.fake.run(9001)
	re.fake.mu.Lock()
	run.Status, run.Conclusion = "completed", "success"
	re.fake.mu.Unlock()
	list, _ = re.relay.List(ctx, model.Worker{})
	if len(list) != 1 || list[0].Running || list[0].ExitCode != 0 {
		t.Fatalf("after the run: %+v", list)
	}
	if err := re.relay.Remove(ctx, model.Worker{}, name); err != nil || re.fake.cancels != 0 {
		t.Fatalf("remove of an ended run: %v, %d cancels", err, re.fake.cancels)
	}
}

func TestRelayRemoveCancelsTheRunAndForgetsTheRunner(t *testing.T) {
	re := newRelayEnv(t, true)
	name := "ci-plane-abc123-github-hosted-02"
	if err := re.relay.Start(ctx, model.Worker{}, provider.RunnerSpec{Pool: re.pool(KindCustom, 0), Machine: "ubuntu-latest", Name: name, JITConfig: "SECRETJIT-2"}); err != nil {
		t.Fatal(err)
	}
	if err := re.relay.Remove(ctx, model.Worker{}, name); err != nil {
		t.Fatal(err)
	}
	if re.fake.cancels != 1 {
		t.Fatalf("%d cancels", re.fake.cancels)
	}
	if code, _ := re.collect(re.fake.token(nil)); code != 404 {
		t.Fatalf("a removed runner was handed out: %d", code)
	}
	// Its repository has no runner of the relay any more: nothing to list.
	if list, err := re.relay.List(ctx, model.Worker{}); err != nil || len(list) != 0 {
		t.Fatalf("after removal: %+v %v", list, err)
	}
	// A runner whose run is cancelled while it waits shows as ended, not normally.
	other := "ci-plane-abc123-github-hosted-02b"
	if err := re.relay.Start(ctx, model.Worker{}, provider.RunnerSpec{Pool: re.pool(KindCustom, 0), Machine: "ubuntu-latest", Name: other, JITConfig: "x"}); err != nil {
		t.Fatal(err)
	}
	re.fake.mu.Lock()
	run := re.fake.runs[len(re.fake.runs)-1]
	run.Status, run.Conclusion = "completed", "cancelled"
	re.fake.mu.Unlock()
	list, _ := re.relay.List(ctx, model.Worker{})
	found := false
	for _, c := range list {
		if c.Runner == other {
			found = !c.Running && c.ExitCode != 0
		}
	}
	if !found {
		t.Fatalf("a cancelled run: %+v", list)
	}
}

func TestRelayStartAgainStopsTheEarlierRun(t *testing.T) {
	re := newRelayEnv(t, true)
	name := "ci-plane-abc123-github-hosted-03"
	for i := 0; i < 2; i++ {
		if err := re.relay.Start(ctx, model.Worker{}, provider.RunnerSpec{Pool: re.pool(KindCustom, 0), Machine: "ubuntu-latest", Name: name, JITConfig: fmt.Sprint("SECRETJIT-", i)}); err != nil {
			t.Fatal(err)
		}
	}
	if re.fake.cancels != 1 || len(re.fake.dispatches) != 2 {
		t.Fatalf("%d cancels, %d dispatches", re.fake.cancels, len(re.fake.dispatches))
	}
	list, _ := re.relay.List(ctx, model.Worker{})
	if len(list) != 1 || !list[0].Running {
		t.Fatalf("the newer run must count: %+v", list)
	}
	code, out := re.collect(re.fake.token(func(c map[string]any) { c["run_id"] = "9002" }))
	if code != 200 || out["jitconfig"] != "SECRETJIT-1" {
		t.Fatalf("collect: %d %v", code, out)
	}
}

func TestRelayRefusesTokensThatAreNotTheRelayRun(t *testing.T) {
	re := newRelayEnv(t, true)
	name := "ci-plane-abc123-github-hosted-04"
	if err := re.relay.Start(ctx, model.Worker{}, provider.RunnerSpec{Pool: re.pool(KindGitHub, 0), Machine: "ubuntu-latest", Name: name, JITConfig: "SECRETJIT-4"}); err != nil {
		t.Fatal(err)
	}
	other, _ := rsa.GenerateKey(rand.Reader, 2048)
	now := time.Now().Unix()
	cases := []struct {
		name  string
		token string
		code  int
	}{
		{"none", "", 401},
		{"garbage", "a.b.c", 401},
		{"other repository", re.fake.token(func(c map[string]any) { c["repository"], c["repository_id"] = "evil/fork", "666" }), 403},
		{"same name, other id", re.fake.token(func(c map[string]any) { c["repository_id"] = "666" }), 403},
		{"other workflow", re.fake.token(func(c map[string]any) {
			c["workflow_ref"] = "acme/relay/.github/workflows/other.yml@refs/heads/main"
		}), 403},
		{"push event", re.fake.token(func(c map[string]any) { c["event_name"] = "push" }), 403},
		{"dispatched by a person", re.fake.token(func(c map[string]any) { c["actor"] = "mallory" }), 403},
		{"other branch", re.fake.token(func(c map[string]any) {
			c["workflow_ref"] = "acme/relay/.github/workflows/ci-plane-relay.yml@refs/heads/evil"
		}), 403},
		{"other audience", re.fake.token(func(c map[string]any) { c["aud"] = "sts.amazonaws.com" }), 401},
		{"made for another address", re.fake.token(func(c map[string]any) { c["aud"] = "https://evil.example" }), 401},
		{"the old fixed audience", re.fake.token(func(c map[string]any) { c["aud"] = "ci-plane-relay" }), 401},
		{"changed relay workflow", re.fake.token(func(c map[string]any) {
			c["job_workflow_ref"] = "acme/relay/.github/workflows/ci-plane-relay.yml@refs/heads/main"
		}), 403},
		{"runner workflow of a fork", re.fake.token(func(c map[string]any) {
			c["job_workflow_ref"] = "mallory/CI-Plane/.github/workflows/ci-plane-relay-runner.yml@refs/tags/relay-v1"
		}), 403},
		{"runner workflow at another ref", re.fake.token(func(c map[string]any) {
			c["job_workflow_ref"] = "saschazesiger/CI-Plane/.github/workflows/ci-plane-relay-runner.yml@refs/heads/main"
		}), 403},
		{"expired", re.fake.token(func(c map[string]any) { c["exp"] = now - 600 }), 401},
		{"other issuer", re.fake.token(func(c map[string]any) { c["iss"] = "https://evil.example" }), 401},
		{"wrong key", re.fake.sign(map[string]any{"alg": "RS256", "kid": "k1"}, map[string]any{
			"iss": re.fake.srv.URL, "aud": "https://ci.example", "exp": now + 300, "repository": "acme/relay", "repository_id": "555",
			"run_id": "9001", "run_attempt": "1", "workflow_ref": "acme/relay/.github/workflows/ci-plane-relay.yml@refs/heads/main", "event_name": "workflow_dispatch",
		}, other), 401},
		{"unknown key", re.fake.sign(map[string]any{"alg": "RS256", "kid": "k9"}, map[string]any{"iss": re.fake.srv.URL}, re.fake.key), 401},
		{"alg none", base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","kid":"k1"}`)) + "." +
			base64.RawURLEncoding.EncodeToString([]byte(`{"iss":"x"}`)) + ".", 401},
	}
	for _, c := range cases {
		if code, out := re.collect(c.token); code != c.code {
			t.Errorf("%s: %d %v, want %d", c.name, code, out, c.code)
		}
	}
	// A run on another machine than the runner was dispatched for: the
	// calling workflow was changed to name a machine of someone's own.
	re.fake.mu.Lock()
	re.fake.machines[9001] = "my-own-box"
	re.fake.mu.Unlock()
	if code, out := re.collect(re.fake.token(nil)); code != 403 || !strings.Contains(out["error"], "not on the machine") {
		t.Errorf("another machine: %d %v", code, out)
	}
	re.fake.mu.Lock()
	delete(re.fake.machines, 9001)
	re.fake.mu.Unlock()
	// The right label, but a self-hosted machine that carries it, where
	// the pool is one of GitHub-hosted runners.
	if code, out := re.collect(re.fake.token(func(c map[string]any) { c["runner_environment"] = "self-hosted" })); code != 403 {
		t.Errorf("self-hosted machine with the label: %d %v", code, out)
	}
	// None of them used it up.
	if code, out := re.collect(re.fake.token(nil)); code != 200 || out["jitconfig"] != "SECRETJIT-4" {
		t.Fatalf("the real run: %d %v", code, out)
	}
}

func TestRelayErrorsSayWhatToDo(t *testing.T) {
	re := newRelayEnv(t, true)
	spec := provider.RunnerSpec{Pool: re.pool(KindCustom, 0), Machine: "ubuntu-latest", Name: "ci-plane-abc123-github-hosted-05", JITConfig: "SECRETJIT-5"}

	re.url = ""
	if err := re.relay.Start(ctx, model.Worker{}, spec); err == nil || !strings.Contains(err.Error(), "Cloudflare") {
		t.Errorf("no public address: %v", err)
	}
	if st := re.relay.Status(-1); st.Connected {
		t.Error("connected without a public address")
	}
	re.url = "https://ci.example"

	re.fake.noWorkflow = true
	if err := re.relay.Start(ctx, model.Worker{}, spec); err == nil || !strings.Contains(err.Error(), "ci-plane-relay.yml") {
		t.Errorf("no workflow: %v", err)
	}
	if c := re.relay.Check(ctx, model.Pool{Repo: "acme/relay"}); len(c.Problems) != 1 || !strings.Contains(c.Problems[0], "not in acme/relay") ||
		!strings.Contains(c.AddURL, "/acme/relay/new/main?filename=.github%2Fworkflows%2Fci-plane-relay.yml&value=name%3A+CI-Plane+relay") ||
		len(c.AddURL) > 7500 {
		t.Errorf("check without workflow: %d %+v", len(c.AddURL), c)
	}
	re.fake.noWorkflow = false

	// An app that may write contents and workflows adds the workflow itself:
	// at a start, which is then tried again without counting against the
	// pool, and at a check.
	re.fake.noWorkflow, re.fake.canWrite = true, true
	if err := re.relay.Start(ctx, model.Worker{}, spec); !errors.Is(err, provider.ErrPassing) || !strings.Contains(err.Error(), "added the relay workflow") {
		t.Errorf("start that adds the workflow: %v", err)
	}
	if n := len(re.fake.written); n != 1 {
		t.Fatalf("%d writes", n)
	}
	w := re.fake.written[0]
	content, _ := base64.StdEncoding.DecodeString(fmt.Sprint(w["content"]))
	if string(content) != RelayWorkflowYAML || w["sha"] != nil || w["branch"] != nil {
		t.Errorf("written: %v", w)
	}
	if err := re.relay.Start(ctx, model.Worker{}, spec); err != nil {
		t.Errorf("start after the workflow was added: %v", err)
	}
	re.fake.noWorkflow = true
	if c := re.relay.Check(ctx, model.Pool{Repo: "acme/relay"}); len(c.Problems) != 0 || len(re.fake.written) != 2 {
		t.Errorf("check that adds the workflow: %+v, %d writes", c, len(re.fake.written))
	}
	re.fake.noWorkflow, re.fake.canWrite = false, false

	re.fake.failDispatch = 1
	if err := re.relay.Start(ctx, model.Worker{}, spec); err == nil || !strings.Contains(err.Error(), "Replace the workflow") {
		t.Errorf("no workflow_dispatch: %v", err)
	}
	_ = re.st.View(func(tx *store.Tx) error {
		if _, err := tx.Get("secret:" + pendingName(spec.Name)); err == nil {
			t.Error("the configuration of a failed dispatch was kept")
		}
		return nil
	})

	re.fake.readOnly = true
	if err := re.relay.Start(ctx, model.Worker{}, spec); err == nil || !strings.Contains(err.Error(), "Actions: Read and write") ||
		!strings.Contains(err.Error(), "github.com/organizations/acme/settings/apps/ci-plane-acme/permissions") {
		t.Errorf("app without Actions write: %v", err)
	}
	if p := re.relay.Check(ctx, model.Pool{Repo: "acme/relay"}).Problems; len(p) != 1 || !strings.Contains(p[0], "may not start workflows") {
		t.Errorf("check of an app without Actions write: %v", p)
	}
	re.fake.readOnly = false

	re.fake.disabled = true
	if p := re.relay.Check(ctx, model.Pool{Repo: "acme/relay"}).Problems; len(p) != 1 || !strings.Contains(p[0], "disabled") {
		t.Errorf("check of a disabled workflow: %v", p)
	}
	re.fake.disabled = false
	if p := re.relay.Check(ctx, model.Pool{Repo: "acme/relay"}).Problems; len(p) != 0 {
		t.Errorf("check when ready: %v", p)
	}

	public := newRelayEnv(t, false)
	spec.Pool = public.pool(KindCustom, 0)
	if err := public.relay.Start(ctx, model.Worker{}, spec); err == nil || !strings.Contains(err.Error(), "public") {
		t.Errorf("public repository: %v", err)
	}
	if p := re.relay.Check(ctx, model.Pool{Repo: "acme/unknown"}).Problems; len(p) != 1 || !strings.Contains(p[0], "install its app on acme/unknown") {
		t.Errorf("check of an unknown repository: %v", p)
	}
	noMachine := spec
	noMachine.Machine = ""
	if err := re.relay.Start(ctx, model.Worker{}, noMachine); err == nil || !strings.Contains(err.Error(), "no machine") {
		t.Errorf("no machine: %v", err)
	}
}

func TestRelayListsAJustDispatchedRunUntilGitHubShowsIt(t *testing.T) {
	re := newRelayEnv(t, true)
	name := "ci-plane-abc123-github-hosted-06"
	if err := re.relay.Start(ctx, model.Worker{}, provider.RunnerSpec{Pool: re.pool(KindCustom, 0), Machine: "ubuntu-latest", Name: name, JITConfig: "x"}); err != nil {
		t.Fatal(err)
	}
	// GitHub has not listed the run yet.
	re.fake.mu.Lock()
	hidden := re.fake.runs
	re.fake.runs = nil
	re.fake.mu.Unlock()
	list, _ := re.relay.List(ctx, model.Worker{})
	if len(list) != 1 || !list[0].Running {
		t.Fatalf("just dispatched: %+v", list)
	}
	re.advance(3 * time.Minute)
	if list, _ = re.relay.List(ctx, model.Worker{}); len(list) != 0 {
		t.Fatalf("a run GitHub never showed still counts: %+v", list)
	}
	_ = hidden
}

func TestRelayListKeepsOtherRepositoriesWhenOneCannotBeAsked(t *testing.T) {
	re := newRelayEnv(t, true)
	name := "ci-plane-abc123-github-hosted-07"
	if err := re.relay.Start(ctx, model.Worker{}, provider.RunnerSpec{Pool: re.pool(KindCustom, 0), Machine: "ubuntu-latest", Name: name, JITConfig: "x"}); err != nil {
		t.Fatal(err)
	}
	// A runner of a repository CI-Plane no longer sees.
	other := "ci-plane-abc123-github-hosted-08"
	b, _ := json.Marshal(relayPending{JITConfig: "y", At: time.Now().UnixMilli(), RepoID: 556, Repo: "acme/gone"})
	if err := re.st.Tx(func(tx *store.Tx) error { return re.box.Put(tx, pendingName(other), b) }); err != nil {
		t.Fatal(err)
	}
	list, err := re.relay.List(ctx, model.Worker{})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, c := range list {
		got[c.Runner] = c.Running
	}
	if !got[name] || !got[other] || len(got) != 2 {
		t.Fatalf("list: %+v", list)
	}
}

// Pools start their runners only through accounts for runners: a pool on
// an app of the repository integration, or of an earlier version without an
// app, uses the account for runners that sees its repository, and nothing
// else.
func TestRelayOnlyThroughRunnerAccounts(t *testing.T) {
	re := newRelayEnv(t, true) // the runner app 1, ci-plane-acme, installation 77, sees acme/relay
	must(t, re.st.Tx(func(tx *store.Tx) error {
		if err := tx.SaveAccount(model.Account{ID: 3, Slug: "ci-plane-integration", Owner: "acme", OwnerType: "Organization", InstallationID: 88, Enabled: true}); err != nil {
			return err
		}
		return tx.UpsertRepo(model.Repo{ID: 555, AccountID: 3, FullName: "acme/relay", Private: true, Enabled: true})
	}))
	for i, acc := range []int64{3, 0} {
		name := fmt.Sprintf("ci-plane-abc123-github-hosted-3%d", i)
		if err := re.relay.Start(ctx, model.Worker{}, provider.RunnerSpec{Pool: re.pool(KindCustom, acc), Machine: "ubuntu-latest", Name: name, JITConfig: "J"}); err != nil {
			t.Fatal(err)
		}
		if got := re.fake.dispatchedBy(i); got != "77" {
			t.Fatalf("pool on account %d dispatched with installation %q, want the runner app's 77", acc, got)
		}
	}
	// Without an account for runners that sees the repository, nothing
	// starts, and the error says what to do.
	must(t, re.st.Tx(func(tx *store.Tx) error { return tx.SetRunnerRepos(1, nil) }))
	err := re.relay.Start(ctx, model.Worker{}, provider.RunnerSpec{Pool: re.pool(KindCustom, 3), Machine: "ubuntu-latest", Name: "ci-plane-abc123-github-hosted-39", JITConfig: "J"})
	if err == nil || !strings.Contains(err.Error(), "connect acme under Pools, Connections") {
		t.Fatalf("without an account for runners: %v", err)
	}
}

// A pool on an app of the repository integration moves to the account for
// runners that sees its repository, with the token that reads its billing.
func TestPoolsMoveToAccountsForRunners(t *testing.T) {
	re := newRelayEnv(t, true) // the runner app 1 sees acme/relay
	var pool, other model.Pool
	must(t, re.st.Tx(func(tx *store.Tx) error {
		if err := tx.SaveAccount(model.Account{ID: 3, Slug: "ci-plane-integration", Owner: "acme", OwnerType: "Organization", InstallationID: 88, Enabled: true}); err != nil {
			return err
		}
		if err := re.box.Put(tx, api.UsageTokenName(3), []byte("ghp_enterprise")); err != nil {
			return err
		}
		var err error
		if pool, err = tx.AddPool(model.Pool{Name: "GitHub", Kind: KindGitHub, AccountID: 3, Repo: "acme/relay", Tier: 2, Enabled: true, Max: 5,
			Standard: "ubuntu-latest", Fails: 3, PausedUntil: 1 << 50, PauseReason: "x", Usage: model.PoolUsage{At: 5, Error: "Not Found"}}); err != nil {
			return err
		}
		other, err = tx.AddPool(model.Pool{Name: "Elsewhere", Kind: KindGitHub, AccountID: 3, Repo: "acme/other", Tier: 2, Enabled: true, Max: 5, Standard: "ubuntu-latest"})
		return err
	}))
	must(t, re.s.adoptPools())
	_ = re.st.View(func(tx *store.Tx) error {
		p, _ := tx.Pool(pool.ID)
		if p.AccountID != 1 || p.Fails != 0 || p.PausedUntil != 0 || p.Usage.At != 0 || p.Usage.Error != "" {
			t.Errorf("moved: %+v", p)
		}
		if tok, err := re.box.Get(tx, api.UsageTokenName(1)); err != nil || string(tok) != "ghp_enterprise" {
			t.Errorf("token: %q %v", tok, err)
		}
		if o, _ := tx.Pool(other.ID); o.AccountID != 3 {
			t.Errorf("a pool whose repository no account for runners sees stays: %+v", o)
		}
		evs, _ := tx.Events(store.EventFilter{})
		if len(evs) != 1 || !strings.Contains(evs[0].Message, "GitHub now starts its runners through the account for runners acme") {
			t.Errorf("events: %+v", evs)
		}
		return nil
	})
}

func TestOnlyGitHubsOwnMachinesMakeRoom(t *testing.T) {
	for kind, want := range map[string]bool{KindGitHub: true, KindCustom: false} {
		t.Run(kind, func(t *testing.T) {
			re := newRelayEnv(t, true)
			name := "ci-plane-abc123-github-hosted-01"
			if err := re.relay.Start(ctx, model.Worker{}, provider.RunnerSpec{Pool: re.pool(kind, 0), Machine: "ubuntu-latest", Name: name, JITConfig: "SECRETJIT"}); err != nil {
				t.Fatal(err)
			}
			re.relay.Script = func(provider.RunnerSpec) string { return "IFS= read -r jit\n" }
			code, out := re.collect(re.fake.token(nil))
			if code != 200 || strings.HasPrefix(out["script"], makeRoom) != want || !strings.HasSuffix(out["script"], "IFS= read -r jit\n") {
				t.Fatalf("collect: %d %v", code, out)
			}
		})
	}
	// It goes before a script that reads the runner's configuration from its
	// input, and may not take it, nor do anything on another machine.
	c := exec.Command("sh", "-euc", makeRoom+"IFS= read -r jit; printf %s \"$jit\"")
	c.Stdin = strings.NewReader("SECRETJIT\n")
	if _, err := os.Stat("/imagegeneration"); err == nil {
		t.Skip("this is a machine of GitHub: nothing is removed from it here")
	}
	if b, err := c.CombinedOutput(); err != nil || string(b) != "SECRETJIT" {
		t.Fatalf("%q %v", b, err)
	}
}
