// Package depot runs runners of CI-Plane in sandboxes of Depot: the pools of
// kind model.PoolDepot. A sandbox is a machine of its own (a microVM) that
// Depot's API hands out. Starting a runner creates one under the runner's
// name and runs the script in it that starts the runner's containers, the
// same as on a worker. GitHub then gives the job
// to the runner like to any runner with the job's labels: the job does not
// see where it runs. Nothing on Depot ever calls CI-Plane, so these pools
// need neither a repository nor a public address.
package depot

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/saschazesiger/CI-Plane/internal/api"
	"github.com/saschazesiger/CI-Plane/internal/engine"
	"github.com/saschazesiger/CI-Plane/internal/model"
	"github.com/saschazesiger/CI-Plane/internal/secret"
	"github.com/saschazesiger/CI-Plane/internal/store"
)

// runScript runs in a sandbox, from the start of the runner to its end.
//
//go:embed run.sh
var runScript string

var (
	_ engine.Hosts   = (*Service)(nil)
	_ engine.Billing = (*Service)(nil)
	_ api.Depot      = (*Service)(nil)
)

const (
	// resultPath is where the script of a runner says that it runs, and then
	// the exit code of the runner.
	resultPath = "/tmp/ci-plane-exit"
	resultRuns = "running"
	// configEnv is the variable with the runner's configuration.
	configEnv = "CI_PLANE_JITCONFIG"
	// idleMinutes is how long a runner waits for a job before it stops by
	// itself, so that it costs nothing while CI-Plane cannot remove it.
	idleMinutes = 20
	// recent is how long a sandbox that was just created counts as running
	// while Depot does not list it yet, and how long one whose creation was
	// not answered may still appear.
	recent = 2 * time.Minute
	// startMinutes is how long a sandbox lives until its runner is about to
	// start: one that CI-Plane lost sight of before that ends by itself.
	startMinutes = 15
	// bootLimit is how long a sandbox may take to boot. Depot needs a few
	// seconds as a rule.
	bootLimit = 4 * time.Minute
)

// Service runs the runners of the pools on Depot.
type Service struct {
	// APIURL is Depot's API, https://api.depot.dev.
	APIURL string
	// HTTP is the client for every request to Depot.
	HTTP *http.Client
	// Script returns the shell script that starts the containers of a
	// runner, the same one a worker gets. It reads the runner's
	// configuration as the first line of its input.
	Script func(engine.RunnerSpec) string

	st   *store.Store
	box  *secret.Box
	logf func(string, ...any)
	now  func() time.Time
	poll time.Duration // between two looks at a sandbox that boots

	mu       sync.Mutex
	starting map[string]bool // runners whose sandbox is being started
}

// New creates the service.
func New(st *store.Store, box *secret.Box, logf func(string, ...any)) *Service {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	return &Service{
		APIURL: "https://api.depot.dev",
		HTTP:   &http.Client{},
		st:     st, box: box, logf: logf, now: time.Now, poll: time.Second,
		starting: map[string]bool{},
	}
}

func pendingName(runner string) string { return "depot:runner:" + runner }

// pending is a runner on Depot, stored from just before its sandbox is
// created until it is removed. The runner's configuration is not in it: a
// start that was interrupted registers the runner anew.
type pending struct {
	At        int64  `json:"at"` // when the sandbox was created, Unix ms
	AccountID int64  `json:"accountId"`
	SandboxID string `json:"sandboxId"` // empty until Depot said it
	Command   string `json:"command"`   // the runner's script, as Depot names it
	// Launching is stored just before the runner's script is started, and
	// Started once Depot has said that it runs.
	Launching bool `json:"launching"`
	Started   bool `json:"started"`
}

func (s *Service) pending(name string) (pending, bool) {
	var p pending
	err := s.st.View(func(tx *store.Tx) error { return tx.GetJSON(pendingName(name), &p) })
	return p, err == nil
}

func (s *Service) savePending(name string, p pending) error {
	b, _ := json.Marshal(p)
	return s.st.Tx(func(tx *store.Tx) error { return tx.Set(pendingName(name), b) })
}

func (s *Service) drop(name string) error {
	return s.st.Tx(func(tx *store.Tx) error { return tx.Delete(pendingName(name)) })
}

// errNoToken says that an organisation on Depot is not connected any more.
var errNoToken = errors.New("no organisation on Depot is connected: enter an API token of the organisation on the Pools page")

// token is the API token of an organisation on Depot.
func (s *Service) token(accountID int64) (string, error) {
	var tok []byte
	err := s.st.View(func(tx *store.Tx) error {
		var err error
		tok, err = s.box.Get(tx, api.DepotTokenName(accountID))
		return err
	})
	if errors.Is(err, store.ErrNotFound) || err == nil && len(tok) == 0 {
		return "", errNoToken
	}
	if err != nil {
		return "", fmt.Errorf("the token of Depot cannot be read: %w", err)
	}
	return string(tok), nil
}

// Start implements engine.Hosts: it creates a sandbox for the runner and
// starts the runner in it. A sandbox left of an earlier start under the same
// name is ended first, so it can be repeated.
func (s *Service) Start(ctx context.Context, w model.Worker, spec engine.RunnerSpec) error {
	var pool model.Pool
	if err := s.st.View(func(tx *store.Tx) error {
		var err error
		pool, err = tx.Pool(spec.Pool)
		return err
	}); err != nil {
		return fmt.Errorf("the pool of the runner is gone: %w", err)
	}
	machine, ok := model.ParseDepotMachine(spec.Machine)
	if !ok {
		return errors.New("the pool has no sandbox size for a job of this size; enter one on the Pools page, like 2x8")
	}
	if s.Script == nil {
		return errors.New("runners on Depot are not available here")
	}
	token, err := s.token(pool.Depot.AccountID)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.starting[spec.Name] = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.starting, spec.Name)
		s.mu.Unlock()
	}()
	if err := s.Remove(ctx, w, spec.Name); err != nil {
		return err
	}
	// The intent first: the sandbox may exist although its answer is lost.
	// It is found by its name then.
	p := pending{At: s.now().UnixMilli(), AccountID: pool.Depot.AccountID}
	if err := s.savePending(spec.Name, p); err != nil {
		return err
	}
	if err := s.start(ctx, token, pool, machine, spec, p); err != nil {
		// A sandbox that runs no runner costs money until it ends by
		// itself. If it cannot be ended now, the engine removes the runner
		// and with it what is left here.
		clean, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if err := s.Remove(clean, w, spec.Name); err != nil {
			s.logf("depot: end the sandbox of %s after a failed start: %v", spec.Name, err)
		}
		if refused(err) {
			return fmt.Errorf("Depot refused the token of the pool (%w); enter a new API token of the organisation on the Pools page", err)
		}
		return passing(err)
	}
	s.logf("depot: the runner %s started in a sandbox with %d CPUs and %d GB", spec.Name, machine.CPUs, machine.MemGB)
	return nil
}

// start creates the sandbox of a runner, waits until it has booted, and
// starts the runner in it.
func (s *Service) start(ctx context.Context, token string, pool model.Pool, m model.DepotMachine, spec engine.RunnerSpec, p pending) error {
	arch := "ARCHITECTURE_AMD64"
	if m.ARM {
		arch = "ARCHITECTURE_ARM64"
	}
	var out struct {
		Sandbox sandbox `json:"sandbox"`
	}
	if err := s.call(ctx, token, sandboxes+"CreateSandbox", map[string]any{
		"name":           spec.Name,
		"resources":      map[string]int{"vcpus": m.CPUs, "memoryMb": m.MemGB * 1024},
		"architecture":   arch,
		"timeoutMinutes": startMinutes,
		// The job gets what it gets on a worker: neither the tailnet of the
		// organisation on Depot nor its cache.
		"disableTailnet":    true,
		"disableDepotCache": true,
	}, &out); err != nil {
		if codeOf(err) != "" && !errors.Is(passing(err), engine.ErrPassing) {
			// Refused: there is nothing to look for.
			if err := s.drop(spec.Name); err != nil {
				return err
			}
		}
		return fmt.Errorf("Depot created no sandbox for the runner: %w", err)
	}
	if out.Sandbox.ID == "" {
		return errors.New("Depot did not say which sandbox it created for the runner")
	}
	p.SandboxID = out.Sandbox.ID
	if err := s.savePending(spec.Name, p); err != nil {
		return err
	}
	if err := s.booted(ctx, token, out.Sandbox); err != nil {
		return err
	}
	// From here on the sandbox may run a job: it lives as long as a job may
	// take, and the intent says that the runner may be there although the
	// answer is lost.
	if err := s.call(ctx, token, sandboxes+"SetSandboxTimeout", map[string]any{"sandbox": ref{p.SandboxID}, "timeoutMinutes": pool.RunLimit()}, nil); err != nil {
		return fmt.Errorf("the sandbox could not be kept for as long as a job may take: %w", err)
	}
	p.Launching = true
	if err := s.savePending(spec.Name, p); err != nil {
		return err
	}
	// The configuration as a variable: it would show in the process list as
	// an argument, and in the logs of the sandbox on Depot as a file.
	var err error
	if p.Command, err = s.run(ctx, token, p.SandboxID, map[string]string{configEnv: spec.JITConfig},
		"/bin/sh", "-c", runScript, "ci-plane", spec.Name, s.Script(spec), strconv.Itoa(idleMinutes)); err != nil {
		return fmt.Errorf("the runner could not be started in the sandbox: %w", err)
	}
	p.Started = true
	return s.savePending(spec.Name, p)
}

// booted waits until a sandbox takes commands.
func (s *Service) booted(ctx context.Context, token string, b sandbox) error {
	ctx, cancel := context.WithTimeout(ctx, bootLimit)
	defer cancel()
	for {
		switch {
		case b.Status == statusRunning:
			return nil
		case b.ended():
			why := strings.TrimRight(short(b.Error), ".")
			if why == "" {
				why = "Depot does not say why"
			}
			return &apiError{Code: "failed_precondition", Message: "the sandbox ended before it ran: " + why}
		}
		select {
		case <-ctx.Done():
			return errors.New("the sandbox on Depot did not boot in time")
		case <-time.After(s.poll):
		}
		var out struct {
			Sandbox sandbox `json:"sandbox"`
		}
		if err := s.call(ctx, token, sandboxes+"GetSandbox", ref{b.ID}, &out); err != nil {
			return fmt.Errorf("Depot could not be asked about the sandbox of the runner: %w", err)
		}
		b.Status, b.Error = out.Sandbox.Status, out.Sandbox.Error
	}
}

// Remove implements engine.Hosts: the sandbox of the runner is ended if it
// still runs, and the runner is forgotten. A runner CI-Plane did not start
// on Depot is none of its business here.
func (s *Service) Remove(ctx context.Context, _ model.Worker, name string) error {
	p, ok := s.pending(name)
	if !ok {
		return nil
	}
	token, err := s.token(p.AccountID)
	if errors.Is(err, errNoToken) {
		// Nothing can be ended without a token. The registration is gone,
		// so the sandbox has no runner to run and ends by itself.
		return s.drop(name)
	}
	if err != nil {
		return err
	}
	ids := []string{p.SandboxID}
	if p.SandboxID == "" {
		// Its creation was interrupted: if it happened, the sandbox has the
		// name of the runner.
		if ids, err = s.byName(ctx, token, name, p); err != nil {
			return passing(fmt.Errorf("cannot look for the sandbox of the runner on Depot: %w", err))
		}
		if len(ids) == 0 && s.now().Sub(time.UnixMilli(p.At)) < recent {
			// Depot did not answer whether it creates one: it may still
			// appear.
			return passingErr{errors.New("Depot did not say whether it created a sandbox for the runner; CI-Plane looks again")}
		}
	}
	for _, id := range ids {
		if err := s.kill(ctx, token, id); err != nil {
			return passing(fmt.Errorf("cannot end the sandbox of the runner on Depot: %w", err))
		}
	}
	return s.drop(name)
}

// byName finds the sandboxes of a runner that have not ended.
func (s *Service) byName(ctx context.Context, token, name string, p pending) ([]string, error) {
	list, err := s.list(ctx, token, time.UnixMilli(p.At).Add(-recent))
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, b := range list {
		if b.Name == name && !b.ended() {
			ids = append(ids, b.ID)
		}
	}
	return ids, nil
}

// List implements engine.Hosts: the sandboxes of the runners CI-Plane
// started on Depot, as the runners they run. An organisation that cannot be
// asked has its runners count as running: none of them must be judged gone
// because Depot does not answer.
func (s *Service) List(ctx context.Context, _ model.Worker) ([]engine.Container, error) {
	type entry struct {
		name string
		p    pending
	}
	var keys []string
	if err := s.st.View(func(tx *store.Tx) error {
		var err error
		keys, err = tx.Keys(pendingName(""))
		return err
	}); err != nil {
		return nil, err
	}
	byAccount := map[int64][]entry{}
	out := []engine.Container{}
	for _, k := range keys {
		name := strings.TrimPrefix(k, pendingName(""))
		p, ok := s.pending(name)
		if !ok {
			continue
		}
		s.mu.Lock()
		starting := s.starting[name]
		s.mu.Unlock()
		switch {
		case starting:
			out = append(out, engine.Container{Runner: name, Running: true})
		case !p.Launching:
			// The start was interrupted: whatever sandbox there is runs no
			// runner. Starting it again ends that one first.
			out = append(out, engine.Container{Runner: name, ExitCode: 1})
		default:
			byAccount[p.AccountID] = append(byAccount[p.AccountID], entry{name, p})
		}
	}
	for id, entries := range byAccount {
		oldest := entries[0].p.At
		for _, e := range entries {
			oldest = min(oldest, e.p.At)
		}
		var list []sandbox
		token, err := s.token(id)
		if err == nil {
			list, err = s.list(ctx, token, time.UnixMilli(oldest).Add(-recent))
		}
		if err != nil {
			s.logf("depot: list the sandboxes: %v", err)
		}
		have := map[string]sandbox{}
		for _, b := range list {
			have[b.ID] = b
		}
		for _, e := range entries {
			c := engine.Container{Runner: e.name, Running: true}
			b, ok := have[e.p.SandboxID]
			switch {
			case err != nil:
			case !ok || b.ended():
				c.Running, c.ExitCode, c.Why = s.gone(ctx, token, e.name, e.p)
			case b.Status == statusRunning:
				if c.Running, c.ExitCode = s.state(ctx, token, b.ID, e.p.Started); !c.Running && c.ExitCode != 0 {
					lines, _ := s.output(ctx, token, b.ID, e.p.Command)
					c.Why, _, _ = verdict(e.name, lines)
				}
			}
			out = append(out, c)
		}
	}
	return out, nil
}

// state is whether the runner in a sandbox that runs still runs, and if
// not, how it ended: its script says both in a file. started is false if
// CI-Plane went away before Depot said that the script runs: it does not if
// the file is not there, as the script writes it first.
func (s *Service) state(ctx context.Context, token, id string, started bool) (running bool, exit int) {
	b, ok, err := s.readFile(ctx, token, id, resultPath)
	if err != nil {
		s.logf("depot: read the result in sandbox %s: %v", id, err)
		return true, 0
	}
	if !ok {
		if started {
			return true, 0
		}
		return false, 1
	}
	text := strings.TrimSpace(string(b))
	if text == resultRuns {
		return true, 0
	}
	code, err := strconv.Atoi(text)
	if err != nil {
		code = 1
	}
	return false, code
}

// gone is how a runner ended whose sandbox Depot does not list, as it does
// not list one that has ended. A sandbox ends by itself after its runner,
// and counts as failed then, however the runner ended: the last line of the
// script says it. Without one, the sandbox ended under the runner.
func (s *Service) gone(ctx context.Context, token, name string, p pending) (running bool, exit int, why string) {
	var out struct {
		Sandbox sandbox `json:"sandbox"`
	}
	err := s.call(ctx, token, sandboxes+"GetSandbox", ref{p.SandboxID}, &out)
	switch {
	case codeOf(err) == "not_found":
		return s.now().Sub(time.UnixMilli(p.At)) < recent, 1, ""
	case err != nil:
		s.logf("depot: look at sandbox %s: %v", p.SandboxID, err)
		return true, 0, ""
	case !out.Sandbox.ended():
		return true, 0, ""
	}
	lines, err := s.output(ctx, token, p.SandboxID, p.Command)
	if err != nil && errors.Is(passing(err), engine.ErrPassing) {
		s.logf("depot: read the logs of sandbox %s: %v", p.SandboxID, err)
		return true, 0, ""
	}
	why, code, ok := verdict(name, lines)
	if !ok {
		return false, 1, "" // ended from outside: the lines do not say why
	}
	return false, code, why
}

// verdict is the exit code of a runner that its script named in its last
// line, and the line before, which says why if it is not 0: the person
// cannot look at the logs of a sandbox on Depot's pages.
func verdict(name string, lines []string) (why string, code int, ok bool) {
	for i := len(lines) - 1; i >= 0; i-- {
		text, found := strings.CutPrefix(strings.TrimSpace(lines[i]), "The runner "+name+" ended with code ")
		if !found {
			continue
		}
		code, err := strconv.Atoi(text)
		if err != nil {
			continue
		}
		for i--; i >= 0 && why == "" && code != 0; i-- {
			why = short(lines[i])
		}
		return why, code, true
	}
	return "", 0, false
}

// Status implements engine.Hosts. Nothing has to reach CI-Plane from
// outside, so Depot is always there; whether a sandbox starts shows when it
// is tried.
func (s *Service) Status(int64) engine.WorkerStatus {
	return engine.WorkerStatus{Connected: true, At: s.now().UnixMilli()}
}

// Org implements api.Depot: the organisation on Depot a token belongs to.
func (s *Service) Org(ctx context.Context, token string) (api.DepotAccount, error) {
	var out api.DepotAccount
	if err := s.may(ctx, token); err != nil {
		return out, err
	}
	// Depot names the organisation of such a token only with its projects:
	// ListOrganizations is for the tokens of people.
	var list struct {
		Projects []struct {
			OrgID string `json:"organizationId"`
		} `json:"projects"`
	}
	if err := s.call(ctx, token, projects+"ListProjects", struct{}{}, &list); err != nil {
		return out, fmt.Errorf("Depot could not say which organisation the token belongs to: %w", err)
	}
	for _, p := range list.Projects {
		if out.OrgID != "" && out.OrgID != p.OrgID {
			return api.DepotAccount{}, bad("This token reaches several organisations on Depot. Create one under Settings, API Tokens of the organisation, and enter it here")
		}
		out.OrgID = p.OrgID
	}
	if out.OrgID == "" {
		return out, bad("Depot says which organisation a token belongs to only once it has a project. Create one on Depot under Projects, New project (it costs nothing while it is not used), and try again")
	}
	return out, nil
}

// bad is an error about a token.
func bad(msg string) error { return api.FieldError{Field: "depotToken", Message: msg} }

// may says what is wrong with a token for what CI-Plane does with it:
// sandboxes, and reading the usage.
func (s *Service) may(ctx context.Context, token string) error {
	if strings.HasPrefix(token, "depot_project_") {
		return bad("This is the token of a project, which may only build images. Create a token of the organisation on Depot under Settings, API Tokens, and enter that one")
	}
	if _, err := s.page(ctx, token); err != nil {
		if refused(err) {
			return bad("Depot does not accept this token. Create an API token of the organisation on Depot under Settings, API Tokens, and enter it here")
		}
		return fmt.Errorf("Depot could not be asked about the token: %w", err)
	}
	if _, err := s.period(ctx, token); err != nil {
		if refused(err) {
			return bad("Depot does not let this token read the usage. Create an API token of the organisation on Depot under Settings, API Tokens, and enter it here")
		}
		return fmt.Errorf("Depot could not be asked about the usage: %w", err)
	}
	return nil
}

// page asks for one sandbox, to see whether a token may.
func (s *Service) page(ctx context.Context, token string) (n int, err error) {
	var out struct {
		Sandboxes []sandbox `json:"sandboxes"`
	}
	err = s.call(ctx, token, sandboxes+"ListSandboxes", map[string]int{"pageSize": 1}, &out)
	return len(out.Sandboxes), err
}

// Check implements api.Depot: it says what keeps a pool from working.
func (s *Service) Check(ctx context.Context, pool model.Pool) api.RelayCheck {
	out := api.RelayCheck{Problems: []string{}}
	token, err := s.token(pool.Depot.AccountID)
	if err == nil {
		err = s.may(ctx, token)
	}
	if err != nil {
		msg := strings.TrimRight(err.Error(), ".")
		out.Problems = append(out.Problems, strings.ToUpper(msg[:1])+msg[1:]+".")
	}
	return out
}

// period is what an organisation used in Depot's current billing period.
type period struct {
	End     time.Time `json:"periodEnd"`
	Minutes float64   `json:"-"` // of sandboxes, counted at 2 CPUs
}

func (s *Service) period(ctx context.Context, token string) (period, error) {
	var out struct {
		period
		SandboxMinutes json.Number `json:"sandboxMinutes"`
	}
	if err := s.call(ctx, token, usage+"GetCurrentPeriodUsage", struct{}{}, &out); err != nil {
		return period{}, err
	}
	if out.SandboxMinutes != "" {
		m, err := out.SandboxMinutes.Float64()
		if err != nil {
			return period{}, fmt.Errorf("Depot's answer is not understood: %w", err)
		}
		out.Minutes = m
	}
	return out.period, nil
}

// PoolUsage implements engine.Billing: the sandbox minutes the pool's
// organisation used in Depot's current billing period, by its other
// sandboxes and Depot CI too, next to those its plan includes.
func (s *Service) PoolUsage(ctx context.Context, p model.Pool, year int, month time.Month) (model.PoolUsage, error) {
	u := model.PoolUsage{Month: fmt.Sprintf("%04d-%02d", year, int(month)), Plan: p.Depot.Plan, IncludedMin: model.DepotIncluded(p.Depot.Plan)}
	token, err := s.token(p.Depot.AccountID)
	if err != nil {
		return u, err
	}
	now, err := s.period(ctx, token)
	if err != nil {
		return u, fmt.Errorf("Depot did not say the sandbox minutes used: %w", err)
	}
	u.IncludedUsedMin = now.Minutes
	if !now.End.IsZero() {
		u.PeriodEnd = now.End.UnixMilli()
	}
	return u, nil
}
