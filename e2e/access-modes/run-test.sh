#!/usr/bin/env bash
# E2E access-mode tests for mikrotik-rose-csi: ReadWriteOnce + ReadWriteMany
# + generic ephemeral volumes.
#
# Scenarios (run per StorageClass):
#   RWO — PVC(ReadWriteOnce): writer pod on node A writes a marker and exits;
#         reader pod on node B reads it back. Proves provision → attach →
#         format → mount → persist-across-nodes.
#   RWX — PVC(ReadWriteMany): writer pod on node A and reader pod on node B
#         run SIMULTANEOUSLY. Proves multi-attach through the RouterOS target
#         (two concurrent initiator sessions / two nvme connections / two NFS
#         mounts) and cross-node data visibility A→B.
#   EPHEMERAL — generic ephemeral volume (volumeClaimTemplate): the pod's
#         backing PVC is controller-created and pod-owned. Proves the CSIDriver
#         object's Ephemeral lifecycle mode and full provision/attach/mount/
#         delete cleanup when the pod goes away.
#
# Caveat (documented, expected): two hosts dual-mounting one ext4/xfs LUN has
# no inter-host cache coherence — the B→A direction (reader's marker visible to
# the writer) is reported as INFO only, since the writer's dcache may never see
# it. The A→B direction is deterministic (the reader's first mount on node B is
# cold, so it reads the writer's fsync'd data from the LUN). For NFS classes
# the driver forces cache-bypass mount options (noac,actimeo=0,lookupcache=none)
# on multi-node writer modes, so B→A may actually be observed there — still
# INFO-only.
#
# Cleanup signal per class: iSCSI/NVMe classes are checked against the router's
# disk table (ocp-* count); NFS volumes have NO disk-table entry by design, so
# the NFS class checks the capacity registry CR instead (one status.volumes
# entry per provisioned volume, dropped by DeleteVolume).
#
# Note: accessModes are advisory for this CSI driver (CSIDriver has
# attachRequired=false, so the attach-detach controller does not enforce
# single-node RWO). The RWO scenario tests the intended usage contract, not
# exclusivity enforcement.
#
# Usage:
#   ./run-test.sh                     # mikrotik-rose-iscsi
#   ./run-test.sh mikrotik-rose-nvme  # a specific class
#   ./run-test.sh mikrotik-rose-nfs   # a specific class (NFS)
#   ./run-test.sh all                 # all three classes
#
# Env overrides: NS (default mikrotik-csi), IMAGE, SIZE, NODE_A, NODE_B,
#   ROUTER_HOST/ROUTER_USER/ROUTER_PASS (router-side disk-count checks;
#   default pass matches the shipped sample creds — set ROUTER_PASS= to
#   skip), REGISTRY_CR (capacity registry CR name, default nfs-capacity).
set -uo pipefail

NS="${NS:-mikrotik-csi}"
IMAGE="${IMAGE:-quay.io/pmalan_rhh/mikrotik-rose-csi:latest}"
SIZE="${SIZE:-1Gi}"
ROUTER_HOST="${ROUTER_HOST:-10.0.1.1}"
ROUTER_USER="${ROUTER_USER:-csi}"
ROUTER_PASS="${ROUTER_PASS-CHANGE_ME}"
REGISTRY_CR="${REGISTRY_CR:-nfs-capacity}"
BIND_TIMEOUT="${BIND_TIMEOUT:-180}"
POD_TIMEOUT="${POD_TIMEOUT:-240}"

PASS=0; FAIL=0; INFO=0
pass() { echo "PASS: $1"; PASS=$((PASS+1)); }
fail() { echo "FAIL: $1"; FAIL=$((FAIL+1)); }
info() { echo "INFO: $1"; INFO=$((INFO+1)); }
section() { echo; echo "=== $1 ==="; }

# --- node selection -------------------------------------------------------
if [[ -z "${NODE_A:-}" || -z "${NODE_B:-}" ]]; then
  mapfile -t READY < <(oc get nodes -o json |
    jq -r '.items[] | select(any(.status.conditions[]; .type=="Ready" and .status=="True")) | .metadata.name')
  if (( ${#READY[@]} < 2 )); then
    echo "need at least 2 Ready nodes (found ${#READY[@]}); set NODE_A/NODE_B" >&2
    exit 2
  fi
  NODE_A="${NODE_A:-${READY[0]}}"
  NODE_B="${NODE_B:-${READY[1]}}"
fi
if [[ "$NODE_A" == "$NODE_B" ]]; then
  echo "NODE_A and NODE_B must differ (both are '$NODE_A')" >&2
  exit 2
fi
echo "nodes: A=$NODE_A B=$NODE_B  ns=$NS  image=$IMAGE"

# --- helpers ----------------------------------------------------------------
# Prints the number of ocp-* disks on the router, or nothing if unreachable.
router_disk_count() {
  [[ -n "$ROUTER_PASS" ]] && command -v sshpass >/dev/null 2>&1 || return 1
  local out
  out="$(sshpass -p "$ROUTER_PASS" ssh -o StrictHostKeyChecking=no -o ConnectTimeout=5 \
    "$ROUTER_USER@$ROUTER_HOST" "/disk/print" 2>/dev/null)" || return 1
  printf '%s\n' "$out" | grep -c "ocp-" || true
}

# Polls the router disk count until it is <= baseline (i.e. the test PVC's disk
# has been removed by the controller's async DeleteVolume), or times out.
# Echoes the final count; returns 0 once <= baseline is observed.
wait_router_count_le() { # baseline [timeout]
  local baseline=$1 timeout="${2:-60}" i=0 count=""
  while (( i < timeout )); do
    count="$(router_disk_count)" || true
    if [[ -n "$count" ]] && (( count <= baseline )); then echo "$count"; return 0; fi
    sleep 3; i=$((i+3))
  done
  echo "${count:-}" ; return 1
}

# Reports the router-side cleanup for a deleted test PVC as INFO.
report_router_cleanup() { # before
  local before=$1
  [[ -z "$before" ]] && return 0
  local after
  if after="$(wait_router_count_le "$before" 60)"; then
    info "router ocp-* disks $before -> $after after PVC delete (DeleteVolume cleanup confirmed)"
  else
    info "router ocp-* disks $before -> ${after:-?} (cleanup not observed within 60s)"
  fi
}

# NFS volumes are subvolume-only: they NEVER create a RouterOS disk-table
# entry, so the disk-count cleanup signal above is meaningless for them (the
# count would stay flat and falsely "confirm" cleanup). The NFS class instead
# uses the capacity registry: the controller records one status.volumes entry
# per CreateVolume and forgets it on DeleteVolume. Entries with an empty
# volumeID are startup-reconcile placeholders and are not counted.
registry_vol_count() {
  local n
  n="$(oc -n "$NS" get mikrotikrosecapacityregistry "$REGISTRY_CR" -o json 2>/dev/null |
    jq '[.status.volumes[]? | select(.volumeID != "" and .volumeID != null)] | length' 2>/dev/null)" || true
  [[ -n "$n" ]] && printf '%s\n' "$n"
}

wait_registry_le() { # baseline [timeout]
  local baseline=$1 timeout="${2:-60}" i=0 count=""
  while (( i < timeout )); do
    count="$(registry_vol_count)" || true
    if [[ -n "$count" ]] && (( count <= baseline )); then echo "$count"; return 0; fi
    sleep 3; i=$((i+3))
  done
  echo "${count:-}" ; return 1
}

report_registry_cleanup() { # before
  local before=$1
  [[ -z "$before" ]] && return 0
  local after
  if after="$(wait_registry_le "$before" 60)"; then
    info "registry volumes $before -> $after after PVC delete (DeleteVolume cleanup confirmed)"
  else
    info "registry volumes $before -> ${after:-?} (cleanup not observed within 60s)"
  fi
}

# Per-class baseline/cleanup dispatch: iSCSI/NVMe volumes are disk-table
# entries; NFS volumes are not (see registry_vol_count above).
sc_baseline() {
  if [[ "$SC" == mikrotik-rose-nfs ]]; then registry_vol_count; else router_disk_count; fi
}

sc_report_cleanup() { # before
  if [[ "$SC" == mikrotik-rose-nfs ]]; then report_registry_cleanup "$1"; else report_router_cleanup "$1"; fi
}

wait_pvc_bound() { # name [timeout]
  local name=$1 timeout="${2:-$BIND_TIMEOUT}" i=0 phase
  while (( i < timeout )); do
    phase="$(oc -n "$NS" get pvc "$name" -o jsonpath='{.status.phase}' 2>/dev/null)"
    [[ "$phase" == "Bound" ]] && return 0
    sleep 3; i=$((i+3))
  done
  oc -n "$NS" describe pvc "$name" 2>/dev/null | tail -6
  return 1
}

wait_pod_phase() { # name phase [timeout]
  local name=$1 want=$2 timeout="${3:-$POD_TIMEOUT}" i=0 phase
  while (( i < timeout )); do
    phase="$(oc -n "$NS" get pod "$name" -o jsonpath='{.status.phase}' 2>/dev/null)"
    [[ "$phase" == "$want" ]] && return 0
    [[ -z "$phase" ]] && { echo "pod $name vanished"; return 1; }
    if [[ "$phase" == "Failed" && "$want" != "Failed" ]]; then
      oc -n "$NS" describe pod "$name" 2>/dev/null | tail -8
      oc -n "$NS" logs "$name" --tail=20 2>/dev/null
      return 1
    fi
    sleep 3; i=$((i+3))
  done
  echo "timed out waiting for pod $name phase=$want (last=$phase)"
  oc -n "$NS" describe pod "$name" 2>/dev/null | tail -8
  return 1
}

wait_log_line() { # pod regex [timeout]
  local pod=$1 re=$2 timeout="${3:-$POD_TIMEOUT}" i=0
  while (( i < timeout )); do
    if oc -n "$NS" logs "$pod" 2>/dev/null | grep -qE "$re"; then return 0; fi
    sleep 2; i=$((i+2))
  done
  return 1
}

cleanup_pods() { oc -n "$NS" delete pod --ignore-not-found --wait=false "$@" >/dev/null 2>&1; }

apply_pvc() { # name accessmode
  oc apply -f - <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: $1
  namespace: $NS
  labels: {app: access-modes-e2e, sc: "$SC"}
spec:
  storageClassName: $SC
  accessModes: ["$2"]
  volumeMode: Filesystem
  resources:
    requests:
      storage: $SIZE
EOF
}

# --- scenarios ----------------------------------------------------------------

test_rwo() {
  local suf="$1" pvc="am-rwo-$1" w="am-rwo-w-$1" r="am-rwo-r-$1"
  section "RWO on $SC"
  local before; before="$(sc_baseline)" || before=""

  apply_pvc "$pvc" ReadWriteOnce
  if wait_pvc_bound "$pvc"; then pass "RWO PVC bound"; else fail "RWO PVC did not bind"; return; fi

  # Writer on node A: write marker, fsync, verify local read-back, exit.
  oc apply -f - <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: $w
  namespace: $NS
  labels: {app: access-modes-e2e, sc: "$SC"}
spec:
  restartPolicy: Never
  nodeSelector:
    kubernetes.io/hostname: $NODE_A
  containers:
  - name: t
    image: $IMAGE
    imagePullPolicy: IfNotPresent
    env:
    - name: NODE_NAME
      valueFrom: {fieldRef: {fieldPath: spec.nodeName}}
    command: ["/bin/sh", "-c"]
    args:
    - |
      set -eu
      echo "rwo-marker from \$NODE_NAME at \$(date -u +%FT%TZ)" > /data/marker.txt
      sync
      grep -q "rwo-marker from $NODE_A" /data/marker.txt || { echo LOCAL-READBACK-MISMATCH; exit 1; }
      echo WRITER-OK
    volumeMounts:
    - {name: data, mountPath: /data}
  volumes:
  - name: data
    persistentVolumeClaim: {claimName: $pvc}
EOF
  if wait_pod_phase "$w" Succeeded; then pass "RWO writer (on $NODE_A) wrote+read back"; else fail "RWO writer pod"; fi

  # Tear the writer down so node A unstages; the reader on node B must attach
  # fresh and still see the data (persistence across nodes).
  cleanup_pods "$w"
  oc apply -f - <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: $r
  namespace: $NS
  labels: {app: access-modes-e2e, sc: "$SC"}
spec:
  restartPolicy: Never
  nodeSelector:
    kubernetes.io/hostname: $NODE_B
  containers:
  - name: t
    image: $IMAGE
    imagePullPolicy: IfNotPresent
    command: ["/bin/sh", "-c"]
    args:
    - |
      set -eu
      for i in \$(seq 1 60); do [ -f /data/marker.txt ] && break; sleep 1; done
      [ -f /data/marker.txt ] || { echo MARKER-MISSING; exit 1; }
      echo "reader sees: \$(cat /data/marker.txt)"
      grep -q "rwo-marker from $NODE_A" /data/marker.txt || { echo CONTENT-MISMATCH; exit 1; }
      echo READER-OK
    volumeMounts:
    - {name: data, mountPath: /data}
  volumes:
  - name: data
    persistentVolumeClaim: {claimName: $pvc}
EOF
  if wait_pod_phase "$r" Succeeded; then pass "RWO reader (on $NODE_B) saw node A's data"; else fail "RWO reader pod"; fi

  oc -n "$NS" delete pvc "$pvc" --wait=false >/dev/null 2>&1
  cleanup_pods "$w" "$r"
  sc_report_cleanup "$before"
}

test_rwx() {
  local suf="$1" pvc="am-rwx-$1" w="am-rwx-w-$1" r="am-rwx-r-$1"
  section "RWX on $SC"
  local before; before="$(sc_baseline)" || before=""

  apply_pvc "$pvc" ReadWriteMany
  if wait_pvc_bound "$pvc"; then pass "RWX PVC bound"; else fail "RWX PVC did not bind"; return; fi

  # Writer on node A: writes marker-a, fsyncs, announces via log, then stays
  # Running (polls for the reader's marker-b for INFO, then sleeps so the
  # concurrency overlap window is wide).
  oc apply -f - <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: $w
  namespace: $NS
  labels: {app: access-modes-e2e, sc: "$SC"}
spec:
  restartPolicy: Never
  nodeSelector:
    kubernetes.io/hostname: $NODE_A
  containers:
  - name: t
    image: $IMAGE
    imagePullPolicy: IfNotPresent
    env:
    - name: NODE_NAME
      valueFrom: {fieldRef: {fieldPath: spec.nodeName}}
    command: ["/bin/sh", "-c"]
    args:
    - |
      set -eu
      echo "rwx-marker-A from \$NODE_NAME at \$(date -u +%FT%TZ)" > /data/marker-a.txt
      sync
      echo WRITER-A-WROTE
      seen=no
      for i in \$(seq 1 30); do [ -f /data/marker-b.txt ] && { seen=yes; break; }; sleep 1; done
      if [ "\$seen" = yes ]; then echo "SEES-B: \$(cat /data/marker-b.txt)"; else echo NO-B-VISIBLE; fi
      sleep 45
      echo WRITER-DONE
    volumeMounts:
    - {name: data, mountPath: /data}
  volumes:
  - name: data
    persistentVolumeClaim: {claimName: $pvc}
EOF

  # Wait until the writer has actually written+synced (log line), so the reader
  # starts with a cold cache on node B and the A->B read is deterministic.
  if wait_log_line "$w" WRITER-A-WROTE; then
    pass "RWX writer (on $NODE_A) wrote marker-a"
  else
    fail "RWX writer never wrote marker-a"; cleanup_pods "$w"; return
  fi

  # Reader on node B: verifies A's marker, then writes marker-b of its own.
  oc apply -f - <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: $r
  namespace: $NS
  labels: {app: access-modes-e2e, sc: "$SC"}
spec:
  restartPolicy: Never
  nodeSelector:
    kubernetes.io/hostname: $NODE_B
  containers:
  - name: t
    image: $IMAGE
    imagePullPolicy: IfNotPresent
    env:
    - name: NODE_NAME
      valueFrom: {fieldRef: {fieldPath: spec.nodeName}}
    command: ["/bin/sh", "-c"]
    args:
    - |
      set -eu
      for i in \$(seq 1 90); do [ -f /data/marker-a.txt ] && break; sleep 1; done
      [ -f /data/marker-a.txt ] || { echo MARKER-A-MISSING; exit 1; }
      echo "reader sees: \$(cat /data/marker-a.txt)"
      grep -q "rwx-marker-A from $NODE_A" /data/marker-a.txt || { echo CONTENT-MISMATCH; exit 1; }
      echo "rwx-marker-B from \$NODE_NAME at \$(date -u +%FT%TZ)" > /data/marker-b.txt
      sync
      echo READER-B-OK
    volumeMounts:
    - {name: data, mountPath: /data}
  volumes:
  - name: data
    persistentVolumeClaim: {claimName: $pvc}
EOF

  if wait_pod_phase "$r" Succeeded; then
    pass "RWX reader (on $NODE_B) saw node A's data cross-node"
    # Concurrency proof: the writer must still be Running while the reader ran.
    local wphase; wphase="$(oc -n "$NS" get pod "$w" -o jsonpath='{.status.phase}' 2>/dev/null)"
    if [[ "$wphase" == "Running" ]]; then
      pass "RWX writer and reader were Running simultaneously (multi-attach)"
    else
      info "writer phase at reader completion: $wphase (overlap window missed?)"
    fi
    # INFO: did the writer eventually see the reader's marker-b? (expected NO
    # on ext4 dual-mount: no inter-host cache coherence)
    local seen; seen="$(oc -n "$NS" logs "$w" 2>/dev/null | grep -E 'SEES-B|NO-B-VISIBLE' | tail -1)"
    info "B->A visibility (informational): ${seen:-n/a}"
  else
    fail "RWX reader pod"
  fi

  oc -n "$NS" delete pvc "$pvc" --wait=false >/dev/null 2>&1
  cleanup_pods "$w" "$r"
  sc_report_cleanup "$before"
}

test_ephemeral() {
  local suf="$1" p="am-eph-$1"
  section "Ephemeral generic volume on $SC"
  local before; before="$(sc_baseline)" || before=""

  # Generic ephemeral volume: the generic-ephemeral-volume controller creates
  # a pod-owned PVC from the template; kubelet provisions/stages/mounts it via
  # the CSI driver exactly like a static PVC. Requires the CSIDriver object to
  # list the Ephemeral lifecycle mode.
  oc apply -f - <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: $p
  namespace: $NS
  labels: {app: access-modes-e2e, sc: "$SC"}
spec:
  restartPolicy: Never
  nodeSelector:
    kubernetes.io/hostname: $NODE_A
  containers:
  - name: t
    image: $IMAGE
    imagePullPolicy: IfNotPresent
    env:
    - name: NODE_NAME
      valueFrom: {fieldRef: {fieldPath: spec.nodeName}}
    command: ["/bin/sh", "-c"]
    args:
    - |
      set -eu
      echo "ephemeral-marker from \$NODE_NAME at \$(date -u +%FT%TZ)" > /data/marker.txt
      sync
      grep -q "ephemeral-marker from $NODE_A" /data/marker.txt || { echo LOCAL-READBACK-MISMATCH; exit 1; }
      echo EPHEMERAL-OK
    volumeMounts:
    - {name: data, mountPath: /data}
  volumes:
  - name: data
    volumeClaimTemplate:
      spec:
        storageClassName: $SC
        accessModes: ["ReadWriteOnce"]
        resources:
          requests:
            storage: $SIZE
EOF
  if wait_pod_phase "$p" Succeeded; then
    pass "ephemeral volume: pod wrote+read back on $NODE_A"
  else
    fail "ephemeral volume pod"
  fi

  # Pod deletion must cascade: owner-ref GC removes the PVC -> DeleteVolume ->
  # router disk gone. Poll the router for cleanup.
  oc -n "$NS" delete pod "$p" --wait=false >/dev/null 2>&1
  sc_report_cleanup "$before"
}

# --- main -------------------------------------------------------------------------
targets=("$@")
(( ${#targets[@]} == 0 )) && targets=(mikrotik-rose-iscsi)
if [[ "${targets[0]}" == "all" ]]; then
  targets=(mikrotik-rose-iscsi mikrotik-rose-nvme mikrotik-rose-nfs)
fi

for SC in "${targets[@]}"; do
  SUF="$(echo "$SC" | sed 's/^mikrotik-rose-//; s/[^a-z0-9-]/-/g')"
  test_rwo "$SUF"
  test_rwx "$SUF"
  test_ephemeral "$SUF"
done

section "SUMMARY ($*)"
echo "PASS=$PASS FAIL=$FAIL INFO=$INFO"
(( FAIL == 0 )) && echo "RESULT: OK" || echo "RESULT: FAILED"
exit $(( FAIL == 0 ? 0 : 1 ))