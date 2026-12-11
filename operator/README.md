# mikrotik-rose-operator

A Kubernetes operator for the [Mikrotik Rose CSI driver](../README.md): it watches the
`MikrotikRoseStorage` custom resources (group `storage.mikrotik.com/v1`) that the CSI
driver consumes, validates their spec, probes the Mikrotik router for connectivity, and
reports the verdict on `status.phase` / `status.message`.

The operator is a **pure observer**: it never mutates the CR spec and owns no cluster
resources of its own. The CSI driver's own watch loop (`driver/crconfig.go`) remains the
config consumer — the operator gives cluster admins an early, queryable signal when a CR
edit is invalid or the router becomes unreachable.

## Status phases

| Phase         | Meaning                                                        |
|---------------|------------------------------------------------------------------|
| `Valid`       | Config passes driver validation and the router probe succeeded.   |
| `Invalid`     | The CR spec failed validation (the driver keeps its previous config). |
| `Unreachable` | Config is valid, but the router could not be reached with the configured credentials. |

## Layout

- `api/v1/` — typed API for `MikrotikRoseStorage` (aligned with the production CRD in
  `../manifests/crds/`; the field set MUST stay schema-equivalent).
- `internal/controller/` — the reconciler (validate + probe + status) and its converter.
- `cmd/main.go` — manager entrypoint.
- `config/` — kustomize overlays (CRD, RBAC, manager, samples).

## Prerequisites

- go 1.26+
- docker (or podman) 17.03+
- kubectl / oc
- Access to a Kubernetes v1.11+ cluster

## Development

```sh
make manifests generate   # regenerate CRDs/deepcopy/RBAC from markers
make test                 # envtest-based unit tests (downloads kubebuilder assets)
make run                  # run the controller against your current kubeconfig context
```

## Deploy

```sh
make docker-build docker-push IMG=quay.io/pmalan_rhh/mikrotik-rose-operator:v0.1.0
make deploy IMG=quay.io/pmalan_rhh/mikrotik-rose-operator:v0.1.0
```

`make deploy` applies `config/default` (namespace `mikrotik-rose-operator-system`):
the operator Deployment, its ServiceAccount + RBAC, and the CRD. Note the production
CRD (`../manifests/crds/mikrotik-rose-storage-crd.yaml`) is what the CSI driver's
kustomization installs; the operator's generated CRD is schema-equivalent but ships
separately — apply one or the other, not both, or keep them in sync deliberately.

## E2E

```sh
make test-e2e   # kind-based; builds/loads the manager image
```
