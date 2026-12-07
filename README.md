# The KubuSAN CSI Plugin

<img src="hack/icon.png" align="right" width="128"
     alt="Kubu, the KubuSAN mascot: a hippo whose body is a SAN storage array">

> **This is a community fork.** It continues development of the original
> [KubeSAN project] hosted by Red Hat at [gitlab.com/kubesan/kubesan],
> which is not actively developed. The fork is being worked towards a
> maintenance-ready release including power-failure recovery, filesystem
> volume expansion, and an operator for OperatorHub. "KubeSAN" and the
> upstream project are associated with their respective owners; this
> fork has been renamed **KubuSAN** (docs/7-kubusan-rename.md) and is
> not affiliated with Red Hat.
>
> **Fork status: actively developed, pre-release.** Development happens
> on [github.com/kubusan-csi/kubusan]; the current line is
> **v0.17.1** (beta — see the upgrade caution in
> [docs/1-getting-started.md](docs/1-getting-started.md)). Since v0.14.0
> the project identity is the fork-owned `kubusan.io` domain (API group,
> CSI driver name, derived metadata keys); releases ship plain kustomize
> manifests and an OLM operator bundle. Since v0.17 the node hosts need
> **no handwork at all** — the lock stack, kernel modules and per-node
> LVM identity are automated (see the quick starts below).

[KubeSAN project]: https://gitlab.com/kubesan/kubesan

[![DCO](https://img.shields.io/badge/DCO-required-informational)](https://developercertificate.org/)

KubuSAN is a [CSI] plugin for [Kubernetes] that enables you to provision
volumes backed by a single, cluster-wide, shared block device (*e.g.*, a single
big LUN on a SAN), exposed as a shared Volume Group under lvm2.

Whilst SANs often come with vendor CSI plugins, they cannot always be used.
KubuSAN is intended for cases where:
- No vendor CSI plugin is available, the vendor plugin is broken, or lacks features.
- The vendor CSI plugin cannot be used due to organizational reasons (storage
  team does not want to give Kubernetes team access).
- 1 SAN LUN per `PersistentVolume` is undesirable for scalability or
  organizational reasons.

In these cases KubuSAN steps in to provide storage without help from a
vendor CSI plugin.

![Diagram showing KubuSAN volumes backed by a SAN LUN](img/overview.png)

## Quick starts

Both supported installations deploy the same workloads (image
`ghcr.io/kubusan-csi/kubusan:v0.17.1`); pick one per cluster.
Before either one: present your SAN LUN(s) to **every** node that will
serve storage (zoning/multipath is your storage administration), and
after either one: create the shared volume group once and a
StorageClass — the complete end-to-end guide, every command in
execution order (install, volume group, StorageClass, first volume,
per-node verification), is
[docs/1-getting-started.md](docs/1-getting-started.md).

A note on refs: the quick starts pin the `v0.17.1` tag, and the
operand image `ghcr.io/kubusan-csi/kubusan:v0.17.1`.  Released tags
are built by the Release workflow when the tag is pushed and stay
immutable; pin a commit and the image digest if you need byte-exact
reproducibility.

### Quick start A: install with the operator (OpenShift / OLM)

One-time manual steps, then the operator does everything else:

1. Create the install namespace — any way you like, **no labels
   needed** (`oc new-project kubusan-system`, or the plain object
   below). The operator's own pods pass restricted admission, and its
   first reconcile pass patches the privileged PSA labels onto the
   namespace *before* it creates any privileged workload:

   ```yaml
   apiVersion: v1
   kind: Namespace
   metadata:
     name: kubusan-system
   ```

2. Subscribe (channel `stable`, package `kubusan-csi`):

   ```yaml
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
     name: kubusan-csi
     namespace: kubusan-system
   spec:
     channel: stable
     name: kubusan-csi
     source: kubusan-catalog               # name of your CatalogSource; redhat-operators once listed
     sourceNamespace: openshift-marketplace  # OLM resolves catalogs here
     startingCSV: kubusan-operator.v0.17.1
     installPlanApproval: Automatic
   ```

   Honest status: the operator is **not yet listed on OperatorHub** —
   until the listing is live, you serve the catalog yourself: build an
   index around the bundle and create the `CatalogSource` **in the
   `openshift-marketplace` namespace** (OLM only resolves a catalog
   from there or from the Subscription's own namespace; a catalog in
   any other namespace reads READY yet never resolves — verified on
   OpenShift 2026-12-03). The copy-pasteable recipe is
   [docs/1-getting-started.md → Step 1A](docs/1-getting-started.md#step-1a--install-with-the-operator-openshift--olm)
   (steps 1-6). Once listed, use `redhat-operators` /
   `openshift-marketplace`.

3. That was the installation. Within about a minute the operator
   creates and keeps converged — all labelled `kubusan.io/managed=true`
   — three node DaemonSets (CSI node plugin, node volume controller,
   and the lock stack: containerized `sanlock` + `lvmlockd` in their own
   `kubusan-lockd` DaemonSet, no host packages needed), the `CSIDriver`
   `kubusan.io`, the `VolumeSnapshotClass` `kubusan.io` (as soon as the
   external-snapshotter CRDs exist), the `aggregate-kubusan-view`
   ClusterRole, the namespace's privileged PSA labels, and on OpenShift
   the privileged SCC grants for the two node service accounts. (On a
   cluster whose Pod-security policy enforces restricted even for
   unlabeled namespaces, that policy must be loosened for this
   namespace first — see
   [docs/1-getting-started.md → Step 1A](docs/1-getting-started.md#step-1a--install-with-the-operator-openshift--olm).)

Verify:

```console
$ kubectl -n kubusan-system get csv          # kubusan-operator.v0.17.1  Succeeded
$ kubectl -n kubusan-system get pods         # operator + all node DaemonSets Ready
$ kubectl -n kubusan-system get ds -l kubusan.io/managed=true
$ kubectl get csidriver kubusan.io -o jsonpath='{.metadata.labels.kubusan\.io/managed}'
true
$ kubectl get volumesnapshotclass kubusan.io # present once the snapshot CRDs exist
```

Full semantics — adoption matrix, upgrade behavior, troubleshooting the
operand log — are in [docs/5-operator.md](docs/5-operator.md).

### Quick start B: install without an operator (kustomize)

For plain Kubernetes — `kubectl apply -k` against the release
kustomization (creates its own plain `kubusan-system` namespace — no
PSA labels needed, the cluster-controller-manager of the same apply
patches them in its first pass; needs `kubectl` ≥ 1.27 for the kustomize
`labels` fields, any recent one qualifies):

```console
$ kubectl apply -k "https://github.com/kubusan-csi/kubusan//deploy/kubernetes?ref=v0.17.1"
```

On OpenShift there is no operator involved here, so OLM's SCC
automation is not either — but you do not need `oc adm policy` either:
the dedicated overlay ships its own `kubusan`
SecurityContextConstraint with grants for the four driver service
accounts baked in. It installs into the `openshift-storage` namespace
(so the usual LVMS-era namespace is reused); the operator patches PSA
labels in its first pass, but since this path applies the privileged
DaemonSets in the same `kubectl apply`, pre-labeling the namespace
avoids a short admission-rejection window for them:

```console
$ kubectl create namespace openshift-storage   # skip if it already exists
$ kubectl label namespace openshift-storage \
    pod-security.kubernetes.io/enforce=privileged \
    pod-security.kubernetes.io/audit=privileged \
    pod-security.kubernetes.io/warn=privileged
$ kubectl apply -k "https://github.com/kubusan-csi/kubusan//deploy/openshift?ref=v0.17.1"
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
$ kubectl -n kubusan-system get pods         # or -n openshift-storage for the OpenShift overlay
$ kubectl get csidriver kubusan.io
$ kubectl get volumesnapshotclass kubusan.io # present once the snapshot CRDs exist; create the class by hand per docs/1 if you skipped the CRDs
```

Everything the DaemonSets set up on the nodes themselves (kernel
modules, sanlock `host_id`, `lvmlocal.conf`, lockspace start) is part
of the driver and works identically on both paths — see "What the
driver and operator set up by themselves" in
[docs/1-getting-started.md](docs/1-getting-started.md), which also
lists honestly what remains manual.

### Which mode? (short answer: Thin for VMs)

The driver has one name (`kubusan.io`) and two volume modes, selected
per StorageClass via the `mode` parameter: **Thin** (default) and
**Linear**. For virtual machines the short answer is *Thin* — it is
the only mode with snapshots and CSI cloning, it resizes while the VM
runs, and its shared-access model is tuned for KubeVirt live
migration. Linear is the thick-provisioning alternative: hard
capacity guarantees and overhead-free multi-node Block sharing, no
snapshots. The full comparison — feature matrix, trade-offs, ready to
paste StorageClass YAMLs — is in
[docs/12-storage-modes.md](docs/12-storage-modes.md).

### Where to go next

| Document | Topic |
|---|---|
| [docs/1-getting-started.md](docs/1-getting-started.md) | Prerequisites, creating the shared VG (the one piece of LVM handwork), StorageClasses, what stays manual |
| [docs/2-architecture.md](docs/2-architecture.md) | How the driver works |
| [docs/3-development.md](docs/3-development.md) | Building, testing, contributing code |
| [docs/4-power-failure-spike.md](docs/4-power-failure-spike.md) | Power-failure recovery design & validation matrix |
| [docs/5-operator.md](docs/5-operator.md) | OLM operator: subscription install, operand bootstrap, bundle tooling |
| [docs/6-public-migration.md](docs/6-public-migration.md) | Public-repository migration runbook (maintainers) |

## Features

- Dynamic provisioning of `Block` and `Filesystem` volumes
- Snapshots of `Block` and `Filesystem` volumes, taken at the volume
  layer (crash-consistent by default; opt-in beta freeze window
  quiesces the mounting node of `Filesystem` volumes — issue #97)
- Cloning
- `ReadWriteMany` (RWX) support for `Block` volumes (shared LUN + NBD
  exports across nodes, no external services)
- Thin provisioning, with automatic pool extension in the driver itself
  (dmeventd semantics without any OS daemon — works unmodified on
  RHCOS/OpenShift nodes)
- Volume expansion: `Block` volumes online (Thin) or offline (Linear);
  `Filesystem` volumes via online file-system resize (ext4, xfs) after
  the controllers have grown the backing volume
- Self-healing after node crashes and driver restarts: crash-wedged
  device-mapper state is rebuilt from LVM reality at startup, stale
  attachments and orphaned logical volumes are reclaimed
- Node hosts need nothing beyond `lvm2` (which RHCOS ships): the
  shared-VG lock stack (`lvmlockd` + `sanlock`) runs in its own
  `kubusan-lockd` DaemonSet; kernel modules and per-node `host_id`
  are provisioned by the driver
- Installation as plain manifests (kustomize) or as an OLM operator
  (subscription-only — the operator bootstraps every operand itself)

Roadmap:
- [x] Recovery after power failure ([scenario matrix, validated on real
      3-node SAN hardware](docs/4-power-failure-spike.md))
- [x] Volume expansion
- [x] Graceful RWX activation hand-off (interrupting in-flight client
      I/O during activation migration; [issue #60])
- [ ] Instant volume cloning via background copy

[issue #60]: https://github.com/kubusan-csi/kubusan/issues/60

### Documentation

1. [Getting started](docs/1-getting-started.md)
2. [Architecture](docs/2-architecture.md)
3. [Development](docs/3-development.md)
4. [Power-failure recovery: design spike & validation matrix](docs/4-power-failure-spike.md)
5. [OLM operator (bundle, scorecard, OpenShift)](docs/5-operator.md)
6. [Public migration runbook](docs/6-public-migration.md)
7. [Why *KubuSAN* — rename plan and name story](docs/7-kubusan-rename.md)
8. [Issue #86: stale nbd0 connections to gone/dead exports](docs/8-stale-nbd0-connection-lifecycle.md)
9. [Issue #93: an orphaned Snapshot CR stuck in creation wedged origin Volume deletion](docs/9-orphaned-snapshot-create-wedge.md)
10. [Test & validation status (clusters, VMs, crash scenarios)](docs/10-test-status.md)
11. [PR #99: why xfs UUID regeneration never fired on a lab cluster (and what fixed it)](docs/11-xfs-clone-duplicate-uuid.md)
12. [Storage modes: Thin vs. Linear (feature matrix, VM guidance)](docs/12-storage-modes.md)

### Reporting issues

Please [create an issue] in this repository. For the upstream project,
issues were tracked at [gitlab.com/kubesan/kubesan/-/issues].

### The mascot

Meet **Kubu** — a hippo whose body is a SAN storage array.  *Kube* +
*SAN*, sturdy enough to carry your volumes.  The name works on three
levels: in Setswana *kubu* **is** the hippopotamus (relatives:
*mvubu* in isiZulu and isiXhosa, Afrikaans *seekoei*, "sea cow");
*Kubernetes* itself is Ancient Greek κυβερνήτης (*kubernḗtēs*,
helmsman) whose community mascot lineage is the kudu, so a hippo named
Kubu sits squarely in that family; and our own layer simply packs
*Kube* + *SAN* into the animal that is the storage.  The full story,
with sources, is in
[docs/7-kubusan-rename.md](docs/7-kubusan-rename.md).

The artwork
([hack/kubu.svg](hack/kubu.svg)) is original to this project, under the
same Apache 2.0 license; please don't reuse it outside the project
without attribution.

### Contributing

Contributions are welcome — see [CONTRIBUTING](CONTRIBUTING.md) for
build/test/lint commands, commit style and the required DCO sign-off;
community ground rules are in the [code of
conduct](CODE_OF_CONDUCT.md).

### Security

Please report vulnerabilities **privately** as described in
[SECURITY](SECURITY.md) — not as public issues.  Note that the driver
runs privileged with host access by design; SECURITY.md links the
architecture docs covering that surface.

### License

This project is released under the Apache 2.0 license. See [LICENSE](LICENSE).

[Create an issue]: https://github.com/kubusan-csi/kubusan/issues
[gitlab.com/kubesan/kubesan/-/issues]: https://gitlab.com/kubesan/kubesan/-/issues
[CSI]: https://github.com/container-storage-interface/spec
[Kubernetes]: https://kubernetes.io/
