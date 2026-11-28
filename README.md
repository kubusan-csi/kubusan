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
> **Fork status: actively developed, released.** Development happens on
> [github.com/kubusan-csi/kubusan].  Since v0.14.0 the project identity
> is the fork-owned `kubusan.io` domain (API group, CSI driver name,
> derived metadata keys); releases ship plain kustomize manifests and an
> OLM operator bundle.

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

Features:
- Dynamic provisioning of `Block` and `Filesystem` volumes
- Snapshots of `Block` and `Filesystem` volumes, taken at the volume
  layer (crash-consistent by default; opt-in freeze window quiesces
  the mounting node of `Filesystem` volumes — issue #97)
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
- Installation as plain manifests (kustomize) or as an OLM operator
  bundle

Roadmap:
- [x] Recovery after power failure ([scenario matrix, validated on real
      3-node SAN hardware](docs/4-power-failure-spike.md))
- [x] Volume expansion
- [ ] Graceful RWX activation hand-off (interrupting in-flight client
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

### Reporting issues

Please [create an issue] in this repository. For the upstream project,
issues were tracked at [gitlab.com/kubesan/kubesan/-/issues] or via
afaria@redhat.com.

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
