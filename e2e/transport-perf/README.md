# transport-perf — SSH vs API management-transport timing

Reference benchmark comparing the driver's two RouterOS management transports
(`ssh` vs `api`) in the real provision path: for each transport it hot-patches
the live `MikrotikRoseStorage` CR's `spec.transport`, verifies the hot-reload
via operator logs, then runs N PVC create→Bound→delete cycles on
`mikrotik-rose-iscsi` and reports wall-time stats per transport.

This is **not** a correctness suite — the access-modes suite
(`e2e/access-modes/run-test.sh`) is the functional gate. The only variable
here is the management channel; the router-side CLI commands issued per
CreateVolume are identical across transports.

## Usage

```
./run-timing.sh          # both transports, N=20 cycles each (default)
./run-timing.sh api      # one transport only
```

Env overrides: `NS` (mikrotik-csi), `SC` (mikrotik-rose-iscsi), `SIZE` (1Gi),
`N` (20), `POLL` (0.5s), `CR_NAME` (mikrotik-rose-storage),
`BIND_TIMEOUT` (180s), `DELETE_TIMEOUT` (120s).

Requires `oc` (logged in) and `jq`. The script restores `spec.transport` to
its original value on exit (including Ctrl-C via trap).

## Companion micro benchmark

`driver/transport_bench_test.go` measures per-command latency against a live
router without a cluster (env-guarded; hermetic `go test` never touches it):

```
MIKROTIK_HOST=... MIKROTIK_USER=... MIKROTIK_PASSWORD=... \
  go test ./driver -run 'TestRouterTransport' -bench BenchmarkRouterTransportWarm \
  -benchtime=500x -timeout 30m -v
```

## Measured results (RouterOS 7.25.2, 2026-12-09)

Micro benchmark (N=500 warm `/system/resource/print`, 10 paced cold connects,
100-command burst filter query):

| metric                        | ssh        | api        |
|-------------------------------|------------|------------|
| warm mean / p50 / p99         | 4.15 / 1.45 / 1.86 ms | 2.45 / 1.11 / 1.53 ms |
| cold connect + first command  | mean 1.11 s | mean 0.65 s |
| burst (100 filter queries)    | 3.12 ms mean (321 cmd/s) | 2.14 ms mean (467 cmd/s) |

Cluster PVC create→Bound timing (`run-timing.sh`, N=20 per transport,
`mikrotik-rose-iscsi`, 1Gi, on cluster "tnf" v1.36.6; 2026-12-09):

| metric              | ssh               | api               |
|---------------------|-------------------|-------------------|
| bound / delete-timeout | 20/20 / 0      | 20/20 / 0         |
| mean                | 1.005 s           | 0.940 s           |
| min                 | 0.820 s           | 0.817 s           |
| p50                 | 0.857 s           | 0.851 s           |
| p90                 | 1.483 s           | 1.468 s           |
| max                 | 1.484 s           | 1.471 s           |

Reading: the p50s are effectively identical (~0.85 s) — per-cycle provisioning
cost is dominated by the shared k8s/CDI path, not the management channel. Both
transports show the same bimodal pattern (~0.85 s / ~1.45 s clusters) which
tracks router-side processing, not transport. The api's small mean edge
(~0.07 s here; ~0.10 s in a prior run) comes from slightly fewer slow cycles
and matches the micro-benchmark direction (api per-command p50 1.11 ms vs
ssh 1.45 ms). Not a reason to change the shipped default: `ssh` remains the
conservative, E2E-proven default by policy (see AGENTS.md).