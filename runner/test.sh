#!/bin/bash
# Checks a runner image before it is published: run by the release workflow
# inside the new image, as the user of the jobs. Every worker and pool takes
# the image within a day, so what is missing here would fail jobs everywhere.
set -uo pipefail
bad=0
check() { # <what> <command...>
  local what=$1 out
  shift
  if out=$("$@" 2>&1); then echo "ok      $what"; else echo "FAILED  $what: $(tail -n 3 <<<"$out")"; bad=1; fi
}
[ "$(id -un)" = runner ] || { echo "FAILED  runs as $(id -un)"; bad=1; }
for c in git git-lfs gh curl wget jq yq unzip zip xz zstd bzip2 rsync file bc tree xxd patch envsubst make gcc g++ cmake ninja pkg-config \
  shellcheck python3 pip3 pipx node npm npx corepack go gofmt aws age ansible-playbook sqlite3 psql mysql kubectl \
  ip iptables ping dig nc lsof fuser sudo; do
  check "$c" command -v "$c"
done
check "docker compose" docker compose version
check "docker buildx" docker buildx version
check "sudo without a password" sudo -n true
check "UTF-8" python3 -c 'import sys, locale; assert locale.getpreferredencoding().upper() == "UTF-8" and sys.stdout.encoding.upper() == "UTF-8"'
check "python venv" sh -c 'python3 -m venv /tmp/venv && /tmp/venv/bin/pip --version'
check "python yaml" python3 -c 'import yaml'
check "compiler" sh -c 'echo "int main(){return 0;}" | gcc -x c - -o /tmp/a.out && /tmp/a.out'
check "go" sh -c 'cd /tmp && printf "package main\nfunc main(){}\n" > m.go && go run m.go'
check "archives of actions" sh -c 'ls "$ACTIONS_RUNNER_ACTION_ARCHIVE_CACHE"/actions_checkout/*.tar.gz "$ACTIONS_RUNNER_ACTION_ARCHIVE_CACHE"/docker_build-push-action/*.tar.gz'
check "configuration of builders" sh -c 'test -w ~/.docker/buildx && test -L ~/.docker/buildx/buildkitd.default.toml'
check "job cache" /usr/local/bin/ci-plane-cache version
check "listener of the runner" /home/runner/bin/Runner.Listener --version
for n in /home/runner/externals/node*[0-9]/bin/node; do check "$n" "$n" --version; done
exit "$bad"
