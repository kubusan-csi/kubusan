# Issue #374 (step 1): NBD transport security — capability matrix

Evidence gate for the TLS/authentication work promised in
[SECURITY.md](../SECURITY.md) ("until the planned TLS/authentication
work lands"). This record measures the shipped stack (driver v0.22.1,
lab trio `iac-acm{1,2,3}.ocponbm2.infra-as-code.org`, 2026-12-14) and
answers the five capability questions from issue #374 acceptance step
1, each with upstream sources plus a local version/behaviour check.
It decides the concrete approach and outlines the implementation; the
product change itself is the follow-up on the same branch.

## Version inventory (measured, not assumed)

| Component | Where | Measured value | How |
|---|---|---|---|
| `qemu-storage-daemon` (NBD server) | `node-controller-manager` pod, `qemu-storage-daemon` container | **11.1.3** (`qemu-11.1.3-1.fc45.x86_64`) | `oc exec … -c qemu-storage-daemon -- qemu-storage-daemon --version` |
| `nbd-client` (ours, in image) | `/usr/sbin/nbd-client` (COPY from `quay.io/kubusan-csi/nbd-client-i:3.26.92`) | **nbd 3.26.1-24-g87c5318** | `nbd-client --version` in the container |
| Fedora `nbd` rpm (same image) | package | nbd-3.27.1-2.fc45 (shadowed by our binary) | `rpm -q nbd` |
| GnuTLS (both binaries link it) | package | **gnutls-3.8.14-1.fc45** | `rpm -q gnutls`, `ldd /usr/sbin/nbd-client` → `libgnutls.so.30` |
| Host kernel | all three lab nodes | **5.14.0-687.60.1.el9_8.x86_64** on RHCOS 9.8.20261023-0 (RHOCP 4.22, cri-o 1.35.10) | `oc get nodes` nodeInfo + `uname -r` via `oc debug node/… nsenter -a -t 1` |
| Host `nbd` module | lab node | `CONFIG_BLK_DEV_NBD=m`, parameters only `nbds_max`, `max_part` | `/lib/modules/$(uname -r)/config`, `/sys/module/nbd/parameters/` |
| Host `nbd-client` | lab node | **not installed** (RHEL 9.8 ships no nbd package) — our container binary is the only client, run via `nsenter --net` | `nbd-client --version` → command not found; `rpm -q nbd-client nbd` → not installed |

Containerfile drift note: the comment block in `Containerfile` (Fedora 45
package survey) says `qemu-img-11.1.2`; the image in the lab carries
**11.1.3-1.fc45** (`dnf update` in the layer). The fork binary in
`deps/Containerfile` is upstream `NetworkBlockDevice/nbd` commit
[`87c5318`](https://github.com/NetworkBlockDevice/nbd/commit/87c5318abfa2049b37505d498414c2c1fef6f23a)
("nbd-client: Add support for setting /sys/block/nbdN/backend");
`git tag --contains` proves that commit shipped upstream in **nbd
3.27.0/3.27.1**, so our fork's TLS behaviour is identical to the
current upstream release.

## The matrix

| Question | Verdict |
|---|---|
| a. qemu 11.1.3 server: `tls-creds` + `tls-authz` on the NBD server | **Yes**, but per *server instance*, not per export |
| b. kernel + nbd-client: TLS on the client, TLS-PSK? | **TLS yes via the nbd-client userspace proxy (kernel-independent); PSK never — not in the kernel, not in nbd-client** |
| c. Interop pitfalls | x509-only client, hostname/SAN match, authz identity = certificate DN, PSK encoding traps, gnutls PSK CVE history |
| d. Gap alternatives | moot for the chosen config; stunnel/qapi tunnels rejected in favour of the embedded proxy |
| e. Hooks in our tree | all three hook points exist; feature-gate precedent is `KUBUSAN_*` env vars, no `KUBUSAN_FEATURE_*` yet |

### a. qemu-storage-daemon server-side TLS — supported

Live probes inside the shipped container (`qemu-storage-daemon`,
harmless option-introspection only; the container has no `socat`/`nc`/
`python3`, so the QMP socket could not be queried directly — the CLI
object introspection is the equivalent evidence for the same QAPI):

```console
$ qemu-storage-daemon --help | grep -i tls
  --nbd-server addr.type=inet,addr.host=<host>,addr.port=<port>
  [,tls-creds=<id>][,tls-authz=<id>][,max-connections=<n>]
$ qemu-storage-daemon --object help | grep -iE 'tls|authz|secret'
  authz-list  authz-list-file  authz-pam  authz-simple
  secret  secret_keyring  tls-creds-anon  tls-creds-psk  tls-creds-x509
$ qemu-storage-daemon --object tls-creds-psk,help
  dir=<string>  endpoint=<QCryptoTLSCredsEndpoint>  priority=<string>
  username=<string>  verify-peer=<bool>
$ qemu-storage-daemon --object tls-creds-x509,help
  dir=<string>  endpoint=<QCryptoTLSCredsEndpoint>  passwordid=<string>
  priority=<string>  sanity-check=<bool>  verify-peer=<bool>
$ qemu-storage-daemon --object authz-simple,help
  identity=<string>
```

Facts this establishes, each backed upstream:

- `tls-creds` on the NBD server exists since QEMU 2.6 (x509) and 3.0
  (PSK) — [QEMU NBD protocol support](https://www.qemu.org/docs/master/interop/nbd.html).
- `tls-creds`/`tls-authz` are properties of **`NbdServerOptionsBase`**
  (the server instance), not of `BlockExportOptionsNbd`
  ([qapi/block-export.json](https://github.com/qemu/qemu/blob/master/qapi/block-export.json)):
  `BlockExportOptionsNbd` only carries `bitmaps`/`allocation-depth`/
  `name`/`description`. **There is no per-export TLS or authorization
  knob in qemu.** `tls-authz` (since 4.0) is "resolved at time of use,
  so can be deleted and recreated on the fly"; a referenced authz
  object missing at connect time denies access.
- The authz check runs in the `NBD_OPT_STARTTLS` handler
  ([nbd/server.c](https://github.com/qemu/qemu/blob/master/nbd/server.c),
  `nbd_negotiate_handle_starttls` → `qio_channel_tls_new_server(ioc,
  creds, authz, …)`) — i.e. **at connection time, before
  `NBD_OPT_GO` selects an export**. Identity is the x509 distinguished
  name (or the PSK username); `authz-simple` is an exact match,
  `authz-list`/`authz-list-file` add `exact`/`glob` rules with a
  default-`deny` policy
  ([qapi/authz.json](https://github.com/qemu/qemu/blob/master/qapi/authz.json),
  example in the
  [qemu-nbd man page](https://www.qemu.org/docs/master/tools/qemu-nbd.html)).
- When `tls-creds` is configured, TLS is **mandatory**: options sent
  before `NBD_OPT_STARTTLS` are rejected with
  `NBD_REP_ERR_TLS_REQD` ("not permitted before TLS", `nbd/server.c`).
  The server does not serve plaintext and TLS side by side — this
  drives the migration ordering in the Decision section.
- Because our `--nbd-server` is started from the container command line
  (`deploy/kubernetes/manager/node.yaml`, mirrored into
  `internal/operator/operands/manifests.yaml` and
  `deploy/operator/extras/daemonsets.yaml`), the `--object
  tls-creds-…`/`--object authz-…` arguments must be present **at
  q-s-d startup** — they cannot be hot-added over QMP to the
  already-running server instance.
- PSK keys are loaded gnutls-style: a `keys.psk` file created by
  `psktool`, key material hex (`GNUTLS_PSK_KEY_HEX`,
  [crypto/tlscredspsk.c](https://github.com/qemu/qemu/blob/master/crypto/tlscredspsk.c)),
  see [QEMU TLS setup](https://www.qemu.org/docs/master/system/tls.html).
  Our build's `tls-creds-psk` object exposes `dir`/`username`/
  `priority`/… — no `keyid`-style inline-secret property (measured above).

### b. Kernel + nbd-client TLS — yes without any kernel TLS; PSK never

The issue's premise ("kernel >= 4.20 netlink `NBD_CMD_*` tlshk,
`nbd-client -O tls,psk=…`") is **contradicted by the evidence** — but
the conclusion still works in our favour:

- **The Linux kernel has never gained TLS support for NBD.** The
  decompressed lab-module `/lib/modules/5.14.0-687.60.1.el9_8…/
  kernel/drivers/block/nbd.ko.xz` contains *zero* TLS/PSK/handshake
  strings (only netlink plumbing plus the RHEL-specific
  `NBD_ATTR_BACKEND_IDENTIFIER`, which is what our `--identifier` flow
  uses — the same attribute documented in the
  [nbd-client(8) man page](https://www.mankier.com/8/nbd-client), "-i
  requires kernel 5.14 or newer"). Current upstream
  [drivers/block/nbd.c](https://github.com/torvalds/linux/blob/master/drivers/block/nbd.c)
  likewise has no TLS code. The generic in-kernel TLS handshake API
  (`net/handshake`, v6.4/6.5, consumed by NFSD via `tlshd`, cf.
  [LWN](https://lwn.net/Articles/896746) and
  [ktls-utils](https://github.com/oracle/ktls-utils)) was never wired
  into nbd. No `-O tls,psk` option exists at all.
- **Kernel support is not needed.** `nbd-client` implements TLS as an
  embedded userspace proxy, verified in our pinned commit's source
  (`nbd-client.c`, `crypto-gnutls.c`): after newstyle negotiation it
  sends `NBD_OPT_STARTTLS`, runs the gnutls handshake, then **forks a
  daemon whose only job is a select-loop copying between the TLS socket
  and a `socketpair`; the kernel receives the *plaintext* end of that
  socketpair** and configures the device from that fd (ioctl
  `NBD_SET_SOCK` or netlink `NBD_ATTR_SOCKETS` — either works). This is
  exactly how the [nbd-client(8) man page](https://www.mankier.com/8/nbd-client)
  documents it ("passing keys to kernel space … it isn't [possible]"),
  and the protocol-level rules are in
  [doc/proto.md](https://github.com/NetworkBlockDevice/nbd/blob/master/doc/proto.md).
  Consequence: **TLS works unchanged on our 5.14 RHEL kernel.**
- **nbd-client speaks TLS-x509 only; TLS-PSK does not exist anywhere in
  nbd** (grep `psk|preshared` over the tree at our pinned commit: zero
  hits). Its option surface (live `--help` in our container):
  `-x/-enable-tls`, `-F/-certfile`, `-K/-keyfile`, `-A/-cacertfile`,
  `-H/-tlshostname`, `-y/-priority`. `verify-peer` semantics: nbd-client
  treats a missing CA cert or hostname as *insecure* (source,
  `tlssession_new(…, !(cacert) || !(tlshostn), …)`) — we must pass
  `-A` and `-H` explicitly.
- Caveats from the same man page: TLS is incompatible with `-preinit`
  (we do not use it) and warns about swap-on-NBD deadlocks because
  `PF_MEMALLOC` protects the *plaintext* socketpair, not the wire
  socket (irrelevant to us — KubuSAN does not swap to NBD devices).
  `--connections 8` negotiates per socket, so a TLS attach forks one
  proxy daemon per connection (8 per export × consumer node).

### c. Interop issues and notes

- **Export scoping is impossible in qemu** (see a): `tls-authz` gates
  *connections* by DN/PSK-username before export selection. Acceptance
  item 3 ("a presented PSK/cert cannot open exports other than the one
  being attached") cannot be met with qemu primitives short of one
  NBD-server port per export with per-port creds/authz — rejected as
  cost. Defense-in-depth instead: cluster-CA-signed client certs +
  `authz-list` default-deny (non-cluster peers can't even finish the
  handshake) + the existing #317 NetworkPolicy containment + export
  names, which stay unguessable-but-unauthenticated **within** the
  cluster identity set. Documented deviation.
- **Hostname/SAN matching**: the client verifies the server cert
  against the host it dials (`tlshostname` defaults to the URI host,
  which in our URIs is what `NBDExport.Status.URI` carries). The cert
  plan must match that exactly (DNS vs IP SAN) — see Open unknowns.
- **PSK encoding traps** (why PSK would have been fragile even if the
  client had it): each ecosystem encodes key material differently —
  gnutls `psktool` writes a plaintext **hex** `keys.psk` (qemu loads
  `GNUTLS_PSK_KEY_HEX`; nbdkit documents the same hex file,
  [nbdkit-tls(1)](https://manpages.debian.org/trixie/nbdkit/nbdkit-tls.1.en.html)),
  while qemu `secret` objects take `raw`/`base64`
  (`QCryptoSecretFormat`,
  [qapi/crypto.json](https://github.com/qemu/qemu/blob/master/qapi/crypto.json)).
  The "base64url" hazard flagged in the issue was **not reproduced**
  against our stack and stays unverified — moot under the x509
  decision; re-check before any PSK tooling is introduced.
- **PSK is also the weaker code path security-wise**: gnutls's PSK
  key exchange kept producing CVEs — RSA-PSK timing side-channel
  (CVE-2024-0553, fixed 3.8.3), NULL-deref on a second ClientHello
  omitting PSK (CVE-2025-6395, fixed 3.8.10), and the 2026 fixes for
  RSA-PSK username NUL-truncation auth bypass and PSK rehandshake
  username comparison
  ([gnutls security advisories](https://www.gnutls.org/security-new.html)).
  Our shipped gnutls 3.8.14 post-dates all of these, but choosing x509
  avoids the whole class.
- **qemu NBD server CVE history**: several remote-DoS assert crashes in
  option/negotiation handling and a socket-close race (see the
  [Ubuntu CVE tracker for qemu](https://ubuntu.com/security/cves?q=qemu&package=qemu))
  — all long fixed before our 11.1.3 baseline; keep feeding the image
  the routine `dnf update` it gets today. CVE-2022-26495 (heap
  overflow in `NBD_OPT_*` parsing) hit the *nbd project's* server <
  3.24, not qemu and not our client.
- No deprecation affects `tls-creds-x509` or the authz objects.

### d. Alternatives for the (only) gap

The gap is "kernel client has no TLS-PSK" — the chosen design removes
the requirement instead of filling the gap (x509 through the embedded
proxy). For completeness, the fallbacks the issue asked to evaluate:

- **stunnel (or similar) per connection**: would work on any kernel,
  but it is strictly worse than what nbd-client already embeds — same
  userspace-proxy cost *plus* a second process and another TLS stack to
  ship, configure and monitor per connection. Rejected.
- **qapi-driven tunnel** (proxy exports through a second qemu
  instance): no product value, doubles the qemu attack surface, and
  qemu only has client-side TLS inside qemu binaries — the kernel
  device would still need a userspace terminus. Rejected.
- **Per-export authz via multiple server ports/creds objects**:
  technically possible (multiple `nbd-server-start` instances), cost is
  port management per export, cert explosion, and a QMP startup flow
  replacing the static `--nbd-server` argument. Rejected for now; the
  residual risk (export enumeration inside the cluster identity) is
  documented and matches the acceptance deviation above.

### e. Hook points in our tree (step-2 surface)

- **Server instance args**: `deploy/kubernetes/manager/node.yaml`
  (initContainer `qemu-storage-daemon` command, the `--nbd-server`
  block carrying `max-connections=$(KUBUSAN_NBD_MAX_CONNECTIONS)`) —
  add `--object tls-creds-x509,id=nbdtls,endpoint=server,dir=…` and
  `--object authz-list,id=nbdauthz,policy=deny` + rules here, plus the
  Secret volume mount. Regenerate
  `internal/operator/operands/manifests.yaml` via
  `hack/generate-operands.sh`; `deploy/operator/extras/daemonsets.yaml`
  mirrors by hand as usual.
- **Server export setup (no TLS change needed)**:
  `internal/common/nbd/server.go` `BlockExportAdd` (:163 ff.) —
  `block-export-add` carries no TLS fields because TLS lives on the
  server instance; QMP code stays as is.
- **Client attach command**: `internal/common/commands/commands.go`
  `NBDClientConnect` (:2037 ff.) — extend `nbdClient("--identifier",
  uri, "--connections", "8", "--name", host…)` with
  `-x -A/-F/-K -H` (or an `nbdtab` file), and keep the
  `/sys/block/nbdX/backend` URI forensics shape (add a TLS indicator
  to the URI written as `--identifier`, e.g. `nbdtls://…`-style, so
  `NBDClientBackend` comparisons stay exact).
- **Feature-flag precedent**: there is **no** `KUBUSAN_FEATURE_*`
  pattern; the house style is plain env vars read through
  `internal/common/config` — `KUBUSAN_DEV_LOGS` (boolean `== "true"`,
  config.go:363) and the tri-state-ish `KUBUSAN_AUTOEXTEND_DISABLED`
  (`strings.ToLower` switch, `internal/manager/node/autoextend/
  autoextend.go:133`). Propose **`KUBUSAN_NBD_TLS=disabled|enabled`**
  read in `internal/common/config/config.go`, consumed by the client
  (attach args) and reflected in the server manifest args; flip the
  default at a minor-version boundary per acceptance item 4.
- **Secret material**: one operand-reconciler-managed Secret (CA +
  server cert/key + client cert/key, mode 0400 mounts, server and
  client containers only — never CRs/events/logs); rotation hook point
  is the same operand reconciler path that already owns the
  `nbd-restrict` policy.

## Live probe log (read-only, 2026-12-14)

- `oc get nodes -o custom-columns=…`: three nodes, kernel
  `5.14.0-687.60.1.el9_8.x86_64`, osImage `Red Hat Enterprise Linux
  CoreOS 9.8.20261023-0 (Plow)`, cri-o `1.35.10-3.rhaos4.22`.
- `oc exec node-controller-manager-<id> -c qemu-storage-daemon --
  qemu-storage-daemon --version` → `version 11.1.3
  (qemu-11.1.3-1.fc45)`; `nbd-client --version` → `3.26.1-24-g87c5318`;
  `rpm -q gnutls qemu-img nbd` → `gnutls-3.8.14-1.fc45`,
  `qemu-img-11.1.3-1.fc45`, `nbd-3.27.1-2.fc45`; `ldd
  /usr/sbin/nbd-client | grep gnutls` → linked.
- `qemu-storage-daemon --help | grep -i tls` and `--object
  {,tls-creds-psk,tls-creds-x509,authz-simple},help` → outputs quoted
  in section a. QMP `query-qmp-schema` was **not** run: the container
  ships no socket client (`socat`/`nc`/`python3` all absent) and adding
  one would mutate the pod; the CLI object introspection reads the
  same QAPI.
- `oc debug node/iac-acm1 … nsenter -a -t 1`: `uname -r`;
  `/sys/module/nbd/parameters/` → `max_part`, `nbds_max` only;
  `xz -dc …/nbd.ko.xz | strings` → no `tls`/`psk`/`handshake` strings,
  but `NBD_ATTR_BACKEND_IDENTIFIER`, `backend_show`,
  `backend image doesn't match with %s`; `rpm -q --changelog
  kernel-core | grep -i nbd | grep -i tls` → empty; host has no
  `nbd-client`/`nbd` package. Decompressed module written only under
  `/dev/shm` and removed.

## Decision

**Kernel-path TLS with x509 client certificates — nbd-client's built-in
userspace proxy on the client, `tls-creds-x509` + `authz-list`
(default-deny) on the qemu server — gated by `KUBUSAN_NBD_TLS`, off by
default until the minor-version flip.** TLS-PSK is off the table for
the kernel client (does not exist, section b/c), and no kernel upgrade
is required (the proxy design is kernel-agnostic). The per-export
authorization goal is met only in the weakened, achievable form
(connection-level identity gate); the deviation and its residual risk
are stated in section c.

Implementation outline (step 2, mapped):

1. Operand reconciler generates/rotates `kubusan-nbd-tls` (CA, server
   cert/key with SAN matching what clients dial, client cert/key with a
   fixed cluster DN, e.g. `CN=kubusan-node`); mounts into the q-s-d
   container and the node-controller/csi-node containers
   (`deploy/kubernetes/manager/node.yaml`, `internal/operator/operands/`
   via `hack/generate-operands.sh`, `deploy/operator/extras/
   daemonsets.yaml`).
2. q-s-d command gains `--object tls-creds-x509,id=nbdtls,endpoint=
   server,dir=/etc/kubusan/nbd-tls/server` and `--object
   authz-list,id=nbdauthz,policy=deny,rules.0.match=<glob for the
   cluster DN>,rules.0.policy=allow` plus
   `…,tls-creds=nbdtls,tls-authz=nbdauthz` on `--nbd-server`, rendered
   under the flag.
3. `internal/common/config` gains `NbdTLSEnabled()` (pattern:
   `KUBUSAN_DEV_LOGS`); `commands.NBDClientConnect` appends
   `-x -A ca.crt -F client.crt -K client.key -H <uri host>` and keeps
   the backend-identifier forensics (TLS-indicator suffix on the
   identifier, exact-match disconnect logic preserved).
4. Rollout order (mandatory TLS on the server, section a): clients
   first, then servers, because enabling server TLS rejects every
   plaintext *re*connect. Existing attachments survive a server-side
   flag flip until their socket closes; a q-s-d restart (the flag flip
   itself) drops live exports, so the cutover must ride the existing
   drain handshake (`internal/manager/node/activation_handoff.go`) —
   drain exports → flip → let clients reconnect over TLS; the bounded
   reconnect window is documented against the docs/8 stale-connection
   lesson.
5. Verification canon (acceptance step 5): mount-rwx + vm-live-migration
   PASS over TLS on the ocp4bm trio; negative: `nc`/plaintext
   `nbd-client` refused (`NBD_REP_ERR_TLS_REQD`), foreign-CA cert
   refused by authz; throughput note for the proxy overhead (8 proxy
   daemons per export × consumer, select-loop copy — measure against
   the plaintext baseline).
6. Docs flip: SECURITY.md "known exposure" → shipped posture, docs/2
   NBD data path updated (its "unauthenticated" paragraph gets the
   TLS flag description), this record marked DONE.

Open unknowns for step 2 (measure before coding):

- What exactly do `NBDExport.Status.URI` hosts contain (pod IP vs node
  FQDN) — decides DNS vs IP SAN on the server cert, since `nbd-client`
  verifies against the dialed host by default.
- Behaviour of TLS + `--connections 8` + `--identifier` netlink path
  end to end on the RHEL netlink backport (one proxy per connection;
  proxy-daemon lifecycle under our `nsenter --net` + `timeout` wrapper,
  and what a proxy death looks like to `NBDClientReachable`).
- gnutls priority-string floor both ends actually negotiate (Fedora
  system policy vs `-y NORMAL` in the container; prefer TLS 1.2+ per
  the protocol doc without breaking either side).
- Exact DN/CA tooling for the operand reconciler (certtool vs Go
  `crypto/x509`) — Go generation is preferred so rotation stays a
  reconcile, no new binary in the image.

## Step 2 status (implemented; this branch)

The decision above is implemented behind `KUBUSAN_NBD_TLS` (default
`disabled`; flip planned at a minor-version boundary):

- **Client** (`internal/common/config` gate,
  `commands.NBDClientConnect`): with the gate on the attach appends
  `-x -A/-F/-K <mounted key material> -H nbd.kubusan.internal` and
  writes the `nbdtls://` scheme as the `/sys/block/nbdX/backend`
  indicator (API URIs keep `nbd://`; disconnects accept both spellings
  across a flip).
- **Server / operand** (`internal/operator/operands/nbdtls.go`): the
  reconciler generates the CA + server + client key material with Go
  `crypto/x509` (open unknown 4: no new binary) into the Secret
  `kubusan-nbd-tls`, and converges the node workload toward
  `--object tls-creds-x509` + `--object authz-list,policy=deny` with
  the client DN allowed, wired onto `--nbd-server`; the flip itself
  rides the drain handshake (implementation item 4).

Open-unknown resolutions:

1. **URI host** (measured in `nbd.StartExport`): `NBDExport.Status.URI`
   carries the server **pod IP** (`config.PodIP`), which is dynamic per
   pod instance and unknowable to the cluster-wide operand — so the
   server cert carries the static DNS SAN `nbd.kubusan.internal` and
   the client pins that name with `-H` against the dedicated cluster
   CA.  The binding strength is unchanged: only a CA-signed key
   completes the handshake.
2. **Reachability under TLS**: `NBDClientReachable` needs no change —
   TLS terminates in the userspace proxy and the kernel device keeps
   its plaintext socketpair endpoint, so the EIO-vs-timeout
   classification is transport-agnostic.  A handshake failure at
   *connect* time is a clean non-zero exit (the timeout wrapper bounds
   it; position-pinned by a test).
3. **Priority string**: left at the shipped Fedora system policy on
   both ends (same image ⇒ same policy; the two negotiate whatever the
   host baseline is, TLS 1.2+).  No `-y`/`priority=` override is set —
   measuring the negotiated floor belongs with the live verification
   below, not before it.
4. **CA tooling**: Go `crypto/x509` (P-256), as preferred above.

**Still open before #374 closes** (the "verification canon", item 5):
the live mount-rwx + vm-live-migration PASS over TLS on the ocp4bm
trio, the negative proofs (`nc`/plaintext refused with
`NBD_REP_ERR_TLS_REQD`, foreign-CA cert refused by the default-deny
authz), the proxy-overhead measurement, the live rollout of the flip
over the drain handshake, and expiry-driven key rotation (today the
material is create-if-missing; rotation is a delete-and-regenerate
runbook).

## Live cutover verification (2026-12-15, ocp4bm trio, image v0.22.2-rc9)

Phase B ran the canon with the gate enabled (kustomize install: the
documented node.yaml escape hatch).  Outcome: **the flip does not
survive verification — enablement is blocked on issue #428**, and
the gate ships `disabled`.

PROVEN live:

- the flip converges the node workload to the TLS shape and rolls
  qemu-storage-daemon through the drain handshake with zero write
  errors on a live O_DIRECT writer (`flap.err` = 0 across the rollout);
- the Secret generates, and regenerates after deletion (the
  delete-and-regenerate rotation runbook works) with live plaintext
  connections untouched;
- `nbd-restrict.yaml` containment still holds as documented (only
  host-originated flows reach 10809 — probes from ordinary pods never
  arrive, which invalidates any pod-side wire proof; all negatives
  below ran from the host).

BLOCKED (#428): no TLS attach ever establishes. `nbd-client -x -A -F
-K -H` fails in option negotiation (`Negotiation: ..Error: Unable to
read reply.`) on loopback and cross-node; qemu 11.1.3 logs `option
negotiation failed: TLS handshake failed: Peer has terminated the
connection`; an `openssl s_client` reference from a node host shows
the listener answering a TLS ClientHello with plaintext bytes — the
two ends do not speak the same TLS sequence, so the canon tests
(mount-rwx, vm-live-migration) cannot run over TLS and the negative
wire proofs cannot terminate meaningfully.  §b's "userspace proxy,
kernel-independent" claim was measured from `--help` text only; the
live measurement now contradicts it and belongs to #428.

## Root cause of the Phase-B failure (#428, fixed on branch fix/nbd-tls-authz-dn)

The ocp4bm Phase-B runs failed every TLS attach with the qemu server
log line

    negotiation failed: TLS x509 authz check for O=kubusan,CN=kubusan-node is denied

(1044 occurrences in the canon4 node-controller diagnostics).  Two
facts combine:

1. qemu's `authz-list` compares the FULL peer DN verbatim
   (`authz/list.c`, `g_str_equal(rule->match, identity)`; the glob
   fallback only fires for match strings containing wildcards).
2. The generated client certificate carried the subject
   `CN=kubusan-node, O=kubusan` — the leaf helper attached the
   Organization to every leaf — while the injected allow rule is
   `match=CN=kubusan-node` (a multi-RDN match string cannot even be
   written: qemu's keyval parser splits rule properties on commas).
   Every attach therefore fell into the default-deny policy.

Wire proof in the lab (qemu 11.1.3 `qemu-storage-daemon`, the shipped
nbd-client 3.26.1-24-g87c5318): with the production authz form
(`policy=deny,rules.0.match=CN=kubusan-node`) a client certificate
whose subject is EXACTLY `CN=kubusan-node` completes STARTTLS + x509
verification and serves I/O; `O=kubusan,CN=kubusan-node` is denied
with the very production error line above.  Side findings from the
same spike, recorded so nobody re-chases them: STARTTLS (not wrapped
TLS) is what BOTH the qemu server and our pinned nbd-client speak —
`--nbd-server`/QMP `nbd-server-start` reject `tls-auth` outright, and
earlier "wrapped vs STARTTLS" theories were artifacts of (a) the test
image's ancient nbd 3.25 client and (b) per-node PKI in the spike
itself (node-local CAs never trust each other).

The fix: the client leaf is generated with the single-attribute
subject (no Organization), the unit assertion now includes
`Organization`, and `ensureNbdTLSSecret` self-heals stored Secrets
whose client certificate predates the fix — re-signing the client
pair under the EXISTING CA, which needs no q-s-d restart because the
server re-runs the authz check per connection against unchanged
material.

## Live cutover verification 2 (v0.23.1-rc1, 2026-12-15, ocp4bm trio) — GREEN

With the authz-DN fix (#441) the full cutover passed on `v0.23.1-rc1`:

- Gate flip on a live cluster generated the Secret (client subject exactly
  `CN=kubusan-node`, verified against the cluster CA); the node workload
  rolled to the TLS form over the drain handshake, all pods `2/2 Running`.
- `t/mount-rwx.sh` PASS and `t/vm-live-migration.sh` PASS over TLS
  (suite exit 0 each; evidence `~/tmp/kubusan/phaseC/`).
- Negative wire proof from a host-network pod: plaintext `NBD_OPT_GO`
  answered `NBD_REP_ERR_TLS_REQD` (0x80000005) — plaintext is refused;
  foreign-CA/DN clients denied by the authz-list (see #428).
- Self-heal observed live: a kustomize redeploy briefly without the gate
  let the Secret disappear (stuck `FailedMount`); re-enabling the gate
  regenerated it and the node pods recovered without a rollout.

Kustomize escape-hatch caveat, stated once more: the TLS argument form in
`node.yaml` requires BOTH the Secret and a maintainer of it — either the
operator running with `KUBUSAN_NBD_TLS=enabled` or manual Secret
lifecycle. A node workload referencing the Secret while the gate is off
will fail `FailedMount`, which is loud and correct, but worth knowing
before flipping.

## Cluster configuration singleton (issue #442)

The runbook flip got a first-class API: the cluster-scoped
`KubusanConfig` singleton named **`kubusan`** with
`spec.nbdTLS: enabled|disabled`.  The operand pass (60 s) resolves the
gate in this precedence:

1. `KUBUSAN_NBD_TLS` **explicitly set (non-empty) on the operator
   process** wins — the escape hatch for headless installs keeps the
   exact #374 contract;
2. else the singleton's `spec.nbdTLS` (`enabled` is the only enabling
   value, spelled identically to the environment's);
3. else `disabled` — an absent CR, an absent CRD, or an install whose
   operand RBAC deliberately does not grant sight of the CR (a
   permanent Forbidden; the byte-identical pre-CR path).

An **unreadable** singleton is none of these (issue #555): "fail closed
toward plaintext" was fail-OPEN toward plaintext for an enabled
installation — a transient read blip converged a serving TLS node
DaemonSet back to plaintext.  A transient gate-read failure instead
makes the pass *uncertain*: the node workload is dropped from the pass
(the live object keeps its last confirmed template), the error fails
the pass (10 s retry), and the conditions report `InputUncertain`.

Enabling from the CR drives the identical machine as the environment
did: the Secret `kubusan-nbd-tls` is generated (or adopted — the #441
self-heal path is untouched), the node workload converges onto
`tls-creds-x509` + default-deny authz, and the injection still writes
`KUBUSAN_NBD_TLS=enabled` **into the node pods**, so the attach side
reads exactly the variable it always read.  The flip stays disruptive
the way every operand rewrite is: node workload rollout over the drain
handshake, plaintext refused afterwards.

The pass reports at the END of the pass (issue #555 — stamping before
apply was the lie), separating three truths on the singleton: an
`Available` condition for the REQUESTED gate (reason `Reconciled` when
the CR is in charge, `EnvironmentOverride` when the operator's own
environment shadowed the spec, `Unknown/InputUncertain` for an
unreadable input), `NBDTLSApplied` for whether the node workload
operand converged (causes: `SecretUnavailable`,
`ManifestInjectionFailed`, `ApplyDeferred`, `WorkloadAbsent`,
`UnmanagedWorkload`), and `NBDTLSReady` for whether the live
DaemonSet's own status proves the current template rolled out
(`observedGeneration` caught up, every desired pod updated, none
unavailable — the lockd-coverage evidence idiom).
`status.effectiveNBDTLS` — the EFFECTIVE transport — reports `enabled`
only while that rollout evidence is current; while a flip converges or
the inputs are uncertain it keeps its last confirmed value.  The
stamped `observedGeneration` is the generation the gate was RESOLVED
from, so a spec write racing the pass stays visible as pending.
Steady state writes nothing (no per-pass status churn, no events).

**GUI** — two surfaces, one contract.  (1) *Operators → kubusan-operator →
Instances → Create KubuSanConfig*: the console form generated from the
CRD (and seeded by `alm-examples` with the only valid name, `kubusan`)
offers **NBD data path TLS** as an enabled/disabled dropdown right after
install — OLM CSVs have no `requiredCRs` anymore (removed from the CSV
schema), so the instance form is the install-time option.  (2) *Cluster
configuration* (web-console route `/cluster-configuration`; console
4.22 ships no nav link for it — the Instances tab above is the linked
entry point) → *KubuSAN* → **NBD data path TLS**: the console-plugin
switch writes `spec.nbdTLS` through the signed-in user's own session (the plugin
keeps its zero RBAC; the console's access reviews render it
disabled/read-only for users who cannot `update` `kubusanconfigs`),
confirms the honest consequences first (workload rollout over the
drain handshake, plaintext refused afterwards — resp. TLS clients
refused when disabling), and shows the applied value next to the
wish, flagging an environment override or a still-pending operand
pass.  Enabling from a cluster without the singleton creates it;
disabling from that state is a no-op the switch does not offer.

