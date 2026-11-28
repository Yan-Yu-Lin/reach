#!/usr/bin/env bash
# Start a Stage 5 lab target container and the loopback forwarder that makes
# the lab hub API appear at http://127.0.0.1:8080 inside it.
#
#   bash target-up.sh NAME IMAGE ARCH IP [systemd]
#
# With "systemd" the container runs /sbin/init (PID 1 systemd); otherwise it
# just sleeps (no init, no sshd: the minimal-guest case).
set -Eeuo pipefail
L="$(cd "$(dirname "$0")" && pwd)"
name="$1" image="$2" arch="$3" ip="$4" mode="${5:-plain}"
docker rm -f "$name" >/dev/null 2>&1 || true
if [ "$mode" = systemd ]; then
  docker run -d --name "$name" --hostname "$name" --platform "linux/$arch" --network reach-lab --ip "$ip" \
    --privileged --cgroupns=private --tmpfs /run --tmpfs /run/lock \
    "$image" >/dev/null
  for i in $(seq 1 60); do
    s="$(docker exec "$name" systemctl is-system-running 2>/dev/null || true)"
    case "$s" in running|degraded) break ;; esac
    sleep 1
  done
  echo "$name systemd: ${s:-unknown}"
else
  docker run -d --name "$name" --hostname "$name" --platform "linux/$arch" --network reach-lab --ip "$ip" \
    "$image" sleep infinity >/dev/null
fi
docker cp "$L/fwd-$arch" "$name:/usr/local/bin/reach-lab-fwd"
docker exec -d "$name" /usr/local/bin/reach-lab-fwd 127.0.0.1:8080 10.77.0.10:8080
sleep 1
docker exec "$name" sh -c 'command -v curl >/dev/null && curl -s -o /dev/null -w "target %{http_code}\n" http://127.0.0.1:8080/setup.sh || true'
