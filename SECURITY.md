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

## Known exposure: unauthenticated NBD inside the cluster network

Until the TLS/authentication work planned for v0.17, the KubuSAN NBD
data path is **unauthenticated**: the `qemu-storage-daemon` sidecar of
each `node-controller-manager` pod serves NBD exports on TCP port
**10809**, bound to all interfaces of the pod network, without TLS and
without authentication.  Anything that can route to a
`node-controller-manager` pod IP on that port can enumerate the
exports and, for every volume currently exported (RWX consumers,
KubeVirt live migration), **read and write its raw bytes** — other
tenants' data — and additionally attack the NBD server itself (a QEMU
parser bug means node-adjacent code execution in a privileged
sidecar).  This is a cluster-internal data confidentiality and
integrity exposure, not a privilege escalation: the driver already
runs privileged on every node, so anyone who can place arbitrary pods
in the cluster effectively owns its storage either way.

Mitigations today:

- **Trusted clusters are a prerequisite** for KubuSAN (see the posture
  section above): segment untrusted workloads away from the storage
  nodes and the `kubusan-system` namespace.
- **NetworkPolicy**:
  [`deploy/kubernetes/csi/nbd-restrict.yaml`](deploy/kubernetes/csi/nbd-restrict.yaml)
  is an opt-in template that restricts ingress to port 10809 (plus
  the probe port) on `node-controller-manager` pods to node
  addresses.  KubuSAN's own clients run `nbd-client` in the *host*
  network namespace (`nsenter --target 1 --net`), so legitimate
  traffic always comes from node IPs and never from pod IPs — a
  correctly filled-in policy blocks the pod source class without
  breaking the data path.  The manifest documents the required
  edits and the CNI caveats (enforcement depends on your CNI; some
  CNIs source same-node host traffic from the CNI gateway address).
- **CNIs without NetworkPolicy enforcement**: filter on the hosts
  instead — per-node nftables rules dropping TCP 10809 toward the pod
  network unless the source is a node address, verified against your
  packet path first.

[GitHub private vulnerability reporting]: https://docs.github.com/en/code-security/security-advisories/guidance-on-reporting-and-writing/privately-reporting-a-security-vulnerability
[releases page]: https://github.com/kubusan-csi/kubusan/releases
