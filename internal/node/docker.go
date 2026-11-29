package node

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/saschazesiger/CI-Plane/internal/engine"
	"github.com/saschazesiger/CI-Plane/internal/model"
)

// Labels. Everything of one runner carries labelRunner, which is what List
// and Remove go by. Shared objects carry labelRole instead, so the engine
// never sees them as runners and never removes them.
const (
	labelRunner = "ci-plane.runner"
	labelRole   = "ci-plane.role" // mirror, externals, probe
	mirrorName  = "ci-plane-mirror"
	// dockerGID owns the socket of the inner daemon. It is the group docker
	// of the official runner image; the runner container also gets it with
	// --group-add, so custom images work as well.
	dockerGID = "123"
	// cgroupSlice is the systemd slice of all runners on a worker. It sits
	// at the top of the hierarchy, next to system.slice and user.slice. Its
	// memory limit is what all runners together may use, so that a job can
	// take what the others leave without endangering the server; its CPU
	// weight is the priority of the worker, which holds against everything
	// on the server (a weight on a container would only rank it among its
	// siblings). No dash in the name: systemd would nest "ci-plane.slice"
	// inside "ci.slice".
	cgroupSlice = "ciplane.slice"
	// lowWeight is the CPUWeight of the slice for the priority low;
	// normalWeight is the default of every slice.
	lowWeight    = "25"
	normalWeight = "100"
	// labelOOMBase carries, on the runner container, how often the slice had
	// run out of memory when the runner started. More at its end means the
	// slice was full while the runner lived.
	labelOOMBase = "ci-plane.oom-base"
)

var nameRe = regexp.MustCompile(`^ci-plane-[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

func checkName(name string) error {
	if !nameRe.MatchString(name) || len(name) > 100 {
		return fmt.Errorf("refusing to touch %q: CI-Plane only manages Docker objects named ci-plane-...", name)
	}
	return nil
}

// removeScript removes every Docker object of runner $n and fails if any is
// left. Containers go first (with their anonymous volumes), then the network
// (after the mirror left it), then the named volumes.
const removeScript = `l="` + labelRunner + `=$n"
ids=$(docker ps -aq --filter "label=$l")
[ -z "$ids" ] || docker rm -f -v $ids >/dev/null
docker rm -f -v "$n-runner" "$n-dind" "$n-priority" >/dev/null 2>&1 || :
for x in $(docker network ls -q --filter "label=$l"); do
  docker network disconnect -f "$x" ` + mirrorName + ` >/dev/null 2>&1 || :
  docker network rm "$x" >/dev/null
done
vols=$(docker volume ls -q --filter "label=$l")
[ -z "$vols" ] || docker volume rm -f $vols >/dev/null
left=$(docker ps -aq --filter "label=$l"; docker volume ls -q --filter "label=$l"; docker network ls -q --filter "label=$l")
if [ -n "$left" ]; then echo "Docker objects of $n are still there after removing them: $(echo $left)" >&2; exit 1; fi
`

// externalsScript sets $ext to the volume that holds the runner tools of
// image $img. Container jobs mount <runner>/externals from the daemon that
// runs them, so the inner daemon needs them at the same path. Copying 600 MB
// per job would take seconds; one read-only copy per image version is shared
// by all runners instead.
const externalsScript = `ext=ci-plane-externals-$(docker image inspect -f '{{.Id}}' "$img" | sed 's/^sha256://' | cut -c1-12)
docker volume create --label ` + labelRole + `=externals "$ext" >/dev/null
`

// fillExternals copies the runner tools into $ext unless that was finished
// before; the marker is written last, so an interrupted copy is redone, over
// what is there. Runners that start at the same moment would copy into each
// other's files: a lock in the volume lets one of them copy and the others
// find the copy done.
const fillExternals = `docker run --rm --network none -u 0 -v "$ext:/e" --entrypoint sh "$img" -c 'exec 9>/e/.ci-plane-lock; flock 9 2>/dev/null || :; test -f /e/.ci-plane-ready || { cp -a --remove-destination /home/runner/externals/. /e/ && touch /e/.ci-plane-ready; }'
`

// limitsScript sets $lim to the resource flags of both containers. CPU gets
// a weight and never a limit: a job uses every CPU nobody else wants, and
// the weight decides who gets how much when the CPUs are contended. Job
// containers run in the cgroup of the daemon container, so its weight and
// its memory cover them all.
//
// Memory in the slice: the memory of the size is protected (memory.low: the
// kernel takes it away last), and a container may grow up to the limit of
// one job; all runners together are held by the limit of the slice. Without
// the slice (no systemd, or cgroup v1) nothing holds them together, so the
// memory of the size is the limit, as it always was.
func limitsScript(spec engine.RunnerSpec) string {
	cpu, inSlice, outside := "", "", ""
	if n := model.CPUShares(spec.CPUPriority); n > 0 {
		// The shares are what is left of the priority where the slice
		// cannot be used (see sliceScript).
		cpu = " --cpu-shares " + strconv.Itoa(n)
	}
	if spec.MemMB > 0 {
		inSlice = " --memory-reservation " + strconv.Itoa(spec.MemMB) + "m"
		if spec.MemMaxMB > spec.MemMB {
			inSlice += " --memory " + strconv.Itoa(spec.MemMaxMB) + "m"
		}
		outside = " --memory " + strconv.Itoa(spec.MemMB) + "m"
	}
	return `if [ -n "$cgp" ]; then lim="--cgroup-parent $cgp` + cpu + inSlice + `"; else lim="` + strings.TrimSpace(cpu+outside) + `"; fi
`
}

// sliceScript gives the slice of the runners the CPU priority $prio and the
// memory limit $smax (bytes, or max). It runs after the first container was
// started in the slice, which is what makes systemd create it.
//
// Both are set through systemd (systemctl set-property): systemd owns the
// cgroup of the slice and writes its own values back over anything written
// there directly, at the latest on the next daemon-reload. They are set with
// --runtime, so nothing stays on the server after a reboot, and they are
// checked on every start by reading the cgroup, which needs no rights. Only
// when they are not as wanted, one short privileged container enters the
// host to call systemctl; whoever may use Docker may do that anyway.
//
// Background is CPUWeight=idle (cgroup cpu.idle, Linux 5.15 and systemd 252):
// the runners only get CPU time nothing else wants. Older systems get the
// lowest weight instead.
const sliceScript = `if [ -n "$cgp" ]; then
  g=/sys/fs/cgroup/$cgp
  slice_is() {
    [ "$(cat "$g/memory.max" 2>/dev/null)" = "$smax" ] || return 1
    case "$prio" in
      ` + model.PriorityBackground + `) [ "$(cat "$g/cpu.idle" 2>/dev/null)" = 1 ] || [ "$(cat "$g/cpu.weight" 2>/dev/null)" = 1 ] ;;
      ` + model.PriorityLow + `) [ "$(cat "$g/cpu.idle" 2>/dev/null)" != 1 ] && [ "$(cat "$g/cpu.weight" 2>/dev/null)" = ` + lowWeight + ` ] ;;
      *) [ "$(cat "$g/cpu.idle" 2>/dev/null)" != 1 ] && [ "$(cat "$g/cpu.weight" 2>/dev/null)" = ` + normalWeight + ` ] ;;
    esac
  }
  slice_set() {
    m=$smax; [ "$m" != max ] || m=infinity
    docker rm -f "$n-priority" >/dev/null 2>&1 || :
    docker run --rm --name "$n-priority" --label ` + labelRole + `=priority --privileged --pid host --network none \
      --entrypoint nsenter "$dind" -t 1 -m -- systemctl set-property --runtime "$cgp" "CPUWeight=$1" "MemoryMax=$m" >/dev/null
  }
  # systemd may answer before the kernel shows the values.
  slice_ok() { for t in 1 2 3 4 5 6 7 8 9 10; do if slice_is; then return 0; fi; sleep 0.2; done; return 1; }
  if ! slice_is; then
    # A kernel without cpu.idle takes CPUWeight=idle without any effect.
    case "$prio" in
      ` + model.PriorityBackground + `) { slice_set idle 2>/dev/null && slice_ok; } || slice_set 1 || : ;;
      ` + model.PriorityLow + `) slice_set ` + lowWeight + ` || : ;;
      *) slice_set ` + normalWeight + ` || : ;;
    esac
    slice_ok || { echo "Could not give the runners their CPU priority ($prio) and their memory limit on this worker. Check that systemd runs on it and that its SSH user may start privileged containers." >&2; exit 1; }
  fi
fi
`

// startScript starts the two containers of a runner. The JIT config arrives
// as the first line of stdin and only ever passes through printf, a shell
// builtin, into the env file of the runner container, so it is never part
// of a command line.
//
// Layout (the "dind" mode of actions-runner-controller):
//
//	<n>-net        network of the runner; the mirror joins it
//	<n>-dind       docker:dind, privileged; its data on <n>-docker
//	<n>-runner     the runner, in the network namespace of <n>-dind so that
//	               ports of service containers answer on localhost
//	<n>-work       /home/runner/_work in both: container jobs bind-mount it
//	<n>-run        /var/run in both: the socket of the inner daemon
//	externals      /home/runner/externals, read-only in <n>-dind
func startScript(spec engine.RunnerSpec) string { return startScriptFor(spec, false) }

// HostedStartScript is startScript for a machine of a pool: one that a
// provider hands out for this runner alone and takes back afterwards. The
// containers are the same as on a worker, so a job finds the same
// environment wherever it runs. What only makes sense on a server that is
// shared and kept is left out: the registry mirror, the slice with the
// memory limit and the CPU priority.
func HostedStartScript(spec engine.RunnerSpec) string {
	spec.MemMB, spec.MemMaxMB, spec.SliceMemMB, spec.CPUPriority = 0, 0, 0, ""
	return startScriptFor(spec, true)
}

func startScriptFor(spec engine.RunnerSpec, hosted bool) string {
	connectMirror := `docker network connect "$n-net" ` + mirrorName + ` >/dev/null 2>&1 || echo "The registry mirror is not running; Docker Hub is used directly." >&2
`
	useMirror := ` --registry-mirror=http://` + mirrorName + `:5000`
	if hosted {
		connectMirror, useMirror = "", ""
	}
	// The slice needs systemd as Docker's cgroup driver on cgroup v2, the
	// default of current distributions. Elsewhere each container has the
	// memory of its size as its limit, and the CPU priority is only shares,
	// which rank the runners below other containers and services.
	slice := ""
	if !hosted {
		smax := "max"
		if spec.SliceMemMB > 0 {
			smax = strconv.FormatInt(int64(spec.SliceMemMB)<<20, 10)
		}
		prio := spec.CPUPriority
		if prio == "" {
			prio = model.PriorityNormal
		}
		slice = "prio=" + q(prio) + "\nsmax=" + smax + `
cgp=
[ "$(docker info --format '{{.CgroupDriver}} {{.CgroupVersion}}' 2>/dev/null)" != "systemd 2" ] || cgp=` + cgroupSlice + `
oomb=
[ -z "$cgp" ] || oomb=$(awk '$1 == "oom" {print $2}' /sys/fs/cgroup/$cgp/memory.events.local 2>/dev/null) || :
`
	}
	lim, setSlice := " $lim", ""
	runnerLim := lim
	if !hosted {
		setSlice = sliceScript
		runnerLim += ` ${cgp:+--label ` + labelOOMBase + `=${oomb:-0}}`
	}
	return `set -e
IFS= read -r jit || :
n=` + q(spec.Name) + `
img=` + q(spec.Image) + `
dind=` + q(spec.DindImage) + `
l="` + labelRunner + `=$n"
` + slice + limitsScript(spec) + removeScript + `
for i in "$img" "$dind"; do
  docker image inspect "$i" >/dev/null 2>&1 || docker pull -q "$i" >/dev/null || { echo "Could not pull the image $i; check its name in the settings." >&2; exit 1; }
done
` + externalsScript + `
docker network create --label "$l" "$n-net" >/dev/null
for v in docker work run; do docker volume create --label "$l" "$n-$v" >/dev/null; done
` + connectMirror + `docker run -d --name "$n-dind" --label "$l" --privileged` + lim + ` --network "$n-net" \
  -e DOCKER_TLS_CERTDIR= \
  -v "$n-docker:/var/lib/docker" -v "$n-work:/home/runner/_work" -v "$n-run:/var/run" \
  -v "$ext:/home/runner/externals:ro" \
  --entrypoint sh "$dind" -c 'chmod 0777 /home/runner/_work && exec dockerd-entrypoint.sh dockerd --host=unix:///var/run/docker.sock --group=` + dockerGID + useMirror + `' >/dev/null
` + setSlice + `i=0
until docker exec "$n-dind" docker version >/dev/null 2>&1; do
  i=$((i+1))
  if [ "$i" -gt 300 ] || [ "$(docker inspect -f '{{.State.Running}}' "$n-dind")" != true ]; then
    echo "The Docker daemon of the runner did not start:" >&2
    docker logs --tail 10 "$n-dind" >&2 2>&1 || :
    exit 1
  fi
  sleep 0.2
done
docker exec "$n-dind" test -f /home/runner/externals/.ci-plane-ready || ` + fillExternals + `
printf 'ACTIONS_RUNNER_INPUT_JITCONFIG=%s\n' "$jit" | docker create --name "$n-runner" --label "$l"` + runnerLim + ` \
  --network "container:$n-dind" --group-add ` + dockerGID + ` \
  -v "$n-work:/home/runner/_work" -v "$n-run:/var/run" \
  --env-file /dev/stdin "$img" ./run.sh >/dev/null
docker start "$n-runner" >/dev/null
`
}

// Start implements engine.Fleet.
func (m *Manager) Start(ctx context.Context, w model.Worker, spec engine.RunnerSpec) error {
	if err := checkName(spec.Name); err != nil {
		return err
	}
	if spec.JITConfig == "" || strings.ContainsAny(spec.JITConfig, "\r\n") {
		return errors.New("the runner configuration from GitHub is empty or malformed")
	}
	if spec.CPUPriority != "" && !model.ValidPriority(spec.CPUPriority) {
		return fmt.Errorf("the CPU priority %q of the worker is unknown; choose one in the worker's settings", spec.CPUPriority)
	}
	if spec.Image == "" || spec.DindImage == "" {
		return errors.New("the runner image or the Docker-in-Docker image is not set in the settings")
	}
	_, err := m.sh(ctx, w, startScript(spec), spec.JITConfig+"\n")
	if err == nil {
		return nil
	}
	// A real JIT config is kilobytes long; replacing a short test value
	// would only mangle the text.
	if len(spec.JITConfig) >= 8 {
		err = errors.New(strings.ReplaceAll(err.Error(), spec.JITConfig, "[runner configuration]"))
	}
	// Undo the half start even when ctx has ended.
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	if rerr := m.Remove(cctx, w, spec.Name); rerr != nil {
		return fmt.Errorf("%w (removing what was started also failed: %v)", err, rerr)
	}
	return err
}

// Remove implements engine.Fleet.
func (m *Manager) Remove(ctx context.Context, w model.Worker, runner string) error {
	if err := checkName(runner); err != nil {
		return err
	}
	_, err := m.sh(ctx, w, "set -e\nn="+q(runner)+"\n"+removeScript, "")
	return err
}

// listScript lists the containers, volumes and networks of runners. For
// every container it also tells whether the kernel stopped a process in it
// for lack of memory (Docker keeps that after the container exited), and it
// tells how often the slice of the runners ran out of memory so far.
const listScript = `set -e
docker ps -a --filter label=` + labelRunner + ` --format 'c	{{.Label "` + labelRunner + `"}}	{{.Names}}	{{.State}}	{{.Status}}	{{.Label "` + labelOOMBase + `"}}'
docker volume ls --filter label=` + labelRunner + ` --format 'v	{{.Label "` + labelRunner + `"}}'
docker network ls --filter label=` + labelRunner + ` --format 'n	{{.Label "` + labelRunner + `"}}'
ids=$(docker ps -aq --filter label=` + labelRunner + `)
[ -z "$ids" ] || docker inspect -f 'o	{{index .Config.Labels "` + labelRunner + `"}}	{{.State.OOMKilled}}' $ids 2>/dev/null || :
s=$(awk '$1 == "oom" {print $2}' /sys/fs/cgroup/` + cgroupSlice + `/memory.events.local 2>/dev/null) || :
echo "s	${s:-0}"
`

var exitRe = regexp.MustCompile(`^Exited \((-?\d+)\)`)

// List implements engine.Fleet.
func (m *Manager) List(ctx context.Context, w model.Worker) ([]engine.Container, error) {
	out, err := m.sh(ctx, w, listScript, "")
	if err != nil {
		return nil, err
	}
	return parseList(out), nil
}

func parseList(out string) []engine.Container {
	byName := map[string]*engine.Container{}
	var order []string
	base := map[string]int{} // how often the slice was full when the runner started
	sliceOOM := -1
	for _, line := range strings.Split(out, "\n") {
		f := strings.Split(line, "\t")
		if len(f) == 2 && f[0] == "s" {
			if v, err := strconv.Atoi(f[1]); err == nil {
				sliceOOM = v
			}
			continue
		}
		if len(f) < 2 || nameRe.FindString(f[1]) == "" {
			continue
		}
		c := byName[f[1]]
		if c == nil {
			c = &engine.Container{Runner: f[1]}
			byName[f[1]] = c
			order = append(order, f[1])
		}
		switch {
		case f[0] == "c" && len(f) >= 5 && f[2] == f[1]+"-runner":
			c.Running = f[3] == "running"
			if m := exitRe.FindStringSubmatch(f[4]); m != nil {
				c.ExitCode, _ = strconv.Atoi(m[1])
			}
			if len(f) >= 6 {
				if v, err := strconv.Atoi(f[5]); err == nil {
					base[f[1]] = v
				}
			}
		case f[0] == "o" && len(f) == 3 && f[2] == "true":
			c.OOMKilled = true
		}
	}
	list := make([]engine.Container, 0, len(order))
	for _, n := range order {
		c := byName[n]
		// The slice was full while the runner lived. A runner without the
		// mark ran outside the slice; after a reboot the count starts over
		// and is below the mark.
		if b, ok := base[n]; ok && c.OOMKilled && sliceOOM > b {
			c.MemoryFull = true
		}
		list = append(list, *c)
	}
	return list
}

// Probe implements engine.Fleet: it runs a tiny container.
func (m *Manager) Probe(ctx context.Context, w model.Worker) error {
	return m.probe(ctx, w, m.settings().DindImage)
}

func (m *Manager) probe(ctx context.Context, w model.Worker, image string) error {
	id := make([]byte, 4)
	_, _ = rand.Read(id)
	name := "ci-plane-probe-" + hex.EncodeToString(id)
	_, err := m.sh(ctx, w, "set -e\ndocker run --rm --network none --label "+labelRole+"=probe --name "+name+
		" --entrypoint true "+q(image)+" >/dev/null", "")
	if err != nil {
		return fmt.Errorf("The worker could not run a test container: %v", err)
	}
	return nil
}

// mirrorScript makes sure the registry mirror runs the current image of
// $mimg. A new mirror joins the networks of running runners again.
const mirrorScript = `want=$(docker image inspect -f '{{.Id}}' "$mimg")
have=$(docker inspect -f '{{.Image}} {{.State.Running}}' ` + mirrorName + ` 2>/dev/null) || :
if [ "$have" != "$want true" ]; then
  docker rm -f ` + mirrorName + ` >/dev/null 2>&1 || :
  docker volume create --label ` + labelRole + `=mirror ` + mirrorName + ` >/dev/null
  docker run -d --name ` + mirrorName + ` --label ` + labelRole + `=mirror --restart always \
    -v ` + mirrorName + `:/var/lib/registry -e REGISTRY_PROXY_REMOTEURL=https://registry-1.docker.io "$mimg" >/dev/null
  for x in $(docker network ls -q --filter label=` + labelRunner + `); do docker network connect "$x" ` + mirrorName + ` >/dev/null 2>&1 || :; done
  echo started
fi
`

// Prepare implements api.Workers.
func (m *Manager) Prepare(ctx context.Context, w model.Worker, progress func(step string)) error {
	if progress == nil {
		progress = func(string) {}
	}
	set := m.settings()
	progress("Checking Docker")
	if _, err := m.sh(ctx, w, "docker version --format '{{.Server.Version}}'", ""); err != nil {
		return err
	}
	for _, p := range []struct{ what, image string }{
		{"the runner image", set.RunnerImage},
		{"the Docker-in-Docker image", set.DindImage},
		{"the registry mirror image", set.MirrorImage},
	} {
		progress("Pulling " + p.what)
		if _, err := m.pull(ctx, w, p.image); err != nil {
			return fmt.Errorf("Pulling %s %s failed: %v", p.what, p.image, err)
		}
	}
	progress("Preparing the runner tools")
	if _, err := m.sh(ctx, w, "set -e\nimg="+q(set.RunnerImage)+"\n"+externalsScript+fillExternals, ""); err != nil {
		return fmt.Errorf("Copying the runner tools failed: %v", err)
	}
	progress("Starting the registry mirror")
	if _, err := m.sh(ctx, w, "set -e\nmimg="+q(set.MirrorImage)+"\n"+mirrorScript, ""); err != nil {
		return fmt.Errorf("Starting the registry mirror failed: %v", err)
	}
	progress("Running a test container")
	return m.probe(ctx, w, set.DindImage)
}

// pull pulls an image and returns its id before and after. What the pull
// brought is remembered as ours, so the janitor may remove it once it is
// superseded. The image that was there before is only ours if an earlier
// pull of ours brought it: a server may have docker:dind or registry:2 for
// its own use, and those are not CI-Plane's to remove.
func (m *Manager) pull(ctx context.Context, w model.Worker, image string) ([2]string, error) {
	out, err := m.sh(ctx, w, `set -e
i=`+q(image)+`
docker image inspect -f '{{.Id}}' "$i" 2>/dev/null || echo none
docker pull -q "$i" >/dev/null
docker image inspect -f '{{.Id}}' "$i"`, "")
	if err != nil {
		return [2]string{}, err
	}
	f := strings.Fields(out)
	if len(f) != 2 {
		return [2]string{}, fmt.Errorf("unexpected answer from docker: %q", out)
	}
	ids := [2]string{f[0], f[1]}
	m.rememberImages(w.ID, ids[1])
	return ids, nil
}
