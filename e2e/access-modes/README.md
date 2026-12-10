# E2E: access-mode tests (RWO / RWX)

`run-test.sh` exercises the Kubernetes access modes against a live cluster and
all three StorageClasses (`mikrotik-rose-iscsi`, `mikrotik-rose-nvme`,
`mikrotik-rose-nfs`):

| Scenario | What it proves |
|----------|----------------|
| **RWO** | A `ReadWriteOnce` PVC provisions, attaches, gets formatted/mounted, and a writer pod on node A persists data that a reader pod on node B sees after the writer is gone (attach → detach → re-attach across nodes). |
| **RWX** | A `ReadWriteMany` PVC is multi-attached **simultaneously**: a writer pod on node A and a reader pod on node B run at the same time, and the reader sees the writer's fsync'd data (two concurrent initiator sessions / two NVMe-TCP connections / two NFS mounts against the same RouterOS target). |

## Usage

```sh
./run-test.sh                     # mikrotik-rose-iscsi
./run-test.sh mikrotik-rose-nvme  # one class
./run-test.sh mikrotik-rose-nfs   # one class (NFS)
./run-test.sh all                 # all three classes
```

Requires `oc` (logged in), `jq`, and the test image
(`quay.io/pmalan_rhh/mikrotik-rose-csi:latest`, already cached on the nodes).
Node pair is auto-detected (first two Ready nodes) or pinned via `NODE_A`/`NODE_B`.
Router-side disk-count checks use `sshpass`; set `ROUTER_PASS=` to skip them.

Env overrides: `NS`, `IMAGE`, `SIZE`, `NODE_A`, `NODE_B`, `ROUTER_HOST`,
`ROUTER_USER`, `ROUTER_PASS`, `REGISTRY_CR`, `BIND_TIMEOUT`, `POD_TIMEOUT`.

Cleanup signal per class: the iSCSI/NVMe classes count `ocp-*` entries in the
router disk table; NFS volumes never create disk-table entries (subvolume-only
provisioning), so the NFS class counts `status.volumes` entries in the
`MikrotikRoseCapacityRegistry` CR (`nfs-capacity` by default, override with
`REGISTRY_CR`) instead — same wait-for-drop semantics.

## E2E results (cluster "tnf", 2026-12-07)

Both classes, all functional assertions green:

- **iSCSI**: RWO 3/3, RWX 3/3 (incl. simultaneous multi-attach).
- **NVMe-TCP**: RWO 3/3, RWX 3/3 — **RouterOS accepts two hosts on one
  NVMe-TCP subsystem**, so NVMe volumes are genuinely RWX-capable at the
  transport level, same as iSCSI.

## Caveats (expected, by design)

- **B→A visibility is INFO-only.** Two hosts dual-mounting one ext4/xfs LUN have
  no inter-host cache coherence: the writer's dcache on node A may never observe
  the reader's new file created on node B. The A→B direction is deterministic
  (the reader's first mount on node B is cold, so it reads the writer's fsync'd
  data from the LUN). Real shared-write workloads need a cluster filesystem
  (OCFS2/GFS2) or an application-level lock manager; the access mode alone does
  not provide coherence. (For the NFS class the driver forces cache-bypass mount
  options on multi-node writer modes, so B→A may actually be observed there —
  still INFO-only.)
- **accessModes are advisory for this driver.** The CSIDriver has
  `attachRequired=false`, so the attach-detach controller does not enforce
  single-node exclusivity for RWO. The RWO scenario tests the intended usage
  contract, not enforcement.
- Dual-mounting a non-cluster filesystem RW from two hosts can corrupt it under
  concurrent metadata load. These tests use ephemeral PVCs (deleted on cleanup)
  and a minimal write pattern (one file per side) to keep that risk contained.

## Related

- `e2e/live-migration/README.md` — NVMe-oF handoff under KubeVirt live
  migration: a VM with a Block-mode NVMe root disk migrating between worker
  nodes (zero reboots, zero I/O gaps, clean controller handoff). That suite's
  dual-attach window during cutover relies on the same multi-session behavior
  proven here.