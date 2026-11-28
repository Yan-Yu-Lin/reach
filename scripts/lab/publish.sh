#!/usr/bin/env bash
# Publish a lab agent release on the lab hub, the way deploy-jason.sh does
# (version directory, latest.txt/latest.json, setup.sh).
#   bash publish.sh v1|v2|v3|8c
set -Eeuo pipefail
L="$(cd "$(dirname "$0")" && pwd)"
case "$1" in
  8c) v="0.1.0-dev.20261104T195003Z.g8c74086afe9e" ;;
  *) v="0.3.0-lab.$1" ;;
esac
dir="$L/rel/v$v"
if [ "$1" != 8c ]; then
  docker exec reach-lab-hub mkdir -p "/var/lib/reach/downloads/reach-agent/v$v"
  docker cp "$dir/." "reach-lab-hub:/var/lib/reach/downloads/reach-agent/v$v/"
fi
printf '{"version":"%s","api_url":"http://127.0.0.1:8080"}\n' "$v" | docker exec -i reach-lab-hub tee /var/lib/reach/downloads/reach-agent/latest.json >/dev/null
printf '%s\n' "$v" | docker exec -i reach-lab-hub tee /var/lib/reach/downloads/reach-agent/latest.txt >/dev/null
docker cp "$L/setup.sh" reach-lab-hub:/var/lib/reach/setup.sh
docker exec reach-lab-hub chmod -R a+rX /var/lib/reach/downloads /var/lib/reach/setup.sh
echo "published $v"
