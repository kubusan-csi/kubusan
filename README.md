# The KubuSAN CSI Plugin

<img src="img/kubu-icon.png" align="right" width="128"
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
> **v0.25.12** (beta — see the upgrade caution in
> [docs/1-getting-started.md](docs/1-getting-started.md)). Since v0.14.0
> the project identity is the fork-owned `kubusan.io` domain (API group,
> CSI driver name, derived metadata keys); releases ship plain kustomize
> manifests and an OLM operator bundle. Since v0.17 the node hosts need
> **no handwork at all** — the lock stack, kernel modules and per-node
> LVM identity are automated ([docs/1-getting-started.md](docs/1-getting-started.md)).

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

## Get started

One install path, end to end in execution order, in
[docs/1-getting-started.md](docs/1-getting-started.md):

1. **Install the driver** — with the operator on OpenShift/OLM
   (Step 1A: straight from **OperatorHub** in the console, or as two
   YAML applies; Step 1B: the same operator through a self-served
   catalog, for disconnected or must-be-current clusters) or plain
   kustomize (Step 1C, one `kubectl apply -k`).
2. **Create the storage** — on OpenShift the **storage onboarding
   wizard** does this end to end: the console form (Operators →
   KubuSAN → Create KubuSanStorage) lists the shared LUNs the fleet
   auto-inventorised and creates the volume group *and* its two
   StorageClasses (`<name>-thin`, `<name>-linear`) from checkboxes;
   the kubectl CR path (Steps 2 and 3) does the same without a
   console. Then provision a **first volume**, and optionally
   **verify every node** with the storage preflight (Step 5).

The prerequisites in the same document tell you what the cluster and
the LUNs must provide before Step 1 (they include presenting the
LUN(s) to *every* node — zoning/multipath is your storage
administration).

Volume modes in one line: **Thin** (the default) is the mode for VMs —
snapshots, cloning, online resize; **Linear** is the thick-provisioning
alternative — hard capacity guarantees and overhead-free multi-node
Block sharing, no snapshots. The full comparison and ready-to-paste
StorageClasses are in [docs/12-storage-modes.md](docs/12-storage-modes.md).

The [documentation index](docs/README.md) lists every guide.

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

The [documentation index](docs/README.md) is the map: numbered guides
(getting started, architecture, development, operator, test status,
storage modes, alert runbooks, backup positioning) and the dated
investigation records.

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
([img/kubu.svg](img/kubu.svg)) is original to this project, under the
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

KubuSAN is beta, community-developed, pre-1.0 software (see the status
banner above).  As is customary for community open source, it comes
**without any warranty or guarantee of any kind** — the Apache 2.0
license provides the software "as is" (its sections 7 and 8 disclaim
warranties and limit liability) — and there is no commercial support.
Help is available by [filing an issue](https://github.com/kubusan-csi/kubusan/issues);
use at your own risk and keep backups.

[Create an issue]: https://github.com/kubusan-csi/kubusan/issues
[gitlab.com/kubesan/kubesan/-/issues]: https://gitlab.com/kubesan/kubesan/-/issues
[CSI]: https://github.com/container-storage-interface/spec
[Kubernetes]: https://kubernetes.io/
