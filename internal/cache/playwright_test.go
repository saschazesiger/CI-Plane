package cache

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// cdn stands in for a server of Playwright.
type cdn struct {
	*httptest.Server
	build  []byte
	status atomic.Int32 // instead of the build
	sent   atomic.Int64 // bytes asked for
	asked  atomic.Int32
}

const testBuild = "/builds/chromium/1234/chromium-linux.zip"

func newCDN(t *testing.T, path string, build []byte) *cdn {
	c := &cdn{build: build}
	c.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.asked.Add(1)
		if st := int(c.status.Load()); st != 0 {
			w.WriteHeader(st)
			return
		}
		if r.URL.Path != path {
			w.WriteHeader(http.StatusBadRequest) // as the real ones do
			return
		}
		w.Header().Set("ETag", `"v1"`)
		cw := &countWriter{ResponseWriter: w, n: &c.sent}
		http.ServeContent(cw, r, "", time.Time{}, bytes.NewReader(c.build))
	}))
	t.Cleanup(c.Close)
	return c
}

type countWriter struct {
	http.ResponseWriter
	n *atomic.Int64
}

func (c *countWriter) Write(p []byte) (int, error) {
	c.n.Add(int64(len(p)))
	return c.ResponseWriter.Write(p)
}

func playwrightCache(t *testing.T, hosts ...string) (*Server, string) {
	s, h := newCache(t, newGitHub(t), t.TempDir())
	s.playwrightHosts = hosts
	return s, h.URL + PlaywrightPath
}

func someBytes(n int) []byte { return bytes.Repeat([]byte("playwright-"), n/11+1)[:n] }

func TestPlaywrightIsDownloadedOnce(t *testing.T) {
	c := newCDN(t, testBuild, someBytes(9<<20+5))
	s, addr := playwrightCache(t, c.URL)
	var wg sync.WaitGroup
	for range 5 { // the jobs of a matrix
		wg.Add(1)
		go func() {
			defer wg.Done()
			if st, b := download(t, addr+testBuild); st != 200 || !bytes.Equal(b, c.build) {
				t.Errorf("status %d, %d bytes", st, len(b))
			}
		}()
	}
	wg.Wait()
	waitStored(t, s, 1)
	if st, b := download(t, addr+testBuild); st != 200 || !bytes.Equal(b, c.build) {
		t.Errorf("a later job: status %d, %d bytes", st, len(b))
	}
	if got := c.sent.Load(); got != int64(len(c.build)) {
		t.Errorf("downloaded %d bytes for a build of %d", got, len(c.build))
	}
}

func TestPlaywrightAsksTheNextServer(t *testing.T) {
	down, c := newCDN(t, testBuild, nil), newCDN(t, testBuild, someBytes(1000))
	down.status.Store(503)
	_, addr := playwrightCache(t, down.URL, c.URL)
	if st, b := download(t, addr+testBuild); st != 200 || !bytes.Equal(b, c.build) {
		t.Errorf("status %d, %d bytes", st, len(b))
	}
}

// Chrome for Testing is on the last server only; the others need not be asked.
func TestPlaywrightKnowsWhereChromeIs(t *testing.T) {
	const chrome = "/builds/cft/149.0.1.2/linux64/chrome-linux64.zip"
	other, c := newCDN(t, "", nil), newCDN(t, chrome, someBytes(1000))
	_, addr := playwrightCache(t, other.URL, c.URL)
	if st, b := download(t, addr+chrome); st != 200 || !bytes.Equal(b, c.build) || other.asked.Load() != 0 {
		t.Errorf("status %d, %d bytes, the other server was asked %d times", st, len(b), other.asked.Load())
	}
}

func TestPlaywrightWithoutItsServers(t *testing.T) {
	c := newCDN(t, testBuild, someBytes(1000))
	s, addr := playwrightCache(t, c.URL)
	_, _ = download(t, addr+testBuild)
	waitStored(t, s, 1)
	c.status.Store(503)
	if st, b := download(t, addr+testBuild); st != 200 || !bytes.Equal(b, c.build) {
		t.Errorf("with a copy: status %d, %d bytes", st, len(b))
	}
	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for _, st := range []int32{503, 400} { // does not answer, does not have it
		c.status.Store(st)
		other := strings.Replace(testBuild, "1234", "1235", 1)
		resp, err := noFollow.Get(addr + other)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusTemporaryRedirect || resp.Header.Get("Location") != c.URL+other {
			t.Errorf("status %d of the server: %d to %q", st, resp.StatusCode, resp.Header.Get("Location"))
		}
	}
}

func TestPlaywrightWithoutRoom(t *testing.T) {
	c := newCDN(t, testBuild, someBytes(5<<20))
	s, addr := playwrightCache(t, c.URL)
	s.SetLimits(0, 0)
	if st, b := download(t, addr+testBuild); st != 200 || !bytes.Equal(b, c.build) {
		t.Errorf("status %d, %d bytes", st, len(b))
	}
}

func TestPlaywrightServesBuildsOnly(t *testing.T) {
	c := newCDN(t, testBuild, someBytes(10))
	_, addr := playwrightCache(t, c.URL)
	for _, p := range []string{"/", "/builds", "/other/x.zip", "/builds/../secret", "/builds/%2e%2e/secret", "/builds//x", "/builds/a%20b", "/builds/x%3fa=b", "/builds/@host/x"} {
		req, _ := http.NewRequest(http.MethodGet, addr+p, nil)
		resp, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s: status %d", p, resp.StatusCode)
		}
	}
	if resp, err := http.Post(addr+testBuild, "text/plain", strings.NewReader("x")); err != nil || resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST: %v %v", resp, err)
	}
	if c.asked.Load() != 0 {
		t.Error("the server was asked for something that is no build")
	}
}
