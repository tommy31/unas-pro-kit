# syntax=docker/dockerfile:1

# Image of unas-csi-driver-iscsi, for the controller and for the node plugin.
# Build from this directory:
#   docker build --platform linux/amd64 --build-arg VERSION=0.2.0 -t unas-csi-driver-iscsi:0.2.0 .

# The compiler runs on the build machine and cross-compiles: no emulation of Go.
FROM --platform=$BUILDPLATFORM golang:1.27 AS build
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY *.go ./
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w -X main.version=$VERSION" -o /out/unas-csi-driver-iscsi .

# The node plugin formats and mounts from its own image: mkfs, fsck, blkid and
# mount come from here. iscsiadm does not: it is the one of the host, run
# through chroot, so that it matches the iscsid of the host.
FROM debian:trixie-slim
RUN --mount=type=cache,target=/var/cache/apt,sharing=locked \
    --mount=type=cache,target=/var/lib/apt/lists,sharing=locked \
    apt-get update \
    && apt-get install -y --no-install-recommends e2fsprogs xfsprogs util-linux mount
COPY --from=build /out/unas-csi-driver-iscsi /usr/local/bin/unas-csi-driver-iscsi
ENTRYPOINT ["/usr/local/bin/unas-csi-driver-iscsi"]
