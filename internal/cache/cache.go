// Package cache keeps the entries of GitHub's Actions cache on a worker, so
// that a job does not download again what an earlier job on the same server
// did already.
//
// It stands between the actions of a job and GitHub's results service and
// passes every request on. Only the answer to "where do I download this
// entry" changes: the address in it then points here. GitHub stays the
// source of truth and decides with every request which entry a job may read,
// by repository and branch; this only keeps copies of what it handed out.
//
//   - A download address of this cache carries GitHub's own signed address,
//     sealed with a key only this process knows. So a job can read exactly
//     what GitHub allowed it to, and cannot make the cache fetch anything
//     else.
//   - Before a copy is served, GitHub's storage is asked whether it still has
//     the same version.
//   - When something goes wrong with the copy, the download continues from
//     GitHub where it stopped.
//
// It keeps the browsers of Playwright too (playwright.go).
package cache

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// Upstream is where the runner sends the actions of a job on github.com.
	Upstream = "https://results-receiver.actions.githubusercontent.com"
	// Port is where the cache listens in its container.
	Port = 8380

	blobPath = "/ci-plane/blob/"
	// checkTimeout is how long GitHub's storage has to confirm a copy. The
	// clients give up when nothing arrives for five seconds.
	checkTimeout = 3 * time.Second
)

// Server is the cache of one worker.
type Server struct {
	disk     *disk
	upstream *url.URL
	trusted  func(*url.URL) bool // storage that addresses may point to
	// playwrightHosts is a field so that tests can stand in for them.
	playwrightHosts []string

	client *http.Client
	key    []byte
	proxy  *httputil.ReverseProxy
	logf   func(string, ...any)
	now    func() time.Time

	mu      sync.Mutex
	flights map[string]*flight
}

// New returns a cache that keeps its files in dir. It stores nothing until
// SetLimits says how much it may.
func New(dir string, logf func(string, ...any)) (*Server, error) {
	up, err := url.Parse(Upstream)
	if err != nil {
		return nil, err
	}
	return newServer(dir, up, trusted, logf)
}

func newServer(dir string, upstream *url.URL, trusted func(*url.URL) bool, logf func(string, ...any)) (*Server, error) {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	d, err := openDisk(dir)
	if err != nil {
		return nil, err
	}
	s := &Server{disk: d, upstream: upstream, trusted: trusted, playwrightHosts: playwrightHosts, logf: logf, now: time.Now, key: make([]byte, 32), flights: map[string]*flight{}}
	if _, err := rand.Read(s.key); err != nil {
		return nil, err
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConnsPerHost = 32
	tr.ResponseHeaderTimeout = 30 * time.Second
	// The bytes are stored and passed on as they are.
	tr.DisableCompression = true
	s.client = &http.Client{Transport: tr}
	s.proxy = &httputil.ReverseProxy{
		Rewrite:        s.forward,
		Transport:      tr,
		ModifyResponse: s.answer,
		FlushInterval:  -1,
		ErrorLog:       log.New(io.Discard, "", 0),
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			s.logf("GitHub did not answer %s: %v", r.URL.Path, err)
			w.WriteHeader(http.StatusBadGateway)
		},
	}
	return s, nil
}

// trusted says which addresses GitHub's answers may point to.
func trusted(u *url.URL) bool {
	h := u.Hostname()
	return u.Scheme == "https" && u.User == nil && (u.Port() == "" || u.Port() == "443") &&
		(strings.HasSuffix(h, ".blob.core.windows.net") || strings.HasSuffix(h, ".actions.githubusercontent.com"))
}

// SetLimits says how much the cache may store, and how much must stay free
// on the disk whatever the cache holds. What is over goes at once.
func (s *Server) SetLimits(capBytes, freeBytes int64) { s.disk.setLimits(capBytes, freeBytes) }

// Stats is what the cache holds and how much it served lately.
func (s *Server) Stats() Stats { return s.disk.stats(s.now()) }

// Tidy keeps the cache inside its limits also when others fill the disk.
func (s *Server) Tidy() { s.disk.tidy() }

// GiveWay removes copies if jobs have taken the space that must stay free.
// It costs nothing while they have not, so it can be called every few
// seconds: a job can fill many gigabytes in a minute.
func (s *Server) GiveWay() { s.disk.giveWay() }

// ServeHTTP is what jobs reach.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, blobPath) {
		s.blob(w, r)
		return
	}
	if strings.HasPrefix(r.URL.Path, PlaywrightPath+"/") {
		s.playwright(w, r)
		return
	}
	s.proxy.ServeHTTP(w, r)
}

type hostKey struct{}

func asksForDownload(path string) bool {
	return strings.HasSuffix(path, ".CacheService/GetCacheEntryDownloadURL")
}

func (s *Server) forward(pr *httputil.ProxyRequest) {
	pr.SetURL(s.upstream)
	pr.Out.Host = s.upstream.Host
	if asksForDownload(pr.In.URL.Path) {
		pr.Out.Header.Set("Accept-Encoding", "identity")
	}
	pr.Out = pr.Out.WithContext(context.WithValue(pr.Out.Context(), hostKey{}, pr.In.Host))
}

// answer puts an address of this cache into GitHub's answer. An answer that
// does not look as expected is passed on as it is: the job then downloads
// from GitHub.
func (s *Server) answer(resp *http.Response) error {
	if !asksForDownload(resp.Request.URL.Path) || resp.StatusCode != http.StatusOK ||
		!strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()
	if err != nil {
		return err
	}
	host, _ := resp.Request.Context().Value(hostKey{}).(string)
	if out, ok := s.redirect(body, host); ok {
		body = out
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	resp.ContentLength = int64(len(body))
	resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
	return nil
}

func (s *Server) redirect(body []byte, host string) ([]byte, bool) {
	if host == "" || !s.disk.enabled() {
		return nil, false
	}
	var msg map[string]json.RawMessage
	if json.Unmarshal(body, &msg) != nil {
		return nil, false
	}
	for _, field := range []string{"signed_download_url", "signedDownloadUrl"} {
		var signed string
		if json.Unmarshal(msg[field], &signed) != nil || signed == "" {
			continue
		}
		u, err := url.Parse(signed)
		if err != nil || !s.trusted(u) {
			return nil, false
		}
		here, err := json.Marshal("http://" + host + s.seal(signed))
		if err != nil {
			return nil, false
		}
		msg[field] = here
		out, err := json.Marshal(msg)
		return out, err == nil
	}
	return nil, false
}

// seal returns the path under which this cache serves a signed address.
func (s *Server) seal(signed string) string {
	p := base64.RawURLEncoding.EncodeToString([]byte(signed))
	return blobPath + s.mac(p) + "/" + p
}

func (s *Server) mac(p string) string {
	m := hmac.New(sha256.New, s.key)
	m.Write([]byte(p))
	return hex.EncodeToString(m.Sum(nil))
}

func (s *Server) unseal(path string) (*url.URL, bool) {
	sum, p, ok := strings.Cut(strings.TrimPrefix(path, blobPath), "/")
	if !ok || !hmac.Equal([]byte(sum), []byte(s.mac(p))) {
		return nil, false
	}
	b, err := base64.RawURLEncoding.DecodeString(p)
	if err != nil {
		return nil, false
	}
	u, err := url.Parse(string(b))
	return u, err == nil
}

// entry is one version of one cache entry in GitHub's storage, or a build of
// Playwright.
type entry struct {
	url  string // signed
	id   string // of the entry, whatever its version
	etag string
	size int64
}

// name is the name of the copy. It tells the version and the size, so a
// copy of an older version, or one that was cut short, is never taken for
// the current one.
func (e entry) name() string {
	sum := sha256.Sum256([]byte(e.etag))
	return e.id + "-" + hex.EncodeToString(sum[:8]) + "-" + strconv.FormatInt(e.size, 10)
}

// blob serves one entry.
func (s *Server) blob(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	u, ok := s.unseal(r.URL.Path)
	if !ok {
		http.NotFound(w, r)
		return
	}
	sum := sha256.Sum256([]byte(u.Host + u.EscapedPath()))
	e := entry{url: u.String(), id: hex.EncodeToString(sum[:16])}
	status, err := s.check(r.Context(), &e)
	switch {
	case err != nil:
		// The storage does not answer. GitHub allowed this job to read the
		// entry a moment ago, so a copy will do for as long as it allowed it.
		if name, size, ok := s.disk.latest(e.id); ok && s.now().Before(expiry(u)) {
			if s.serveFile(w, r, name, size) {
				return
			}
		}
		s.logf("GitHub's storage did not answer: %v", withoutURL(err))
		w.WriteHeader(http.StatusBadGateway)
		return
	case status != http.StatusOK:
		w.WriteHeader(status)
		return
	}
	s.entry(w, r, e)
}

// entry serves an entry whose current version is known: the copy, or from
// where it comes, which makes the copy.
func (s *Server) entry(w http.ResponseWriter, r *http.Request, e entry) {
	if s.serveFile(w, r, e.name(), e.size) {
		return
	}
	if r.Method == http.MethodHead {
		setHeaders(w, e.size)
		w.WriteHeader(http.StatusOK)
		return
	}
	if r.Header.Get("Range") != "" {
		s.pass(w, r, e)
		return
	}
	f := s.flight(e)
	setHeaders(w, e.size)
	w.WriteHeader(http.StatusOK)
	var sent int64
	var err error
	if f != nil {
		sent, err = f.copyTo(r.Context(), w)
		f.release()
		if err == nil {
			return
		}
		if r.Context().Err() != nil || errors.Is(err, errClient) {
			return
		}
		s.logf("the copy could not be completed, going on without it: %v", withoutURL(err))
	}
	if err := s.direct(r.Context(), w, e, sent); err != nil {
		s.logf("a download ended early: %v", withoutURL(err))
		// Cut the connection, so the client sees that bytes are missing.
		panic(http.ErrAbortHandler)
	}
}

func setHeaders(w http.ResponseWriter, size int64) {
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	w.Header().Set("Accept-Ranges", "bytes")
}

// check asks the storage for the version and the size of an entry.
func (s *Server) check(ctx context.Context, e *entry) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, e.url, nil)
	if err != nil {
		return 0, err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return 0, err
	}
	_ = resp.Body.Close()
	if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
		return 0, fmt.Errorf("status %d", resp.StatusCode)
	}
	if resp.StatusCode == http.StatusOK && resp.ContentLength < 0 {
		return 0, errors.New("the size of the entry is not known")
	}
	e.etag, e.size = resp.Header.Get("ETag"), resp.ContentLength
	// Playwright's servers redirect; the parts need not ask again.
	e.url = resp.Request.URL.String()
	return resp.StatusCode, nil
}

// serveFile serves a complete copy, if there is one.
func (s *Server) serveFile(w http.ResponseWriter, r *http.Request, name string, size int64) bool {
	f, err := s.disk.open(name, size)
	if err != nil {
		return false
	}
	defer f.Close()
	// BuildKit reads an entry in parts; it counts once.
	if rng := r.Header.Get("Range"); r.Method == http.MethodGet && (rng == "" || strings.HasPrefix(rng, "bytes=0-")) {
		s.disk.count(s.now(), size, true)
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeContent(w, r, "", time.Time{}, f)
	return true
}

// get opens a part of an entry at GitHub; to < 0 is its end.
func (s *Server) get(ctx context.Context, e entry, from, to int64) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, e.url, nil)
	if err != nil {
		return nil, err
	}
	rng := fmt.Sprintf("bytes=%d-", from)
	if to >= 0 {
		rng += strconv.FormatInt(to, 10)
	}
	req.Header.Set("Range", rng)
	if e.etag != "" {
		req.Header.Set("If-Match", e.etag)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusPartialContent || resp.StatusCode == http.StatusOK && from == 0 && (to < 0 || to == e.size-1) {
		return resp, nil
	}
	_ = resp.Body.Close()
	return nil, statusError(resp.StatusCode)
}

type statusError int

func (e statusError) Error() string {
	return "the storage answered with status " + strconv.Itoa(int(e))
}

// direct sends the rest of an entry from GitHub, without storing it.
func (s *Server) direct(ctx context.Context, w io.Writer, e entry, from int64) error {
	if from >= e.size {
		return nil
	}
	if from == 0 {
		s.disk.count(s.now(), e.size, false)
	}
	resp, err := s.get(ctx, e, from, -1)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	n, err := io.Copy(w, resp.Body)
	if err == nil && from+n != e.size {
		err = io.ErrUnexpectedEOF
	}
	return err
}

// pass answers a request for a part that is not here from GitHub.
func (s *Server) pass(w http.ResponseWriter, r *http.Request, e entry) {
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, e.url, nil)
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	req.Header.Set("Range", r.Header.Get("Range"))
	resp, err := s.client.Do(req)
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	for _, h := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges"} {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	n, _ := io.Copy(w, resp.Body)
	s.disk.count(s.now(), n, false)
}

// expiry is when GitHub's permission in a signed address ends.
func expiry(u *url.URL) time.Time {
	t, err := time.Parse(time.RFC3339, u.Query().Get("se"))
	if err != nil {
		return time.Time{}
	}
	return t
}

// withoutURL takes the address out of an error of the HTTP client: it is
// signed, which makes it a secret.
func withoutURL(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

// Version names this build: the same program has the same version, so a new
// runner image replaces the cache of a worker only when it changed.
func Version() (string, error) {
	p, err := os.Executable()
	if err != nil {
		return "", err
	}
	f, err := os.Open(filepath.Clean(p))
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)[:6]), nil
}
