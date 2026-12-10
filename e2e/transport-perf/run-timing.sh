#!/usr/bin/env bash
# Transport timing comparison for mikrotik-rose-csi: measures end-to-end PVC
# provisioning latency (apply -> Bound) for each RouterOS management transport
# ("ssh" vs "api") against the LIVE cluster, by hot-patching the live
# MikrotikRoseStorage CR's spec.transport between phases.
#
# This is a reference benchmark, not a correctness suite — the access-modes
# suite is the functional gate. What it measures:
#   - per-cycle PVC create -> Bound wall time (N cycles per transport)
#   - mean/min/p50/p90/max per transport, via jq stats
# The driver's router-side work per CreateVolume is identical across
# transports (same CLI commands); the only difference is the management
# channel (SSH exec vs :8728 API), so this isolates transport overhead in
# the real provision path.
#
# Usage:
#   ./run-timing.sh            # both transports, N cycles each
#   ./run-timing.sh api        # one transport
#
# Env overrides: NS (default mikrotik-csi), SC (default mikrotik-rose-iscsi),
#   SIZE (1Gi), N (20), POLL (0.5s), CR_NAME (mikrotik-rose-storage),
#   BIND_TIMEOUT (180s), DELETE_TIMEOUT (120s).
#
# Requires: oc logged in, jq. Restores spec.transport to its original value
# at the end (and on interrupt).
set -uo pipefail

NS="${NS:-mikrotik-csi}"
SC="${SC:-mikrotik-rose-iscsi}"
SIZE="${SIZE:-1Gi}"
N="${N:-20}"
POLL="${POLL:-0.5}"
CR_NAME="${CR_NAME:-mikrotik-rose-storage}"
BIND_TIMEOUT="${BIND_TIMEOUT:-180}"
DELETE_TIMEOUT="${DELETE_TIMEOUT:-120}"

command -v oc >/dev/null 2>&1 || { echo "oc not found" >&2; exit 2; }
command -v jq >/dev/null 2>&1 || { echo "jq not found" >&2; exit 2; }

ORIG_TRANSPORT="$(oc -n "$NS" get mikrotikrosestorages.storage.mikrotik.com "$CR_NAME" \
  -o jsonpath='{.spec.transport}' 2>/dev/null)"
ORIG_TRANSPORT="${ORIG_TRANSPORT:-ssh}"
echo "cluster: ns=$NS sc=$SC n=$N size=$SIZE  live CR transport currently '$ORIG_TRANSPORT'"

restore_transport() {
  oc -n "$NS" patch mikrotikrosestorages.storage.mikrotik.com "$CR_NAME" \
    --type merge -p "{\"spec\":{\"transport\":\"$ORIG_TRANSPORT\"}}" >/dev/null 2>&1 || true
  echo "restored CR spec.transport=$ORIG_TRANSPORT"
}
trap restore_transport EXIT INT TERM

# Waits until the operator container logs a hot-reload line for the given
# transport. The driver's log lines live in the "operator" container (the
# deployment's default container is csi-provisioner), and logrus renders fields
# in text form: transport=ssh. Uses --since-time so a stale matching line from
# an earlier phase can't fool us. Returns 1 on timeout.
wait_hot_reload() { # transport [timeout]
  local want=$1 timeout="${2:-90}" i=0 marker
  # RFC3339 with explicit Z — oc logs --since-time rejects the bare form.
  marker="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  while (( i < timeout )); do
    if oc -n "$NS" logs deploy/mikrotik-rose-csi-operator -c operator \
         --since-time="$marker" 2>/dev/null |
       grep -qE "transport=$want( |$)"; then
      return 0
    fi
    sleep 2; i=$((i+2))
  done
  echo "hot-reload to '$want' not observed in operator logs within ${timeout}s" >&2
  return 1
}

set_transport() { # transport
  local want=$1 current
  current="$(oc -n "$NS" get mikrotikrosestorages.storage.mikrotik.com "$CR_NAME" \
    -o jsonpath='{.spec.transport}' 2>/dev/null)"
  if [[ "$current" == "$want" ]]; then
    echo
    echo "=== CR spec.transport is already '$want' (no patch, no hot-reload event) ==="
    return 0
  fi
  echo
  echo "=== patching CR spec.transport=$want ==="
  oc -n "$NS" patch mikrotikrosestorages.storage.mikrotik.com "$CR_NAME" \
    --type merge -p "{\"spec\":{\"transport\":\"$want\"}}" >/dev/null
  if wait_hot_reload "$want"; then
    echo "hot-reload confirmed via operator logs"
  else
    echo "WARNING: proceeding anyway (hot-reload line not seen)" >&2
  fi
  # Give the client a moment to settle after the swap.
  sleep 2
}

# Times one PVC lifecycle: apply -> Bound. Echoes elapsed seconds.
time_bind() { # name
  local name=$1 t0 t1
  t0="$(date +%s.%N)"
  oc apply -f - >/dev/null <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: $name
  namespace: $NS
  labels: {app: transport-perf}
spec:
  storageClassName: $SC
  accessModes: ["ReadWriteOnce"]
  volumeMode: Filesystem
  resources:
    requests:
      storage: $SIZE
EOF
  local deadline=$(( $(date +%s) + BIND_TIMEOUT )) phase
  while (( $(date +%s) < deadline )); do
    phase="$(oc -n "$NS" get pvc "$name" -o jsonpath='{.status.phase}' 2>/dev/null)"
    [[ "$phase" == "Bound" ]] && break
    sleep "$POLL"
  done
  if [[ "$phase" != "Bound" ]]; then
    echo "PVC $name did not bind (last phase=${phase:-?})" >&2
    oc -n "$NS" describe pvc "$name" 2>/dev/null | tail -6
    return 1
  fi
  t1="$(date +%s.%N)"
  echo "$t1 $t0" | awk '{printf "%.3f", $1 - $2}'
}

# Deletes the PVC and waits for it to disappear (the controller's DeleteVolume
# is async; the PVC removal is the observable signal). Bounded by
# DELETE_TIMEOUT; non-fatal on timeout (reported by the caller).
wait_pvc_gone() { # name
  local name=$1 j=0
  while (( j < DELETE_TIMEOUT )); do
    oc -n "$NS" get pvc "$name" >/dev/null 2>&1 || return 0
    sleep 2; j=$((j+2))
  done
  return 1
}

# Runs N bind cycles for one transport and prints stats.
run_phase() { # transport
  local kind=$1 durations=() d ok=0 fail=0 gone_fail=0 i
  for (( i=1; i<=N; i++ )); do
    if d="$(time_bind "perf-$kind-$i")"; then
      durations+=("$d"); ok=$((ok+1))
      printf 'cycle %d/%d: %ss\n' "$i" "$N" "$d"
    else
      fail=$((fail+1))
    fi
    # Serialize: delete, then let the controller's DeleteVolume finish before
    # the next cycle so cycles don't overlap on the router.
    oc -n "$NS" delete pvc "perf-$kind-$i" --ignore-not-found >/dev/null 2>&1 || true
    if ! wait_pvc_gone "perf-$kind-$i"; then
      gone_fail=$((gone_fail+1))
      echo "WARNING: PVC perf-$kind-$i still present after ${DELETE_TIMEOUT}s" >&2
    fi
  done
  echo
  echo "--- $kind: $ok/$N bound, $gone_fail delete-timeouts ---"
  if (( ok > 0 )); then
    printf '%s\n' "${durations[@]}" | sort -n | jq -s '
      {
        cycles: length,
        mean_s: (add / length * 1000 | round / 1000),
        min_s: min,
        p50_s: (.[length/2|floor]),
        p90_s: (.[(length*0.9|floor)]),
        max_s: max
      }'
  fi
}

transport="${1:-all}"
case "$transport" in
  all)      transport_list=(ssh api) ;;
  ssh|api)  transport_list=("$transport") ;;
  *) echo "usage: $0 [ssh|api|all]" >&2; exit 2 ;;
esac

declare -A RESULTS
for kind in "${transport_list[@]}"; do
  set_transport "$kind"
  run_phase "$kind"
done

echo
echo "=== done (CR transport restored to '$ORIG_TRANSPORT') ==="