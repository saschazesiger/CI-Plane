//go:build circlecilive

// The test against the real CircleCI and GitHub: a GitHub Actions job runs
// on a runner that a pipeline of a CircleCI project started, as on a pool.
// It is not part of go test ./...; run it by hand:
//
//	CIRCLECI_TOKEN=... CIRCLECI_PROJECT=gh/acme/ci-plane-circleci \
//	LIVE_PUBLIC_URL=https://<a tunnel to LIVE_LISTEN> LIVE_LISTEN=127.0.0.1:18095 \
//	GITHUB_TOKEN=... LIVE_REPO=acme/ci-plane-circleci \
//	go test -tags circlecilive -run TestLive -v -timeout 40m ./internal/circleci/
//
// LIVE_REPO is a repository of GitHub with .github/workflows/ci-plane-live.yml,
// a workflow_dispatch workflow whose job runs on [self-hosted, <inputs.label>].
// CIRCLECI_DEFINITION and CIRCLECI_BRANCH are for projects connected through
// CircleCI's GitHub App; LIVE_MACHINE is the resource class (medium).
package circleci

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/saschazesiger/CI-Plane/internal/api"
	"github.com/saschazesiger/CI-Plane/internal/engine"
	"github.com/saschazesiger/CI-Plane/internal/model"
	"github.com/saschazesiger/CI-Plane/internal/node"
	"github.com/saschazesiger/CI-Plane/internal/secret"
	"github.com/saschazesiger/CI-Plane/internal/store"
)

func need(t *testing.T, key string) string {
	v := os.Getenv(key)
	if v == "" {
		t.Skipf("%s is not set", key)
	}
	return v
}

func github(t *testing.T, token, method, path string, body, out any) int {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, "https://api.github.com"+path, rd)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode > 299 && resp.StatusCode != 404 {
		t.Fatalf("GitHub %s %s: %d %s", method, path, resp.StatusCode, b)
	}
	if out != nil {
		_ = json.Unmarshal(b, out)
	}
	return resp.StatusCode
}

func TestLive(t *testing.T) {
	ccToken, project := need(t, "CIRCLECI_TOKEN"), need(t, "CIRCLECI_PROJECT")
	public, listen := strings.TrimRight(need(t, "LIVE_PUBLIC_URL"), "/"), need(t, "LIVE_LISTEN")
	ghToken, repo := need(t, "GITHUB_TOKEN"), need(t, "LIVE_REPO")
	machine := os.Getenv("LIVE_MACHINE")
	if machine == "" {
		machine = "medium"
	}

	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	box, _ := secret.New(key)
	s := New(st, box, func() string { return public }, t.Logf)
	s.Script = node.HostedStartScript

	c, err := s.Lookup(t.Context(), model.CircleCIPool{Project: project, DefinitionID: os.Getenv("CIRCLECI_DEFINITION"), Branch: os.Getenv("CIRCLECI_BRANCH")}, ccToken)
	if err != nil {
		t.Fatalf("lookup: %v", err)
	}
	t.Logf("project %s: organisation %s, project %s, branch %q", project, c.OrgID, c.ProjectID, c.Branch)
	var pool model.Pool
	if err := st.Tx(func(tx *store.Tx) error {
		pool, err = tx.AddPool(model.Pool{Name: "CircleCI", Kind: model.PoolCircleCI, Tier: 1, Enabled: true, Max: 1, Standard: machine, RunLimitMin: 60, CircleCI: c})
		if err != nil {
			return err
		}
		return box.Put(tx, api.CircleCITokenName(pool.ID), []byte(ccToken))
	}); err != nil {
		t.Fatal(err)
	}
	if got := s.Check(t.Context(), pool); len(got.Problems) > 0 {
		t.Fatalf("check: %v", got.Problems)
	}

	mux := http.NewServeMux()
	mux.Handle("/webhook/circleci", s)
	srv := &http.Server{Addr: listen, Handler: mux}
	go func() { _ = srv.ListenAndServe() }()
	defer srv.Close()

	// A runner of GitHub, as CI-Plane registers one, and a job for it.
	suffix := make([]byte, 4)
	_, _ = rand.Read(suffix)
	name := "ci-plane-live-" + hex.EncodeToString(suffix)
	var jit struct {
		Runner struct {
			ID int64 `json:"id"`
		} `json:"runner"`
		Config string `json:"encoded_jit_config"`
	}
	github(t, ghToken, "POST", "/repos/"+repo+"/actions/runners/generate-jitconfig",
		map[string]any{"name": name, "runner_group_id": 1, "labels": []string{"self-hosted", name}, "work_folder": "_work"}, &jit)
	defer github(t, ghToken, "DELETE", fmt.Sprintf("/repos/%s/actions/runners/%d", repo, jit.Runner.ID), nil, nil)
	var info struct {
		DefaultBranch string `json:"default_branch"`
	}
	github(t, ghToken, "GET", "/repos/"+repo, nil, &info)
	since := time.Now().Add(-time.Minute)
	github(t, ghToken, "POST", "/repos/"+repo+"/actions/workflows/ci-plane-live.yml/dispatches",
		map[string]any{"ref": info.DefaultBranch, "inputs": map[string]string{"label": name}}, nil)

	set := model.DefaultSettings()
	spec := engine.RunnerSpec{Name: name, JITConfig: jit.Config, Image: set.RunnerImage, DindImage: set.DindImage, Machine: machine, Pool: pool.ID}
	if err := s.Start(t.Context(), model.Worker{ID: pool.WorkerID()}, spec); err != nil {
		t.Fatalf("start: %v", err)
	}
	p, _ := s.pending(name)
	t.Logf("pipeline %s started for %s", p.PipelineID, name)

	deadline := time.Now().Add(30 * time.Minute)
	var last engine.Container
	for time.Now().Before(deadline) {
		list, err := s.List(t.Context(), model.Worker{})
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range list {
			if c.Runner == name {
				last = c
			}
		}
		cur, _ := s.pending(name)
		t.Logf("%s: running %v, exit %d, collected by %q", time.Now().Format("15:04:05"), last.Running, last.ExitCode, cur.CollectedBy)
		if !last.Running {
			break
		}
		time.Sleep(20 * time.Second)
	}
	if last.Running || last.ExitCode != 0 {
		t.Errorf("the pipeline did not end well: %+v", last)
	}

	// The job on GitHub.
	var runs struct {
		Runs []struct {
			ID         int64  `json:"id"`
			Status     string `json:"status"`
			Conclusion string `json:"conclusion"`
			CreatedAt  string `json:"created_at"`
			HTMLURL    string `json:"html_url"`
		} `json:"workflow_runs"`
	}
	for i := 0; i < 12; i++ {
		github(t, ghToken, "GET", "/repos/"+repo+"/actions/workflows/ci-plane-live.yml/runs?per_page=5", nil, &runs)
		if len(runs.Runs) > 0 && runs.Runs[0].Status == "completed" {
			break
		}
		time.Sleep(10 * time.Second)
	}
	if len(runs.Runs) == 0 {
		t.Fatal("no run of ci-plane-live.yml")
	}
	r := runs.Runs[0]
	created, _ := time.Parse(time.RFC3339, r.CreatedAt)
	t.Logf("GitHub run %s: %s %s", r.HTMLURL, r.Status, r.Conclusion)
	if created.Before(since) || r.Conclusion != "success" {
		t.Errorf("the job on GitHub did not succeed: %+v", r)
	}
	if err := s.Remove(t.Context(), model.Worker{}, name); err != nil {
		t.Errorf("remove: %v", err)
	}
}

// TestLiveCredits reads the credits of this month from CircleCI:
//
//	CIRCLECI_TOKEN=... CIRCLECI_PROJECT=gh/acme/ci-plane-circleci \
//	go test -tags circlecilive -run TestLiveCredits -v ./internal/circleci/
func TestLiveCredits(t *testing.T) {
	ccToken, project := need(t, "CIRCLECI_TOKEN"), need(t, "CIRCLECI_PROJECT")
	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	box, _ := secret.New(key)
	s := New(st, box, nil, t.Logf)
	var pool model.Pool
	if err := st.Tx(func(tx *store.Tx) error {
		pool, err = tx.AddPool(model.Pool{Name: "CircleCI", Kind: model.PoolCircleCI, CircleCI: model.CircleCIPool{Project: project}})
		if err != nil {
			return err
		}
		return box.Put(tx, api.CircleCITokenName(pool.ID), []byte(ccToken))
	}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	u, err := s.PoolUsage(t.Context(), pool, now.Year(), now.Month())
	if err != nil {
		t.Fatal(err)
	}
	if u.Credits <= 0 || u.Minutes <= 0 {
		t.Errorf("no credits this month: %+v", u)
	}
	t.Logf("%s: %.0f credits in %.1f minutes this month", project, u.Credits, u.Minutes)
}
