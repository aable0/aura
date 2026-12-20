#!/usr/bin/env bash
# Install and start the systemd unit. Run it on the server, from the app
# directory (the one holding the aura binary and deploy/aura.env), as the
# user aura should run as; it calls sudo itself.
#
# deploy/aura.service is a template for /opt/aura and user "aura": this
# script fills in the directory it lives in and the current user instead.
# Override with AURA_USER / AURA_GROUP.
set -euo pipefail
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
RUN_USER="${AURA_USER:-${SUDO_USER:-$(id -un)}}"
RUN_GROUP="${AURA_GROUP:-$(id -gn "$RUN_USER")}"
if [[ ! -x "$ROOT/aura" ]]; then
  echo "missing $ROOT/aura — cross-compile on a dev machine first and copy it here:"
  echo "  ./scripts/cross-build.sh      # or ./scripts/deploy.sh, which also copies it"
  exit 1
fi
if [[ ! -f "$ROOT/deploy/aura.env" ]]; then
  echo "missing $ROOT/deploy/aura.env — copy deploy/aura.env.example and edit it"
  exit 1
fi
if [[ "$RUN_USER" == root ]]; then
  echo "refusing to run aura as root; run this as a normal user or set AURA_USER"
  exit 1
fi
echo "installing aura.service: directory $ROOT, user $RUN_USER:$RUN_GROUP"
sed -e "s|/opt/aura|$ROOT|g" \
    -e "s|^User=.*|User=$RUN_USER|" \
    -e "s|^Group=.*|Group=$RUN_GROUP|" \
    -e '/^# Template for/,/^# the real folder/d' \
    "$ROOT/deploy/aura.service" | sudo tee /etc/systemd/system/aura.service >/dev/null
sudo systemctl daemon-reload
sudo systemctl enable --now aura
sudo systemctl --no-pager status aura
