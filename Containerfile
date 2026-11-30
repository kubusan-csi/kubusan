# SPDX-License-Identifier: Apache-2.0
ARG BUILDPLATFORM
ARG TARGETOS
ARG TARGETARCH
ARG TARGETPLATFORM

# This file is used to generate the container image to be loaded into
# a KubuSAN deployment.  It assumes that the caller has already prepared
# all necessary generated files; for linting, use tests/Containerfile.

## --target target
# This is the default target.  It is pulled first to ensure we have the
# right architectures, while still allowing the builder to run natively.
# CentOS Stream 9 doesn't provide package nbd
# FROM quay.io/centos/centos:stream9
# Fedora 45 (current stable, released 2026-11-03; EOL ~2027-12-08).
# The previous :40 reached EOL in May 2025, so `dnf update` delivered
# nothing new for a privileged driver.  :46 already has quay tags but is
# pre-release (target 2027-04).  The runtime packages - nbd, qemu-img
# (which provides /usr/bin/qemu-storage-daemon), util-linux-core,
# e2fsprogs, xfsprogs - were verified in the Fedora 45 archives via
# packages.fedoraproject.org: nbd-3.27.1, qemu-img-11.1.2,
# util-linux-core-2.42.4, e2fsprogs-1.47.4, xfsprogs-7.1.1.
FROM --platform=$TARGETPLATFORM quay.io/fedora/fedora:45 AS target

## --target nbd
# Latest release of nbd 3.26 lacks patches we need for 'nbd-client -i'
# See deps/Containerfile for reproducing this binary
FROM --platform=$TARGETPLATFORM quay.io/kubusan-csi/nbd-client-i:3.26.92 AS nbd

## --target builder
# This target builds the kubusan binary, possibly with cross-compilation.
# Pinned to the digest behind the :1.24 tag (checked 2026-11-30): the
# registry lists no 1.24.x patch tags, only floating major.minor ones,
# so the digest is the available pin.  The Go major stays 1.24 (go.mod
# "go 1.24.0", toolchain go1.24.9); refresh by re-querying the tag's
# manifest_digest from the quay API and updating it here.
FROM --platform=$BUILDPLATFORM quay.io/projectquay/golang:1.24@sha256:98a7bc8b98981d302ea79146715a0695a4fcf39ad6f0ba2931758d3884fa8209 AS builder

WORKDIR /kubusan

# Cache the vendoring up front, as that seldom changes.
COPY go.mod go.sum Makefile ./
COPY vendor vendor/
RUN go mod verify

# Copy only source files, not generated binaries, since binaries built
# in the host environment may not work in the container environment.
# Sort directories with the least-frequently updated ones first.
COPY api/ api/
COPY deploy/ deploy/
COPY cmd/ cmd/
COPY internal/ internal/

# We set GOOS and GOARCH so go cross-compiles to the correct os and arch
RUN GOOS=$TARGETOS GOARCH=$TARGETARCH make bin/kubusan

## Back to the default target
FROM target

# util-linux-core, e2fsprogs, and xfsprogs are for Filesystem volume support where
# blkid(8) and mkfs are required by k8s.io/mount-utils.
RUN dnf update -y && dnf install --nodocs --noplugins -qy nbd qemu-img util-linux-core e2fsprogs xfsprogs && dnf clean all

WORKDIR /kubusan

COPY --from=builder /kubusan/bin/kubusan bin/
COPY --from=nbd /bin/nbd-client /usr/sbin/

# Root is required, not legacy: the driver's whole function is host
# storage work (LVM, device-mapper, NBD) via nsenter into the host, and
# its pods run privileged with the host's /dev anyway - a nonroot USER
# here would change nothing about the security boundary.  The old TODO
# promised a knob that cannot be turned for these workloads.
# USER 65532:65532 - intentionally not set

ENTRYPOINT [ "/kubusan/bin/kubusan" ]
