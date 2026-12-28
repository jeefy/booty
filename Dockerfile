### Stage One: build the web UI
# Pinned by digest (docker buildx imagetools inspect node:26-alpine). The tag
# is kept for readability; bump by resolving the new tag's digest. The major
# must match web/.nvmrc.
FROM --platform=$BUILDPLATFORM docker.io/library/node:26-alpine@sha256:5f34ae846dc28d3666d2929d94301a3cf79ca946c36f467525ee869dfb171e33 AS build-web
WORKDIR /app
COPY web/package*.json ./
RUN npm ci
COPY web/ .
RUN npm run build

### Stage Two: build the Go binary (web/dist is embedded via //go:embed)
# The golang version must equal the `go` directive in go.mod, which CI's
# actions/setup-go reads, so the shipped binary is built by the toolchain the
# tests ran on; the CI test job fails if they differ. Bump both together
# (earlier patch releases carry stdlib vulnerabilities reported by
# govulncheck).
FROM --platform=$BUILDPLATFORM docker.io/library/golang:1.27.5-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build-go

ARG TARGETARCH
ARG BOOTY_VERSION=dev
ARG BOOTY_TIMESTAMP=

WORKDIR /app

# Layer-cache Go module downloads
COPY go.mod go.sum ./
RUN go mod download

COPY . .
# Place the built web UI where //go:embed all:web/dist expects it
COPY --from=build-web /app/dist ./web/dist

RUN CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} go build \
    -trimpath \
    -ldflags "-s -w -X main.version=${BOOTY_VERSION} -X main.timestamp=${BOOTY_TIMESTAMP}" \
    -o /out/booty ./cmd \
    && CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} go build \
    -trimpath \
    -ldflags "-s -w -X main.version=${BOOTY_VERSION} -X main.timestamp=${BOOTY_TIMESTAMP}" \
    -o /out/booty-zfs-agent ./cmd/booty-zfs-agent

RUN mkdir -p /out/data

# File capabilities let the binary bind :67 (DHCP), :69 (TFTP) and :80
# (HTTP when --httpPort=80) and use raw ARP sockets while running as
# nonroot (ProxyDHCP's :4011 is above 1023 and needs no capability):
# exec() raises the file's permitted+effective caps for any UID, as long
# as the container's bounding set includes them
# (--cap-add NET_BIND_SERVICE,NET_RAW / the k8s securityContext; ambient
# caps are not needed). BuildKit's COPY preserves the xattr into the
# final stage.
RUN apk add --no-cache libcap \
    && setcap 'cap_net_bind_service,cap_net_raw=+ep' /out/booty

### ZFS agent image (--target zfs-agent)
# The per-node ZFS agent plus smartmontools. Bluefin Server ships no
# smartctl, so the agent runs this one, against the host's /dev (the
# DaemonSet mounts it at /dev); zpool and zfs still run on the host. CI
# publishes it as <tag>-zfs-agent for every Booty tag
# (pkg/platform.ZFSAgentImage). Alpine, not distroless: smartctl is a
# dynamically linked C++ program. Pinned by digest (docker buildx
# imagetools inspect alpine:3.25); Dependabot bumps it. smartmontools is
# not version-pinned, because Alpine drops superseded -rN builds from its
# mirrors; the build fails unless it is smartctl 7.x, whose JSON the agent
# parses. Root, like the privileged DaemonSet (runAsUser 0). The Booty
# image below keeps /booty-zfs-agent: the DaemonSet runs it for a :latest,
# untagged or digest-pinned Booty image, and that agent uses the host's
# smartctl.
FROM docker.io/library/alpine:3.25@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e AS zfs-agent

LABEL org.opencontainers.image.source="https://github.com/jeefy/booty" \
      org.opencontainers.image.licenses="MIT AND GPL-2.0-or-later" \
      org.opencontainers.image.description="Booty per-node ZFS agent with smartmontools"

RUN apk add --no-cache smartmontools \
    && smartctl --version | head -n 1 | grep -q '^smartctl 7\.'

COPY --from=build-go /out/booty-zfs-agent /booty-zfs-agent

ENTRYPOINT ["/booty-zfs-agent"]

### Final stage
# :nonroot runs as uid 65532 (nonroot, not nobody/65534); combined with
# the file capabilities above the server needs no root. Pinned by digest
# (gcr.io/distroless).
FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab

LABEL org.opencontainers.image.source="https://github.com/jeefy/booty" \
      org.opencontainers.image.licenses="MIT" \
      org.opencontainers.image.description="A simple (i)PXE server for booting Flatcar, CoreOS, and Universal Blue"

COPY --from=build-go /out/booty /booty
# Per-node ZFS agent (run as a privileged DaemonSet with command
# /booty-zfs-agent; host tools are executed chrooted into /proc/1/root,
# through the host's env and nsenter, in the host mount namespace).
COPY --from=build-go /out/booty-zfs-agent /booty-zfs-agent
COPY --from=build-go --chown=65532:65532 /out/data /data

EXPOSE 8080/tcp 69/udp

# No HEALTHCHECK: the distroless static:nonroot base has no shell, curl or
# wget, and adding a helper binary for the check alone is not worth the
# surface. The server exposes /healthz; wire liveness/readiness probes to it
# in the orchestrator (see examples/k8s.yaml), or use `docker inspect` health
# from the outside.

USER 65532:65532

ENTRYPOINT ["/booty"]
