#!/bin/bash
# Puts the archives of the most used actions where the runner looks before it
# downloads one (ACTIONS_RUNNER_ACTION_ARCHIVE_CACHE), as on GitHub's own
# runners. The runner still asks GitHub which commit a tag means and only
# takes an archive of exactly that commit, so an old one is never used.
# GitHub's collection has every version of everything (290 MB); this takes
# the newest of the last four major versions of each. The image is rebuilt
# every night, so tags like @v4 keep finding theirs.
set -euo pipefail
dir=${ACTIONS_RUNNER_ACTION_ARCHIVE_CACHE:?}
fetch() { # <owner/repo>
  local repo=$1 major sha
  # "<major> <commit>": the commit behind an annotated tag comes last.
  git ls-remote --tags "https://github.com/$repo" 'v[0-9]*' |
    sed -nE 's#^([0-9a-f]{40})\trefs/tags/v([0-9]+)(\^\{\})?$#\2 \1#p' |
    awk '{c[$1] = $2} END {for (m in c) print m, c[m]}' | sort -rn | head -4 |
    while read -r major sha; do
      mkdir -p "$dir/${repo/\//_}"
      curl -fsSL --retry 5 --retry-all-errors -o "$dir/${repo/\//_}/$sha.tar.gz" "https://codeload.github.com/$repo/tar.gz/$sha"
      tar -tzf "$dir/${repo/\//_}/$sha.tar.gz" >/dev/null
      echo "$repo v$major $sha"
    done
}
pids=
for repo in actions/checkout actions/cache actions/setup-node actions/setup-go actions/setup-python actions/upload-artifact actions/download-artifact \
  actions/github-script docker/login-action docker/setup-buildx-action docker/build-push-action docker/metadata-action docker/setup-qemu-action; do
  fetch "$repo" & pids="$pids $!"
done
for p in $pids; do wait "$p"; done
chmod -R a+rX "$dir"
