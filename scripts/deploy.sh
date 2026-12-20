#!/usr/bin/env bash
# Cross-compile aura and ship it (binary + web assets) to the server, then
# restart the service. Runs on the dev machine — never on the server itself.
#
# Usage:
#   ./scripts/deploy.sh [output-binary]
#
# Settings, from the environment or from deploy/deploy.env (gitignored; copy
# deploy/deploy.env.example — the environment wins over the file):
#   AURA_DEPLOY_HOST   ssh target, e.g. user@server        (required)
#   AURA_DEPLOY_DIR    app directory on the server          (required)
#   AURA_DEPLOY_ARCH   server GOARCH: arm64, amd64, arm     (default: arm64)
#
# The server must already be set up once (see README: deploy/aura.env and
# scripts/install-systemd.sh), and the ssh user needs sudo for systemctl.
#
# SSH connection multiplexing is used, so the password is asked only once
# per deploy run. For a permanent fix (no password at all) set up keys:
#   ssh-copy-id <AURA_DEPLOY_HOST>
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"

env_host="${AURA_DEPLOY_HOST:-}"
env_dir="${AURA_DEPLOY_DIR:-}"
env_arch="${AURA_DEPLOY_ARCH:-}"
if [[ -f "$ROOT/deploy/deploy.env" ]]; then
	# shellcheck source=/dev/null
	. "$ROOT/deploy/deploy.env"
fi
HOST="${env_host:-${AURA_DEPLOY_HOST:-}}"
REMOTE_DIR="${env_dir:-${AURA_DEPLOY_DIR:-}}"
ARCH="${env_arch:-${AURA_DEPLOY_ARCH:-arm64}}"
REMOTE_DIR="${REMOTE_DIR%/}"
if [[ -z "$HOST" || -z "$REMOTE_DIR" ]]; then
	echo "deploy target not set: copy deploy/deploy.env.example to deploy/deploy.env" >&2
	echo "and fill in AURA_DEPLOY_HOST and AURA_DEPLOY_DIR (or export them)." >&2
	exit 1
fi
BIN="${1:-aura-linux-$ARCH}"

# Reuse a single SSH connection (one password prompt) for the binary copy,
# web copy, restart, and status check.
CTL="${TMPDIR:-/tmp}/aura-deploy-$$.sock"
SSH_OPTS=(-o ControlMaster=auto -o "ControlPath=$CTL" -o ControlPersist=60)
cleanup() {
	ssh -O exit -o "ControlPath=$CTL" "$HOST" >/dev/null 2>&1 || true
	rm -f "$CTL"
}
trap cleanup EXIT

cd "$ROOT"

echo "==> cross-compiling for linux/$ARCH"
GOOS=linux GOARCH="$ARCH" ./scripts/cross-build.sh "$BIN"

echo "==> ssh login (password asked once)"
ssh "${SSH_OPTS[@]}" "$HOST" true

echo "==> copying binary to $HOST:$REMOTE_DIR/aura"
rsync -avz -e "ssh -o ControlPath=$CTL" "$BIN" "$HOST:$REMOTE_DIR/aura"

echo "==> copying web assets to $HOST:$REMOTE_DIR/web/"
rsync -avz -e "ssh -o ControlPath=$CTL" web/ "$HOST:$REMOTE_DIR/web/"

echo "==> restarting aura"
ssh "${SSH_OPTS[@]}" "$HOST" 'sudo systemctl restart aura'

echo "==> status"
ssh "${SSH_OPTS[@]}" "$HOST" 'sudo systemctl --no-pager --lines=10 status aura'
