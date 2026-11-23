# The KubeSAN CSI Plugin

<img src="hack/icon.png" align="right" width="128"
     alt="Kubu, the KubeSAN mascot: a hippo whose body is a SAN storage array">

> **This is a community fork.** It continues development of the original
> [KubeSAN project] hosted by Red Hat at [gitlab.com/kubesan/kubesan],
> which is not actively developed. The fork is being worked towards a
> maintenance-ready release including power-failure recovery, filesystem
> volume expansion, and an operator for OperatorHub. "KubeSAN" and the
> upstream project are associated with their respective owners; this fork
> is not affiliated with Red Hat.
>
> **Fork status: actively developed.** Development happens on
> [github.com/kubesan-csi/kubesan]; the API group will move to a
> fork-owned domain before v1.0.

[KubeSAN project]: https://gitlab.com/kubesan/kubesan

KubeSAN is a [CSI] plugin for [Kubernetes] that enables you to provision
volumes backed by a single, cluster-wide, shared block device (*e.g.*, a single
big LUN on a SAN), exposed as a shared Volume Group under lvm2.

Whilst SANs often come with vendor CSI plugins, they cannot always be used.
KubeSAN is intended for cases where:
- No vendor CSI plugin is available, the vendor plugin is broken, or lacks features.
- The vendor CSI plugin cannot be used due to organizational reasons (storage
  team does not want to give Kubernetes team access).
- 1 SAN LUN per `PersistentVolume` is undesirable for scalability or
  organizational reasons.

In these cases KubeSAN steps in to provide storage without help from a
vendor CSI plugin.

![Diagram showing KubeSAN volumes backed by a SAN LUN](img/overview.png)

Features:
- Dynamic provisioning of `Block` and `Filesystem` volumes
- Snapshots
- Cloning
- `ReadWriteMany` (RWX) support for `Block` volumes
- Thin provisioning
- Volume expansion: `Block` volumes online (Thin) or offline (Linear);
  `Filesystem` volumes via online file-system resize (ext4, xfs) after
  the controllers have grown the backing volume

Roadmap:
- [ ] Recovery after power failure. Currently requires manual intervention.
- [x] Volume expansion
- [ ] Instant volume cloning via background copy

### Documentation

1. [Getting started](docs/1-getting-started.md)
2. [Architecture](docs/2-architecture.md)
3. [Development](docs/3-development.md)

### Reporting issues

Please [create an issue] in this repository. For the upstream project,
issues were tracked at [gitlab.com/kubesan/kubesan/-/issues] or via
afaria@redhat.com.

### The mascot

Meet **Kubu** — a hippo whose body is a SAN storage array.  *Kube* +
*SAN*, sturdy enough to carry your volumes.  The artwork
([hack/kubu.svg](hack/kubu.svg)) is original to this project, under the
same Apache 2.0 license; please don't reuse it outside the project
without attribution.

### License

This project is released under the Apache 2.0 license. See [LICENSE](LICENSE).

[Create an issue]: https://github.com/kubesan-csi/kubesan/issues
[gitlab.com/kubesan/kubesan/-/issues]: https://gitlab.com/kubesan/kubesan/-/issues
[CSI]: https://github.com/container-storage-interface/spec
[Kubernetes]: https://kubernetes.io/
