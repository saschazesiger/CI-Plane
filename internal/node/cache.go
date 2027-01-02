package node

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/saschazesiger/CI-Plane/internal/cache"
	"github.com/saschazesiger/CI-Plane/internal/model"
	"github.com/saschazesiger/CI-Plane/internal/provider"
)

// What a worker keeps for later jobs has one limit, whatever it is: entries
// of GitHub's Actions cache (internal/cache, a container of the runner image)
// and images of Docker Hub (the registry mirror). The mirror can only be
// emptied as a whole, so it gets at most half; the job cache has the rest and
// gives up by itself what was used longest ago.

const (
	cacheRole = labelRole + "=cache"
	// cachePrefix is followed by the version of the program. A new version
	// starts next to the old one, which goes when its last job is done.
	cachePrefix = "ci-plane-cache-"
	cacheVolume = "ci-plane-cache"
	cacheBin    = "/usr/local/bin/ci-plane-cache"
	cachePort   = "8380"
	// cacheSpareMB is how much more than the least free disk the cache
	// leaves, so that it never is the reason for a worker to take no jobs.
	cacheSpareMB = 5 << 10
)

// connectCache joins the job's network with the job cache and sets $cache to
// its address there, an IP address: BuildKit in the job's Docker daemon could
// not look up a name. The newest cache comes first in the list. One that does
// not answer is left out; the job then uses GitHub's directly. $pw is where
// Playwright finds its browsers, if this cache says that it has them.
const connectCache = noCache + `for c in $(docker ps --filter label=` + cacheRole + ` --format '{{.Names}}'); do
  docker network connect "$n-net" "$c" >/dev/null 2>&1 && can=$(docker exec "$c" ` + cacheBin + ` ping 2>/dev/null) || continue
  ip=$(docker inspect -f "{{with index .NetworkSettings.Networks \"$n-net\"}}{{.IPAddress}}{{end}}" "$c" 2>/dev/null) || ip=
  if [ -n "$ip" ]; then
    cache="http://$ip:` + cachePort + `/"
    case " $can " in *" ` + cache.Abilities + ` "*) pw="http://$ip:` + cachePort + cache.PlaywrightPath + `" ;; esac
    break
  fi
done
`

// noCache is for a job without the job cache.
const noCache = "cache=\npw=\n"

// dropIdleCaches removes the job caches other than $c that no job uses: they
// are only in Docker's default network.
const dropIdleCaches = `for o in $(docker ps -a --filter label=` + cacheRole + ` --format '{{.Names}}'); do
  [ "$o" != "$c" ] || continue
  case "$(docker inspect -f '{{range $k, $v := .NetworkSettings.Networks}}{{$k}} {{end}}' "$o" 2>/dev/null)" in
    "bridge " | "") docker rm -f "$o" >/dev/null 2>&1 || : ;;
  esac
done
`

// cacheScript makes sure that the cache of the current runner image $img
// runs, sets its limits and prints its state. $known is "<image id>
// <version>" as an earlier run printed it, which saves starting a container
// to ask for the version.
const cacheScript = `set -e
id=$(docker image inspect -f '{{.Id}}' "$img" 2>/dev/null) || { echo waiting; exit 0; }
v=${known#"$id "}
if [ "$v" = "$known" ]; then
  docker rm -f ci-plane-probe-cache >/dev/null 2>&1 || :
  v=$(docker run --rm --name ci-plane-probe-cache --network none --label ` + labelRole + `=probe --entrypoint ` + cacheBin + ` "$img" version 2>/dev/null) || v=
fi
case "$v" in
  '' | *[!0-9a-f]*) c=; ` + dropIdleCaches + `  echo missing; exit 0 ;;
esac
echo "image $id $v"
c=` + cachePrefix + `$v
if [ "$(docker inspect -f '{{.State.Running}}' "$c" 2>/dev/null)" != true ]; then
  docker rm -f "$c" >/dev/null 2>&1 || :
  docker volume create --label ` + cacheRole + ` ` + cacheVolume + ` >/dev/null
  docker run -d --name "$c" --label ` + cacheRole + ` --restart always \
    --read-only --tmpfs /tmp:size=1m --cap-drop ALL --security-opt no-new-privileges --pids-limit 256 \
    --log-driver json-file --log-opt max-size=5m --log-opt max-file=2 \
    -v ` + cacheVolume + `:/var/cache/ci-plane --entrypoint ` + cacheBin + ` "$img" serve /var/cache/ci-plane >/dev/null
fi
i=0
until docker exec "$c" ` + cacheBin + ` ping >/dev/null 2>&1; do
  i=$((i+1))
  if [ "$i" -gt 50 ]; then echo "The job cache did not start:" >&2; docker logs --tail 5 "$c" >&2 2>&1 || :; exit 1; fi
  sleep 0.2
done
docker exec "$c" ` + cacheBin + ` set "$cap" "$free"
` + dropIdleCaches

// noCacheScript removes the caches of a worker that keeps nothing. A job that
// still uses the job cache keeps it until it is done.
const noCacheScript = `set -e
c=
` + dropIdleCaches + `if [ -z "$(docker ps -aq --filter label=` + cacheRole + `)" ]; then docker volume rm ` + cacheVolume + ` >/dev/null 2>&1 || :; fi
docker rm -f ` + mirrorName + ` >/dev/null 2>&1 || :
docker volume rm ` + mirrorName + ` >/dev/null 2>&1 || :
`

// mirrorLimitMB is when the registry mirror of a worker is emptied.
func mirrorLimitMB(w model.Worker) int { return w.CacheLimitMB() / 2 }

// mirrorTooBig reports whether the registry mirror has to be emptied: it
// outgrew its limit, or the worker takes no jobs for lack of disk. The job
// cache gives way before that, so the mirror is what is left to give then,
// if it holds enough to help. free is 0 when it is not known.
func mirrorTooBig(mb, limit, free, minFree int) bool {
	return mb > limit || (free > 0 && free < minFree && mb >= 1024)
}

// syncCache brings the cache of a worker in line with its settings and
// returns its state; nil means that there is nothing to tell yet.
func (m *Manager) syncCache(ctx context.Context, w model.Worker) (*provider.CacheUse, error) {
	j := m.janitorOf(w.ID)
	j.cache.Lock()
	defer j.cache.Unlock()
	limit := w.CacheLimitMB()
	if limit == 0 {
		_, err := m.sh(ctx, w, noCacheScript, "")
		return &provider.CacheUse{}, err
	}
	set := m.settings()
	mirror := int(j.mirrorMB.Load())
	out, err := m.sh(ctx, w, "img="+q(set.RunnerImage)+"\nknown="+q(j.cacheImage)+
		"\ncap="+strconv.Itoa(max(limit-mirror, 0))+"\nfree="+strconv.Itoa(set.MinDiskFreeMB+cacheSpareMB)+"\n"+cacheScript, "")
	if err != nil {
		return &provider.CacheUse{LimitMB: limit, UsedMB: mirror, Problem: "The job cache does not run: " + err.Error()}, err
	}
	use, image, err := parseCache(out)
	if err != nil {
		return nil, err
	}
	j.cacheImage = image
	if use != nil {
		use.LimitMB = limit
		use.UsedMB += mirror
	}
	return use, nil
}

// parseCache reads what cacheScript prints.
func parseCache(out string) (use *provider.CacheUse, image string, err error) {
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		switch {
		case line == "waiting": // the image comes with the preparation
			return nil, "", nil
		case line == "missing":
			return &provider.CacheUse{Problem: "The runner image in the settings has no job cache in it, so only images of Docker Hub are kept. Build your image on " +
				model.DefaultRunnerImage + " to have it."}, "", nil
		case strings.HasPrefix(line, "image "):
			image = strings.TrimPrefix(line, "image ")
		case strings.HasPrefix(line, "{"):
			var st struct {
				UsedBytes, HitBytes, MissBytes int64
				Hits, Misses                   int
			}
			if err := json.Unmarshal([]byte(line), &st); err != nil {
				return nil, "", fmt.Errorf("the job cache answered %q", line)
			}
			use = &provider.CacheUse{UsedMB: int(st.UsedBytes >> 20), Hits: st.Hits, Misses: st.Misses,
				HitMB: int(st.HitBytes >> 20), MissMB: int(st.MissBytes >> 20)}
		}
	}
	if use == nil {
		return nil, "", fmt.Errorf("the job cache did not tell its state: %q", lastLines(out, 3))
	}
	return use, image, nil
}

// cacheLoop keeps the cache of a worker running and its state current. A
// change of the settings takes effect at once.
func (m *Manager) cacheLoop(ctx context.Context, c *conn) {
	tick := time.NewTicker(m.cacheEvery)
	defer tick.Stop()
	first := time.NewTimer(min(10*time.Second, m.cacheEvery))
	defer first.Stop()
	last := ""
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-first.C:
		case <-c.cacheWake:
		}
		if st := c.Status(); !st.Connected || st.At == 0 {
			continue
		}
		w := c.worker()
		sctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		use, err := m.syncCache(sctx, w)
		cancel()
		if ctx.Err() != nil {
			return
		}
		msg := ""
		if err != nil {
			msg = err.Error()
		}
		if msg != "" && msg != last {
			m.logf("node: the cache of %s: %s", w.Name, msg)
		}
		last = msg
		if use != nil {
			c.mu.Lock()
			c.cache = use
			c.mu.Unlock()
		}
	}
}
