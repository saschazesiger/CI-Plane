// Package circleci runs runners of CI-Plane on machines of CircleCI. It is a
// provider of pools (package provider); about.go describes it. Starting a
// runner triggers a pipeline of
// the pool's CircleCI project with the runner's name; its one job proves
// with its OIDC token which pipeline it is and collects the runner's
// configuration and the script that starts its containers (ServeHTTP), the
// same as on a worker. GitHub then gives the job to the runner like to any
// runner with the job's labels: the job does not see where it runs.
package circleci

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/saschazesiger/CI-Plane/internal/model"
	"github.com/saschazesiger/CI-Plane/internal/provider"
	"github.com/saschazesiger/CI-Plane/internal/secret"
	"github.com/saschazesiger/CI-Plane/internal/store"
)

// ConfigYAML is the CircleCI config the person adds to the project of a
// pool, as .circleci/config.yml. Runners go only to pipelines that ran it
// as it is.
//
//go:embed config.yml
var ConfigYAML string

const (
	// recent is how long a pipeline that was just triggered counts as
	// running while CircleCI shows no workflow of it yet.
	recent = 3 * time.Minute
	// recollect is how long the job that collected a runner may collect it
	// again, in case the answer was lost on the way.
	recollect = 5 * time.Minute
)

// Service runs the runners of the CircleCI pools.
type Service struct {
	// APIURL is CircleCI's API, https://circleci.com/api/v2.
	APIURL string
	// HTTP is the client for every request to CircleCI.
	HTTP *http.Client
	// PublicURL returns the address under which CircleCI reaches CI-Plane,
	// or "" while there is none (no tunnel, or it is down).
	PublicURL func() string
	// Script returns the shell script that starts the containers of a
	// runner, the same one a worker gets. It reads the runner's
	// configuration as the first line of its input.
	Script func(provider.RunnerSpec) string
	// WriteFile writes a file of CI-Plane's into the repository of a pool
	// through the app of an account for runners; replace says whether a
	// different file there may be replaced.
	WriteFile func(ctx context.Context, accountID int64, repo, path, content, what string, replace func(old string) bool) error

	st   *store.Store
	box  *secret.Box
	logf func(string, ...any)
	now  func() time.Time
	oidc *verifier

	mu       sync.Mutex
	starting map[string]bool // runners whose pipeline is being triggered
}

// New creates the service.
func New(st *store.Store, box *secret.Box, publicURL func() string, logf func(string, ...any)) *Service {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	s := &Service{
		APIURL:    "https://circleci.com/api/v2",
		HTTP:      &http.Client{Timeout: 30 * time.Second},
		PublicURL: publicURL,
		st:        st, box: box, logf: logf, now: time.Now,
		starting: map[string]bool{},
	}
	s.oidc = newVerifier("https://oidc.circleci.com", s.HTTP, func() time.Time { return s.now() })
	return s
}

func pendingName(runner string) string { return "circleci:runner:" + runner }

// pending is a runner on CircleCI, stored sealed from just before its
// pipeline is triggered until it is removed.
type pending struct {
	JITConfig  string `json:"jitconfig"`
	At         int64  `json:"at"` // when the pipeline was triggered, Unix ms
	PoolID     int64  `json:"poolId"`
	Project    string `json:"project"`   // slug of the project the pipeline runs in
	ProjectID  string `json:"projectId"` // CircleCI's id of that project
	Machine    string `json:"machine"`   // resource class
	Image      string `json:"image"`     // of the runner
	DindImage  string `json:"dindImage"` // of its Docker daemon
	PipelineID string `json:"pipelineId"`
	// CollectedBy is the job that collected the runner, and when.
	CollectedBy string `json:"collectedBy"`
	CollectedAt int64  `json:"collectedAt"`
}

func (s *Service) pending(name string) (pending, bool) {
	var p pending
	ok := false
	_ = s.st.View(func(tx *store.Tx) error {
		b, err := s.box.Get(tx, pendingName(name))
		if err == nil && json.Unmarshal(b, &p) == nil {
			ok = true
		}
		return nil
	})
	return p, ok
}

func (s *Service) savePending(name string, p pending) error {
	b, _ := json.Marshal(p)
	return s.st.Tx(func(tx *store.Tx) error { return s.box.Put(tx, pendingName(name), b) })
}

func (s *Service) drop(name string) {
	_ = s.st.Tx(func(tx *store.Tx) error { return s.box.Drop(tx, pendingName(name)) })
}

// token is the API token a pool uses.
func (s *Service) token(poolID int64) (string, error) {
	var pool model.Pool
	if err := s.st.View(func(tx *store.Tx) error {
		var err error
		pool, err = tx.Pool(poolID)
		return err
	}); err != nil {
		return "", err
	}
	return provider.Token(s.st, s.box, pool.ConnectionID)
}

func (s *Service) base() string {
	if s.PublicURL == nil {
		return ""
	}
	return strings.TrimRight(s.PublicURL(), "/")
}

// Start implements provider.Hosts: it triggers a pipeline of the pool's
// project for the runner. A pipeline left of an earlier start under the
// same name is cancelled first, so it can be repeated.
func (s *Service) Start(ctx context.Context, _ model.Worker, spec provider.RunnerSpec) error {
	var pool model.Pool
	if err := s.st.View(func(tx *store.Tx) error {
		var err error
		pool, err = tx.Pool(spec.Pool)
		return err
	}); err != nil {
		return fmt.Errorf("the pool of the runner is gone: %w", err)
	}
	c := targetOf(pool)
	switch {
	case c.Project == "":
		return errors.New("the pool has no CircleCI project; enter one on the Pools page")
	case c.ProjectID == "" || c.OrgID == "":
		return errors.New("CI-Plane does not know the ids of the CircleCI project yet; enter its API token again on the Pools page")
	case spec.Machine == "":
		return errors.New("the pool has no resource class for a job of this size; enter one on the Pools page")
	}
	token, err := provider.Token(s.st, s.box, pool.ConnectionID)
	if err != nil {
		return err
	}
	base := s.base()
	if !strings.HasPrefix(base, "https://") {
		return provider.Passing(errors.New("the Cloudflare tunnel is not connected, so the pipeline on CircleCI could not reach CI-Plane; check it under Settings"))
	}
	if old, ok := s.pending(spec.Name); ok && old.PipelineID != "" {
		if err := s.stop(ctx, old, token, false); err != nil {
			return err
		}
	}
	path, err := projectPath(c.Project)
	if err != nil {
		return err
	}
	p := pending{JITConfig: spec.JITConfig, At: s.now().UnixMilli(), PoolID: pool.ID, Project: c.Project, ProjectID: c.ProjectID,
		Machine: spec.Machine, Image: spec.Image, DindImage: spec.DindImage}
	// The intent first: the pipeline may run before its id comes back.
	if err := s.savePending(spec.Name, p); err != nil {
		return err
	}
	params := map[string]string{"runner": spec.Name, "url": base, "machine": spec.Machine}
	var body any = map[string]any{"branch": c.Branch, "parameters": params}
	if c.Branch == "" {
		body = map[string]any{"parameters": params}
	}
	trigger := path + "/pipeline"
	if c.DefinitionID != "" {
		trigger = path + "/pipeline/run"
		b := map[string]any{"definition_id": c.DefinitionID, "parameters": params}
		if c.Branch != "" {
			b["config"] = map[string]string{"branch": c.Branch}
			b["checkout"] = map[string]string{"branch": c.Branch}
		}
		body = b
	}
	s.mu.Lock()
	s.starting[spec.Name] = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.starting, spec.Name)
		s.mu.Unlock()
	}()
	var out pipeline
	// Once: a trigger that is repeated starts two pipelines. If the answer
	// is lost, the engine starts again, which cancels nothing it does not
	// know: the lost pipeline gets no runner and ends by itself.
	status, err := s.call(ctx, token, http.MethodPost, trigger, body, &out)
	if err == nil && (status != http.StatusCreated && status != http.StatusOK || out.ID == "") {
		err = errors.New("CircleCI started no pipeline: the project may skip pipelines for this commit, or the config has no workflow for CI-Plane")
	}
	if err != nil {
		s.drop(spec.Name)
		switch statusOf(err) {
		case http.StatusUnauthorized, http.StatusForbidden:
			return fmt.Errorf("CircleCI refused the token of the pool (%w); enter a new personal API token on the Pools page", err)
		case http.StatusNotFound:
			return fmt.Errorf("CircleCI does not know the project %s, or the token may not see it (%w); check the project on the Pools page", c.Project, err)
		case http.StatusBadRequest, http.StatusUnprocessableEntity:
			return fmt.Errorf("CircleCI did not start a pipeline in %s: %w. Replace .circleci/config.yml with the one the pool shows on the Pools page", c.Project, err)
		}
		return passing(fmt.Errorf("CircleCI did not start a pipeline in %s: %w", c.Project, err))
	}
	p.PipelineID = out.ID
	if err := s.savePending(spec.Name, p); err != nil {
		return err
	}
	s.logf("circleci: pipeline %d of %s runs the runner %s", out.Number, c.Project, spec.Name)
	return nil
}

// stop cancels the workflows of a runner's pipeline that have not ended.
// With wait, a pipeline that was just triggered and shows no workflow yet
// makes stop fail, so that it is tried again: there is nothing to cancel
// yet.
func (s *Service) stop(ctx context.Context, p pending, token string, wait bool) error {
	wfs, err := s.workflows(ctx, token, p.PipelineID)
	switch {
	case statusOf(err) == http.StatusNotFound && wait && s.now().Sub(time.UnixMilli(p.At)) < recent:
		// CircleCI does not know a pipeline for a moment after it was
		// triggered: it cannot be cancelled yet.
		return provider.Passing(errors.New("the pipeline of the runner does not show on CircleCI yet"))
	case statusOf(err) == http.StatusNotFound:
		return nil // the pipeline is gone
	case err != nil:
		return passing(fmt.Errorf("cannot ask CircleCI about the pipeline of the runner: %w", err))
	}
	for _, w := range wfs {
		if ended, _ := w.ended(); ended {
			continue
		}
		_, err := s.call(ctx, token, http.MethodPost, "/workflow/"+url.PathEscape(w.ID)+"/cancel", nil, nil)
		if err != nil && statusOf(err) != http.StatusNotFound && statusOf(err) != http.StatusConflict {
			return passing(fmt.Errorf("cannot cancel the pipeline of the runner on CircleCI: %w", err))
		}
	}
	if wait && len(wfs) == 0 && s.now().Sub(time.UnixMilli(p.At)) < recent {
		return provider.Passing(errors.New("the pipeline of the runner shows no workflow on CircleCI yet"))
	}
	return nil
}

// Remove implements provider.Hosts: the pipeline of the runner is cancelled if
// it still runs, and the runner is forgotten. A runner CI-Plane did not
// start on CircleCI is none of its business here.
func (s *Service) Remove(ctx context.Context, _ model.Worker, name string) error {
	p, ok := s.pending(name)
	if !ok {
		return nil
	}
	if p.PipelineID != "" {
		token, err := s.token(p.PoolID)
		if err != nil {
			// Without a token nothing can be cancelled. The registration is
			// gone, so the pipeline has no runner to run and ends by itself.
			s.drop(name)
			return nil
		}
		if err := s.stop(ctx, p, token, true); err != nil {
			return err
		}
	}
	s.drop(name)
	return nil
}

// List implements provider.Hosts: the pipelines of the runners CI-Plane
// started on CircleCI, as the runners they run. A pipeline whose workflow
// succeeded is a runner that exited by itself.
func (s *Service) List(ctx context.Context, _ model.Worker) ([]provider.Container, error) {
	var keys []string
	if err := s.st.View(func(tx *store.Tx) error {
		var err error
		keys, err = tx.Keys("secret:" + pendingName(""))
		return err
	}); err != nil {
		return nil, err
	}
	tokens := map[int64]string{}
	out := []provider.Container{}
	for _, k := range keys {
		name := strings.TrimPrefix(k, "secret:"+pendingName(""))
		p, ok := s.pending(name)
		if !ok {
			continue
		}
		c := provider.Container{Runner: name, Running: true}
		young := s.now().Sub(time.UnixMilli(p.At)) < recent
		s.mu.Lock()
		starting := s.starting[name]
		s.mu.Unlock()
		switch {
		case p.PipelineID == "" && (young || starting):
			// Being triggered right now.
		case p.PipelineID == "":
			// Triggering it failed while CI-Plane went away: no pipeline.
			c.Running, c.ExitCode = false, 1
		default:
			tok, ok := tokens[p.PoolID]
			if !ok {
				t, err := s.token(p.PoolID)
				if err != nil {
					// Nothing can be asked: the runner is judged by its
					// job, or by the timeouts of the engine.
					out = append(out, c)
					continue
				}
				tok, tokens[p.PoolID] = t, t
			}
			c.Running, c.ExitCode = s.state(ctx, tok, p, young)
		}
		out = append(out, c)
	}
	return out, nil
}

// state is whether the pipeline of a runner still runs, and if not, how it
// ended. One that cannot be asked about counts as running: one pipeline
// CircleCI does not answer about must not have its runner judged gone.
func (s *Service) state(ctx context.Context, token string, p pending, young bool) (running bool, exit int) {
	wfs, err := s.workflows(ctx, token, p.PipelineID)
	if statusOf(err) == http.StatusNotFound {
		// CircleCI does not know a pipeline for a moment after it was
		// triggered.
		if young {
			return true, 0
		}
		return false, 1
	}
	if err != nil {
		s.logf("circleci: workflows of pipeline %s: %v", p.PipelineID, err)
		return true, 0
	}
	if len(wfs) == 0 {
		if young {
			return true, 0
		}
		// No workflow: the config did not run CI-Plane's (an error in it,
		// or another config). The pipeline's errors say why.
		var pl pipeline
		if _, err := s.call(ctx, token, http.MethodGet, "/pipeline/"+url.PathEscape(p.PipelineID), nil, &pl); err == nil && len(pl.Errors) > 0 {
			s.logf("circleci: pipeline %s of %s: %s", p.PipelineID, p.Project, pl.Errors[0].Message)
		}
		return false, 1
	}
	exit = 0
	for _, w := range wfs {
		ended, ok := w.ended()
		if !ended {
			return true, 0
		}
		if !ok {
			exit = 1
		}
	}
	return false, exit
}

// Status implements provider.Hosts. CircleCI is there while CI-Plane can be
// reached from outside; whether a pipeline runs shows when it is tried.
func (s *Service) Status(int64) provider.Status {
	if !strings.HasPrefix(s.base(), "https://") {
		return provider.Status{Error: "the Cloudflare tunnel is not connected, so pipelines on CircleCI could not reach CI-Plane"}
	}
	return provider.Status{Connected: true, At: s.now().UnixMilli()}
}

// uuidRe is an id of CircleCI.
var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// badToken is what to do about a token CircleCI does not accept.
var badToken = provider.FieldError{Field: provider.FieldToken,
	Message: "CircleCI does not accept this token. Create a personal API token under User Settings, Personal API Tokens on CircleCI, and enter it here"}

// Connect implements provider.Connector: the person of CircleCI a token
// belongs to, and the organisations there they see.
func (s *Service) Connect(ctx context.Context, token string) (model.Connection, error) {
	var out model.Connection
	login, err := s.login(ctx, token)
	if err != nil {
		return out, err
	}
	var orgs []struct {
		Slug string `json:"slug"`
	}
	if _, err := s.call(ctx, token, http.MethodGet, "/me/collaborations", nil, &orgs); err != nil {
		return out, fmt.Errorf("CircleCI could not say which organisations the token sees: %w", err)
	}
	out.ExternalID, out.Name = login, login
	for _, o := range orgs {
		if o.Slug != "" {
			out.Scopes = append(out.Scopes, o.Slug)
		}
	}
	return out, nil
}

// login is the person of CircleCI a token belongs to.
func (s *Service) login(ctx context.Context, token string) (string, error) {
	var me struct {
		Login string `json:"login"`
	}
	if _, err := s.call(ctx, token, http.MethodGet, "/me", nil, &me); err != nil {
		if st := statusOf(err); st == http.StatusUnauthorized || st == http.StatusForbidden || st == http.StatusNotFound {
			return "", badToken
		}
		return "", fmt.Errorf("CircleCI could not be asked about the token: %w", err)
	}
	if me.Login == "" {
		return "", errors.New("CircleCI did not say whose token this is")
	}
	return me.Login, nil
}

// target is where the runners of a pool start: a pipeline of a project on
// CircleCI whose config is CI-Plane's.
type target struct {
	// Project is its slug as CircleCI's API names it, like
	// gh/acme/ci-plane-relay, or circleci/<organization id>/<project id>
	// for a project connected through CircleCI's GitHub App.
	Project string
	// DefinitionID is the pipeline definition that starts the runners;
	// needed for projects whose slug starts with circleci/. Empty: the
	// project's default pipeline.
	DefinitionID string
	Branch       string // with the config; empty: the default branch
	// OrgID and ProjectID are CircleCI's ids of both: the OIDC tokens of
	// the project's jobs name them.
	OrgID, ProjectID string
}

func targetOf(p model.Pool) target {
	c := p.Config
	return target{Project: c[fieldProject], DefinitionID: c[fieldDefinition], Branch: c[fieldBranch], OrgID: c[noteOrg], ProjectID: c[noteProject]}
}

// config is the target as the pool keeps it.
func (t target) config() map[string]string {
	out := map[string]string{}
	for k, v := range map[string]string{fieldProject: t.Project, fieldDefinition: t.DefinitionID, fieldBranch: t.Branch, noteOrg: t.OrgID, noteProject: t.ProjectID} {
		if v != "" {
			out[k] = v
		}
	}
	return out
}

// Prepare implements provider.Preparer. The repository of a pool gets
// CI-Plane's config and is set up as a project on CircleCI; a project the
// person set up (without a repository here) is taken as it is. Either way
// its ids are read.
func (s *Service) Prepare(ctx context.Context, p model.Pool, token string) (model.Pool, error) {
	t := targetOf(p)
	t.DefinitionID = strings.ToLower(t.DefinitionID)
	if p.Repo != "" {
		// The config first: following the repository on CircleCI starts a
		// pipeline of what is there.
		if s.WriteFile == nil {
			return p, errors.New("CI-Plane cannot write to repositories here")
		}
		if err := s.WriteFile(ctx, p.AccountID, p.Repo, configPath, ConfigYAML, "CI-Plane's config for CircleCI", ours); err != nil {
			return p, provider.FieldError{Field: "repo", Message: err.Error()}
		}
		// A project connected through CircleCI's GitHub App has a slug of
		// its own, and is not set up by following it.
		if !strings.HasPrefix(t.Project, "circleci/") {
			if err := s.follow(ctx, p.Repo, token); err != nil {
				return p, err
			}
			t.Project = "gh/" + p.Repo
		}
	}
	t, err := s.lookup(ctx, t, token)
	if err != nil {
		return p, err
	}
	p.Config = t.config()
	return p, nil
}

// ours reports whether a CircleCI config is one CI-Plane wrote, of this
// version or an earlier one, which it may replace.
func ours(old string) bool {
	return strings.HasPrefix(strings.TrimSpace(old), "# CI-Plane relay for CircleCI")
}

// follow makes the person of the token follow a repository of GitHub
// (owner/name) on CircleCI, which sets it up as a project the first time.
// CircleCI sets up only repositories of organisations connected through
// GitHub OAuth this way; one connected through CircleCI's GitHub App needs a
// click on CircleCI first.
func (s *Service) follow(ctx context.Context, repo, token string) error {
	path, err := projectPath("gh/" + repo)
	if err != nil {
		return err
	}
	v1 := strings.TrimSuffix(strings.TrimRight(s.APIURL, "/"), "/v2") + "/v1.1"
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, v1+"/project/github/"+strings.TrimPrefix(path, "/project/gh/")+"/follow", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Circle-Token", token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "CI-Plane")
	resp, err := s.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("CircleCI could not be reached: %w", err)
	}
	var out struct {
		Following bool   `json:"following"`
		Message   string `json:"message"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return badToken
	case resp.StatusCode >= 300 || !out.Following:
		return provider.FieldError{Field: "repo", Message: fmt.Sprintf("CircleCI did not set up %s as a project (status %d%s). Set it up on CircleCI under Projects, Set Up Project, then try again",
			repo, resp.StatusCode, strings.TrimRight(": "+out.Message, ": "))}
	}
	return nil
}

// lookup reads the ids of a project with a token, and its default branch.
func (s *Service) lookup(ctx context.Context, t target, token string) (target, error) {
	path, err := projectPath(t.Project)
	if err != nil {
		return t, provider.FieldError{Field: provider.ConfigField(fieldProject), Message: err.Error()}
	}
	who, err := s.login(ctx, token)
	if err != nil {
		return t, err
	}
	var pr project
	if _, err := s.call(ctx, token, http.MethodGet, path, nil, &pr); err != nil {
		if st := statusOf(err); st == http.StatusNotFound || st == http.StatusForbidden {
			return t, provider.FieldError{Field: provider.ConfigField(fieldProject), Message: fmt.Sprintf("CircleCI does not show the project %s to %s. "+
				"Enter its slug as Project Settings, Overview on CircleCI shows it, like gh/acme/ci-plane-relay", t.Project, who)}
		}
		return t, fmt.Errorf("CircleCI could not be asked about the project: %w", err)
	}
	if !uuidRe.MatchString(pr.ID) || !uuidRe.MatchString(pr.OrganizationID) {
		return t, errors.New("CircleCI did not say the ids of the project and its organisation")
	}
	t.ProjectID, t.OrgID = strings.ToLower(pr.ID), strings.ToLower(pr.OrganizationID)
	if strings.HasPrefix(t.Project, "circleci/") && t.DefinitionID == "" {
		return t, provider.FieldError{Field: provider.ConfigField(fieldDefinition),
			Message: "A project connected through CircleCI's GitHub App starts pipelines by their definition: enter the id of the pipeline definition from Project Settings, Pipelines"}
	}
	if t.DefinitionID != "" && t.Branch == "" {
		// A pipeline started by its definition names the branch of its
		// config.
		t.Branch = pr.VCS.DefaultBranch
	}
	return t, nil
}

// Check implements provider.Provider: it says what keeps a pool from
// working.
func (s *Service) Check(ctx context.Context, pool model.Pool) provider.Check {
	out := provider.Check{Problems: []string{}}
	if !strings.HasPrefix(s.base(), "https://") {
		out.Problems = append(out.Problems, "The Cloudflare tunnel is not set up or not connected, so pipelines on CircleCI could not reach CI-Plane. Check it under Settings.")
	}
	token, err := provider.Token(s.st, s.box, pool.ConnectionID)
	if err != nil {
		out.Problems = append(out.Problems, upper(err.Error())+".")
		return out
	}
	have := targetOf(pool)
	t, err := s.lookup(ctx, have, token)
	switch {
	case err != nil:
		out.Problems = append(out.Problems, upper(err.Error())+".")
	case t.ProjectID != have.ProjectID || t.OrgID != have.OrgID:
		out.Problems = append(out.Problems, "The project on CircleCI is not the one the pool was saved with. Save the pool again.")
	default:
		names, err := s.envVars(ctx, token, have.Project)
		switch {
		case err != nil:
			out.Problems = append(out.Problems, "CircleCI could not be asked about the project's environment variables: "+err.Error()+".")
		case len(names) > 0:
			out.Problems = append(out.Problems, upper(envVarsProblem(have.Project, names))+".")
		}
	}
	return out
}

func upper(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// sameConfig reports whether a config is CI-Plane's, line endings and
// spaces at the ends of lines and of the file aside.
func sameConfig(got string) bool {
	norm := func(s string) string {
		s = strings.ReplaceAll(s, "\r\n", "\n")
		lines := strings.Split(s, "\n")
		for i, l := range lines {
			lines[i] = strings.TrimRight(l, " \t")
		}
		return strings.TrimSpace(strings.Join(lines, "\n"))
	}
	return norm(got) == norm(ConfigYAML)
}

// ServeHTTP hands the configuration of its runner to the job of a pipeline
// CI-Plane started on CircleCI: POST with the job's OIDC token as bearer
// token. It is reachable from the internet, so it trusts nothing but the
// token: it must be made for this address by CircleCI for the project of a
// pool, in the pipeline CI-Plane triggered for the runner, and that pipeline
// must run CI-Plane's config unchanged. Only one job gets the configuration,
// and it may ask again for a few minutes in case the answer was lost.
func (s *Service) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	fail := func(status int, msg string) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
	}
	if req.Method != http.MethodPost {
		fail(http.StatusMethodNotAllowed, "use POST")
		return
	}
	token, ok := strings.CutPrefix(req.Header.Get("Authorization"), "Bearer ")
	token = strings.TrimSpace(token)
	if !ok || token == "" {
		fail(http.StatusUnauthorized, "send the OIDC token of the job as bearer token")
		return
	}
	base := s.base()
	if base == "" {
		fail(http.StatusServiceUnavailable, "CI-Plane does not know its public address right now; try again")
		return
	}
	// Which organisation's keys to check the token with: those of a pool's
	// project that the token names. Checked below with the keys.
	un, err := peek(token)
	if err != nil {
		fail(http.StatusUnauthorized, err.Error())
		return
	}
	var pools []model.Pool
	_ = s.st.View(func(tx *store.Tx) error {
		all, err := tx.Pools()
		for _, p := range all {
			if id := targetOf(p).ProjectID; p.Kind == Kind && id != "" && strings.EqualFold(id, un.ProjectID) {
				pools = append(pools, p)
			}
		}
		return err
	})
	if len(pools) == 0 {
		s.logf("circleci: a job of project %s asked for a runner of no pool CI-Plane knows", un.ProjectID)
		fail(http.StatusForbidden, "CI-Plane hands out no runners to this project")
		return
	}
	cl, err := s.oidc.verify(req.Context(), token, targetOf(pools[0]).OrgID, base)
	if err != nil {
		var bad errToken
		if errors.As(err, &bad) {
			fail(http.StatusUnauthorized, bad.msg)
			return
		}
		s.logf("circleci: verify a token: %v", err)
		fail(http.StatusServiceUnavailable, "CI-Plane cannot check the token right now; try again")
		return
	}
	pipelineID, job := cl.pipeline(), cl.JobID
	switch {
	case !strings.EqualFold(cl.ProjectID, targetOf(pools[0]).ProjectID):
		fail(http.StatusForbidden, "CI-Plane hands out no runners to this project")
		return
	case pipelineID == "" || job == "":
		fail(http.StatusUnauthorized, "the token names no pipeline or job")
		return
	case cl.sshRerun():
		fail(http.StatusForbidden, "a job rerun with SSH gets no runner")
		return
	case len(cl.contexts()) > 0:
		// CI-Plane's config uses no context: a job with one does not run it.
		fail(http.StatusForbidden, "a job with contexts gets no runner")
		return
	}
	// The pipeline names the runner: CI-Plane noted its id when it
	// triggered it.
	name, p, found := s.byPipeline(pipelineID)
	var pool model.Pool
	for _, x := range pools {
		if found && x.ID == p.PoolID {
			pool = x
		}
	}
	if !found || pool.ID == 0 || !strings.EqualFold(p.ProjectID, cl.ProjectID) {
		fail(http.StatusNotFound, "no runner waits for this pipeline: it was handed out already, or CI-Plane gave it up")
		return
	}
	// Whoever may push to the project's repository could change the steps
	// of the job, and with them what happens to the runner: only CI-Plane's
	// config, as it is, gets one.
	apiToken, err := provider.Token(s.st, s.box, pool.ConnectionID)
	if err != nil {
		fail(http.StatusServiceUnavailable, "the pool has no CircleCI token; enter one on the Pools page")
		return
	}
	if msg, err := s.trusted(req.Context(), apiToken, pool, pipelineID); err != nil {
		s.logf("circleci: pipeline %s of %s: %v", pipelineID, targetOf(pool).Project, err)
		fail(http.StatusServiceUnavailable, "CI-Plane cannot ask CircleCI about this pipeline right now; try again")
		return
	} else if msg != "" {
		s.logf("circleci: refused pipeline %s of %s: %s", pipelineID, targetOf(pool).Project, msg)
		fail(http.StatusForbidden, msg)
		return
	}
	now := s.now()
	var cur pending
	err = s.st.Tx(func(tx *store.Tx) error {
		b, err := s.box.Get(tx, pendingName(name))
		if err != nil {
			return err
		}
		if err := json.Unmarshal(b, &cur); err != nil {
			return err
		}
		switch {
		case cur.PipelineID != pipelineID:
			return store.ErrNotFound // started again meanwhile
		case cur.CollectedBy == job && now.UnixMilli()-cur.CollectedAt < recollect.Milliseconds():
			return nil // the same job again: its first answer was lost
		case cur.CollectedBy != "" || cur.JITConfig == "":
			return store.ErrNotFound
		}
		cur.CollectedBy, cur.CollectedAt = job, now.UnixMilli()
		b, _ = json.Marshal(cur)
		return s.box.Put(tx, pendingName(name), b)
	})
	switch {
	case errors.Is(err, store.ErrNotFound):
		fail(http.StatusNotFound, "no runner waits for this pipeline: it was handed out already, or CI-Plane gave it up")
		return
	case err != nil:
		s.logf("circleci: hand out %s: %v", name, err)
		fail(http.StatusInternalServerError, "CI-Plane could not read the runner's configuration")
		return
	}
	s.logf("circleci: job %s of pipeline %s collected the runner %s", job, pipelineID, name)
	script := ""
	if s.Script != nil {
		script = s.Script(provider.RunnerSpec{Name: name, Image: cur.Image, DindImage: cur.DindImage})
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]string{"runner": name, "jitconfig": cur.JITConfig, "script": script})
}

// envVars lists the names of the environment variables of a project.
func (s *Service) envVars(ctx context.Context, token, project string) ([]string, error) {
	path, err := projectPath(project)
	if err != nil {
		return nil, err
	}
	var names []string
	q := ""
	for page := 0; page < 20; page++ {
		var out struct {
			Items []struct {
				Name string `json:"name"`
			} `json:"items"`
			Next string `json:"next_page_token"`
		}
		if _, err := s.call(ctx, token, http.MethodGet, path+"/envvar"+q, nil, &out); err != nil {
			return nil, err
		}
		for _, it := range out.Items {
			names = append(names, it.Name)
		}
		if out.Next == "" {
			break
		}
		q = "?page-token=" + url.QueryEscape(out.Next)
	}
	return names, nil
}

// envVarsProblem says why the project's environment variables keep it from
// running runners; "" if it has none.
func envVarsProblem(project string, names []string) string {
	if len(names) == 0 {
		return ""
	}
	if len(names) > 5 {
		names = append(names[:5:5], "...")
	}
	return fmt.Sprintf("the CircleCI project %s has environment variables (%s): CircleCI gives them to every job, where they could change what the job does with the runner, so it gets none. Remove them under Project Settings, Environment Variables, or use a project of its own for CI-Plane",
		project, strings.Join(names, ", "))
}

// trusted says why a pipeline may not have a runner, "" if it may: whoever
// may push to the project's repository could change the steps of the job,
// and whoever may change the project's settings could give it environment
// variables that change what its shell does. Only CI-Plane's config, as it
// is and without a setup workflow before it, in a project without
// environment variables, gets one. An error is one of CircleCI's.
func (s *Service) trusted(ctx context.Context, token string, pool model.Pool, pipelineID string) (string, error) {
	var cfg struct {
		Source              string `json:"source"`
		SetupConfig         string `json:"setup_config"`
		CompiledSetupConfig string `json:"compiled_setup_config"`
	}
	if _, err := s.call(ctx, token, http.MethodGet, "/pipeline/"+url.PathEscape(pipelineID)+"/config", nil, &cfg); err != nil {
		return "", err
	}
	if !sameConfig(cfg.Source) || strings.TrimSpace(cfg.SetupConfig) != "" || strings.TrimSpace(cfg.CompiledSetupConfig) != "" {
		return "only CI-Plane's config may collect runners; replace .circleci/config.yml with the one CI-Plane shows, and switch off dynamic config", nil
	}
	names, err := s.envVars(ctx, token, targetOf(pool).Project)
	if err != nil {
		return "", err
	}
	return envVarsProblem(targetOf(pool).Project, names), nil
}

// byPipeline finds the runner whose pipeline that is.
func (s *Service) byPipeline(id string) (string, pending, bool) {
	var keys []string
	_ = s.st.View(func(tx *store.Tx) error {
		var err error
		keys, err = tx.Keys("secret:" + pendingName(""))
		return err
	})
	for _, k := range keys {
		name := strings.TrimPrefix(k, "secret:"+pendingName(""))
		if p, ok := s.pending(name); ok && p.PipelineID != "" && p.PipelineID == id {
			return name, p, true
		}
	}
	return "", pending{}, false
}

// workflowName is the workflow of CI-Plane's config: its runs are the
// pool's pipelines.
const workflowName = "ci-plane-relay"

// Usage implements provider.Reader: the credits CircleCI counts for the
// runs of CI-Plane's workflow in the pool's project in a month (UTC), from
// its Insights. They show a run once it has ended.
func (s *Service) Usage(ctx context.Context, p model.Pool, year int, month time.Month) (model.PoolUsage, error) {
	u := model.PoolUsage{Month: fmt.Sprintf("%04d-%02d", year, int(month))}
	project := targetOf(p).Project
	path, err := projectPath(project)
	if err != nil {
		return u, err
	}
	token, err := provider.Token(s.st, s.box, p.ConnectionID)
	if err != nil {
		return u, err
	}
	from := time.Date(year, month, 1, 0, 0, 0, 0, time.UTC)
	to := from.AddDate(0, 1, 0)
	if now := s.now().UTC(); now.Before(to) {
		to = now
	}
	q := url.Values{"all-branches": {"true"}, "start-date": {from.Format(time.RFC3339)}, "end-date": {to.Format(time.RFC3339)}}
	base := "/insights/" + strings.TrimPrefix(path, "/project/") + "/workflows/" + workflowName
	for page := 0; page < 100; page++ {
		var out struct {
			Items []struct {
				Duration    float64 `json:"duration"` // seconds
				CreatedAt   string  `json:"created_at"`
				CreditsUsed float64 `json:"credits_used"`
			} `json:"items"`
			Next string `json:"next_page_token"`
		}
		if _, err := s.call(ctx, token, http.MethodGet, base+"?"+q.Encode(), nil, &out); err != nil {
			if statusOf(err) == http.StatusNotFound {
				return u, nil // no run of the workflow yet
			}
			return u, fmt.Errorf("CircleCI did not say the credits of %s: %w", project, err)
		}
		for _, it := range out.Items {
			t, err := time.Parse(time.RFC3339, it.CreatedAt)
			if err != nil || t.Before(from) || !t.Before(from.AddDate(0, 1, 0)) {
				continue
			}
			u.Credits += it.CreditsUsed
			u.Minutes += it.Duration / 60
		}
		if out.Next == "" {
			return u, nil
		}
		q.Set("page-token", out.Next)
	}
	return u, fmt.Errorf("the project %s has too many runs this month for CI-Plane to count", project)
}
