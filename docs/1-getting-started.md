# Getting started

KubuSAN provisions Kubernetes volumes from a single shared LVM volume
group on cluster-wide shared block storage (typically one or more SAN
LUNs). This guide tells you what you must provide — a cluster, LUNs
visible on every node, and one shared volume group — and what the
driver sets up and maintains by itself: the shared-VG lock stack,
kernel modules, per-node identity, and LVM options (full list under
*What the driver and operator set up by themselves* below).

Work through the guide in order — each step assumes the previous one
finished: install the driver (Step 1), create the shared volume group
(Step 2, the one piece of LVM handwork), a `StorageClass` (Step 3), a
first volume (Step 4), and an optional per-node verification (Step 5).
Reference material follows after the steps.

**Contents**

- [Prerequisites](#prerequisites)
- [Quickstart — one block per step](#quickstart--one-block-per-step)
- [Choosing an installation path](#choosing-an-installation-path)
- [Step 1 — Install the driver](#step-1--install-the-driver)
  - [Step 1A — Install from OperatorHub (OpenShift / OLM)](#step-1a--install-from-operatorhub-openshift--olm)
  - [Step 1B — Install the operator through a catalog you serve](#step-1b--install-the-operator-through-a-catalog-you-serve)
  - [Step 1C — Install without an operator (kustomize)](#step-1c--install-without-an-operator-kustomize)
- [Step 2 — Create the shared volume group](#step-2--create-the-shared-volume-group)
- [Step 3 — Create a StorageClass](#step-3--create-a-storageclass)
- [Step 4 — First volume](#step-4--first-volume-1)
- [Step 5 (optional) — Verify every node: the storage preflight](#step-5-optional--verify-every-node-the-storage-preflight)
- [Acceptance: monitoring and isolation](#acceptance-monitoring-and-isolation)
- [What the driver and operator set up by themselves](#what-the-driver-and-operator-set-up-by-themselves)
- [What stays manual — the honest list](#what-stays-manual--the-honest-list)
- [Storage classes and claims](#storage-classes-and-claims)
- [Read-only mounts](#read-only-mounts)
- [Snapshots of Filesystem volumes](#snapshots-of-filesystem-volumes)
- [Tuning](#tuning)
- [Keeping a Retain volume](#keeping-a-retain-volume)
- [Recovering a volume pinned to a dead node (forced takeover)](#recovering-a-volume-pinned-to-a-dead-node-forced-takeover)

## Prerequisites

By "every node", this guide refers to nodes sharing the SAN. This
includes worker nodes and potentially control-plane nodes.

[//]: # (Comment - this would be a good place to add information on
how to set up a Kubevirt or minikube setup)

**Cluster.** Kubernetes 1.31 or later (the CSIDriver and sidecar
feature baseline, and the operator bundle's `minKubeVersion`) or a
current OpenShift/OKD. If you still need to set up a cluster for plain
Kubernetes, you might try [CRI-O on
Fedora](https://fedoramagazine.org/kubernetes-with-cri-o-on-fedora-linux-39/)
for bare-metal.

**Kernel 5.14 or later** on every node, so that KubuSAN can utilize
NBD netlink configuration for as many NBD devices as needed, rather
than having to worry about setting the `nbds_max` module parameter.

**Kernel modules `nbd` and `dm-thin-pool`.** The node controller loads
any that are missing on its node at startup (`modprobe` in the host's
mount namespace), verifies the result, and raises a
`KernelModuleLoadFailed` Warning event naming the cause if a module
cannot be loaded (blacklist, missing package). No `/etc/modules-load.d`
drop-in is needed; place one only if you want the modules loaded before
KubuSAN's pods ever run. Modern `sanlock` needs no kernel module of its
own (lease renewal is plain disk I/O from the daemon), see "What stays
manual" regarding fencing.

**Shared block devices.** KubuSAN assumes shared storage visible as a
shared LVM volume group, backed by one or more block devices reachable
from *every* node of the cluster — LUNs from a SAN. Presenting them is
part of your storage administration and stays manual: zone the LUN(s)
to all initiating hosts and set up multipath as your SAN requires.
When you later grow a LUN on the array, present the new size to the
nodes and grow the physical volume (`sudo pvresize <device>`; the
volume group's free space follows immediately).

For a **test cluster of VMs on one libvirt host** a real SAN is
overkill: one image file attached to every VM as a shareable raw disk
behaves like a shared LUN — all initiators' IO serializes on the single
host, the same soundness the shared-VG lab gets from a single qemu-nbd
target (see Step 2). This is a lab recipe, not a production design, and
it requires the **raw** format — a qcow2-format file must never be
attached to more than one running VM.

Create the image and derive a stable identity from a fresh UUID:

```console
qemu-img create -f raw images/kubusan-shared.img 200G
UUID=$(uuidgen)
WWN=$(echo "$UUID" | tr -d '-' | cut -c1-16)
```

Then print the attachment snippet — the heredoc substitutes the two
identity variables, so what you paste is complete and needs no
placeholder hunting — and paste it under `<devices>` in *every* VM via
`virsh edit <vm>` (a reboot picks it up; `virsh attach-device`
hot-attaches a shareable disk too):

```console
cat <<EOF
# add this snippet to each VM's <devices>, e.g. via 'virsh edit <vm>'
<disk type="file" device="disk">
  <driver name="qemu" type="raw" cache="none" discard="unmap"/>
  <source file="/home/kvmuser/images/kubusan-shared.img"/>
  <backingStore/>
  <target dev="sdc" bus="scsi"/>
  <shareable/>
  <address type="drive" controller="0" bus="0" target="2" unit="2"/>
  <serial>$UUID</serial>
  <wwn>$WWN</wwn>
</disk>
EOF
```

Three details carry the whole setup: the `shareable` flag is what lets
libvirt open the file in several domains at once; the identical `serial`
and `wwn` are what makes the OSes recognise one and the same disk (LVM
registers the WWN as the PV's `wwid` — the identifier the preflight in
Step 5 compares across nodes); and `target`/`address` must be adapted
per VM to a free SCSI slot while `serial`/`wwn` stay identical. The
`source` path must exist identically on the host for all VMs, readable
by qemu (for non-standard paths like a home directory under SELinux
enforcing, use a labelfix/`virt-install`-managed location or set the
label accordingly). After boot the disk shows up as a `/dev/sdX` with
the same WWID on every node — continue with Step 2.

**Snapshots (optional).** Volume snapshot and clone support needs the
external-snapshotter sidecars and CRDs. Some Kubernetes distributions
ship with them already available (including OpenShift), while others
(including plain Kubernetes) do not. If you need to create them:

```console
kubectl apply -k "https://github.com/kubernetes-csi/external-snapshotter/client/config/crd?ref=v8.2.0"
kubectl apply -k "https://github.com/kubernetes-csi/external-snapshotter/deploy/kubernetes/snapshot-controller?ref=v8.2.0"
```

Without these CRDs the driver works fine for volumes; the default
`VolumeSnapshotClass` simply does not exist yet.  On the operator
path the operator defers it with a clear log line and creates it
within a minute once the CRDs arrive ([docs/5-operator.md](5-operator.md)).
On the kustomize path the class is part of the snapshot tree
(`deploy/snapshots`, Step 1C) — apply that tree instead of the plain
base, or re-apply it as a superset once the CRDs exist.

**NBD data port.** The cross-node NBD data port (TCP 10809 on the
node-controller-manager pods) ships TLS-x509 behind the
`KUBUSAN_NBD_TLS` feature gate, which is `disabled` by default —
until it is enabled, exports are served without TLS or authentication
(the decision record and enable runbook:
[docs/13-nbd-tls.md](13-nbd-tls.md)); read "Known exposure" in
[SECURITY.md](../SECURITY.md).
Containment ships by default: a NetworkPolicy restricts the port to
host-originated traffic (the node controllers' own data path) and
denies ordinary pods on any policy-enforcing CNI. Verify it on your
cluster as described at the top of
`deploy/kubernetes/csi/nbd-restrict.yaml` — the step-by-step run is
[Acceptance: monitoring and isolation](#acceptance-monitoring-and-isolation)
below; if your CNI enforces cross-node host traffic without the
host-network namespace selector, apply the additive `nbd-allow.yaml`
companion with your node subnets.


## Quickstart — one block per step

The shortest complete route to a first volume, for those who want to
run it now: copy-paste the blocks in order, from a machine with `oc`
(or `kubectl`) logged in to the target cluster (Step 1A's OperatorHub
route needs no local tooling at all; `podman` only for the self-hosted
catalog path). It assumes the [Prerequisites](#prerequisites) above are
met — read them, and the detail steps these blocks distill, before
anything beyond a lab depends on this run. The placeholders:
`<any-node-that-sees-the-lun>`, `/dev/<your-lun>`, and `REGISTRY`
(here: the cluster's internal one).

**Step 1 is an either/or: use *either* an operator path — Step 1A
(OperatorHub) or Step 1B (your own catalog) — *or* Step 1C
(kustomize); never an operator *and* a kustomize install on one
cluster.** All deploy the same workloads; only who owns and maintains
the objects differs (and who supplies the package: OperatorHub's
catalog in 1A, your own in 1B). Whichever you ran, the guide continues
with the same Step 2.

### Step 1A — OperatorHub install (shortest)

**Shortest route: OperatorHub.** KubuSAN is listed there (package
`kubusan-operator`, channel `stable`). In the console: **OperatorHub →
search "KubuSAN" → Install → Installation Mode "A single namespace" →
create `kubusan-system`** — the operator patches the privileged PSA
labels onto the namespace itself. The same install as two YAML applies:

```console
kubectl apply -f - <<EOF
apiVersion: v1
kind: Namespace
metadata:
  name: kubusan-system
EOF
kubectl apply -f - <<EOF
apiVersion: operators.coreos.com/v1
kind: OperatorGroup
metadata:
  name: kubusan-operator-group
  namespace: kubusan-system
spec:
  targetNamespaces:
    - kubusan-system
---
apiVersion: operators.coreos.com/v1alpha1
kind: Subscription
metadata:
  name: kubusan-operator
  namespace: kubusan-system
spec:
  channel: stable
  name: kubusan-operator
  source: redhat-operators                # OLM's aggregated OperatorHub catalog
  sourceNamespace: openshift-marketplace
  installPlanApproval: Automatic
EOF
# verify: the CSV reads Succeeded, then all pods Ready (about a minute)
kubectl -n kubusan-system get csv
kubectl -n kubusan-system get pods
```

### Step 1B — Your own catalog (disconnected or must-be-current clusters)

OperatorHub is not the right source when the cluster is disconnected,
or when it must run the newest KubuSAN release now (the aggregated
catalog OCP ships is release-pinned and lags new releases by design).
Then serve a **self-hosted catalog** — the one script that does every
step (build the index image, push, print the ready `CatalogSource`
patch):

```console
hack/build-catalog-index.sh \
    --bundles quay.io/kubusan-csi/kubusan-operator-bundle@sha256:<digest> \
    --tag v0.25.7
```

Then apply the OperatorGroup/Subscription block from Step 1A with
`source: kubusan-catalog` (the CatalogSource name the script prints,
serving from `openshift-marketplace`).

The manual catalog recipe — every wall the script encodes, step by
step; still the route for a multi-version `replaces` chain, which the
script does not build (and which you need only to upgrade from an
older self-hosted index, not for a first install):

```console
# install opm (one-off, no cluster access needed)
mkdir -p ~/bin
curl -sL -o ~/bin/opm https://github.com/operator-framework/operator-registry/releases/download/v1.74.0/linux-amd64-opm
chmod +x ~/bin/opm
export PATH="$HOME/bin:$PATH"
# resolve the public bundle to its digest (docker works where it reads podman)
podman pull quay.io/kubusan-csi/kubusan-operator-bundle:v0.25.15
BUNDLE=quay.io/kubusan-csi/kubusan-operator-bundle@$(podman inspect quay.io/kubusan-csi/kubusan-operator-bundle:v0.25.15 --format '{{.Digest}}')
# serve from the cluster's internal registry (any registry you can push to works - see detail Step 1B.3)
oc new-project kubusan-catalog 2>/dev/null || true
oc registry login
export REGISTRY=$(oc get route default-route -n openshift-image-registry -o jsonpath='{.spec.host}')/kubusan-catalog
oc policy add-role-to-group system:image-puller system:serviceaccounts:openshift-marketplace -n kubusan-catalog
# the index must carry the COMPLETE replaces chain: releases from
# v0.17.3 up reference their predecessor (spec.replaces), and opm only
# places a bundle in the channel once every edge resolves - it refuses
# a dangling edge, and with --permissive it silently drops the bundle
# (OLM would then report "no operators found").  Chain predecessors of
# the current release, oldest first (v0.17.2 carries no edge):
CHAIN=""
for v in v0.24.0; do   # chain predecessors of ${BUNDLE}, oldest first
  podman pull "quay.io/kubusan-csi/kubusan-operator-bundle:$v"
  ENTRY="quay.io/kubusan-csi/kubusan-operator-bundle@$(podman inspect "quay.io/kubusan-csi/kubusan-operator-bundle:$v" --format '{{.Digest}}')"
  CHAIN="${CHAIN:+$CHAIN,}$ENTRY"
done
# build the catalog index and push it (add --skip-tls-verify when a
# bundle lives on the cluster's internal registry: its serving cert is
# signed by the cluster CA, which opm does not trust from this host)
opm index add --bundles "${CHAIN},${BUNDLE}" --generate
# Two caveats learned the hard way (lab run 2026-12-17):
# * The published v0.23.0/v0.23.1 bundle images still carry the stale
#   package annotation kubusan-csi (fixed for the catalog copies only,
#   issue #437), so opm refuses them ("must belong to exactly one
#   package") - they cannot be chain members for 0.24.x indexes.
# * If nothing is installed yet, skip the chain entirely and index the
#   current bundle alone in semver mode; plain replaces mode would
#   reject it ("replaces nonexistent bundle"):
#     opm index add --bundles "${BUNDLE}" --mode=semver --generate
sed -i 's|^FROM .*|FROM quay.io/operator-framework/opm:v1.74.0|' index.Dockerfile
podman build -t "${REGISTRY}/kubusan-catalog-index:v0.25.15" -f index.Dockerfile .
podman push "${REGISTRY}/kubusan-catalog-index:v0.25.15"
# serve the index (the namespace is load-bearing: openshift-marketplace)
kubectl apply -f - <<EOF
apiVersion: operators.coreos.com/v1alpha1
kind: CatalogSource
metadata:
  name: kubusan-catalog
  namespace: openshift-marketplace
spec:
  displayName: KubuSAN (beta)
  publisher: kubusan-csi
  sourceType: grpc
  image: ${REGISTRY}/kubusan-catalog-index:v0.25.15
EOF
# wait for the catalog to resolve
kubectl -n openshift-marketplace wait catalogsource/kubusan-catalog --for=jsonpath='{.status.connectionState.lastObservedState}'=READY --timeout=180s
# the driver namespace: plain is right, the operator labels it itself
kubectl apply -f - <<EOF
apiVersion: v1
kind: Namespace
metadata:
  name: kubusan-system
EOF
# start the operator; from its pod being up it deploys everything else
kubectl apply -f - <<EOF
apiVersion: operators.coreos.com/v1
kind: OperatorGroup
metadata:
  name: kubusan-operator-group
  namespace: kubusan-system
spec:
  targetNamespaces:
    - kubusan-system
---
apiVersion: operators.coreos.com/v1alpha1
kind: Subscription
metadata:
  name: kubusan-operator
  namespace: kubusan-system
spec:
  channel: stable
  name: kubusan-operator              # the package name (NOT the CatalogSource's)
  source: kubusan-catalog
  sourceNamespace: openshift-marketplace
  startingCSV: kubusan-operator.v0.25.15
  installPlanApproval: Automatic
EOF
# verify: the CSV reads Succeeded, then all pods Ready (about a minute)
kubectl -n kubusan-system get csv
kubectl -n kubusan-system get pods
```

### Step 1C — Kustomize install instead of the operator

The same workloads without OLM — you own and update the objects
yourself (re-apply the same command on every release). Pick the block
that matches your platform. On OpenShift this path installs into
KubuSAN's **own** `kubusan-storage` namespace — the overlay creates it
pre-labelled privileged and ships KubuSAN's own privileged SCC
(`kubusan-node` — the built-in `privileged` constraint stays
untouched, issue #318); the shared `openshift-storage` namespace is no
longer touched at all (issue #319):

```console
kubectl apply -k "https://github.com/kubusan-csi/kubusan//deploy/openshift?ref=v0.25.15"
```

On plain Kubernetes one apply is all — it creates its own
`kubusan-system` namespace, and as the **volume-only** base it needs
no external-snapshotter CRDs (issue #323):

```console
kubectl apply -k "https://github.com/kubusan-csi/kubusan//deploy/kubernetes?ref=v0.25.15"
```

Snapshot and clone support on plain Kubernetes is opt-in: with the
snapshot CRDs in place (OpenShift ships them; upstream's
external-snapshotter installs them — commands in detail Step 1C), apply the
snapshot tree instead, the same install plus the default
`VolumeSnapshotClass` and the `csi-snapshotter` sidecar:

```console
kubectl apply -k "https://github.com/kubusan-csi/kubusan//deploy/snapshots?ref=v0.22.1"
```

Verify either way — all pods Ready after about a minute (in
`kubusan-storage` for the OpenShift overlay, `kubusan-system` for
plain Kubernetes), driver registered:

```console
kubectl get csidriver kubusan.io
```

### Step 2 — Shared volume group

One node that sees the LUN creates it — the VG lives on the shared
disk, every other node picks it up without any manual step. SSH
closed? `oc debug node/<node>` + `chroot /host` gives the same shell
for the `lvm vgcreate` below. Prefer to let the driver do it? The
storage onboarding wizard (a `KubuSanStorage` CR) discovers the LUNs,
checks every node's view, and runs these commands for you — see
"Step 2 alternative" in the Step 2 detail section.

```console
ssh core@<any-node-that-sees-the-lun> 'sudo lvm vgcreate --config "global { use_lvmlockd = 1 }" --devicesfile kubusan-vg --metadatasize 64M --shared kubusan-vg /dev/<your-lun>'
```

### Step 3 — StorageClass

The VG name is Step 2's; optional defaults for virtualization or the
whole cluster follow in detail Step 3.

```console
kubectl apply -f - <<EOF
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  annotations:
    cdi.kubevirt.io/clone-strategy: csi-clone
  name: kubusan-csi
provisioner: kubusan.io
parameters:
  lvmVolumeGroup: kubusan-vg
allowVolumeExpansion: true
EOF
# OpenShift Virtualization only - teach CDI about this volume type (detail Step 3 explains the sets)
kubectl patch storageprofile kubusan-csi --type=merge -p '{"spec": {"claimPropertySets": [{"accessModes": ["ReadWriteMany"], "volumeMode": "Block"}, {"accessModes": ["ReadWriteOnce"], "volumeMode": "Block"}, {"accessModes": ["ReadWriteOnce"], "volumeMode": "Filesystem"}], "cloneStrategy": "csi-clone"}}'
```

### Step 4 — First volume

```console
kubectl apply -f - <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: my-pvc
spec:
  storageClassName: kubusan-csi
  volumeMode: Block
  resources:
    requests:
      storage: 100Gi
  accessModes:
    - ReadWriteOnce
EOF
kubectl get pvc my-pvc   # STATUS Bound within a few seconds
```

### Step 5 — Verify every node (optional)

From a checkout of this release. The preflight belongs in the driver's
namespace from Step 1: `kubusan-system` on the operator and plain-
Kubernetes paths, `kubusan-storage` on the OpenShift overlay. The
grant comes **before** the apply — without it (OpenShift) every
preflight pod creation is rejected (reasons and the QUORUM table:
detail Step 5).

```console
NS=kubusan-system   # OpenShift overlay path (Step 1C): kubusan-storage
oc adm policy add-scc-to-user privileged -z storage-preflight -n "$NS"   # OpenShift only
kubectl -n "$NS" apply -k deploy/kubernetes/preflight   # edit --vg in preflight-daemonset.yaml first
KUBUSAN_PREFLIGHT_NS="$NS" tests/preflight/preflight.sh collect   # QUORUM table; reports under ./preflight-report-<time>/
```

Teardown only when done reading — objects first, revoke second:

```console
kubectl -n "$NS" delete -k deploy/kubernetes/preflight
oc adm policy remove-scc-from-user privileged -z storage-preflight -n "$NS"
```

## Choosing an installation path

Both paths deploy the identical workloads (two controller Deployments,
three node DaemonSets including the `kubusan-lockd` lock-manager, CRDs,
RBAC) from the same manifests, and the node automation described in
this guide works the same on both — it lives in the driver itself.
The difference is who owns and maintains the Kubernetes objects:

| Path | Good fit for | What you apply |
|---|---|---|
| **Operator (OLM)** | OpenShift/OLM clusters; lifecycle upgrades; the operator keeps every operand converged (`kubusan.io/managed=true`) | Namespace (create it however — `kubusan-system` needs no labels, the operator patches the privileged PSA labels itself; any other name converges degraded, you pre-label it — issue #497), then OperatorGroup + Subscription — nothing else; the full procedure is [Step 1A](#step-1a--install-from-operatorhub-openshift--olm) / [Step 1B](#step-1b--install-the-operator-through-a-catalog-you-serve) below |
| **kustomize (no operator)** | plain Kubernetes; GitOps; "plain manifests are my lifecycle" | `kubectl apply -k` against `deploy/kubernetes` (volume-only), `deploy/snapshots` (adds the snapshot feature, issue #323) or `deploy/openshift`, which adds the OpenShift SCC and rides the snapshot feature; the full procedure is [Step 1C](#step-1c--install-without-an-operator-kustomize) below |

**CAUTION: While KubuSAN is pre-1.0 (ie. a version string
  v0._minor_._patch_, beta line since v0.17.0-beta), there will be
  breaking changes between minor releases.  There are no guarantees that any PVCs or VolumeSnapshots
  you create under one minor version will still work if you upgrade a
  KubuSAN deployment in-place to another minor version.  The only safe
  approach to using a new minor version is to completely uninstall the
  old KubuSAN version, then create a fresh volume group before
  installing the new version.** However, patch-level releases (if any
  are made) should be safe to use with an in-place upgrade.  We do
  have plans in place to ensure that once KubuSAN v1.0.0 is released,
  all future updates will maintain the typical cross-version
  compatibility matrix recommended by Kubernetes.

**BREAKING in v0.14.0: the Kubernetes API group and the CSI driver
name changed from `kubesan.gitlab.io` (the old GitLab-hosted name) to
`kubusan.io`** (the maintainer now owns the kubusan.io domain).  This
covers the CRDs (`volumes.kubusan.io` etc.), the CSIDriver,
StorageClass and VolumeSnapshotClass objects, and every metadata key
derived from the old group — finalizer, `managed` and `binding` LVM
tags, `claimRef` and `staleAttachSince` annotations.  Existing clusters
installed under `kubesan.gitlab.io` **cannot be upgraded in place**:
the CSI driver name is recorded immutably in every provisioned
PersistentVolume (`.spec.csi.driver`), and a driver registering as
`kubusan.io` can neither see nor manage the old group's CRs, finalizers
or LVM tags.  Stay on v0.13.x on such clusters; use v0.14.0 or newer
for all new installations.  (Releases before v0.14.0, and their example
kustomization URLs, install the old identity.)

Moving existing data to a cluster running the renamed driver is manual
and **not automated**: the one practical route is a raw copy of the
volume contents (`dd` for block volumes, `rsync` for mounted
filesystems) into freshly provisioned PVCs.  VolumeSnapshot/restore
does **not** cross the boundary: a snapshot's content lives in the old
installation's shared VG under the old identity, and the `kubusan.io`
driver cannot ingest it (it is the same blindness the reinstall notes
below describe for leftover LVs).  Either way, plan a maintenance
window and verify the copies before decommissioning the old cluster's
volumes.

Reinstalling on a cluster that previously ran any KubuSAN driver
(cutover, lab reuse, or a failed attempt) requires removing the old
installation's cluster-scoped objects **first**.  A `StorageClass`
rejects any change to its `provisioner` (immutable) and a
`VolumeSnapshotClass` to its `driver`, so applying the new manifests
over old ones fails with `field is immutable`; a stale `CSIDriver`
object can also block registration.  Delete the old `StorageClass`es,
`VolumeSnapshotClass`es and `CSIDriver` object, and for pre-v0.14.0
leftovers also the old-group CRDs (`*.kubesan.gitlab.io`).  Check for
`VolumeSnapshotContent` objects stuck in `Terminating` — their
finalizer is removed by the old driver's controller, so they need the
old controller running once more, or manual finalizer removal.  Leftover
LVM volumes tagged by the old driver are invisible to the new one;
remove them explicitly (`lvs`/`lvremove` in the shared VG) if the VG is
meant to start clean.

Note on release refs: the kustomize quick starts pin the
`v0.25.15` tag, and the *image* tag is `ghcr.io/kubusan-csi/kubusan:v0.25.15`
in all kustomizations.  Released tags are built by the Release
workflow when the tag is pushed and stay immutable afterwards; pin a
commit and the image digest if you need byte-exact reproducibility.

## Step 1 — Install the driver

Pick one of the two paths below — exactly one per cluster. They deploy
identical workloads; the difference is who owns and maintains the
Kubernetes objects (see the table in *Choosing an installation path*
above). When either path's verification block is green, continue with
Step 2.

**The driver namespace follows the path.** The operator path and the
plain-Kubernetes kustomize install the driver into `kubusan-system`;
the OpenShift kustomize overlay installs it into `kubusan-storage`.
Every command from here on that addresses the driver's namespace shows
`-n kubusan-system` — if you took the OpenShift overlay, read each one
as `-n kubusan-storage` (the shared sections repeat the reminder
where its commands live).

### Step 1A — Install from OperatorHub (OpenShift / OLM)

The operator deploys and keeps every operand converged; its semantics
(what it creates, adoption, upgrades) are [docs/5-operator.md](5-operator.md).
Work the numbered steps in order, each copy-pasteable as it stands;
paste the value a step prints into the placeholder the next step uses.
Do them on a machine with `kubectl` (or `oc`) logged in to the target
cluster and a container tool (`podman` below — substitute `docker`
where it reads `podman`).

The operator **is listed on OperatorHub** — package `kubusan-operator`,
channel `stable`. The Quickstart's Step 1A block is the complete
install: the console path (OperatorHub → search "KubuSAN" → Install
into `kubusan-system`), or the same as two YAML applies with
`source: redhat-operators`. The namespace needs no pre-labeling (the
operator patches the privileged PSA labels itself; step 7 of Step 1B
covers the one policy that forbids even that), and the verification
block of step 9 holds identically for this route.

Two cases cannot use the hub route, and [Step 1B](#step-1b--install-the-operator-through-a-catalog-you-serve)
serves them: a **disconnected cluster** (OperatorHub is unreachable),
and any cluster that must run the **newest** KubuSAN release — the
aggregated catalog OCP ships is release-pinned and lags new releases
by design.

### Step 1B — Install the operator through a catalog you serve

For the two cases above: `source`/`sourceNamespace` in the
Subscription then point at a catalog you serve yourself — steps 1-6
build and serve it, steps 7-9 install (identical to Step 1A's install
besides the `source`).

> **The namespace trap, stated once:** create the `CatalogSource`
> **in the `openshift-marketplace` namespace**. OLM resolves a
> catalog only from there or from the Subscription's own namespace; a
> catalog anywhere else reads READY while every Subscription against it
> reports `targeted catalogsource … missing` (verified on OpenShift
> 2026-12-03).

1. **Install `opm`** (one-off; needs no cluster access and no root).
   Pin the same version as the index base image in step 4:

   ```console
   mkdir -p ~/bin
   curl -sL -o ~/bin/opm \
       https://github.com/operator-framework/operator-registry/releases/download/v1.74.0/linux-amd64-opm
   chmod +x ~/bin/opm
   opm version   # reports v1.74.0
   ```

   Many distributions add `~/bin` to `PATH` automatically once the
   directory exists; if `opm version` says "command not found", export
   the path for this shell (only steps 1–4 use `opm`):

   ```console
   export PATH="$HOME/bin:$PATH"
   ```

   (Prefer a system-wide install? Use `/usr/local/bin/opm` and skip
   the export — that needs root.)

2. **Resolve the public bundle to its digest.** The catalog should pin
   the digest, not the mutable tag:

   ```console
   podman pull quay.io/kubusan-csi/kubusan-operator-bundle:v0.25.15
   BUNDLE=quay.io/kubusan-csi/kubusan-operator-bundle@$(podman inspect \
       quay.io/kubusan-csi/kubusan-operator-bundle:v0.25.15 --format '{{.Digest}}')
   echo "$BUNDLE"   # prints the digest-pinned reference (your value differs)
   ```

   (Why not read `.RepoDigests`: Quay serves the tag with more than one
   manifest variant, and podman records a digest for each — the list
   shows two sha256 values and leaves you guessing. `{{.Digest}}`
   names the single digest the pull actually resolved, which is the
   pin `opm` and OLM want. Verified against the live bundle 2026-12-08:
   `.Digest` equals the first `RepoDigests` entry, while the image
   config digest (`.Id`) is a third value.)

   (Without podman: the `curl -sI` manifest GET in
   [docs/6-public-migration.md](6-public-migration.md) "Anti-stale
   gate" returns the digest in the `docker-content-digest` header.)

3. **Choose a pull registry the cluster can reach, and make it
   pullable by the marketplace.** Any registry you may push to works —
   log in once (`podman login <registry>`) and set `REGISTRY` to
   `registry.example.org/kubusan-catalog`. To use the cluster's own
   internal OpenShift registry instead, query everything you need:

   ```console
   oc get route default-route -n openshift-image-registry -o jsonpath='{.spec.host}'
   ```

   If that prints nothing, an administrator enables the route once:

   ```console
   oc patch configs.imageregistry.operator.cluster --type merge -p '{"spec":{"defaultRoute":true}}'
   oc get route default-route -n openshift-image-registry -o jsonpath='{.spec.host}'   # re-run until non-empty
   ```

   Then finish the internal-registry setup:

   ```console
   oc new-project kubusan-catalog 2>/dev/null || true    # the project owns the pushed image
   oc registry login                                      # podman/docker credentials for the internal registry
   export REGISTRY=$(oc get route default-route -n openshift-image-registry -o jsonpath='{.spec.host}')/kubusan-catalog
   oc policy add-role-to-group system:image-puller system:serviceaccounts:openshift-marketplace -n kubusan-catalog
   ```

   The last command is what lets the catalog's own pods (running as
   service accounts of `openshift-marketplace`) pull the index from a
   project they do not own. The subject is the **colon**-separated
   virtual group `system:serviceaccounts:<namespace>` — the same form
   the platform's own auto-managed puller bindings use. The command
   prints `Warning: Group '…' not found` for virtual groups because
   no Group object exists behind the name; the warning is expected
   and the binding works (verified on OpenShift 4.22, 2026-12-07:
   the resulting RoleBinding subject reads
   `Group system:serviceaccounts:openshift-marketplace`). A dot
   instead of the colon binds a subject that never matches, and the
   later index pull fails as *unauthorized*. Note that the node
   running those pods must also reach `quay.io`: the index
   *references* the bundle, it does not embed it — OLM unpacks the
   bundle at resolve time.

   **Push-credential traps** (seen live 2026-12-07): `oc registry
   login` writes the *current* `oc` login token into the *current
   user's* container auth file, scoped to the route host — and
   `podman push` must run with that same tool and user. A
   `podman push` failing with `authentication required` during the
   blob copy means one of the credential paths broke:

   * the token expired → `oc login` again, then `oc registry login`
     again, immediately before pushing;
   * build/push ran as another user (rootful `sudo podman` reads the
     *root* auth store, which `oc registry login` never writes) →
     give that store credentials directly, without leaving the token
     in shell history:

     ```console
     oc whoami -t | sudo podman login "${REGISTRY%%/*}" \
         --username "$(oc whoami)" --password-stdin
     ```

     (`${REGISTRY%%/*}` trims the project path off the route host.)

   Check what any of these stores currently holds with
   `podman login --get-login <route-host>` (prints the logged-in
   user, errors when unset).

4. **Build the index image and push it** (steps 1–4 need no further
   cluster access):

   ```console
   # the index must carry the release's complete replaces chain (see
   # the Quickstart: CHAIN holds every chained predecessor, oldest
   # first); opm refuses - or with --permissive silently drops - a
   # bundle whose spec.replaces target is absent from the index.
   # When any bundle reference points at the cluster's internal
   # registry (its route is served with the cluster CA, unknown to
   # opm on this host), add --skip-tls-verify or resolution fails
   # with "certificate signed by unknown authority"
   opm index add --bundles "${CHAIN},${BUNDLE}" --generate   # writes index.Dockerfile
   sed -i 's|^FROM .*|FROM quay.io/operator-framework/opm:v1.74.0|' index.Dockerfile   # pin the base
   podman build -t "${REGISTRY}/kubusan-catalog-index:v0.25.15" -f index.Dockerfile .
   podman push "${REGISTRY}/kubusan-catalog-index:v0.25.15"
   ```

5. **Serve it as a CatalogSource** (in `openshift-marketplace` — see
   the trap above):

   ```console
   kubectl apply -f - <<EOF
   apiVersion: operators.coreos.com/v1alpha1
   kind: CatalogSource
   metadata:
     name: kubusan-catalog
     namespace: openshift-marketplace
   spec:
     displayName: KubuSAN (beta)
     publisher: kubusan-csi
     sourceType: grpc
     image: ${REGISTRY}/kubusan-catalog-index:v0.25.15
   EOF
   ```

6. **Verify the catalog resolves before subscribing:**

   ```console
   kubectl -n openshift-marketplace wait catalogsource/kubusan-catalog \
       --for=jsonpath='{.status.connectionState.lastObservedState}'=READY --timeout=180s
   catalogsource.operators.coreos.com/kubusan-catalog condition met
   kubectl get packagemanifest kubusan-operator -n openshift-marketplace -o jsonpath='{.status.defaultChannel}'
   stable
   ```

   If the wait times out, the CatalogSource's own image failed to
   pull: `kubectl -n openshift-marketplace describe catalogsource
   kubusan-catalog` names the event — on an internal-registry setup
   the usual suspect is the missing `system:image-puller` grant from
   step 3.

Then point the Subscription below at `source: kubusan-catalog`,
`sourceNamespace: openshift-marketplace`. (On a cluster where the
OperatorHub listing is reachable and current, the Subscription instead
uses `source: redhat-operators` — the Quickstart's Step 1A — and needs
none of steps 1-6.) (A configMap-served
CatalogSource without any image push also works — the layout quirks it
needs are recorded in [docs/5-operator.md](5-operator.md), "Full OLM
install from a catalog"; the image-based index above is the preferred
path on OpenShift.)

7. **Create the target namespace. That is all.** Create
it any way you like (`oc new-project kubusan-system`, `kubectl create
namespace kubusan-system`, or the apply below) — **no labels are
needed on it**. The operator's own pods pass restricted admission, and
its first reconcile pass patches the privileged PSA labels onto the
namespace *before* it creates any privileged workload (SCC grants next,
then the DaemonSets; an operand pass that cannot get the labels applied
aborts early with a log line rather than creating doomed pods):

```console
kubectl apply -f - <<EOF
apiVersion: v1
kind: Namespace
metadata:
  name: kubusan-system
EOF
```

The only cluster where the namespace needs an administrator's hand is
one whose Pod-security policy enforces baseline/restricted by default
even on unlabeled namespaces — such a policy rejects the operator's own
pod before it could label anything, and it is right to do so; label the
namespace privileged (or use your policy's exception mechanism) and the
install proceeds normally. The operator keeps the labels converged
level-triggered afterwards (covering label loss and reinstalls).

8. **OperatorGroup + Subscription** — this apply starts the operator;
after the operator pod is up, it does everything else by itself (see
"What the operator creates for you"):

```console
kubectl apply -f - <<EOF
apiVersion: operators.coreos.com/v1
kind: OperatorGroup
metadata:
  name: kubusan-operator-group
  namespace: kubusan-system
spec:
  targetNamespaces:
    - kubusan-system
---
apiVersion: operators.coreos.com/v1alpha1
kind: Subscription
metadata:
  name: kubusan-operator
  namespace: kubusan-system
spec:
  channel: stable
  name: kubusan-operator                # the package name (NOT the CatalogSource's)
  source: kubusan-catalog               # name of your CatalogSource; Step 1A uses redhat-operators
  sourceNamespace: openshift-marketplace  # OLM resolves catalogs here
  startingCSV: kubusan-operator.v0.25.15
  installPlanApproval: Automatic
EOF
```

Verify (all of it should hold within about a minute of the CSV
reporting `Succeeded`):

```console
kubectl -n kubusan-system get csv          # kubusan-operator.v0.25.15  Succeeded
kubectl -n kubusan-system get pods         # operator Deployments + all node DaemonSets Ready
kubectl -n kubusan-system get ds -l kubusan.io/managed=true
kubectl get csidriver kubusan.io -o jsonpath='{.metadata.labels.kubusan\.io/managed}'
# true
kubectl get clusterrole aggregate-kubusan-view -o jsonpath='{.metadata.labels.kubusan\.io/managed}'
# true
kubectl get volumesnapshotclass kubusan.io # present once the external-snapshotter CRDs exist
kubectl get scc privileged -o jsonpath='{.users}' | tr ',' '\n' | grep kubusan
# system:serviceaccount:kubusan-system:node-controller-manager
# system:serviceaccount:kubusan-system:csi-node-plugin
```

(The last command is OpenShift-only; clusters upgraded from a bundle
older than the self-service install may still list the two CSV service
accounts in the SCC users — stale grants from the privileged operator
pods of that release, harmless to keep, safe for an administrator to
remove.) Continue with Step 2 — the shared volume group and the LUNs
behind it are all that remain before the first volume.

### Step 1C — Install without an operator (kustomize)

For plain Kubernetes — `kubectl apply -k` against the release
kustomization (creates its own plain `kubusan-system` namespace — no
PSA labels needed, the cluster-controller-manager of the same apply
patches them in its first pass; needs `kubectl` >= 1.27 for the
kustomize `labels` fields, any recent one qualifies):

```console
kubectl apply -k "https://github.com/kubusan-csi/kubusan//deploy/kubernetes?ref=v0.25.15"
```

This is the **volume-only** base: it renders no `VolumeSnapshotClass`
and runs no `csi-snapshotter` sidecar, so the apply succeeds even
where the external-snapshotter CRDs are absent (issue #323).
Volume snapshot and clone support additionally needs those CRDs — on
plain Kubernetes install them first:

```console
kubectl apply -k "https://github.com/kubernetes-csi/external-snapshotter/client/config/crd?ref=v8.2.0"
kubectl apply -k "https://github.com/kubernetes-csi/external-snapshotter/deploy/kubernetes/snapshot-controller?ref=v8.2.0"
```

and then take the **snapshot tree** instead of the plain base — the
same install plus the default `VolumeSnapshotClass` and the sidecar.
An existing volume-only install adds the feature with this very
command: it is a superset apply that re-declares the base unchanged
and rolls the controller Deployment out with the added sidecar.

```console
kubectl apply -k "https://github.com/kubusan-csi/kubusan//deploy/snapshots?ref=v0.22.1"
```

One caveat while choosing: the operand reconciler runs on both paths
and fills a missing default class on clusters that already have the
snapshot CRDs ([docs/5-operator.md](5-operator.md)) — never the
sidecar, though, so a class that gap-filling created stays inert
(volume-only base, `VolumeSnapshot`s nothing binds) until the
snapshot tree is applied.

On OpenShift there is no operator involved here, so OLM's SCC
automation is not either — but you do not need `oc adm policy` either:
the dedicated overlay ships its own `kubusan-node`
SecurityContextConstraint, with membership for the two privileged
**node** service accounts riding its RBAC `use` rule (the two
controller pods stay restricted and are deliberately not granted), and
it installs into KubuSAN's **own** `kubusan-storage` namespace. The
Namespace object rides the overlay carrying its privileged PSA labels,
so the single apply creates it pre-labelled — no pre-labeling step,
and no shared namespace is re-privileged for it: the `openshift-storage`
namespace (the usual LVMS-era home of storage add-ons) keeps whatever
label policy is its own (issue #319).  The snapshot feature rides
this overlay by default (issue #323): the Cluster Storage operator
ships the `snapshot.storage.k8s.io` CRDs on OpenShift, so class and
sidecar belong in a single-apply install there.

```console
kubectl apply -k "https://github.com/kubusan-csi/kubusan//deploy/openshift?ref=v0.25.15"
```

(If you insist on a different namespace with the plain
`deploy/kubernetes` overlay, grant the privileged SCC yourself —
`oc adm policy add-scc-to-user privileged -z node-controller-manager
-z csi-node-plugin -n <namespace>`; since the self-service install the
controller pods do not need it — the namespace's privileged PSA labels
the operator patches itself, but pre-labeling avoids the same short
rejection window described above.)

Verify:

```console
kubectl -n kubusan-system get pods         # or -n kubusan-storage for the OpenShift overlay
kubectl get csidriver kubusan.io
kubectl get volumesnapshotclass kubusan.io # present on the snapshot tree and on the OpenShift overlay (which rides it); absent on a volume-only install where the snapshot CRDs do not exist (where they do, see the reconciler caveat above)
```

Everything the DaemonSets set up on the nodes themselves (kernel
modules, sanlock `host_id`, `lvmlocal.conf`, lockspace start) is part
of the driver and works identically on both paths — see "What the
driver and operator set up by themselves" below.

## Step 2 — Create the shared volume group

This is the one step with a genuinely manual form, and it is
deliberately installation-method-independent: an administrator who owns
the SAN creates the VG, the driver consumes it. If you prefer the
driver to do it, the storage onboarding wizard at the end of this
section automates exactly the commands below. The VG and lockspace
are created on any node with access to the LUN *after the
driver is deployed (Step 1)* — `vgcreate --shared` needs a running lvmlockd, and on a
KubuSAN node the `kubusan-lockd` pod (a dedicated DaemonSet in the
driver's namespace) already provides one that the host's own `lvm`
binary talks to through `/run/lvm/lvmlockd.socket` (and
`pvcreate`/`vgcreate` for a brand-new LUN work the same way).

Here is how to create a VG named `kubusan-vg` with sufficient room to carve
out well over 10,000 simultaneous PersistentVolumeClaims and
VolumeSnapshots. These commands run **on a node**, not against the
API — log into any one node that sees the LUN (on OpenShift the
SSH user is `core`; where SSH is closed, `oc debug node/<node>` and
`chroot /host` get you the same shell). *One* node is all it takes:
the VG lives on the shared disk itself, the other nodes pick it up
from there.

```console
ssh core@<any-node-that-sees-the-lun>
sudo lvm vgcreate --config 'global { use_lvmlockd = 1 }' \
    --devicesfile kubusan-vg --metadatasize 64M --shared kubusan-vg /dev/my-san-lun
```

(The one-off `--config` flag covers this single administrative command;
you do not need to put `use_lvmlockd` into the host's `lvm.conf` — every
KubuSAN command injects the same setting itself.)

Expect the VG to contain one LV you did not ask for: `vgcreate --shared`
automatically adds a 256 MiB internal LV named `lvmlock` — visible in
`lsblk` as a device named after the VG with its hyphens doubled
(`kubusan-vg` → `kubusan--vg-lvmlock`). It is where lvmlockd and sanlock keep the
lockspace data (disk labels, host leases): part of the VG's structure,
not a leftover. Never delete it — without it the VG has no lockspace —
and do not count it toward usable capacity. Related: on a host without
a running lvmlockd, `vgs`/`lvs` print nothing or "Skipping volume group
\<vg\>" for a shared VG; that is the host failing to take the shared
lock, not a missing VG — the `kubusan-lockd` pod starts the lockspace
per node once the driver is deployed.

KubuSAN assumes that it will be the sole owner of the shared volume
group; you should not assume that any pre-existing data will be
preserved.  Keep the volume group name short. KubuSAN itself checks
no name length — the limits live in the shared-VG locking: lvmlockd
derives the lockspace name `lvm_<vgname>` and rejects a VG whose name
no longer fits its fixed 64-byte name field ("vg name too long",
lvm2's `vg_ls_name()`), and with the sanlock backend the name is
shortened further to sanlock's `SANLK_NAME_LEN` (48 bytes; lvm2's
comment is explicit that extra characters are just dropped, so an
over-long name risks silent truncation rather than a clean error).
The exact thresholds belong to lvm2/sanlock and can move with those
versions — a comfortably short VG name (say, well under 40 bytes) is
on the safe side of both.

Other shared storage solutions, such as an NFS file mounted through
loopback, or even /dev/nbdX pointing to a common NBD server, will
likely work for hosting a shared VG, although they are less tested
(the lab's shared-VG scenario runs on a single qemu-nbd target, which
is sound for the same reason: all initiators' IO serializes on the
one server).  However, shared storage based on host-based mirroring or
replication is not likely to work correctly, since lvm documents that
when lvmlockd uses sanlock for maintaining shared VG consistency, it
works best when all io is ultimately directed to the same physical
location.

About the devices file: KubuSAN restricts its LVM commands to the
devices listed in `/etc/lvm/devices/kubusan-vg`, reducing the chance of
interference with other users of LVM.  **You do not need to create
that file**: the node controllers run `vgimportdevices --devicesfile
kubusan-vg kubusan-vg` themselves when they first see the VG, creating it and
registering the VG's devices.  Pre-create it only if other tooling on
the host should also see exactly the VG's devices from the start:

```console
# the "--lock-opt skipgl" works around a bug fixed in lvm 2.03.25
sudo vgimportdevices --lock-opt skipgl kubusan-vg --devicesfile kubusan-vg
```

(The legacy `dmeventd.devices` recipe from earlier documentation is
not needed: KubuSAN extends thin pools with its own auto-extend
controller, not the host's dmeventd.)

**The other nodes need nothing from you.** Once Step 1 is deployed,
every node's `node-controller-manager` pod performs the lockspace
start — the per-node `vgchange --lock-start` LVM would otherwise make
an administrator run boot by boot — on its own node each time its pod
starts (node boot, driver upgrade, pod restart) and re-verifies it on
every pass while the VG is referenced, so a lockspace that died
mid-operation (killed daemon, lease loss) recovers without a restart
too. No manual step, no extra systemd unit. To force an immediate pass
everywhere anyway:

```console
kubectl -n kubusan-system rollout restart daemonset/node-controller-manager   # -n kubusan-storage on the OpenShift overlay path
```

If a node still does not get there, its node controller records a
`LockspaceStartFailed` event on the `ThinPoolLv` naming the cause
(that node's `kubusan-lockd` pod not up, no `host_id` in the host's
`lvmlocal.conf`, VG not visible); fix the cause and the next pass
recovers without a restart. Manual fallback on that node (same shell as
the `vgcreate` above): `sudo vgchange --devicesfile kubusan-vg
--lock-start kubusan-vg`. The lock pod is self-healing too: when it
restarts, its supervisor re-takes this node's sanlock leases —
lockspace plus every ACTIVE logical volume — so volumes activated
before the restart do not stay lockless; `sanlock lsm -m <host_id>` on
the node shows the lease generation move.

What no pod restart can fix is a stale *kernel block view*: the kernel
keeps a per-device partition table and reloads it only on a block-layer
change event, which does not reliably reach nodes that did not make the
change — virtio disks deliver none, and neither does every
iSCSI/multipath setup. Until the kernel reloads, neither `lsblk` nor
LVM sees the new partitions, on any other node and for the driver
alike. Re-read it per node as root (e.g. from `oc debug node/<node>`):

```console
blockdev --rereadpt /dev/sdX
```

`Device or resource busy` means a holder still has the device open —
the `lsblk` holder tree usually shows an outdated device-mapper
device; deactivate through the driver or `vgchange -an <vg>` where
possible, or release an orphan directly with `dmsetup remove
<dm-name>`, then re-run. (Verified on OCP bare metal 2026-12-07.)

Administrators who run `lvm` against the KubuSAN volume groups by hand
will get the best results with the same options the driver injects into
every one of its own LVM commands via `--config` — `use_lvmlockd = 1`
plus the shared-storage tuning documented in `internal/common/config`
(`LvmLockdConfig`: thin-check options, multipath/md component detection
off, metadata backup/archive off, `io_memory_size`,
`reserved_memory = 0`). Copy them into `/etc/lvm/lvm.conf` if you like;
the driver never edits the host's `lvm.conf`. `global/sanlock_align_size
= 2` (faster sanlock leases on 4k-native SANs, lvm 2.03.28+) is a
host-side-only tuning the driver does not inject because it is
storage-dependent.

### Step 2 alternative — the storage onboarding wizard

The driver can run the commands above for you. A `KubuSanStorage` CR
(one per volume group) declares which LUNs belong to the group, and
the controllers discover, verify, and — only after an explicit
opt-in — create and grow the volume group. The full field reference
lives in docs/5 ("The KubuSanStorage resource"); this is the
procedure. Every command below addresses the **driver's namespace** —
`kubusan-system`, or `kubusan-storage` on the OpenShift overlay path.

**1. Look first (nothing mutates).** The operator already looks
before you create anything: it self-maintains a
`KubuSanDeviceInventory` instance — `kubectl -n kubusan-system get
kdevinv -o yaml` lists every whole disk per node (canonical device
id, size, owning volume group) and fleet-wide which nodes see each
disk and which see its PV; partially zoned LUNs reveal themselves in
the node counts. Nothing to create, nothing to grant, read-only.

On OpenShift **console 4.22 or newer** this inventory also drives a
console form: with the operator installed, Operators → KubuSAN →
**Create KubuSanStorage** lists the inventorised disks as checkboxes
(size, node counts, and a "has LVM data" warning that demands the
per-device `allowExistingContent` confirmation before the disk
becomes selectable).  Disks that already belong to a volume group are
not listed — the form creates fresh volume groups; onboarding an
existing one (keeping its data, see the storage-onboarding section
below) is the kubectl path documented here.  For a **new** volume
group the form also creates the two StorageClasses it needs
(`<resource-name>-linear` and `<resource-name>-thin`, both expandable;
un-tickable) — one StorageClass serves exactly one volume group and
cannot be edited later, and the Thin pool self-creates on first use.
VolumeSnapshotClasses are driver-wide (`kubusan.io`), so they work
for every volume group without per-VG creation.  The form is a proper
console dynamic plugin (webpack Module Federation — the registration
form console 4.22 requires), so on console versions below 4.22 and on
plain Kubernetes the stock YAML page is what you get; the kubectl
path below stays exactly as documented either way (see docs/5 "Console
plugin").

Then start with an empty device list
and let discovery report what the cluster sees:

```console
cat <<'EOF' | kubectl apply -f -
apiVersion: kubusan.io/v1alpha1
kind: KubuSanStorage
metadata:
  name: kubusan-vg
  namespace: kubusan-system   # the driver's namespace — kubusan-storage on the OpenShift overlay path
spec:
  vgName: kubusan-vg
  devices: []
EOF

# after at most a minute: what every node sees, per node and aggregated
kubectl -n kubusan-system get kubusanstorage kubusan-vg -o yaml
```

`status.candidateWWIDs` lists the devices **every** expected node can
see (empty while any node has not reported yet — the wizard never
suggests what one optimistic node saw alone). `status.nodes[]` is the
per-node view: device ids, whether the VG is visible, content found on
disks, probe errors. `status.devices` is the device-pool view: one
entry per device id, naming the volume group its PV belongs to and the
nodes that see that PV — check here that a LUN you plan to add is not
already a PV of another group (a foreign PV is refused by name at
step 3). `status.conditions` tell the coverage story with
names: a `Covered=False` message lists exactly which node is silent or
blind for which device. While `spec.devices` is empty, `Setup`
reports `NoDevicesDeclared` — nothing can be created or extended
until step 2 declares devices.

**2. Declare the devices** you want in the group (copy them from
`candidateWWIDs` — the ids are the cross-node join key, so what one
node reports is what every node matches):

```console
kubectl -n kubusan-system patch kubusanstorage kubusan-vg --type=merge \
  -p '{"spec":{"devices":[{"wwid":"36001405f2a..."}]}}'
```

`Covered` must go back to True: every node has to see every declared
device before anything may happen on any of them.

**3. Opt in, watch, done.** Until `enableSetup` is true the
controllers report `Setup=False/NotAuthorized` and act read-only.
Turning it on authorizes exactly three commands (`pvcreate`,
`vgcreate --shared --metadatasize 64M`, `vgextend`) run by a
deterministically elected node under the fresh coverage verdict:

```console
kubectl -n kubusan-system patch kubusanstorage kubusan-vg --type=merge \
  -p '{"spec":{"enableSetup":true}}'

kubectl -n kubusan-system get kubusanstorage kubusan-vg -w
```

Expect `Setup` to run through `Running` (the message names the
executor node) to `Completed`, and `Configured` to True when the VG
spans exactly the declared PV set. If a device carries a filesystem,
partition table, or foreign PV label, setup refuses it by name
(`Setup=False/BlockedContent`) — wiping it needs the per-device
`allowExistingContent: true` release value on top of `enableSetup`;
foreign PVs of *another* volume group are refused outright, the device
must leave that group first. A failed attempt keeps its error quoted
in the condition until the situation demonstrably improved.

**Growing the group later** is step 2 again: add another entry to
`spec.devices`, wait for `Covered=True`, and the elected node runs
`vgextend` — with `enableSetup` already true, no further step. Once
the group exists, `kubectl -n kubusan-system get kubusanstorage`
shows its `SIZE`, `FREE` and `USED%` columns, so the result is one
line, not a yaml dive (the same flow in the OpenShift web console is
in docs/5, "Working from the web console"). The
device list is grow-only and entries are immutable: removing an entry
never shrinks the VG, and a declared-then-forgotten PV would
misreport the group forever (the API schema keeps the list
consistent).

The lockspace start and the devices files on the *other* nodes need
nothing from you in either path — the node controllers do them per
node as described above, and a wizard-created VG is picked up the same
way.

## Step 3 — Create a StorageClass

Create a `StorageClass` that uses the KubuSAN CSI plugin and specifies
the name of the shared volume group that you previously created (here,
`kubusan-vg`):

```console
kubectl apply -f - <<EOF
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  annotations:
    cdi.kubevirt.io/clone-strategy: csi-clone
  name: kubusan-csi
provisioner: kubusan.io
parameters:
  lvmVolumeGroup: kubusan-vg
allowVolumeExpansion: true
EOF
```

Running the operator? Instead of (or in addition to) applying classes by
hand, you can declare them in the operator's `kubusan-storageclasses`
ConfigMap and let it own them — a deleted class is then re-created by
the next install or upgrade. See
[docs/5, Operator-managed storage classes](5-operator.md#operator-managed-storage-classes).

If you are setting the `mode` parameter to `Linear`, set the StorageClass
`cdi.kubevirt.io/clone-strategy` annotation to `copy` — and the
`cloneStrategy` of the StorageProfile patch below to `copy` too, since
CDI consults the profile for StorageClasses that have one.

If you are using OpenShift Virtualization, you must also patch the corresponding
`StorageProfile` as follows:

Running the operator? It maintains these profiles for you (issue
#570): every operand pass converges the `StorageProfile` of every
KubuSAN `StorageClass` to the four claim property sets the driver
serves, pinning the **first** set to `ReadWriteMany`/`Block` so VMs
and DataVolumes that omit `accessModes`/`volumeMode` default to the
shared-Block path, and preserving any additional administrator
entries behind the canonical four
([docs/5, CDI StorageProfiles](5-operator.md#cdi-storageprofiles-for-kubusan-storageclasses)).
The patch below stays the full explanation of what the profile does —
and the manual path for installs without the operator.

```console
kubectl patch storageprofile kubusan-csi --type=merge -p '{"spec": {"claimPropertySets": [{"accessModes": ["ReadWriteMany"], "volumeMode": "Block"}, {"accessModes": ["ReadWriteOnce"], "volumeMode": "Block"}, {"accessModes": ["ReadWriteOnce"], "volumeMode": "Filesystem"}], "cloneStrategy": "csi-clone"}}'
```

What the three `claimPropertySets` say — and why the order matters: a
DataVolume that specifies neither `accessModes` nor `volumeMode`
(many VM-disk flows omit both) receives the **first set whole**: here a
`Block` volume with `ReadWriteMany` — the virtualization default, the
multi-node shared-Block data path live migration needs
([docs/12](12-storage-modes.md)). The modes inside one list are *not*
alternatives — Kubernetes reads a claim's access-mode list as "the
volume must support all of these", and CDI's defaulting copies
`claimPropertySets[0].AccessModes` verbatim
(`pkg/controller/datavolume/util.go`). The second set exists so an
explicit `Block` + `ReadWriteOnce` claim (the VM wizard's new-disk
default) still matches — with only an RWX set CDI would reject it. A
bare PVC cannot omit `accessModes` at all: the API rejects it ("at
least 1 access mode is required"); StorageProfile defaulting is a
DataVolume/CDI feature, not a PVC feature. The Filesystem set stays
`ReadWriteOnce`-only on purpose: shared Filesystem volumes are not
supported yet and the driver refuses them at creation, naming the
reason.

**Optional: make it the default.** Two independent settings:

*For virtualization only* — DataVolumes that omit a `storageClassName`
(VM boot disks, imported or cloned images) resolve to `kubusan-csi`
even while another StorageClass owns the cluster default; CDI applies
this preference to virtualization content only:

```console
kubectl patch storageclass kubusan-csi -p '{"metadata":{"annotations":{"storageclass.kubevirt.io/is-default-virt-class":"true"}}}'
```

*Cluster-wide* — every claim that omits a `storageClassName`, ordinary
workloads included:

```console
kubectl patch storageclass kubusan-csi -p '{"metadata":{"annotations":{"storageclass.kubernetes.io/is-default-class":"true"}}}'
```

The second is the bigger decision: every bare PVC in every namespace
then lands on KubuSAN — including `Filesystem` claims, which this
driver serves single-node only. Both annotations combine freely, and
each is reverted by setting it to `"false"`. If several classes carry
the cluster-wide annotation Kubernetes keeps them all and picks the
newest, so demote the previous default explicitly.

## Step 4 — First volume

Now you can create volumes and snapshots like so:

```console
kubectl apply -f - <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: my-pvc
spec:
  storageClassName: kubusan-csi
  volumeMode: Block
  resources:
    requests:
      storage: 100Gi
  accessModes:
    - ReadWriteOnce
---
apiVersion: snapshot.storage.k8s.io/v1
kind: VolumeSnapshot
metadata:
  name: my-snapshot
spec:
  volumeSnapshotClassName: kubusan.io
  source:
    persistentVolumeClaimName: my-pvc
EOF
```

Watch the claim bind — provisioning runs immediately (`Immediate`
binding, no waiting pod involved):

```console
kubectl get pvc my-pvc        # STATUS Bound within a few seconds
kubectl get volumes.kubusan.io -n kubusan-system   # the driver's own record, one per volume; -n kubusan-storage on the OpenShift overlay path
```

On one of the storage nodes, `lvs` (with the driver's `--devicesfile`
and `use_lvmlockd` settings, see Step 2) shows the new thin LV — and
its thin pool, which the driver creates on the VG's first volume.

If the claim stays `Pending`, `kubectl describe pvc` shows the driver's
event; `LockspaceStartFailed` events on the volume's `ThinPoolLv` name
what blocks it (Step 2's lockspace notes), and the preflight (Step 5)
shows which node is missing VG state.

## Step 5 (optional) — Verify every node: the storage preflight

The steps above must have happened on **every** node, identically — a
node that missed one (a LUN that is zoned to only some hosts, a LUN
whose `pvresize` never ran) stays healthy-looking until the first
volume lands on it.  One read-only command checks exactly that on every
node:

Run it **after** Steps 3 and 4 above: the per-node
state it inspects — the VG's LVM device file, a started lockspace — is
maintained by the driver only for VGs that its objects reference, so on
a brand-new VG every node but the VG's creator legitimately fails.

The preflight objects land in the namespace you **name at apply
time** — pass `-n` with the driver's own namespace: `kubusan-system`
on the operator and plain-kustomize paths, `kubusan-storage` on the
OpenShift overlay. The manifests deliberately carry no
`metadata.namespace` (issue #328), so without `-n` your `oc`/`kubectl`
context would decide — `kubusan-catalog` after Step 1B, `default`,
anywhere — which is exactly what the explicit `-n` rules out. The
namespace itself is **not created here** — it is the driver's own, put
there by Step 1; applying into a namespace that does not exist fails
with a named NotFound.

On OpenShift, give the admission grant **first**. The pods run under
their own `storage-preflight` service account (shipped by the
kustomization) and without the grant every pod creation is rejected —
the DaemonSet sits at `READY 0` with `FailedCreate` SCC events, and
undoing an apply you have to redo is avoidable work. The grant targets
the same namespace as the apply (below: `NS` — set it to
`kubusan-storage` on the OpenShift overlay path):

```console
NS=kubusan-system
oc adm policy add-scc-to-user privileged -z storage-preflight -n "$NS"
kubectl -n "$NS" apply -k deploy/kubernetes/preflight   # edit --vg first
KUBUSAN_PREFLIGHT_NS="$NS" tests/preflight/preflight.sh collect
```

`preflight.sh` waits until every node the DaemonSet plans has completed
a pass, collects the reports, and prints a QUORUM table — one row per
shared-LUN WWID and per requested volume group, one column per planned
node — so a half-configured node is named, not guessed at:

```
resource                   agent1      agent2      server
vg-visible kubusan-vg              yes         yes          no
wwid 6001405f30000001         yes         yes          no
FAIL: node server does NOT see vg-visible kubusan-vg
FAIL: node server: devices-file-missing:kubusan-vg
```

The table ends in a `PREFLIGHT PASSED` or `PREFLIGHT FAILED` verdict,
and `preflight.sh` exits `0` for the first, `1` for the second — every
finding is also spelled out as a `FAIL:` line, so nothing passes by
silence.

The raw per-node reports land in `./preflight-report-<date-and-time>/`
under your current directory (override with `KUBUSAN_PREFLIGHT_OUT`):
per reporting node a `<node>.txt` — the pod's human summary, printed
per node like this —

```
preflight node=server ok
  devices: 1 disk(s)
  vgs visible without devices file: 1
  vg kubusan-vg: visible=true devices-file=/etc/lvm/devices/kubusan-vg shared=true lockspace=started free=21470642176/21470642176 pools=0
```

and a `<node>.json` — the machine-readable report, exactly one JSON
line (broken across lines here for readability):

```json
{"node":"server","generatedAt":"2026-12-02T10:00:00Z","ok":true,
 "devices":[{"name":"sda","wwn":"0x6001405f30000001",
             "canonical":"6001405f30000001","sizeBytes":21474836480}],
 "volumeGroups":[{"name":"kubusan-vg","visible":true,"shared":true,
   "lockType":"sanlock","lockSpace":"started",
   "devicesFile":"/etc/lvm/devices/kubusan-vg",
   "pvs":[{"device":"/dev/sda","idType":"sys_wwid",
           "id":"naa.6001405f30000001",
           "canonical":"6001405f30000001"}],"thinPools":[]}]}
```

Each problem the pod found on its node is a `problems` entry in that
JSON and a `FAIL:` line in the table (`devices-file-missing:kubusan-vg`,
`vg-not-visible:kubusan-vg`, `vg-lockspace-not-started:kubusan-vg`,
`vg-missing-pvs:kubusan-vg:1`, …); a plain (non-`--shared`) volume
group, as labs run, is a warning, not a failure. A node whose log
carried no JSON line at all keeps its raw log in the `.txt`, produces
no `.json`, and is named by a `FAIL:` line.

When done, delete the preflight objects first
(`kubectl -n "$NS" delete -k deploy/kubernetes/preflight`) and remove
the grant afterwards (same `-n "$NS"`) with `remove-scc-from-user` —
revoking it while the DaemonSet still lives makes rescheduled pods fail
until it is gone. That `delete -k` removes exactly the preflight's own
ServiceAccount and DaemonSet; the namespace and everything else in it
survive, because the kustomization deliberately carries no Namespace
object (until 2026-12-08 it did, and `delete -k` then tore down the
whole driver namespace along with the diagnostic — don't reintroduce
it). The dedicated service account (rather than granting the
namespace's `default` one) keeps the privileged grant scoped to the
preflight pods themselves (issue #204).

## Acceptance: monitoring and isolation

Two results of the install deserve an explicit acceptance check
before production traffic lands: the NBD containment policy
(isolation) and the metrics surface (monitoring).  This section is
the canonical step-by-step for both; the background stays where it
lives — [SECURITY.md](../SECURITY.md) ("Known exposure") for what the
policy does and does not close, [docs/5, Metrics](5-operator.md#metrics)
for the metric list, the scrape wiring and the recording rules — and
is linked, not repeated here.  As elsewhere, `<driver-namespace>` is
your path's namespace from Step 1: `kubusan-system` or
`kubusan-storage` on the OpenShift overlay.

**Isolation — the NBD containment policy (both paths).**
`kubusan-nbd-restrict` ships with the base install, and the operand
reconciler maintains it on operator installs.

1. Confirm it exists:

   ```console
   kubectl -n <driver-namespace> get networkpolicy kubusan-nbd-restrict
   ```

2. Verify enforcement on *your* CNI with the two checks documented at
   the top of
   [`deploy/kubernetes/csi/nbd-restrict.yaml`](../deploy/kubernetes/csi/nbd-restrict.yaml):
   exercise a thin volume from a second node (I/O must flow exactly as
   before), then confirm a pod elsewhere cannot reach a manager pod's
   port 10809 (`BLOCKED`, not `EXPOSED`).

3. If your CNI enforces cross-node host traffic without the
   host-network namespace selector, the default denies the data path —
   apply the additive relaxation companion
   [`deploy/kubernetes/csi/nbd-allow.yaml`](../deploy/kubernetes/csi/nbd-allow.yaml)
   with your node subnets.  What no policy closes — plaintext,
   unauthenticated traffic while the `KUBUSAN_NBD_TLS` gate is still
   off, node-source-address traffic, non-enforcing
   CNIs — is the honest list in SECURITY.md, "Known exposure".

**Monitoring — OpenShift (both paths).** The scrape wiring is
automatic: the operand reconciler that both paths deploy creates the
metrics Services, the ServiceMonitor and the recording-rule
PrometheusRule (deferring the `monitoring.coreos.com` kinds until the
API exists), grants the `kubusan-metrics-scrape` Role to the platform
Prometheus, and labels the driver namespace
`openshift.io/cluster-monitoring=true` (docs/5, "Metrics").
Acceptance is then one query in the console's Observe → Metrics
browser — series must appear within a scrape interval after Step 4's
first volume:

```promql
max by (node) (kubusan:node_disk_max_percent_busy)
```

If they stay empty, the containment policy may be gating the scrape
(docs/5, "Metrics", issue #320 — same relaxation companion as above).

**Monitoring — plain Kubernetes.** The monitoring API is optional
there, so the wiring is one deliberately separate overlay:

```console
kubectl apply -k deploy/kubernetes/metrics
```

then bind *your* Prometheus service account to the
`kubusan-metrics-scrape` Role in the driver namespace — recipe and
recording-rule table in docs/5, "Metrics".

**Console dashboard (OpenShift, optional).**
Operator (OLM) installs deliver the dashboard by themselves: the
cluster controller manager's console dashboard enabler creates and
maintains the `kubusan-dashboards` ConfigMap in
`openshift-config-managed` (issue #495), so Observe → Dashboards
shows the KubuSAN panels without any manual step (the kustomize path
runs the same manager and converges the same way).  The manual apply
stays documented as the idempotent equivalent - the same object, and
the enabler converges on exactly these bytes:
`kubectl apply -f deploy/kubernetes/metrics/dashboard.yaml` puts the
stock VG/iostat/LUN dashboard into Observe → Dashboards; the schema
constraints are in docs/5, "Metrics" ("Console dashboard").  The two
volume-group panels query the `kubusan_storage_vg_*` gauges, exported
per KubuSanStorage resource: they stay empty until at least one
storage onboarding exists - a volume group used purely through its
StorageClass deliberately produces no series there, while the
inventory panels keep listing its disks.

## What the driver and operator set up by themselves

Everything in this list is automatic on **both** installation paths;
nothing here is a host configuration task any more.

* **Lock stack as a dedicated DaemonSet.** A separate `kubusan-lockd`
  DaemonSet (one pod per node, alongside the `node-controller-manager`
  pods) runs the `lockd` container — the `lvmlockd` flavour of the
  kubusan binary, `internal/lockd` — which supervises `sanlock` and
  `lvmlockd` as one unit and publishes their sockets at the host paths
  `/run/lvm/lvmlockd.socket` and `/run/sanlock/sanlock.sock` — exactly
  where the host's own `lvm` binaries look for them. RHCOS and standard
  hosts therefore need only `lvm2` (which RHCOS ships); the
  `lvm2-lockd` and `sanlock` packages are *not* needed on the host at
  all. If a node already runs a live `lvmlockd` (an admin preference,
  or other workloads sharing the VGs natively), the lock pod stands by
  instead of fighting it and takes over automatically when that daemon
  goes away. The lifecycle semantics — sanlock lease re-take after a
  lock-pod restart, the deliberate `OnDelete` update strategy, and the
  node-by-node rollout — are canonical in
  [docs/2-architecture.md](2-architecture.md#distributed-locking);
  for a kustomize install (no reconciler rolling the pods) the manual
  per-pod procedure is in docs/5's Upgrading notes
  ([5-operator.md](5-operator.md#upgrading)).
* **Kernel modules.** `nbd` and `dm-thin-pool` are `modprobe`d on
  demand in the host's mount namespace, verified, with a
  `KernelModuleLoadFailed` Warning event when that fails.
* **Per-node `host_id`.** Sanlock identifies each host of a shared VG
  by a numeric `host_id` (1..2000) that must be unique among all hosts
  touching the VG and survive reboots — two hosts sharing one id
  corrupt each other's locking. The node controller reserves one id per
  node in the `kubusan-host-ids` ConfigMap in the driver's namespace
  (lowest free id, created on demand, optimistic concurrency so two
  nodes booting at the same instant can never claim the same id) and
  writes the node's `/etc/lvm/lvmlocal.conf` from it. Two consequences
  to know about: entries of deleted nodes are **kept** on purpose (a
  sanlock identity stays recorded on the shared disk even while its
  host is down; reusing that host_id for a new machine can stale-lock
  against the old one), and `lvmlocal.conf` is KubuSAN-owned — to fix a
  node's id, pre-fill the ConfigMap with a `node-name: id` entry before
  that node's controller first runs; never manage the file itself (the
  controller replaces foreign content, logging what it replaced).
  If a node reports that sanlock "still holds stale registrations"
  (`Setup=False`, storage eligibility refused), the reserved id and
  the on-disk lockspace registration disagree — two different
  situations hide behind that one message, and only one of them
  reacts to a restart. Compare the two sources first:

  ```console
  # what the lockspaces on the shared disk actually hold, per node:
  oc -n kubusan-system exec ds/kubusan-lockd -c lockd -- lvmlockctl --info
  oc -n kubusan-system get configmap kubusan-host-ids -o yaml
  ```

  - *Daemon still running an OLD id* (a re-key or node rename
    happened): restart the pair on that node — delete its
    `kubusan-lockd` pod, the supervisor re-takes the leases.
  - *ConfigMap was re-created* (namespace torn down and reinstalled,
    so a fresh reservation lottery dealt different numbers than the
    registrations on the shared disk): restarting changes nothing —
    the per-host registration is pinned on disk, and `lvmlocal.conf`'s
    `host_id` is consulted only at first registration. The remedy is
    to **align the ConfigMap to the on-disk ids** (`oc -n kubusan-system
    edit configmap kubusan-host-ids`, set `node-name: <the number from
    lvmlockctl --info>`); eligibility returns within one probe cycle.
    That is safe and sticky by design: `reserveHostID` accepts an
    existing valid entry instead of re-drawing, and `lvmlocal.conf` is
    rewritten from the ConfigMap next pass (verified twice on the
    ocp4bm lab during the v0.22.x rounds, hosts recovered within one
    cycle).
  - Keep the ConfigMap with the VG's metadata: deleting it while a
    sanlock-locked VG keeps its registrations re-rolls exactly this
    lottery.
* **LVM options.** Every LVM command the driver runs — in its
  containers and on the host via `nsenter` — carries the shared-VG
  tuning inline via `--config` (including `use_lvmlockd = 1`). The
  host's `/etc/lvm/lvm.conf` is never touched.
* **Lockspace at boot.** `vgchange --lock-start` per shared VG on every
  node start, re-verified every pass (see the volume-group section).
* **Devices file.** `vgimportdevices` for VGs created without one
  (see above).
* **Stale lockspaces on re-used LUNs.** If a LUN previously held a
  shared VG of an earlier cluster/install, its ghost lockspace can
  poison lvmlockd's *global* lock the moment setup wipes the old VG
  header: afterwards every `pvcreate`/`vgcreate`/`vgextend` answers
  `Global lock failed: error -218` and no retry heals it (upstream
  pattern RH#1271299/#1271291; issue #491). The setup executor sweeps
  and clears such ghosts itself - before the first verb, and again
  whenever a verb hits the `-218` class: a registered VG is cleared
  (`lvmlockctl --kill --force`, stale `/etc/lvm/devices/<vg>` removed,
  leftover `<vg>-lvmlock` dm device removed) only when its metadata
  reads definitively not-found on that node **and** no fresh node
  report in the CR status still sees it - a lock any live node holds
  is never touched (Warning event `StaleLockspaceRefused` instead).
  Normal event `StaleLockspaceCleared` names each cleared ghost,
  `StaleLockspaceClearFailed` a failing cure, and if the daemon is
  still poisoned after the sweep the executor restarts the
  *KubuSAN-managed* lock stack once (`StaleLockspaceLockStackRestarted`,
  host-managed daemons are only reported); the failed action then
  carries the full manual cure (`lvmlockctl --kill --force <vg>`,
  `rm /etc/lvm/devices/<vg>`, `dmsetup remove <vg>-lvmlock`, restart
  the `kubusan-lockd` pod) in `status.setupError` and retries on the
  next pass. Inspect what the daemon knows with `oc -n kubusan-system
  exec ds/kubusan-lockd -c lockd -- lvmlockctl --info`. The lease
  keeper likewise stops re-locking a ghost - a devices file whose VG
  answers "not found" five times in a row is dropped from the walk
  with one logged Warning naming it, instead of refreshing the dead
  lease forever.
* **Privileged namespace, SCC grants, missing operands.** The
  operand reconciler lives in the `cluster-controller-manager` that
  **both** paths deploy (it is registered unconditionally,
  `internal/manager/manager.go`) and does not depend on OLM: each
  pass it patches the install namespace's privileged PSA labels
  *before* any privileged workload exists (the namespace itself needs
  no labels in advance), grants the privileged SCC on OpenShift to
  the two node service accounts, and creates operand objects
  (`CSIDriver`, `VolumeSnapshotClass`, view ClusterRole, node
  DaemonSets) that are missing. What differs between the paths: only
  objects under operator management carry the `kubusan.io/managed=true`
  marker and are kept continuously converged; a kustomize apply
  supplies its own unmarked objects and the reconciler fills gaps
  around them (adoption matrix and ordering in
  [docs/5-operator.md](5-operator.md)).

## What stays manual — the honest list

No operator, no amount of automation, removes these; they are listed
per path:

1. **Present the LUN(s) multiply-reachable to every node** (SAN
   zoning, multipath) — you own the storage; the driver deliberately
   does not touch host storage plumbing beyond what is listed above.
   After growing a LUN, `pvresize` on the nodes.
2. **Create the shared VG once:** `sudo lvm vgcreate --config 'global {
   use_lvmlockd = 1 }' --shared <vg> <pv...>` (exact command with the
   recommended sizing above). This stays an explicit administrative
   action — an accidental `--shared` VG against the wrong disks is
   exactly what a driver must not be able to do by itself. A wizard is
   planned ([issue #131](https://github.com/kubusan-csi/kubusan/issues/131)).
3. **Only on clusters that forbid privileged Pods cluster-wide:** if the
   cluster's Pod-security admission is configured to enforce
   baseline/restricted **by default** on unlabeled namespaces — strictly
   enough to reject even the operator's own (restricted) pod — the
   namespace must be labeled privileged before the Subscription, or the
   operator can never start to patch it. That is a deliberate cluster
   policy, and the operator will not (cannot) overrule it; everywhere
   else — stock OpenShift, stock Kubernetes — a plain namespace is
   enough (Step 1A above).
4. **Getting a release newer than the OperatorHub catalog ships** (and
   every disconnected cluster): serve the bundle through your own
   CatalogSource — Step 1B above.
5. **Watchdog fencing is deliberately off.** The lock pod runs sanlock
   with `-w 0` (no wdmd, no `/dev/watchdog`), matching what earlier
   documentation ran with `use_watchdog = 0`. Consequence, stated
   honestly: a partitioned or wedged node is *not* hard-fenced; if it
   keeps stale leases, lvmlockd/sanlock lease timeouts are the only
   safety net. Enabling watchdog or external fencing interacts with
   host reset policy and is tracked as future work. If your operational
   requirements include fencing, evaluate this gap before production.

## Storage classes and claims

When creating your StorageClass objects, KubuSAN understands the
following parameters:
- lvmVolumeGroup: Mandatory, must be the name of an LVM Volume Group
  already visible to all nodes in the cluster.  (In the future, we
  plan to add a way to inform KubuSAN about topological constraints,
  such as a volume group visible to only a subset of the cluster)
- mode: Optional. At present, this defaults to "Thin". Specifies the
  mode to use for each volume created by this storage class, can be:
  (full comparison of the two modes: [docs/12-storage-modes.md](12-storage-modes.md))
  - "Thin": Volumes are backed by a thin pool LV, and can be sparse
    (unused portions of the volume do not consume storage from the
    VG).  Snapshots, cloning, and online resize are quick, however,
    only one node at a time has efficient access to the volume.  While
    it is possible to have shared access to the volume across nodes,
    such access works best if the window of time where more than one
    node is accessing the volume is short-lived (this is tuned for how
    KubeVirt does live-migration of storage between nodes).  Snapshots,
    cloning and online resize are supported in this mode, for both
    `Block` and `Filesystem` volumes.
  - "Linear": Volumes are fully allocated by a linear LV, and can be
    shared across multiple nodes with no overhead.  It is not
    possible to take snapshots of these volumes, and therefore not
    possible to clone from; and volume expansion is only possible
    offline.
- wipePolicy: Optional, can be 'Full' (default) or 'UnsafeFast'.  This
  parameter controls whether KubuSAN will guarantee that a new empty
  Linear volume, as well as any new bytes added when extending that
  volume, will already be wiped, or whether it is permitted to leave
  the prior contents of the volume group visible.  Setting this
  parameter to 'UnsafeFast' should only be done in a cluster where
  there are no security risks from a prior use of the storage being made
  visible to the new use.  Other modes may be added in the future.
  For Thin volumes and filesystem, new contents always read as zero
  without speed penalty, and regardless of the setting of this parameter.
- csi.storage.k8s.io/fstype: Optional, supported values are "ext4"
  (default) and "xfs".  This is a standard CSI-provisioner parameter:
  the provisioner sidecar records it on the PersistentVolume and
  kubelet passes it to the driver, which formats Filesystem volumes
  accordingly and grows them online with `resize2fs` / `xfs_growfs`.
  Note that `mkfs.xfs` refuses to format devices smaller than 300 MB,
  so Filesystem claims against an xfs StorageClass should request at
  least 300Mi.  An example class (also shipped as
  `deploy/kubernetes/examples/storage-class-xfs.yaml`):

```yaml
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: kubusan-csi-xfs
provisioner: kubusan.io
parameters:
  lvmVolumeGroup: kubusan-vg
  csi.storage.k8s.io/fstype: xfs
allowVolumeExpansion: true
```

You can have several KubuSAN `StorageClass`es on the same cluster that
are backed by different shared volume groups, or even multiple classes
that target the same volume group but differ in the other parameters
affecting volume creation.  If you use more than one StorageClass, you
may want to [set the default
StorageClass](https://kubernetes.io/docs/tasks/administer-cluster/change-default-storage-class/)
for use by Persistent Volume Claims that don't explicitly request a
storageclass.

Linear volumes are inherently limited by the size of the volume group,
but Thin volumes can be overcommitted.  You may wish to set up
[resource
quotas](https://kubernetes.io/docs/concepts/policy/resource-quotas/#viewing-and-setting-quotas)
on your cluster to ensure that persistent volume claims do not request
unreasonably large amounts of storage.

The following matrix documents setups that KubuSAN supports or plans to
support in a future release.  It is the install-guide view of the
canonical Thin/Linear capability matrix in [docs/12, Mode matrix](12-storage-modes.md#mode-matrix)
— the matrix the test catalog is written against; when a cell here and
there disagree, docs/12 wins and this table should be corrected.  A
release-time gate enforces exactly that: `release.sh` (issue #566)
machine-checks the overlapping cells of the two tables and refuses a
cut while they contradict — and while the docs/12 record stamp lags
the release line behind acceptance evidence.

| Description         | RWO  | RWX  | ROX     | Online Expand  | Offline Expand | Snapshots/Clonable | Creation by Contents    |
| :------------------ | :--- | :--- | :------ | :------ | :------ | :--------- | :---------- |
| LinearLV Block      | Yes  | Yes  | Yes (per-node, since v0.17.0-beta) | No      | Yes     | No         | Yes         |
| LinearLV Filesystem | Yes  | No   | Yes (per-node, since v0.17.0-beta) | No      | Yes     | No         | Planned     |
| ThinLV Block        | Yes  | Yes  | Yes (per-node, since v0.17.0-beta) | Yes     | Yes     | Yes        | Yes         |
| ThinLV Filesystem   | Yes  | No   | Yes (per-node, since v0.17.0-beta) | Yes (ext4/xfs) | Yes (ext4/xfs, completes on next mount) | Yes        | Yes         |

There are two parts to volume cloning: Clonable represents whether a
volume can serve as the source of another volume at creation time,
while Creation by Contents represents whether a volume can be created
by specifying contents from a snapshot or a clonable volume.

## Read-only mounts

A publish with the CSI `readonly` flag is honoured, never silently
downgraded to writable: Filesystem volumes are bind-mounted read-only,
and Block volumes are published on a device set read-only at the kernel
level, so writes fail with `EROFS` on that node.  If the read-only
mechanism fails, the publish fails.  Block semantics: once a Block
volume has been published read-only on a node it stays read-only until
detach (a takeover rebuilds the local device, and later publishes
re-enforce); the flag is deliberately not cleared for a later writable
publish, so mixed RW + ROX consumers of one Block volume on the same
node are not supported.  Enforcement is per consuming node on that
node's device - remote NBD consumers of an RWX volume are unaffected
(out of scope).

The flag belongs to the device, not to its device-mapper table, so
reloading a table resets it - and the driver reloads tables to converge
an attached volume's size and to rebuild a device after a crash or an
activation hand-off.  The node controller therefore re-applies and
verifies read-only after every such reload of a volume whose access
modes declare read-only (issue #300), in the same pass that reloaded
the tables and before the node reports the volume attached - which is
what kubelet's staging waits for.  The one window the kernel cannot
close belongs to a consumer that already holds the device open: writes
it issues between the reload and the re-enforcement are accepted.  If
re-enforcement fails, the node raises a `ReadOnlyEnforceFailed` warning
event on the Volume and retries every pass rather than reporting the
volume attached, so a read-only volume that is not actually read-only is
always visible, never silently writable.

## Snapshots of Filesystem volumes

A `VolumeSnapshot` of a Filesystem-mode thin volume is captured at the
LVM layer, exactly like a Block-mode one: the snapshot covers the whole
logical volume, so the file system travels with its data and comes back
intact on any restore.

Taken while writes are in flight, such a snapshot is
**crash-consistent**: after a restore the file system recovers the way
it would after an unclean shutdown (ext4 replays its journal, xfs
likewise).  This is the consistency level you get when snapshotting a
running VM without guest-agent support — safe for the file system
itself, but not application-consistent.

For a quieter moment, opt in with a `VolumeSnapshotClass` parameter and
snapshot through that class. Quiescing is a **beta** feature — the
window works as documented below, but it has seen far less production
time than the crash-consistent default; when in doubt, take the
default and treat quiescing as an upgrade, not a baseline:

```yaml
apiVersion: snapshot.storage.k8s.io/v1
kind: VolumeSnapshotClass
metadata:
  name: kubusan-io-quiesced
driver: kubusan.io
deletionPolicy: Delete
parameters:
  kubusan.io/quiesce: "true"
```

The driver then freezes the volume's file system on the node that
mounts it, takes the LVM snapshot inside that window, and thaws again.
Today a Filesystem volume is mounted by exactly one node — the
multi-node MOUNT capability is rejected already at NodeStage, and
since v0.16.1 a single-node (RWO) volume is additionally enforced
across nodes there — so the single mounting node of an RWO volume is
all quiescing needs to
cover; the freeze protocol itself already addresses *every* node
mounting the volume, so it extends to shared Filesystem RWX without a
change the day that mode lands.  Writes during the freeze
block briefly instead of failing — the same mechanism as `fsfreeze`,
built into the driver; nothing extra to deploy.  The freeze and thaw
appear as `KubusanFreezeRequested`, `KubusanFrozen` and `KubusanThawed`
events on the volume's `Volume` object.

What quiescing guarantees — and what it does not:

- The node mounting the volume flushes its cached data to storage
  and nothing new lands on the volume while the snapshot is taken, so
  the snapshot is a coherent image of the file system as its writers
  saw it.
- It is *file-system* consistency, not application atomicity: a
  program that commits several related changes may have flushed one
  before the freeze while holding another in its own buffers.  For
  application-consistent snapshots, combine quiescing with
  application-level pausing.
- A VM guest layers its own caches on top of the volume: the freeze
  covers what the host sees, not what the guest has buffered.  KubeVirt
  VMs with qemu-guest-agent installed should keep using the guest's
  own quiescing (`virt-freeze`, or KubeVirt's snapshot mechanisms);
  combining both gives the deepest consistency.
- The freeze is bounded: when the 30-second deadline passes, every
  mounting node unfreezes its mount on its own — whether or not it ever
  confirmed the freeze, and even if the controller or the API server
  never comes back.  The capture's completion is re-verified against
  that window: the controller publishes the snapshot only while the
  window it captured under is provably still open, and a completion
  that arrives past the deadline — or after the window was aborted
  mid-capture — is withdrawn rather than delivered, so no snapshot is
  ever announced as taken under freeze after the thaw.  A node that
  reports it cannot freeze aborts the attempt at once; either way a
  `KubusanFreezeTimeout` event appears on the volume, and the snapshot
  is retried automatically with a fresh window (repeated failures back
  off from 10 s to a minute between attempts).  A partitioned node can
  delay a snapshot, but never freeze anything indefinitely *inside a
  mount the driver owns* — the one documented state no watchdog can
  reach is a freeze an outsider applied *and* unmounted by hand (see
  Freeze ownership).  In the happy path the freeze lasts only
  seconds — creating an LVM snapshot
  is instantaneous even on a busy volume.
- A frozen file system cannot serve writes *or* an unmount, so
  deleting a pod on the mounting node while the volume is frozen makes
  that pod's teardown wait for the thaw — bounded by the 30-second
  auto-thaw deadline, worst case.
- Quiescing applies to Filesystem volumes only: a snapshot of a
  Block-mode PVC through a quiescing class is rejected with a clear
  error, because there is no file system for the driver to freeze —
  the consumer of a raw block volume must quiesce itself.

**Freeze ownership.**  KubuSAN assumes it is the only freeze agent on
the file systems it mounts.  Its watchdog reverts *any* freeze of its
mounts when a window ends - a thaw that finds nothing frozen is a
harmless no-op, and that blindness is exactly what makes "never frozen
indefinitely" hold across crashes and partitions.  The flip side: an
external freeze of a KubuSAN mount - e.g. a backup hook running
`fsfreeze` - is undone by these thaw paths and is not supported.
Coexisting with other freezers needs a persisted "we froze it" marker;
tracked as future work.  One kernel caveat behind the thaw-before-unmount
rule (measured on 6.19): unmounting a frozen file system *succeeds* but
pins its block device until something thaws it, so the driver never
unmounts without thawing first. A device that leaves the cluster still
carrying somebody else's freeze is beyond every watchdog: whatever the
driver's detach path manages there in a given release, an outsider
that freezes *and unmounts* by hand must plan for a manual
`fsfreeze -u` — at that point no mount and no memory of the freeze is
left for anyone else to act on.

Restores must match what the snapshot captured: filesystem snapshots
restore into Filesystem-mode claims (the captured file system is mounted
as-is - volumes are only formatted when they are blank - and is grown
onto a larger claim on first mount), block snapshots into Block-mode
claims.  When both the snapshot and the restore name a file system
type, they must be the same.  The driver records what a snapshot
captured in the internal `Snapshot` object's `spec.filesystem`.

## Tuning

A few operational knobs are environment variables on the driver
workloads.  All of them have safe defaults and are meant to be left
alone unless the architecture notes in
[docs/2-architecture.md](2-architecture.md) tell you otherwise; an
invalid value is logged at startup and the default is kept.

Every knob in the table that has a `spec.tuning` counterpart is also
reachable through the storage onboarding wizard: the `KubuSanStorage`
CR's `spec.tuning` section (and the wizard's *Advanced (tuning)* form,
which pre-fills each field with the default shown here and only writes
deviations) is the primary configuration path.  Knobs consumed by
operator-managed workloads travel as the environment variable below -
the operator injects it into the workload that reads it, and on those
workloads the tuning pass owns exactly these variable names, so set
the value on the CR, not on the DaemonSet; plain-manifest installs
keep the variables as the direct path.  The two pure-admission terms
are the exception: `spec.tuning.reserveFloorGB` and
`spec.tuning.reservePct` never travel as environment at all - the
CreateVolume admission reads them straight from the CR whose volume
group it is, with the table's variables as the fallback for installs
without wizard CRs.  `spec.tuning.reserveFloorGB`,
`spec.tuning.reservePct` and `spec.tuning.forecastWindow` joined that
surface with issue
[#663](https://github.com/kubusan-csi/kubusan/issues/663).

| Variable | Default | Workload | Meaning |
|---|---|---|---|
| `KUBUSAN_AUTOEXTEND_INTERVAL` | `30s` (Go duration) | `node-controller-manager` | How often each node re-probes thin-pool usage (data and metadata counters). |
| `KUBUSAN_AUTOEXTEND_THRESHOLD` | `95.0` (percent) | `node-controller-manager` | Usage percentage at which a thin pool is grown. |
| `KUBUSAN_AUTOEXTEND_PERCENT` | `20.0` (percent) | `node-controller-manager` | Geometric growth step per pass, capped by the free space in the volume group. |
| `KUBUSAN_AUTOEXTEND_RESERVE_BYTES` | unset (off) | `node-controller-manager` | Minimum headroom the pool's data LV keeps after an extension: the target becomes max(current × (1 + percent), used + reserve), still capped by the volume group's free space (issue #641). |
| `KUBUSAN_RESERVE_FLOOR_GB` | `10` (GiB, float ok) | `csi-controller-plugin` | Absolute floor of the CreateVolume capacity admission: refuse a new volume when the volume group's reported free space minus the grant would fall below this (issue #641). `0` reserves nothing (grants still must fit). Fails open when no node reports the group. CR surface: `spec.tuning.reserveFloorGB` — with a wizard CR present this variable is only the fallback, the admission reads the CR field (issue #663). |
| `KUBUSAN_RESERVE_PCT` | unset | `csi-controller-plugin` | Percent term of the same admission floor (percent of the volume group); the max of floor and percent wins. CR surface: `spec.tuning.reservePct` (fallback only where a wizard CR declares it, issue #663). |
| `KUBUSAN_FORECAST_WINDOW` | unset (off) | `csi-controller-plugin` (admission) and `node-controller-manager` (auto-extend) | Rate term of the reserve formula (issue #652): keep `observed_write_rate x window` free and extend thin pools whose projected time-to-full falls inside the window. Go duration; `30m` is the fire-demo-inspired recommendation (#641 walked its cliff in minutes), `0`/unset disables (shipped default). Rate unknown (restart, idle, no reporter) counts as 0 — the term fails open. CR surface: `spec.tuning.forecastWindow` (issue #663). |
| `KUBUSAN_AUTOEXTEND_DISABLED` | unset | `node-controller-manager` | `true`/`1`/`yes`/`on` turns in-driver auto-extension off (for hosts where `dmeventd` runs the LVM policy itself). |
| `KUBUSAN_HOST_CMD_TIMEOUT` | `300` (whole seconds) | all workloads running LVM commands | Hard bound on every host command — one hung `lvs` must not wedge a volume's reconciles forever. `0` removes the bound; commands that legitimately run for hours (large `dd` clone population, `blkdiscard`) are exempt. |
| `KUBUSAN_DEV_LOGS` | unset | all workloads | `true` selects development-mode logging (stack traces on warnings); intended for debugging, not for production. |
| `KUBUSAN_KUBELET_ROOT_DIR` | `/var/lib/kubelet` | `csi-node-plugin` | The kubelet root that every path a node request carries — staging and publish targets, the stats volume path, the staging path of an expansion — must stay inside. Shipped clusters never need it: kubelet keeps its volume paths under this root on Kubernetes and OpenShift alike. Set it only for a kubelet started with a relocated `--root-dir`; a rejected request names the root, so a typo is visible in the kubelet log. |

The node plugin checks every request path against that root before it
mounts, unmounts or removes anything, and it serves its gRPC interface
on a socket created 0700 inside a 0750 directory — only the plugin's own
user and (as root) kubelet can drive it, so a process that reaches the
path cannot issue mounts through the privileged plugin
([issue #302](https://github.com/kubusan-csi/kubusan/issues/302)).

Auto-extension is a safety valve, not a capacity mechanism: without
snapshots a pool can never outrun its volumes, and the realistic
trigger is rewriting a volume whose old blocks a snapshot pins
(copy-on-write demand can roughly double the pool's needs).  Growth
then heals the pressure on the interval/percent pace above; steady
capacity planning stays PVC expansion or growing the volume group.

Percentage thresholds alone are the wrong anchor next to a thin
pool's performance cliff - 5% of a 20 GiB pool is seconds of burst
headroom while 5% of a 10 TiB pool is years - so issue
[#641](https://github.com/kubusan-csi/kubusan/issues/641) adds an
absolute **reserve floor** to both capacity decisions.  `CreateVolume`
rejects a new volume (`FailedPrecondition`, visible as a
`FailedProvisioning` event on the PVC) when the cluster's
`KubuSanStorage` view says granting it would leave the volume group
below `max(KUBUSAN_RESERVE_FLOOR_GB, KUBUSAN_RESERVE_PCT percent of
the group)` free; nothing is ever refused when no node reports the
group's free space (the check fails open).  The rejection stops *new*
commitments only - running workloads are never blocked, and the
kernel's own error semantics at 100% remain the last resort.
`KUBUSAN_AUTOEXTEND_RESERVE_BYTES` is the pool-side sibling: with it
set, an auto-extension raises its target so the pool keeps at least
that much headroom after growing, still capped by the group's free
space; the percent trigger itself stays the always-on backstop.  The
two floor knobs are read by the `csi-controller-plugin` workload, the
reserve by the node DaemonSet; the operand-managed note below applies
to both.

Issue [#652](https://github.com/kubusan-csi/kubusan/issues/652)
completes the formula with its third term, the **forecast**:
`reserve = max(RESERVE_FLOOR_GB, RESERVE_PCT%, observed_write_rate x
KUBUSAN_FORECAST_WINDOW)`.  Each node turns the very counters it
already exports as `kubusan_disk_written_bytes_total` into a moving
average over a 15-minute sliding window (never a two-point
difference - single scrape spikes must not swing a reserve),
publishes that node-local pace in its `status.nodes` entry, and the
cluster controller SUMS the fresh entries into
`status.vg.writeRateBytesPerSec` - a kernel only counts the I/O it
issues itself, so the sum is exactly the fleet's pace (NBD remote
writes count on the export host, never twice).  `CreateVolume` then
treats "free space below rate x window" as a floor breach even when
the static terms are met, and the auto-extend poll grows a pool as
soon as its percent-derived headroom drops below rate x window - the
95 % threshold stays the always-on backstop; the forecast can only
extend EARLIER.  The window DEFAULTS off because it is the only term
that extrapolates rejections from observed behavior; `30m` follows
the #641 fire demo (the cliff took minutes - thirty minutes is a
ten-fold margin).  Every unknown rate (a node restart resets the
counters, an idle cluster has written nothing, an operand predating
the field reports 0) counts as no term at all: the forecast never
blocks on missing data, and it never depends on the absolute
`data_free`/`vg_free` columns that stock LVM does not report (issue
#650).  Set the variable on both workloads to arm both layers; the
operand-managed note below applies to it as well.

For a raw-manifests (kustomize) install, set the variables in
`deploy/kubernetes/manager/node.yaml` (and the other workload manifests
you tune) before applying — or patch the live DaemonSets.

On an **operator-managed** install these knobs live on the node
DaemonSets, which the operand reconciler owns
(`kubusan.io/managed=true` on the `node-controller-manager`
DaemonSet): a one-off live edit such as

```console
kubectl set env daemonset/node-controller-manager --namespace kubusan-system \
    KUBUSAN_AUTOEXTEND_INTERVAL=10s
```

is reverted to the embedded release spec within one pass (60 s).  For
a durable tuning you have three honest options: keep the change in a
GitOps overlay that continuously re-applies over the operator's output
(your tool wins on every sync), **remove the `kubusan.io/managed`
marker label from the DaemonSet to opt that operand out of operator
updates** (adoption semantics: unmarked objects are left alone — at
the cost of missing future spec updates), or upstream the change into
`deploy/kubernetes` for your build.  A configuration CR that promotes
these knobs to first-class fields (with OLM form descriptors) is
planned ([issue #131](https://github.com/kubusan-csi/kubusan/issues/131)).

## Keeping a Retain volume

With `reclaimPolicy: Retain`, deleting the PVC releases the
PersistentVolume (`Released`) and the driver keeps the underlying
volume.  To clean up the Kubernetes objects as well, delete the `PV`
object itself; the data survives and a later PVC bound to it by
`spec.volumeName` comes back with everything on it.

Since v0.16.1 this is safe against the driver's own housekeeping: the
sweep that garbage-collects `Volume` CRs left behind by crashed
provisioning remembers (annotation `kubusan.io/pv-observed`, warning
event `RetainedByPvObservation`) every CR it ever saw a bound PV for
and never reclaims those.  Before that version, deleting the `PV`
object removed the last evidence that the volume was real and the
sweep deleted the CR - and with it the logical volumes - within about
five minutes.  The driver's own automated behaviour leaves exactly two
ways for a volume to lose its data: a Delete-policy reclaim, or an
explicit `kubectl delete volume` on the CR; anything beyond that is
operator-commanded, like the corruption risk of forcing activation
away from a node that was never fenced (next section).

The remembering had two gaps, closed with issue #308 (finding KSA-03):
only a sweep pass that happened to look at the right moment stamped
`pv-observed`, so a `PV` that lived and died between two sweeps left
no trace, and the pre-delete re-check read the CR without any
preconditions.  Today every reconcile that observes the volume's `PV`
stamps the annotation; the sweep records the moment it first finds
claim and `PV` gone (`kubusan.io/pv-gone-since`), warns with
`AbandonedVolumeCrSuspected`, and reclaims only after the grace period
counted from *that* record - never on a single look, never on
self-contradictory evidence (`AbandonedVolumeCrAmbiguous` is
report-only, an operator decides), and under UID and resourceVersion
preconditions on the delete itself.

A third gap stayed open after #308 and is closed now (issue #568,
finding DATA-01): while the operator itself is down - upgrade, crash,
unreachable API - a `PV` can be created *and* deleted entirely unseen,
and after the restart not even the durable gone-since record
distinguishes that kept asset from abandoned provisioning.  The aged
delete therefore additionally demands a provable never-bound chain
(`kubusan.io/pv-observation`): a `birth/<time>` stamp that
`CreateVolume` writes atomically with every new claim-bearing CR (the
`PV` can only be created *after* that call returns), advanced to a
`seen/<time>` stamp by every sweep pass that finds the volume
`PV`-less and keeps its CR - creditable only within one
cluster-manager process lifetime, and never repaired by itself.  A CR
whose chain is missing (CRs from before this release), broken by an
unobserved outage, or self-contradictory is never deleted: the sweep
warns `AbandonedVolumeCrIntentUnproven` on every pass and waits for an
operator - recreate the `PV` under the recorded handle to keep the
volume permanently, or, once you have verified the volume is genuinely
abandoned, re-arm the reclamation deliberately:

```console
$ kubectl -n kubusan-system annotate volume <handle> kubusan.io/pv-observation=admin
```

The reclaim then runs with the next sweep pass.  Provisioned volumes
born under a continuously running operator keep the old automatic
cleanup: their unbroken birth-to-now chain reclaims genuine leaks
after the grace, with no operator action.  Still, belt and braces:

1. **Record the handle** - the `PV`'s `spec.csi.volumeHandle`, for
   provisioned volumes the `pvc-<uuid>` name - *before* deleting the
   object; it is what you rebind by.
2. **Confirm the protection** - only a `Volume` CR carrying
   `kubusan.io/pv-observed` is exempt from the sweep forever:

   ```console
   $ kubectl -n kubusan-system get volume <handle> \
       -o jsonpath='{.metadata.annotations.kubusan\.io/pv-observed}'
   ```

   A timestamp printed here means the kept volume has nothing to
   fear.  An empty result means the driver never saw the volume bound:
   a sweep may already have started its gone-since grace (check for
   the `AbandonedVolumeCrSuspected` event on the CR).
3. **Recreate a static CSI PV before rebinding** - take the `spec` of
   a healthy `PV` of this driver (`driver: kubusan.io`,
   `volumeHandle: <handle>`) and create it under the recorded handle;
   the next observation stamps `pv-observed` and retains the CR
   permanently - the recreate also stops a started grace period.  Bind
   the new PVC by `spec.volumeName` only then.

Neither way erases anything.  The driver's zeroing is *inbound*
protection: when the volume group hands the freed extents to the next
volume, that volume is wiped before its consumer sees it (for Linear
Block volumes; see [docs/12](12-storage-modes.md)).  Until then — and
forever, if the VG never re-allocates them — the old bytes stay on the
physical disks.  So a Delete reclaim is not a sanitizer: before
retiring, donating or selling the drives behind the volume group, wipe
them outside the driver (`wipefs`/`dd` on the block devices, or a
hardware sanitize).

## Recovering a volume pinned to a dead node (forced takeover)

When the node that activates a volume's LVM thin LV dies, the volume
stays pinned to it and pods cannot start elsewhere until that node
rejoins. If it is not coming back (or not soon), you can command the
driver to activate the volume on a surviving node.

**Precondition — verify, do not assume**: the node that last activated
the volume MUST be confirmed powered off or otherwise fenced from the
shared storage (power-removed, STONITHed, iDRAC/iLO powered off). If it
is still running and holds the volume writable, forcing activation
elsewhere risks **on-storage corruption**. Also delete (or make sure
Kubernetes has deleted) the pods of this volume from the dead node so
nothing races for the device.

Runbook (annotation prefix follows your deployment's API group, e.g.
`volumes.kubusan.io`; the `Volume` and `ThinPoolLv` CRs live in the
driver's namespace — the `-n kubusan-system` below becomes
`-n kubusan-storage` on the OpenShift overlay path):

1. Find the volume CR behind the PVC:
   `kubectl get pv <pv> -o jsonpath='{.spec.csi.volumeHandle}'` — that is
   the `Volume` CR name in the driver namespace.
2. Command the takeover onto the node where the pod should run:
   `kubectl -n kubusan-system annotate volume <volume> kubusan.io/force-activate=<surviving-node>`
3. Watch it happen: `kubectl get events -w` should show
   `ActivationForcedTakeover` on the `Volume` and the `ThinPoolLv`, and
   `kubectl -n kubusan-system get thinpoollv <volume> -o jsonpath='{.status.activeOnNode}'`
   should report the new node. Consumers of a crashed NBD export
   reconnect automatically; the rescheduled pod mounts shortly after.
4. No cleanup needed: the takeover is a **one-shot command**. Once it is
   established, the driver consumes the annotation (removes it itself),
   so a leftover command can never flip activation back from a future,
   live owner. The `ForceActivated` condition stays `True` on the
   `ThinPoolLv` as the audit trail until that node deactivates the
   volume again.
5. If you ever need to force a takeover again (for example the new
   owner later crashed too), annotate the volume with the SAME
   annotation and value again —
   `kubectl -n kubusan-system annotate volume <volume> kubusan.io/force-activate=<surviving-node>`
   — which arms a fresh takeover exactly like the first one.

A dead owner that rejoins the cluster later does not fight the new
activation owner: it recognizes that `ActiveOnNode` names another node
and stands down for that volume.
