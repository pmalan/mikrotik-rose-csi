#!/usr/bin/env bash
# CSI spec conformance for mikrotik-rose-csi: runs the upstream
# kubernetes-csi/csi-test sanity suite (pkg/sanity, the csi-sanity suite)
# against the driver's gRPC sockets.
#
# What it does:
#   1. builds ./cmd/driver
#   2. starts a controller-mode driver process (MIKROTIK_* env config, no CR)
#   3. starts a node-mode driver process (same) — requires root: the node
#      plugin logs into the RouterOS iSCSI target (iscsiadm), formats and
#      mounts, exactly like it does on a cluster node
#   4. runs e2e/conformance (go test) against the two sockets
#   5. tears the driver processes down
#
# The controller specs need only a reachable RouterOS. The node specs need a
# host that can attach iSCSI targets (root + iscsiadm). When those are not
# available the script automatically restricts the run to the controller +
# identity specs via a Ginkgo focus filter.
#
# Env overrides:
#   ROUTER_HOST/ROUTER_USER/ROUTER_PASS  RouterOS SSH creds (default matches
#                                         the shipped sample values)
#   MIKROTIK_TRANSPORT   RouterOS access transport: ssh (default) or api
#                        (plaintext :8728). Applied to both driver processes.
#   PROTOCOL         CreateVolume "protocol" parameter: iscsi (default) or
#                    nvme-tcp. nvme-tcp also needs /dev/nvme-fabrics on this
#                    host, so it only makes sense on a suitable node.
#   SIZE             test volume size, e.g. 1Gi (default 1Gi)
#   IDEMPOTENT_COUNT sanity idempotency repeat count (default 10; 0 disables)
#   KEEP_WORKDIR=1   keep sockets+logs under /tmp for debugging
set -uo pipefail

cd "$(dirname "$0")/../.."
REPO="$PWD"

ROUTER_HOST="${ROUTER_HOST:-10.0.1.1}"
ROUTER_USER="${ROUTER_USER:-csi}"
ROUTER_PASS="${ROUTER_PASS-CHANGE_ME}"
PROTOCOL="${PROTOCOL:-}"
SIZE="${SIZE:-1Gi}"
IDEMPOTENT_COUNT="${IDEMPOTENT_COUNT:-10}"
KEEP_WORKDIR="${KEEP_WORKDIR:-0}"

WORKDIR="$(mktemp -d /tmp/mikrotik-conformance.XXXXXX)"
trap '[ "$KEEP_WORKDIR" = 1 ] || rm -rf "$WORKDIR"' EXIT

# --- size parsing (1Gi / 512Mi / raw bytes) --------------------------------
size_bytes() {
  local s="$1" n u
  n="${s%%[A-Za-z]*}"; u="$(echo "$s" | tr -dc 'A-Za-z')"
  case "$u" in
    Gi|gi) echo $(( n * 1024 * 1024 * 1024 )) ;;
    Mi|mi) echo $(( n * 1024 * 1024 )) ;;
    "" )   echo "$n" ;;
    *) echo "unparseable SIZE: $s" >&2; exit 2 ;;
  esac
}
SIZE_BYTES="$(size_bytes "$SIZE")"

# --- build ------------------------------------------------------------------
echo "==> building driver"
go build -o "$WORKDIR/mikrotik-rose-csi" ./cmd/driver || exit 1

# --- router reachability (informational) --------------------------------------
if command -v sshpass >/dev/null 2>&1 && [[ -n "$ROUTER_PASS" ]]; then
  if sshpass -p "$ROUTER_PASS" ssh -o StrictHostKeyChecking=no -o ConnectTimeout=5 \
      "$ROUTER_USER@$ROUTER_HOST" "/system/resource/get uptime" >/dev/null 2>&1; then
    echo "==> router $ROUTER_HOST reachable"
  else
    echo "WARN: router $ROUTER_HOST not reachable — controller specs will fail" >&2
  fi
fi

# --- node specs need root (iscsiadm login + mkfs + mount) -----------------------
FOCUS_ARGS=()
if [[ "$(id -u)" -ne 0 ]]; then
  echo "==> not root: running controller + identity specs only"
  echo "    (node specs need root + iscsiadm on this host; re-run with sudo for full coverage)"
  FOCUS_ARGS=(-ginkgo.focus='Controller Server|Identity Service')
elif ! command -v iscsiadm >/dev/null 2>&1; then
  echo "==> iscsiadm not found: running controller + identity specs only"
  FOCUS_ARGS=(-ginkgo.focus='Controller Server|Identity Service')
fi

# --- start driver processes ---------------------------------------------------
driver_env=(
  MIKROTIK_CR_ENABLED=false
  MIKROTIK_HOST="$ROUTER_HOST"
  MIKROTIK_USER="$ROUTER_USER"
  MIKROTIK_PASSWORD="$ROUTER_PASS"
  MIKROTIK_STORAGE=storage
  MIKROTIK_SUBVOL=k8s-vols-conformance
  MIKROTIK_PREFIX=conf
  MIKROTIK_FS_TYPE=ext4
  MIKROTIK_TARGET_PORTAL="$ROUTER_HOST"
  MIKROTIK_TRANSPORT="${MIKROTIK_TRANSPORT:-ssh}"
)

echo "==> starting controller driver (socket: $WORKDIR/controller.sock)"
env "${driver_env[@]}" CSI_ENDPOINT="$WORKDIR/controller.sock" \
  "$WORKDIR/mikrotik-rose-csi" controller >"$WORKDIR/controller.log" 2>&1 &
CTRL_PID=$!

NODE_PID=""
if [[ ${#FOCUS_ARGS[@]} -eq 0 ]]; then
  echo "==> starting node driver (socket: $WORKDIR/node.sock)"
  env "${driver_env[@]}" CSI_ENDPOINT="$WORKDIR/node.sock" NODE_ID="$(hostname)" \
    "$WORKDIR/mikrotik-rose-csi" node >"$WORKDIR/node.log" 2>&1 &
  NODE_PID=$!
fi

cleanup() {
  [[ -n "$NODE_PID" ]] && kill "$NODE_PID" 2>/dev/null
  kill "$CTRL_PID" 2>/dev/null
  wait 2>/dev/null
}
trap cleanup EXIT

# wait for the sockets to appear (driver validates config before listening)
for i in $(seq 1 30); do
  [[ -S "$WORKDIR/controller.sock" ]] && break
  sleep 0.5
done
if [[ ! -S "$WORKDIR/controller.sock" ]]; then
  echo "controller driver failed to start:" >&2; tail -20 "$WORKDIR/controller.log" >&2; exit 1
fi
if [[ -n "$NODE_PID" ]]; then
  for i in $(seq 1 30); do
    [[ -S "$WORKDIR/node.sock" ]] && break
    sleep 0.5
  done
  if [[ ! -S "$WORKDIR/node.sock" ]]; then
    echo "node driver failed to start:" >&2; tail -20 "$WORKDIR/node.log" >&2; exit 1
  fi
fi

# --- run the sanity suite ------------------------------------------------------
echo "==> running csi-test sanity suite (protocol=${PROTOCOL:-<driver default>}, size=$SIZE_BYTES)"
CSI_CONFORMANCE_NODE_ADDRESS="unix://$WORKDIR/node.sock" \
CSI_CONFORMANCE_CONTROLLER_ADDRESS="unix://$WORKDIR/controller.sock" \
CSI_CONFORMANCE_PROTOCOL="$PROTOCOL" \
CSI_CONFORMANCE_VOLUME_SIZE="$SIZE_BYTES" \
CSI_CONFORMANCE_IDEMPOTENT_COUNT="$IDEMPOTENT_COUNT" \
  go test -count=1 -v -timeout 30m ./e2e/conformance/ "${FOCUS_ARGS[@]+"${FOCUS_ARGS[@]}"}"
RC=$?

if [[ "$KEEP_WORKDIR" = 1 ]]; then
  echo "workdir kept: $WORKDIR (logs: controller.log node.log)"
fi
exit $RC