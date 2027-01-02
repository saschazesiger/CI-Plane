package cache

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// gitHub stands in for GitHub's results service and its storage.
type gitHub struct {
	*httptest.Server
	mu      sync.Mutex
	entries map[string][]byte
	sent    atomic.Int64 // bytes of entries
	status  atomic.Int32 // of the storage, 0 = works
	cut     atomic.Int64 // stop sending for good after this many bytes, 0 = never
	expires time.Time
	got     http.Header // of the last request to the results service
	body    string
}

func newGitHub(t *testing.T) *gitHub {
	g := &gitHub{entries: map[string][]byte{}, expires: time.Now().Add(time.Hour)}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /twirp/github.actions.results.api.v1.CacheService/GetCacheEntryDownloadURL", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Key string }
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		if _, ok := g.entry(req.Key); !ok {
			fmt.Fprint(w, `{"ok":false,"signed_download_url":"","matched_key":""}`)
			return
		}
		fmt.Fprintf(w, `{"ok":true,"signed_download_url":%q,"matched_key":%q}`,
			g.URL+"/blob/"+req.Key+"?se="+url.QueryEscape(g.expires.UTC().Format(time.RFC3339))+"&sig=a%2Bb", req.Key)
	})
	mux.HandleFunc("/twirp/", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		g.mu.Lock()
		g.got, g.body = r.Header.Clone(), string(b)
		g.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"ok":true,"signed_upload_url":"https://elsewhere/x"}`)
	})
	mux.HandleFunc("/blob/{key}", func(w http.ResponseWriter, r *http.Request) {
		if st := g.status.Load(); st != 0 {
			w.WriteHeader(int(st))
			return
		}
		data, ok := g.entry(r.PathValue("key"))
		if !ok || r.URL.Query().Get("sig") != "a+b" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		sum := sha256.Sum256(data)
		w.Header().Set("ETag", `"`+hex.EncodeToString(sum[:4])+`"`)
		http.ServeContent(&counting{ResponseWriter: w, g: g}, r, "", time.Time{}, bytes.NewReader(data))
	})
	g.Server = httptest.NewServer(mux)
	t.Cleanup(g.Close)
	return g
}

func (g *gitHub) entry(key string) ([]byte, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	b, ok := g.entries[key]
	return b, ok
}

func (g *gitHub) put(key string, n int) []byte {
	b := make([]byte, n)
	rand.New(rand.NewSource(int64(len(g.entries)*7919 + n))).Read(b)
	g.mu.Lock()
	g.entries[key] = b
	g.mu.Unlock()
	return b
}

type counting struct {
	http.ResponseWriter
	g *gitHub
}

func (c *counting) Write(p []byte) (int, error) {
	if cut := c.g.cut.Load(); cut > 0 && c.g.sent.Load() > cut {
		c.g.cut.Store(0)
		c.g.status.Store(0)
		panic(http.ErrAbortHandler)
	}
	c.g.sent.Add(int64(len(p)))
	return c.ResponseWriter.Write(p)
}

func newCache(t *testing.T, g *gitHub, dir string) (*Server, *httptest.Server) {
	up, _ := url.Parse(g.URL)
	s, err := newServer(dir, up, func(u *url.URL) bool { return u.Host == up.Host }, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	s.disk.free = func(string) (int64, error) { return 1 << 40, nil }
	s.SetLimits(1<<30, 0)
	h := httptest.NewServer(s)
	t.Cleanup(func() {
		h.Close()
		// A job has its answer before the entry is on the disk: nothing may
		// be written any more when the test removes its directory.
		for range 500 {
			if !busy(s) {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Error("a download never ended")
	})
	return s, h
}

func busy(s *Server) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.flights) != 0
}

// address is what an action of a job does first.
func address(t *testing.T, h *httptest.Server, key string) string {
	t.Helper()
	resp, err := http.Post(h.URL+"/twirp/github.actions.results.api.v1.CacheService/GetCacheEntryDownloadURL", "application/json",
		strings.NewReader(`{"key":"`+key+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		OK  bool   `json:"ok"`
		URL string `json:"signed_download_url"`
		Key string `json:"matched_key"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || out.Key != key {
		t.Fatalf("answer %+v %v", out, err)
	}
	return out.URL
}

func download(t *testing.T, addr string) (int, []byte) {
	t.Helper()
	resp, err := http.Get(addr)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("after %d bytes: %v", len(b), err)
	}
	return resp.StatusCode, b
}

func waitStored(t *testing.T, s *Server, n int) {
	t.Helper()
	for i := 0; i < 500; i++ {
		if !busy(s) && s.Stats().Entries == n {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("stored %d entries, want %d", s.Stats().Entries, n)
}

func TestSecondJobReadsFromTheWorker(t *testing.T) {
	g := newGitHub(t)
	dir := t.TempDir()
	s, h := newCache(t, g, dir)
	want := g.put("modules", 3*partSize+12345)
	for i := 0; i < 3; i++ {
		addr := address(t, h, "modules")
		if !strings.HasPrefix(addr, h.URL+blobPath) {
			t.Fatalf("the address does not point here: %s", addr)
		}
		if st, got := download(t, addr); st != 200 || !bytes.Equal(got, want) {
			t.Fatalf("download %d: status %d, %d bytes", i, st, len(got))
		}
		waitStored(t, s, 1)
	}
	if n := g.sent.Load(); n != int64(len(want)) {
		t.Fatalf("GitHub sent %d bytes for an entry of %d", n, len(want))
	}
	st := s.Stats()
	if st.Hits != 2 || st.Misses != 1 || st.HitBytes != 2*int64(len(want)) || st.UsedBytes != int64(len(want)) {
		t.Fatalf("stats %+v", st)
	}
	// A part, as BuildKit asks for it.
	req, _ := http.NewRequest("GET", address(t, h, "modules"), nil)
	req.Header.Set("Range", "bytes=100-199")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	part, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusPartialContent || !bytes.Equal(part, want[100:200]) {
		t.Fatalf("part: %d, %d bytes", resp.StatusCode, len(part))
	}
	// A restart keeps the copies.
	_, h2 := newCache(t, g, dir)
	if _, got := download(t, address(t, h2, "modules")); !bytes.Equal(got, want) || g.sent.Load() != int64(len(want)) {
		t.Fatal("after a restart the entry was downloaded again")
	}
}

func TestJobsAtTheSameTimeShareOneDownload(t *testing.T) {
	g := newGitHub(t)
	s, h := newCache(t, g, t.TempDir())
	want := g.put("big", 12*partSize+1)
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if st, got := download(t, address(t, h, "big")); st != 200 || !bytes.Equal(got, want) {
				t.Errorf("status %d, %d bytes", st, len(got))
			}
		}()
	}
	wg.Wait()
	waitStored(t, s, 1)
	if n := g.sent.Load(); n != int64(len(want)) {
		t.Fatalf("GitHub sent %d bytes for an entry of %d", n, len(want))
	}
}

// A job gets only what GitHub's answer allowed it: an address cannot be
// made up, and the cache fetches nothing it did not seal itself.
func TestAddressesCannotBeMadeUp(t *testing.T) {
	g := newGitHub(t)
	_, h := newCache(t, g, t.TempDir())
	g.put("secret", 100)
	addr := address(t, h, "secret")
	sealed := strings.TrimPrefix(addr, h.URL+blobPath)
	sum, p, _ := strings.Cut(sealed, "/")
	_, other := newCache(t, g, t.TempDir())
	for _, bad := range []string{
		h.URL + blobPath, h.URL + blobPath + p, h.URL + blobPath + sum + "/" + p[:len(p)-4],
		h.URL + blobPath + strings.Repeat("0", 64) + "/" + p, other.URL + blobPath + sealed,
	} {
		if st, _ := download(t, bad); st != http.StatusNotFound {
			t.Errorf("%s: status %d", bad, st)
		}
	}
	for addr, ok := range map[string]bool{
		"https://productionresultssa1.blob.core.windows.net/a?sig=x": true, "https://x.actions.githubusercontent.com/a": true,
		"http://productionresultssa1.blob.core.windows.net/a": false, "https://blob.core.windows.net.evil.example/a": false,
		"https://169.254.169.254/latest": false, "https://a.blob.core.windows.net:8443/": false, "https://u@a.blob.core.windows.net/": false,
	} {
		if u, _ := url.Parse(addr); trusted(u) != ok {
			t.Errorf("trusted(%s) = %v", addr, !ok)
		}
	}
}

func TestEverythingElseIsPassedOn(t *testing.T) {
	g := newGitHub(t)
	s, h := newCache(t, g, t.TempDir())
	req, _ := http.NewRequest("POST", h.URL+"/twirp/github.actions.results.api.v1.CacheService/CreateCacheEntry", strings.NewReader(`{"key":"k"}`))
	req.Header.Set("Authorization", "Bearer abc")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	if string(b) != `{"ok":true,"signed_upload_url":"https://elsewhere/x"}` || g.got.Get("Authorization") != "Bearer abc" || g.body != `{"key":"k"}` {
		t.Fatalf("answer %s, GitHub got %v %s", b, g.got, g.body)
	}
	// Nothing found, and a cache that may not store: GitHub's answer stays.
	g.put("x", 10)
	s.SetLimits(0, 0)
	if addr := address(t, h, "x"); !strings.HasPrefix(addr, g.URL) {
		t.Fatalf("a cache without room changed the address: %s", addr)
	}
}

func TestANewVersionReplacesTheCopy(t *testing.T) {
	g := newGitHub(t)
	s, h := newCache(t, g, t.TempDir())
	g.put("k", 5000)
	download(t, address(t, h, "k"))
	waitStored(t, s, 1)
	want := g.put("k", 6000)
	if _, got := download(t, address(t, h, "k")); !bytes.Equal(got, want) {
		t.Fatal("an old copy was served")
	}
	// Gone at GitHub means gone here.
	addr := address(t, h, "k")
	g.mu.Lock()
	delete(g.entries, "k")
	g.mu.Unlock()
	if st, _ := download(t, addr); st != http.StatusForbidden {
		t.Fatalf("status %d for an entry GitHub no longer gives", st)
	}
}

func TestStorageThatDoesNotAnswer(t *testing.T) {
	g := newGitHub(t)
	s, h := newCache(t, g, t.TempDir())
	want := g.put("k", 5000)
	addr := address(t, h, "k")
	download(t, addr)
	waitStored(t, s, 1)
	g.status.Store(503)
	if st, got := download(t, addr); st != 200 || !bytes.Equal(got, want) {
		t.Fatalf("status %d although there is a copy", st)
	}
	s.now = func() time.Time { return g.expires.Add(time.Second) }
	if st, _ := download(t, addr); st != http.StatusBadGateway {
		t.Fatalf("status %d after GitHub's permission ended", st)
	}
}

// A connection that breaks is taken up again; a disk that fails in the
// middle does not fail the job.
func TestJobsSurviveABrokenDownload(t *testing.T) {
	g := newGitHub(t)
	s, h := newCache(t, g, t.TempDir())
	want := g.put("k", 6*partSize)
	g.cut.Store(2 * partSize)
	if _, got := download(t, address(t, h, "k")); !bytes.Equal(got, want) {
		t.Fatal("wrong content after a broken connection")
	}
	waitStored(t, s, 1)

	// The file of the copy is closed under the download.
	want = g.put("k2", 20*partSize)
	addr := address(t, h, "k2")
	done := make(chan []byte)
	go func() { _, b := download(t, addr); done <- b }()
	for i := 0; i < 1000; i++ {
		s.mu.Lock()
		for _, f := range s.flights {
			_ = f.file.Close()
			i = 1000
		}
		s.mu.Unlock()
		time.Sleep(time.Millisecond)
	}
	if got := <-done; !bytes.Equal(got, want) {
		t.Fatalf("wrong content after the disk failed: %d bytes of %d", len(got), len(want))
	}
}

func TestLimits(t *testing.T) {
	g := newGitHub(t)
	dir := t.TempDir()
	s, h := newCache(t, g, dir)
	s.SetLimits(10_000, 0)
	for i, key := range []string{"a", "b", "c"} {
		g.put(key, 3000+i)
		download(t, address(t, h, key))
		waitStored(t, s, i+1)
	}
	old := time.Now().Add(-time.Hour)
	for i, suffix := range []string{"-3001", "-3002", "-3000"} { // b, c, then a was used
		m, _ := filepath.Glob(filepath.Join(dir, "*"+suffix))
		if len(m) != 1 {
			t.Fatalf("copies %v", m)
		}
		_ = os.Chtimes(m[0], old.Add(time.Duration(i)*time.Minute), old.Add(time.Duration(i)*time.Minute))
	}
	g.put("d", 3500)
	download(t, address(t, h, "d"))
	waitStored(t, s, 3)
	if m, _ := filepath.Glob(filepath.Join(dir, "*-3001")); len(m) != 0 {
		t.Fatal("the entry used longest ago is still there")
	}
	// What can never fit pushes nothing out, and the job gets it anyway.
	want := g.put("huge", 10_001)
	if _, got := download(t, address(t, h, "huge")); !bytes.Equal(got, want) || s.Stats().Entries != 3 {
		t.Fatalf("huge: %d bytes, stats %+v", len(got), s.Stats())
	}
	// Others fill the disk: the cache gives way.
	s.disk.free = func(string) (int64, error) { return 3_000, nil }
	s.SetLimits(10_000, 6_100)
	if n := s.Stats().Entries; n != 1 {
		t.Fatalf("%d entries although the disk is full", n)
	}
	// Jobs take more of it: it goes on without being told.
	s.GiveWay()
	if n := s.Stats().Entries; n != 0 {
		t.Fatalf("%d entries although jobs need the space", n)
	}
}

// Nothing goes while enough is free, whatever the limit says: that is for
// the slower pass.
func TestGiveWayOnlyWhenNeeded(t *testing.T) {
	g := newGitHub(t)
	s, h := newCache(t, g, t.TempDir())
	s.SetLimits(10_000, 5_000)
	g.put("a", 3000)
	download(t, address(t, h, "a"))
	waitStored(t, s, 1)
	s.disk.free = func(string) (int64, error) { return 5_000, nil }
	s.GiveWay()
	if n := s.Stats().Entries; n != 1 {
		t.Fatalf("%d entries although enough is free", n)
	}
	s.disk.free = func(string) (int64, error) { return 4_999, nil }
	s.GiveWay()
	if n := s.Stats().Entries; n != 0 {
		t.Fatalf("%d entries although jobs need the space", n)
	}
}
