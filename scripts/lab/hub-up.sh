#!/usr/bin/env bash
# Start the Stage 5 lab hub container on a Linux docker host.
#
# WARNING: do not run this on a desktop someone is using. The first version
# booted systemd containers with --cgroupns=host and the host's
# /sys/fs/cgroup mounted read-write; on 2026-11-28 Arthur's desktop session
# on omarchy (game, Steam, user services) was stopped in the same second one
# of them started (Arthur lost his session and a running game). The flags
# below now use a private cgroup namespace and no host cgroup mount, but the
# containers are still --privileged. Before running this again: drop
# --privileged (systemd needs only a private cgroupns and tmpfs /run), and run
# it only in a dedicated VM or lab box that nobody is using -- never on
# omarchy or another daily-use machine.
# Run as root from the unpacked lab bundle directory (see build-lab.sh).
#
#   bash hub-up.sh [old|new]     # which reachd to start with (default new)
#
# Lab network 10.77.0.0/24: hub 10.77.0.10, reachd API behind nginx on :8080
# (http; targets reach it through a loopback forwarder), sshd on :443 like
# jason. Nothing here touches production: throwaway key, god code
# "lab-god-code", admin password "lab-admin-password".
set -Eeuo pipefail
L="$(cd "$(dirname "$0")" && pwd)"
which="${1:-new}"
docker network inspect reach-lab >/dev/null 2>&1 || docker network create --subnet 10.77.0.0/24 reach-lab >/dev/null
docker rm -f reach-lab-hub >/dev/null 2>&1 || true
docker run -d --name reach-lab-hub --hostname reach-lab-hub --network reach-lab --ip 10.77.0.10 \
  --privileged --cgroupns=private --tmpfs /run --tmpfs /run/lock \
  reach-lab-hub >/dev/null
for i in $(seq 1 30); do docker exec reach-lab-hub systemctl is-system-running --quiet 2>/dev/null && break; docker exec reach-lab-hub systemctl is-system-running 2>/dev/null | grep -q degraded && break; sleep 1; done

god_hash="$(docker run --rm -i -v "$L:/l:ro" reach-lab-hub /l/reachd-new hash-secret <<<'lab-god-code' 2>/dev/null | tail -n 1)"
admin_hash="$(docker run --rm -i -v "$L:/l:ro" reach-lab-hub /l/reachd-new hash-secret <<<'lab-admin-password' 2>/dev/null | tail -n 1)"
docker cp "$L/reachd-$which" reach-lab-hub:/opt/reach/reachd
docker cp "$L/reachd-new" reach-lab-hub:/opt/reach/reachd-new
docker cp "$L/reachd-old" reach-lab-hub:/opt/reach/reachd-old
docker exec reach-lab-hub bash -c '
set -e
ssh-keygen -A >/dev/null
# Ubuntu 24.04 starts sshd through ssh.socket (port 22); jason listens on 443.
systemctl disable --now ssh.socket >/dev/null 2>&1 || true
printf "Port 443\n" > /etc/ssh/sshd_config.d/00-lab-port.conf
systemctl enable ssh >/dev/null 2>&1
systemctl restart ssh
mkdir -p /var/lib/reach/downloads/reach-agent
'
hostkey="$(docker exec reach-lab-hub cat /etc/ssh/ssh_host_ed25519_key.pub | awk '{print $1" "$2}')"
adminpub="$(cat "$L/admin_key.pub")"
docker exec -i reach-lab-hub tee /etc/reach/config.yaml >/dev/null <<EOF
listen_addr: 127.0.0.1:9300
db_path: /var/lib/reach/reach.db
god_code_hash: "$god_hash"
jwt_secret: "lab-jwt-secret-0123456789abcdef0123456789"
initial_admin:
  username: arthur
  password_hash: "$admin_hash"
  public_keys:
    - label: lab admin
      public_key: "$adminpub"
hub_host_keys:
  - "[10.77.0.10]:443 $hostkey"
default_hub:
  id: primary
  name: Lab hub
  public_host: 10.77.0.10
  ssh_port: 443
  proxyjump_alias: lab-hub
  api_url: http://127.0.0.1:8080
  port_range_start: 9200
  port_range_end: 9299
provisioning_enabled: true
ssh_service_name: ssh
health_interval: 10s
maintenance_interval: 1m
agent_updates:
  enabled: true
  manifest_path: /var/lib/reach/downloads/reach-agent/latest.json
EOF
docker exec reach-lab-hub chmod 600 /etc/reach/config.yaml
docker exec -i reach-lab-hub tee /etc/nginx/sites-enabled/default >/dev/null <<'EOF'
server {
    listen 8080;
    location = /setup.sh { alias /var/lib/reach/setup.sh; }
    location /downloads/reach-agent/ { alias /var/lib/reach/downloads/reach-agent/; }
    location / { proxy_pass http://127.0.0.1:9300; proxy_set_header X-Real-IP $remote_addr; }
}
EOF
docker exec -i reach-lab-hub tee /etc/systemd/system/reachd.service >/dev/null <<'EOF'
[Unit]
Description=Reach lab reachd
After=network.target ssh.service
[Service]
ExecStart=/opt/reach/reachd serve --config /etc/reach/config.yaml
Restart=always
[Install]
WantedBy=multi-user.target
EOF
docker exec reach-lab-hub bash -c 'systemctl daemon-reload && systemctl enable --now reachd && systemctl reload nginx'
for i in $(seq 1 20); do docker exec reach-lab-hub curl -fsS -o /dev/null http://127.0.0.1:8080/api/admin/health -w '%{http_code}' 2>/dev/null | grep -q . && break; sleep 1; done
docker exec reach-lab-hub curl -s -o /dev/null -w 'hub api: %{http_code}\n' http://127.0.0.1:8080/api/admin/health
