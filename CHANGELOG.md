# Changelog

All notable changes to this project are documented in this file.
The format is based on [Keep a Changelog](https://keepachangelog.com/).

## [Unreleased]

(emptied — v0.25.14's and v0.25.15's entries were recorded with the
v0.25.15 cut; the v0.25.14 release commit itself carried no CHANGELOG
section, corrected here.)

## v0.25.15 — 2026-12-29

The capability level is now **Full Lifecycle**: all five Day-2
scenarios of docs/14 passed in this release's acceptance round on the
OCP 5.0.5 trio (docs/10, image acc02515), which is the flip condition
of issue #483 — declarative node maintenance, rebalance over the
drain handshake, and the fenced dead-node takeover are no longer a
design claim but a validated one.  The wizard grows the capacity
reserve knobs, and the capacity admission now reads what the wizard
writes.

### Added

- **Capacity reserve knobs on the wizard** (issue #663):
  `spec.tuning.reserveFloorGB` (default 10 GiB),
  `spec.tuning.reservePct` and `spec.tuning.forecastWindow` (both
  default off) expose the existing reserve/forecast mechanics on the
  `KubuSanStorage` CR the installer's wizard writes, so a capacity
  policy no longer needs raw env edits on the driver workloads.
  Console Advanced section pre-fills 10 GiB and writes only
  deviations.

### Changed

- **The capacity admission reads KubuSanStorage CRs directly**
  (issue #663 follow-up): per-term precedence CR > env > default,
  oldest CR wins the tuning, a declared zero window disarms the env
  window.  This corrects v0.25.15-alpha thinking that injected the
  knobs into the CSI-controller deployment — that Deployment is
  installer property and the operator never converges it, so wizard
  values could never reach the admission (the CR read is deployment-
  independent and live by construction).

### Fixed

- **Write-rate PV query names its VG** (issue #662): on a shared VG
  with lvmlockd, `pvs --devicesfile <vg>` answered an empty PV list
  (label-scan error, exit 0), so the rate recorder read "no PVs"
  every pass and the #652 forecast term failed open permanently;
  the query now selects `vg_name=<vg>` explicitly, with the argv
  shape pinned by a unit test.

## v0.25.14 — 2026-12-29

Capacity intelligence release: a fleet capacity floor refuses
provisioning below the reserve, the forecast gains a write-rate term
(disabled by default), conditions resolve their runbook themselves,
and the release tooling learned to keep the OLM replaces edge at the
hub channel head.  Accepted by the first zero-failure full-suite
canon (36/0/8, docs/10, image acc02514).

### Added

- **Cluster capacity floor** (issue #641): provisioning that would
  drive a thin pool below the reserve is refused with a verdict
  naming the blocking request; `lvs` free-space parsing hardened
  (issue #650).
- **Write-rate forecast term** (issue #652): the autoextend forecast
  window can weigh the measured fleet write rate
  (`writeRateBytesPerSec` status, per-node `vgWriteRateBytesPerSec`);
  off unless `KUBUSAN_FORECAST_WINDOW` is set, so this release's
  acceptance proves the zero-interference default.
- **Correlated conditions** (issue #484 gap 3): a condition resolves
  its runbook from itself, the cluster `Configured`/`Setup` verdicts
  point at their metric gauges, and the node's HostIDMismatch and
  DeviceError verdicts cross-reference each other.

### Fixed

- **Thin-pool delete no longer wedges on the finalizer** (issue #647).
- **NBD auto-reconnects count on the recovery route** (issue #645)
  and `kubusan_vg_*` gauges emit from every node that sees the VG
  (issue #646).
- **Test races cleared** (issue #648): the snapshot `activeOnNode`
  poll and the coherent zero-EIO ledger read end the two known
  lab flakes.
- **The release cut keeps the OLM replaces edge instead of dropping
  it** (issue #653): a flagless `release.sh` run silently removed the
  committed CSV's `spec.replaces` (the generator only writes an edge
  when told), failing the CI bundle-sync pin the next olm_verify run;
  the cut now inherits the committed edge by default and only ships
  chainless when the committed CSV is chainless.  Every cut also
  prints the current channel head of both hub publication targets
  (operatorhub.io and the prod copy of `operators/kubusan-operator`)
  and warns when the edge no longer sits at a head — the v0.25.13
  hub PR had to re-point `v0.25.10 → v0.25.12` manually because
  operatorhub.io had merged in between (the hub `orange` job prunes
  superseded heads deterministically).  `release.sh --check-replaces
  VERS PREV` reruns the verdict standalone; an unreachable hub only
  warns, the cut proceeds offline.  docs/6 Step 4 carries the
  checklist lesson: the edge names the channel head of the target
  publication, never a fixed older version.

## v0.25.13 — 2026-12-29

Day-2 release: declaring what should happen to a node now works
(declarative node maintenance with a fenced force path), the driver
explains itself (usage metrics, CR events, conditions that name their
metric series, a runbook-grade alert set that was proven firing live),
and a persistent host_id mismatch self-heals instead of stalling the
lockspace forever. Accepted by the first full-suite round on the
OCP 5.0.5 trio (docs/10, 2026-12-28/29).

### Added

- **Declarative node maintenance** (issue #483): the new
  `KubuSanNodeMaintenance` CRD states a node's maintenance intent;
  the operator moves pool activations and their volumes off the node,
  parks the request in `Blocked` (with an event) while a thin pool is
  still in use there, resumes when the blocker clears, and converges
  to `Done`.  A cluster-side relocation initiator turns pool moves
  into declarative objects (issue #629), and a fenced-node force path
  with `WaitingLeaseExpiry` sequencing covers the node that no longer
  answers (issue #630).  Live-verified on OCP 5.0.5 including the
  block/deny and resume flows (`tests/t/node-maintenance.sh`).
- **Day-2 observability** (issue #484): the autoextend poll now
  exports thin-pool and VG usage gauges; terminal failures and
  recoveries are told as Events on the CRs; shipped conditions carry
  the name of the metric series that explains them; the alert set is
  runbook-graded (`runbook_url`), extended with the NBD and lockd
  series; and `tests/t/alert-fire.sh` live-fires every shipped alert
  rule on a real cluster — deliberately feature-gated, so it runs in
  its own demo rounds, not in every acceptance run (9/15 alerts
  observed firing, each non-fire mechanically explained, docs/10).
- **Console**: alert severities drive the Overview status-card icon
  and subtitle.
- **Docs**: the capability-level ladder with its flip register, a
  design draft for declarative day-2 operations, backup positioning
  versus Velero/restic with the snapshot-restore recipe (docs/16),
  and the HostIDMismatch runbook's escalation section (docs/15).

### Fixed

- **A persistent host_id mismatch self-heals**: the node that finds
  its on-disk sanlock registration disagrees with the reservation
  escalates to deleting its own lockd pod, which re-registers against
  the shared lockspace — the mismatch that previously needed manual
  surgery (and wedged an entire acceptance round) now resolves within
  the escalation sequence, with the evidence channel documented in
  the runbook (issue #637).
- **Console dist flake**: webpack >=5.107.2 plus a re-recorded dist
  end the contenthash drift that flopped the plugin-dist selftest in
  CI (issue #624).

## v0.25.12 — 2026-12-25

Multi-node truth release: cross-mode clone/restore and bare linear
block volumes now work on real multi-node clusters (both were invisible
on the single-node CI), the recreated-volume fencing closes the
sanity-suite hang, and the release cut is finally bound to the
recorded compatibility matrix.

### Fixed

- **Cross-mode provisioning completes on multi-node clusters** (issues
  #611, #616): cloning or restoring into a linear target from a thin
  source no longer wedges.  The temporary source blob and the data
  copy now run on the node that holds the thin pool active (the
  linear executor alone picked the wrong node once the roles
  differed; the thin branch had always pinned this), and the executor
  releases the freshly created target's activation before publishing
  it, so the population node's sanlock-guarded `lvchange` no longer
  hits "locked by other host" (verified live end-to-end on a
  three-node OCP 5 lab, including the bare-block landing below).

- **Linear raw-block volumes start and unstage again** (issue #617):
  NodeStageVolume stages a block volume by symlinking the staging path
  onto the volume's device, and every later re-validation of that path
  (re-stage, NodePublishVolume, NodeUnstageVolume) confined it to the
  kubelet root with the #411 exception for the driver's dm namespace.
  A linear-mode volume has no dm wrapper - its device is the bare LVM
  path `/dev/<vg>/<lv>` - so the driver rejected its own staging
  symlink with "leads outside the kubelet root through a symbolic
  link": pods never started (FailedMapVolume) and unstage failed at
  the same check, leaking the LinearLv (suite leak-check, OCP5
  pvc-dffc269d).  Confinement now excuses the symlink hop that lands
  exactly on the request volume's own `Status.Path` - device-scoped,
  narrower than the dm-prefix exception - so the thin path is
  untouched and any other escape keeps the #302 refusal.

- **A late provisioning retry cannot wedge a recreated volume**: the
  sanity-suite hang where a `CreateVolume` never returned - a thin
  pool's lvcreate retry landed after the deletion flow had removed
  thin LV and pool, the provisioner recreated the Volume CR under the
  same name, and the deletion tail's lvremove-by-name then tore out
  the pool the recreated CR's Available condition pointed at - is
  closed by fencing both passes against the CR generation (UID): the
  create pass contradicts its object against the API server before
  lvcreate and stamps Available only on its own generation, every
  pool LV carries its creator's generation tag (adopted pools are
  re-stamped before Available), and the deletion tail refuses both to
  lvremove an LV whose tags prove a newer generation and to strip a
  successor's finalizer. Deterministic race tests replay the lab
  timeline: the old request can neither poison nor remove its
  replacement, which reaches Ready on its own (issue #548).

### Changed

- **The release cut is bound to the recorded compatibility matrix**
  (issue #566): `release.sh` gained a release matrix gate next to the
  acceptance gate.  The canonical Mode matrix in docs/12 now carries a
  machine-checked "Today's behavior (released vX.Y.Z)" record stamp,
  and the cut refuses to proceed when that stamp names neither the cut
  version nor the predecessor release (it had lagged eight releases
  behind at v0.25.11 — the very defect #566 describes) or whenever
  docs/1's install-guide matrix contradicts the docs/12 canon on their
  shared cells — a contradiction fails every mode including
  `--dry-run`.  Re-stamping belongs to the acceptance round in docs/10
  that re-validates the rows, never to the version bump;
  `--matrix-override` approves an exception loudly and
  `tests/lib/release_matrix_test.sh` selftests the gate offline via
  the new `--check-matrix` verdict mode.

## v0.25.10 — 2026-12-21

Data-integrity and status-truth release: an unobserved Retain volume
can no longer be reclaimed, the NBD TLS status reports what was
actually deployed, and an OLM install finally learns the operand image
from the CSV itself.

### Fixed

- **A Retain volume survives an operator outage**: the abandoned-CR
  reclamation remembered that it had seen a PV (issue #308), but a PV
  that was created and deleted entirely while the operator was down -
  the documented way of keeping a Retain asset - left no evidence at
  all, and the aged absence record then deleted the Volume CR and the
  kept data with it. The provisioning contract now persists the
  binding intent: `CreateVolume` stamps a birth record atomically with
  every new CR, observations advance an unbroken PV-absent chain that
  is only creditable within one continuously running cluster-manager
  lifetime, and the aged delete requires that chain. Volumes whose
  intent cannot be proven - legacy CRs, chains across an unobserved
  outage, self-contradictory stamps - are never deleted; the sweep
  warns `AbandonedVolumeCrIntentUnproven` until an operator recreates
  the PV to keep or sets `kubusan.io/pv-observation=admin` to reclaim
  (docs/1, "Keeping a Retain volume") (issue #568).
- **The CSV delivers the operand image to the operator**: the bundle
  generator relied on OLM turning `spec.relatedImages` into a
  `RELATED_IMAGE_KUBUSAN` environment variable - OLM treats that field
  as catalog metadata and never injects it, so an OLM install only
  found the operand through the image baked into the operator binary.
  The generator now writes an explicit `RELATED_IMAGE_KUBUSAN` env
  entry onto the operator container alongside the `relatedImages`
  metadata (live-verified in the shipped bundle), pinned by generator
  tests that check the env, not just the spelling (issue #551).
- **NBD TLS status reports the transport, not the wish**:
  `status.effectiveNBDTLS` was stamped from the resolved gate before
  anything was applied, a Secret failure applied the plaintext node
  template while status said Enabled, and a transient discovery or
  config read failure converged an enabled install toward plaintext.
  The status is now written at the end of the operand pass from what
  the pass actually achieved - `NBDTLSApplied` tracks the node pod
  template, `NBDTLSReady` the DaemonSet rollout evidence, and
  `effectiveNBDTLS` says `enabled` only with current proof; a failing
  pass preserves the last confirmed transport instead of reverting to
  plaintext (issue #555).

### Testing

- **An OLM upgrade verdict now means the operands serve storage**:
  `tests/olm-upgrade.sh` verifies the deployed artifact fleet against
  the candidate (registry-derived digest, deadline-polled roll-out,
  serving-node digest pin), proves old and new volume round-trips
  across the upgrade, and carries a planted negative control - a
  forced stale node DaemonSet the verifier must reject - so a green
  PASS is machine-proven to be fail-able. Suite verdicts went through
  the same lens: one eligibility engine, identity-checked deploy
  readiness, honest release verdicts (issues #562, #563; the round
  also surfaced and fixed nine runner sampling/timing defects
  #580-#593 along the way).

## v0.25.9 — 2026-12-21

Urgent virtualization patch: KubuSAN now works with OpenShift
Virtualization out of the box.

### Fixed

- **VM boot images import by themselves again**: CDI creates an empty
  StorageProfile for drivers it does not recognise, so the golden-image
  DataVolumes (RHEL, Fedora, CentOS, Ubuntu) could not resolve their
  access modes - every import failed with `ErrClaimNotValid` and a
  fresh KubuSAN + OpenShift Virtualization install could not create a
  single VM from a boot source. The operator now merges KubuSAN's
  claim property sets into the StorageProfile of every class it
  serves; the first (default) entry is ReadWriteMany/Block, so new VM
  volumes no longer land on RWO, and administrator-added entries are
  preserved (uninstall leaves the profiles, they stay CDI's objects)
  (issue #570).

### Testing

- The clone/snapshot isolation checks in the suite were inert (`! cmp`
  under `errexit` can never fail); the shared `assert_differ` accepts
  only a real difference, with an offline selftest and a CI gate
  (issue #559).

## v0.25.8 — 2026-12-20

Eighth patch of the 0.25 series - the OperatorHub listing went live
with it, and the install docs lead with it.

### Fixed

- **Stale sanlock lockspaces self-heal for real**: the previous heal
  swallowed the VG name (`lvmlockctl --force` takes an argument, not
  a flag), used an unescaped dm carrier name and never verified the
  result. Clearing now runs `--drop`, escapes the dm name
  (`-` to `--`) and post-verifies, so escalation fires exactly when
  clearing did not happen; a reused LUN holding a dead lease is
  onboarded without operator hands-on (issue #491).
- **Docs**: the OperatorHub install path leads Getting Started (the
  listing is live), with Step 1A/1B/1C for hub / own catalog /
  kustomize and the Prerequisites block before the Quickstart
  (issues #547, #550).

## v0.25.7 — 2026-12-19

Seventh patch of the 0.25 series: wizard polish from the maintainer's
live click-through, plus two operator robustness fixes.

### Fixed

- **Post-create link works again**: the confirmation box's link went
  to a console route OCP 4.22 does not serve. The box now resolves
  the operator's ClusterServiceVersion from the namespace and links
  its instances view; where that is unreadable (kustomize installs)
  it names the console menu instead of a dead link (issue #528).
- **"Devices" section heading renders bold** like every field label
  (the console's global styles flattened it) (issue #542).
- **Console dashboard per volume group**: the capacity table reports
  one row per managed volume group, and the fill graph shows one
  used-share area per group - previously several volume groups were
  summed into one figure (issue #541).
- **Foreign install namespaces no longer deadlock the operand**: a
  Forbidden on the install namespace's PSA labels (the operand's RBAC
  is pinned to the two supported namespaces) now degrades with one
  warning event and continues deploying everything else instead of
  retrying the aborted pass forever (issue #497).
- **Stale sanlock lockspaces self-heal**: a reused LUN carrying lock
  registrations of a dead cluster made every setup verb fail with
  "Global lock failed: error -218" indefinitely. Ghost lockspaces
  (metadata gone here, unseen by every fresh node report) are now
  cleared automatically, with events; live or unknown locks are never
  touched (issue #491).

## v0.25.6 — 2026-12-19

Sixth patch of the 0.25 series: the console dashboard for hub
installs, and one wizard layout fix.

### Added

- **Operator installs ship the console dashboard** (issue #495):
  Observe → Dashboards gains the KubuSAN panels from an OperatorHub
  install - the ConfigMap was previously a manifest-only optional
  step. The operand now owns it the same way it owns the console
  plugin: kept current while the operator runs, removed when the
  operator is uninstalled, untouched on plain Kubernetes.

### Fixed

- **Wizard spacing, for real** (maintainer UAT on v0.25.5): every
  description at the top of the setup wizard followed a blank line
  because the form's grid gap sat between control and text. Each
  logical field is now one grid slot: the help text hugs its control,
  multi-line copy stays tight, and the blank line separates fields
  only.

## v0.25.5 — 2026-12-19

Fifth patch of the 0.25 series: one console-integration fix, no
behavior change otherwise.

### Fixed

- **The console plugin now activates only once it answers** (issue
  #531): a fresh install registered the plugin with the console while
  the plugin pod was still pulling its image, so the console listed a
  plugin "without status" (and logged connection-refused every 15 s)
  for the whole pull window - maintainer-observed twice. The
  registration now waits for a Ready replica, so the KubuSAN nav item
  appears exactly when the wizard behind it works.

## v0.25.4 — 2026-12-18

Fourth patch of the 0.25 series: the last two wizard findings of the
live UAT rounds.

### Fixed

- **Create requires a device when the volume group still has to be
  built** (issue #527): a fresh volume group plus the onboarding
  authorization needs at least one device, and a fresh volume group
  without the authorization is refused at any device count — both
  otherwise produced a setup nothing can ever provision. An EXISTING
  volume group keeps the zero-device declaration legal. The gate
  runs before any request and names itself under the Devices section.
- **Confirmation link lands on the operator's Instances view**
  (issue #528): the CR list route of the previous fix is not a
  console route on OCP 4.22 either (live-verified). The link now
  opens the managing ClusterServiceVersion's instances page, derived
  from the created resource's OLM ownership annotation, with an
  honest fallback to the namespace's Installed Operators page.

## v0.25.3 — 2026-12-18

Third patch of the 0.25 series: one console polish fix, no behavior
change.

### Fixed

- **Wizard description spacing** (UAT round 2): help text now sits
  directly under its control instead of behind a blank-line gap (the
  two-line TLS copy no longer tears apart), while the deliberate
  blank line separating one field from the next is preserved -
  inside the collapsed tuning section it is the only structure the
  reader has.

## v0.25.2 — 2026-12-18

The second patch of the 0.25 series, from the maintainer click-through
of v0.25.1: three console findings fixed, no data-path change.

### Fixed

- **The console integration stays armed at zero KubuSANStorage**
  (issue #517, reversing issue #469): deleting the LAST
  `KubuSanStorage` CR no longer releases the console plugin. The live
  v0.25.x UAT rounds confirmed twice that the release-on-last-CR took
  away exactly the UX needed next — the KubuSAN page and wizard are
  how a replacement setup gets created, and recovery took a CLI
  marker deletion plus a rollout restart. Zero CRs is now the normal
  empty state the page answers with its create CTA; the integration
  releases only with the operator itself (its shutdown hook, plus the
  documented manual belt for RBAC-first teardowns). The
  `kubusan.io/console-integration` marker machinery is retired: a
  leftover marker from a v0.25.x install — including the
  install-scoped `released/<uid>` grammar of issue #508 — is ignored
  and opportunistically cleared by the enabler.

- **Setup wizard preflights Create** (issue #520): the resource name,
  the volume group's claim by another setup, and existing generated
  StorageClasses that diverge from the form are now checked BEFORE
  anything is created - a hit is an in-place error and nothing is
  written. Reusing a resource name with a different vgName used to
  create the CR first and warn afterwards, leaving the setup's 1:1-
  named classes provisioning from the old volume group. Equivalent
  classes still adopt silently (issue #510).
- **Wizard readability and placement** (issue #518): clickable control
  labels are bold, the "Advanced (tuning)" section sits at the END of
  the form (common path first), the confirmation link opens the
  console's actual custom-resource list route instead of an empty
  view, and the class-conflict warning names the way out (a new
  resource name generates its own classes).

### Docs

- Getting Started now tells the admin to wait for the KubuSAN nav
  item after an operator install before using "Create" (issue #519) -
  during the console's rollout window the button still lands on the
  generic CRD form.

## v0.25.1 — 2026-12-18

Patch of the 0.25 series; it is the **shippable** artifact of that
round: v0.25.0 was tagged and its image published, but no bundle ever
reached Quay or OperatorHub, so this cut keeps `replaces:
kubusan-operator.v0.24.1` (an edge to 0.25.0 would strand catalogs on
a never-published bundle) and carries everything from the v0.25.0
section below plus the console-UAT round of the same day:

### Fixed

- **OperatorHub installs pre-select `kubusan-system`** (issue #485):
  the CSV now carries `operatorframework.io/suggested-namespace`;
  OwnNamespace-only alone left the console namespace dropdown empty
  with a manual "Create Project".
- **The console-integration "released" marker is install-scoped**
  (issue #508): it now stamps the identity of the running install, so
  a leftover marker from an uninstalled release can no longer hold a
  fresh install's console integration down until an admin hand-creates
  a KubuSANStorage CR.
- **The setup wizard adopts equivalent StorageClasses** (issue #510):
  recreating a setup whose generated classes still exist no longer
  warns "creation failed"; genuine parameter conflicts name the
  diverging fields.

### Changed

- **The setup wizard shows the tuning knobs again** (issue #509): an
  "Advanced (tuning)" section pre-fills metadataSize and the
  `spec.tuning` knobs with their defaults and states each default in
  the help text; only deviations are written to the CR. The CRD field
  descriptions name the defaults too (single source).
- **relatedImages parity is proven, not assumed** (issue #506): every
  generated bundle - final or prerelease - carries the operand
  `relatedImages` entry, pinned by generator selftest and a
  committed-CSV test; the rc-bundle image-parity gap that bit the lab
  during this round cannot silently return.



v0.24.0 and v0.24.1 shipped without sections here (their auto-generated
GitHub release notes remain accurate); this entry covers v0.25.0 only.

### Added

- **TLS choice in the storage-setup form (issue #488).** The console's
  "Create Storage Setup" flow now offers the NBD data-path encryption
  as an option: ticking it writes the `kubusan` `KubuSanConfig`
  singleton (`nbdTLS: enabled`) as part of the same submit, before the
  storage is created; the wizard never turns TLS off — flipping back
  stays the confirmed Cluster-configuration toggle. Fresh setups start
  encrypted with no restart; the copy states the drain-handshake cost
  of later flips (docs/13).

- **The capability level is now "Seamless Upgrades" — backed by a
  proof (issue #482).** docs/5 carries the upgrade contract (no manual
  step ever; the v1beta1 conversion rule fixed before it is needed;
  the data path survives operator rollouts), and `tests/olm-upgrade.sh`
  is the evidence: it installs the previous release through OLM from a
  catalog index, writes data, upgrades to the committed bundle and
  re-verifies checksums and operand images. It runs in every release
  acceptance round.

- **`hack/build-catalog-index.sh`**: one-shot rebuild of the lab catalog
  index (opm, internal registry), with the five known walls encoded as
  preflights; docs/1 Step 1A and the docs/6 release runbook point at
  it per release.

### Changed

- **OperatorHub installs no longer force a namespace choice (issue
  #485).** The CSV declares OwnNamespace-only; the console
  pre-selects the operator's own namespace and creates the
  OperatorGroup. The operator was always namespace-agnostic (its
  ServiceAccount resolves the home); AllNamespaces/MultiNamespace stay
  false for the documented least-privilege reason.

- **The bundle passes the operatorframework validator with zero
  warnings** (owned-CRD descriptions for kubusanconfigs and linearlvs,
  and an alm-examples instance for every owned GVK).

### Build and CI

- Third-party base images now come from our own ghcr mirror
  (`ghcr.io/kubusan-csi/node:22`, `ghcr.io/kubusan-csi/fedora`), fed by
  the manual "Mirror base images" workflow: quay's GC took two
  `fedora:45` pins within three days (2026-12-15, 2026-12-17) and
  Docker Hub rate-limits the runner fleet — both are now one workflow
  dispatch away from being someone else's problem.

## v0.23.1 — 2026-12-16

### Fixed

- **The NBD TLS client certificate now carries the single-attribute
  subject the qemu authz-list matches (issue #428).**  The leaf minted
  by the operand reconciler combined an Organization with the common
  name, so the shipped `CN=kubusan-node` authorization rule never
  matched it: every handshake authenticated yet was denied.  The leaf
  is now minted with the bare `CN=kubusan-node`, and a Secret holding
  a legacy multi-attribute leaf is re-signed under the existing CA on
  the next operand pass.  Live proof: the docs/13 cutover and the
  v0.23.1 acceptance canon (docs/10) — `mount-rwx` and
  `vm-live-migration` PASS with the gate on, plaintext connections are
  refused with `NBD_REP_ERR_TLS_REQD`.

- **The NBD TLS self-heal is no longer RBAC-denied (issue #446).**
  The legacy-leaf re-sign UPDATEs the pinned `kubusan-nbd-tls` Secret,
  but the operand RBAC still encoded the pre-fix contract (create plus
  a pinned get), so a cluster holding a legacy Secret could never
  heal: every operand pass failed with `cannot update resource
  "secrets"` and qemu kept denying every NBD connection.  The pinned
  rule gains `update` (source RBAC and CSV); CA rotation stays the
  documented delete-and-regenerate runbook (still no `delete`).

### Changed

- **The OperatorHub package annotation is `kubusan-operator` (issue
  #431).**  The generated bundle's `package` annotation carried the
  Quay repository name `kubusan-csi`; OLM derives the package from the
  CSV name prefix, so the annotation now matches `kubusan-operator`
  and the docs/6 submission paths point at `operators/kubusan-operator/`
  in `k8s-operatorhub/community-operators`.

- **OpenShift cluster Overview shows KubuSAN storage (issue #435).**
  The console plugin registers a cluster-overview status provider:
  KubuSAN node-agent health and volume readiness appear on the
  administrator Overview.  Utilization items follow with the
  capacity-metrics work.

- **README and the OperatorHub description state the beta status and
  the no-warranty posture**, carried into the CSV so the operatorhub.io
  tile shows it too.

## v0.23.0 — 2026-12-15

Version note: the acceptance canon ran against image `v0.22.2-rc9`
(the unreleased v0.22.2 candidate series, docs/10); the cut is at the
minor bump because this ships the new `KUBUSAN_NBD_TLS` feature entry.

### Changed

- **The plain kustomize base is volume-only; the snapshot feature moved to `deploy/snapshots` (issue #323, KSA-21).**  `kubectl apply -k deploy/kubernetes` used to fail on a cluster without the external-snapshotter CRDs because the base rendered the default `VolumeSnapshotClass` (and ran the `csi-snapshotter` sidecar unconditionally).  The base now applies on a clean API; snapshot and clone support is opt-in by applying the sibling tree `deploy/snapshots` instead — once the `snapshot.storage.k8s.io` CRDs exist — and existing volume-only installs add the feature with that same superset apply (docs/1, Step 1B).  `deploy/openshift` and the operator's render build on the snapshot tree, so OpenShift and OLM behaviour is unchanged: the operand reconciler still defers the class until the CRDs arrive.

### Fixed

- **`NodeGetVolumeStats` answers `NotFound` for every path it will not look at (issue #426, CSI-spec conformance follow-up of #421).**  The harness shape — an existing volume id with a relative or outside-the-root path — got the confinement's `InvalidArgument`, but the CSI spec says NOT_FOUND when the volume path is not found.  Refusals are now uniform `NotFound "Failed to find a volume at <path>"`: nothing outside the kubelet root is probed either way, the answer merely stops disclosing why.  All other node RPCs keep the explanatory confinement errors.


- **Block volumes stage reliably on udev-managed hosts (issue #424, regression of the issue #302 path confinement).**  udev spells `/dev/mapper/<name>` as a symlink onto `../dm-N`, so the raw-block staging symlink (#411's supported shape) resolved past the `kubusan-` device namespace before the exception consulted it, and kubelet's publish/unstage of block volumes failed with `leads outside the kubelet root through a symbolic link` — whenever udev had (re)created the symlink.  The exception now consults every hop of the symlink chain, so the landing under the driver's own dm namespace is recognized while escapes to any other target stay refused.


- **`NodeGetVolumeStats` answers `NotFound` for unknown volumes again (issue #421, regression of the issue #302 path confinement).**  Confinement ran before the volume lookup, so csi-sanity's probe — a well-formed but absent volume id with a path outside the kubelet root — got `InvalidArgument` instead of the truthful "does not exist".  Volume identity is now checked before path trust: unknown ids answer `NotFound` whatever path comes with them, while confinement stays exactly as strict for volumes the node actually knows.
- **Build: re-pinned the `fedora:45` base digest.**  Upstream rotated the tag and quay.io garbage-collected the manifest pinned since v0.22.1, so image builds failed with `not found`.  The new digest is the tag's current content.


- **The controller plugin serves again on a stock install (issue #418, regression of the issue #302 socket hardening).**  Kubernetes creates the controller pod's socket directory (an emptyDir) world-writable (0777), and the new guard refused to serve there — the controller crash-looped on every fresh install, OLM included.  The guard now TIGHTENS such a directory to 0750 and re-verifies before serving; under restricted admission (OpenShift) a non-root plugin cannot chmod the kubelet-owned emptyDir at all, so serving then proceeds with the socket at 0770 — reachable only by the pod's own containers, which is exactly the volume's reach — while a tightening that succeeds yet leaves the world bit set still refuses.  The hardening's contract holds: never END with a world-reachable control socket.


- **A quiesced capture is re-verified against its freeze window before it is published (issue #310, finding KSA-29 residual).**  `SnapshotBlob` only reports success once the executing node has landed the thin snapshot LV, and that moment lived outside the pass' window check: a capture that completed after the auto-thaw deadline — or while a concurrent pass was aborting the expired window — was announced as `Available` anyway, and the release-time deadline check only suppressed the `KubusanFrozen` event.  The snapshot controller now re-reads the freeze request straight from the API server between capture success and the `Available` stamp and publishes only while the very window it captured under (owner name plus install timestamps) is still active; any other verdict — deadline passed, request cleared mid-capture, foreign or fresh window in its place, late node freeze error — runs the same abort path an expired window takes: `KubusanFreezeTimeout` event, failure ladder, and withdrawal of the landed LV, so a post-thaw capture is destroyed rather than handed out unproven.  The per-attempt UID with node-side durable completion evidence remains open on purpose: both would live in schema'd status (a CRD schema change), and a controller-only annotation matched by nobody would add no guarantee (documented at the identity site).

- **A Block volume's read-only flag survives the driver's own device reloads (issue #300, finding KSA-05).**  The kernel read-only state a read-only publish sets on this node's device-mapper wrapper (`BLKROSET`) is not carried by a device-mapper table load, so the reload that converges an expanded volume's size — and the rebuild after a crash or an activation hand-off — silently cleared it, leaving a volume the consumer was told is read-only writable until the next publish.  The node volume controller now re-applies and verifies read-only after every table reload of a volume whose access modes declare read-only, in the same reconcile pass and before the node reports the volume attached (which is what kubelet's staging waits for); when the flag will not take, the reconcile fails and a `ReadOnlyEnforceFailed` warning event names the device instead of the volume staying silently writable.  Writable volumes and Filesystem volumes are untouched, and the only remaining window is the one the kernel cannot close: writes issued by a consumer that already holds the device open, between the reload and the re-enforcement.  docs/1 ("Read-only mounts") and docs/12 now state the guarantee the code gives.
- **`NodeGetVolumeStats` reports real usage, not the raw device size (issue #315, finding KSA-16).**  Filesystem volumes are now measured with `statfs` on the mounted path and report `Total`/`Available`/`Used` bytes plus inode totals — so the `kubelet_volume_stats_*` metrics describe the file system, and a growth whose `resize2fs`/`xfs_growfs` has not run yet is no longer advertised at the full grown device size.  Raw block volumes keep byte-only device-size semantics (CSI does not ask a driver for filesystem metrics on a device); the thin-volume device probe stays there.  A failing `statfs` is reported as `Internal` rather than silently answered with the device size.

- **Raw-block volumes stage and publish again after path confinement (issue #411).**  The kubelet-root confinement of #302 resolved a request path's symlinks before judging it, but a raw-block volume is staged by design with the staging path being a symlink onto the driver's own device-mapper wrapper (`/dev/mapper/kubusan-upper-<volume>`) — so once the device existed, re-staging, block publish, teardown and block stats were refused with `InvalidArgument` and volumes got stuck staged.  Path confinement now accepts a symlink that lands specifically under the driver's device-mapper namespace; escapes to any other target, `/dev` included, stay refused.
- **Abandoned-CR reclamation now waits for evidence it can vouch for (issue #308, finding KSA-03).**  The `kubusan.io/pv-observed` retention annotation is no longer written only by the throttled sweep: every `Volume` reconcile that observes a `PersistentVolume` using the CR as its handle stamps it, so a PV that lived and died between two sweeps can no longer leave a Retain asset looking like the leaked provisioning of issue #39.  Reclamation itself became a durable sequence: a pass that first finds claim and PV gone only records the observation (`kubusan.io/pv-gone-since`) and warns (`AbandonedVolumeCrSuspected`); the grace period counts from that record, not from the CR's creation; ambiguous evidence (unparseable or future-dated) stays report-only (`AbandonedVolumeCrAmbiguous`); a stale record is cleared when the volume is live again; and the final delete re-reads the CR, requires it to be unchanged since the scan, and carries UID/resourceVersion preconditions.  docs/1 "Keeping a Retain volume" grew the operator workflow: record the handle, confirm the protection, recreate a static CSI PV before rebinding.
- **Node request paths are confined to the kubelet root, and unpublish fails closed (issue #302, finding KSA-13).**  Every path a node RPC receives — staging and publish targets, the stats volume path, the staging path of an expansion — is now required to be absolute, free of `..` elements and inside the kubelet root before the privileged plugin mounts, unmounts, removes or grows anything.  Confinement follows symlinks (a path that reaches outside through one is refused) and compares whole path elements (the sibling `/var/lib/kubelet-evil` of `/var/lib/kubelet` is refused), and it holds for the kubelet-root variants of Kubernetes and OpenShift; a relocated kubelet data directory is configured with `KUBUSAN_KUBELET_ROOT_DIR`.  `NodeUnpublishVolume` no longer swallows an `IsMountPoint` probe error and acknowledges teardown of a state it never established — it reports `Internal` and leaves the target untouched, so kubelet retries.  The plugin's gRPC socket is finally created 0700 inside a 0750 directory (a world-writable socket directory is refused at startup) instead of inheriting the container's umask.
### Added

- **TLS-x509 for the NBD data path behind `KUBUSAN_NBD_TLS` (issue #374).**  The qemu-storage-daemon server gains `tls-creds-x509` with a cluster-internal CA plus a default-deny `authz-list` (only the cluster's own client certificate, `CN=kubusan-node`, is admitted), and `nbd-client` speaks TLS through its x509 flags (`-x -A -F -K -H`).  **Live enablement is blocked on #428:** the 2026-12-15 cutover verification on bare metal found the `nbd-client`/qemu-11 TLS handshake never establishing (loopback and cross-node); earlier "embedded userspace proxy, kernel-independent" behaviour was read off `--help` text only and the live measurement contradicts it.  The key material (CA, server certificate with the DNS SAN `nbd.kubusan.internal`, client certificate) is generated by the operand reconciler with Go crypto and kept in the Secret `kubusan-nbd-tls`, mounted read-only into the qemu and node-manager containers only.  **The gate ships `disabled`:** unset or `disabled` is byte-identical to every previous release; `KUBUSAN_NBD_TLS=enabled` on the operator provisions the material, rewrites the node workload (server arguments and mounts) and makes the attach flow verify the server against the cluster CA.  A TLS attach records the `nbdtls://` scheme in `/sys/block/nbdX/backend` for forensics while API URIs keep their `nbd://` shape.  Enabling the gate restarts qemu-storage-daemon, so the flip follows the documented drain-handshake runbook (the drain rollout and the delete-and-regenerate rotation were proven live on 2026-12-15; the cutover proof, the negative wire proofs and the throughput measurement are blocked on #428); the decision record is [docs/13-nbd-tls.md](docs/13-nbd-tls.md) and the posture statement is in [SECURITY.md](SECURITY.md).

## v0.22.1 — 2026-12-14

Patch release on top of v0.22.0: two correctness fixes on the CSI and
Linear-population paths, the 2026-12 advisory baseline, and the web
console form rebuilt for the Module-Federation contract OCP 4.22
requires.

### Fixed

- **Node publish verifies identity and mode before acking (issue #299, PR #380).**  `NodePublishVolume` now confirms the mount actually carries the requested volume and the requested read-only mode before reporting success, and staging retries converge instead of accumulating duplicate mounts.
- **Deleting a Linear volume no longer wedges; expansion no longer acks too early (issues #306, #305, PR #384).**  Deletion first quiesces population device work: the node cancels the background copy/zeroing (worker keys now carry the volume UID, so a recreated name can never adopt the old worker) and takes the LV down before the cluster releases the population label or removes the LV — the permanent `lvremove`-fails-on-active-LV wedge from the 2026-12 assessment is gone, and manager restarts converge.  Linear expansion additionally waits for the tail zeroing to complete before `ControllerExpandVolume` returns success.
- **Advisory baseline (issue #331, PR #381).**  `golang.org/x/net` raised to v0.64.0 and the Go baseline to 1.26.12, clearing the KSA-31 finding.

### Changed

- **The console device form is a Module-Federation plugin (issues #385, #383, PR #387).**  OpenShift 4.22 removed the last support for non-MFE plugin manifests; the hand-written form of v0.22.0 was therefore never loadable by the console.  The form (inventory-driven device checkboxes, the `allowExistingContent` gate, the YAML tab) is rebuilt with the console plugin SDK (React 18/PF6) on the official 4.22 toolchain; the assets are rebuilt from source in the image build, reproducibility is a CI gate, and the release version is stamped into the plugin manifest (the console's cache key).  Requires OCP console ≥ 4.22.
- **Operator page: Storage Setup first (PR #386).**  The console renders the provided-API cards and the CR tabs in the CSV's owned order; KubuSanStorage now leads, and its description presents the convenient setup path (the device form) alongside the opt-in guarantees.

## v0.22.0 — 2026-12-13

### Added

- **Linear provisioning is live (issue #304, PRs #363, #371).**  The
  Linear LV lifecycle is node-routed: CreateVolume emits a LinearLv
  request CR, the owning node executes lvcreate under a sanlock lease
  and publishes it tagged, and the cluster controller never touches
  LVM.  The provisioning gate came out after the lab canon on the
  three-node OCP 4.22 SAN trio: suite `--mode Linear` 4/4 PASS, zero
  LVM calls in the cluster-controller logs, a live lease-steal
  failover resolving to exactly one LV, and Remove draining to empty
  through nodes (verdicts in docs/10).
- **Web-console device picker (issue #356, PR #358) and console
  activation (PR #360).**  The KubuSanStorage create form offers the
  fleet device list, and the plugin activates by appending to
  `spec.plugins` of `consoles.operator.openshift.io/cluster` — the
  OCP 4.22 activation path.
- **NBD containment ships by default (issue #317, PR #362).**
  `kubusan-nbd-restrict` is part of both install paths: the pod
  source class is denied on TCP 10809 while host-origin traffic rides
  OpenShift's host-network policy group, and the export server bounds
  connections (`KUBUSAN_NBD_MAX_CONNECTIONS`, default 1024).  Lab
  verified: pod-origin probes BLOCKED, mount-rwx / consecutive-nodes /
  vm-live-migration PASS under the policy.  Transport TLS is tracked
  as #374.
- **The wizard bootstraps the first shared VG (issue #370, PR #375).**
  When no node has ever seen the VG (VGExists, PVUnion and the
  host-wide PV scan all negative), the first device gets
  `vgcreate --shared` before any `pvcreate` — the sanlock global lock
  exists before the first pvcreate needs it.  The foreign-content
  gate stays front-loaded; a spare PV from a prior attempt is adopted.
- **The OpenShift overlay installs into its own namespace (issue #319,
  PR #373).**  `kubusan-storage` is created by the overlay with
  enforce/audit/warn=privileged PSA labels; forcing labels on the
  shared `openshift-storage` is no longer part of the procedure (the
  instruction is withdrawn, migration note in docs/5), and patching
  the shared namespace stays Forbidden in the least-privilege envtest.
- **Dedicated `kubusan-node` SCC (issue #318, PR #367).**  The
  operand bootstrap no longer escalates the built-in privileged SCC:
  membership is exactly the two node service accounts via a namespaced
  `use`-rule binding; `allowHostNetwork` is admitted on evidence
  (`lvmlockctl --info` answers over an abstract socket), and tests
  pin the controller service accounts out of it.

### Fixed

- **CSI continuation tokens bind to filtered, stably sorted lists
  (issue #313, PR #364).**
- **Semantic volume-capability equality, shared validation and an
  fsType admission gate (issue #314, PR #365).**
- **Terminal Failed conditions, fast-aborting waits and health-coupled
  gRPC/Probe endpoints (issue #316, PR #366).**
- **`KubuSanStorage` uninstall is held while volumes are in use
  (issue #347, PR #359).**
- **Per-path install namespaces and canonical monitoring/isolation
  acceptance (issue #328, PR #369).**
- **The zeroing model is pinned in the docs (issue #329, PR #368):**
  inbound tenant protection, Block-only tail pass, no filesystem
  sanitizer — deleted bytes persist until the VG re-allocates them —
  plus the ROX support matrix.
- **The snapshot controller checks the source Volume against the
  Volume condition constant, and both Linear wipe passes share one
  range-aware zeroing primitive with a proven dd fallback (issue #327,
  PR #376).**
- **The storage node controller stopped watching its own writes (issue
  #325, PR #377):** generation-gated watch, content-gated status
  writes with a heartbeat threshold, and per-node inventory gauges
  exported only for fresh reporters.
- **Inventory gauge help now states the real aggregation — maximum
  over fresh reporters — and the KSA-28 rule cases run as an
  executable contract over the shipped recording rules (issue #330,
  PR #378).**
- **Dependency: go-openapi/swag/yamlutils 0.27.1 (PR #372).**

## v0.21.0 — 2026-12-12

(Retroactive entry, written at the v0.22.0 cut.)

### Added

- **Metrics and console-dashboard story (PRs #290, #291, #294, #297,
  #298, #303, #333–#336).**  Per-node per-device block I/O counters
  (multipath-safe), fleet inventory and capacity gauges exported
  leader-only (#295), and a stock-console dashboard: capacity box as
  Total | Used | Used %, shared-LUN table, stacked VG-share band.
- **Release acceptance gate (KSA-22, PR #344).**  Version cuts are
  gated on the lab acceptance record (docs/10).

### Fixed

- **Disk time counters export seconds, not milliseconds (PR #296)** —
  removes the 1000x %util/await inflation in the join examples.
- **Assessment hotfixes:** CSI secrets stripped at the gRPC log
  boundary (KSA-12, PR #332); fail fast on Linear provisioning until
  #304 lands (KSA-01, PR #337); the NBD containment policy admits
  Prometheus scrapes (KSA-19, PR #338); a stale pagination token no
  longer panics the pod (KSA-10, PR #339); destructive setup is tied
  to the current spec generation (KSA-06, PR #340); LV ownership is
  verified before adoption (KSA-30, PR #341); idempotent CreateVolume
  resolves the existing target before inspecting the source (KSA-08,
  PR #343); clone/restore destinations must fit the source (KSA-09,
  PR #345).
- **Operational fixes:** resourceNames cannot restrict create — an
  escalation-free scrape Role ladder (PR #292); canonical-id lsblk
  runs on the host (PR #293); wedged old-template lockd pods stay out
  of the rollout budget (PR #284); migration teardown no longer wedges
  lvmlockd (PR #355); hostid rekey verification (PR #353); the
  lockstart takeover window (PR #352); suite storage-class names
  (PR #349).

## v0.19.0 — 2026-12-11

### Added

- **Per-device visibility: which LUN is in which VG (issue #270,
  PR #275).**  Every node report now carries `hostPVs` (every PV on
  the node with its owning VG, scanned devices-file-blind) and the
  distilled `deviceVGs` pairs, and `status.devices` aggregates them
  fleet-wide: one entry per device id with the owning VG and the nodes
  that see a PV on it.  The wizard answer to "is this LUN already in
  use, and by what?" no longer requires logging into nodes.
- **`KubuSanDeviceInventory` (issue #272, PR #276).**  A cluster
  singleton CR (short name `kdevinv`) that each node writes its raw
  disk inventory into (per-node SSA ownership, 60 s cadence,
  `spec.pause` brake), while the cluster controller distills the
  cross-node view: `seenOnNodes`, `pvOnNodes`, sizes and VG
  attribution for every device any node can see.
- **Web-console story (issue #271, PR #277).**  The CSV now declares
  `specDescriptors`/`statusDescriptors` for both CRs and ships
  `alm-examples`, so the OpenShift console forms render meaningfully;
  docs/5 gained a "Working from the web console" recipe for the
  look-first → declare → grow flow.
- **Printer columns and `status.vg.usedPercent` (issue #273,
  PR #274).**  `oc get kubusanstorage` now shows CONFIGURED, COVERED,
  SIZE, FREE and USED% directly - the capacity answer the grow wizard
  needs is one `oc get` away.

### Fixed

- **The device join no longer depends on `pv_device_id` alone
  (issue #279, PRs #280, #281, #282).**  A PV only carries LVM's
  `pv_device_id` when a devices file registered it: foreign PVs never
  are, and a devices-file rewrite can drop the binding even for
  managed PVs.  Both joins that were built on it - the host-wide PV
  scan (foreign PVs stayed invisible, the wizard's showcase case) and
  the scoped VG scan feeding `status.vg.pvWWIDs` (emptied, and the
  setup plan hammered `vgextend` for PVs already in the VG) - now
  resolve the join key from the block device (WWN, else serial)
  through `lsblk -P` pair output (the `--separator` form does not
  exist on util-linux < 2.38).  Verified live end-to-end on ocp4bm:
  foreign-VG attribution, the named declaration refusal, and a clean
  grow of the same LUN into the managed VG.

## v0.18.1 — 2026-12-10

### Fixed

- **Setup no longer wedges on a steadily-covered cluster (issue #263,
  PR #264).**  The executor's gate measured the freshness of the
  `Covered` verdict by the condition's `LastTransitionTime` - which
  only moves when the status FLIPS.  A cluster whose coverage had been
  steadily `True` for more than 150 s therefore failed the gate
  forever: the opt-in flow the wizard is designed for (declare
  devices, review, enable `enableSetup` minutes later) hung with
  `Setup=True/Running` naming an executor that never acted, without a
  single error anywhere.  The gate now measures what the verdict is
  actually built from - `Covered=True` plus every node's report
  (`observedAt`) fresh - so a covered cluster stays actionable while a
  cluster that stopped being watched still refuses to mutate.
- **The pre-pvcreate check sees raw LUNs again (issue #265,
  PR #266).**  On hosts where the LVM devices file is active (the
  lvm2 2.03 default; KubuSAN maintains per-VG files itself), the
  executor's authoritative `lvm pvs` look before `pvcreate` consulted
  the host's devices file - and the one device this check exists for,
  the device in no devices file yet, was answered with
  `Cannot use ...: device is not in devices file` instead of the
  clean no-label verdict, aborting every real grow.  The scan now
  runs with `devices/use_devicesfile = 0`; create verbs keep their
  `--devicesfile` scoping (they take command-line devices past the
  filter themselves).
- **Per-VG devices files track every grow (issue #267, PR #268).**
  `vgimportdevices` ran only while a node's devices file was MISSING,
  so after a grow every node that did not execute it kept scanning
  the old device set - permanently `vg-missing-pvs` probe errors
  (`Abnormal=True`) on a perfectly healthy VG.  The lockspace
  starter now refreshes the file on every pass (idempotent); a failed
  refresh (e.g. a momentary LUN flap) logs quietly and keeps the
  lockspace re-verification running, while a failed first creation
  still surfaces as a Warning event.

All three were found during - and the fix chain verified by - the
first end-to-end grow of a real volume group through the wizard:
`pvcreate` + `vgextend` on a second shared LUN, converging to
`Configured=True` with both devices and every node healthy
afterwards, with no manual intervention.

## v0.18.0 — 2026-12-10

### Added

- **Storage onboarding wizard (issue #131, PRs #254/#255/#256/#257).**
  A new `KubuSanStorage` CR (one per volume group) replaces the
  per-node manual runbook of docs/1 Step 2: the node-controller-manager
  probes every node read-only (device ids, VG visibility, content on
  raw devices) and the cluster manager aggregates the story into
  `Covered`/`Configured`/`Setup`/`Abnormal` conditions and
  `status.candidateWWIDs` - devices every expected node sees, so the
  administrator declares exactly what can work cluster-wide.
  `enableSetup: true` is the single opt-in authorizing the three
  onboarding commands (`pvcreate`, `vgcreate --shared --metadatasize`,
  `vgextend`), executed by a deterministically elected node under a
  fresh coverage verdict, idempotent, with a per-device
  `allowExistingContent` release value and an authoritative live check
  before every mutation; foreign PVs are refused by name. Growing a VG
  later is adding a device entry - the same pipeline `vgextend`s it
  (the list is grow-only by CEL). `spec.tuning` moves the autoextend
  knobs from DaemonSet ENV surgery into the CR; the operand reconciler
  injects the effective values as `KUBUSAN_*` ENV onto the sole
  consumer and re-converges on every pass (docs/1 "Step 2 alternative",
  docs/5 "The KubuSanStorage resource").

### Fixed

- **Wizard live-E2E hardening (issues #258/#260, PRs #259/#261).**
  The end-to-end run on a real cluster surfaced four defects, all
  fixed: the CRD rejected the documented look-first apply with an
  empty `spec.devices`; `status.observedGeneration` lacked `omitempty`
  and deadlocked every per-node status apply against its own
  monotonicity rule; the lockspace probe joined only the lvmlockd net
  namespace and reported every healthy node blind (it now joins the
  daemon's mount AND net namespace); and a not-yet-existing target VG
  - the wizard's own starting state - was echoed as `ProbeErrors` on
  every node instead of staying the quiet `Configured=False/VGNotFound`
  story.

## v0.17.4 — 2026-12-09

### Added

- **Operator-managed storage classes (PR #249).**  An optional
  `kubusan-storageclasses` ConfigMap in the install namespace: every
  data key holds one complete `StorageClass` manifest, and the operand
  reconciler applies the standard adoption semantics per class -
  missing is created (with the `kubusan.io/managed=true` marker),
  marked moves toward the declaration, unmarked stays with its owner,
  nothing is ever deleted.  Bad entries (wrong kind, no
  `metadata.name`, unparseable) fail the pass loudly, naming the key.
  An absent ConfigMap means zero behavior change - docs/1 Step 3
  handwork stays canonical.  The point: a deleted declared class is
  re-created at install or upgrade time, so the startup pass of a new
  operator version is the repair
  (docs/5-operator.md, "Operator-managed storage classes").

- **`tests/upgrade-vn-external.sh` (PR #246, hardened by #247/#248).**
  External-cluster runner proving the *released* OLM upgrade chain:
  fresh FROM install from a single-version index, index rebuilt with
  both bundles, CatalogSource repointed, OLM steps across via the
  CSV's own `spec.replaces` edge (the `release.sh --replaces` chain),
  operator/operand convergence asserted, provisioning smoke on a
  script-owned storage class - administrator classes are never
  touched.  First live PASS v0.17.2 -> v0.17.3 on ocp4bm
  (docs/10-test-status.md).
## v0.17.3 — 2026-12-09

### Added

- **Operand image override through the Subscription (issue #226,
  PR #239).**  The CSV now carries a `relatedImages` entry
  (`kubusan`), and the operand reconciler honours the
  `RELATED_IMAGE_KUBUSAN` variable OLM injects from it: set it in the
  Subscription's `spec.config.env` and every operand container drawn
  from the release's own image repository (Deployments and
  DaemonSets) moves to the override - emergency fixes and dev builds
  without label surgery.  Images from other repositories and the
  CSV-owned operator/controller deployments stay pinned by design
  (docs/5-operator.md, "Overriding the operand image").

- **`release.sh --replaces` (PR #240)** cuts the OLM upgrade chain
  into the released CSV at cut time - `spec.replaces:
  kubusan-operator.vPREV`, verified next to the CSV name check -
  instead of leaving it as bundle surgery after the fact.  Opt-in:
  a flag-less cut keeps the CSV fresh-installable from
  single-version catalogs (docs/5-operator.md, "Upgrading through a
  self-hosted catalog").

### Fixed

- `tests/t/vm-clone-meta-extend.sh` (the v0.17.2 regression probe)
  found its way through its first live runs: `lvextend` long options
  take their value as a separate word (PR #241), and the metadata to
  grow lives on the PV-named thin pool (`pvc-<uid>`), not the
  `thin-pvc-<uid>` volume inside it (PR #242).  First clean PASS
  2026-12-09 on the three-node ocp4bm lab
  (docs/10-test-status.md).

## v0.17.2 — 2026-12-09

### Fixed

- **Clones from a thin pool whose metadata spans a contiguous
  multi-extent segment no longer hang (issue #224, PR #225).**  The
  pre-activation check derived the `_tmeta` image length from a
  `(peStart-peEnd)` range in `lvs --segments -o devices`, which LVM
  2.03.33-RHEL9 only prints for the first PE of a segment - so an
  8 MiB metadata LV was read as 4 MiB, `thin_check` failed on the
  truncated image, and the node controller looped in
  `REFUSING ACTIVATION` while CSI clones sat in
  `CSICloneInProgress` forever.  The image length now comes from
  `seg_size`; an unreadable `seg_size` is an error, not a silent
  truncation.  Pools laid out by auto-extend (golden-image imports)
  were affected.

- Preflight: its kustomize carried a `Namespace`, so
  `kubectl delete -k` tore down the driver namespace too; the
  namespace is gone from the overlay (the grant names it explicitly).

- CI path filters: the Markdown-only exclusion was a no-op under the
  default quantifier (globs and negations now use
  `predicate-quantifier: every`), and the glob matched only root
  files; image assets (`*.png`, `*.svg`, `*.excalidraw`, `img/**`)
  additionally classify as non-code (PR #232).

### Added

- VM regression test `tests/t/vm-clone-meta-extend.sh` (PR #230):
  grows a source pool's thin metadata out-of-band across several PEs
  (the auto-extend operation), asserts the multi-extent `_tmeta`
  layout, then CSI-clones a VM root volume and boots the clone -
  red exactly on the #224 regression.

- docs/1 Quickstart: Step 1B for the kustomize path and a bold
  either-or rule before the steps (operator xor kustomize, never
  both); linked Contents at the top (detail sub-headings indexed,
  Quickstart steps deliberately not).

### Changed

- StorageProfile guidance defaults virtualization claims to
  `Block` + `ReadWriteMany` (live-migration path), keeps an explicit
  `Block`+`ReadWriteOnce` set and refuses shared Filesystem; the
  conjunctive semantics of access-mode lists and the bare-PVC
  behaviour are spelled out (PRs #227, docs/12 synced).

- docs/1 is the linearized install runbook (Steps 1-5) with every
  command block directly pasteable (no shell prompts), the operator
  path first, preflight report layout `./preflight-report-<stamp>/`
  (pure-JSON `.json`, prose `.txt`), internal-registry push
  credential traps documented, and the shared-LUN libvirt simulation
  for VM-based labs.

- Overview diagram redrawn left-to-right: SAN outside on the left
  exporting a LUN into the Kubernetes Environment, which contains
  the KubuSAN box (VG + lockspace + LVs) and the hosts with their
  VMs and a container; artwork moved from `hack/` to `img/` with
  `kubu-`-prefixed render names (README, CONTRIBUTING, docs/5/6/7
  and the bundle generator follow).

## v0.17.1 — 2026-12-06

### Added

- docs/5-operator.md has an **Uninstall** section: the
  operands carry no ownerReferences by design (cluster-scoped objects
  and per-node workloads a namespaced CSV cannot own), so removing the
  Subscription leaves privileged DaemonSets running.  The section
  gives the exact order — user workloads and driver CRs, Subscription
  + CSV, operand DaemonSets by the `kubusan.io/managed=true` label,
  SCC grant revocation, cluster-scoped operands, CRDs last — with
  every name and label verified against the code.

- docs/12 storage-modes reference: a single consolidated page for the
  Thin vs. Linear volume modes — feature matrix with code-grounded
  verdicts, per-mode trade-offs, and VM-workload guidance
  (`docs/12-storage-modes.md`), cross-linked from the README, docs/1
  and docs/10.

- **The operator now bootstraps every operand itself: an OLM subscription
  installs a working driver without applying anything by hand (issue
  #139).**  The new operand reconciler
  (`internal/operator/operands`, runs leader-elected inside
  `cluster-controller-manager`) creates and maintains — at startup,
  then level-triggered every 60 s (10 s after a failed pass) — the
  objects an OLM bundle cannot carry: the two node DaemonSets, the
  `CSIDriver`, the default `VolumeSnapshotClass` (deferred with a clear
  log until the external-snapshotter CRDs arrive), the
  `aggregate-kubusan-view` ClusterRole, the privileged PSA labels on the
  driver namespace and, on OpenShift, the privileged SCC grants for the
  two node service accounts.  The manifest set is generated from
  `deploy/kubernetes` into an embedded `manifests.yaml`
  (`hack/generate-operands.sh`, wired into `make bundle`; the new CI
  `bundle` job fails on drift), so `deploy/kubernetes` stays the single
  source of truth.  Adoption is marker-based (`kubusan.io/managed=true`):
  the operator updates only what it created — objects from a kustomize
  install or a manual extras apply keep their owner and are only
  back-filled where missing (matrix in docs/5-operator.md).  New RBAC
  (`deploy/kubernetes/rbac/operand_bootstrap.yaml`): the
  `kubusan-operand-bootstrap` role for the reconciler and
  `kubusan-privileged-scc` binding the `use` verb on the privileged SCC
  to the two node SAs — the CSV derives it, so OLM binds it before
  creating the workloads (the operator's own SAs receive `escalate` on
  the named `privileged` SCC instead; see the self-service install
  entry under Changed).  `deploy/operator/extras/` stays
  generated as reference and uninstall aid; applying it is no longer
  part of the install flow.


- **The shared-VG lock stack is now containerized: no host handwork
  left (issue #138).**  What previously required, on *every* node,
  `dnf install lvm2-lockd sanlock` (or RHCOS coreos layering), an
  `/etc/lvm/lvm.conf` with `use_lvmlockd = 1` and friends, a per-node
  `/etc/lvm/lvmlocal.conf` host_id, a `/etc/sanlock/sanlock.conf` and
  two enabled systemd units is now done by the driver itself:
  - The node DaemonSet runs a new `lvmlockd` container (the kubusan
    binary's `lvmlockd` flavour, `internal/lockd`): a supervisor that
    starts sanlock (`daemon -D -w 0 -e <node>`) and lvmlockd
    `--foreground`, exits when either daemon dies so kubelet restarts
    both, and serves the host's lvm clients through the host's
    `/run/lvm/lvmlockd.socket`.  If a live lvmlockd already answers on
    that socket - an admin still running the daemons natively - the
    container does nothing and waits, then takes over when the host
    daemon goes away.  The image carries `lvm2`, `lvm2-lockd` and
    `sanlock`; the container deliberately does not mount the host's
    `/etc/lvm` (the default empty `system.devices` filter would blind
    the daemon's own lvm commands - clients supply devices and host_id
    over the socket instead).
  - A new `HostProvisioner` runnable (`internal/manager/node/
    hostsetup.go`, `hostid.go`) prepares each host before lock work
    starts: loads missing kernel modules (`nbd`, `dm-thin-pool`),
    reserves a unique sanlock `host_id` (1-2000) for the node in the
    `kubusan-host-ids` ConfigMap - lowest free id, optimistic
    concurrency, entries of removed nodes retained because sanlock
    identities live on the shared disk - writes the host's
    `/etc/lvm/lvmlocal.conf` from it, and gates the first lock-start
    on the lockd socket being live (bounded, ~5 min, then Ready anyway
    with an `LvmlockdSidecarNotReady` event).
  - Every LVM command (container and host via `nsenter`) now carries
    the shared-VG tuning inline via one `--config` block
    (`config.LvmLockdConfig`: `use_lvmlockd = 1`, `io_memory_size`,
    `thin_check_options --skip-mappings`, `validate_metadata="none"`,
    multipath/md detection off, backup/archive off,
    `reserved_memory = 0`), so no host `lvm.conf` edit is needed;
    unknown keys are a harmless stderr warning on lvm < 2.03.28.
  - `LockspaceStarter` now skips plain (non-shared) VGs quietly and
    re-verifies started lockspaces on every pass, recovering a lockspace
    that died between passes.
  The remaining manual steps are the ones that are inherently
  administrative: presenting the LUN to the nodes and `vgcreate
  --shared` (docs/1 rewritten around this; the native-daemon
  instructions moved to an optional section).  New lab scenario
  `tests/lab3/shared-lockd.sh` proves the whole chain on a second NBD
  LUN: sidecar daemons on all nodes, host_id plumbing, host `lvm`
  against the container daemon, provisioning, cross-node handoff with
  sanlock lease migration, snapshot + clone on the shared VG - while
  the plain VG's behavior is unchanged (lock commands against a
  non-shared VG remain silent no-ops).
- **The node controller now starts the lvmlockd lockspace of the shared
  VG on its own node automatically.**  LVM documents `vgchange --
  lock-start` as an operation "performed every time a node boots", but
  lvm2 never does it by itself - until now the getting-started guide
  asked admins to run it manually (or wire up a systemd unit) after
  every node boot.  The node controller manager gains a
  `LockspaceStarter` runnable that, at process start and then level-
  triggered every 30 s, runs `vgchange --devicesfile <vg> --lock-start
  <vg>` on the local host for every shared VG learned from the driver
  objects' `Spec.VgName` - the exact VG name and devices file the
  reconcilers use.  Lock-start is idempotent (an already-started
  lockspace counts as success), a converged VG is not poked again, and
  failures never crash the controller or block the CSI path: they are
  logged with root-cause hints (lvmlockd not installed/running, missing
  `host_id` in lvmlocal.conf, sanlock not running, VG not visible) and
  mirrored as `LockspaceStartFailed` Warning events on the VG's
  ThinPoolLv, with `LockspaceStarted` Normal events on success.  The
  lockspace concerns only lvmlockd, never LV activation, so this does
  not interact with the activation/handoff logic.  On OpenShift the
  node controller cannot install the lvmlockd/sanlock packages or the
  per-node `host_id` (layered rpm-ostree installs are not upgrade-stable
  and `/etc` is MCO territory); at this point docs/1 documented the
  supported manual routes instead: RHCOS coreos layering via a custom
  image (`osImageURL`) with a warning that direct `rpm-ostree install`
  is discarded at the next pool update, and `/etc` configuration
  (lvm.conf drop-in, lvmlocal.conf, sanlock.conf, `systemctl enable
  sanlock lvmlockd`) via `MachineConfig`.  Those recipes were
  superseded later in this same beta line by the containerized lock
  stack — docs/1 today requires neither: the hosts need no
  lock-stack installation at all.
- **Read-only storage preflight (`kubusan preflight-storage --vg
  NAME`, `deploy/kubernetes/preflight/`,
  `tests/preflight/preflight.sh`).**  The riskiest step of the manual
  Runbook (docs/1) is that the shared volume group — PVs, devices
  file, `--shared` activation, per-boot `--lock-start` — must be set
  up identically on **every** node; a node that missed a step looks
  healthy until the first volume lands on it.  The preflight replaces
  the checking half of that Runbook with one command: per node it
  lists block devices with WWN/serial (loop/rom ignored), reports the
  visible VGs (shared flag, lock type, sizes, missing PVs, thin
  pools), checks the devices file the driver's own `--devicesfile`
  lens uses, and verifies the lvmlockd lockspace on shared VGs; the
  verdict is one JSON document on stdout plus a human summary on
  stderr, exit 0 local-ok / 1 with named reasons
  (`devices-file-missing:…`, `vg-not-visible:…`,
  `vg-lockspace-not-started:…`, …).  A DaemonSet (same privileges as
  the driver node pods, no Kubernetes API access at all) runs it on
  every node, and `preflight.sh` aggregates the reports into a
  QUORUM table naming every node that does not see a shared LUN or VG
  the others see.  Labs running a plain (non-shared) VG get a warning
  instead of a failure.  Nothing is created or changed anywhere: PV/VG
  creation stays the admin's explicit Runbook action (wizard planned
  v0.18).

### Changed

- **Test-suite hygiene: shared helpers replace duplicated fixtures.**
  New `tests/lib/device-pods.sh` (`ksan-create-device-pod`) renders the
  block-test pods, new `tests/t/lib/` helpers share the migration,
  crash and consecutive-access scaffolding, `tests/lab3/lab3-lib.sh`
  collects the per-script lab3 scenario helpers, and the dead
  `containerized-build.sh` plus `tests/Containerfile` are gone.
  Test behavior is unchanged.

- **The Go toolchain baseline moved to 1.26 and the lint toolchain to
  golangci-lint v2.**  The patched `golang.org/x/net` release requires
  Go >= 1.26, so `go.mod` now declares `go 1.26.0` and the release
  image builds with the pinned `projectquay/golang:1.26` builder.
  golangci-lint moved from the archived v1 line to v2.15.0; the
  configuration was migrated keeping the previous check scope
  (stylecheck/quickfix opinions and goconst-in-tests stay off), and
  the handful of genuinely new findings were fixed at their call
  sites.

- **The lock stack moved out of the node pods into a dedicated
  `kubusan-lockd` DaemonSet.**  Running `sanlock` +
  `lvmlockd` as a sidecar of `node-controller-manager` tied the lock
  daemons' lifecycle to the driver's: every node-pod restart (crash,
  image bump, eviction) took the node's leases down with it, and any
  node-side fix had to be smuggled through a container whose real job
  is LVM work.  Each node now runs one `kubusan-lockd` pod (same
  `lockd` supervisor binary, `hostNetwork` + `hostPID`, publishing the
  sockets at the same host paths `/run/lvm/lvmlockd.socket` and
  `/run/sanlock/sanlock.sock`), and the supervisor gained what the
  sidecar could not have: after (re)start it *re-takes the node's
  leases* — lockspace lock-start plus exclusive-activation lock re-take
  (`lvchange --activate ey`, the only upstream form that re-locks an
  already-active LV) for every
  ACTIVE logical volume — so a killed lock pod closes its lease gap in
  seconds instead of leaving activated volumes lockless until some
  other component retried a lock operation.  The operator sequences
  the migration: the node DaemonSet is only updated toward its
  sidecar-free form once the lock DaemonSet reports node coverage
  (fresh installs exempt), `kubusan-lockd` is `OnDelete` with a
  reconciler-driven rollout (template-hash stamp, one old pod deleted
  per pass, paused while >1 lock pod is unavailable), and the operand
  Role gained `pods: get/list/watch/delete` for exactly that walk.
  Host-provided lvmlockd is still honored (standby, validated via
  `lvmlockctl --info`), the takeover only ever kills daemons matching
  KubuSAN's own spawn signature, and the lock pod carries resource
  requests but no memory limits.  docs/1, docs/2 and docs/5 describe
  the new form, the re-take, and the manual (kustomize) rollout
  recipe.

- **Every container in `deploy/kubernetes` — and with it the CSV
  deployments and the operand DaemonSets — now carries requests and
  limits, and the node workloads run under a dedicated PriorityClass
 .**  The `qemu-storage-daemon` sidecar previously had
  none; the lock-manager sidecar's 128 Mi memory cap was a fault
  mechanism (an OOM-kill there drops `sanlock`/`lvmlockd` and every
  volume operation on the node follows) and is now 512 Mi with the
  rationale documented where it lives.  The new cluster-scoped
  PriorityClass `kubusan-node-critical` (value 900000000 — under the
  1e9 user-defined ceiling, above every default workload class,
  because `system-node-critical` is reserved for kube-system) is
  created by the operand reconciler **before** the DaemonSets
  (pods referencing a missing class are rejected), ships in
  `deploy/kubernetes` + `deploy/operator/extras` and is pinned by the
  operand sanity/ordering tests.  All numbers are deliberately coarse
  documented starting points — docs/5-operator.md "Resource sizing"
  says where and how to tune.

- **The operator's install modes are now OwnNamespace +
  SingleNamespace; AllNamespaces is off.**  KubuSAN
  installs per namespace (OperatorGroup + `WATCH_NAMESPACE`
  plumbing), and an AllNamespaces install would make OLM materialize
  the CSV's namespaced `permissions` — including the operand
  bootstrap's node-DaemonSet Role — as cluster-wide grants, silently
  undoing the least-privilege scoping of the operand RBAC.
  `TestCSVInstallModes` pins the CSV shape; docs/5-operator.md states
  the per-namespace install contract.

- **Freeze/quiescing claims made honest across the docs.**  Quiescing
  is labelled beta wherever it is offered (README feature list,
  docs/1, the operator bundle text); the CHANGELOG claim "bounded
  unconditionally" is now "bounded on every path the driver runs",
  with the documented outsider exception named; and the
  "recovered automatically" promise for a detached device carrying
  an outsider's freeze is gone - recovering that state is a
  deliberate act, whoever performs it.
- **docs/6 discloses what the purged pod logs actually contained.**
  An external review disproved the recorded "zero credential
  patterns": the logs held kubeconfig remnants including
  service-account tokens and internal addresses - all of them from
  our own, never-public test clusters.  The entry now states that,
  why acceptance still holds (repository private from the first
  commit, exposure limited to GitHub-internal systems, every
  affected cluster ours to rotate or retire at will), and that a
  second local rewrite cannot remove GitHub's `refs/pull/*` refs -
  that would need GitHub support.  Its flip order is fixed too:
  private vulnerability reporting is only offered on public
  repositories, so it now runs immediately *after* the visibility
  flip, not before.
- **Public-content neutrality and stale-reference sweep.**  The
  reference cluster's name is replaced by "the reference OpenShift
  test cluster" in docs/5 and the Containerfile; internal review
  bookkeeping (round/review IDs) is gone from CHANGELOG, docs and
  deploy comments; docs/1 no longer offers VolumeSnapshot/restore
  across the v0.14 rename boundary (snapshot content cannot be
  ingested by the renamed driver - raw copy is the honest route),
  its preflight prose left the code fence, and the dangling
  "upstream issue #65" citation is gone; docs/10 declares itself a
  v0.16-era snapshot and its quiescing section is titled for what
  it validates (file-system, not application, consistency);
  CONTRIBUTING and docs/3 name the bundle drift job and the new
  release.sh dry-run guard; the `dco` CI job now compares the
  trailer's name with the commit author as well as the e-mail,
  making the documented rule the enforced one.

- **Self-service install: an OLM subscription needs no pre-prepared
  namespace anymore.**  Both pods the CSV deploys —
  `cluster-controller-manager` and `csi-controller-plugin` — run
  restricted: no `privileged`, no `hostPID`, no hostPath volume, an
  explicit `allowPrivilegeEscalation: false` / `drop ALL` /
  `RuntimeDefault` securityContext, and on OpenShift they are admitted
  by the `restricted-v2` SCC (asserted against the generated bundle by
  the new `internal/operator/csvpolicy` test).  For this, the last
  host-touching work in the cluster controllers — pool-LV
  `lvcreate`/`lvremove` of the `ThinPoolLv` controller — moved into the
  node DaemonSet's `ThinPoolLvNodeReconciler` (idempotent for all nodes,
  serialized by lvmlockd, conflict-safe status writes), the LVM profile
  is now written only by the node manager, and the CSI controller
  plugin's gRPC socket moved from a hostPath to an emptyDir (its `/dev`
  mount was dead code).  The operand reconciler now ensures the install
  namespace's privileged PSA labels — verifying they stuck — *before*
  the first privileged object is created, and reports cluster policies
  that veto the labels instead of creating admission-doomed pods
  (docs/5-operator.md, "Prerequisite 2": plain namespace, created
  however you like, labels NOT needed; only clusters that enforce
  restricted even on unlabeled namespaces keep needing an admin's hand,
  which is cluster policy, not an operator gap).  Least privilege
  followed: privileged-SCC grants and `use` bindings now cover only the
  two node service accounts, and the operator grants the SCC via
  `escalate` on the named `privileged` SCC (a `use` grant for its own
  SAs would make SCC admission re-privilege the operator pod).
  `deploy/namespace/namespace.yaml` lost its PSA labels accordingly;
  `tests/t/csi-sanity.sh` reaches the controller socket through the
  pod's kubelet emptyDir path.

- **Documentation overhaul for the automation wave (PRs #140/#141).**
  The README gained two quick starts: "install with the operator
  (OpenShift/OLM)" — namespace (labels not needed since the self-service
  install above), then
  OperatorGroup + Subscription, nothing else, with the expectations and
  verification commands — and "install without an operator
  (kustomize)" — the verified `kubectl apply -k` against
  `deploy/kubernetes` (plain Kubernetes) and `deploy/openshift` (whose
  shipped `kubusan` SCC covers the OpenShift grants, no manual
  `oc adm policy` needed with the overlay as shipped).  docs/5 gained
  a user-facing "Install from a subscription" chapter (bundle 0.17.0-beta,
  honest catalog/OperatorHub status), "What the operator creates for
  you" (operand list, level-triggered 60 s semantics, adoption matrix)
  replacing the old "what the CSV does not contain" framing, plus
  Upgrading and Troubleshooting chapters (operand-reconciler log lines,
  including the "operand exists without the kubusan.io/managed marker"
  adoption message).  docs/1 was rebuilt around the new reality: the
  host package installs, `lvm.conf`/`lvmlocal.conf`/`sanlock.conf`
  recipes, the `modules-load.d` drop-in and the per-boot
  `vgchange --lock-start` steps are gone (a short "what changed in
  v0.17" note stands in), the one remaining piece of LVM handwork
  (`vgcreate --shared` with the inline `--config`) is documented as
  such, and both docs now carry an explicit "what stays manual" list —
  PSA-labeled namespace before the Subscription, catalog serving until
  the OperatorHub listing is live, LUN presentation + `pvresize`, the
  one-time `vgcreate --shared`, and the deliberate absence of watchdog
  fencing (`sanlock -w 0`).

- **Reality-sync decides in exactly one place.**  The dm lower-device
  reality check (`internal/manager/node/reality_sync.go`) had the
  issue #58/#60 guards implemented twice — imperative short-circuits
  in the collecting function and mirrored decision branches in
  `decideLowerSync`, four of which production could no longer reach.
  The collector now only gathers observations (dm status, plus the
  local LV size where local LVM is a source of truth at all) and acts
  on the returned action, so a future guard change cannot land in one
  copy and drift in the other.  External behavior is unchanged; one
  read-only `lvs` size probe per healthy-device attach is the price —
  the same size the normal path's `ensureThinLvSize` queries moments
  later anyway.

- **The forced-takeover annotation is consumed by one implementation.**
  The ONE-SHOT consumption of `kubusan.io/force-activate` (optimistic
  retry over a fresh read, remove only while the annotation still
  names this node) existed identically in the ThinPoolLv node
  controller and in CSI `NodeStageVolume`; both now delegate to
  `internal/common/takeover.Consume`.  Protocol and log lines are
  unchanged.


### Removed

- **The write-only `Status.ThinLvs[].State.Active` field of the
  ThinPoolLv CRD.**  The activation-path metadata had no consumer —
  only the node controller's status stamp ever produced it, and the
  source TODO itself asked whether it was used.  Removing it shrinks
  the CRD schema and every active-LV status write; display metadata
  only, no behavior depends on it (stored objects lose the key on
  their next status write, the regenerated CRD prunes it).

- **Dead exported helpers and a comment that promised users.**
  `commands.LvmLvHasTag` (no production caller),
  `commands.IsTimedOut` (nothing branched on it; branch with
  `errors.Is(err, commands.ErrTimedOut)` on the sentinel, which stays
  and is now what its documentation names), `HostProvisioner.HostID()`
  (its comment claimed log and lockspace-starter usage neither had)
  and the test-only `slices.Filter`/`slices.SetsEqual`.


### Fixed

- **The operand's cluster-scoped RBAC now carries the `kubusan-`
  prefix** (`kubusan-manager-role`,
  `kubusan-manager-cluster-rolebinding`).  The bare `manager-role` was
  operator-sdk's default name; other operators' garbage collectors
  reclaim such bare defaults as their own orphans — an ACM
  hive-operator was audit-proven to delete `clusterrole/manager-role`
  every ~30 minutes on a hosted cluster, stripping the driver's
  read-only cross-namespace access between re-applies (403 backoff,
  wedged snapshot creation; docs/10 kept this honest since November as
  an external lab actor).  The kustomize install docs name the two
  old objects for manual removal (docs/5-operator.md, "Upgrading").

- **A deferred thin-pool activation pass is now requeued instead of
  waiting for an unrelated event.**  The pool-activation gates above
  defer a pass whose VG lockspace is not up yet - but the lockspace
  comes up on lockd's own clock, and nothing about the ThinPoolLv
  changes in the meantime, so no watch event ever reached the waiting
  node again: the first thin-pool provisioning that ran ahead of the
  lockd start on a node hung until some external event kicked it.
  (Before the gates existed the activation command itself failed in
  that window, and the error backoff requeued it implicitly - the
  deferral branch of the v0.17 activation gates lost that
  self-healing.)  Every error-free deferral - the lockspace gate and
  the takeover hold on a foreign activation owner - now re-arms its
  own 20 s timer; deferrals stay error-free (no Warning events, no
  error-state churn), and refused activations keep the workqueue's
  error backoff as their only retry clock.

- **Thin pools flagged `needs-check` are no longer silently
  re-activated into an empty-metadata state.**  A thin pool can close
  uncleanly when the lock-manager sidecar on the holder node of an
  RWX block volume restarts, and the kernel then flags the pool
  `needs-check`.  Because the driver injected `thin_check_options =
  ["-q", "--clear-needs-check-flag", "--skip-mappings"]` and
  `validate_metadata = "none"` into every LVM call, the re-activation
  path validated nothing: the kernel treated unreadable metadata as
  fresh and committed an empty mapping table, so volumes read back as
  zeroes while their data LV still held the payload (issue #165).
  Pool activation is now gated: the node controller starts the
  lockspace (`vgchange --lock-start`) before its first activation
  attempt and refuses needs-check pools with
  `Available=False/ThinPoolNeedsCheck`, a Warning event and paced
  retries; the lease keeper refuses to re-lock needs-check or
  unreadable pools at all.  Additionally, because the needs-check flag
  does not cover every damage shape - a torn dm-thin superblock reads
  as clean `lv_attr`, and that is exactly the TransId-reset form the
  incident showed - the controller now validates the metadata of an
  inactive pool before every activation: a zeroed superblock block on
  top of written metadata never passes (a pool whose metadata LV is
  entirely zeros was never activated - the kernel formats it on first
  activation - and does), and a full `thin_check` (without
  `--clear-needs-check-flag`, over a read-only copy of the metadata
  LV's extents, using the image's own tools) must pass; otherwise
  activation is refused with
  `Available=False/ThinPoolMetadataUnreadable` and the same
  Warning-event pattern, and the lease keeper additionally refuses to
  re-lock pools whose superblock reads zeros.  The operator playbook
  (thin_check/thin_repair with the tools shipped in the driver image)
  is in `docs/5-operator.md`.

- **The lock-manager sidecar no longer crash-loops hosts it must
  stand by for.**  Its startupProbe ran
  `lvmlockctl --info`, but AF_UNIX connections only answer inside the
  network namespace that created the listening socket — a
  host-managed `lvmlockd` (the documented adoption path) is
  unreachable from the pod netns, so the probe failed forever and
  kubelet killed a container that was behaving correctly.  A
  client-side probe cannot tell "foreign daemon alive in another
  netns" from "no daemon", so the probe is gone rather than made
  mode-dependent: the supervisor's self-exiting design *is* the
  liveness signal, and the node controller waits on the socket itself
  before starting lockspaces.  The standby-detection blindness itself
  is documented in `internal/lockd/lockd.go` and queued for wave H.

- **The privileged SCC grant no longer drops concurrent writers
 .**  The operand reconciler read the SCC `users` list,
  appended the node service accounts and merged the result back — a
  plain merge patch applies unconditionally, so anything a cluster
  administrator added to the same SCC in the read-modify-write gap was
  silently lost.  The grant now carries a resourceVersion precondition
  and retries the whole read→merge→patch on Conflict (the upstream
  optimistic-concurrency idiom), so every attempt merges into the
  freshly read list; `TestSCCGrantConflictRetry` plants an
  administrator-style concurrent write and pins both the retry and the
  precondition.

- **The storage preflight's cross-node quorum now fails in both
  directions.**  The planned node set of the
  `storage-preflight` DaemonSet — not the nodes that happen to report —
  is the quorum baseline: a planned node that never reports fails by
  name, a `desiredNumberScheduled` gap (taints, NotReady nodes the
  DaemonSet cannot plan onto) fails, and node-local disks no longer
  fail every other node — a shared VG's PV and thin-pool views are
  compared only among the nodes that see the VG, and same-wwid devices
  are checked for conflicting sizes (`tests/preflight/quorum_test.sh`
  drives the collector offline against a stub kubectl).
- **`release.sh` was red on main, missed version pins, and had no
  safety rehearsal.**  Its install-URL checks still targeted docs/1
  (the quick starts live in the README now), so a run aborted
  mid-way leaving a modified tree; the preflight kustomization's
  image pin, the current-version references in README/docs/5
  (banner, quick-start tag, operand image, CSV names) and the
  generated files were not part of the bump; and a bump that
  silently did nothing passed the prefix greps (v0.17.0 matches
  inside v0.17.0-beta).  Now every doc version reference is bumped
  and verified token-exact, `make generate` runs before
  `make bundle`, everything the CI drift job diffs is staged with
  the release commit, `--dry-run` executes the whole flow and
  restores the tree via trap (exit 1 on any finding), and the run
  ends with the manual OLM follow-up reminder
  (spec.replaces/skipRange in the community-operators CSV).  A new
  CI job, *release.sh dry-run*, runs the rehearsal on every push/PR
  against the version the beta line rolls into - no push, no tag,
  no registry access.  The README quick-start URLs are quoted in
  their console fences (an unquoted `?` is a zsh glob).
- **The operator bundle described pre-v0.17 reality.**  The CSV
  said filesystem snapshots are captured "without a file system
  freeze" - the driver has offered a beta quiescing window since
  v0.16 and is the only freeze agent on the file systems it mounts
  - and its Prerequisites still demanded host lvmlockd/sanlock
  setup, kernel-module loading and a pre-created shared VG, which
  since the v0.17 automation wave the driver containers perform
  themselves (LUN presentation and one `vgcreate --shared` remain
  administrative).  The snapshot CRD schema carried the same stale
  claim through the API doc comment.  Text corrected at all three
  sources; bundle regenerated (byte-stable, createdAt pinned).
- **The K11 dead-client re-check runs again after the export was already
  stopped.**  `awaitClientDetach` promises that past the
  drain deadline the wait is re-armed so a later pass re-checks the
  remaining clients — a node that died only after the first deadline
  pass is then pruned.  That re-check was dead: it lives inside the
  drain handshake, which the export-host loop gated on `spec.path != ""`,
  and the very deadline pass that proceeds with the abrupt teardown
  clears `spec.path`.  A client whose node became NotReady afterwards
  was never pruned, and the export (plus the backing LV and the
  activation handoff riding on it) waited forever — the exact
  forever-wait K11 was introduced to end.  The deadline-pass handshake
  now re-runs whenever a drain was requested, its deadline passed and
  clients remain, independent of `spec.path`.  Pin:
  `TestHandoffClientDiesAfterPathClearedIsPrunedOnRecheck` (healthy
  client at the deadline, dead one pass later, export released on the
  re-armed wake).

- **The frozen-superblock ("Q8") auto-recovery on detach was removed as
  dead code and hazard — the detach path now reports honestly.**  `RemoveForDetach` used to answer remove-EBUSY with a
  temporary mount → FITHAW → umount cycle whenever the device was
  unmounted and its open count was above zero.  The decisive read,
  `/sys/dev/block/MAJ:MIN/open`, exists on no kernel (verified against
  6.x sysfs trees), so the check always failed and the recovery never
  fired — the AUTO-REPAIR log line was fiction, kept green by unit tests
  that faked the very sysfs file.  Repairing the detection "as written"
  would have made the cycle live for the first time: the first transient
  opener (udev, a scanner, a block-mode volume of a starting pod)
  matches the remaining conditions, and the cycle mounted the device
  read-write without an fstype behind its holder.  `RemoveForDetach` now
  only diagnoses (read-only: device node present? mounted anywhere on
  the host?) and, for the unmounted-but-open state, fails with
  "frozen device still open; manual recovery required" — naming the
  holder-hunt and the manual FITHAW escape — while the reconcile requeues.
  Pins: the rewritten
  `internal/common/dm/frozen_recovery_test.go` (never mounts even on the
  old leak signature; honest verdict only when the diagnosis can back
  it).

- **A second snapshot taking over an expired freeze window now aborts
  like an owner timeout instead of clearing it quietly.**
  `Volume.status.freeze` owned by another snapshot whose deadline had
  passed was garbage-collected silently by the next snapshot's create:
  no `KubusanFreezeTimeout` event, no freeze-failure backoff and —
  worst — no withdrawal of the capture that the dead window may already
  have ordered into the ThinPoolLv, which then leaked or poisoned a
  later window.  The takeover now runs the same abort path as the
  owner's own expired window: warning event on the volume, one rung on
  the per-volume failure ladder, and `RemoveBlob` withdrawal of the
  foreign capture with its draining marker so the foreign snapshot's
  next window finishes the teardown before re-freezing.  Pins:
  `TestQuiesceForeignExpiredWindowAbortsLikeOwnerTimeout` (pure
  decision; the scripted BlobManager asserts the foreign withdrawal and
  the marker) and the reworked `TestQuiesceClearsForeignExpiredRequest`
  (event plus backoff park, no silent re-freeze).

- **Duplicate-node verification during NBD export replay queries the
  real node list.**  `qemu-storage-daemon` keeps no block
  backends, so `query-block` answers an empty list even while
  `blockdev-add` nodes are live.  The duplicate-node check the export
  path relies on asked `query-block` anyway and expected a fabricated
  reply shape, so every idempotent export replay after a manager
  restart was rejected forever with "query-block does not list the
  node" and the startup rebuild adopted nothing from a surviving
  daemon.  The check now queries `query-named-block-nodes` and parses
  the real `BlockDeviceInfo` shape (top-level `node-name` and `file`,
  `image.filename` as documented fallback) captured live from
  qemu-storage-daemon 10.2.2; the QMP fakes in the tests only speak
  captured real replies from here on.  Pins:
  `TestStartExportReplayAfterManagerRestart`,
  `TestBlockdevAddDuplicateSameFileAccepted`,
  `TestSyncBlockdevStateRebuildsFromDaemon`, `TestSyncServerStateStartup`,
  `TestQueryNamedBlockNodesRealShape`.

- **The `kubusan.io/force-activate` takeover annotation is now consumed
  on the volume node path too.**  The annotation exempts
  the named node from `NodeStageVolume`'s cross-node RWO guard — the
  stage error even tells the operator to set it — but only the
  ThinPoolLv node controller ever consumed the one-shot command.
  Linear/volume-mode volumes have no ThinPoolLv, so after a completed
  takeover the annotation named the node forever and silently disabled
  the guard for every later conflict on that volume.
  `NodeStageVolume` now removes it after a successful stage on the
  named node (fresh read, no-op when gone or aimed elsewhere, best
  effort — a failed cleanup only defers to a later stage).  Pin:
  `TestNodeStageVolumeForceTakeoverConsumedOnVolumePath`.

- **`preflight-storage` now checks shared (lvmlockd) volume groups end
  to end (two gaps the acceptance run on the reference OpenShift test
  cluster found back to back).**  First gap: The
  preflight ran its LVM queries through its own bounded host runner,
  so — unlike every command the driver itself runs (`commands.Lvm`) —
  they went out WITHOUT the settings the driver injects via `--config`:
  on a sanlock shared VG every `vgs`/`pvs`/`lvs` query answered
  "requires lvmlockd" (exit 1 on every node) while docs/1 shows exactly
  such a VG (`shared=true`, `lockspace=started`) as the example.  The
  production Env now passes its argv through the new
  `commands.WithLvmConfig` — the same injection, in the same position
  (directly after the verb), composing with the preflight's own
  `--devicesfile` scoping.  Non-lvm commands (`lsblk`) are untouched,
  and plain VGs stay fully usable under `use_lvmlockd = 1` (config.go
  documents why for each setting).  Second gap: fixing the first
  exposed the next wall: the lockspace probe asked the HOST for
  `lvmlockctl`, but since
  the containerized lock stack (issue #138) hosts carry no lock daemon
  and no `lvmlockctl` binary — on the documented zero-handwork path
  the preflight failed with `No such file or directory`, directly
  contradicting the beta's promise.  The probe now runs the
  `lvmlockctl` that ships in our image (lvm2-lockd) INSIDE the
  preflight pod against the host's published
  `/run/lvm/lvmlockd.socket` — no `--config` and no `host_id` needed
  (a pure daemon query), joined into the daemon's network namespace via
  the shared host PID namespace because `lvmlockctl --info` transfers
  its answer over an ABSTRACT socket (measured: from a foreign netns
  the bind fails "socket error -98" or the reply never arrives); the
  DaemonSet gained a `host-run` mount mirroring the node DaemonSet.
  Where no lock daemon answers, the report now names the operational
  cause ("no lock daemon answering on this node … the driver runs it
  as the lvmlockd sidecar") instead of a binary hunt, and the
  `lockSpace()` matcher was pinned to the live `lvmlockctl --info`
  format measured in lab3 (VG stanza + `LS` line; the daemon lists
  only started lockspaces), with the older `lockspace lock_start`
  spelling still accepted for native-lockd hosts.  The preflight
  DaemonSet is outside the operand/bundle render
  (`deploy/kubernetes` does not include it), so no
  operands/extras/bundle regeneration is implied.  New fakeexec and
  fixture-based tests pin the command shape of both paths, the probe's
  container-local placement, and every lock state's verdict.

- **The install traps the acceptance run found around a fresh OLM
  subscription are
  gone (issue #139).**  A subscription used to need manual work before
  and right after the CSV turned Ready, each step a CrashLoop or a
  silently half-working driver if forgotten: applying the extras
  DaemonSets, pre-creating the namespace with privileged PSA labels,
  granting the privileged SCC to the four driver SAs *before* the CSV
  became Ready (the operator Deployment itself is privileged, so this
  included granting the operator its own way in), applying the
  `CSIDriver`, the `VolumeSnapshotClass` and the `aggregate-kubusan-view`
  ClusterRole.  The operand reconciler (see Added) now performs all of
  it — SCC grants strictly before the workloads — and the privileged-SCC
  `use` rules ride in the CSV's clusterPermissions, so even the
  operator's own pods pass SCC admission on a cold cluster.  The one
  remaining manual step is inherently pre-operator: on a dedicated
  install namespace, its privileged PSA labels must exist before the
  operator's first pod schedules (no pod can lift its own admission
  gate); documented in docs/5-operator.md and `extras/README.md`.

- **`dm.IsLvmActive` no longer reports every volume active on a fully
  quiesced node (second root cause of the snapshot livelock, found
  while verifying the snapshot-activation fix in the 3-node lab).**
  When a host has no
  device-mapper devices at all, `dmsetup info --select ...` answers the
  selection with the fallback sentence "No devices found" on stdout and
  exit 0 (with at least one dm device present an unmatched selection
  prints nothing).  The probe reads stdout, so on exactly the quiet node
  every lookup looked active: the on-demand thin-pool activation for a
  pinned snapshot create skipped its `lvchange --activate ey` (it
  believed the pool was already active), stamped the claim anyway, and
  the create kept livelocking against the pool that stayed deactivated -
  masking the fix above in the lab while the unit tests (feeding an
  empty report) passed.  The sentinel now reads as inactive; a
  table-driven `IsLvmActive` test pins report-row, sentinel, empty,
  stderr-noise and failure cases.

- **The serial-console guest harness parses long commands correctly
  (test infra; three harness bugs from the acceptance run on the
  reference OpenShift test cluster).**
  `tests/kubevirt/guest_console.py` searched the begin-marker boundary
  as `__B_<tag>__` while it printf-emits `__B_<tag>_`, so the boundary
  was never found and the "drop the first line" echo fallback failed on
  the 80-column hard wrap of long commands - echo fragments leaked into
  the captured output and `vm-migration-zero-eio.sh` could never pass
  its writer-log asserts.  Sender and parser now share one marker
  constant (both trailing-underscore forms accepted), the boundary is
  the LAST marker occurrence, and the fallback drops the echoed command
  by matching it against the leading text ignoring wrap line breaks.
  The parsing is a pure importable function with table-driven unit
  tests including wrap cases (`tests/kubevirt/test_guest_console.py`).
  In `vm-migration-zero-eio.sh`: `status.attachedToNodes` /
  `spec.clients` are rendered by kubectl's jsonpath as JSON arrays
  (`["node"]`) without spaces, so the substring assertions
  `*" ${node} "*` never matched - membership is now element-wise
  on the normalized list; and the activation-handover history verdict
  now waits for the target node to actually appear in the 2 s sampler
  log before stopping it, closing the race where the CR had migrated
  but the sampler had not yet recorded it.  Functional
  re-validation of the whole zero-EIO scenario is the assessment
  round on the reference OpenShift test cluster's job; the separately
  patched verification there (2/2 migrations, ERR=0/IOERR=0, every
  migration target attached) showed the product behaviour is sound
  once these harness bugs are out.

- **A snapshot of a quiet volume no longer livelocks on a full,
  deactivated thin pool (issue #92 family, seen in the acceptance run
  on the reference OpenShift test cluster).**  Filling a volume past
  the autoextend threshold while
  its writer pod runs, deleting that pod (the node controller
  deactivates thin LV and pool), and then taking a snapshot used to
  hang forever: the snapshot `lvcreate --snapshot` fired against the
  *inactive* pool, LVM refused with "free space in thin pool ...
  reached threshold" (exit 5), and the autoextend pass could neither
  measure nor extend an inactive pool, so the bounded 10 s retry spun
  without progress and the VolumeSnapshot never reached readyToUse.
  The node-side activation decision now mirrors the cluster-side
  assignment: work pinned through `ThinPoolLv.Spec.ActiveOnNode` that
  requires a live pool - pending thin LV creation (snapshots included)
  and extension - activates the pool on the assigned node first, so
  the same reconcile measures usage, extends the pool and completes
  the create (pool-only activation: no Volume attach, staging or NBD
  export; the pool winds down again when the requesting controller
  clears `Spec.ActiveOnNode`).  Deactivation and removal transitions
  deliberately keep flowing through the drain-guarded deactivation
  branch (issue #60).  A status write through the activation-claim
  helper now also advances the reconcile copy's resourceVersion so a
  follow-up status update in the same pass no longer conflicts with
  the claim itself.

- **Clone-source detection no longer matches user-chosen volume
  names.**  `InterestedNodes` recognized a temporary clone-source LV
  by `clone-` anywhere in the LV name, so a volume merely named e.g.
  `x-clone-1` pinned pool activation to the current owner for as long
  as its LV was active — a volume that is not cloning at all.  The
  match is now the exact generated prefix `thin-clone-`, the same
  precise chain the orphan reclaim applies.

- **Four misleading observability spots.**  The `UpdateThinPoolLv`
  failure log inside `SnapshotBlob` said `CreateBlob` (copy-paste,
  pointed error-hunting at the wrong function); the "sourceThinLv not
  found" error log reported `<nil>` as its error context and now
  carries the BadRequest the call returns; the CreateBlob park said
  "waiting for thin pool creation" while waiting for the thin LV; and
  one doubled "the The" in an NbdExport reconciler comment.


### Security

- **Updated `google.golang.org/grpc` and the `golang.org/x/*` libraries
  to their patched releases.**  The shipped dependency set contained
  reachable advisories (GO-2026-6610, GO-2026-6611, GO-2026-6612,
  GO-2026-6617, GO-2026-5026, GO-2026-4918: HTTP/2 framing/HPACK
  issues in `golang.org/x/net`; GO-2026-6443: server panic via a
  missing authority/Host header, GO-2026-6348: memory exhaustion via
  HTTP/2 DATA fragmentation, GO-2026-6061, GO-2026-4762 in `grpc`;
  GO-2026-5970 in `golang.org/x/text`).  The CSI gRPC server is only
  reachable on the node-local unix socket, so no deployment exposed
  these to the network, but they are closed now: grpc v1.83.2,
  x/net v0.60.0, x/crypto v0.57.0, x/text v0.42.0.  The x/net fix
  level requires the Go 1.26 language version (see Changed).

- **The operand reconciler's RBAC can no longer be traded for
  cluster-admin.**  The `kubusan-operand-bootstrap`
  ClusterRole used to hold `get/list/watch/create/update/patch/escalate`
  on *all* ClusterRoles: one stolen operator token could edit (or
  create, with aggregation labels) any role in the cluster.  The grant
  is now pinned to the single role the reconciler owns,
  `aggregate-kubusan-view` (name-scoped `get/update/patch`, plus a
  `create` the API server's escalation protection caps at the
  operator's own permission set — and the reconciler now holds exactly
  that role's aggregated reads itself, so `escalate` is gone from
  roles/clusterroles entirely).  The node DaemonSet grant moved from
  cluster-wide to a Role in the install namespace
  (`operand_daemonsets.yaml`; on the OLM path it arrives as CSV
  `permissions` and OLM scopes it to the targeted namespace).  New
  proofs: `internal/operator/operands/rbac_envtest_test.go` (full
  reconcile pass as the operand service account against the real
  RBAC authorizer, plus the forbidden escalation attempts) and
  `internal/operator/csvpolicy/rbacpolicy_test.go` (whitelist over the
  YAML and the CSV shape).

## v0.17.0-beta — 2026-11-30

What this section lists is where the pre-release tag stood when it was
cut.  The tag is rolled forward on the beta line, so the section above
(`[Unreleased]`) ships on the same `v0.17.0-beta` tag today — read the
two sections together for what the tag carries.

### Fixed

- **The driver image pins a PATH that includes the sbin dirs.**  Host
  tools are resolved through `nsenter` in the HOST filesystem with the
  container's environment; CRI-O on OpenShift 4.22 gives containers a
  PATH without `/usr/sbin`, where RHEL/RHCOS keeps `lvm`, `dmsetup` and
  the `mkfs.*` binaries — every host command failed with exit 127 and
  `CreateVolume` timed out.  The k3s lab runtimes happened to include
  sbin, which is why this only surfaced on OCP.

- **A hung host command can no longer wedge a reconciler forever.**
  Every command run through `internal/common/commands` (`RunOnHost`,
  `RunInContainer`, the LVM/dmsetup/nbd-client helper chain) now carries
  a default 300 s bound, enforced by injecting coreutils
  `timeout -s KILL` INSIDE the `nsenter` invocation: `nsenter` forks, so
  killing only the local wrapper (what a canceled context used to
  achieve) left the real process running on the host - a single stuck
  `lvs` blocked that volume's reconciles permanently, quiesce thaw
  included.  The host-side `timeout` kills the real process in the host
  namespaces, `exec.Cmd.WaitDelay` keeps inherited pipes from blocking
  `Wait`, and expiry surfaces as a structured error (`ErrTimedOut` /
  `IsTimedOut`) so callers can requeue with a clear message.  Tunable
  with `KUBUSAN_HOST_CMD_TIMEOUT` (seconds; `0` disables), overridable
  per call via `RunOnHostWithTimeout`/`RunInContainerWithTimeout`.  The
  `*Context` variants keep their previous unbounded contract for
  long-running-by-design operations (dd clone population, blkdiscard
  zeroing, `umount` under the reconcile context); a caller-provided
  deadline is now additionally enforced host-side so it kills the real
  process, and the bounded NBD probe keeps its own 5 s bound without
  double-wrapping.  D-state I/O (a process stuck in uninterruptible
  storage I/O) remains unkillable by design - the bound only releases
  reconcilers once the kernel lets the command go.
- **An activation hand-off no longer wounds the consumer that takes it
  over (zero EIO).**  During an RWX activation hand-off, the surviving
  consumer node that claims the activation ran its reality-sync
  AUTO-REPAIR against its own dm stack while the hand-off was still in
  flight: the drain handshake had just dropped the NBD lower onto the
  zero placeholder, and reality-sync read that transitional state as a
  crash wedge and force-removed the upper device the local pod still
  held open.  `dmsetup remove --force` does not politely fail on an open
  device - it takes the mapped device away from its holder, whose I/O
  then fails as `Buffer I/O error` until a resume reloads a real table
  (measured 26 failed writes over ~13 s in the lab3 repro).  Reality-sync
  now waits out the hand-off window (this node claimed the activation but
  the backing LV is not active here yet) without touching the stack or
  consulting local LVM, and AUTO-REPAIR never tears down a device with a
  non-zero (or unreadable) open count: it lets the attach flow swap the
  lower device with its single atomic `load` + `resume --noflush` pair
  once the local LV is ready, which queues in-flight I/O instead of
  failing it.  The bounded drain deadline stays the fallback.
- **A dead client node no longer stalls the activation hand-off, an
  online expansion, or the export teardown forever.**  After the drain
  deadline `awaitActivationDrain` let the migration proceed, but the
  export release waits for `spec.clients` to empty and the export's own
  deletion waits for it too - a client whose node died can never send its
  `DisconnectClient`, so the promise of a bounded wait was not kept.
  Past the deadline (and, on the deletion path, whenever an export is
  going away) clients whose node is provably unhealthy are now pruned
  from `NbdExport.spec.clients`: the Node is gone from the cluster or its
  Ready condition is not True.  Clients on Ready nodes are never pruned,
  an unreadable Node is kept, and each prune emits a Warning event
  `ActivationDrainPrunedClients` naming the clients on the Volume (or on
  the export while it is being released).  `Volume.spec.attachToNodes` is
  deliberately untouched: it is the cross-node single-writer guard of the
  RWO enforcement fix, and only the forced-takeover runbook may change
  it.  The node controllers gained a cluster-scoped `nodes get` for the
  health check.

- **The force-takeover annotation is one-shot.**  The completed
  `kubusan.io/force-activate` command used to keep re-asserting
  activation level-triggered forever, so a leftover annotation could
  flip ownership back from a later, live owner.  Establishing the
  takeover now consumes the annotation (level-triggered and crash-safe,
  retries during the takeover unaffected); the `ForceActivated`
  condition holds as the audit trail and stand-down evidence until the
  pool deactivates.  Annotating the same node again re-arms a fresh
  takeover (runbook updated).  A consumed command no longer exempts
  `NodeStageVolume` either.

- **`CreateVolume` rejects Filesystem volumes with multi-node access
  modes with `InvalidArgument`.**  A Filesystem capability combined
  with any `MULTI_NODE_*` mode used to pass creation and then wedge
  `NodeStageVolume` forever (the stage path rejects multi-node mount
  capabilities), leaving the pod in ContainerCreating permanently.
  Shared Filesystem volumes are unsupported until that feature lands
  (see the support matrix); `ValidateVolumeCapabilities` mirrors the
  rejection, including for legacy CRs that still carry such modes.
  Multi-node Block is unchanged - it remains the supported RWX data
  path.

- **`NodeExpandVolume` reports not-yet-converged growth as a RETRIABLE
  error (`Unavailable`).**  The transient "device growth has not
  converged on this node yet" answers (block and filesystem paths) used
  `FailedPrecondition`, which kubelet treats as terminal for online
  expansion - a merely-lagging device became a permanently "resized but
  ungrown" volume.  `FailedPrecondition` is kept only where expansion is
  genuinely impossible (no device path).

- **`NodeUnstageVolume` no longer fails forever once the staging path
  is gone.**  The mount-point probe reported the missing path as
  `Internal`, which kubelet retried endlessly, so the volume never
  detached although nothing was left to unmount.  `fs.ErrNotExist` is
  now treated as already-unstaged and the detach bookkeeping proceeds,
  mirroring the gone-volume handling.

- **`NodePublishVolume` is idempotent.**  Kubelet replays the call
  across its restarts; the unconditional bind used to stack one more
  mount on the target per replay (unpublish only removes the top one),
  and the block symlink was needlessly removed and recreated, briefly
  unresolvable for consumers.  A target that is already a mount point,
  or a symlink that already points at the staging path, now completes
  as a no-op success.

- **`NodePublishVolume` honours the CSI `readonly` flag (RO-1).**  A
  read-only Filesystem publish no longer gets a writable bind mount
  (mount-utils' bind+remount/ro pair is used), and a read-only Block
  publish now sets the node's dm device read-only (`BLKROSET`, verified
  via `--getro`) before the symlink is handed out.  If the read-only
  mechanism fails, the publish fails - the driver never silently hands
  out writable for a read-only request.  Block read-only persists until
  detach; see the "Read-only mounts" note in the getting-started guide.


## v0.16.1 — 2026-11-30

### Changed

- **The shipped driver no longer logs in zap development mode.**  All
  three loggers (cluster controllers, node controllers, CSI plugin)
  ran with `Development: true`: stack traces attached to every
  warning, `DPanic` promoted to panic, and debug-level logging.  They
  now use the zap production defaults.  Consequence: the default
  encoder is JSON, like the external CSI sidecars next to them - pass
  `--zap-encoder=console` to get the old human-readable layout, and
  `KUBUSAN_DEV_LOGS=true` (or `--zap-devel`) restores development mode
  entirely.
- **Container images: non-EOL runtime base and a pinned builder.**  The
  driver image moved from `quay.io/fedora/fedora:40` (end of life since
  May 2025 - `dnf update` delivered nothing new for a privileged
  driver) to `quay.io/fedora/fedora:45`, the current stable release,
  with all runtime packages (`nbd`, `qemu-img` including
  `qemu-storage-daemon`, `util-linux-core`, `e2fsprogs`, `xfsprogs`)
  verified present in the Fedora 45 archives.  The builder is pinned
  to the digest behind `quay.io/projectquay/golang:1.24` (the registry
  publishes no patch-level tags), so builds no longer drift when the
  floating tag moves; the Go toolchain itself stays 1.24.

### Fixed

- **Single-node (RWO) volumes are now enforced across nodes in
  `NodeStageVolume`.**  With `attachRequired=false` the attach-detach
  controller never sees these volumes and the scheduler does not
  enforce RWO, so a pod binding an already-mounted RWO PVC could stage
  it on a second node: two ext4 rw globalmounts of one device, the
  second node's mount-fsck "correcting errors" under the first node's
  open files.  Staging a single-node volume that another node still
  holds now fails with `FailedPrecondition` naming the foreign node
  and the force-takeover annotation runbook; same-node re-stages,
  multi-node (RWX/ROX) volumes, and an active
  `kubusan.io/force-activate` takeover are unaffected.
- **Activating a volume for a clone no longer detaches its source.**
  The interested-nodes reorder for an active clone-source LV deleted
  the pinned node from the caller's slice in place - the live
  `Spec.AttachToNodes` of the source's Volume - so the owner silently
  removed itself from its own attach list seconds after the clone was
  created and the detach path tore the device out from under its
  mounted file system.  The reorder now works on a copy.
- **The NBD server can no longer bind an export to a stale block
  node.**  The QMP node map was in-memory only and a duplicate
  `blockdev-add` was swallowed as success, which was safe solely
  because qemu-storage-daemon restarts in lockstep with the manager
  pod (verified: process kills take the daemon with it).  Node names
  are now deterministic (`nbd-` + a hash of the export name, always
  under QEMU's 32-byte limit), the export map is rebuilt from the
  daemon's own `query-block` state at startup, and a duplicate node
  whose backing file differs from the intended LV is a hard error -
  the export is refused instead of silently serving the wrong device.
  Latent-only on today's pod-coupled architecture; this removes the
  fragility should the daemon ever be decoupled.
- **The abandoned-CR sweep no longer destroys Retain-policy data.**
  Deleting the PersistentVolume object - the standard way to keep a
  Retain volume for later reuse - made the real `Volume` CR look
  exactly like an abandoned provisioning, and the sweep deleted the CR
  and with it the logical volumes within one sweep interval.  The
  sweep now permanently stamps a `kubusan.io/pv-observed` annotation
  on every CR it has ever seen a bound PV for (warning event
  `RetainedByPvObservation`) and refuses to reclaim those; only
  volumes that never bound at all stay reclaimable.
- **Generic ephemeral inline volumes are no longer reclaimed while
  live.**  The stale-attach sweep followed only `persistentVolumeClaim`
  references, so a pod's ephemeral volume lost its in-use marker and
  was unmounted and detached after the grace period.  The sweep now
  resolves a pod's ephemeral claims through the claim object to its
  bound volume (same name derivation as the kubelet, vendored from
  upstream), and an open-count check immediately before mutating
  refuses the teardown while the device-mapper device still has
  holders.
- **Offline resize no longer advertised `Available=True` during the
  tail wipe.**  Three status-condition updates were chained with Go's
  short-circuit `||`, so whenever the first one changed, the
  `Available=False` and `Abnormal=True` updates never ran - the volume
  claimed full availability while its file system was still being
  grown.  All three are now evaluated independently.
- **A Linear clone or restore no longer exposes the previous tenant's
  bytes inside the copied range**.  The population
  copy runs `dd conv=sparse`, which skips zero blocks in the *source* -
  so wherever the snapshot had zeros, the target LV kept whatever it
  held before, and the tail wipe only covered
  `[sourceSize, targetSize)`.  The copy work now zeroes the *whole*
  target LV first (`blkdiscard --zeroout`, with a full-size `dd`
  zero-fill fallback for devices without discard support) before
  copying; post-wipe reads return zeros, so the sparse copy stays both
  fast and safe.  Thin volumes never had the hole (unprovisioned thin
  blocks read back as zeros) and are unchanged; `UnsafeFast` remains
  the documented opt-out of every wipe guarantee.  A retried reconcile
  re-runs wipe+copy as one unit while `safe-offset` is still 0.
- **A clone deleted before it finished can no longer leak its
  temporary snapshot and pin the source pool.**  The cleanup trusted a
  label that was only written after both activations; a target deleted
  inside that window left the temporary `thin-clone-*` LV active
  forever and pinned its pool's activation to one node.  Cleanup now
  derives the temporary LV and its pool from the target's name
  (deterministic), keeps the label only as a fast path, and cuts
  dangling owner references so the GC cascade can never delete the
  source pool itself.
- **The driver never unmounts a frozen file system, and detaching a
  volume recovers from a freeze that survived an outside umount**
  (measured on kernel 6.19).  Unmounting a frozen superblock
  *succeeds* there yet pins the backing device forever (open=1 with no
  userspace holder, `dmsetup remove` wedged on EBUSY, and every later
  mount comes back frozen with the first write in D state).  Every
  driver unmount - `NodeUnstageVolume` and the stale-attach sweep -
  now issues a blind, EINVAL-tolerant FITHAW immediately before the
  umount, whoever froze it; and a detach that meets the leaked state
  created outside the driver (kubelet racing a mount helper, an
  operator's umount) - remove EBUSY, no mount, open count > 0 -
  reported it with the previous bounded-wait behavior.  The automatic
  recovery designed for exactly that state (temporary mount, thaw,
  umount, retry) shipped broken in this release: its decisive sysfs
  read exists on no kernel, so it never fired.  It was removed before
  v0.17.0 as unsafe to enable - see the Unreleased entry.  An outsider
  who freezes *and* unmounts by hand must still thaw by hand; the docs
  say so.
- **The freeze window is now bounded on every path the driver runs**
  (three separate escapes closed).  A node that had frozen the file
  system but could not
  record its confirmation (the API dying at exactly that write) used
  to stay frozen past the deadline forever - within the process and
  across restarts; separately, a broken or pending device flow
  postponed the watchdog entirely, and a failed thaw after a released
  request was only retried by an interleaving lottery.  An expired
  request naming a node now thaws there regardless of confirmation
  state, the watchdog runs on every reconcile whatever the device path
  does, and a failed release-thaw keeps its owner memory so the 5 s
  retry re-issues it.  The auto-thaw memo re-arms per window (a second
  window of the same snapshot is no longer skipped at its expiry), and
  the node's `KubusanThawed` event only appears when the ioctl really
  unfroze something.  The bound covers the driver's own flows; the
  outsider state documented in the entry above (a freeze applied *and*
  unmounted by hand, with no mount left to thaw) stays a manual act.
- **A capture that outlives its freeze window is withdrawn, not
  delivered**.  The snapshot LV an aborted window had ordered used
  to stay pending in the pool and could land long after the nodes
  auto-thawed - then the next window found it, stamped the snapshot
  Available and announced `KubusanFrozen` for a post-thaw capture.  The
  aborting pass now tears the pending LV down, no new window opens
  while a teardown runs, and the frozen-capture claim requires the
  window to still be active.
- **Deleting or reclaiming a snapshot releases its freeze request**:
  a stuck quiesced VolumeSnapshot could be deleted while its
  request, naming the dead snapshot, sat on the source volume forever.
- **The freeze-failure backoff resets when the capture lands, not when
  the nodes confirm**.  A capture that could never land (pool at
  its threshold) reached the confirmation gate in every window and
  reset the ladder there, freezing the application 30 s out of every
  41 s until the VolumeSnapshot was deleted; consecutive failed windows
  now back off 10 s, 20 s, 40 s, ...

### Security

- **The unauthenticated NBD data port is now documented and has an
  opt-in mitigation** (an interim step; TLS/authz stays the v0.17
  item).  `qemu-storage-daemon` serves
  exports on TCP 10809 of the node-controller-manager pods with no TLS
  and no auth.  SECURITY.md gained a known-exposure section (what pod
  network access buys - raw read/write of every volume while it is
  exported - and the trusted-cluster assumption), and
  `deploy/kubernetes/csi/nbd-restrict.yaml` is a NetworkPolicy
  template restricting the port to node addresses: the driver's own
  clients run `nbd-client` in the host network namespace
  (`nsenter --target 1 --net`), so pod sources are exactly the class
  that can be excluded without breaking the data path; the manifest
  documents the placeholder edit and the CNI caveats.

## v0.16.0 — 2026-11-28

### Added

- **Quiesced snapshots (file-system consistency) for Filesystem
  volumes** (issue #97).  A `VolumeSnapshotClass` with the parameter
  `kubusan.io/quiesce: "true"` makes snapshot creation freeze the
  volume's file system on the node that mounts it (the protocol
  already addresses every mounting node, ready for the day Filesystem
  RWX lands - today a Filesystem volume is staged on exactly one),
  take the LVM snapshot inside that quiet window, and thaw again -
  writes block briefly instead of failing, and a crashed orchestrator
  cannot leave a frozen file system behind: the freeze is bounded and
  every mounting node thaws itself at the deadline.
  The guarantee is file-system consistency on the host; guest-level
  quiescing (qemu-guest-agent) and multi-transaction application
  atomicity remain the consumer's tools.  Block-mode volumes reject
  the class with a clear error; the freeze attempt times out within
  30 s and reports `KubusanFreezeTimeout`, and persistently failing
  freezes back off between retries (10 s to 60 s).  Design
  discussion: issue #97.
- Documented the StorageClass parameter `csi.storage.k8s.io/fstype`
  (supported: `ext4` (default) and `xfs`) with an example class in the
  getting-started guide.

### Fixed

- **Snapshot/clone restores of xfs volumes** now work while the source
  volume is still mounted on the same node.  xfs refuses to mount a
  second copy of a file system UUID it already has mounted (surfacing as
  mount(8)'s misleading "bad superblock"), and a restore is
  byte-identical to its source, so such restores failed forever with
  `ContainerCreating`.  `NodeStageVolume` now recognizes a copy whose
  UUID is in use on the node and gives it a fresh one with
  `xfs_admin -U generate` before mounting (replaying a crash-consistent
  copy's log through a temporary `nouuid` mount first); a mount failure
  despite a valid xfs superblock triggers the same regeneration and one
  retry.  ext4 mounts duplicate UUIDs happily and is left untouched.
- **A thin pool that refuses new volumes at its "free space in thin
  pool ... reached threshold" mark no longer livelocks snapshot and
  volume creation** (issue #92).  The node reconciler ran the pool's
  auto-extend check *after* LV creation, so the failing `lvcreate`
  hard-errored the reconcile before the extension could ever happen -
  and every CSI retry re-failed in exactly the same place, with
  growing backoff.  Creation now runs *after* the extend check on
  every pass, and a pool-full refusal is treated as a bounded wait
  (re-probe every 10 s) instead of an error: the pool extends as soon
  as its usage crosses the threshold and the pending create succeeds
  in the same pass, self-healing without operator action.  If the
  volume group cannot follow, the ThinPoolLv reports
  `VGFreeExhausted` as before.
- **Internal `Snapshot` CRs abandoned by external-snapshotter are
  reclaimed instead of leaking forever** (issue #92).  When a create
  never binds - e.g. the pool-full livelock above made CSI
  `CreateSnapshot` time out repeatedly and the user deleted the
  `VolumeSnapshot` before any content bound - nothing ever called CSI
  `DeleteSnapshot`, so the internal CR's finalizer never ran and its
  half-created state pinned the source volume's teardown.  A never
  Available CR whose external `VolumeSnapshot`/`VolumeSnapshotContent`
  (per its CSI binding) is provably gone can never be handed out and
  is now reclaimed through the existing stranded-create path; bound
  restore sources are never touched, and any doubt about the binding
  keeps the CR.  The controller needs `get` on
  `snapshot.storage.k8s.io` VolumeSnapshots/VolumeSnapshotContents
  (RBAC updated).

### Testing

- **Filesystem-mode expansion and snapshot coverage for xfs** in the
  e2e suite: `tests/t/fs-resize-rwo.sh`, `fs-resize-offline.sh`, and
  `snapshot-fs.sh` run the Filesystem online/offline expansion and
  snapshot/restore cycles for whatever file system type the selected
  StorageClass formats.  `KUBUSAN_FSTYPE` (default `ext4`) or
  `KUBUSAN_FS_SC` select the class; an xfs class is created on demand.
  `fs-mount-rwo.sh` now requests 512Mi under `KUBUSAN_FSTYPE=xfs`
  because `mkfs.xfs` refuses to format volumes below 300 MiB.
- New regression script `tests/lab3/pool-full-snapshot.sh`
  reproduces both symptoms against the deployed driver (with a
  self-removing `lvm` wrapper emulating LVM builds without inline
  thin-pool extension, as lab's 2.03.38 would otherwise mask the
  pool-full behaviour) and proves both self-heals.

## v0.15.0 — 2026-11-27

### Changed

- **The project is now KubuSAN** (formerly KubeSAN): Go module and API
  group `kubusan.io`, CSI driver name `kubusan.io`, namespace
  `kubusan-system`, RBAC `kubusan-csi-*`, annotations
  `kubusan.io/<key>`, org `github.com/kubusan-csi`, images
  `ghcr.io/kubusan-csi/*` and `quay.io/kubusan-csi/*`.
  **Breaking for existing installations**: there are none - the
  rename landed before the public launch.  Rationale and the name
  story: `docs/7-kubusan-rename.md`.

### Added

- **Snapshots and clones now work for Filesystem-mode volumes**
  (issue #85).  `VolumeSnapshot` of a thin Filesystem PVC no longer
  returns `Unimplemented`: the driver takes the same LVM thin snapshot
  of the whole logical volume as for block volumes, so the file system
  is captured with its data and mounted back on restore (ext4/xfs both
  fine).  Such snapshots are *crash-consistent* - no guest or file
  system freeze is performed; quiescing (e.g. qemu-guest-agent) stays
  the consumer's tool for application-consistency.  Restores and
  clones must match the captured mode (and file system type when both
  sides name one); the internal `Snapshot` CR records it in the new
  create-once `spec.filesystem`.  Pre-existing block snapshots are
  unaffected.
- Force take-over of an activation owner a node will never release:
  annotate the Volume `kubusan.io/force-activate=<node>` (issue #65).
- Drain handshake on the NbdExport CR makes owner handoffs race-free
  (issue #60).

### Fixed

- Volume attachment no longer wedges when udev creates the
  `/dev/mapper` node asynchronously after `dmsetup mknodes` (PR #70).
- LVM/libdevmapper warnings on stderr can no longer poison size
  parsing and stall thin provisioning (`CombinedOutput` replaced by
  separate stream capture, PR #71).
- **A parked NBD consumer now wakes within seconds after its owner
  moves** (issue #73).  Parking the consumer device during an owner
  handoff is by design; the wake however depended on a single watch
  event without any guaranteed follow-up and read the possibly-stale
  informer cache - one lost edge meant an unbounded park (observed
  12-18 min).  Decisions are now validated against uncached API
  reality (live export + fresh ThinPoolLv) with a guaranteed bounded
  wake (2 s exponential, 30 s cap); consumer convergence after owner
  moves measured at 0-4 s.
- **Stale NBD connections are detected and dropped proactively**
  (issue #86).  "Device configured in sysfs" is not "connection
  alive": our own dm-linear target pins the nbd device even after the
  storage host closed the sockets, so a dead path could be re-attached
  forever.  Check/Connect now probe device reachability with a direct
  read, a startup sweep drops inherited connections whose export is
  gone, and export-gone handling releases bound devices properly.
  Rationale: `docs/8-stale-nbd0-connection-lifecycle.md`.
- **Orphaned `Snapshot` CRs no longer wedge volume deletion forever**
  (issue #93).  A never-bound snapshot whose source volume is gone (or
  terminating) retried `source not found` endlessly while its blob
  registration pinned the origin's finalizer - Released PVs leaked
  until manual cleanup.  Such stranded snapshots are now reclaimed
  (bounded, observable via AUTO-REPAIR log + event); the snapshot
  controller additionally watches source volumes and parked creates
  carry a bounded requeue.  Rationale:
  `docs/9-orphaned-snapshot-create-wedge.md`.

### Testing

- **Official KubeVirt VM consumer canon** (PR #90): nine suite tests
  (`tests/t/vm-*.sh`) run real virtual machines on KubuSAN volumes -
  boot + re-attach, block-mode disks, snapshot/restore (filesystem and
  block) and clones, RWX live migration, disk hot-plug, plus
  infrastructure-failure cases (node plugin killed on the VM's node,
  controller killed mid-snapshot, RWX handoff flap).  One
  `tests/run.sh ... suite` invocation covers pods and VMs; VM tests
  self-SKIP where KubeVirt is absent.  See `tests/kubevirt/README.md`.
- `tests/t/nbd-pod-restart.sh` tolerates the stale-attach sweep's
  reclaim window instead of failing inside it (issue #72; the driver
  self-heals via the sweep - the test now verifies the self-heal).

## v0.14.1 — 2026-11-23

### Fixed

- **Online expansion of block-mode RWX volumes converges on every node
  again** (PR #59, issue #58).  Regression since v0.13.0: the
  reality-sync pass (PR #37) misread the driver's own stale-export
  transition (suspend → zero table → reconnect) as a crash wedge on NBD
  client nodes and raced `dmsetup remove --force` against it — a race
  it can never win against live block consumers, because kubelet never
  re-binds a published block device.  Secondary nodes kept
  old-size devices forever while `NodeExpandVolume` reported success
  unchecked.  Now reality-sync leaves those transition windows alone
  (`NbdClient`/`ExpansionPending` guards, EBUSY falls back to the
  in-place table reload), clients that inherited a pre-expansion
  connection reconnect at the exported size, and `NodeExpandVolume`
  verifies the local device size before claiming success.

### Added

- `tests/power-fail-external.sh` (PRs #57, #61): P4c-T3
  power-failure scenario runner for external clusters.  Node crashes
  run sysrq-b from a privileged executor pod and every crash scenario
  requires observed reboot evidence (node `bootID` change or a NotReady
  phase) before it can pass.  The T3 matrix on a 3-node bare-metal
  OpenShift cluster with real shared-LUN SAN storage passes
  S1/S2/S4/S6/S7 — including the fork's first crash-mid-resize proof
  (`docs/4-power-failure-spike.md`).

### Changed

- Operator bundle: the Kubu mascot is now the project icon (PR #52),
  the maintainer e-mail corrected (PR #51), and the scorecard test
  image pinned by digest (PR #55).

## v0.14.0 — 2026-11-23

### Breaking

- **The project identity moved to the `kubesan.io` domain** (PR #49):
  the Kubernetes API group, the CSI driver name and every derived
  metadata key changed from `kubesan.gitlab.io` to `kubesan.io` — CRDs
  (`volumes.kubesan.io`, ...), CSIDriver, StorageClass `provisioner`,
  VolumeSnapshotClass `driver`, the finalizer, the `managed`/`binding`
  LVM tags, the `claimRef` and `staleAttachSince` annotations, and the
  Go module path (`kubesan.io/kubesan`).  **There is no in-place
  upgrade**: the CSI driver name is recorded immutably in every
  provisioned PV.  Existing clusters keep running on v0.13.x; v0.14.0
  is for new installations.  Data migration routes (snapshot/restore
  across the two installations, or raw copy) are documented in
  `docs/1-getting-started.md` and are manual.

### Added

- Reclamation of stale `spec.attachToNodes` entries (PR #46,
  issue #44): a pod force-deleted (or skipped by kubelet) left
  the node's staging record behind forever, wedging `DeleteVolume` with
  "volume is still staged" and pinning the storage.  A node-level sweep
  now proves idleness via pods→PVCs→PVs on the local node, waits two
  sweeps plus a 10-minute annotation grace, cleans the stale kubelet
  mounts host-side and strips only the local entry; Warning event
  `ReclaimedStaleAttach`.  The node controller gained read-only pod
  access (cluster `manager-role`).

### Changed

- Bundle: the driver image is now pinned to the release tag in the CSV
  install strategy and the extras DaemonSets, not just the
  `containerImage` annotation (PR #47; found by the live OLM install
  test).
- `docs/5-operator.md` records the verified full OLM flow:
  configMap catalog (legacy camelCase list format) → Subscription →
  CSV `Succeeded` → extras DaemonSets → smoke, including the
  OLM-v0.46-specific quirks.
- Removed `artifacts/` (127 MB of logs accidentally committed in the
  v0.12.0 release); the directory is now gitignored.

## v0.13.0 — 2026-11-22

Crash recovery and storage-leak reclamation: node-level reclamation of
orphaned logical volumes, cluster-level GC of abandoned `Volume` CRs,
rebuild of crash-wedged device-mapper targets, startup robustness and a
refreshed OLM bundle.  Validated end-to-end in the single-node qemu/k3s
mini-lab with power-failure scenarios (S1/S2/S4, including reproduction
of the pre-fix wedge) and both reclamation events observed live.

### Added

- Orphaned-LV reclamation (PR #37, node controller): logical volumes
  left behind by a provisioning that crashed before the `Volume` CR
  (or `PersistentVolume`) existed used to survive forever.  A
  throttled sweep deletes volume LVs that carry the
  `kubesan.io/managed` LVM tag, whose UUID matches no `Volume`
  CR and no PV, that are older than a boot-anchored grace period, and
  whose absence is re-checked immediately before deletion; it emits
  the Warning event `ReclaimedOrphanLv`.  Untagged LVs are only
  reported, never deleted.
- Abandoned-`Volume`-CR reclamation (PR #42, issue #39, cluster
  controller): when external-provisioner dies between a successful
  `CreateVolume` and writing the `PersistentVolume`, the CR — named
  after the intended PV — becomes unreachable garbage and pins its
  storage forever.  `CreateVolume` now stamps a
  `kubesan.io/claimRef: ns/name` annotation; a throttled sweep
  reclaims a CR only when it has a provisioned `pvc-<uuid>` name, the
  annotation parses, its claiming PVC is gone, and no PV references
  the volume or the claim (all re-checked right before `Delete`, a
  15-minute grace period applies, and any API error means "keep").
  Deletion rides the existing finalizer flow; the sweep emits
  `ReclaimedAbandonedVolumeCr` and composes idempotently with the
  LV sweep.
- Reality sync (PR #37, node): at startup the node controller
  rebuilds crash-wedged device-mapper targets (suspended or
  zero-length devices whose LV exists) so re-attach converges instead
  of hanging until the next reboot.
- Tests: cross-node snapshot restore proof with copy-efficiency
  measurements (PR #32); CSI server unit coverage raised to 84–100 %
  per server (PR #35).

### Fixed

- The driver no longer panics at startup when its namespace cannot be
  determined (PR #36); it exits with an explicit configuration error.
- The mini-lab S2 orphan check now compares against `Volume` CRs at
  all (PR #40, issue #38 — the combined query silently returned
  nothing for the namespaced half).

### Changed

- All sidecar references migrated off the retired `k8s.gcr.io`
  (PR #33, completing T0.5).
- OLM bundle regenerated from current main (PR #41): picks up the
  resizer `--timeout` (v0.12.1), the node-controller events RBAC and
  the nbdExport CRD name pattern; `BUNDLE_IMAGE` is now pinned to the
  release tag (`ghcr.io/kubesan-csi/kubesan:v$(BUNDLE_VERSION)`).
  `make bundle-validate` is green (operator-sdk v1.42.3, operatorhub
  validator, k8s 1.31).

### Known limitations

- `Volume` CRs leaked **before** this release have no claimRef
  annotation and are not reclaimed automatically: verify no PVC/PV
  refers to each leftover, then `kubectl -n kubesan-system delete
  volume <pvc-…>` once.
- LVs created **before** PR #37 lack the `kubesan.io/managed`
  tag; the node sweep reports them but deliberately never deletes
  them.
- Force-deleting a pod using an RWX block volume can leave a zombie
  kubelet bind-mount until the kubelet restarts (documented in
  `docs/4-power-failure-spike.md`).

## v0.12.1 — 2026-11-22

Patch release focused on CSI-spec conformance of volume expansion and
asynchronous (deadline-free) online expansion of RWX volumes.
Validated end-to-end on a 3-node OpenShift 4.22 cluster with a real
shared disk: csi-sanity **66 passed / 0 failed**, resize-rwo/rwx/
offline all green.

### Fixed

- `NodeExpandVolume` CSI conformance (PR #28, found by live csi-sanity):
  an unknown volume ID now returns NOT_FOUND before any other request
  validation; the request's optional staging target path and optional
  volume capability are accepted — kubelet omits both when expanding
  a volume it already published.  xfs falls back to
  `xfs_growfs -d <device>` without a staging path; without a
  capability the file system type is learned from the device (blkid),
  undetectable file systems stay a retriable FailedPrecondition.
- Online expansion of RWX volumes no longer waits for NBD clients to
  detach from the stale-size export before publishing the expanded
  size (PR #29, issue #26): `ControllerExpandVolume` returns as soon
  as the thin-LV growth is durable on the primary node (measured
  < 1 s on a 3-node cluster, previously repeated external-resizer
  deadline failures); the export teardown, its recreation and the
  per-node device reloads converge asynchronously and idempotently.

### Changed

- Test harness for external clusters (PR #30): new `--test-image <ref>`
  option enables the test-image-gated tests on registries that cannot
  express the conventional `<registry>/kubesan/test:test` path (e.g.
  OpenShift image streams); deployment readiness now polls the
  numeric DaemonSet/Deployment status instead of `kubectl wait` on
  pods (which raced rollouts) or on DaemonSet conditions (which
  OpenShift does not populate).

## v0.12.0 — 2026-11-22

Focus: in-driver thin-pool auto-expansion (required on platforms whose
LVM ships no dmeventd event plugins — RHEL CoreOS / OpenShift), plus fixes
that made RWX volumes and online resize work on real OpenShift clusters.
Validated end-to-end on a 3-node OpenShift 4.22 cluster with a real
shared disk: full e2e suite **17 passed / 0 failed / 4 skipped**.

### Added

- Thin-pool usage monitor and automatic expansion in the driver's node
  controller (`internal/manager/node/autoextend`): probes active pools via
  `lvs --reportformat json` and grows the data LV — metadata LV first —
  with dmeventd-equivalent `lvextend --use-policies` semantics (threshold
  95 %, growth 20 %, capped at volume-group free space), emitting
  `ThinPoolExtended`/`ThinPoolFull` events and an `Expandable` status
  condition; tunable via `KUBESAN_AUTOEXTEND_*` environment variables.
  Replaces reliance on the host dmeventd thin plugin, which RHEL CoreOS
  does not ship (issue #22, PR #23; usage-probe pattern credited to
  openshift/topolvm, Apache-2.0).
- Test harness support for external OpenShift-style clusters: reuse of
  pre-installed VolumeSnapshot CRDs, privileged SCC grants for all four
  driver service accounts, cluster-internal registry images, and
  repeatable `--feature` capability gating (PR #21).

### Fixed

- RWX volumes failed to attach on clusters with dotted (FQDN) node
  names — i.e. every OpenShift cluster: `Volume.Status.NBDExport` CRD
  validation rejected the export name, leaving secondary nodes waiting
  for an NBD server forever (PR #24).
- The autoextend loop could plan `lvextend` sizes that are not multiples
  of the 512-byte sector size, which LVM rejects (PR #23).
- The `node-controller-manager` service account lacked RBAC to create
  Events, silently degrading the operator-facing event contract (PR #23).
- Online expansion of RWX volumes regularly exceeded the external
  resizer's default 10 s timeout (multi-node dm reloads); the resizer
  now gets 60 s (PR #25, design follow-up tracked as issue #26).

## v0.11.0 — 2026-11-18

First community release. Focus: filesystem expansion, crash recovery,
and making the test suite runnable against any cluster.

### Added

- Filesystem volume expansion for **ext4 and xfs** online (RWO):
  `NodeExpandVolume` implemented, controller and reconciler gates for
  filesystem volumes removed; linear volumes expand offline.
- Unattended end-to-end suite against an existing cluster:
  `tests/run.sh --use external --kubeconfig … --vg … suite` with
  JUnit XML report, diagnostics log archive, declarative test
  eligibility and continue-on-failure (PR #11, #14).
- Mini-lab: single-node KVM VM with cloud-init, smoke suite and
  reproducible power-failure scenarios (`tests/lab/`,
  `tests/lab/power-fail.sh`, PR #8, #9, #13).
- Release container images published to
  `ghcr.io/kubesan-csi/kubesan` on every version tag.
- CI: lint + unit tests with a coverage floor, container build
  validation, generated-files drift check.

### Fixed

- Expansion crash wedge: a power loss during expansion of an attached
  volume left the device-mapper device suspended with an invalid table
  while the API objects claimed the resize had succeeded; the node
  controller now reality-checks the backing LV size and grows it
  (grow-only) before loading tables.
- `NodeUnstageVolume`/`NodeUnpublishVolume` return success for unknown
  volumes as the CSI spec requires; kubelet previously retried
  `NOT_FOUND` forever.
- Volume deletion converges when the backing LV was removed
  out-of-band instead of hanging silently.
- A stale block-mode staging symlink left behind by a crash no longer
  prevents the volume from being re-staged after reboot.
- The mini-lab deployer actually applies the locally built image
  (the previous override never matched the kustomize output).

### Documentation

- Architecture notes with a catalog of crash assumptions (#1–#11) and
  the power-failure spike findings (`docs/4-power-failure-spike.md`).

### Known limitations

- Release images are published linux/amd64 only (multi-arch tracked
  as follow-up).
- Multi-node NBD paths, RWX expansion and `--registry` dependent
  tests require a multi-node cluster and are validated there.

## v0.10.3 and earlier

Upstream history of the original project (gitlab.com/kubesan/kubesan);
see its git log.
