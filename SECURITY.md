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

## Known exposure: the NBD data path and its TLS gate

The KubuSAN NBD data path speaks TLS-x509 since issue #374 — behind
the **`KUBUSAN_NBD_TLS` feature gate, shipped `disabled`** and staying
the default until the documented minor-version flip.  Until the gate
is enabled, the posture below is in force verbatim: the
`qemu-storage-daemon` sidecar of each `node-controller-manager` pod
serves NBD exports on TCP port **10809**, bound to all interfaces of
the pod network, without TLS and without authentication.  Anything
that can route to a `node-controller-manager` pod IP on that port can
enumerate the exports and, for every volume currently exported (RWX
consumers, KubeVirt live migration), **read and write its raw bytes**
— other tenants' data — and additionally attack the NBD server itself
(a QEMU parser bug means node-adjacent code execution in a privileged
sidecar).  This is a cluster-internal data confidentiality and
integrity exposure, not a privilege escalation: the driver already
runs privileged on every node, so anyone who can place arbitrary pods
in the cluster effectively owns its storage either way.

With `KUBUSAN_NBD_TLS=enabled` (set on the operator; it generates the
cluster CA and key material as the Secret `kubusan-nbd-tls` and wires
both ends — decision record [docs/13-nbd-tls.md](docs/13-nbd-tls.md)),
none of that survives the wire: the NBD server rejects every plaintext
option (`NBD_REP_ERR_TLS_REQD`), admits only clients presenting a
certificate from the cluster CA through a default-deny `authz-list`
(`CN=kubusan-node`), and the client verifies the server certificate
against the same CA; the TLS endpoint on the client is nbd-client's
embedded userspace proxy, so no kernel support is required.  What the
enabled gate does **not** buy, honestly: per-export authorization
(qemu gates *connections*, not exports — an accepted cluster client
can name any served export; docs/13 section c states the deviation
and its residual risk), and a flip that preserves running attachments
(re-enabling restarts qemu-storage-daemon, so the cutover rides the
documented drain handshake like a version upgrade; the rollout proof
is open work tracked on #374).

Trust-model boundary as of issue #317 (KSA-02): **containment ships by
default; pod placement is no longer the whole boundary.**  Both
install paths ship the NetworkPolicy
[`deploy/kubernetes/csi/nbd-restrict.yaml`](deploy/kubernetes/csi/nbd-restrict.yaml)
as part of the base install: ingress to the `node-controller-manager`
pods is default-deny for the pod source class, with host-originated
traffic allowed (KubuSAN's own clients run `nbd-client` in the *host*
network namespace via `nsenter --target 1 --net`, never from pod
addresses).  The policy works unedited on the CNI families it was
audited against — OVN-Kubernetes matches node traffic through the
synthetic host-network namespace selector, while Calico, Cilium and
kube-router do not police host-origin pod traffic at all; only pods
are denied.  Administrators whose CNI enforces cross-node host traffic
without that selector get the additive relaxation companion
[`deploy/kubernetes/csi/nbd-allow.yaml`](deploy/kubernetes/csi/nbd-allow.yaml)
(node subnets as ipBlocks), and the operand reconciler maintains the
policy on operator installs, gated on the networking API's presence.
The listener additionally bounds its connection count
(`KUBUSAN_NBD_MAX_CONNECTIONS`, default 1024) so the port cannot be
trivially exhausted.  The post-install acceptance run
for this policy — and for the monitoring wiring it interacts with —
is canonical in
[docs/1-getting-started.md](docs/1-getting-started.md#acceptance-monitoring-and-isolation).

What the default (gate **disabled**) does **not** close:

- **Nothing travels authenticated or encrypted on the wire.**  The
  policy narrows *who* can connect; it does not verify or protect the
  bytes.  The encrypted transport has shipped but is opt-in until the
  gate flip named at the top of this section — until then, any allowed
  source (every node) reads and writes every export.
- **Traffic that reaches the port with a node source address** —
  SNATed through a Service, or from a `hostNetwork` pod — is
  indistinguishable from the data path and stays allowed.  (With the
  gate enabled such traffic additionally needs the cluster client
  certificate, so this hole closes as a side effect.)
- **CNIs without NetworkPolicy enforcement** apply nothing; filter on
  the hosts instead — per-node nftables rules dropping TCP 10809
  toward the pod network unless the source is a node address,
  verified against your packet path first.
- **Trusted clusters remain a prerequisite** for KubuSAN (see the
  posture section above): segment untrusted workloads away from the
  storage nodes and the `kubusan-system` namespace regardless of the
  shipped policy.

[GitHub private vulnerability reporting]: https://docs.github.com/en/code-security/security-advisories/guidance-on-reporting-and-writing/privately-reporting-a-security-vulnerability
[releases page]: https://github.com/kubusan-csi/kubusan/releases
