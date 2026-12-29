# Capability levels

The single home of the KubuSAN capability ladder: what each level
means, what *evidence* a level requires, which level we hold today,
and the rule by which the CSV annotation `capabilities` may change.
This is the ladder document that issue #483's dependency ("depends on
the same ladder doc as Seamless Upgrades") pointed at; open decision
**D6** in [docs/14](14-day2-operations.md#open-decisions) — dedicated
ladder doc — was accepted with owner sign-off on 2026-12-26.

The governing principle is the one the upgrade contract introduced
([docs/5](5-operator.md#upgrade-contract-issue-482)): **proof, not
promise**. The annotation states the highest level whose proof has
landed — never the highest level anyone intends to build. A stamp
running ahead of its evidence is the exact defect issue #566 fixed for
the mode-matrix stamp in [docs/12](12-storage-modes.md#matrix-stamp-and-release-gate-issue-566);
the ladder applies the same discipline to the CSV.

## The ladder

The levels are the OperatorHub capability tiers, used verbatim so the
annotation value and this document can never drift apart. The ladder
is **ordinal**: a level can only be claimed once every lower level is
held (issue #484 states this for its own flip: *"Flipping the
annotation requires Seamless Upgrades first"*).

| Level | Name | Held today? | Gate |
|---|---|---|---|
| 1 | Basic Install | **yes — claimed** | — |
| 2 | Seamless Upgrades | **yes — claimed since v0.25.0** | [#482](https://github.com/kubusan-csi/kubusan/issues/482) (closed) |
| 3 | Full Lifecycle | **yes — claimed since v0.25.15** | [#483](https://github.com/kubusan-csi/kubusan/issues/483) (closed) |
| 4 | Deep Insights | no — partial groundwork shipped | [#484](https://github.com/kubusan-csi/kubusan/issues/484) |
| 5 | Autonomous Operations | no — not designed, no issue | — |

The CSV annotation carries exactly one value: the highest *held*
level. Today that is `Seamless Upgrades`
(`hack/generate_bundle.py` → the committed bundle's
`metadata.annotations.capabilities`).

## Level 1 — Basic Install

**Definition.** A documented install path lands a working driver
without bespoke glue: install, shared volume group, StorageClass,
first volume — end to end, repeatable.

**What evidences it.** The install guide runs as written on a real
cluster. That is not a one-time proof: every full acceptance round in
[docs/10](10-test-status.md) *starts from a from-scratch install* —
`tests/olm-upgrade.sh` installs the previous release from zero state
through OLM, and the kustomize path runs in the e2e canon — so this
level is re-proved at every release cut whether anyone looks or not.

**Status.** Held. Claimed by the annotation since before v0.25.0
(it read `Basic Install` until the flip recorded below). The listing
is live on OperatorHub ([docs/5, maintainer history](5-operator.md#the-operatorhub-listing--maintainer-history)).

## Level 2 — Seamless Upgrades

**Definition.** The four promises of
[docs/5, "Upgrade contract (issue #482)"](5-operator.md#upgrade-contract-issue-482):
no manual step ever; the CR schema evolution rule fixed in advance;
the data path survives the upgrade (volumes stay attached and
readable, operand rollouts ride the drain handshake); and the proof
obligation itself.

**What evidences it.** A green `tests/olm-upgrade.sh` run inside a
release acceptance round recorded in docs/10: install the previous
release from a catalog index, write data through a provisioned volume,
upgrade to the candidate bundle, verify checksums and operand images.

**Status.** Held, claimed. The evidence anchor is the formal run 25
(PASS from zero state, v0.24.1 → v0.25.0, recorded in
[docs/10](10-test-status.md#latest-acceptance--v0250-2026-12-18-targeted-upgrade-proof--console-uat));
every release since has re-run the upgrade as part of its full
acceptance (latest: v0.25.10, GREEN 2026-12-21). The claim is a
*standing* obligation: a release whose upgrade test is red may not
cut, which is what keeps a held level from silently degrading.

## Level 3 — Full Lifecycle

**Definition.** Day-2 operations expressed as CR operations instead
of runbooks: declarative node maintenance/evacuation, declarative
rebalance, and an explicit backup position. The accepted design is
[docs/14](14-day2-operations.md) — owner sign-off 2026-12-26,
decisions D1–D7 as proposed (`KubuSanNodeMaintenance` CR, PDB-gated
eviction, no cordon, no fencing-by-assumption, Velero/restic for
backup).

**What evidences it.** The acceptance list of
[docs/14, "What acceptance would look like"](14-day2-operations.md#what-acceptance-would-look-like-proof-not-promise):
a `tests/node-maintenance.sh` on the lab trio proving the five
scenarios (Refuse-blocks, Evict-honors-PDB-and-VMI, Rebalance over
the drain handshake, dead-node takeover, mid-flight abort) with
checksums, verdicts in docs/10. Implementation of the accepted design
is necessary but *not sufficient* — the green test run is the flip
condition.

**Status.** Held, claimed since v0.25.15. The flip condition was the
green proof of all five scenarios in a release acceptance round —
delivered by the v0.25.15 round on the OCP 5.0.5 trio (verdicts in
[docs/10](10-test-status.md#latest-full-acceptance--v02515-on-openshift-50-5-2026-12-29-image-acc02515)):
`node-maintenance.sh` (Refuse-blocks, Evict-honors-PDB-and-VMI,
mid-flight abort) and `node-rebalance.sh` (Rebalance over the drain
handshake) in the canon run, `node-force-takeover.sh` (dead-node
takeover) in its dedicated feature-gated round the same day. Issue #483
is closed by the flip; the claim is a *standing* obligation like
Level 2's: a release whose Day-2 proofs are red may not cut. Issue
gap 3 (the backup story) had already been delivered as documentation:
the position vs Velero/restic is written down and linked for users in
[docs/16](16-backup-positioning.md) — *documented, positioned*, not a
capability claim.

**Gate.** [#483](https://github.com/kubusan-csi/kubusan/issues/483).

## Level 4 — Deep Insights

**Definition.** Operators-side telemetry that tells an operator *what
to do*, not just what the numbers are — issue
[#484](https://github.com/kubusan-csi/kubusan/issues/484)
enumerates the gaps: (1) a runbook-grade alert set — every firing
alert carries a `runbook_url` and an action sentence; (2) Events on
the CRs for terminal failures and recoveries, so `kubectl describe`
tells the story end-to-end; (3) correlated conditions that
cross-reference the metric series and dashboards explaining them.

**What evidences it.** All three gaps closed *and validated*: the
alert set reviewed alert-by-alert with each alert demonstrated to fire
under a named reproducible condition and its runbook to resolve it;
the event and condition work covered by a recorded validation round
in docs/10, in the same shape as every other proof here. The
groundwork already shipped — the alert set with per-alert
`runbook_url` and fix runbooks is
[docs/15](15-alert-runbooks.md), and the metric/recording-rule surface
predates it — but partial delivery of gap 1 is not the level.

**Status.** Not held, not claimed. All three gaps are now delivered:
gap 1 (docs/15 alert set, live fire-demo recorded for v0.25.14),
gap 2 (condition-transition Events on the CRs, exercised since the
v0.25.13 round), gap 3 (correlated conditions, #655 — runbook resolved
from the condition itself, gauge pointers on the cluster verdicts,
HostIDMismatch/DeviceError correlation on the node). What is missing
is the recorded validation of gap 3 in a release acceptance round in
the shape above; and the ordinal consequence below still binds.

**Gate.** [#484](https://github.com/kubusan-csi/kubusan/issues/484).
Note the ordinal consequence: even with all three gaps green, the
annotation may not name Deep Insights while Full Lifecycle is unheld.
If demand argues for renumbering, that is a ladder amendment here
first, never an annotation shortcut.

## Level 5 — Autonomous Operations

**Definition.** The OperatorHub "Auto Pilot" tier: the system acts on
its own insights within bounds the operator sets — the endpoint of
"tells what to do" becoming "does it". KubuSAN deliberately keeps the
judgment boundary today (fencing is operator knowledge, per
[docs/14's safety invariants](14-day2-operations.md#safety-invariants);
load sensing is a scheduler's job, not the driver's), so any level-5
design will have to argue exactly which decisions may cross that line.

**What evidences it.** Undefined on purpose. Before any claim exists,
this level needs a gate issue in the shape of #482/#483/#484 — goal,
gap list, proof obligation — and its own section here. There is no
such issue and no design.

**Status.** Not held, not claimed, not designed.

## The flip rule

Changing the CSV `capabilities` annotation requires all four of:

1. **The evidence is merged.** The level's test script lives in
   `tests/`, its design (if any) in `docs/`, and its acceptance
   criteria are written down *before* the run, not reverse-engineered
   from the pass.
2. **A validation round ran.** A release acceptance round on the lab
   carrying a green run of the level's proof test(s), recorded in
   [docs/10](10-test-status.md) — because
   *"a test result that is not in this file did not happen"*.
3. **The flip ships at the release cut.** The value changes in
   `hack/generate_bundle.py` and `make bundle` regenerates
   `bundle/`, in the *release PR* that carries the green run — the
   mechanism proven by the v0.25.0 flip below. Never in a feature PR;
   between cuts the annotation describes the last released evidence
   state, not the working tree.
4. **This document is updated in the same PR**: the ladder table's
   status column, this section's register, and an evidence pointer
   into docs/10. The generator comment names its contract
   (as `generate_bundle.py` already does for Seamless Upgrades);
   the contract names this doc.

A release that cannot keep the *currently claimed* level green does
not cut with a stale claim held quiet — the failing proof blocks the
release, exactly like the release matrix gate of issue #566 blocks a
release on an unvalidated mode matrix.

## Flip register

| Date | Release | Annotation change | Evidence (docs/10 anchor) | Flip commit |
|---|---|---|---|---|
| 2026-12-17 | v0.25.0 | `Basic Install` → `Seamless Upgrades` | `tests/olm-upgrade.sh` formal run 25, PASS from zero state (v0.24.1 → v0.25.0) | `a62bbaea` ("release: raise the capability bar…") |
| 2026-12-29 | v0.25.15 | `Seamless Upgrades` → `Full Lifecycle` | five Day-2 scenarios of docs/14 green in the v0.25.15 round: canon 36/0/8 (`node-maintenance.sh`, `node-rebalance.sh`) + dedicated takeover round (`node-force-takeover.sh` PASS, anchor above) | `c6870117` ("docs: record v0.25.15 full acceptance…", generator contract moved here) |

Rows are added only through the flip rule above. An unregistered
annotation change is a defect by construction.

## See also

- [docs/5, "Upgrade contract (issue #482)"](5-operator.md#upgrade-contract-issue-482) —
  the Seamless Upgrades level in full; the template for every level's
  proof discipline
- [docs/10-test-status.md](10-test-status.md) — where every flip's
  green run must be on record
- [docs/12, "Matrix stamp and release gate"](12-storage-modes.md#matrix-stamp-and-release-gate-issue-566) —
  the same stamp-vs-evidence discipline applied to the feature matrix
- [docs/14-day2-operations.md](14-day2-operations.md) — the accepted
  Full Lifecycle design (D6: this doc)
- Issues [#482](https://github.com/kubusan-csi/kubusan/issues/482),
  [#483](https://github.com/kubusan-csi/kubusan/issues/483),
  [#484](https://github.com/kubusan-csi/kubusan/issues/484) — the
  gate issues
