#!/bin/sh
# Updates CI-Plane, run with Compose, to the newest image of its tag. When the new image does not
# become healthy within two minutes, CI-Plane goes back to the image it ran before, and the next run
# tries again. Runs in the directory of docker-compose.yml; ci-plane-update.timer starts it every
# night (docs/configuration.md, Automatic updates).
set -eu

service=ci-plane
container="$(docker compose ps -q "$service")"
[ -n "$container" ] || { echo "CI-Plane does not run here; start it with docker compose up -d first." >&2; exit 1; }
ref="$(docker compose config --images | head -n 1)"
old="$(docker inspect -f '{{.Image}}' "$container")"

docker compose pull -q "$service"
docker compose up -d "$service"
new="$(docker inspect -f '{{.Image}}' "$(docker compose ps -q "$service")")"
if [ "$new" = "$old" ]; then
  echo "CI-Plane is up to date."
  exit 0
fi

i=0
while [ "$i" -lt 24 ]; do
  sleep 5
  if [ "$(docker inspect -f '{{.State.Health.Status}}' "$(docker compose ps -q "$service")")" = healthy ]; then
    echo "CI-Plane updated to $new."
    docker image rm "$old" >/dev/null 2>&1 || true
    exit 0
  fi
  i=$((i + 1))
done

echo "The new image $new did not become healthy; going back to $old." >&2
docker tag "$old" "$ref"
docker compose up -d "$service"
exit 1
