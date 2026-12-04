# The default runner image of CI-Plane: GitHub's official runner plus what jobs
# otherwise install again on every fresh runner, a little closer to
# ubuntu-latest (docs/github.md). The release workflow rebuilds it with every
# release, so the runner and the browser libraries stay current.
FROM ghcr.io/actions/actions-runner:latest

USER root

RUN apt-get update \
 && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
      build-essential git curl ca-certificates gnupg jq unzip zip xz-utils \
      age ansible-core gh \
 && rm -rf /var/lib/apt/lists/*

# The system libraries of Chromium, Firefox and WebKit, as Playwright lists
# them. Node is here only for this step.
RUN --mount=type=bind,from=node:24-bookworm-slim,source=/usr/local,target=/opt/node \
    PATH="/opt/node/bin:$PATH" npm_config_cache=/tmp/npm npx -y playwright-core install-deps chromium firefox webkit \
 && rm -rf /tmp/npm /var/lib/apt/lists/*

RUN dir="$(mktemp -d)" \
 && curl -fsSL https://awscli.amazonaws.com/awscli-exe-linux-x86_64.zip -o "$dir/aws.zip" \
 && unzip -q "$dir/aws.zip" -d "$dir" && "$dir/aws/install" >/dev/null && rm -rf "$dir"

USER runner
