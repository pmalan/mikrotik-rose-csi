# E2E: NVMe-oF handoff under KubeVirt live migration

Proves that a KubeVirt VM whose root disk is a **Block-mode NVMe-oF/TCP
volume** (StorageClass `mikrotik-rose-nvme`) survives controlled live
migration between worker nodes with zero guest impact: no reboot, no I/O
stall, clean controller handoff, no RouterOS-side leaks.

## Verified results (cluster "tnf", 2026-12-07, nodes bm208/bm209)

Three controlled `VirtualMachineInstanceMigration`s of `vm-nvme-test`
(bm209→bm208, bm208→bm209, bm209→bm208), each `Succeeded` in ~7s:

| Check | Method | Result |
|---|---|---|
| Guest never rebooted | `/proc/sys/kernel/random/boot_id` identical before/after | all 3 migrations |
| No I/O stall | guest `iotest.service`: 1Hz write+fsync → `~/io-log.txt` | 0 gaps >2s |
| Host handoff | 1Hz `nvme list-subsys` sampling on both nodes | target controller live ~1s after VMIM creation; source releases it ~10s later |
| No leaks | RouterOS `/disk/print` ocp-disk count | flat across all migrations |

The brief dual-attach window during cutover (both hosts holding the same NQN
for ~10s) is **expected and safe**: the RouterOS target accepts multiple
sessions per NVMe-oF subsystem — the same RWX multi-attach behavior the
`e2e/access-modes/` suite proves. No stale fabrics controllers remain after
cutover; do not try to eliminate the overlap.

## Procedure

1. Deploy the driver: `oc apply -k manifests/` (ships SC `mikrotik-rose-nvme`).
2. Pick a source root disk and snapshot it: create a VolumeSnapshot of the
   source PVC (the run used `vm1-rootdisk-nvme-src` in ns `vms`), or reuse an
   existing snapshot of a volume on `mikrotik-rose-nvme`.
3. Create a **dedicated** DataVolume clone per test VM —
   `datavolume-nvme-clone.yaml` (snapshot source → SC `mikrotik-rose-nvme`).
   **Never share one PVC between two VMs** (see Pitfalls #2).
4. Apply `vm-nvme-test.yaml` (Block-mode root disk, **no nodeSelector**,
   `runStrategy: RerunOnFailure`). Edit the cloud-init password/SSH key first.
5. Install the guest I/O logger: copy `guest/iotest.sh` to the guest's
   `/home/rhel/`, `guest/iotest.service` to `/etc/systemd/system/`, then
   `sudo systemctl daemon-reload && sudo systemctl enable --now iotest`.
6. Record the baseline: guest boot_id, a marker file on the root disk, and
   `wc -l ~/io-log.txt`.
7. Trigger a migration: apply `vmim.yaml` (edit `spec.vmiName`); poll
   `oc get vmim -n vms` until `Succeeded` (~7s; the scheduler picks the target).
8. Verify: boot_id unchanged, marker intact, io-log grew 1:1 with wall-clock
   time (no gaps >2s); on the source node the NQN is gone from
   `nvme list-subsys`, on the target it is live; RouterOS disk count unchanged.
   Repeat in both directions.

Guest access pattern used: `oc debug node/<node>` → write the SSH private key
(base64) to `/tmp/k` → `ssh -i /tmp/k rhel@<vmi-pod-ip>` (direct node SSH is
denied; the guest network is reachable only from the node host network). The
guest IP changes on every migration — re-read it with:

```sh
oc get vmi vm-nvme-test -n vms -o jsonpath='{.status.interfaces[0].ipAddress}'
```

## Pitfalls (all hit during testing)

1. **Never pin the VM template with `nodeSelector`.** OpenShift's
   `openshift-kube-descheduler-operator` continuously issues
   `kubevirt-evacuation-*` VMIMs driven by
   `nodeutilization.descheduler.openshift.io/overutilized` taints; a pinned
   template deadlocks every evacuation (`migrationTargetPodUnschedulable` loop
   every ~5 min) because the target pod inherits the pin and anti-affinity
   rejects the source node. Removing the pin resolved it immediately.
2. **One PVC per VM.** Two VMs referencing the same RWX PVC share one block
   device: transport-legal (same NQN live on two hosts simultaneously) but
   corrupting under concurrent guest writes. Give each VM its own DataVolume
   clone from the snapshot.
3. **Guest-side notes (RHEL 10):** `uptime -b` does not exist — use
   `/proc/sys/kernel/random/boot_id`. A systemd `ExecStart=` pointing at a user
   script fails with 203/EXEC unless invoked as `/bin/bash <script>` (see
   `guest/iotest.service`). The `TSC marked unstable / clocksource watchdog`
   dmesg line during live migration is a benign KVM artifact, not an I/O issue.

## Files

| File | Purpose |
|---|---|
| `vm-nvme-test.yaml` | Sample test VM: Block-mode NVMe root disk from a clone DV, no nodeSelector, RerunOnFailure |
| `datavolume-nvme-clone.yaml` | Sample DataVolume: snapshot-source clone on SC `mikrotik-rose-nvme` (one per VM) |
| `vmim.yaml` | Controlled migration trigger (`spec.vmiName`; scheduler picks the target) |
| `guest/iotest.sh` | Guest 1Hz write+fsync continuity logger → `~/io-log.txt` |
| `guest/iotest.service` | systemd unit for the logger (invoked via `/bin/bash` — see Pitfalls #3) |
