# Build the manager binary.
#
# IMPORTANT: the build context MUST be the repository root, not operator/.
# operator/go.mod carries `replace github.com/pmalan/mikrotik-rose-csi => ../`,
# so the parent driver module (go.mod/go.sum + driver/) must be present in the
# context for the build to resolve. The Makefile's docker-build target handles
# this (`podman build -f Dockerfile ..` from operator/).
FROM golang:1.26-alpine AS builder

WORKDIR /workspace
# Root module manifests first (cache deps before copying source).
COPY go.mod go.sum ./
COPY driver/ driver/
COPY operator/go.mod operator/go.sum ./operator/
RUN cd operator && go mod download

# Copy the operator Go source (module lives at /workspace/operator, so the
# replace `=> ../` resolves to /workspace, the root module).
COPY operator/cmd/ operator/cmd/
COPY operator/api/ operator/api/
COPY operator/internal/ operator/internal/

# The GOARCH has no default value to allow the binary be built according to the
# host where the command was called. Keep it empty for host-arch builds;
# docker-buildx passes TARGETOS/TARGETARCH for cross builds.
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} \
    sh -c 'cd operator && go build -a -o manager ./cmd'

# Use distroless as minimal base image to package the manager binary.
# The manager is pure Go (k8s API client + golang.org/x/crypto SSH for the
# router probe) — no shelling out, no libc needed.
# Refer to https://github.com/GoogleContainerTools/distroless for more details
FROM gcr.io/distroless/static:nonroot
WORKDIR /
COPY --from=builder /workspace/operator/manager /manager
USER 65532:65532

ENTRYPOINT ["/manager"]
