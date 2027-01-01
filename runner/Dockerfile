# The default runner image of CI-Plane: GitHub's official runner plus what jobs
# otherwise install again on every fresh runner, a little closer to
# ubuntu-latest (docs/github.md). The release workflow rebuilds it with every
# release, so the runner, the browser libraries, Node and Go stay current.
#
# Build it from the root of the repository:
#   docker build -f runner/Dockerfile .

# The job cache of a worker runs from this image (internal/cache). Without
# paths, build id and version control in it, the same source is the same file.
FROM golang:1.27-alpine AS cache
WORKDIR /src
COPY go.mod go.sum ./
COPY internal/cache internal/cache
COPY cmd/ci-plane-cache cmd/ci-plane-cache
COPY cmd/ci-plane-node cmd/ci-plane-node
RUN CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags "-s -w -buildid=" -o /out/ ./cmd/ci-plane-cache ./cmd/ci-plane-node

FROM ghcr.io/actions/actions-runner:latest

USER root

RUN apt-get update \
 && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
      build-essential git curl ca-certificates gnupg jq unzip zip xz-utils \
      age ansible-core gh \
 && rm -rf /var/lib/apt/lists/*

# The system libraries of Chromium, Firefox and WebKit, as Playwright lists
# them. This Node is here only for this step.
RUN --mount=type=bind,from=node:24-bookworm-slim,source=/usr/local,target=/opt/node \
    PATH="/opt/node/bin:$PATH" npm_config_cache=/tmp/npm npx -y playwright-core install-deps chromium firefox webkit \
 && rm -rf /tmp/npm /var/lib/apt/lists/*

RUN dir="$(mktemp -d)" \
 && curl -fsSL https://awscli.amazonaws.com/awscli-exe-linux-x86_64.zip -o "$dir/aws.zip" \
 && unzip -q "$dir/aws.zip" -d "$dir" && "$dir/aws/install" >/dev/null && rm -rf "$dir"

# Node and Go, in the place and under the names of GitHub's own runners.
ENV RUNNER_TOOL_CACHE=/opt/hostedtoolcache AGENT_TOOLSDIRECTORY=/opt/hostedtoolcache
COPY runner/install-tools.sh /tmp/install-tools.sh
RUN bash /tmp/install-tools.sh && rm /tmp/install-tools.sh
ENV PATH="$PATH:/opt/node/bin:/opt/go/bin"

# The job cache, and in front of the Node that runs actions the program that
# makes them use it. Moving that Node stores it a second time in the image, so
# the one for job containers on Alpine stays as it is: actions in those use
# GitHub's cache directly.
COPY --from=cache /out/ci-plane-cache /usr/local/bin/
COPY --from=cache --chown=runner /out/ci-plane-node /home/runner/externals/
RUN install -d -o runner -m 0700 /var/cache/ci-plane && cd /home/runner/externals \
 && for node in node*[0-9]/bin/node; do mv "$node" "$node.real" && cp -p ci-plane-node "$node" && "$node" --version; done \
 && rm ci-plane-node && ci-plane-cache version

USER runner
