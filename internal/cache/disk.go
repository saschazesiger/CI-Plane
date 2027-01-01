package cache

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

var (
	errNoRoom = errors.New("there is no room for it")
	nameRe    = regexp.MustCompile(`^[0-9a-f]{32}-[0-9a-f]{16}-([0-9]+)$`)
)

const (
	partExt   = ".part"
	statsFile = "stats.json"
	hours     = 24
)

// disk is the directory of the copies. What was used longest ago goes first
// when room is needed.
type disk struct {
	dir  string
	free func(dir string) (int64, error) // bytes free on the filesystem

	mu       sync.Mutex
	cap      int64            // 0 = store nothing
	minFree  int64            // must stay free for everything else
	arriving map[string]int64 // copies that are being written, with their full size
	hour     [hours]hourStats
	saved    time.Time
}

// hourStats is what was served in one hour.
type hourStats struct {
	Hour      int64 `json:"hour"` // hours since 1970
	Hits      int   `json:"hits"`
	Misses    int   `json:"misses"`
	HitBytes  int64 `json:"hitBytes"`
	MissBytes int64 `json:"missBytes"`
}

// Stats is what the cache holds, and what it served in the last 24 hours:
// hits from the worker, misses from GitHub.
type Stats struct {
	UsedBytes int64 `json:"usedBytes"`
	CapBytes  int64 `json:"capBytes"`
	Entries   int   `json:"entries"`
	Hits      int   `json:"hits"`
	Misses    int   `json:"misses"`
	HitBytes  int64 `json:"hitBytes"`
	MissBytes int64 `json:"missBytes"`
}

func openDisk(dir string) (*disk, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	d := &disk{dir: dir, free: freeBytes, arriving: map[string]int64{}}
	if b, err := os.ReadFile(d.path(statsFile)); err == nil {
		_ = json.Unmarshal(b, &d.hour)
	}
	// What an interrupted process left. Another one may still be finishing
	// its downloads next to this one, so only what nobody writes any more.
	d.sweepParts()
	return d, nil
}

func freeBytes(dir string) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return int64(st.Bavail) * int64(st.Bsize), nil
}

func (d *disk) path(name string) string { return filepath.Join(d.dir, name) }

func (d *disk) enabled() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.cap > 0
}

func (d *disk) setLimits(capBytes, minFree int64) {
	d.mu.Lock()
	d.cap, d.minFree = max(capBytes, 0), max(minFree, 0)
	d.mu.Unlock()
	d.tidy()
}

type file struct {
	name string
	size int64
	used time.Time
}

// files lists the complete copies, the one used longest ago first.
func (d *disk) files() []file {
	list, err := os.ReadDir(d.dir)
	if err != nil {
		return nil
	}
	var out []file
	for _, de := range list {
		if !nameRe.MatchString(de.Name()) {
			continue
		}
		if fi, err := de.Info(); err == nil {
			out = append(out, file{de.Name(), fi.Size(), fi.ModTime()})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].used.Before(out[j].used) })
	return out
}

func (d *disk) tidy() {
	d.sweepParts()
	d.mu.Lock()
	defer d.mu.Unlock()
	d.makeRoom(0)
}

func (d *disk) giveWay() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if free, err := d.free(d.dir); err == nil && free < d.minFree {
		d.makeRoom(0)
	}
}

func (d *disk) sweepParts() {
	list, _ := os.ReadDir(d.dir)
	for _, de := range list {
		if !strings.HasSuffix(de.Name(), partExt) {
			continue
		}
		if fi, err := de.Info(); err == nil && time.Since(fi.ModTime()) > flightLimit {
			_ = os.Remove(d.path(de.Name()))
		}
	}
}

// makeRoom removes copies until need more bytes fit, and reports whether
// they do. Called with d.mu held.
func (d *disk) makeRoom(need int64) bool {
	files := d.files()
	total := need
	var pending int64 // what the arriving copies will still take
	for name, size := range d.arriving {
		total += size
		pending += size
		if fi, err := os.Stat(d.path(name + partExt)); err == nil {
			if st, ok := fi.Sys().(*syscall.Stat_t); ok {
				pending -= min(st.Blocks*512, size)
			}
		}
	}
	for _, f := range files {
		total += f.size
	}
	free, err := d.free(d.dir)
	if err != nil {
		return false
	}
	free -= need + pending
	// Do not throw everything away for something that will not fit anyway.
	var all int64
	for _, f := range files {
		all += f.size
	}
	if need > 0 && (total-all > d.cap || free+all < d.minFree) {
		return false
	}
	for _, f := range files {
		if total <= d.cap && free >= d.minFree {
			break
		}
		if err := os.Remove(d.path(f.name)); err == nil || errors.Is(err, os.ErrNotExist) {
			total -= f.size
			free += f.size
		}
	}
	return total <= d.cap && free >= d.minFree
}

// create opens the file of a new copy, if there is room for it.
func (d *disk) create(name string, size int64) (*os.File, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if size <= 0 || !d.makeRoom(size) {
		return nil, errNoRoom
	}
	// Two processes share the directory while a new version takes over:
	// whoever is second does not store.
	f, err := os.OpenFile(d.path(name+partExt), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if errors.Is(err, os.ErrExist) {
		return nil, errNoRoom
	}
	if err != nil {
		return nil, err
	}
	d.arriving[name] = size
	return f, nil
}

// finish makes a copy available. It is on the disk before it has its name:
// after a power cut there is no copy with holes in it.
func (d *disk) finish(name string, f *os.File) error {
	if err := f.Sync(); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := os.Rename(d.path(name+partExt), d.path(name)); err != nil {
		return err
	}
	delete(d.arriving, name)
	return nil
}

func (d *disk) drop(name string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	_ = os.Remove(d.path(name + partExt))
	delete(d.arriving, name)
}

// open opens a complete copy and notes that it was used.
func (d *disk) open(name string, size int64) (*os.File, error) {
	f, err := os.Open(d.path(name))
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err == nil && fi.Size() != size {
		_ = os.Remove(d.path(name))
		err = errors.New("the copy is not complete")
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	now := time.Now()
	_ = os.Chtimes(d.path(name), now, now)
	return f, nil
}

// latest finds the copy of an entry without knowing its version.
func (d *disk) latest(id string) (string, int64, bool) {
	list, _ := filepath.Glob(d.path(id + "-*"))
	var best string
	var bestAt time.Time
	for _, p := range list {
		fi, err := os.Stat(p)
		if err == nil && nameRe.MatchString(filepath.Base(p)) && fi.ModTime().After(bestAt) {
			best, bestAt = filepath.Base(p), fi.ModTime()
		}
	}
	if best == "" {
		return "", 0, false
	}
	size, err := strconv.ParseInt(nameRe.FindStringSubmatch(best)[1], 10, 64)
	return best, size, err == nil
}

// count notes what was served, and from where.
func (d *disk) count(now time.Time, size int64, hit bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	h := now.Unix() / 3600
	b := &d.hour[h%hours]
	if b.Hour != h {
		*b = hourStats{Hour: h}
	}
	if hit {
		b.Hits++
		b.HitBytes += size
	} else {
		b.Misses++
		b.MissBytes += size
	}
	if now.Sub(d.saved) > time.Minute {
		d.saved = now
		d.save()
	}
}

// save keeps the counters over a restart. Losing the last minute is fine.
func (d *disk) save() {
	if b, err := json.Marshal(d.hour); err == nil {
		tmp := d.path(statsFile + ".tmp")
		if os.WriteFile(tmp, b, 0o600) == nil {
			_ = os.Rename(tmp, d.path(statsFile))
		}
	}
}

func (d *disk) stats(now time.Time) Stats {
	d.mu.Lock()
	defer d.mu.Unlock()
	st := Stats{CapBytes: d.cap}
	for _, f := range d.files() {
		st.Entries++
		st.UsedBytes += f.size
	}
	for _, size := range d.arriving {
		st.UsedBytes += size
	}
	h := now.Unix() / 3600
	for _, b := range d.hour {
		if b.Hour > h-hours && b.Hour <= h {
			st.Hits += b.Hits
			st.Misses += b.Misses
			st.HitBytes += b.HitBytes
			st.MissBytes += b.MissBytes
		}
	}
	return st
}
