TOPDIR=$(PWD)
WHOAMI=$(shell whoami)

VERSION ?= $(shell git describe --tags --always --dirty)
TIMESTAMP ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
IMAGE ?= $(WHOAMI)/booty
# The ZFS agent image is the Booty image's tag plus -zfs-agent
# (pkg/platform.ZFSAgentImage), so this default is the one the DaemonSet
# runs for --booty-image $(IMAGE):dev. `make image` tags only $(IMAGE),
# which is :latest, and a :latest or untagged Booty image runs its own
# agent with the host's smartctl. To run this agent image, also tag the
# Booty image $(IMAGE):dev (docker tag $(IMAGE) $(IMAGE):dev). Set
# ZFS_AGENT_IMAGE too when IMAGE carries a tag.
ZFS_AGENT_IMAGE ?= $(IMAGE):dev-zfs-agent

# Root package (embed.go) plus cmd, pkg and the lab harness; explicit patterns
# keep ./... from wandering into web/node_modules or other non-Go trees.
GOPKGS := . ./cmd/... ./pkg/... ./e2e/lab/...

web:
	cd web && npm ci && npm run build

build: web
	go build -trimpath -ldflags "-X main.version=$(VERSION) -X main.timestamp=$(TIMESTAMP)" -o bin/booty ./cmd
	go build -trimpath -ldflags "-X main.version=$(VERSION) -X main.timestamp=$(TIMESTAMP)" -o bin/bootyctl ./cmd/bootyctl
	go build -trimpath -ldflags "-X main.version=$(VERSION) -X main.timestamp=$(TIMESTAMP)" -o bin/booty-zfs-agent ./cmd/booty-zfs-agent

build-go:
	go build -trimpath -ldflags "-X main.version=$(VERSION) -X main.timestamp=$(TIMESTAMP)" -o bin/booty ./cmd
	go build -trimpath -ldflags "-X main.version=$(VERSION) -X main.timestamp=$(TIMESTAMP)" -o bin/bootyctl ./cmd/bootyctl
	go build -trimpath -ldflags "-X main.version=$(VERSION) -X main.timestamp=$(TIMESTAMP)" -o bin/booty-zfs-agent ./cmd/booty-zfs-agent

run: build
	./bin/booty --dataDir=data/ --debug

test: test-go test-web

test-go:
	go test $(GOPKGS) -race -timeout=5m

test-e2e:
	go test -tags=e2e -v -timeout=5m ./e2e

test-e2e-cluster:
	./hack/e2e-cluster.sh

test-web:
	cd web && npm run test:unit -- --run

lint: lint-go lint-web

lint-go:
	golangci-lint run $(GOPKGS)
	golangci-lint run --build-tags=e2e ./e2e
	golangci-lint run --build-tags=lab ./e2e/lab/...
	golangci-lint run --build-tags=live ./pkg/autopilot/report/
	golangci-lint run --build-tags=zfsintegration ./pkg/zfs/...

lint-web:
	cd web && npm run lint && npm run format:check && npm run type-check

vet:
	go vet $(GOPKGS)
	go vet -tags=e2e ./e2e
	go vet -tags=lab ./e2e/lab/...
	go vet -tags=live ./pkg/autopilot/report/
	go vet -tags=zfsintegration ./pkg/zfs/...

fmt:
	gofmt -l -w cmd pkg e2e embed.go

# Fails (non-zero) when any Go file is not gofmt-clean; for CI.
fmt-check:
	@test -z "$$(gofmt -l cmd pkg e2e embed.go)" || { echo "gofmt: files need formatting:"; gofmt -l cmd pkg e2e embed.go; exit 1; }

# Rebuilds the embedded iPXE binaries in boot/ from the pinned upstream ref
# (see hack/build-ipxe.sh and THIRD_PARTY_NOTICES.md). Run this only when
# bumping the iPXE version or changing boot/embed.ipxe, then commit boot/.
# Not part of `make build`: the binaries are checked in so `go build` needs
# no cross toolchain and works air-gapped.
ipxe:
	CONTAINER_DNS=$(CONTAINER_DNS) ./hack/build-ipxe.sh

image:
	docker build --build-arg BOOTY_VERSION=$(VERSION) --build-arg BOOTY_TIMESTAMP=$(TIMESTAMP) -t $(IMAGE) .

image-push: image
	docker push $(IMAGE)

# The agent plus smartmontools (Dockerfile target zfs-agent). The DaemonSet
# runs it; CI publishes it as <tag>-zfs-agent next to every Booty tag.
image-zfs-agent:
	docker build --target zfs-agent --build-arg BOOTY_VERSION=$(VERSION) --build-arg BOOTY_TIMESTAMP=$(TIMESTAMP) -t $(ZFS_AGENT_IMAGE) .

# The image runs as nonroot (distroless :nonroot, uid 65532) with file
# capabilities on /booty (cap_net_bind_service,cap_net_raw, see Dockerfile).
# The --cap-add flags below are REQUIRED: setcap +ep makes execve fail with
# EPERM unless BOTH NET_BIND_SERVICE and NET_RAW are in the bounding set.
# --user maps the container to the host uid:gid so the bind-mounted ./data
# is writable.
image-run: image
	docker run -ti --rm \
		--user $$(id -u):$$(id -g) \
		--cap-drop ALL --cap-add NET_BIND_SERVICE --cap-add NET_RAW \
		-v $(TOPDIR)/data:/data \
		-p 8080:8080 -p 69:69/udp \
		$(IMAGE) --debug --dataDir=/data

# Regenerates ZFS API deepcopy code and the CRD YAML under
# pkg/platform/manifests/zfs/crds (controller-gen via go run; pinned in
# pkg/zfs/api/v1alpha1/groupversion.go). Commit the result.
generate:
	go generate ./pkg/zfs/api/...

# Fails when generated files are stale; for CI.
generate-check: generate
	git diff --exit-code -- pkg/zfs/api pkg/platform/manifests/zfs/crds

# Needs root, zfsutils and the zfs kernel module; see .github/workflows.
test-zfs-integration:
	go test -tags=zfsintegration -v -count=1 ./pkg/zfs/exec/ ./pkg/zfs/agent/

clean:
	rm -rf bin/ web/dist/

.PHONY: generate generate-check test-zfs-integration web build build-go run test test-go test-e2e test-e2e-cluster test-web lint lint-go lint-web vet fmt fmt-check ipxe image image-push image-zfs-agent image-run clean
