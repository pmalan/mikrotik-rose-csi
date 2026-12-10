FROM golang:1.26-alpine AS builder

WORKDIR /app
COPY go.mod .
COPY go.sum .
RUN go mod download

COPY . .

# Build the binary. Entry point is cmd/driver; driver/ is a library package.
# VERSION is injected via -ldflags into driver.Version (reported by
# GetPluginInfo); pass --build-arg VERSION=$(git describe --tags) to stamp it.
ARG VERSION=dev
RUN CGO_ENABLED=0 GOOS=linux go build -a -installsuffix cgo \
    -ldflags "-X github.com/pmalan/mikrotik-rose-csi/driver.Version=${VERSION}" \
    -o mikrotik-rose-csi ./cmd/driver

# Final stage: glibc base with a modern iscsiadm.
# Alpine's open-iscsi ships iscsiadm 2.1.13, whose sendtargets discovery
# hangs forever against modern targets; the RHEL-family package provides
# 6.2.x, matching the host RHCOS initiator (6.2.1.11 on the test cluster).
# The driver binary is CGO_ENABLED=0 (static), so the base's libc is
# irrelevant to it — we only need iscsiadm + ca-certificates.
FROM registry.access.redhat.com/ubi9/ubi:latest
ARG VERSION=dev
LABEL io.k8s.display-name="mikrotik-rose-csi" \
      io.k8s.description="CSI driver for Mikrotik ROSE Btrfs/iSCSI + NVMe-oF/TCP storage" \
      org.opencontainers.image.version="${VERSION}"
# iscsi-initiator-utils provides iscsiadm, which the node driver shells out
# to for iSCSI session management (driver/iscsi.go). The node DaemonSet is
# privileged with host /dev and /etc/iscsi, so the in-container iscsiadm
# drives the host kernel's iSCSI initiator via netlink.
# e2fsprogs provides mkfs.ext4 (default FsType); xfsprogs provides mkfs.xfs.
# The node driver shells out to these when formatting a fresh iSCSI device.
# nfs-utils provides mount.nfs, which the node driver shells out to when
# staging protocol=nfs volumes (ensureMount with fsType "nfs"); the privileged
# Bidirectional /var/lib/kubelet mount propagation carries the NFS mount to
# the host like the ext4/xfs ones.
# The UBI9 repos in some build environments lack e2fsprogs/xfsprogs/nfs-utils,
# so we add the Rocky 9 BaseOS repo (same el9 userspace, RPM-compatible)
# temporarily to install them, then remove the repo file so it can't affect
# later runs.
RUN set -eu; \
    if ! dnf -q list available e2fsprogs nfs-utils >/dev/null 2>&1; then \
        echo -e '[rocky-baseos]\nname=Rocky 9 BaseOS (temp, for e2fsprogs/nfs-utils)\nbaseurl=https://dl.rockylinux.org/pub/rocky/9/BaseOS/x86_64/os/\nenabled=1\ngpgcheck=0' > /etc/yum.repos.d/rocky-temp.repo; \
    fi; \
    dnf install -y iscsi-initiator-utils ca-certificates; \
    dnf install -y e2fsprogs xfsprogs nfs-utils || dnf install -y e2fsprogs nfs-utils; \
    rm -f /etc/yum.repos.d/rocky-temp.repo; \
    dnf clean all && rm -rf /var/cache/dnf /var/lib/dnf

# Install binary in a world-traversable location; /root is mode 700 and
# blocks non-root UIDs (OpenShift restricted SCC runs as 1001000000)
COPY --from=builder /app/mikrotik-rose-csi /usr/local/bin/mikrotik-rose-csi
RUN chmod 755 /usr/local/bin/mikrotik-rose-csi

WORKDIR /app

# ENTRYPOINT (not just CMD): Kubernetes `args:` (e.g. ["node"], ["controller"])
# appends to the entrypoint. Without ENTRYPOINT, the runtime treats the first
# arg as the executable and the pod fails with "executable file not found".
ENTRYPOINT ["/usr/local/bin/mikrotik-rose-csi"]
CMD []