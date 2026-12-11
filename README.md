# Mikrotik Rose CSI Driver

A Container Storage Interface (CSI) driver for **Mikrotik ROSE** storage. It lets
Kubernetes/OpenShift dynamically provision, snapshot, and mount persistent volumes
backed by a Mikrotik router's Btrfs filesystem, exported to nodes over **iSCSI**,
**NVMe-oF/TCP**, or **NFS** (Btrfs subvolume mounts).

- One Go binary, two modes: `mikrotik-rose-csi controller` (volume lifecycle,
  snapshots, provisioning) and `mikrotik-rose-csi node` (attach, format, mount
  on every worker node).
- One-shot OpenShift deploy: `oc apply -k manifests/`.
- Optional OLM install of the status-reporter operator: two `oc apply` commands
  against a public catalog image on quay — no build step.
- E2E-verified on RouterOS 7.25.2 + OpenShift 5 + KubeVirt, including NVMe-oF
  live-migration handoff with zero guest impact.

## Contents

- [How It Works](#how-it-works)
- [Quick Start](#quick-start)
- [Configuration Options](#configuration-options)
  - [Configuration Sources](#configuration-sources)
  - [`MikrotikRoseStorage` CR Fields](#mikrotikrosestorage-cr-fields)
  - [RouterOS Management Transport: `ssh` vs `api`](#routeros-management-transport-ssh-vs-api)
  - [CR Watch Controls](#cr-watch-controls)
- [StorageClass Options](#storageclass-options)
  - [`protocol`: `iscsi` / `nvme-tcp` / `nfs`](#protocol-iscsi--nvme-tcp--nfs)
  - [`volumeBindingMode`: use `Immediate`](#volumebindingmode-use-immediate)
  - [`allowVolumeExpansion: false`](#allowvolumeexpansion-false)
  - [`volumeMode`: Block vs Filesystem](#volumemode-block-vs-filesystem)
  - [CDI `filesystemOverhead`](#cdi-filesystemoverhead)
- [KubeVirt / OpenShift Notes](#kubevirt--openshift-notes)
- [Status-Reporter Operator (validator + OLM install)](#status-reporter-operator)
- [Deliberately Unsupported CSI Features](#deliberately-unsupported-csi-features)
- [RouterOS Quirks (E2E-verified)](#routeros-quirks-e2e-verified)
- [RouterOS Command Sequences](#routeros-command-sequences)
- [E2E Test Suites](#e2e-test-suites)
- [Building from Source](#building-from-source)
- [Tested Under Versions](#tested-under-versions)
- [License](#license)

## How It Works

```
PVC (StorageClass: mikrotik-rose-iscsi | mikrotik-rose-nvme | mikrotik-rose-nfs)
  │  Controller: CreateVolume
  ▼
RouterOS Btrfs subvolume ${subvol}/${prefix}-${volumeId}/
  │  iscsi/nvme classes: + a volume.img file-backed disk per volume, exported
  │    as iSCSI LUN (iscsi-export=yes) or NVMe-oF/TCP (nvme-tcp-export=yes)
  │  nfs class: the subvolume IS the volume — no /disk entry, no export flag;
  │    capacity is soft-accounted in a MikrotikRoseCapacityRegistry CR
  ▼
Node plugin: transport attach (iscsiadm login, raw write to /dev/nvme-fabrics,
  or mount.nfs of the subvolume's NFS export path)
  │  block-device discovery (partition-filtered), format if needed
  ▼
kubelet mount / block publish
```

- **Controller mode** talks to the router (over SSH or the native API — see
  [Management transport](#routeros-management-transport-ssh-vs-api)) and creates
  Btrfs subvolumes + file-backed exported disks for every volume and snapshot.
- **Node mode** attaches the exported target on the worker node: iSCSI via
  `iscsiadm`, NVMe-oF via plain sysfs/procfs writes (no nvme-cli on RHCOS), NFS
  via `mount.nfs` (the node image ships nfs-utils).
- **Target names are discovered, never configured**: the driver queries
  `/disk/print detail where slot="<slot>"` and follows whatever IQN/NQN the
  router reports (see [RouterOS quirks](#routeros-quirks-e2e-verified)).
- **RWX is real at the transport level**: RouterOS accepts multiple initiator
  sessions per iSCSI LUN and per NVMe-oF subsystem (verified by the
  access-modes suite on both transports). Concurrent guest writes to one
  RWX volume remain the user's responsibility (no clustered filesystem).
- Both modes **watch the `MikrotikRoseStorage` CR and hot-reload config on
  change** — no pod restarts, no rollout needed for credential or endpoint edits.

## Quick Start

### Prerequisites

- OpenShift 5 cluster with worker nodes (Linux/RHCOS; Windows is out of scope)
- A Mikrotik router running RouterOS 7.x with ROSE Btrfs storage available
- Router credentials with access to `/disk` and `/disk/btrfs/subvolume`
- `oc` and `jq` on the workstation applying the manifests

### Deploy

1. **Edit the sample connection values** in `manifests/config/operator-config.yaml`
   (`10.0.1.1`, `csi` / `CHANGE_ME`) to match your router. The CR is the
   driver's only config source — there is no Secret or env mirror in the manifests.
2. **Apply everything**:

   ```bash
   oc apply -k manifests/
   ```

   The kustomization applies, in dependency-safe order: operator namespace +
   ServiceAccount + Deployment → CRD → RBAC/SCC bindings → CSIDriver +
   StorageClasses + VolumeSnapshotClasses + CDI StorageProfiles → node
   DaemonSet → configuration CR.

3. **Verify**:

   ```bash
   oc -n mikrotik-csi get pods                       # operator + node DaemonSet pods Running
   oc get sc | grep mikrotik-rose                     # mikrotik-rose-iscsi (default virt class), mikrotik-rose-nvme, mikrotik-rose-nfs
   oc get csidriver mikrotik-rose.csi.mikrotik.com
   ```

4. **Try it** — see `manifests/examples/demo-pvc.yaml` and
   `manifests/examples/demo-snapshot.yaml`.

5. **Browse the reference samples** — `examples/` holds self-contained bundles
   per RouterOS management transport (`ssh/`, `api/`) × volume protocol
   (`iscsi`, `nvme-tcp`, `nfs`): config CR, StorageClass, demo workload each.
   See `examples/README.md` (the CRs there are watched by name — applying one
   overwrites the live config).

### Optional: install the status-reporter operator via OLM

The [status-reporter operator](#status-reporter-operator) (config validator +
router-reachability reporter for the `MikrotikRoseStorage` CR) ships as a
pre-built, public catalog image on quay — end users install it with two
commands, no build step:

```bash
oc apply -f operator/config/olm/catalogsource.yaml
oc apply -f operator/config/olm/subscription.yaml   # installs into openshift-operators
```

That is the whole install: OLM pulls the catalog image, then installs the CRD,
RBAC, and operator Deployment from the CSV (channel `alpha`, currently v0.0.1).
Verify:

```bash
oc get csv -n openshift-operators | grep mikrotik-rose   # Succeeded
oc get pods -n openshift-operators | grep mikrotik       # 1/1 Running
oc get mikrotikrosestorage -A \
  -o custom-columns='NAMESPACE:.metadata.namespace,NAME:.metadata.name,PHASE:.status.phase'
```

The operator is independent of the driver stack above — it only writes CR
`status` and never touches provisioning; it reports on any `MikrotikRoseStorage`
CR (created by the deploy above or manually). If you applied the root
kustomization, its CRD and the OLM-installed one are schema-equivalent by
design; applying both is idempotent. To publish your own catalog version, see
[Status-Reporter Operator](#status-reporter-operator) (Path B).

### Updating

Re-apply after editing manifests (`oc apply -k manifests/`). Version rollouts go
through the image tag pin in `manifests/kustomization.yaml` (`make release`
rewrites it); never `oc rollout restart` for a version bump. Config-only changes
are usually just a CR edit — the driver hot-reloads.

## Configuration Options

The driver has three layers of options. Understanding which layer controls what
avoids most confusion:

| Option | Where it lives | What it controls |
|---|---|---|
| Router connection, transport, naming | `MikrotikRoseStorage` CR (hot-reloaded) | How the driver talks to the router and names volumes |
| `protocol: iscsi` / `nvme-tcp` | StorageClass parameter | Which transport the **volume is exported over** to nodes |
| `volumeBindingMode`, `allowVolumeExpansion`, `volumeMode` | StorageClass | Kubernetes-side binding/expansion/mount semantics |

### Configuration Sources

Precedence, highest wins:

1. **`MikrotikRoseStorage` CR** — the source of truth in a cluster. Both the
   operator Deployment and the node DaemonSet watch it via a dynamic-client
   watch loop and **hot-reload on change** (atomic config swap; invalid edits are
   rejected by validation and the previous config is kept):

   ```bash
   oc -n mikrotik-csi edit mikrotikrosestorages.storage.mikrotik.com mikrotik-rose-storage
   ```

2. **`MIKROTIK_*` environment variables** — bootstrap/fallback. In a cluster
   they seed the driver before the CR is seen; outside a cluster (e.g.
   `run-driver.sh`, local conformance runs) they are the only source.

There is deliberately **no Secret mirror** of the CR config; the node plugin
gets portal/target info from the CR, and a missing CR at node startup is fatal
(CrashLoopBackOff, self-healing).

### `MikrotikRoseStorage` CR Fields

Full reference. "Env fallback" is the environment variable used when the CR
field is unset/empty.

| CR field | Env fallback | Default | Description |
|---|---|---|---|
| `host` | `MIKROTIK_HOST` | — (required) | Router IP/hostname. Required even in `api` mode: target names are discovered from the router. |
| `port` | `MIKROTIK_PORT` | `22` | SSH port (`ssh` transport only; the API transport always uses the router's API service port, 8728). |
| `user` | `MIKROTIK_USER` | — (required) | Router username. Used by **both** controller and node modes (the node discovers target names by querying the router). |
| `password` | `MIKROTIK_PASSWORD` | — (required*) | Router password. *Outside a cluster, `MIKROTIK_SSH_KEY` can replace it. |
| `transport` | `MIKROTIK_TRANSPORT` | `ssh` | RouterOS management transport: `ssh` or `api` — see below. |
| `storage` | `MIKROTIK_STORAGE` | `storage` | Btrfs filesystem label on the router. |
| `subvol` | `MIKROTIK_SUBVOL` | `k8s-vols` | Parent subvolume holding all driver volumes (and a `snapshots/` child). |
| `namePrefix` | `MIKROTIK_PREFIX` | `ocp` | Prefix for disk slots and subvolume names (`<prefix>-<volumeId>`). |
| `targetPortal` | `MIKROTIK_TARGET_PORTAL` | `<host>:3260` | iSCSI target portal `host[:port]` (node mode iSCSI login). NVMe connects to `host`:`nvmeTCPPort` instead. |
| `nvmeTCPPort` | `MIKROTIK_NVME_PORT` | `4420` | RouterOS NVMe-oF/TCP export port (disk property `nvme-tcp-server-port`; the per-disk `nvme-tcp-port=` property is inert on 7.25.2). |
| `fsType` | `MIKROTIK_FS_TYPE` | `ext4` | Filesystem mkfs'd for Filesystem-mode volumes (`ext4`/`ext3`/`ext2`/`xfs`). Block mode is never formatted. |
| `nfsStorage` | `MIKROTIK_NFS_STORAGE` | — | Btrfs **fs-label** of the NFS pool filesystem (the `fs=` value used for subvolume creation). Must name a router filesystem that is already NFS-shared; the driver never enables sharing or creates the pool. Required for `protocol: nfs`. |
| `nfsExportRoot` | `MIKROTIK_NFS_EXPORT_ROOT` | — | The pool filesystem's disk **mount-point** — the node-side NFS export root: volumes mount from `<portal-host>:/<nfsExportRoot>/<nfsSubvol>/<name>`. Required for `protocol: nfs`. |
| `nfsSubvol` | `MIKROTIK_NFS_SUBVOL` | `k8s-nfs-vols` | Parent subvolume on the pool fs holding every NFS volume (`${nfsSubvol}/${prefix}-${volumeId}`). |
| `nfsMountOptions` | `MIKROTIK_NFS_MOUNT_OPTIONS` | mode-derived | When non-empty, **replaces** the driver-derived NFS mount options entirely (see [`protocol: nfs`](#protocol-iscsi--nvme-tcp--nfs)). |

Env-only extras (no CR field): `MIKROTIK_SSH_KEY`, `MIKROTIK_SSH_KNOWN_HOSTS`
(SSH host-key checking is insecure-by-default), `MIKROTIK_MOUNT_OPTIONS`,
`CSI_ENDPOINT`.

> **Target names are discovered, not configured.** The driver interrogates the
> router (`/disk/print detail where slot="<slot>"`) for the authoritative iSCSI
> IQN (`iscsi-server-iqn`) and NVMe NQN (`nvme-tcp-server-nqn`) and follows
> whatever it reports (RouterOS form: `iqn.2000-02.com.mikrotik:<slot>`). There
> is no `baseIQN`/`baseNQN` knob: a historically locally-derived name mismatch
> broke node login with `iscsiadm: No records found` — discovery makes that
> class of error structurally impossible. Do not reintroduce locally derived
> target names.

### RouterOS management transport: `ssh` vs `api`

This option controls how the driver **talks to the router's management plane**
(CLI commands) — not how volumes are exported to nodes (that's the StorageClass
`protocol`, below).

| | `ssh` (default) | `api` (opt-in) |
|---|---|---|
| Mechanism | RouterOS CLI over SSH exec, one reused connection | RouterOS native API (`github.com/go-routeros/routeros/v3`), plaintext :8728 only — no TLS/8729 |
| Command semantics | CLI sentences as-is | Same CLI sentences; `driver/apitransport.go` translates them (`where X="Y"` → API filters, `add` params → `=key=value`, `[find]`-in-`remove` → print-query + per-`.id` delete) and renders replies back to CLI-style text, so all parsers are shared |
| Throttling exposure | Router sshd rate-limits rapid *new* logins (~14/quick burst fails); the driver avoids this by reusing one connection and pacing reconnects (see [quirks](#routeros-quirks-e2e-verified)) | One long-lived login; the SSH dial pacing is shared, so behavior matches |
| Measured (2026-12-09, RouterOS 7.25.2) | warm per-command p50 1.45 ms, cold connect 1.11 s, burst 321 cmd/s | warm p50 1.11 ms, cold connect 0.65 s, burst 467 cmd/s |
| Cluster PVC create→Bound (N=20) | mean 1.005 s, p50 0.857 s | mean 0.940 s, p50 0.851 s |

The API path is consistently but slightly faster on the management channel;
end-to-end provisioning is dominated by the shared k8s/CDI path either way
(identical p50). **`ssh` remains the shipped default by policy** — it is the
longest E2E-proven path. `api` is opt-in via CR `spec.transport: api` or
`MIKROTIK_TRANSPORT=api`; hot-reload switches transports live (the old one is
closed). Benchmark tables and reasoning: `e2e/transport-perf/README.md`.

### CR watch controls

| Env var | Default | Effect |
|---|---|---|
| `MIKROTIK_CR_ENABLED` | watching on | `false`/`0` disables CR watching entirely (env-only mode) |
| `MIKROTIK_CR_NAMESPACE` | pod's ServiceAccount namespace | Namespace to watch the CR in |
| `MIKROTIK_CR_NAME` | `mikrotik-rose-storage` | CR name to watch (a single named CR; other CRs are ignored) |
| `MIKROTIK_REGISTRY_CR_NAME` | `nfs-capacity` | Name of the `MikrotikRoseCapacityRegistry` CR used for NFS capacity accounting (controller mode; see [`protocol: nfs`](#protocol-iscsi--nvme-tcp--nfs)) |

## StorageClass Options

Three StorageClasses ship: `mikrotik-rose-iscsi` (flagged as the cluster default
virt class), `mikrotik-rose-nvme`, and `mikrotik-rose-nfs`. All use
`volumeBindingMode: Immediate` and `allowVolumeExpansion: false` deliberately.

### `protocol`: `iscsi` / `nvme-tcp` / `nfs`

The single per-volume transport choice. It flows CreateVolume → VolumeContext →
node attach:

| StorageClass | SC parameter | RouterOS export flag | Node attach path | Target name |
|---|---|---|---|---|
| `mikrotik-rose-iscsi` | _(none — defaults to `iscsi`)_ | `iscsi-export=yes` | `iscsiadm` login | discovered `iscsi-server-iqn` |
| `mikrotik-rose-nvme` | `protocol: nvme-tcp` | `nvme-tcp-export=yes` | raw write to `/dev/nvme-fabrics` | discovered `nvme-tcp-server-nqn` |
| `mikrotik-rose-nfs` | `protocol: nfs` | _(none — subvolume-only; no `/disk` entry)_ | `mount.nfs` of the subvolume's export path | `<portal-host>:/<nfsExportRoot>/<nfsSubvol>/<name>` |

Everything else — the Btrfs subvolume layout, snapshots, clones, CDI behavior —
is shared: **snapshot content is transport-independent**, so one VolumeSnapshot
works with any class (with one NFS caveat: an NFS snapshot volume mounts the
read-only snapshot subvolume, writes get EROFS). The controller echoes
`protocol` (plus `nqn`/`trsvcid` for NVMe, `iqn` for iSCSI, `slot`/`portal` for
NFS) in the volume's `VolumeContext`; an unrecognized `protocol` value is
rejected with `InvalidArgument` so a typo'd SC parameter fails loudly.

NVMe node attach (`driver/nvme.go`) is plain file I/O — no nvme-cli dependency:

- **Connect**: write `transport=tcp,traddr=<router>,trsvcid=4420,nqn=<nqn>` to
  `/dev/nvme-fabrics`. The RHCOS 6.12 kernel **rejects the upstream-documented
  `trtype=` option name** ("unknown parameter"), while upstream kernels want
  `trtype=` — the driver tries `trtype=` first and falls back to `transport=`;
  don't "fix" this to one form.
- **Discover**: match the subsystem NQN in `/sys/class/nvme/nvme*/subsysnqn`,
  then pick the whole-disk namespace block device (partitions filtered the same
  way as the iSCSI path).
- **Disconnect**: `echo 1 > /sys/class/nvme/nvmeN/delete_controller` (idempotent).

No auth is required on RouterOS NVMe-oF/TCP targets.

#### `protocol: nfs` specifics

The NFS class is deliberately the simplest data path — and the most different:

- **Subvolume-only: no block device, no `/disk` entry.** An NFS volume *is* its
  Btrfs subvolume (`${nfsSubvol}/${prefix}-${volumeId}` on the pool fs). The
  driver never writes the RouterOS disk table for NFS volumes — even a no-op
  `/disk/set` on a live entry triggers umount/remount of the running export.
  Node attach is a direct `mount.nfs` of
  `<portal-host>:/<nfsExportRoot>/<nfsSubvol>/<name>` — zero router commands.
- **The pool fs is a deployment choice, never driver-managed.** Point CR
  `nfsStorage` (btrfs **fs-label**, the `fs=` value) and `nfsExportRoot` (disk
  **mount-point**) at any pre-existing NFS-shared router filesystem; the driver
  does not enable `nfs-sharing` or create the pool. The shipped sample values
  target the 512 GB TOSHIBA disk (fs-label `sata1`, mount-point `sata2` — the
  label intentionally differs from the mount-point; that mismatch is normal
  RouterOS behavior, not a typo).
- **Access-mode-aware mount options** (`nfsMountOptions(mode, override)`):
  multi-node *writer* modes (`MULTI_NODE_MULTI_WRITER`, `MULTI_NODE_SINGLE_WRITER`
  — i.e. RWX under the current mapping) force cache-bypass options
  (`noac,actimeo=0,lookupcache=none`) so cross-node writes are observed promptly;
  RWO/ROX use kernel defaults (RouterOS serves NFS **v4 only**; the Linux
  client's default v4.2 works — the driver does not pin `vers=`). A non-empty
  CR `nfsMountOptions` replaces the derived set entirely.
- **Capacity is soft-accounted** in the `MikrotikRoseCapacityRegistry` CR
  (`nfs-capacity` by default; the driver ensures it exists at startup and
  reconciles observed state — NFS volumes have no disk-table entry to query, so
  the registry is the driver's only size record). It is *observed state, not a
  hard limit*: `CreateVolume` rejects a request whose capacity disagrees with a
  recorded volume (idempotency check), the startup reconcile heals drift, and
  outside a cluster (or with `MIKROTIK_CR_ENABLED=false`) accounting degrades
  gracefully to unknown-size. The node DaemonSet deliberately has **no** RBAC
  for the registry.
- **Block-mode NFS is rejected loudly** (`InvalidArgument` at NodeStage and
  NodePublish): there is no block device to publish. Filesystem mode only.
- **`NodeGetVolumeStats` on an NFS volume returns filesystem-wide numbers**
  (statfs semantics on an NFS mount) — per-subvolume quota is not enforced by
  the mount itself.
- **Snapshot deletes after a controller restart** can leak the snapshot
  subvolume: the snapshot→source-fs mapping is process-local. The startup
  reconcile does not reclaim NFS snapshot subvolumes (accepted caveat; the pool
  fs is otherwise self-healing).

### `volumeBindingMode`: use `Immediate`

The driver's targets are RWX at the transport level, so topological/
WaitForFirstConsumer binding buys nothing — and costs ~3 minutes of
controller-handoff latency per PVC (WFFC leaves every PVC, including CDI's
tmp-pvc in the smart-clone flow, Pending until a consumer pod exists). Measured
on CDI smart-clone: **~3.5 min (WFFC) → 6–7 s end-to-end (Immediate** + SSH
connection reuse**)**.

`volumeBindingMode` is **immutable**: changing it requires delete + recreate of
the StorageClass (existing PVs/PVCs are unaffected). Recreating the SC makes
CDI's `StorageProfile mikrotik-rose-iscsi` disappear/regenerate — the validated
profiles ship as `manifests/storage/storageprofile*.yaml` (wired into the
kustomization), so `oc apply -k manifests/` restores them; re-check
`cloneStrategy: snapshot` after any SC recreate.

### `allowVolumeExpansion: false`

RouterOS cannot grow file-backed disks (`/disk/set [find slot=...] size=...` →
`bad parameter size`), and the driver deliberately does **not** implement
`ControllerExpandVolume` — returning success without actually growing the
backing file would be a lie. User-initiated PVC expansion fails loudly with
`Unimplemented`. Keep it that way.

### `volumeMode`: Block vs Filesystem

A KubeVirt **Filesystem-mode** VM disk PVC must be slightly larger than the
requested guest disk: virt-handler refuses a VMI whose PVC can't hold the guest
image after mkfs (`not enough space, demanded size ... is bigger than available
space`; a 1Gi Filesystem PVC has ~906MiB free after mkfs, and KubeVirt tolerates
up to 10% short via `developerConfiguration.pvcTolerateLessSpaceUpToPercent`).
Workarounds: request the PVC slightly larger, or use `volumeMode: Block` (a
Block-mode 1Gi VM disk boots fine — verified). This is a KubeVirt sizing check,
not a driver bug. Block-mode publish bind-mounts onto a regular file (required
on RHCOS 10 / kernel 6.12).

### CDI `filesystemOverhead`

CDI inflates Filesystem-mode clone target requests by `filesystemOverhead`
(default global `0.06`). With the default, the inflated request exceeds the
source snapshot's restore size and CDI falls back to a slow host-assisted copy
(~3.5 min). Zero the overhead for the mikrotik classes:

```sh
oc patch hyperconverged kubevirt-hyperconverged -n openshift-cnv \
  --type=merge -p '{"spec":{"storage":{"filesystemOverhead":{"storageClass":{"mikrotik-rose-iscsi":"0","mikrotik-rose-nvme":"0","mikrotik-rose-nfs":"0"}}}}}'
```

Patch the **HyperConverged** CR, not the CDIConfig: HCO owns the CDI CR's
`spec.config`, and the CDI controller reverts direct CDIConfig spec edits. With
overhead 0 both transports clone via snapshot strategy in <30 s (E2E-verified).

## KubeVirt / OpenShift Notes

### NVMe-oF live-migration handoff (E2E-verified)

A KubeVirt VM whose root disk is a Block-mode volume on `mikrotik-rose-nvme`
survives controlled `VirtualMachineInstanceMigration` between worker nodes with
zero guest impact: identical `/proc/sys/kernel/random/boot_id` before/after
(no reboot), zero I/O gaps >2 s in a 1 Hz write+fsync loop, no stale fabrics
controllers, no RouterOS disk leaks. The brief **dual-attach window is by
design**: the target node's controller connects at NodeStage (~1 s after VMIM
creation) and the source's releases at NodeUnstage on old-pod teardown (~10 s
later) — both hosts legally hold the same subsystem meanwhile. Do not try to
"fix" the overlap. Procedure + sample manifests: `e2e/live-migration/`.

### Two cluster-side pitfalls

1. **Never pin a test VM template with `nodeSelector`.** OpenShift's
   `openshift-kube-descheduler-operator` continuously issues
   `kubevirt-evacuation-*` VMIMs under `overutilized` taints; a pinned template
   deadlocks every evacuation (`migrationTargetPodUnschedulable` loop every
   ~5 min) because the target pod inherits the pin and anti-affinity rejects the
   source node. Leave templates unpinned and let the scheduler place them.
2. **Never share one RWX PVC between two VMs.** Two VMs referencing the same PVC
   share one block device — transport-legal, but corrupting under concurrent
   guest writes. Give each VM its own DataVolume clone from the snapshot.

### Security contexts (OpenShift 5)

- The operator Deployment runs non-root (UID 1001000000, `hostUsers: false`,
  all capabilities dropped, `RuntimeDefault` seccomp) on the nonroot-v2 SCC.
- **Never add `runAsGroup`/`fsGroup` alongside `hostUsers: false`**: crun then
  calls `setgroups()`, which fails with `Invalid argument` inside the user
  namespace on RHCOS nodes. This is deliberate, not an omission.
- The node DaemonSet is intentionally `privileged: true` (privileged SCC)
  because it mounts host `/dev` and `/etc/iscsi`. Don't "harden" it to match
  the operator.
- The node DaemonSet ships without a nodeSelector; OCP control-plane taints keep
  pods on workers. Don't add `node-role.kubernetes.io/worker` — it silently
  schedules zero pods on clusters lacking that label.

## Status-Reporter Operator

`operator/` is a **separate Go module** (its own `go.mod`, `replace` → root
driver module) that watches the same `MikrotikRoseStorage` CRs the driver
consumes, validates the config, probes router connectivity, and reports
`status.phase` / `status.message` (`Valid` / `Invalid` / `Unreachable`). It is
a pure observer: it never mutates spec and owns nothing beyond CR status — the
driver's own watch loop (`driver/crconfig.go`) is independent and untouched.
Its generated CRD shares the production CRD's name and is schema-equivalent by
design; applying both is idempotent (last write wins).

Two install paths exist; pick one:

### Path A — standalone overlay (simplest)

```bash
cd operator && make deploy        # namespace mikrotik-rose-operator-system
```

Uses the pinned `OPERATOR_SDK_VERSION` (v1.42.3) toolchain and the
`config/default` kustomization. The manager image is
`quay.io/pmalan_rhh/mikrotik-rose-operator:v$(VERSION)`
(`make docker-build` builds with context = repo root, then `make docker-push`).

### Path B — self-hosted OLM (bundle + catalog)

The full operator-sdk OLM flow, self-hosted on quay (no OperatorHub):

```bash
cd operator

# 1. Generate + validate the bundle from config/ (CSV base lives in
#    config/manifests/bases/; bundle/ is committed per operator-sdk convention)
make bundle                          # runs `operator-sdk bundle validate`

# 2. Build + push the bundle image
make bundle-build bundle-push CONTAINER_TOOL=podman
#    → quay.io/pmalan_rhh/mikrotik-rose-operator-bundle:v$(VERSION)

# 3. Build + push the catalog image (opm packs the bundle into a sqlite index)
make catalog-build catalog-push CONTAINER_TOOL=podman
#    → quay.io/pmalan_rhh/mikrotik-rose-operator-catalog:v$(VERSION)

# 4. Install into the cluster
oc apply -f config/olm/catalogsource.yaml
oc apply -f config/olm/subscription.yaml   # installs into openshift-operators
```

Verify:

```bash
oc get csv -n openshift-operators | grep mikrotik-rose   # Succeeded
oc get pods -n openshift-operators | grep mikrotik       # 1/1 Running
oc get lease -n openshift-operators | grep mikrotik      # leader lease held
```

A new version = bump `VERSION` in `operator/Makefile`, re-run steps 1–3, and
edit the two `config/olm/` samples' image/tag references as needed. The channel
is `alpha`; the operator watches cluster-wide (CSV installModes: own namespace,
single namespace, all namespaces).

OLM-path quirks (all E2E-verified on cluster "tnf", OCP 5):

- **New quay repos are created PRIVATE by the first push.** Flip
  `mikrotik-rose-operator-bundle` and `...-catalog` to public via the quay web
  UI before OLM can pull them anonymously (the management API rejects
  app-token creds for visibility changes).
- **On OCP 5, CatalogSource/Subscription are served as
  `operators.coreos.com/v1alpha1`** (not the historical v1alpha2) — the
  shipped samples use that; adjust if your cluster serves something else.
- **OLM copies the CSV into every managed namespace** (label
  `olm.copiedFrom: openshift-operators`, phase `Succeeded`/`Copied`). Normal
  for a global-OperatorGroup install, not pollution.
- **Re-pushing the same tag does not always refresh a running catalog pod** —
  the node's image cache wins over the new digest. Prune the image on the
  catalog node (or bump the version) to force a re-pull.

## Deliberately Unsupported CSI Features

Cross-checked against <https://kubernetes-csi.github.io> — these are intentional
gaps, not oversights:

| Feature | Why not |
|---|---|
| Volume expansion (`ControllerExpandVolume`, external-resizer) | RouterOS file disks are not expandable (`bad parameter size`); SCs ship `allowVolumeExpansion: false` so resize fails loudly instead of hanging |
| Volume group snapshots (`CreateVolumeGroupSnapshot`) | RouterOS has no atomic multi-disk snapshot primitive; sequential per-disk snapshots would advertise crash-consistency the backend cannot provide |
| Volume Attributes Classes (`ControllerModifyVolume`) | No per-volume QoS knob exists on RouterOS file disks |
| Changed Block Tracking (`SNAPSHOT_METADATA_SERVICE`) | No consumer in the current stack; revisit if a backup tool needs it |
| Volume health monitoring (`ListVolumes`/`ControllerGetVolume`) | Alpha feature; not deployed |
| Topology (`NodeGetInfo` topology / WFFC) | Meaningless for a single-router backend with `volumeBindingMode: Immediate` |
| Per-volume secrets (SC `secrets` field) | The CR is the deliberate config source of truth; no Secret mirror by design |
| CSI Windows | Out of scope (Linux/RHCOS nodes only) |

## RouterOS Quirks (E2E-verified)

Behaviors of RouterOS 7.25.2 that the driver is built around — each one cost
real debugging time; don't "clean them up":

1. **Standalone `find` is a complete no-op over SSH exec** (`/disk/find`,
   `/disk/btrfs/subvolume/find` return empty rc=0), while `print where` /
   `print detail where` work. All existence checks use `print where`.
   `[find ...]` *inside* `remove` commands DOES work over SSH exec; the API
   transport rewrites that form driver-side (print-query + per-`.id` delete).
2. **Never probe the cached SSH connection.** RouterOS's sshd does not answer
   `keepalive@openssh.com` global requests, so a probe-based health check tears
   down a healthy connection on every command — one fresh login per command,
   which trips the auth throttle (~14 rapid logins from one source start failing
   with `unable to authenticate ... no supported methods remain`). The driver
   reuses the connection optimistically; dead connections surface as command
   errors and are converted into paced reconnects (1 s minimum between dials).
   Do not "restore" the keepalive probe.
3. **Router sshd rate-limits rapid new logins** per source — external tooling
   pointed at the same account (e.g. manual `sshpass` experiments behind the
   same SNAT) can trip the throttle for the driver too; keep test traffic out of
   timing measurements.
4. **`name=`/`parent=` matching uses the BARE last path element**, even though
   stored subvolume paths are multi-element (`name=` on add takes the full
   path; find filters and `parent=` arguments are bare names) — and a `name=`
   filter matches across **all** `fs=` values. NFS provisioning existence
   checks therefore use compound `fs=<label> name="X"` filters so a same-named
   subvolume on the iSCSI storage fs cannot false-positive "exists".
5. **RHCOS kernel rejects `trtype=`** on `/dev/nvme-fabrics` (accepts
   `transport=tcp`); upstream kernels want `trtype=`. The driver tries both.
6. **The per-disk `nvme-tcp-port=` property is inert**; the effective port is
   the disk property `nvme-tcp-server-port`.
7. **Immutables**: StorageClass `volumeBindingMode` and CSIDriver
   `spec.volumeLifecycleModes` are immutable — changing either requires
   delete+recreate of the object.

## RouterOS Command Sequences

The driver's router-side behavior, as implemented. **The authoritative,
test-asserted sequences live in `driver/controller_test.go`** — keep them in
sync with any change.

A shared `${subvol}` (e.g. `k8s-vols`) holds every driver volume; each volume —
fresh or clone — is a dedicated subvolume `${subvol}/${prefix}-${volumeId}/`
containing its `volume.img`. Snapshots live under `${subvol}/snapshots/`.

Fresh volume (`CreateVolume`, iSCSI shown; NVMe swaps the export flag):

```
# ensure shared subvolume (idempotent; standalone find is inert → print where)
/disk/btrfs/subvolume/print where name="<subvol>"
/disk/btrfs/subvolume/add fs=<storage> name=<subvol>
# ensure the volume's own subvolume (idempotent)
/disk/btrfs/subvolume/print where name="<prefix>-<volumeId>"
/disk/btrfs/subvolume/add fs=<storage> name=<subvol>/<prefix>-<volumeId>
# allocate volume.img inside it and export (idempotent)
/disk/print detail where slot="<prefix>-<volumeId>"
/disk/add type=file file-path="<storage>/<subvol>/<prefix>-<volumeId>/volume.img" file-size=<sizeBytes> slot="<prefix>-<volumeId>" iscsi-export=yes
```

Clone volume (from a snapshot/volume; the clone's `volume.img` arrives with the
cloned subvolume, so no `file-size` is given; snapshots clone read-only=no):

```
/disk/btrfs/subvolume/add fs=<storage> parent="<prefix>-<sourceVolumeId>" name=<subvol>/<prefix>-<volumeId> read-only=no
/disk/add type=file file-path="<storage>/<subvol>/<prefix>-<volumeId>/volume.img" slot="<prefix>-<volumeId>" iscsi-export=yes
```

Delete volume / snapshot (`[find ...]` inside `remove` works over SSH exec;
an empty find removes nothing → idempotent):

```
/disk/remove [find slot="<prefix>-<volumeId>"]
/disk/btrfs/subvolume/remove [find fs=<storage> name="<prefix>-<volumeId>"]
/disk/btrfs/subvolume/remove [find fs=<storage> name="<prefix>-<snapshotId>"]
```

NFS volume (`CreateVolume`, `protocol: nfs` — **no `/disk` commands at all**;
the tree root and the volume subvolume are the only writes, both fs-scoped):

```
/disk/btrfs/subvolume/print where fs=<nfsStorage> name="<nfsSubvol>"
/disk/btrfs/subvolume/add fs=<nfsStorage> name="<nfsSubvol>"
/disk/btrfs/subvolume/print where fs=<nfsStorage> name="<prefix>-<volumeId>"
/disk/btrfs/subvolume/add fs=<nfsStorage> name=<nfsSubvol>/<prefix>-<volumeId>
# clone-from-snapshot adds parent="<bare source name>" + read-only=no to the add
```

Create snapshot (the first command reports the source's provisioned size, which
backs `VolumeSnapshotContent.status.restoreSize` that CDI smart-clone requires;
the `snapshots` directory subvolume is ensured because RouterOS rejects a
multi-element name whose directory part does not exist):

```
/disk/print detail where slot="<prefix>-<sourceVolumeId>"
/disk/btrfs/subvolume/print where name="snapshots"
/disk/btrfs/subvolume/add fs=<storage> name=<subvol>/snapshots
/disk/btrfs/subvolume/add fs=<storage> parent="<prefix>-<sourceVolumeId>" name=<subvol>/snapshots/<prefix>-<snapshotId> read-only=yes
```

## E2E Test Suites

| Suite | What it does | Requirements |
|---|---|---|
| `go test ./...` | Hermetic unit tests (config, controller command sequences, CR merge, iSCSI/NVMe attach, identity) | Go 1.26+ |
| `driver/transport_bench_test.go` | Live-router management-transport micro benchmark (warm/cold/burst); skips without env vars | `MIKROTIK_HOST`/`MIKROTIK_USER`/`MIKROTIK_PASSWORD`; see `e2e/transport-perf/README.md` |
| `e2e/conformance/run-test.sh` | Upstream [kubernetes-csi/csi-test](https://github.com/kubernetes-csi/csi-test) v5.6.0 `pkg/sanity` suite against live driver processes (no cluster). Found and fixed seven CSI spec violations. Latest: 49 passed, 0 failed | root + `iscsiadm` for node specs; auto-restricts otherwise |
| `e2e/access-modes/run-test.sh` | RWO/RWX access modes against a live cluster, all three protocols (24/24 green; the NFS class checks the capacity registry for cleanup, since NFS volumes never appear in the router disk table) | `oc` + `jq` + `sshpass` |
| `e2e/transport-perf/run-timing.sh` | Hot-patches the live CR `spec.transport` and times N PVC create→Bound→delete cycles per transport (reference benchmark, not a correctness gate) | live cluster + router |
| `e2e/live-migration/` | Documents/runs the NVMe-oF live-migration handoff test (VMIM migration of a VM with a Block-mode NVMe root disk) | live cluster + KubeVirt |
| `cd operator && make test-e2e` | Kind-based e2e for the status-reporter operator: installs the CRD + manager, asserts Valid/Invalid/Unreachable status phases on real CR edits | Docker/podman + `KUBECONFIG` pointed at an isolated Kind cluster (never production); `CERT_MANAGER_INSTALL_SKIP=true` |

## Building from Source

```bash
go build ./...                      # library check (driver/ is a package, not a binary)
make build                           # stamps driver.Version via ldflags → ./mikrotik-rose-csi
./mikrotik-rose-csi controller        # or: node
```

Build the executable with `go build -o <out> ./cmd/driver` (or `make build`) —
**not** `go build -o <out> ./driver`; that package is a library, so `-o`
produces an ar archive, not a binary. Releases: clean tree → `git tag vX.Y.Z`
→ `make release` (builds + pushes the versioned image, rewrites the
`newTag` pin, `oc apply -k manifests/`). Default version is `dev` when
un-stamped.

## Tested Under Versions

The exact software stack the E2E suites (conformance, access-modes,
transport-perf, live-migration) were run against. Other versions may work, but
only the combination below is verified:

| Component | Version | Where it runs |
|---|---|---|
| Mikrotik RouterOS | 7.25.2 | Management plane (SSH exec + API :8728) and iSCSI/NVMe-oF/NFS exports |
| OpenShift Container Platform | 5.0.3 | Cluster |
| Kubernetes (OpenShift API server) | v1.36.6 | Cluster |
| Red Hat Enterprise Linux CoreOS (worker nodes) | 10.2.20261124-1 "Coughlan" (kernel 6.12.0-211.77.1.el10_2) | Nodes running the CSI node DaemonSet; source of the `trtype=` rejection quirk |
| OpenShift Virtualization (KubeVirt / HCO) | 5.0.0 | Live-migration handoff tests |
| Go toolchain | 1.26+ (`go.mod` requires 1.26.0; developed with go1.27.4) | Build |
| mikrotik-rose-csi driver | v0.5.0 | Both modes |

## License

Apache License 2.0 — see [LICENSE](LICENSE).
