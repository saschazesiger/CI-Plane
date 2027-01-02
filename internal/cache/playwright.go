package cache

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"regexp"
	"strings"
)

// Playwright downloads its browsers, hundreds of megabytes, from a CDN. A job
// whose workflow has no cache entry for them yet does that every time. With
// PLAYWRIGHT_DOWNLOAD_HOST set to PlaywrightPath of this cache, it asks here.
//
// The path of a build holds its version, and the cache fetches it from
// Playwright's own servers only, so there is nothing a job could put here for
// another one. When the cache cannot serve a build, it sends the job to
// Playwright's server: a job never fails because the cache is in the way.

const (
	// PlaywrightPath is where the builds are, as on Playwright's servers.
	PlaywrightPath = "/ci-plane/playwright"
	// Abilities is what the cache answers to a ping. A worker may still run
	// the cache of an older image, which would not know the address.
	Abilities = "playwright"
)

// playwrightHosts are Playwright's servers, in the order it asks them. The
// last one alone has the builds of Chrome for Testing.
var playwrightHosts = []string{
	"https://cdn.playwright.dev/dbazure/download/playwright",
	"https://playwright.download.prss.microsoft.com/dbazure/download/playwright",
	"https://cdn.playwright.dev",
}

var playwrightBuild = regexp.MustCompile(`^/builds(/[A-Za-z0-9_-][A-Za-z0-9._-]*)+$`)

func (s *Server) playwright(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	build := strings.TrimPrefix(r.URL.Path, PlaywrightPath)
	if !playwrightBuild.MatchString(build) {
		http.NotFound(w, r)
		return
	}
	hosts := s.playwrightHosts
	if strings.HasPrefix(build, "/builds/cft/") {
		hosts = hosts[len(hosts)-1:]
	}
	sum := sha256.Sum256([]byte("playwright " + build))
	id := hex.EncodeToString(sum[:16])
	answered := false
	for _, host := range hosts {
		e := entry{url: host + build, id: id}
		status, err := s.check(r.Context(), &e)
		if err == nil && status == http.StatusOK {
			s.entry(w, r, e)
			return
		}
		answered = answered || err == nil
	}
	// No server answers: a build never changes, so a copy will do.
	if name, size, ok := s.disk.latest(id); ok && !answered && s.serveFile(w, r, name, size) {
		return
	}
	http.Redirect(w, r, hosts[0]+build, http.StatusTemporaryRedirect)
}
