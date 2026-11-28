# Security Policy

## Reporting a vulnerability

Please report security vulnerabilities in KubuSAN **privately**, not
through a public issue:

- E-mail: **kubusan-csi@kubusan.io**
- Or use [GitHub private vulnerability reporting] on this repository
  (Security → "Report a vulnerability"), if enabled.

We aim to acknowledge private reports within a few business days.  We
do not operate a bug bounty program and cannot promise a fixed
disclosure timeline; we will coordinate the release of a fix and a
public security advisory with you as far as realistically possible,
and we prefer to err on the side of protecting users: if a fix is
ready and the issue is exploitable, we may publish before the embargo
you would have preferred.

## Supported versions

Only the **latest minor release** receives fixes — security and
otherwise.  For example, once v0.17.0 ships, fixes land in v0.17.x
and v0.16.x stops receiving updates; see `git tag --sort=-v:refname`
or the [releases page] for the current line.  Patch releases are cut
as needed; security fixes may also be backported to the previous
minor at maintainer discretion, but plan upgrades to stay supported.

## Security posture of this driver — read this first

KubuSAN is storage infrastructure and necessarily runs with **host-
level privileges**: the node component is a DaemonSet whose containers
run `privileged: true` with access to the host's `/dev`, LVM and NBD
subsystems (see the manifests under `deploy/kubernetes/`).  A
vulnerability in the node driver is therefore effectively root on
every cluster node it runs on.  Treat the driver's configuration
surface (StorageClass parameters, VolumeGroup setup, namespace
binding) as security-relevant, and follow the deployment guidance in
the docs:

- [docs/2-architecture.md](docs/2-architecture.md) — what runs where
  and with which privileges.
- [docs/1-getting-started.md](docs/1-getting-started.md) — installing
  with the provided RBAC manifests.
- [docs/5-operator.md](docs/5-operator.md) — the OLM operator path.

[GitHub private vulnerability reporting]: https://docs.github.com/en/code-security/security-advisories/guidance-on-reporting-and-writing/privately-reporting-a-security-vulnerability
[releases page]: https://github.com/kubusan-csi/kubusan/releases
