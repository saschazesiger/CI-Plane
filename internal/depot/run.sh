# Runs one runner of CI-Plane in a sandbox of Depot, as root. $1 is the
# runner's name, $2 the script that starts its containers, $3 after how many
# minutes a runner without a job stops.
#
# $CI_PLANE_JITCONFIG holds the runner's configuration. $result says that the
# runner runs, and then its exit code; CI-Plane reads it, and the last line of
# the output once the sandbox has ended. It ends by itself, so that it costs
# nothing while CI-Plane is away.
name=$1 start=$2 idle=$3
jit=$CI_PLANE_JITCONFIG
unset CI_PLANE_JITCONFIG
result=/tmp/ci-plane-exit

result() {
  echo "$1" >"$result.part" && chmod 644 "$result.part" && mv "$result.part" "$result"
}

run() {
  # The image has Docker, but maybe no service manager that started it.
  if ! docker info >/dev/null 2>&1; then
    service docker start >/dev/null 2>&1 || systemctl start docker >/dev/null 2>&1 || :
    i=0
    until docker info >/dev/null 2>&1; do
      i=$((i + 1))
      [ "$i" != 10 ] || setsid dockerd >/var/log/ci-plane-dockerd.log 2>&1 </dev/null &
      if [ "$i" -gt 60 ]; then
        echo "Docker did not start in the sandbox:" >&2
        docker info >&2 2>&1 || :
        tail -n 20 /var/log/ci-plane-dockerd.log >&2 2>/dev/null || :
        return 1
      fi
      sleep 1
    done
  fi

  # The same two containers as on a worker. Neither the script nor the job
  # sees the variables of the sandbox.
  printf '%s\n' "$jit" | env -i HOME=/root PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin sh -c "$start" || return 1
  unset jit
  echo "The runner $name started."

  # The runner exits after its one job. Until it takes one, there is no job
  # log (_diag/Worker_*.log) in it.
  deadline=$(($(date +%s) + idle * 60))
  busy=false
  while [ "$(docker inspect -f '{{.State.Running}}' "$name-runner" 2>/dev/null)" = true ]; do
    if [ "$busy" = false ]; then
      if docker exec "$name-runner" sh -c 'ls /home/runner/_diag/Worker_*.log >/dev/null 2>&1'; then
        busy=true
        echo "The runner $name took its job."
      elif [ "$(date +%s)" -ge "$deadline" ]; then
        echo "No job came within $idle minutes; stopping the runner."
        docker stop -t 20 "$name-runner" >/dev/null || :
        return 0
      fi
    fi
    sleep 5
  done
  code=$(docker inspect -f '{{.State.ExitCode}}' "$name-runner" 2>/dev/null || echo 1)
  if [ "$code" != 0 ]; then
    docker logs --tail 40 "$name-runner" 2>&1 || :
  fi
  return "$code"
}

result running
run
code=$?
echo "The runner $name ended with code $code"
result "$code"
# CI-Plane ends the sandbox once it has read the result, or once GitHub says
# that the job is over.
sleep 45
sync
poweroff -f || reboot -f -p || shutdown -h now
