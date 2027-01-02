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
	"github.com/saschazesiger/CI-Plane/internal/provider"
)

// Labels. Everything of one runner carries labelRunner, which is what List
// and Remove go by. Shared objects carry labelRole instead, so the engine
// never sees them as runners and never removes them.
const (
	labelRunner = "ci-plane.runner"
	labelRole   = "ci-plane.role" // mirror, cache, externals, slice, probe
	mirrorName  = "ci-plane-mirror"
	// dockerGID owns the socket of the inner daemon. It is the group docker
	// of the official runner image; the runner container also gets it with
	// --group-add, so custom images work as well.
	dockerGID = "123"
	// cgroupSlice is the systemd slice of all runners on a worker. It sits
	// at the top of the hierarchy, next to system.slice and user.slice. Its
	// memory limit is what all runners together may use, so the server keeps
	// its reserve whatever the jobs do; its CPU weight is the priority of the
	// worker, which holds against everything on the server (a weight on a
	// container would only rank it among its siblings). Each job has a slice
	// of its own inside it (see jobSliceVar). No dash in the name: systemd
	// would nest "ci-plane.slice" inside "ci.slice".
	cgroupSlice = "ciplane.slice"
	// lowWeight is the CPUWeight of the slice for the priority low;
	// normalWeight is the default of every slice.
	lowWeight    = "25"
	normalWeight = "100"
)

// jobSliceVar sets $js to the slice of the job of runner $n. A dash in the
// name of a slice means nesting, so "ciplane-<letters and digits of the
// runner's name>.slice" is a child of ciplane.slice. It holds both
// containers of the job and, through the job's Docker daemon, every
// container the job starts: its memory limit is the limit of the whole job,
// its MemoryLow the job's minimum, and its counters tell after the job
// whether the kernel stopped a process in it, and why.
const jobSliceVar = `js=ciplane-$(printf %s "$n" | tr -cd 'a-zA-Z0-9').slice
`

// onHost runs systemctl on the server: one short privileged container in
// the host's process namespace. Whoever may use Docker may do that anyway.
const onHost = `docker run --rm --name "$n-slice" --label ` + labelRole + `=slice --privileged --pid host --network none --entrypoint nsenter "$dind" -t 1 -m -- `

// kernelScript gives every machine the same kernel settings, as far as they
// can make a job fail on one and not on another. All jobs of a worker count
// against one limit of watched files, and the 128 instances of many
// distributions are gone after a few build tools ("EMFILE: too many open
// files, watch"); databases in containers ask for asynchronous I/O, search
// engines for memory maps, and every container for a kernel key. iptables of
// older images needs the modules of its tables, which no container can load.
// Values are only ever raised, and everything lasts until the next reboot,
// like the slices. Where the server does not allow it, jobs run as before.
const kernelScript = `low=
for kv in fs/inotify/max_user_instances=8192 fs/inotify/max_user_watches=1048576 fs/aio-max-nr=1048576 vm/max_map_count=1048576 kernel/keys/maxkeys=2000 kernel/keys/maxbytes=2000000; do
  [ "$(cat "/proc/sys/${kv%=*}" 2>/dev/null || echo "${kv#*=}")" -ge "${kv#*=}" ] || low="$low $kv"
done
mods=
for m in ip_tables iptable_filter iptable_nat iptable_mangle ip6_tables ip6table_filter ip6table_nat; do
  grep -q "^$m " /proc/modules 2>/dev/null || mods="$mods $m"
done
# What is built into the kernel or does not exist is in no list: one try per
# boot is enough.
[ ! -e "/run/ci-plane-modules" ] || mods=
if [ -n "$low$mods" ]; then
  docker rm -f "$n-slice" >/dev/null 2>&1 || :
  ` + onHost + `sh -c 'for m in $1; do modprobe "$m"; done; : > /run/ci-plane-modules; chmod 644 /run/ci-plane-modules; for kv in $2; do echo "${kv#*=}" > "/proc/sys/${kv%=*}"; done' sh "$mods" "$low" >/dev/null 2>&1 || :
fi
`

// What a container gets no matter how the Docker daemon of its machine is set
// up: open files as on GitHub's own runners, and shared memory that a browser
// does not run out of (it only counts as memory of the job when used).
//
// The disk of a job is thrown away with it, so nothing is gained by waiting
// until data is safe on it, and on a server with hard disks or a busy one
// that is most of the time a database in a test, a package manager or a pull
// needs. noSync tells every program of the job, also in the containers it
// starts, that the data is written; the kernel writes it when it suits. Only a
// server that loses power would lose it, and the job with it. An error number
// of 0 is a success. The profile names the 32-bit variants, as it would stop
// their programs otherwise. The flag reads the profile from the script.
const (
	noSync = `{"defaultAction":"SCMP_ACT_ALLOW","archMap":[{"architecture":"SCMP_ARCH_X86_64","subArchitectures":["SCMP_ARCH_X86","SCMP_ARCH_X32"]}],"syscalls":[{"names":["fsync","fdatasync","sync","syncfs","sync_file_range"],"action":"SCMP_ACT_ERRNO","errnoRet":0}]}`

	sameLimits = ` --ulimit nofile=65536:524288`
	sharedMem  = ` --shm-size 2g`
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
// (after the mirror and the job cache left it), then the named volumes.
const removeScript = `l="` + labelRunner + `=$n"
ids=$(docker ps -aq --filter "label=$l")
[ -z "$ids" ] || docker rm -f -v $ids >/dev/null
docker rm -f -v "$n-runner" "$n-dind" "$n-slice" "$n-priority" >/dev/null 2>&1 || :
for x in $(docker network ls -q --filter "label=$l"); do
  for c in ` + mirrorName + ` $(docker ps -a --filter label=` + labelRole + `=cache --format '{{.Names}}'); do
    docker network disconnect -f "$x" "$c" >/dev/null 2>&1 || :
  done
  docker network rm "$x" >/dev/null
done
vols=$(docker volume ls -q --filter "label=$l")
[ -z "$vols" ] || docker volume rm -f $vols >/dev/null
left=$(docker ps -aq --filter "label=$l"; docker volume ls -q --filter "label=$l"; docker network ls -q --filter "label=$l")
if [ -n "$left" ]; then echo "Docker objects of $n are still there after removing them: $(echo $left)" >&2; exit 1; fi
# The slice of the job stays after its containers are gone, with its
# counters, until it is stopped. Without systemd there is none.
if [ -d "/sys/fs/cgroup/` + cgroupSlice + `/$js" ]; then
  ` + onHost + `sh -c 'systemctl stop "$1"; systemctl revert "$1"' sh "$js" >/dev/null 2>&1 || :
fi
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

// limitsScript sets $lim to the resource flags of both containers. CPU only
// gets a weight here (which CPUs a job has is up to its slice, see
// sliceScript): it decides who gets how much when the CPUs are contended. Job
// containers run in the cgroup of the daemon container, so its weight and
// its memory cover them all.
//
// In the slice of the job, memory is set on the slice (see sliceScript).
// Without it (no systemd, or cgroup v1) nothing holds the runners together,
// so the memory of the size is the limit of each container, as it always
// was.
func limitsScript(spec engine.RunnerSpec) string {
	cpu, outside := "", ""
	if n := model.CPUShares(spec.CPUPriority); n > 0 {
		// The shares are what is left of the priority where the slice
		// cannot be used.
		cpu = " --cpu-shares " + strconv.Itoa(n)
	}
	if spec.MemMB > 0 {
		outside = " --memory " + strconv.Itoa(spec.MemMB) + "m"
	}
	return `if [ -n "$cgp" ]; then lim="--cgroup-parent $js` + cpu + `"; else lim="` + strings.TrimSpace(cpu+outside) + `"; fi
`
}

// pickCPUs reads the CPUs of the server ("online 0-7") and those of each job,
// and prints the want CPUs the fewest jobs have; nothing if that is all.
const pickCPUs = `
function each(list, add,   p, i, r, c) { split(list, p, ","); for (i in p) { split(p[i], r, "-"); for (c = r[1] + 0; c <= (r[2] == "" ? r[1] : r[2]) + 0; c++) if (add) used[c]++; else { used[c] = 0; n++; if (c > top) top = c } } }
$1 == "online" { each($2, 0); next }
NF { each($1, 1) }
END {
  if (want >= n) exit
  for (; want > 0; want--) {
    best = -1
    for (c = 0; c <= top; c++) if (c in used && !(c in mine) && (best < 0 || used[c] < used[best])) best = c
    mine[best]; out = out (out == "" ? "" : ",") best
  }
  print out
}`

// sliceScript prepares the slices: ciplane.slice gets the CPU priority $prio
// and the memory limit $smax of all runners, the slice of the job its limit
// $jmax and its minimum $jlow (bytes, or max). Setting the slice of the job
// also creates it, before its containers start.
//
// Both are set through systemd (systemctl set-property): systemd owns the
// cgroups of slices and writes its own values back over anything written
// there directly, at the latest on the next daemon-reload. They are set with
// --runtime, so nothing stays on the server after a reboot. ciplane.slice
// is checked on every start by reading its cgroup, which needs no rights,
// and only set when it is not as wanted; the slice of a job is set once per
// job.
//
// Background is CPUWeight=idle (cgroup cpu.idle, Linux 5.15 and systemd 252):
// the runners only get CPU time nothing else wants. Older systems get the
// lowest weight instead.
//
// The slice of the job also gets $ncpu CPUs of its own choice (AllowedCPUs):
// those the fewest other jobs have. Programs count the CPUs they may run on,
// so a job starts as many processes on every worker, whatever its size. Jobs
// share CPUs once there are more jobs than that; the lock has runners that
// start at the same moment choose one after the other.
//
// Where systemd cannot do it, a runner of priority normal starts without
// the slices, as on a server without systemd; a priority low or background
// would not hold, so the start fails and says why.
const sliceScript = `if [ -n "$cgp" ]; then
  g=/sys/fs/cgroup/$cgp
  slice_is() {
    [ "$(cat "$g/memory.max" 2>/dev/null)" = "$smax" ] || return 1
    idle=$(cat "$g/cpu.idle" 2>/dev/null || echo 0)
    weight=$(cat "$g/cpu.weight" 2>/dev/null || echo ` + normalWeight + `)
    case "$prio" in
      ` + model.PriorityBackground + `) [ "$idle" = 1 ] || [ "$weight" = 1 ] ;;
      ` + model.PriorityLow + `) [ "$idle" != 1 ] && [ "$weight" = ` + lowWeight + ` ] ;;
      *) [ "$idle" != 1 ] && [ "$weight" = ` + normalWeight + ` ] ;;
    esac
  }
  job_is() { [ "$(cat "$g/$js/memory.max" 2>/dev/null)" = "$jmax" ] && [ "$(cat "$g/$js/memory.low" 2>/dev/null)" = "$jlow" ]; }
  # Newer systemd only stores the values of a slice that is not running.
  set_props() {
    docker rm -f "$n-slice" >/dev/null 2>&1 || :
    ` + onHost + `sh -c 'u=$1; shift; systemctl set-property --runtime "$u" "$@" && systemctl start "$u"' sh "$@" >/dev/null
  }
  # systemd may answer before the kernel shows the values.
  wait_for() { for t in 1 2 3 4 5 6 7 8 9 10; do if "$1"; then return 0; fi; sleep 0.2; done; return 1; }
  m=$smax; [ "$m" != max ] || m=infinity
  if ! slice_is; then
    # A kernel without cpu.idle takes CPUWeight=idle without any effect.
    case "$prio" in
      ` + model.PriorityBackground + `) { set_props "$cgp" CPUWeight=idle "MemoryMax=$m" 2>/dev/null && wait_for slice_is; } || set_props "$cgp" CPUWeight=1 "MemoryMax=$m" || : ;;
      ` + model.PriorityLow + `) set_props "$cgp" CPUWeight=` + lowWeight + ` "MemoryMax=$m" || : ;;
      *) set_props "$cgp" CPUWeight=` + normalWeight + ` "MemoryMax=$m" || : ;;
    esac
  fi
  jm=$jmax; [ "$jm" != max ] || jm=infinity
  cpus=
  if [ "$ncpu" -gt 0 ]; then
    lock=${HOME:-/tmp}/.ci-plane-cpus
    if (: >> "$lock") 2>/dev/null; then exec 8>>"$lock"; flock -w 30 8 2>/dev/null || :; fi
    cpus=$({ echo "online $(cat /sys/devices/system/cpu/online)"; cat "$g"/ciplane-*.slice/cpuset.cpus 2>/dev/null; } | awk -v want="$ncpu" '` + pickCPUs + `' 2>/dev/null) || cpus=
  fi
  # A job does not swap: its limit would only make it slow, not stop it.
  job_props() { set_props "$js" "MemoryMax=$jm" "MemoryLow=$jlow" MemorySwapMax=0 "$@"; }
  if wait_for slice_is && { { [ -n "$cpus" ] && job_props "AllowedCPUs=$cpus" 2>/dev/null; } || job_props; } && wait_for job_is; then
    exec 8>&- # the next one may choose
  elif [ "$prio" = ` + model.PriorityNormal + ` ]; then
    cgp=
    exec 8>&-
  else
    echo "Could not give the runners the CPU priority $prio and their memory limits on this worker. Set the CPU priority of the worker to normal, or check that systemd runs on it and that its SSH user may start privileged containers." >&2
    exit 1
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
//	<n>-net        network of the runner; the mirror and the job cache join it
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
// shared and kept is left out: the caches, the slices with their memory
// limits and the CPU priority. The kernel settings are the same.
func HostedStartScript(spec engine.RunnerSpec) string {
	spec.MemMB, spec.MemMaxMB, spec.SliceMemMB, spec.CPUs, spec.CPUPriority = 0, 0, 0, 0, ""
	return startScriptFor(spec, true)
}

// The start of <n>-dind also writes the address of the job cache into the work
// directory, where the Node of the runner looks for it, also inside a container
// job (cmd/ci-plane-node); and makes the directory of the tools, which
// the daemon mounts into container jobs, writable for every user, as the one
// in the work directory is.
func startScriptFor(spec engine.RunnerSpec, hosted bool) string {
	// BuildKit in a container of the job cannot look up the name of the
	// mirror, so it gets the address.
	connectMirror := `mirror=
docker network connect "$n-net" ` + mirrorName + ` >/dev/null 2>&1 && mirror=$(docker inspect -f "{{with index .NetworkSettings.Networks \"$n-net\"}}{{.IPAddress}}{{end}}" ` + mirrorName + ` 2>/dev/null) || echo "The registry mirror is not running; Docker Hub is used directly." >&2
`
	useMirror := ` --registry-mirror=http://` + mirrorName + `:5000`
	if hosted || spec.NoCache {
		connectMirror, useMirror = "mirror=\n", ""
	}
	cache := noCache
	if !hosted && !spec.NoCache {
		cache = connectCache
	}
	// The slices need systemd as Docker's cgroup driver on cgroup v2, the
	// default of current distributions. Elsewhere each container has the
	// memory of its size as its limit, and the CPU priority is only shares,
	// which rank the runners below other containers and services.
	vars, setSlice := "cgp=\n"+jobSliceVar, ""
	if !hosted {
		prio := spec.CPUPriority
		if prio == "" {
			prio = model.PriorityNormal
		}
		vars = "prio=" + q(prio) + "\nsmax=" + bytesOrMax(spec.SliceMemMB) + "\njmax=" + bytesOrMax(spec.MemMaxMB) + "\nncpu=" + strconv.Itoa(max(spec.CPUs, 0)) +
			"\njlow=" + strconv.FormatInt(int64(max(spec.MemMB, 0))<<20, 10) + `
cgp=
[ "$(docker info --format '{{.CgroupDriver}} {{.CgroupVersion}}' 2>/dev/null)" != "systemd 2" ] || cgp=` + cgroupSlice + "\n" + jobSliceVar
		setSlice = sliceScript
	}
	lim := " $lim"
	return `set -e
IFS= read -r jit || :
n=` + q(spec.Name) + `
img=` + q(spec.Image) + `
dind=` + q(spec.DindImage) + `
l="` + labelRunner + `=$n"
` + vars + removeScript + `
for i in "$img" "$dind"; do
  docker image inspect "$i" >/dev/null 2>&1 || docker pull -q "$i" >/dev/null || { echo "Could not pull the image $i; check its name in the settings." >&2; exit 1; }
done
` + externalsScript + kernelScript + setSlice + limitsScript(spec) + `docker network create --label "$l" "$n-net" >/dev/null
for v in docker work run; do docker volume create --label "$l" "$n-$v" >/dev/null; done
` + connectMirror + cache + `docker run -d --name "$n-dind" --label "$l" --privileged` + lim + sameLimits + ` --network "$n-net" --dns-search . --security-opt seccomp=/dev/stdin \
  -e DOCKER_TLS_CERTDIR= -e "CI_PLANE_CACHE=$cache" -e "CI_PLANE_MIRROR=$mirror" \
  -v "$n-docker:/var/lib/docker" -v "$n-work:/home/runner/_work" -v "$n-run:/var/run" \
  -v "$ext:/home/runner/externals:ro" \
  --entrypoint sh "$dind" -c 'chmod 0777 /home/runner/_work; mkdir -p /opt/hostedtoolcache && chmod 0777 /opt/hostedtoolcache; [ -z "$CI_PLANE_CACHE" ] || echo "$CI_PLANE_CACHE" > /home/runner/_work/.ci-plane-cache; [ -z "$CI_PLANE_MIRROR" ] || printf "[registry.\"docker.io\"]\n  mirrors = [\"%s:5000\"]\n[registry.\"%s:5000\"]\n  http = true\n  insecure = true\n" "$CI_PLANE_MIRROR" "$CI_PLANE_MIRROR" > /home/runner/_work/.ci-plane-buildkitd.toml; unset CI_PLANE_MIRROR; exec dockerd-entrypoint.sh dockerd --host=unix:///var/run/docker.sock --group=` + dockerGID + ` --default-ulimit nofile=65536:524288` + useMirror + `' >/dev/null <<'CI_PLANE_PROFILE'
` + noSync + `
CI_PLANE_PROFILE
i=0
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
printf 'ACTIONS_RUNNER_INPUT_JITCONFIG=%s\n' "$jit" | docker create --name "$n-runner" --label "$l"` + lim + sameLimits + sharedMem + ` \
  --network "container:$n-dind" --group-add ` + dockerGID + ` \
  -v "$n-work:/home/runner/_work" -v "$n-run:/var/run" \
  ${pw:+-e "PLAYWRIGHT_DOWNLOAD_HOST=$pw"} --env-file /dev/stdin "$img" ./run.sh >/dev/null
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
		clean := errors.New(strings.ReplaceAll(err.Error(), spec.JITConfig, "[runner configuration]"))
		if errors.Is(err, provider.ErrPassing) {
			clean = passing{clean}
		}
		err = clean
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
	_, err := m.sh(ctx, w, "set -e\nn="+q(runner)+"\ndind="+q(m.settings().DindImage)+"\n"+jobSliceVar+removeScript, "")
	return err
}

// listScript lists the containers, volumes and networks of runners. For
// every container it also tells whether the kernel stopped a process in it
// for lack of memory (Docker keeps that after the container exited), and for
// every runner the counters of the slice of its job: how often a limit
// inside the job was reached (oom, counting the containers the job started),
// how many processes the kernel stopped (oom_kill; one limit that is reached
// can stop all processes of a container), and how often the limit of the job
// itself was reached (oom of memory.events.local).
const listScript = `set -e
docker ps -a --filter label=` + labelRunner + ` --format 'c	{{.Label "` + labelRunner + `"}}	{{.Names}}	{{.State}}	{{.Status}}'
docker volume ls --filter label=` + labelRunner + ` --format 'v	{{.Label "` + labelRunner + `"}}'
docker network ls --filter label=` + labelRunner + ` --format 'n	{{.Label "` + labelRunner + `"}}'
ids=$(docker ps -aq --filter label=` + labelRunner + `)
[ -z "$ids" ] || docker inspect -f 'o	{{index .Config.Labels "` + labelRunner + `"}}	{{.State.OOMKilled}}' $ids 2>/dev/null || :
for n in $(docker ps -a --filter label=` + labelRunner + ` --format '{{.Label "` + labelRunner + `"}}' | sort -u); do
  ` + jobSliceVar + `  f=/sys/fs/cgroup/` + cgroupSlice + `/$js/memory.events
  # The slice may be stopped between the test and the read.
  [ ! -r "$f" ] || awk -v n="$n" '$1 == "oom" {if (FILENAME ~ /local$/) l = $2; else o = $2} $1 == "oom_kill" && FILENAME !~ /local$/ {k = $2} END {printf "m\t%s\t%d\t%d\t%d\n", n, o, k, l}' "$f" "$f.local" 2>/dev/null || :
done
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
	for _, line := range strings.Split(out, "\n") {
		f := strings.Split(line, "\t")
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
		case f[0] == "c" && len(f) == 5 && f[2] == f[1]+"-runner":
			c.Running = f[3] == "running"
			if m := exitRe.FindStringSubmatch(f[4]); m != nil {
				c.ExitCode, _ = strconv.Atoi(m[1])
			}
		case f[0] == "o" && len(f) == 3 && f[2] == "true":
			c.OOMKilled = true
		case f[0] == "m" && len(f) == 5:
			// A limit inside the job was reached, or the kernel stopped a
			// process of the job while none was: all runners together
			// were at theirs, or the whole server was out of memory.
			oom, err1 := strconv.Atoi(f[2])
			kills, err2 := strconv.Atoi(f[3])
			own, err3 := strconv.Atoi(f[4])
			if err1 == nil && err2 == nil && err3 == nil && kills > 0 {
				c.OOMKilled = true
				c.OverLimit, c.InnerLimit, c.MemoryFull = own > 0, oom > 0 && own == 0, oom == 0
			}
		}
	}
	list := make([]engine.Container, 0, len(order))
	for _, n := range order {
		list = append(list, *byName[n])
	}
	return list
}

// bytesOrMax turns MB into bytes as the kernel shows a memory limit, 0 into
// max.
func bytesOrMax(mb int) string {
	if mb <= 0 {
		return "max"
	}
	return strconv.FormatInt(int64(mb)<<20, 10)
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
	progress("Starting the caches")
	if w.CacheLimitMB() > 0 {
		if _, err := m.sh(ctx, w, "set -e\nmimg="+q(set.MirrorImage)+"\n"+mirrorScript, ""); err != nil {
			return fmt.Errorf("Starting the registry mirror failed: %v", err)
		}
	}
	// Jobs run without the job cache too; the interface shows that it does not.
	if _, err := m.syncCache(ctx, w); err != nil {
		m.logf("node: the cache of %s: %v", w.Name, err)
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
