package circleci

import (
	"context"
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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/saschazesiger/CI-Plane/internal/model"
	"github.com/saschazesiger/CI-Plane/internal/provider"
	"github.com/saschazesiger/CI-Plane/internal/secret"
	"github.com/saschazesiger/CI-Plane/internal/store"
)

var ctx = context.Background()

const (
	orgID     = "11111111-2222-3333-4444-555555555555"
	projectID = "66666666-7777-8888-9999-000000000000"
	apiToken  = "CCIPAT_testtoken_0123456789abcdef"
)

// fake is CircleCI: its API and the OIDC issuer of one organisation.
type fake struct {
	t   *testing.T
	srv *httptest.Server
	key *rsa.PrivateKey

	mu        sync.Mutex
	triggers  []map[string]any
	triggerAt []string              // paths
	workflows map[string][]workflow // by pipeline id
	canceled  []string
	source    string // the config every pipeline ran
	setup     string // the setup config before it, if any
	envVars   []string
	failWith  int  // status the next trigger answers with
	unknown   bool // CircleCI does not know the pipelines yet
	followed  int
	n         int
}

func newFake(t *testing.T) *fake {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f := &fake{t: t, key: k, workflows: map[string][]workflow{}, source: ConfigYAML}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fake) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := r.URL.Path
	reply := func(status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	if strings.HasPrefix(p, "/org/") {
		switch {
		case p == "/org/"+orgID+"/.well-known/openid-configuration":
			reply(200, map[string]string{"issuer": f.srv.URL + "/org/" + orgID, "jwks_uri": f.srv.URL + "/org/" + orgID + "/.well-known/jwks-pub.json"})
		case p == "/org/"+orgID+"/.well-known/jwks-pub.json":
			e := big.NewInt(int64(f.key.E)).Bytes()
			reply(200, map[string]any{"keys": []map[string]string{{"kty": "RSA", "kid": "k1", "alg": "RS256",
				"n": base64.RawURLEncoding.EncodeToString(f.key.N.Bytes()), "e": base64.RawURLEncoding.EncodeToString(e)}}})
		default:
			http.NotFound(w, r)
		}
		return
	}
	if r.Header.Get("Circle-Token") != apiToken {
		reply(401, map[string]string{"message": "Invalid token provided."})
		return
	}
	p = strings.TrimPrefix(p, "/api/v2")
	switch {
	case r.Method == "POST" && p == "/api/v1.1/project/github/acme/relay/follow":
		f.followed++
		reply(200, map[string]any{"following": true, "workflow": true})
	case r.Method == "POST" && strings.HasPrefix(p, "/api/v1.1/project/github/"):
		reply(404, map[string]string{"message": "Project not found"})
	case r.Method == "GET" && p == "/me/collaborations":
		reply(200, []map[string]string{{"slug": "gh/acme", "name": "acme"}, {"slug": "gh/other", "name": "other"}})
	case r.Method == "GET" && p == "/me":
		reply(200, map[string]string{"id": "u1", "login": "mia"})
	case r.Method == "GET" && p == "/insights/gh/acme/relay/workflows/ci-plane-relay":
		q := r.URL.Query()
		if q.Get("all-branches") != "true" || q.Get("start-date") != "2026-11-01T00:00:00Z" {
			reply(400, map[string]string{"message": "bad query " + r.URL.RawQuery})
			return
		}
		if q.Get("page-token") == "" {
			reply(200, map[string]any{"next_page_token": "p2", "items": []map[string]any{
				{"duration": 191, "created_at": "2026-11-20T08:57:55.402Z", "credits_used": 64, "status": "success"},
				{"duration": 30, "created_at": "2026-10-31T23:59:00Z", "credits_used": 10, "status": "success"}, // last month
			}})
			return
		}
		reply(200, map[string]any{"next_page_token": nil, "items": []map[string]any{
			{"duration": 369, "created_at": "2026-11-21T08:57:11.664Z", "credits_used": 124, "status": "canceled"},
		}})
	case r.Method == "GET" && p == "/project/gh/acme/relay/envvar":
		items := []map[string]string{}
		for _, n := range f.envVars {
			items = append(items, map[string]string{"name": n, "value": "xxxx"})
		}
		reply(200, map[string]any{"items": items, "next_page_token": nil})
	case r.Method == "GET" && p == "/project/gh/acme/relay":
		reply(200, map[string]any{"id": projectID, "slug": "gh/acme/relay", "organization_id": orgID, "vcs_info": map[string]string{"default_branch": "main"}})
	case r.Method == "POST" && (p == "/project/gh/acme/relay/pipeline" || p == "/project/circleci/x/y/pipeline/run"):
		if f.failWith != 0 {
			st := f.failWith
			f.failWith = 0
			reply(st, map[string]string{"message": "nope"})
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.triggers = append(f.triggers, body)
		f.triggerAt = append(f.triggerAt, p)
		f.n++
		id := fmt.Sprintf("aaaaaaaa-0000-0000-0000-%012d", f.n)
		reply(201, map[string]any{"id": id, "number": f.n, "state": "created", "created_at": time.Now().UTC().Format(time.RFC3339)})
	case r.Method == "GET" && strings.HasPrefix(p, "/pipeline/") && strings.HasSuffix(p, "/workflow"):
		id := strings.TrimSuffix(strings.TrimPrefix(p, "/pipeline/"), "/workflow")
		if !strings.HasPrefix(id, "aaaaaaaa-") || f.unknown {
			reply(404, map[string]string{"message": "Pipeline not found"})
			return
		}
		reply(200, map[string]any{"items": f.workflows[id], "next_page_token": nil})
	case r.Method == "GET" && strings.HasPrefix(p, "/pipeline/") && strings.HasSuffix(p, "/config"):
		reply(200, map[string]string{"source": f.source, "compiled": "x", "setup_config": f.setup, "compiled_setup_config": ""})
	case r.Method == "GET" && strings.HasPrefix(p, "/pipeline/"):
		reply(200, map[string]any{"id": strings.TrimPrefix(p, "/pipeline/"), "state": "errored", "errors": []map[string]string{{"type": "config", "message": "bad config"}}})
	case r.Method == "POST" && strings.HasPrefix(p, "/workflow/") && strings.HasSuffix(p, "/cancel"):
		id := strings.TrimSuffix(strings.TrimPrefix(p, "/workflow/"), "/cancel")
		f.canceled = append(f.canceled, id)
		for pid, ws := range f.workflows {
			for i := range ws {
				if ws[i].ID == id {
					f.workflows[pid][i].Status = "canceled"
				}
			}
		}
		reply(202, map[string]string{"message": "Accepted."})
	default:
		reply(404, map[string]string{"message": "not found: " + p})
	}
}

func (f *fake) setWorkflow(pipelineID, status string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.workflows[pipelineID] = []workflow{{ID: "wf-" + pipelineID, Name: "ci-plane-relay", Status: status}}
}

// token makes an OIDC token of a job, with changes to the claims.
func (f *fake) token(change func(map[string]any)) string {
	now := time.Now().Unix()
	c := map[string]any{
		"iss": f.srv.URL + "/org/" + orgID, "sub": "org/" + orgID + "/project/" + projectID + "/user/u1",
		"aud": "https://ci.example", "iat": now, "nbf": now, "exp": now + 3600,
		"oidc.circleci.com/org-id": orgID, "oidc.circleci.com/project-id": projectID,
		"oidc.circleci.com/pipeline-id": "aaaaaaaa-0000-0000-0000-000000000001",
		"oidc.circleci.com/workflow-id": "wf1", "oidc.circleci.com/job-id": "job1",
		"oidc.circleci.com/ssh-rerun": false,
	}
	if change != nil {
		change(c)
	}
	return sign(f.t, map[string]any{"alg": "RS256", "kid": "k1", "typ": "JWT"}, c, f.key)
}

func sign(t *testing.T, head, claims map[string]any, k *rsa.PrivateKey) string {
	h, _ := json.Marshal(head)
	c, _ := json.Marshal(claims)
	in := base64.RawURLEncoding.EncodeToString(h) + "." + base64.RawURLEncoding.EncodeToString(c)
	sum := sha256.Sum256([]byte(in))
	sig, err := rsa.SignPKCS1v15(rand.Reader, k, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return in + "." + base64.RawURLEncoding.EncodeToString(sig)
}

type env struct {
	t    *testing.T
	fake *fake
	st   *store.Store
	box  *secret.Box
	s    *Service
	pool model.Pool
	url  string
}

func newEnv(t *testing.T) *env {
	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	st.CheckNesting()
	t.Cleanup(func() { st.Close() })
	key := make([]byte, 32)
	box, err := secret.New(key)
	if err != nil {
		t.Fatal(err)
	}
	f := newFake(t)
	e := &env{t: t, fake: f, st: st, box: box, url: "https://ci.example"}
	e.s = New(st, box, func() string { return e.url }, t.Logf)
	e.s.APIURL = f.srv.URL + "/api/v2"
	e.s.oidc = newVerifier(f.srv.URL, http.DefaultClient, time.Now)
	if err := st.Tx(func(tx *store.Tx) error {
		p, err := tx.AddPool(model.Pool{Name: "CircleCI", Kind: Kind, Tier: 9, Enabled: true, Max: 5, Standard: "large", Large: "xlarge",
			ConnectionID: 1, Config: target{Project: "gh/acme/relay", OrgID: orgID, ProjectID: projectID}.config()})
		e.pool = p
		if err != nil {
			return err
		}
		return box.Put(tx, provider.TokenName(1), []byte(apiToken))
	}); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *env) spec(name string) provider.RunnerSpec {
	return provider.RunnerSpec{Name: name, JITConfig: "SECRETJIT-" + name, Image: "runner:img", DindImage: "dind:img", Machine: "large", Pool: e.pool.ID}
}

// collect asks for a runner like the job of the config does.
func (e *env) collect(token string) (int, map[string]string) {
	req := httptest.NewRequest("POST", "/webhook/circleci", nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	e.s.ServeHTTP(rec, req)
	out := map[string]string{}
	body, _ := io.ReadAll(rec.Body)
	_ = json.Unmarshal(body, &out)
	return rec.Code, out
}

func (e *env) list() map[string]provider.Container {
	list, err := e.s.List(ctx, model.Worker{})
	if err != nil {
		e.t.Fatal(err)
	}
	out := map[string]provider.Container{}
	for _, c := range list {
		out[c.Runner] = c
	}
	return out
}

const pl1 = "aaaaaaaa-0000-0000-0000-000000000001"

func TestStartCollectAndEnd(t *testing.T) {
	e := newEnv(t)
	name := "ci-plane-abc-circleci-01"
	if err := e.s.Start(ctx, model.Worker{ID: e.pool.WorkerID()}, e.spec(name)); err != nil {
		t.Fatal(err)
	}
	if len(e.fake.triggers) != 1 || e.fake.triggerAt[0] != "/project/gh/acme/relay/pipeline" {
		t.Fatalf("triggers: %v %v", e.fake.triggers, e.fake.triggerAt)
	}
	params := e.fake.triggers[0]["parameters"].(map[string]any)
	if params["runner"] != name || params["url"] != "https://ci.example" || params["machine"] != "large" {
		t.Fatalf("parameters: %v", params)
	}
	if strings.Contains(fmt.Sprint(e.fake.triggers), "SECRETJIT") {
		t.Fatal("the configuration went to CircleCI with the trigger")
	}
	_ = e.st.View(func(tx *store.Tx) error {
		b, err := tx.Get("secret:" + pendingName(name))
		if err != nil || strings.Contains(string(b), "SECRETJIT") {
			t.Errorf("stored configuration: %q %v", b, err)
		}
		return nil
	})
	// Just triggered, no workflow yet: running; CircleCI does not even
	// know the pipeline for a moment.
	if c, ok := e.list()[name]; !ok || !c.Running {
		t.Fatalf("list: %+v", e.list())
	}
	e.fake.mu.Lock()
	e.fake.unknown = true
	e.fake.mu.Unlock()
	if c, ok := e.list()[name]; !ok || !c.Running {
		t.Fatalf("list of an unknown young pipeline: %+v", e.list())
	}
	if err := e.s.Remove(ctx, model.Worker{}, name); !errors.Is(err, provider.ErrPassing) {
		t.Fatalf("remove of an unknown young pipeline: %v", err)
	}
	e.fake.mu.Lock()
	e.fake.unknown = false
	e.fake.mu.Unlock()

	e.s.Script = func(spec provider.RunnerSpec) string {
		return "start " + spec.Name + " " + spec.Image + " " + spec.DindImage
	}
	code, out := e.collect(e.fake.token(nil))
	if code != 200 || out["runner"] != name || out["jitconfig"] != "SECRETJIT-"+name || out["script"] != "start "+name+" runner:img dind:img" {
		t.Fatalf("collect: %d %v", code, out)
	}
	// The same job again, its answer lost: the same answer.
	if code, out := e.collect(e.fake.token(nil)); code != 200 || out["runner"] != name {
		t.Fatalf("collect again: %d %v", code, out)
	}
	// A rerun of the workflow is another job: nothing.
	if code, _ := e.collect(e.fake.token(func(c map[string]any) { c["oidc.circleci.com/job-id"] = "job2" })); code != 404 {
		t.Fatalf("rerun: %d", code)
	}

	e.fake.setWorkflow(pl1, "running")
	if c := e.list()[name]; !c.Running {
		t.Fatalf("running: %+v", c)
	}
	e.fake.setWorkflow(pl1, "success")
	if c := e.list()[name]; c.Running || c.ExitCode != 0 {
		t.Fatalf("ended: %+v", c)
	}
	if err := e.s.Remove(ctx, model.Worker{}, name); err != nil {
		t.Fatal(err)
	}
	if len(e.fake.canceled) != 0 {
		t.Fatalf("canceled an ended workflow: %v", e.fake.canceled)
	}
	if _, ok := e.list()[name]; ok {
		t.Fatal("the runner is still listed after its removal")
	}
}

func TestRemoveCancelsAndFailedPipelines(t *testing.T) {
	e := newEnv(t)
	name := "ci-plane-abc-circleci-02"
	if err := e.s.Start(ctx, model.Worker{}, e.spec(name)); err != nil {
		t.Fatal(err)
	}
	// Removed right away, before CircleCI shows a workflow: tried again
	// later, as there is nothing to cancel yet.
	if err := e.s.Remove(ctx, model.Worker{}, name); !errors.Is(err, provider.ErrPassing) {
		t.Fatalf("remove before the workflow shows: %v", err)
	}
	e.fake.setWorkflow(pl1, "running")
	if err := e.s.Remove(ctx, model.Worker{}, name); err != nil {
		t.Fatal(err)
	}
	if len(e.fake.canceled) != 1 || e.fake.canceled[0] != "wf-"+pl1 {
		t.Fatalf("canceled: %v", e.fake.canceled)
	}
	// Removing what is gone is nothing.
	if err := e.s.Remove(ctx, model.Worker{}, name); err != nil {
		t.Fatal(err)
	}

	// A pipeline that failed is a runner that ended badly; one without
	// workflow long after its trigger never ran CI-Plane's.
	other := "ci-plane-abc-circleci-03"
	if err := e.s.Start(ctx, model.Worker{}, e.spec(other)); err != nil {
		t.Fatal(err)
	}
	e.fake.setWorkflow("aaaaaaaa-0000-0000-0000-000000000002", "failed")
	if c := e.list()[other]; c.Running || c.ExitCode != 1 {
		t.Fatalf("failed: %+v", c)
	}
	e.fake.mu.Lock()
	delete(e.fake.workflows, "aaaaaaaa-0000-0000-0000-000000000002")
	e.fake.mu.Unlock()
	e.s.now = func() time.Time { return time.Now().Add(10 * time.Minute) }
	if c := e.list()[other]; c.Running || c.ExitCode != 1 {
		t.Fatalf("no workflow: %+v", c)
	}
}

func TestStartFailures(t *testing.T) {
	e := newEnv(t)
	name := "ci-plane-abc-circleci-04"
	e.fake.failWith = 401
	err := e.s.Start(ctx, model.Worker{}, e.spec(name))
	if err == nil || errors.Is(err, provider.ErrPassing) || !strings.Contains(err.Error(), "token") {
		t.Fatalf("refused token: %v", err)
	}
	if _, ok := e.list()[name]; ok {
		t.Fatal("a runner whose pipeline did not start is listed")
	}
	e.fake.failWith = 503
	if err := e.s.Start(ctx, model.Worker{}, e.spec(name)); !errors.Is(err, provider.ErrPassing) {
		t.Fatalf("outage: %v", err)
	}
	e.url = ""
	if err := e.s.Start(ctx, model.Worker{}, e.spec(name)); !errors.Is(err, provider.ErrPassing) || !strings.Contains(err.Error(), "tunnel") {
		t.Fatalf("no tunnel: %v", err)
	}
	if st := e.s.Status(e.pool.WorkerID()); st.Connected {
		t.Fatal("connected without a tunnel")
	}
	e.url = "https://ci.example"
	// Started again: the pipeline of the earlier start is cancelled first.
	if err := e.s.Start(ctx, model.Worker{}, e.spec(name)); err != nil {
		t.Fatal(err)
	}
	e.fake.setWorkflow(pl1, "running")
	if err := e.s.Start(ctx, model.Worker{}, e.spec(name)); err != nil {
		t.Fatal(err)
	}
	if len(e.fake.canceled) != 1 || len(e.fake.triggers) != 2 {
		t.Fatalf("canceled %v, %d triggers", e.fake.canceled, len(e.fake.triggers))
	}
}

func TestCollectRefusals(t *testing.T) {
	e := newEnv(t)
	name := "ci-plane-abc-circleci-05"
	if err := e.s.Start(ctx, model.Worker{}, e.spec(name)); err != nil {
		t.Fatal(err)
	}
	other, _ := rsa.GenerateKey(rand.Reader, 2048)
	now := time.Now().Unix()
	cases := []struct {
		name  string
		token string
		code  int
	}{
		{"no token", "", 401},
		{"not a JWT", "abc", 401},
		{"another audience", e.fake.token(func(c map[string]any) { c["aud"] = orgID }), 401},
		{"expired", e.fake.token(func(c map[string]any) { c["exp"] = now - 600 }), 401},
		{"another key", sign(t, map[string]any{"alg": "RS256", "kid": "k1"}, map[string]any{"iss": e.fake.srv.URL + "/org/" + orgID, "aud": "https://ci.example",
			"exp": now + 600, "oidc.circleci.com/project-id": projectID, "oidc.circleci.com/pipeline-id": pl1, "oidc.circleci.com/job-id": "job1"}, other), 401},
		{"another project", e.fake.token(func(c map[string]any) { c["oidc.circleci.com/project-id"] = "99999999-7777-8888-9999-000000000000" }), 403},
		{"another organisation", e.fake.token(func(c map[string]any) { c["iss"] = e.fake.srv.URL + "/org/99999999-2222-3333-4444-555555555555" }), 401},
		{"a pipeline CI-Plane did not start", e.fake.token(func(c map[string]any) { c["oidc.circleci.com/pipeline-id"] = "bbbbbbbb-0000-0000-0000-000000000001" }), 404},
		{"rerun with SSH", e.fake.token(func(c map[string]any) { c["oidc.circleci.com/ssh-rerun"] = true }), 403},
		{"no job", e.fake.token(func(c map[string]any) { delete(c, "oidc.circleci.com/job-id") }), 401},
		{"with a context", e.fake.token(func(c map[string]any) { c["oidc.circleci.com/context-ids"] = []string{"ctx1"} }), 403},
	}
	for _, c := range cases {
		if code, out := e.collect(c.token); code != c.code {
			t.Errorf("%s: %d %v, want %d", c.name, code, out, c.code)
		}
	}
	// A config that is not CI-Plane's gets nothing, however it came about.
	e.fake.mu.Lock()
	e.fake.source = strings.Replace(ConfigYAML, `IDLE_MINUTES: "20"`, `IDLE_MINUTES: "20"
            LEAK: "1"`, 1)
	e.fake.mu.Unlock()
	if code, out := e.collect(e.fake.token(nil)); code != 403 || !strings.Contains(out["error"], "config") {
		t.Fatalf("changed config: %d %v", code, out)
	}
	// A setup workflow that continues with CI-Plane's config ran first.
	e.fake.mu.Lock()
	e.fake.source, e.fake.setup = ConfigYAML, "version: 2.1\nsetup: true\n"
	e.fake.mu.Unlock()
	if code, out := e.collect(e.fake.token(nil)); code != 403 || !strings.Contains(out["error"], "dynamic config") {
		t.Fatalf("setup workflow: %d %v", code, out)
	}
	// Environment variables of the project reach the job's shell.
	e.fake.mu.Lock()
	e.fake.setup, e.fake.envVars = "", []string{"SHELLOPTS", "PS4"}
	e.fake.mu.Unlock()
	if code, out := e.collect(e.fake.token(nil)); code != 403 || !strings.Contains(out["error"], "environment variables (SHELLOPTS, PS4)") {
		t.Fatalf("environment variables: %d %v", code, out)
	}
	if got := e.s.Check(ctx, e.pool); len(got.Problems) != 1 || !strings.Contains(got.Problems[0], "environment variables") {
		t.Fatalf("check with environment variables: %v", got.Problems)
	}
	e.fake.mu.Lock()
	e.fake.envVars = nil
	e.fake.mu.Unlock()
	// Line endings of another system are the same config.
	e.fake.mu.Lock()
	e.fake.source = strings.ReplaceAll(ConfigYAML, "\n", "\r\n")
	e.fake.mu.Unlock()
	// A version 3 token names the pipeline as its run.
	v3 := e.fake.token(func(c map[string]any) {
		c["oidc.circleci.com/pipeline-id"] = "cccccccc-0000-0000-0000-000000000000"
		c["oidc.circleci.com/run-id"] = pl1
	})
	if code, out := e.collect(v3); code != 200 || out["runner"] != name {
		t.Fatalf("version 3, CRLF: %d %v", code, out)
	}
}

func TestLookup(t *testing.T) {
	e := newEnv(t)
	c, err := e.s.lookup(ctx, target{Project: "gh/acme/relay"}, apiToken)
	if err != nil || c.OrgID != orgID || c.ProjectID != projectID || c.Branch != "" {
		t.Fatalf("lookup: %+v %v", c, err)
	}
	var fe provider.FieldError
	if _, err := e.s.lookup(ctx, target{Project: "gh/acme/relay"}, "wrong-token-0123456789"); !errors.As(err, &fe) || fe.Field != provider.FieldToken {
		t.Fatalf("bad token: %v", err)
	}
	if _, err := e.s.lookup(ctx, target{Project: "gh/acme/other"}, apiToken); !errors.As(err, &fe) || fe.Field != "config.project" {
		t.Fatalf("unknown project: %v", err)
	}
	// With a pipeline definition, the branch of its config is named.
	c, err = e.s.lookup(ctx, target{Project: "gh/acme/relay", DefinitionID: "dddddddd-0000-0000-0000-000000000000"}, apiToken)
	if err != nil || c.Branch != "main" {
		t.Fatalf("definition: %+v %v", c, err)
	}
	if got := e.s.Check(ctx, e.pool); len(got.Problems) != 0 {
		t.Fatalf("check: %v", got.Problems)
	}
	e.url = ""
	if got := e.s.Check(ctx, e.pool); len(got.Problems) != 1 || !strings.Contains(got.Problems[0], "tunnel") {
		t.Fatalf("check without tunnel: %v", got.Problems)
	}
}

// The repository of a pool gets the config and becomes a project; a project
// the person set up is taken as it is.
func TestPrepare(t *testing.T) {
	e := newEnv(t)
	var written []string
	e.s.WriteFile = func(_ context.Context, account int64, repo, path, content, _ string, replace func(string) bool) error {
		if content != ConfigYAML || replace("version: 2.1") || !replace(ConfigYAML) {
			t.Errorf("the file, or what it may replace")
		}
		written = append(written, fmt.Sprint(account, " ", repo, "/", path))
		if repo == "acme/locked" {
			return errors.New("the app may not write")
		}
		return nil
	}
	byRepo := func(repo string, config target) model.Pool {
		return model.Pool{Kind: Kind, AccountID: 7, Repo: repo, Config: config.config()}
	}
	// Whatever the pool had before: the repository decides.
	p, err := e.s.Prepare(ctx, byRepo("acme/relay", target{Project: "gh/acme/before", OrgID: "x", ProjectID: "y"}), apiToken)
	if c := targetOf(p); err != nil || c != (target{Project: "gh/acme/relay", OrgID: orgID, ProjectID: projectID}) || e.fake.followed != 1 {
		t.Fatalf("by repository: %+v %v (%d follows)", c, err, e.fake.followed)
	}
	if fmt.Sprint(written) != "[7 acme/relay/.circleci/config.yml]" {
		t.Fatalf("written: %v", written)
	}
	var fe provider.FieldError
	if _, err := e.s.Prepare(ctx, byRepo("acme/other", target{}), apiToken); !errors.As(err, &fe) || fe.Field != "repo" || !strings.Contains(fe.Message, "Set Up Project") {
		t.Fatalf("not set up: %v", err)
	}
	if _, err := e.s.Prepare(ctx, byRepo("acme/locked", target{}), apiToken); !errors.As(err, &fe) || fe.Field != "repo" || !strings.Contains(fe.Message, "may not write") {
		t.Fatalf("not written: %v", err)
	}
	if _, err := e.s.Prepare(ctx, byRepo("acme/relay", target{}), "wrong-token-0123456789"); !errors.As(err, &fe) || fe.Field != provider.FieldToken {
		t.Fatalf("bad token: %v", err)
	}
	// By its project, nothing is written or followed.
	before := e.fake.followed
	written = nil
	if p, err = e.s.Prepare(ctx, byRepo("", target{Project: "gh/acme/relay"}), apiToken); err != nil || targetOf(p).ProjectID != projectID || len(written) != 0 || e.fake.followed != before {
		t.Fatalf("by project: %+v %v", p.Config, err)
	}
	// One connected through CircleCI's GitHub App is not followed, but needs
	// its definition.
	if _, err := e.s.Prepare(ctx, byRepo("acme/relay", target{Project: "circleci/org/project"}), apiToken); !errors.As(err, &fe) || !strings.HasPrefix(fe.Field, "config.") || e.fake.followed != before || len(written) != 1 {
		t.Fatalf("by app: %v", err)
	}
}

func TestConnect(t *testing.T) {
	e := newEnv(t)
	if c, err := e.s.Connect(ctx, apiToken); err != nil || c.ExternalID != "mia" || c.Name != "mia" || fmt.Sprint(c.Scopes) != "[gh/acme gh/other]" {
		t.Fatalf("connect: %+v %v", c, err)
	}
	var fe provider.FieldError
	if _, err := e.s.Connect(ctx, "wrong-token-0123456789"); !errors.As(err, &fe) || fe.Field != provider.FieldToken {
		t.Fatalf("bad token: %v", err)
	}
}

// What CircleCI counts, and the runners since at what a minute cost last.
func TestCount(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC).UnixMilli()
	p := model.Pool{ID: 1, Kind: Kind, Month: "2026-12", UsedSec: 600, Usage: model.PoolUsage{Month: "2026-12", At: now, Credits: 250, Minutes: 25, CreditRate: 10, OwnSec: 480}}
	runners := []model.Runner{{WorkerID: p.WorkerID(), State: model.RunnerBusy, OnlineAt: now - 3*60_000}}
	if got := Count(provider.Counting{Pool: p, Runners: runners, Now: now}); got.Credits != 250+20+30 || got.Minutes != 25 || got.Priced {
		t.Fatalf("%+v", got)
	}
	// Never read: its own minutes, at the rate of the resource class large.
	p.Usage = model.PoolUsage{}
	if got := Count(provider.Counting{Pool: p, Now: now}); got.Credits != 200 || got.Minutes != 10 {
		t.Fatalf("not read: %+v", got)
	}
}

func TestStartByDefinition(t *testing.T) {
	e := newEnv(t)
	if err := e.st.Tx(func(tx *store.Tx) error {
		e.pool.Config[fieldProject], e.pool.Config[fieldDefinition], e.pool.Config[fieldBranch] = "circleci/x/y", "dddddddd-0000-0000-0000-000000000000", "main"
		return tx.SavePool(e.pool)
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.s.Start(ctx, model.Worker{}, e.spec("ci-plane-abc-circleci-06")); err != nil {
		t.Fatal(err)
	}
	b := e.fake.triggers[0]
	if e.fake.triggerAt[0] != "/project/circleci/x/y/pipeline/run" || b["definition_id"] != "dddddddd-0000-0000-0000-000000000000" ||
		fmt.Sprint(b["config"]) != "map[branch:main]" || fmt.Sprint(b["checkout"]) != "map[branch:main]" {
		t.Fatalf("trigger: %s %v", e.fake.triggerAt[0], b)
	}
}

func TestUsage(t *testing.T) {
	e := newEnv(t)
	e.s.now = func() time.Time { return time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC) }
	u, err := e.s.Usage(ctx, e.pool, 2026, time.November)
	if err != nil {
		t.Fatal(err)
	}
	if u.Month != "2026-11" || u.Credits != 188 || u.Minutes < 9.33 || u.Minutes > 9.34 {
		t.Fatalf("usage: %+v", u)
	}
	// A refused token says so.
	if err := e.st.Tx(func(tx *store.Tx) error { return e.box.Put(tx, provider.TokenName(1), []byte("wrong")) }); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.Usage(ctx, e.pool, 2026, time.November); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("refused: %v", err)
	}
}

func TestConfig(t *testing.T) {
	for _, want := range []string{"circleci run oidc get", "/webhook/circleci", "when: << pipeline.parameters.runner >>",
		"resource_class: << pipeline.parameters.machine >>", "env -i", "IDLE_MINUTES"} {
		if !strings.Contains(ConfigYAML, want) {
			t.Errorf("the config has no %q", want)
		}
	}
	if !sameConfig(ConfigYAML+"\n\n") || !sameConfig(strings.ReplaceAll(ConfigYAML, "\n", "  \n")) || sameConfig(ConfigYAML+"x") {
		t.Error("sameConfig")
	}
}
