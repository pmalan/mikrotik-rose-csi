# Version stamping: derived from the git tag when building a release, else
# falls back to describe-always (commit) or "dev" for a dirty tree. Override
# explicitly with `make release VERSION=v1.2.3` if ever needed.
VERSION ?= $(shell git describe --tags --always 2>/dev/null || echo dev)
LDFLAGS := -X github.com/pmalan/mikrotik-rose-csi/driver.Version=$(VERSION)

# Container registry / image name. The cluster manifests pin the tag via
# kustomize's `images:` transformer (manifests/kustomization.yaml); the
# release target rewrites that pin after pushing.
IMAGE ?= quay.io/pmalan_rhh/mikrotik-rose-csi
CONTAINER ?= podman

.PHONY: build clean run-controller run-node docker-build docker-run docker-controller docker-node push release install-deps format test all

# Build the driver (version stamped into driver.Version / GetPluginInfo)
build:
	go build -ldflags "$(LDFLAGS)" -o mikrotik-rose-csi ./cmd/driver

# Clean build artifacts
clean:
	rm -f mikrotik-rose-csi

# Run controller service
run-controller:
	./mikrotik-rose-csi controller

# Run node service
run-node:
	./mikrotik-rose-csi node

# Build the container image, tagged with the version AND latest
docker-build:
	$(CONTAINER) build --build-arg VERSION=$(VERSION) -t $(IMAGE):$(VERSION) -t $(IMAGE):latest .

# Push both tags (requires an authenticated container runtime)
push:
	$(CONTAINER) push $(IMAGE):$(VERSION)
	$(CONTAINER) push $(IMAGE):latest

# Release: tag the commit, build+push the image, pin the tag in the
# kustomization, then deploy with `oc apply -k manifests/`. Idempotent:
# re-running with the same VERSION just re-tags/overwrites.
release:
	@test -n "$$(git status --porcelain)" && { echo "release: working tree dirty; commit first"; exit 1; } || true
	@git rev-parse $(VERSION) >/dev/null 2>&1 || { echo "release: tag $(VERSION) does not exist"; exit 1; }
	@$(MAKE) docker-build push
	@sed -i 's|^\(\s*\)newTag:.*|\1newTag: $(VERSION)|' manifests/kustomization.yaml
	@echo "release: image $(IMAGE):$(VERSION) pushed; manifests pinned. Deploy with: oc apply -k manifests/"

# Run in container as controller
docker-controller:
	$(CONTAINER) run --rm -it $(IMAGE):latest controller

# Run in container as node
docker-node:
	$(CONTAINER) run --rm -it $(IMAGE):latest node

# Install dependencies
install-deps:
	go mod tidy

# Format code
format:
	gofmt -w .

# Test
test:
	go test ./...

# All build steps
all: clean build