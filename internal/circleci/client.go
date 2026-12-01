package circleci

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/saschazesiger/CI-Plane/internal/engine"
)

// apiError is an answer of CircleCI's API that is not a success.
type apiError struct {
	Status  int
	Message string
}

func (e *apiError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("CircleCI answered with status %d", e.Status)
	}
	return fmt.Sprintf("CircleCI answered with status %d: %s", e.Status, e.Message)
}

func statusOf(err error) int {
	var a *apiError
	if errors.As(err, &a) {
		return a.Status
	}
	return 0
}

// passingErr is a failure that says nothing about the pool: CircleCI's rate
// limit, a network error, an error of CircleCI's own.
type passingErr struct{ error }

func (p passingErr) Unwrap() error        { return p.error }
func (p passingErr) Is(target error) bool { return target == engine.ErrPassing }

// passing marks err as passing if it is one.
func passing(err error) error {
	if err == nil {
		return nil
	}
	if st := statusOf(err); st == 0 || st >= 500 || st == http.StatusTooManyRequests {
		return passingErr{err}
	}
	return err
}

// projectPath is the path of a project in the API, its slug escaped by
// segment: gh/acme/relay or circleci/<org id>/<project id>.
func projectPath(slug string) (string, error) {
	segs := strings.Split(slug, "/")
	if len(segs) != 3 {
		return "", fmt.Errorf("the project %q is not a slug like gh/acme/ci-plane-relay", slug)
	}
	for i, s := range segs {
		if s == "" || s == "." || s == ".." {
			return "", fmt.Errorf("the project %q is not a slug like gh/acme/ci-plane-relay", slug)
		}
		segs[i] = url.PathEscape(s)
	}
	return "/project/" + strings.Join(segs, "/"), nil
}

// call makes one request to CircleCI's API with a token and decodes the
// answer into out, if it is not nil. It never repeats a request: the
// engine does, after an error.
func (s *Service) call(ctx context.Context, token, method, path string, body, out any) (int, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		rd = bytes.NewReader(b)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(s.APIURL, "/")+path, rd)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Circle-Token", token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "CI-Plane")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.HTTP.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // the address carries nothing secret, but says nothing new either
		}
		return 0, fmt.Errorf("CircleCI could not be reached: %w", err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return resp.StatusCode, fmt.Errorf("CircleCI's answer was cut off: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		var msg struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(b, &msg)
		m := strings.TrimSpace(msg.Message)
		if len(m) > 300 {
			m = m[:300]
		}
		return resp.StatusCode, &apiError{Status: resp.StatusCode, Message: m}
	}
	if out != nil && len(b) > 0 {
		if err := json.Unmarshal(b, out); err != nil {
			return resp.StatusCode, fmt.Errorf("CircleCI's answer is not understood: %w", err)
		}
	}
	return resp.StatusCode, nil
}

// project is a project as CircleCI's API describes it.
type project struct {
	ID             string `json:"id"`
	Slug           string `json:"slug"`
	Name           string `json:"name"`
	OrganizationID string `json:"organization_id"`
	VCS            struct {
		DefaultBranch string `json:"default_branch"`
	} `json:"vcs_info"`
}

// pipeline is a pipeline as CircleCI's API describes it.
type pipeline struct {
	ID        string `json:"id"`
	Number    int64  `json:"number"`
	State     string `json:"state"` // created, errored, setup-pending, setup, pending
	CreatedAt string `json:"created_at"`
	Errors    []struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"errors"`
}

// workflow is a workflow of a pipeline.
type workflow struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"`
}

// ended reports whether a workflow has ended, and whether it succeeded.
// A status CI-Plane does not know counts as running: the runner is then
// judged by its job, or by the timeouts of the engine.
func (w workflow) ended() (ended, ok bool) {
	switch w.Status {
	case "success":
		return true, true
	case "failed", "error", "canceled", "unauthorized", "not_run":
		return true, false
	}
	return false, false
}

func (s *Service) workflows(ctx context.Context, token, pipelineID string) ([]workflow, error) {
	var out struct {
		Items []workflow `json:"items"`
	}
	_, err := s.call(ctx, token, http.MethodGet, "/pipeline/"+url.PathEscape(pipelineID)+"/workflow", nil, &out)
	return out.Items, err
}
