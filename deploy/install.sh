#!/bin/sh
# Installs files only; edit environment before starting the unit.
set -eu
if [ "$(id -u)" != 0 ]; then echo "Run via sudo" >&2; exit 1; fi
role=${1:-}
binary=${2:-}
case "$role" in controller|agent) ;; *) echo "Usage: $0 controller|agent /path/to/linux-binary" >&2; exit 1;; esac
[ -f "$binary" ] || { echo "Binary not found" >&2; exit 1; }
root=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
getent passwd barecluster >/dev/null || useradd --system --no-create-home --shell /usr/sbin/nologin barecluster
install -d -m 755 /opt/barecluster
install -d -m 750 -o root -g barecluster /etc/barecluster
# Don't replace a running executable in place (ETXTBSY); atomic rename is safe.
install -m 755 "$binary" /opt/barecluster/barecluster.new
mv /opt/barecluster/barecluster.new /opt/barecluster/barecluster
install -m 644 "$root/deploy/barecluster-$role.service" "/etc/systemd/system/barecluster-$role.service"
if [ "$role" = controller ]; then
  if [ ! -f /etc/barecluster/services.json ]; then
    install -m 640 -o root -g barecluster "$root/config/services.json" /etc/barecluster/services.json
  fi
  # The controller user must traverse the directory to read its bootstrap config.
  chown root:barecluster /etc/barecluster
  chmod 750 /etc/barecluster
  if [ ! -f /etc/barecluster/controller.env ]; then
    (umask 077; cat > /etc/barecluster/controller.env <<'ENV'
CLUSTER_TOKEN=REPLACE_WITH_THE_SAME_RANDOM_TOKEN_ON_ALL_NODES
LISTEN=127.0.0.1:8080
ENV
    )
  fi
else
  if [ ! -f /etc/barecluster/agent.env ]; then
    (umask 077; cat > /etc/barecluster/agent.env <<'ENV'
CLUSTER_TOKEN=REPLACE_WITH_THE_SAME_RANDOM_TOKEN_ON_ALL_NODES
NODE_ID=node1
LISTEN=127.0.0.1:9091
ADVERTISE=http://127.0.0.1:9091
CONTROLLER=http://127.0.0.1:8080
ENV
    )
  fi
fi
systemctl daemon-reload
echo "Installed. Edit /etc/barecluster/$role.env, then run:"
echo "sudo systemctl enable --now barecluster-$role"
