# E2E: CSI spec conformance (csi-test sanity suite)

`run-test.sh` runs the upstream [kubernetes-csi/csi-test](https://github.com/kubernetes-csi/csi-test)
sanity suite (`pkg/sanity` — the same suite behind the `csi-sanity` binary,
pinned at `v5.6.0` in `go.mod`) against a **live** mikrotik-rose-csi driver:
the script builds the driver, starts one controller-mode and one node-mode
process (env-only config, no cluster), and points the suite at their gRPC
sockets.

This complements the cluster-level suites:

| Suite | What it exercises |
|-------|-------------------|
| `e2e/conformance` (this one) | The gRPC surface itself: capability reporting, idempotency, error codes, snapshot lifecycle, NodeStage/Unstage/Publish/Unpublish ordering — no Kubernetes involved. |
| `e2e/access-modes` | RWO/RWX through Kubernetes StorageClasses on both transports. |
| `e2e/live-migration` | NVMe-oF handoff during KubeVirt VM live migration. |

## Usage

```sh
./run-test.sh                      # full run (needs root + iscsiadm for node specs)
sudo ./run-test.sh                 # same, as root
PROTOCOL=nvme-tcp ./run-test.sh    # conform the NVMe path (needs /dev/nvme-fabrics)
```

The script auto-restricts to `Controller Server|Identity Service` (via
`-ginkgo.focus`) when not running as root or when `iscsiadm` is missing —
the node specs log into the RouterOS iSCSI target, format, and mount, exactly
like on a cluster node, so they need a host that can do that.

Env overrides: `ROUTER_HOST`, `ROUTER_USER`, `ROUTER_PASS` (defaults match the
shipped sample values), `PROTOCOL` (`iscsi` default / `nvme-tcp`), `SIZE`
(default `1Gi`), `IDEMPOTENT_COUNT` (default 10; 0 disables), `KEEP_WORKDIR=1`
(keep sockets + logs under /tmp for debugging).

The suite creates test volumes under a dedicated subvolume
(`k8s-vols-conformance`, prefix `conf`) so it never collides with cluster
provisioned volumes; everything it creates is deleted by the suite's teardown.

## Result interpretation

- **Pending (1)**: `ListVolumes pagination should detect volumes added between
  pages...` is an `XIt` (explicitly-pending spec) upstream in csi-test
  (`pkg/sanity/controller.go:262`) — not a driver gap.
- **Skipped (~53)**: specs for capabilities the driver deliberately does not
  implement (NodeExpandVolume, snapshot GroupControllerService, etc.) — see
  README.md "Unsupported CSI features (deliberate)".
- **Expansion negative tests fail loudly by design**: the SCs ship
  `allowVolumeExpansion: false` and the driver has no `ControllerExpandVolume`
  (RouterOS file disks cannot grow); the sanity suite's expansion specs are
  expected to be skipped/focused out, not "fixed".

## Driver gaps this suite found (fixed 2026-12-08)

Running the suite against the driver surfaced seven spec violations, all fixed
in the driver (not papered over in the harness):

1. `CreateVolume` rejected empty `volume_capabilities` — now `InvalidArgument`
   per spec (all unit-test CreateVolume requests had to add capabilities).
2. `CreateVolume` ignored `VolumeContentSource` existence — cloning a missing
   source now fails `NotFound` (via `print where`, see below).
3. Capacity-mismatch clones (source smaller than requested) are rejected.
4. `CreateSnapshot` on a name collision now returns `AlreadyExists`.
5. `ValidateVolumeCapabilities` rejected unknown/empty `volume_id` instead of
   `NotFound`/`InvalidArgument`.
6. `NodeStage`/`NodeUnstage` accepted empty `staging_target_path`;
   `NodeStage`/`NodePublish` accepted a missing volume capability.
7. `NodeUnpublish` left the target path behind (now removed).

**RouterOS 7.25.2 quirk found while fixing #2**: standalone `find` is a
complete no-op over SSH exec (`/disk/find`, `/disk/btrfs/subvolume/find`,
`/interface/find` all return empty with rc=0) while `print where` /
`print detail where` work. All existence checks in the driver must use
`print where`, never `find`. Do not "fix" this by tweaking find filter quoting.
