# examples/ — reference samples: management transport × volume protocol

Samples for the two independent configuration axes of the driver:

| Axis | Where it's set | Values | What it changes |
|------|----------------|--------|-----------------|
| **RouterOS management transport** | CR field `spec.transport` (or `MIKROTIK_TRANSPORT` env outside a cluster) | `ssh` (default, E2E-proven) \| `api` (native RouterOS API, plaintext :8728) | How the driver talks to the router (SSH exec vs. the router's API service). Invisible to Kubernetes objects. |
| **Volume protocol** | StorageClass parameter `protocol` | unset/`iscsi` \| `nvme-tcp` \| `nfs` | What a volume *is*: iSCSI LUN, NVMe-oF/TCP subsystem, or NFS-mounted Btrfs subvolume. |

Each transport folder (`ssh/`, `api/`) is self-contained:

```
examples/
  README.md                 <- this file
  ssh/
    config-cr.yaml              MikrotikRoseStorage CR, spec.transport: ssh
    storageclass-iscsi.yaml     StorageClass mikrotik-rose-iscsi (no protocol param)
    storageclass-nvme.yaml      StorageClass mikrotik-rose-nvme (protocol: nvme-tcp)
    storageclass-nfs.yaml       StorageClass mikrotik-rose-nfs (protocol: nfs)
    workload-iscsi.yaml         RWO PVC + pod
    workload-nvme.yaml          RWX PVC + 2-replica Deployment (multi-session demo)
    workload-nfs.yaml           RWX PVC + 2-replica Deployment (Filesystem-mode-only)
  api/
    ...                       identical layout; only config-cr.yaml differs
```

The `ssh/` and `api/` folders differ in **exactly one file** — `config-cr.yaml`
(`spec.transport`). StorageClasses and workloads are transport-agnostic: the
transport never reaches a Kubernetes object, so the copies in both folders are
identical. They are duplicated anyway so each folder is a complete, self-
contained reference bundle.

## Using these samples

The **canonical install path is `oc apply -k manifests/`** — the manifests are
what ships and what the E2E suites exercise. This folder is reference material
for editing: it shows each object's shape with the field-level rationale
inline. Two warnings before applying anything from here:

1. **`config-cr.yaml` overwrites the live config.** The driver watches a single
   CR by name (`mikrotik-rose-storage` in `mikrotik-csi`) and hot-reloads the
   moment it changes — no pod restarts. Applying a sample CR replaces the
   running configuration immediately.
2. **The StorageClass samples use the same names as `manifests/storage/`.**
   Applying one overwrites the live class (including the default-class
   annotations on the iSCSI sample). Rename before applying if you want them
   side by side.

Apply order if you really want to apply a folder wholesale (CRDs first — they
are cluster-scoped, single, and shared; see below):

```bash
oc apply -f manifests/crds/          # MikrotikRoseStorage + capacity-registry CRDs
oc apply -f examples/ssh/            # or examples/api/
```

## What is deliberately NOT duplicated here

- **CRDs** (`manifests/crds/`): cluster-scoped singletons, identical for both
  transports and all three protocols — one copy, in `manifests/`.
- **Capacity registry instance** (`manifests/config/capacity-registry.yaml`):
  driver-owned observed state; the controller `ensureCR()`s it at startup and
  heals drift. You never need to create it by hand.
- **RBAC / SCC bindings, node DaemonSet, operator Deployment**: shipped once in
  `manifests/`; the transport choice lives in the CR, not in the workloads.
- **CDI StorageProfiles / VolumeSnapshotClasses**: `manifests/storage/`.

## Related folders (don't mix them up)

- `manifests/` — the canonical, deployable manifest set (`oc apply -k manifests/`).
- `manifests/examples/` — demo PVC/snapshot objects against the shipped classes.

## Outside a cluster

Running the binary directly (`run-driver.sh`, conformance suite) configures via
`MIKROTIK_*` env vars instead of the CR; the transport there is
`MIKROTIK_TRANSPORT=ssh|api` (default `ssh`). Field names map 1:1 to the CR
(see README.md → "Configuration Options").
