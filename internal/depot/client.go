package depot

import (
	"bytes"
	"context"
	"encoding/binary"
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

// Depot's API speaks the Connect protocol: a call is a POST of JSON to
// /<service>/<method>, a streaming one a POST of JSON messages with a
// header of five bytes each.
const (
	sandboxes = "/depot.sandbox.v1.SandboxService/"
	usage     = "/depot.core.v1.UsageAnalyticsService/"
	projects  = "/depot.core.v1.ProjectService/"
)

// apiError is an answer of Depot's API that is not a success.
type apiError struct {
	Status  int    // of the HTTP answer
	Code    string `json:"code"` // of the Connect protocol, like not_found
	Message string `json:"message"`
}

func (e *apiError) Error() string {
	what := e.Code
	if what == "" {
		what = fmt.Sprintf("status %d", e.Status)
	}
	if e.Message == "" {
		return "Depot answered with " + what
	}
	return fmt.Sprintf("Depot answered with %s: %s", what, strings.TrimRight(e.Message, "."))
}

// codeOf is the code of an answer of Depot's; "" for any other error.
func codeOf(err error) string {
	var a *apiError
	if errors.As(err, &a) {
		return a.Code
	}
	return ""
}

// refused reports whether Depot does not accept the token, or not for this.
func refused(err error) bool {
	c := codeOf(err)
	return c == "unauthenticated" || c == "permission_denied"
}

// passingErr is a failure that says nothing about the pool: a rate limit, a
// network error, an error of Depot's own.
type passingErr struct{ error }

func (p passingErr) Unwrap() error        { return p.error }
func (p passingErr) Is(target error) bool { return target == engine.ErrPassing }

// passing marks err as passing if it is one. resource_exhausted is both a
// rate limit and a limit of the plan: with status 429 it is taken as the
// first.
func passing(err error) error {
	if err == nil {
		return nil
	}
	var a *apiError
	if !errors.As(err, &a) {
		return passingErr{err}
	}
	switch a.Code {
	case "unavailable", "internal", "deadline_exceeded", "aborted", "unknown", "data_loss":
		return passingErr{err}
	}
	if a.Status >= 500 || a.Status == http.StatusTooManyRequests {
		return passingErr{err}
	}
	return err
}

// post sends a request and returns its answer. It never repeats one: the
// engine does, after an error.
func (s *Service) post(ctx context.Context, token, method, contentType string, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(s.APIURL, "/")+method, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Connect-Protocol-Version", "1")
	req.Header.Set("User-Agent", "CI-Plane")
	resp, err := s.HTTP.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, fmt.Errorf("Depot could not be reached: %w", err)
	}
	return resp, nil
}

// failure reads the error in an answer that is not a success.
func failure(resp *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	e := &apiError{}
	_ = json.Unmarshal(b, e)
	e.Status, e.Message = resp.StatusCode, short(e.Message)
	return e
}

func short(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}

// call makes one request with one answer and decodes it into out, if it is
// not nil.
func (s *Service) call(ctx context.Context, token, method string, in, out any) error {
	b, err := json.Marshal(in)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	resp, err := s.post(ctx, token, method, "application/json", b)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return failure(resp)
	}
	b, err = io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return fmt.Errorf("Depot's answer was cut off: %w", err)
	}
	if out != nil {
		if err := json.Unmarshal(b, out); err != nil {
			return fmt.Errorf("Depot's answer is not understood: %w", err)
		}
	}
	return nil
}

// stream makes a streaming request: it sends every message of in, and gives
// every message of the answer to each, which ends it early by returning
// false.
func (s *Service) stream(ctx context.Context, token, method string, in []any, each func([]byte) bool) error {
	var body bytes.Buffer
	for _, m := range in {
		b, err := json.Marshal(m)
		if err != nil {
			return err
		}
		body.WriteByte(0)
		_ = binary.Write(&body, binary.BigEndian, uint32(len(b)))
		body.Write(b)
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	resp, err := s.post(ctx, token, method, "application/connect+json", body.Bytes())
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return failure(resp)
	}
	for {
		var head [5]byte
		if _, err := io.ReadFull(resp.Body, head[:]); err != nil {
			return fmt.Errorf("Depot's answer was cut off: %w", err)
		}
		n := binary.BigEndian.Uint32(head[1:])
		if n > 8<<20 {
			return errors.New("Depot's answer is too large")
		}
		b := make([]byte, n)
		if _, err := io.ReadFull(resp.Body, b); err != nil {
			return fmt.Errorf("Depot's answer was cut off: %w", err)
		}
		if head[0]&2 != 0 {
			// The last message says how the call ended.
			var end struct {
				Error *apiError `json:"error"`
			}
			if err := json.Unmarshal(b, &end); err != nil {
				return fmt.Errorf("Depot's answer is not understood: %w", err)
			}
			if end.Error != nil {
				end.Error.Status, end.Error.Message = resp.StatusCode, short(end.Error.Message)
				return end.Error
			}
			return nil
		}
		if each != nil && !each(b) {
			return nil
		}
	}
}

// ref names a sandbox in a request.
type ref struct {
	ID string `json:"id"`
}

// sandbox is a sandbox as Depot's API describes it.
type sandbox struct {
	ID        string `json:"sandboxId"`
	Name      string `json:"name"`
	Status    string `json:"status"`
	ExitCode  int    `json:"exitCode"`
	Error     string `json:"errorMessage"`
	Resources struct {
		VCPUs    int `json:"vcpus"`
		MemoryMB int `json:"memoryMb"`
		DiskGB   int `json:"diskGb"`
	} `json:"resources"`
}

const (
	statusRunning   = "SANDBOX_STATUS_RUNNING"
	statusFinished  = "SANDBOX_STATUS_FINISHED"
	statusCancelled = "SANDBOX_STATUS_CANCELLED"
	statusFailed    = "SANDBOX_STATUS_FAILED"
)

// ended reports whether a sandbox has ended. A status CI-Plane does not
// know counts as running: the runner is then judged by its job, or by the
// timeouts of the engine.
func (b sandbox) ended() bool {
	return b.Status == statusFinished || b.Status == statusCancelled || b.Status == statusFailed
}

// list lists the sandboxes of the token's organisation created since a
// moment, newest first.
func (s *Service) list(ctx context.Context, token string, since time.Time) ([]sandbox, error) {
	var all []sandbox
	page := ""
	for i := 0; i < 50; i++ {
		in := map[string]any{"pageSize": 100, "filter": map[string]any{"createdAfter": since.UTC().Format(time.RFC3339)}}
		if page != "" {
			in["pageToken"] = page
		}
		var out struct {
			Sandboxes []sandbox `json:"sandboxes"`
			Next      string    `json:"nextPageToken"`
		}
		if err := s.call(ctx, token, sandboxes+"ListSandboxes", in, &out); err != nil {
			return nil, err
		}
		all = append(all, out.Sandboxes...)
		if page = out.Next; page == "" {
			return all, nil
		}
	}
	return all, nil
}

// kill ends a sandbox at once; one that has ended or is gone is fine.
func (s *Service) kill(ctx context.Context, token, id string) error {
	err := s.call(ctx, token, sandboxes+"KillSandbox", map[string]any{"sandbox": ref{id}}, nil)
	if c := codeOf(err); c == "not_found" || c == "failed_precondition" {
		return nil
	}
	return err
}

// readFile reads a small file; ok is false if it is not there. What it reads
// goes to the logs of the sandbox on Depot, as what WriteFile writes does:
// nothing secret may go this way.
func (s *Service) readFile(ctx context.Context, token, id, path string) (data []byte, ok bool, err error) {
	err = s.stream(ctx, token, sandboxes+"ReadFile", []any{map[string]any{"sandbox": ref{id}, "path": path}}, func(b []byte) bool {
		var m struct {
			Data []byte `json:"data"`
		}
		if json.Unmarshal(b, &m) == nil {
			data = append(data, m.Data...)
		}
		return len(data) < 64<<10
	})
	if codeOf(err) == "not_found" {
		return nil, false, nil
	}
	return data, err == nil, err
}

// run starts a command as root that goes on by itself, and returns its id
// once it has started.
func (s *Service) run(ctx context.Context, token, id string, env map[string]string, cmd string, args ...string) (string, error) {
	started := ""
	err := s.stream(ctx, token, sandboxes+"RunCommand", []any{map[string]any{
		"sandbox": ref{id}, "cmd": cmd, "args": args, "env": env, "cwd": "/", "sudo": true, "detached": true,
	}}, func(b []byte) bool {
		var ev struct {
			Started struct {
				ID string `json:"cmdId"`
			} `json:"started"`
		}
		_ = json.Unmarshal(b, &ev)
		if ev.Started.ID != "" {
			started = ev.Started.ID
		}
		return true
	})
	if err == nil && started == "" {
		err = errors.New("Depot did not start the command in the sandbox")
	}
	return started, err
}

// output is what a command in a sandbox wrote last, oldest line first; with
// an empty command, what all of them did. Depot keeps it when the sandbox
// has ended, but shows it on none of its pages.
func (s *Service) output(ctx context.Context, token, id, command string) (lines []string, err error) {
	err = s.stream(ctx, token, sandboxes+"TailSandboxLogs", []any{map[string]any{
		"sandbox": ref{id}, "entries": 200, "commandId": command,
	}}, func(b []byte) bool {
		var m struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(b, &m) == nil {
			lines = append(lines, m.Message)
		}
		return true
	})
	return lines, err
}
