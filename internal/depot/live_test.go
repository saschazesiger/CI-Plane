//go:build depotlive

// The test against the real Depot and GitHub: a GitHub Actions job runs on
// a runner in a sandbox, as on a pool. It is not part of go test ./...; run
// it by hand:
//
//	DEPOT_TOKEN=... GITHUB_TOKEN=... LIVE_REPO=acme/ci-plane-relay \
//	go test -tags depotlive -run TestLive -v -timeout 30m ./internal/depot/
//
// LIVE_REPO is a repository of GitHub with .github/workflows/ci-plane-live.yml,
// a workflow_dispatch workflow whose job runs on [self-hosted, <inputs.label>].
// LIVE_MACHINE is the size of the sandbox (2x8). Costs a few minutes of it.
package depot

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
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

func live(t *testing.T) (*Service, model.Pool, model.Worker) {
	token := need(t, "DEPOT_TOKEN")
	machine := os.Getenv("LIVE_MACHINE")
	if machine == "" {
		machine = "2x8"
	}
	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	box, _ := secret.New(key)
	s := New(st, box, t.Logf)
	s.Script = node.HostedStartScript
	org, err := s.Org(t.Context(), token)
	if err != nil {
		t.Fatalf("token: %v", err)
	}
	t.Logf("organisation %s (%s)", org.Name, org.OrgID)
	var pool model.Pool
	if err := st.Tx(func(tx *store.Tx) error {
		pool, err = tx.AddPool(model.Pool{Name: "Depot", Kind: model.PoolDepot, Tier: 1, Enabled: true, Max: 1, Standard: machine,
			Depot: model.DepotPool{AccountID: 1, Plan: model.DepotStartup}})
		if err != nil {
			return err
		}
		return box.Put(tx, api.DepotTokenName(1), []byte(token))
	}); err != nil {
		t.Fatal(err)
	}
	if got := s.Check(t.Context(), pool); len(got.Problems) > 0 {
		t.Fatalf("check: %v", got.Problems)
	}
	return s, pool, model.Worker{ID: pool.WorkerID()}
}

func liveName() string {
	suffix := make([]byte, 4)
	_, _ = rand.Read(suffix)
	return "ci-plane-live-" + hex.EncodeToString(suffix)
}

// TestLive runs one job of LIVE_REPO in a sandbox, then looks whether the
// sandbox ends by itself.
func TestLive(t *testing.T) {
	ghToken, repo := need(t, "GITHUB_TOKEN"), need(t, "LIVE_REPO")
	s, pool, w := live(t)
	before, err := s.PoolUsage(t.Context(), pool, time.Now().UTC().Year(), time.Now().UTC().Month())
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("used %.0f of %d sandbox minutes, until %s", before.IncludedUsedMin, before.IncludedMin, time.UnixMilli(before.PeriodEnd).UTC())

	name := liveName()
	var reg struct {
		Runner struct {
			ID int64 `json:"id"`
		} `json:"runner"`
		JIT string `json:"encoded_jit_config"`
	}
	github(t, ghToken, "POST", "/repos/"+repo+"/actions/runners/generate-jitconfig",
		map[string]any{"name": name, "runner_group_id": 1, "labels": []string{"self-hosted", name}}, &reg)
	defer github(t, ghToken, "DELETE", fmt.Sprintf("/repos/%s/actions/runners/%d", repo, reg.Runner.ID), nil, nil)

	set := model.DefaultSettings()
	start := time.Now()
	if err := s.Start(t.Context(), w, engine.RunnerSpec{Name: name, JITConfig: reg.JIT, Image: set.RunnerImage, DindImage: set.DindImage,
		Machine: pool.Standard, Pool: pool.ID}); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer func() {
		if err := s.Remove(t.Context(), w, name); err != nil {
			t.Errorf("remove: %v", err)
		}
	}()
	t.Logf("the script runs after %s", time.Since(start).Round(time.Second))

	var info struct {
		Branch string `json:"default_branch"`
	}
	github(t, ghToken, "GET", "/repos/"+repo, nil, &info)
	github(t, ghToken, "POST", "/repos/"+repo+"/actions/workflows/ci-plane-live.yml/dispatches",
		map[string]any{"ref": info.Branch, "inputs": map[string]string{"label": name}}, nil)

	online := false
	for time.Since(start) < 15*time.Minute {
		time.Sleep(3 * time.Second)
		if !online {
			var x struct {
				Status string `json:"status"`
			}
			github(t, ghToken, "GET", fmt.Sprintf("/repos/%s/actions/runners/%d", repo, reg.Runner.ID), nil, &x)
			if online = x.Status == "online"; online {
				t.Logf("online after %s", time.Since(start).Round(time.Second))
			}
		}
		list, err := s.List(t.Context(), w)
		if err != nil || len(list) != 1 {
			t.Fatalf("list: %+v %v", list, err)
		}
		if list[0].Running {
			continue
		}
		t.Logf("ended after %s with %d", time.Since(start).Round(time.Second), list[0].ExitCode)
		if list[0].ExitCode != 0 || !online {
			t.Fatalf("online %v, exit %d", online, list[0].ExitCode)
		}
		p, _ := s.pending(name)
		token, _ := s.token(1)
		for end := time.Now(); time.Since(end) < 3*time.Minute; time.Sleep(5 * time.Second) {
			var out struct {
				Sandbox sandbox `json:"sandbox"`
			}
			if err := s.call(t.Context(), token, sandboxes+"GetSandbox", ref{p.SandboxID}, &out); err != nil {
				t.Fatal(err)
			}
			if out.Sandbox.ended() {
				t.Logf("the sandbox ended by itself after %s: %+v", time.Since(end).Round(time.Second), out.Sandbox)
				return
			}
		}
		t.Fatal("the sandbox did not end by itself")
	}
	t.Fatal("the runner did not end in time")
}
