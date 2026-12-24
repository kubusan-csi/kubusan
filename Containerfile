# SPDX-License-Identifier: Apache-2.0
ARG BUILDPLATFORM
ARG TARGETOS
ARG TARGETARCH
ARG TARGETPLATFORM

# This file is used to generate the container image to be loaded into
# a KubuSAN deployment.  It assumes that the caller has already prepared
# all necessary generated files.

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
# packages.fedoraproject.org: nbd-3.27.1, qemu-img-11.1.4,
# util-linux-core-2.42.4, e2fsprogs-1.47.4, xfsprogs-7.1.1.
# reason.  Digest pin of the tag (quay API manifest_digest, checked
# 2026-12-14): floating runtime RPMs below are pinned separately by
# NEVRA; the base layers themselves must not float either.
FROM --platform=$TARGETPLATFORM ghcr.io/kubusan-csi/fedora@sha256:b571f8318700a0331728b1fa24514db4dc9239f026ecf6408a89d29fdcf67bfa AS target

## --target nbd
# Latest release of nbd 3.26 lacks patches we need for 'nbd-client -i'
# See deps/Containerfile for reproducing this binary.  Digest pin of
# the :3.26.92 tag (quay API Docker-Content-Digest, checked 2026-12-14):
# this binary runs with host-privileged access to NBD devices, so the
# consumed helper must not float on a re-pushed tag.
FROM --platform=$TARGETPLATFORM quay.io/kubusan-csi/nbd-client-i@sha256:758c7b9c8abab5fa5408d743e253c7ff524f3d23ca34d5418fb39e01f8a9d7a6 AS nbd

## --target plugin-assets
# Builds the OpenShift Console dynamic plugin assets (issue #385):
# the webpack Module-Federation project in consoleplugin/web whose
# output the Go builder embeds.  This stage rebuilds dist/ FROM
# SOURCE for every image build — the checked-in dist/ exists so the
# Go tests and PR review need no node toolchain, and CI's
# console-plugin job proves the two agree.  PLUGIN_VERSION (issue
# #383) is stamped into plugin-manifest.json: the console loader
# caches plugin assets per manifest version, so a release image must
# carry the release version, not the stable 0.0.0-dev of the repo.
# Only the manifest's version field depends on it; the contenthash-
# named chunks stay identical.  (The federation entry name carries
# webpack's [fullhash], which additionally depends on the build
# directory — CI's dist gate normalises hash strings for exactly that
# reason, see hack/check-console-plugin-dist.sh.)  Digest pin of the
# node:22 multi-arch index (checked 2026-12-13; refresh by re-querying
# the tag's Docker-Content-Digest).
FROM --platform=$BUILDPLATFORM ghcr.io/kubusan-csi/node@sha256:a9d1a8d55c021ed343f07bf360b214da01a663c00e1ea1ab925e64b296611a31 AS plugin-assets

# Release version for the built manifest (no leading 'v'; the SDK
# validates semver).  Plain dev builds keep package.json's 0.0.0-dev.
ARG PLUGIN_VERSION=0.0.0-dev
ENV PLUGIN_VERSION=$PLUGIN_VERSION

WORKDIR /plugin

# Cache the dependency install while package-lock.json is unchanged.
COPY consoleplugin/web/package.json consoleplugin/web/package-lock.json ./
RUN npm ci --no-audit --no-fund

COPY consoleplugin/web/ ./
# typecheck + node:test of the pure helpers + production build
RUN npm run verify

## --target builder
# This target builds the kubusan binary, possibly with cross-compilation.
# Pinned to the digest behind the :1.26 tag (re-checked 2026-12-13; same
# digest as the 2026-12-05 check): the registry lists no 1.26.x patch
# tags, only floating major.minor ones, so the digest is the available
# pin.  The Go major follows go.mod ("go 1.26.12"); since the image's
# pre-installed Go is older than the go directive, GOTOOLCHAIN=auto (the
# default) downloads the patched 1.26.12 toolchain during the build, so
# the shipped binary's stdlib matches the advisory-patched level.  The
# image manifest itself reports no Go version, so a digest whose manifest
# "proves" 1.26.12 is not available; the go directive + GOTOOLCHAIN is
# the assertable mechanism.  Refresh the digest by re-querying the tag's
# manifest_digest from the quay API.
FROM --platform=$BUILDPLATFORM quay.io/projectquay/golang:1.26@sha256:d5acf07940fb5e6e2d07542abd853cece623d95ffd364769ec825aab5471d3b8 AS builder

WORKDIR /kubusan

# Cache the vendoring up front, as that seldom changes.
COPY go.mod go.sum Makefile ./
COPY vendor vendor/
# (No 'go mod verify' here — issue #322: that command checks hashes of
# the module CACHE, which a `COPY vendor` build never populates, so it
# passed vacuously.  The real invariant — vendor/ equals the clean
# go.mod/go.sum resolution — is enforced in CI (ci.yml: 'go mod vendor'
# + git diff, which additionally re-validates go.sum against the
# proxies while re-resolving).)

# Copy only source files, not generated binaries, since binaries built
# in the host environment may not work in the container environment.
# Sort directories with the least-frequently updated ones first.
COPY api/ api/
COPY cmd/ cmd/
COPY internal/ internal/

# The console plugin embed package plus the FRESH plugin asset build
# (never the checked-in dist — the image proves itself from source;
# CI separately proves the checked-in dist matches).
COPY consoleplugin/embed.go consoleplugin/
COPY --from=plugin-assets /plugin/dist consoleplugin/web/dist

# We set GOOS and GOARCH so go cross-compiles to the correct os and arch
RUN GOOS=$TARGETOS GOARCH=$TARGETARCH make bin/kubusan

## Back to the default target
FROM target

# util-linux-core, e2fsprogs, and xfsprogs are for Filesystem volume support where
# blkid(8) and mkfs are required by k8s.io/mount-utils.
#
# lvm2, lvm2-lockd and sanlock also serve the "lvmlockd" flavour of the
# kubusan binary (internal/lockd): the kubusan-lockd DaemonSet runs it,
# so that no host needs any lock-daemon handwork.  Verified in the Fedora
# 45 archives (probe container, 2026-12-02): lvm2-2.03.43 provides lvm and
# the lvmlockd daemon binary, lvm2-lockd provides lvmlockd + lvmlockctl
# (dnf: "lvm2-lockd ... provides the lvmlockd daemon"), and sanlock-5.1.1
# provides /usr/sbin/sanlock.  Installing lvm2 here does NOT make the image
# read the host's /etc/lvm - see the note in
# deploy/kubernetes/manager/node.yaml.
#
# Issue #322 (supply chain): the security-relevant set - everything the
# privileged driver executes (NBD client transport, qemu-storage-daemon
# via qemu-img, the LVM/lockd stack, the mkfs/blkid tools) - is pinned to
# the exact name-version-release in the Fedora 45 archives (repoquery in
# the digest-pinned base, 2026-12-14; note qemu-img already moved to
# 11.1.3 since the 2026-12-02 comment above).  dnf must resolve these
# specs or the build fails: that is deliberate - when Fedora ships a
# newer build for one of them the repo drops nothing, but once the pin
# no longer matches a candidate the build stops and a maintainer bumps
# the pin consciously (reviewing the changelog), instead of silently
# baking whatever dnf picked.  Residual risk, accepted: `dnf update`
# still floats the transitive/base dependency set (documented in
# docs/6-public-migration.md); full NEVRA pinning of every transitive
# RPM would break on every errata refresh for no proportionate gain.
RUN dnf update -y && dnf install --nodocs --noplugins -qy \
    nbd-3.27.1-2.fc45 \
    qemu-img-11.1.4-1.fc45 \
    util-linux-core-2.42.4-1.fc45 \
    e2fsprogs-1.47.4-2.fc45 \
    xfsprogs-7.1.1-1.fc45.1 \
    lvm2-2.03.43-2.fc45 \
    lvm2-lockd-2.03.43-2.fc45 \
    sanlock-5.1.1-1.fc45 \
    && dnf clean all

WORKDIR /kubusan

COPY --from=builder /kubusan/bin/kubusan bin/
COPY --from=nbd /bin/nbd-client /usr/sbin/

# An explicit PATH is not cosmetic: host tools are looked up through
# nsenter in the HOST filesystem, but with THIS container's environment,
# and runtimes are free to give the container a PATH without the sbin
# dirs - CRI-O on OpenShift 4.22 defaults to /usr/local/bin:/usr/bin.
# RHEL/RHCOS keep lvm, dmsetup and the mkfs.* binaries in /usr/sbin, so
# the first host command died with exit 127 there (found on the
# reference OpenShift test cluster after
# the v0.17.0-beta tag; the k3s lab runtimes happened to include sbin,
# which is why lab3 stayed green).  This covers every exec path,
# including the direct ones in internal/csi/node that bypass
# internal/common/commands.
ENV PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin

# No USER line: the node workloads of this image (node manager, CSI node
# plugin) are privileged host-storage agents (LVM, device-mapper, NBD via
# nsenter) and need root; an explicit nonroot USER would not change
# their security boundary, but it WOULD break them (runtimes drop ambient
# capabilities for non-root processes, privileged or not).
#
# The cluster-side pods (cluster-controller-manager, csi-controller-
# plugin) run this same image without a USER on purpose too: they have no
# host access at all (self-service install, docs/5-operator.md), so they
# pass restricted admission - OpenShift's restricted-v2 SCC assigns them
# a non-root UID, and on plain Kubernetes they run as root in a namespace
# the operator labels privileged for the node pods anyway.  Setting
# runAsNonRoot in their deployments would demand a nonroot image USER and
# break the node pods; this asymmetry is intentional and documented.
# USER 65532:65532 - intentionally not set

ENTRYPOINT [ "/kubusan/bin/kubusan" ]
