#!/bin/bash
# Puts Node and Go where actions/setup-node and actions/setup-go look first,
# as on GitHub's own runners, so that they download nothing: the two newest
# LTS lines of Node and the two newest lines of Go, which are the ones their
# makers support, each in its latest version. The image is rebuilt every
# night, so this follows new releases by itself. The newest of each is also
# the default of a job that does not use those actions.
set -euo pipefail
cache=${RUNNER_TOOL_CACHE:?}
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

# newest <tool> <jq: is it a candidate> <how many numbers make a line>
newest() {
  curl -fsSL --retry 5 --retry-all-errors "https://raw.githubusercontent.com/actions/$1-versions/main/versions-manifest.json" |
    jq -er --argjson n "$3" '
      def nums: split(".") | map(tonumber);
      [.[] | select(.stable and ('"$2"')) | {v: .version, line: (.version | nums | .[:$n]),
        url: (.files[] | select(.platform == "linux" and .arch == "x64" and .platform_version == null) | .download_url)}]
      | group_by(.line) | map(max_by(.v | nums)) | sort_by(.line) | reverse | .[:2][] | "\(.v) \(.url)"'
}

install() {
  local tool=$1 first=1 version url dir
  while read -r version url; do
    dir=$cache/$tool/$version/x64
    mkdir -p "$tmp/$tool-$version" "$(dirname "$dir")"
    curl -fsSL --retry 5 --retry-all-errors "$url" | tar -xz -C "$tmp/$tool-$version"
    # Some archives have everything in one directory, some do not.
    mv "$(dirname "$(dirname "$(find "$tmp/$tool-$version" -path "*/bin/$tool" | awk '{print length, $0}' | sort -n | head -1 | cut -d' ' -f2-)")")" "$dir"
    rm -rf "$dir/test" # the tests of Go itself
    touch "$dir.complete"
    if [ "$first" = 1 ]; then ln -s "$dir" "/opt/$tool"; first=; fi
    echo "$tool $version"
  done
}

newest node '.lts != null' 1 > "$tmp/node.list"
newest go 'true' 2 > "$tmp/go.list"
install node < "$tmp/node.list"
install go < "$tmp/go.list"
# Node comes without corepack since version 25; workflows still enable it.
[ -e /opt/node/bin/corepack ] || PATH="/opt/node/bin:$PATH" npm install -g --no-fund --no-audit corepack
# sudo does not use the PATH of the job.
for b in node/bin/node node/bin/npm node/bin/npx node/bin/corepack go/bin/go go/bin/gofmt; do
  [ ! -e "/opt/$b" ] || ln -sf "/opt/$b" /usr/local/bin/
done
chown -R runner "$cache"
node --version && npm --version && go version
