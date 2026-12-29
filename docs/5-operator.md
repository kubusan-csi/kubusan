# KubuSAN operator (OLM / OperatorHub)

Status: **installable and listed** — a subscription-only install
converges to a fully working driver with no manual object application
(validated end-to-end on a 3-node OCP 4.22 cluster), and the operator
is published on **OperatorHub** (package `kubusan-operator`, channel
`stable`; console OperatorHub, or Subscription `source:
redhat-operators`). A self-hosted catalog remains documented for
disconnected clusters and for riding a release newer than the
aggregated OCP catalog (see "Install from a subscription" and
docs/1 Steps 1A/1B). The maintainer history of the listing is at the
bottom.

Component versions: bundle package `kubusan-operator`,
channel `stable`, CSV `kubusan-operator.v0.25.15`; operand image
`ghcr.io/kubusan-csi/kubusan:v0.25.15`; CSV `minKubeVersion` 1.31.
The operand automation described here (the operand reconciler) landed
with PRs #140/#141.  Releases are fixed-version: every release
publishes its own bundle image tag
(`quay.io/kubusan-csi/kubusan-operator-bundle:vX.Y.Z`) built from the
release tag; the rolling `v0.17.0-beta` tag of the pre-release line is
history.

## What exists

| Path | What |
|---|---|
| `bundle/manifests/` | Generated CSV `kubusan-operator.v0.25.15` + the 5 owned CRDs. Never hand-edit. |
| `bundle/metadata/annotations.yaml` | Generated package/channel metadata (`kubusan-csi`, channel `stable`). |
| `bundle.Dockerfile` | Bundle image (`scratch` + `manifests/` + `metadata/` + `operators.operatorframework.io.bundle.*` labels). |
| `config/operator/kustomization.yaml` | Rendering input: renders `deploy/kubernetes` through `deploy/snapshots` — the volume-only base plus the snapshot feature (class and sidecar, issue #323) — unchanged; the image pin lives in the base and the bundle's operand ref comes via `--image`/`BUNDLE_IMAGE` (see Image references). |
| `hack/generate-bundle.sh`, `hack/generate_bundle.py` | The generator (needs `kubectl`'s kustomize and `python3` + PyYAML). |
| `internal/operator/operands/` | Operand reconciler + the manifests it embeds (`manifests.yaml`, generated; see "What the operator creates for you"). |
| `deploy/operator/extras/` | The same object set as plain YAML — reference and uninstall aid; the operator applies it itself, admins apply nothing (see its README). |
| Makefile | `bundle`, `bundle-build`, `bundle-validate`, `operator-sdk` targets. |

Regenerate after any change to `deploy/kubernetes/**`,
`deploy/snapshots/**` or `config/operator/**`, and commit the
result:

```console
make bundle             # or: hack/generate-bundle.sh --version X.Y.Z --image ghcr.io/kubusan-csi/kubusan:v0.25.15
make bundle-validate    # downloads operator-sdk to bin/, runs the OperatorHub validator
make bundle-build       # podman build -t localhost/kubusan-bundle:vX.Y.Z -f bundle.Dockerfile .
```

`createdAt` in the CSV defaults to the git committer date, so
re-generation is deterministic (override with `BUNDLE_CREATED_AT`).

## How it works (static operands + a bootstrap reconciler)

KubuSAN has no operand CR: the driver works exactly as with plain
`kubectl apply -k deploy/kubernetes`. The bundle re-packages the
controller workloads, and one small reconcile loop — the operand
reconciler of the next section — bootstraps the objects a bundle cannot
carry:

* The **CSV install strategy** (`install.spec.deployments`) carries the
  two controller Deployments (`cluster-controller-manager`,
  `csi-controller-plugin`). OLM creates them together with the four
  ServiceAccounts and their Role/RoleBinding and ClusterRoleBinding
  objects. The `permissions`/`clusterPermissions` rules are derived
  from the real RBAC in `deploy/kubernetes/rbac/` — merged per bound
  ServiceAccount, e.g. `csi-controller-plugin` gets the union of the
  csi-controller, leader-election, provisioner, snapshotter,
  health-monitor and resizer rules.
* **Env-var plumbing keeps it namespace-agnostic**: all workloads read
  `WATCH_NAMESPACE` from `metadata.namespace`, so they run in whichever
  namespace the OperatorGroup/Subscription targets.
* **The operand-bootstrap RBAC is least-privilege by scope**
  (`deploy/kubernetes/rbac/operand_bootstrap.yaml` +
  `operand_daemonsets.yaml`): the node DaemonSets are granted by a
  Role in the install namespace only (the reconciler creates them
  nowhere else; the CSV carries the grant as `permissions`, so OLM
  materializes it in the targeted namespace), and the aggregated
  `view` ClusterRole is held strictly by name — the reconciler owns
  exactly the rules that role aggregates, so no `escalate` verb
  appears anywhere near roles/clusterroles and neither a stolen
  operator token nor an aggregation label can widen the grant.
  `internal/operator/operands/rbac_envtest_test.go` proves against
  the real RBAC authorizer that a full reconcile pass succeeds with
  nothing but these roles and that the escalation attempts it must
  refuse are refused; `internal/operator/csvpolicy/rbacpolicy_test.go`
  pins the same shape statically (whitelist) and with it the CSV
  half, which envtest cannot exercise.
* `deploymentStrategy: deployment`; install mode **OwnNamespace** only
  (SingleNamespace, MultiNamespace and AllNamespaces false — issue
  #485: declaring SingleNamespace alongside OwnNamespace makes the
  OpenShift console force a namespace pick on OperatorHub installs).
  An AllNamespaces install would make OLM widen the CSV's namespaced
  `permissions` — the operand bootstrap's node-DaemonSet Role among
  them — to cluster-wide grants, undoing the least-privilege scoping;
  the driver is a per-namespace install anyway (one OperatorGroup,
  one target namespace).
* Owned CRDs: `Volume`, `Snapshot`, `ThinPoolLv`, `LinearLv`, `NBDExport`
  (group `kubusan.io`, v1alpha1), with `alm-examples` and
  short descriptions for the OperatorHub CRD table.

The Linear LV lifecycle is routed the same way the thin pool work was
(issue #304, following the ThinPoolLv precedent): the cluster controller
has no host access, so it never runs LVM for linear volumes.  Instead its
Volume reconciler writes a generation-aware `LinearLv` request
(`spec.mode: Create|Grow|Remove`), every node manager watches those
requests, and one storage-eligible node (fresh device-inventory report
resolving the VG) claims it with a lease, runs the idempotent LVM
commands and reports `LVMComplete`; only then does the cluster controller
publish the result to the Volume (`Published`) — a crashed executor is
replaced after the lease expires without any second destructive command,
because the LV is re-discovered under its deterministic name.  The
population node for a linear volume is therefore the LV's executor node,
never the cluster pod's own node.  Provisioning of new linear volumes is
enabled on this path; see docs/12 "Linear".

## What the operator creates for you

An OLM bundle cannot carry these objects: install strategies support
only `Deployment`
([operator-lifecycle-manager#1022](https://github.com/operator-framework/operator-lifecycle-manager/issues/1022)),
`DaemonSet` is not on the
[bundle object allow-list](https://github.com/operator-framework/operator-registry/blob/main/pkg/lib/bundle/supported_resources.go)
either (putting node agents into `install.spec.deployments` would
validate but produce single-replica Deployments), and cluster-scoped
objects are out of reach for a namespaced OLM install. So the
**operator itself** creates and maintains them: the operand reconciler
(`internal/operator/operands`) runs leader-elected inside
`cluster-controller-manager` and applies the manifest set embedded at
build time (`internal/operator/operands/manifests.yaml`, generated from
the same `deploy/kubernetes` render by `hack/generate-operands.sh`; the
CI `bundle` job fails on drift).

| Object | Scope | Notes |
|---|---|---|
| DaemonSet `node-controller-manager` | install namespace | the node's LVM/CSI controller pods; no lock daemons inside (they live in `kubusan-lockd`) |
| DaemonSet `kubusan-lockd` | install namespace | containerized `sanlock` + `lvmlockd`, so nodes need no lock-daemon packages; deliberately `OnDelete` and rolled by the reconciler itself — semantics canonical in [docs/2](2-architecture.md#distributed-locking), rollout mechanics under Upgrading |
| DaemonSet `csi-node-plugin` | install namespace | CSI node plugin + registrar + liveness probe |
| `CSIDriver` `kubusan.io` | cluster | |
| NetworkPolicy `kubusan-nbd-restrict` | install namespace | the NBD containment default (issue #317): default-deny ingress to the node-manager pods for the pod source class, host-origin traffic allowed; ships in the kustomize base too, and gated here on the networking API's presence like the monitoring pair |
| `VolumeSnapshotClass` `kubusan.io` | cluster | created only while the external-snapshotter CRDs exist; otherwise deferred with a log line and retried — it appears within one pass (≤ 60 s) after the CRDs arrive |
| ClusterRole `aggregate-kubusan-view` | cluster | aggregated `view`-aggregator storage view role |
| PriorityClass `kubusan-node-critical` | cluster | the node workloads' pod templates reference it and kubelet/cluster-autoscaler take it seriously: below the 1e9 user ceiling, above every default workload class (system-node-critical is reserved for kube-system, so it cannot be used). Applied **before** the DaemonSets — pods referencing a missing class are rejected |
| privileged **PSA labels** on the install namespace | namespace | merge-patched, labels only; an administrator's additional labels survive. The operand RBAC pins namespaces get+patch to the two shipped install names (`KSA-14`), so on a differently-named namespace the platform's 403 is the *correct* answer: the pass degrades — one log line plus a Warning event `ForeignInstallNamespace` on the operator Deployment — every other operand still deploys, and the namespace's label policy stays the administrator's (issue #497) |
| privileged **SCC** `kubusan-node` (OpenShift only) | cluster | KubuSAN's **own** privileged SCC (`deploy/kubernetes/scc/scc.yaml`), created where the `security.openshift.io` API exists and skipped everywhere else; **membership** of the two **node** service accounts (`node-controller-manager`, `csi-node-plugin`) rides the scoped RBAC `use` rule alone — one lifecycle, no second record (issue #556; releases through v0.25.x ALSO listed them in the SCC's `users`, and the reconciler now retires those legacy entries instead of adding any, in any namespace). The operator never edits the built-in `privileged` SCC (issue #318): its `escalate` is pinned to `kubusan-node`, and the built-ins stay exactly as the platform shipped them. The two CSV service accounts are deliberately *not* granted: their pods are restricted and must be admitted by restricted-v2 |
| `StorageClass`es you declare | cluster | only what the optional `kubusan-storageclasses` ConfigMap in the install namespace declares — see [Operator-managed storage classes](#operator-managed-storage-classes) below; absent ConfigMap, the operator creates none |
| CDI `StorageProfile`s for the cluster's KubuSAN `StorageClass`es (OpenShift Virtualization only) | cluster | the `claimPropertySets` of each profile are merged to KubuSAN's four served combinations, first entry pinned to `ReadWriteMany`/`Block` — see [CDI StorageProfiles for KubuSAN StorageClasses](#cdi-storageprofiles-for-kubusan-storageclasses) below; where the `cdi.kubevirt.io` API does not exist the step skips silently, and profiles stay CDI's objects (never deleted) |

The semantics:

* **Level-triggered, not one-shot.** The pass runs at startup, then
  every 60 s, and 10 s after a failed pass. A deleted operand, a
  late-installed snapshot CRD, or a manual repair converges without
  restarting anything. Because the pass is that frequent, it only
  writes what actually differs — see "Writes only where something
  differs" below.
* **Order is deliberate** (acceptance-run lessons from the reference
  OpenShift test cluster): PSA labels → the `kubusan-node` SCC
  (created if absent; policy converged in place, legacy users-list
  grants retired) → PriorityClass →
  ClusterRole → CSIDriver → **DaemonSets** →
  NetworkPolicy → VolumeSnapshotClass. SCC admission is checked at pod creation, so a
  grant racing the DaemonSets from the same pass is too late — pods
  without it sit in `CreateContainerConfigError`/CrashLoop; the same
  reasoning covers the PriorityClass the node pods reference. If the
  SCC step fails, the pass aborts and retries early rather than
  creating doomed pods.
* **Marker-based ownership.** Every object the operator creates carries
  the label `kubusan.io/managed=true`. That label is the adoption
  switch:

| Existing object | Origin | Behavior |
|---|---|---|
| none | fresh OLM install | operator creates it, stamped with the marker; later operator versions update it |
| marked `kubusan.io/managed=true` | earlier operator version | updated toward the embedded spec of the running release; admin-added labels/annotations survive, the spec is the generated truth |
| present, unmarked | kustomize install, or a manual `kubectl apply` of `deploy/operator/extras/` | left untouched — the installer stays owner; the operator only fills what is missing. This survives operator upgrades: an unmarked workload keeps running its own spec (including an old operand image) while marked siblings move to the new release. Delete the object to hand it over (it is recreated, marked, within one pass, at the embedded version of the running release — verified live on the v0.17.1 → v0.17.2 upgrade) |

* **Writes only where something differs** (issue #326). A pass compares
  the object it would send with the one that is stored and skips the
  write when the stored object already carries everything the operand
  declares: a converged cluster costs reads only, not a full write plus
  admission chain per operand per minute. Drift of any **declared**
  field — an edited image or command, a removed label, a changed
  parameter, a list someone grew or shrank — still converges within one
  pass, exactly as before. What the comparison deliberately does not
  treat as drift: the API server's own defaulting (a Service's
  `ipFamilies`, a DaemonSet's `updateStrategy`, a declared class's
  `reclaimPolicy`) and fields added to an object the operator owns.
  Neither can be told apart from generated content locally, and both
  survive a write anyway; **deleting the object is the rewrite path**
  (see the table above — it is recreated from the embedded manifest
  within one pass, pristine). The one exception is *declared* removal
  (issue #556): a field an earlier release shipped and a newer release
  retires via the operand's `kubusan.io/retired-fields` annotation
  (internal/operator/operands/fieldownership.go) counts as drift, so
  the stale copy is pruned by the next pass deterministically instead
  of waiting for an unrelated write to drop it by coincidence.

The CSV's own pods — the operator and the CSI controller plugin — carry
no privileged container, no host PID namespace and no hostPath
(`internal/operator/csvpolicy/csvpolicy_test.go` pins this against the
generated bundle), so they **pass restricted admission in an unlabeled
namespace**. That is the precondition of the self-service install: the
operator starts in a plain namespace, patches its privileged PSA labels
as the first step of every reconcile pass, and only then creates the
privileged node workloads (the ordering itself is enforced — see the
next section). The two node service accounts reach the node SCC
(`kubusan-node`, KubuSAN's own — never the built-in `privileged` one,
issue #318) through the RBAC `use` rule (`kubusan-privileged-scc` in
`deploy/kubernetes/rbac/operand_bootstrap.yaml`) that flows into the CSV
clusterPermissions and that OLM binds *before* it creates the
workloads. Since issue #556 this `use` rule is the **one** membership
mechanism: releases through v0.25.x additionally listed the two
accounts in the SCC's own `users` list — a second record whose
lifecycle was worse (it survived install moves and reinstalls until
cleaned by hand) — so the reconciler now RETIRES those legacy entries
instead of adding any, and an administrator's foreign principals on
the SCC are preserved untouched. The operator's own service accounts
are deliberately **not** granted `use`:
SCC admission picks the most privileged SCC a service account can use,
so even an unused grant would silently re-privilege the operator pod;
instead the operand-bootstrap rules carry `escalate` for the named
`kubusan-node` SCC, which is what lets a restricted operator create and
keep maintaining its own constraint (policy convergence and the
membership cleanup ride it) — while the built-in `privileged` SCC
stays beyond its reach entirely.

The one limit no operator-side automation can remove: clusters whose
Pod-security admission enforces baseline/restricted **by default** even
on unlabeled namespaces (a strictly configured cluster-wide policy)
reject even the operator's own restricted pod — there, an administrator
must label the namespace privileged or grant the exception their policy
offers. That is cluster policy doing exactly what it was configured to
do, not an operator failure; everywhere else — stock OpenShift, stock
Kubernetes — a plain namespace suffices.
`deploy/operator/extras/` remains generated as the plain reference and
uninstall aid (its README says so); applying it manually is no longer
part of the install flow.

**Resource sizing.** Every container in `deploy/kubernetes` (and
therefore the CSV deployments and the operand DaemonSets) carries
requests and limits. The numbers are deliberately coarse, not tuned
benchmarks: requests are small so scheduling never fails on paper,
limits are generous headroom over what the processes measurably use
(the Go controllers, the small C lock daemons, qemu-storage-daemon
which holds per-export state rather than data). Two places where
tightness would be a **fault mechanism**, called out where they live:
the lock stack has resource *requests* but deliberately **no memory
limits** — an OOM-kill of `kubusan-lockd` drops the node's lock
managers and every volume operation follows (the replacement pod
re-takes the leases, but a limit turns memory pressure into a
cluster-wide event; see the comment in
`deploy/kubernetes/manager/lockd.yaml`) — and the node pods'
PriorityClass (`kubusan-node-critical`, since `system-node-critical`
is reserved for kube-system). Real clusters should tune the numbers
for their node sizes via a GitOps overlay over
`deploy/kubernetes` (operator installs: the specs are regenerated
truth, live edits get reverted — see Upgrading).

### Operator-managed storage classes

A `StorageClass` is the one cluster object class the embedded operand
set cannot carry usefully: its parameters (`lvmVolumeGroup`!) are
per-cluster handwork, which is why [docs/1 Step 3](1-getting-started.md#step-3--create-a-storageclass)
makes creating one administrator work. That left a gap in the
otherwise complete restore story: after an accident (or an aggressive
teardown), nothing re-created a deleted class until a human applied
the manifest again — an *upgrade* restored the DaemonSets but not the
class the workloads' consumers need.

Declare the classes you want the operator to own in a ConfigMap named
`kubusan-storageclasses` in the install namespace. Every data key
holds one complete `StorageClass` manifest (key names are free — the
class is named by the manifest's `metadata.name`):

```console
kubectl apply -f - <<EOF
apiVersion: v1
kind: ConfigMap
metadata:
  name: kubusan-storageclasses
  namespace: kubusan-system
data:
  kubusan-csi: |
    apiVersion: storage.k8s.io/v1
    kind: StorageClass
    metadata:
      name: kubusan-csi
    provisioner: kubusan.io
    parameters:
      lvmVolumeGroup: kubusan-vg
    allowVolumeExpansion: true
EOF
```

Semantics — exactly the adoption matrix above, per declared class:

* **missing → created**, stamped `kubusan.io/managed=true`; the
  startup pass of a new operator version re-creates a class deleted
  since, so **an upgrade (or any operator pod restart) is the repair**
  with no human in the loop.
* **marked → moved toward the declaration** within one pass;
  admin-added labels and annotations survive, an immutable-field
  conflict (e.g. changing `provisioner`) is a loud log line, never a
  silent overwrite.
* **present, unmarked → left alone**: the docs/1-created class you
  already run keeps its owner; delete it once to hand it over.
* **never deleted.** Removing a key (or the ConfigMap) stops future
  reconciliation; it does not delete live classes — deleting classes
  stays explicit administrator work. That is not laziness, it is the
  only safe reading: a StorageClass is what every PersistentVolumeClaim
  that named it refers to (`spec.storageClassName` on the claim, and
  the provisioner recorded on each PV it made), so an operator that
  deleted a class because a key vanished would be unprovisioning
  storage behind running workloads — and the operator cannot even tell
  whether a class it no longer declares is still referenced, since
  PVCs live in every namespace while its own grants are deliberately
  narrow. So: a class that disappears from the ConfigMap becomes
  ordinary administrator-owned state, exactly like an unmarked object
  in the adoption matrix. Bring the key back and the operator adopts
  it again (create-or-merge, never delete). Deleting a class is an
  administrator decision with the PVCs in front of them, and the pass
  reports nothing about it, because nothing happened.
* **bad entries fail loudly, one entry at a time**: an entry that is not
  a canonical `storage.k8s.io/v1` `StorageClass`, lacks `metadata.name`,
  does not parse, or declares a provisioner other than the driver's own
  `kubusan.io` makes the pass report the offending key and retry in 10 s,
  until the ConfigMap is fixed. One bad key no longer holds the others
  back (issue #326): every entry is parsed and validated on its own, the
  valid classes converge, and the rejected ones are listed by key in the
  pass result. The provisioner pin (issue #318) is the counterpart of
  the deliberately name-free `storageclasses` grant: administrators
  choose class **names** (so names cannot be pinned), and the parser is
  what keeps the operator from ever writing classes for foreign drivers.
* **duplicate names are ambiguous, so none of them is applied** (issue
  #326). Two keys declaring the same `metadata.name` used to be resolved
  by sorted-key order: the alphabetically last entry won and the other
  was ignored silently. Sorted order is deterministic but it is nobody's
  intent, and picking a winner — first or last — keeps half of the
  ConfigMap hidden. The operator therefore refuses to choose: the pass
  reports one error naming every key involved and applies none of the
  entries with that name, while the rest of the ConfigMap converges as
  usual. Fixing it is a one-line edit (drop a key, or rename one class),
  and the class lands on the next pass.

An absent ConfigMap means no behavior change at all: installs that
manage classes by hand keep the old contract. The reconciler only
*reads* the ConfigMap (`get` on `configmaps` in the install namespace,
`storageclasses` cluster-wide in the operand-bootstrap roles), so a
stale declaration cannot be exploited to write anything else. The RBAC
flows through both install paths identically (kustomize applies the
roles; on the OLM path the CSV carries the grants).

### CDI StorageProfiles for KubuSAN StorageClasses

With OpenShift Virtualization installed, CDI auto-creates a
`StorageProfile` for every `StorageClass` whose provisioner it does
not recognise — with an **empty** spec and status reason
`UnrecognizedProvisioner`. That is silently fatal for virtualization:
the golden-image DataVolumes (`DataImportCron` fleet in
`openshift-virtualization-os-images`) deliberately ship without
`accessModes`/`volumeMode` and resolve both from the profile, so an
empty profile fails every import with `ErrClaimNotValid` and no
importer pod is ever created — a fresh KubuSAN + OpenShift
Virtualization install cannot import a single boot source (issue
#570). The profile is the virtualization half of the contract of the
classes this operator ships, so the operand pass maintains it: for
every `StorageClass` served by the driver's own provisioner
(wizard-created pair, ConfigMap declaration, or docs/1 handwork —
the provisioner is the bound, foreign classes are never touched), it
converges `spec.claimPropertySets` to the four combinations KubuSAN
serves, `ReadWriteOnce`/`ReadWriteMany` × `Block`/`Filesystem`.
Clusters without the `cdi.kubevirt.io` API skip the step silently.

Semantics — deliberately *not* the full-object adoption loop, but the
shared-state idiom of the SCC grant (see "How it works" above): the
profile is CDI's object and administrators patch it, so every write
is an optimistic-lock merge patch that can never squash a concurrent
edit.

* **The first entry is pinned to `ReadWriteMany`/`Block`.** CDI
  defaults a DataVolume that declares neither `accessModes` nor
  `volumeMode` to the profile's *first* set — VM creation must land
  on the RWX block data path (the live-migration path, docs/12), so
  the operator re-pins its own four entries to this canonical order.
  Reordering is limited to entries declaring one of the four
  combinations and converges in one pass; the manual patch shapes
  docs/1 and the #570 workaround shipped (an `RWO`/`Block`-first
  order) are therefore normalised, without duplicates.
* **Administrator entries are preserved**: entries declaring anything
  else — exotic access-mode combinations, per-entry `cloneStrategy`
  or `vendors`, newer CDI shapes — survive verbatim behind the
  canonical four, in their relative order. No entry is ever removed
  or rewritten, and no other `spec` field (`vendor`,
  `cloneStrategy`, `volumeModeAccessModes`) or the status subresource
  is touched. A converged profile costs reads only: the pass issues
  no write when nothing differs.
* **never deleted, never owned.** A created profile carries no
  `ownerReferences` and no `kubusan.io/managed` marker — CDI owns the
  object, including cleanup (CDI removes the profile when the class
  goes away). Uninstall therefore deliberately leaves profiles
  behind: they are CDI's objects, CDI recreates one for every
  `StorageClass` it observes anyway, and sweeping them would fight
  CDI over objects that are inert the moment their `StorageClass` is
  gone.

The grant is `get/list/watch/create/patch` on `storageprofiles`
(`cdi.kubevirt.io`) — patch is the only verb because the merge never
replaces or deletes. Like the class declaration feed it is hand-pinned
in the operand-bootstrap role (`deploy/kubernetes/rbac/operand_bootstrap.yaml`,
bound to `cluster-controller-manager` only — deliberately not a
kubebuilder marker, which would also reach the node service account);
it flows into both install paths identically (kustomize applies the
role, on the OLM path the CSV carries the grant).

## Console plugin

The operator ships a small OpenShift Console dynamic plugin (issues
#356, #385) that replaces the stock YAML create page for
`KubuSanStorage` with a form offering the inventorised disks — the
same `KubuSanDeviceInventory` picture docs/1 "Look first" describes —
as a device multiselect. It exists to spare the administrator the
`kubectl get kdevinv -o yaml` → type-WWIDs-into-YAML round trip; the
YAML path stays available (the console's stock YAML create page for
the resource and `kubectl apply` are untouched by the plugin). The
plugin is a
webpack Module-Federation build — the form console **4.22 and newer**
require (its PR openshift/console#15778 removed support for
hand-written manifests; an unbuildable manifest is fetched and
silently discarded, which is how the first, hand-written #356 form
never rendered). On older consoles and plain Kubernetes the stock
YAML page is what there is; nothing else about the operator changes.
For a new volume group the form additionally creates the pair of
StorageClasses serving it (`<resource-name>-linear` and
`<resource-name>-thin`), as an on-by-default checkbox — creating
these cluster-scoped objects runs under the signed-in user's own
permissions (`storageclasses.create`).

**Cluster Overview status provider** (issue #435, phase A): a second
extension (`console.dashboards/overview/health/resource`) adds a
"KubuSAN storage" line to the administrator Overview status card.  It
watches the `KubuSanStorage` and `Volume` lists across all namespaces
through the console proxy — again the *signed-in user's* token, so the
plugin ServiceAccount keeps its zero RBAC — and rolls the condition
contract up: `HostIDMismatch`/`Abnormal` True or `Configured` False is
an error, `Covered` False or a Volume with `Abnormal` True a warning;
no storage CR reads "no KubuSAN storage configured" (a volume-only lab
is a healthy state, not an error).  The roll-up is pure code in
`src/lib/overview.ts` (node:test covered); `src/overview/` holds the
two CodeRef modules the extension names.

**Cluster Overview utilization tile** (issue #435, phase B): a third
extension (`console.cluster-overview/utilization-item`) adds a
"KubuSAN storage" capacity bar to the Overview utilization card.  It
is fed by the issue #286 capacity gauges — utilization
`sum(kubusan_storage_vg_size_bytes - kubusan_storage_vg_free_bytes)`,
total `sum(kubusan_storage_vg_size_bytes)` — which the console runs
against the platform Prometheus that already scrapes the
cluster-controller metrics (see *Metrics* below); the plugin itself
still holds zero RBAC and no proxy endpoint.  Storage capacity is a
fleet dimension (the gauges distill the shared SAN across nodes), so
the node-role filter the console hands every utilization provider is
accepted and ignored.  A cluster whose operands never reported fresh
has no series and the tile renders empty — the honest unknown, never a
fake zero.  The queries and the binary-bytes humanize are pure code in
`src/lib/utilization.ts` (node:test covered); `src/overview/` carries
the three CodeRef modules the extension names.

**Overview popovers** (issue #461): the two surfaces above become
interactive the way the OpenShift Virtualization entry is.  The status
line gains a `popupComponent` — clicking it opens *KubuSAN storage*
with the firing alerts (`ALERTS{alertstate="firing",alertname=~
"(?i)kubusan.+"}` through the console Prometheus proxy, so future
alerting rules surface without a plugin change), the full condition
list per storage (problem polarity highlighted) and the volume count,
each section carrying its list link plus a link to the KubuSAN metrics
dashboards.  The utilization value becomes a `TopConsumerPopover` with
the per-volume-group breakdown (size/free/used/fill per `storage`+`vg`
from the #286 gauges, the very series the tile row sums) and the same
dashboard link — the utilization-item contract offers no graph-row
link of its own, so the dashboards land inside the popover.  Parsing
(alert vectors, gauge joins, condition polarity) is pure code in
`src/lib/popovers.ts` (node:test covered); the React shells are
`src/overview/healthPopup.tsx` and `src/overview/storagePopover.tsx`.

**NBD TLS cluster-configuration switch** (issue #442): a
`console.cluster-configuration/item` "NBD data path TLS" (group
*KubuSAN*) on Administration → Cluster configuration
(web-console route `/cluster-configuration`; 4.22 ships no nav link
for that page) writes the
`KubusanConfig` singleton's `spec.nbdTLS` through the signed-in
user's session — zero plugin RBAC again, the extension's
read/writeAccessReviews decide disabled vs read-only vs editable.  It
confirms the honest consequences before writing and keeps wish
(`spec`) apart from truth (`status.effectiveNBDTLS`), flagging an
environment override or a pending operand pass; the pure logic lives
in `src/lib/tls.ts` (node:test covered), the widget is
`src/config/nbdTlsField.tsx`.  The linked install-time surface is
the *Instances* tab: the CSV's `alm-examples` seed the singleton's
only valid name (`kubusan`) and the CRD enum renders `spec.nbdTLS`
as an enabled/disabled dropdown (`hack/generate_bundle.py` emits the
`tectonic.ui:select` descriptors from string enums).

**Build and versioning** (issue #383): the plugin lives in
`consoleplugin/web/` (node ≥ 22.18, `@openshift-console/dynamic-plugin-sdk`
4.22 line: React 18, PatternFly 6; `make console-plugin` or
`npm ci && npm run verify` there). Its `dist/` is checked in so the Go
build and PR tests need no node toolchain, and CI's `console-plugin`
job rebuilds it from the pinned lockfile and fails on any diff. The
image build does not trust the checked-in copy: the Containerfile's
`plugin-assets` stage rebuilds the dist and stamps
`PLUGIN_VERSION` — the tag without its `v` on release builds — into
`plugin-manifest.json`, because the console loader caches plugin
assets per manifest version; repo builds carry the stable
`0.0.0-dev` stamp.

**Components** (all created by the operator, none in the CSV — a
ConsolePlugin CR has no bundle representation):

| Object | What it is |
| --- | --- |
| `Deployment/kubusan-console-plugin` (driver namespace) | runs the operator image's `console-plugin` flavor: an HTTPS file server (`:9443`) with the plugin's Module-Federation asset set — `plugin-manifest.json`, the federation entry and the chunk files — compiled into the binary. No cluster access at all: the form talks to the API through the console proxy with the *signed-in user's* token (SDK hooks), which is why `ServiceAccount/console-plugin` deliberately carries zero RBAC. |
| `Service/kubusan-console-plugin` | 443 → 9443, annotated `service.beta.openshift.io/serving-cert-secret-name` — the OpenShift service CA writes and rotates `kubusan-console-plugin-serving-cert`, which the pod mounts at `/var/serving-cert`; the flavor waits tolerantly for the files and reloads them on rotation (mtime poll, no restart). |
| `ConsolePlugin/kubusan` (cluster-scoped) | the plugin's definition record: `backend.service` names the Service above (its **service** port 443, `basePath: /`), `i18n.loadType: Preload`. No `contentSecurityPolicy` entry is needed: the plugin serves same-origin assets only. |

**Activation** (the live-lab lesson of issue #356 on 4.22 — and a
correction of an earlier assumption in this file): the Console does
*not* load a plugin because the `ConsolePlugin` CR exists. What
activates it is the `spec.plugins` list of the cluster Console
**operator** config `consoles.operator.openshift.io/v1` named
`cluster` (not `config.openshift.io`, whose `spec` stays empty).
Adding the name makes console-config gain a `plugin__kubusan` key and
proxy route within ~20 s, and the Console rolls. The enabler does this
itself as the last step of every pass: it reads the CR and, if the
name is missing, merge-patches the observed list plus `kubusan` —
foreign entries keep their order, the rest of `spec` is untouched, and
re-runs write nothing once the name is listed. The CR is CVO-managed
and may be absent off OpenShift: that yields one log line (`console
operator CR not found; plugin remains disabled`) and never a create or
an error. Merge patch rather than server-side apply is deliberate —
the CVO co-owns the list, and SSA would claim the entire list under
our field manager.

**Who reconciles:** the *console plugin enabler* inside the
cluster-controller-manager (`internal/manager/cluster/
consoleplugin_enabler.go`) — the single owner of all four objects on
both install paths. It drives them with server-side apply (field
manager `kubusan-console-plugin-enabler`) every five minutes, keeps
the `kubusan` entry in the console operator's `spec.plugins` (merge
patch, see **Activation** above), and the plugin container image is
this operator's own image, resolved per pass from the
`cluster-controller-manager` Deployment — an operator upgrade therefore
re-points the plugin at the asset set compiled into the new binary
(override: `KUBUSAN_CONSOLE_PLUGIN_IMAGE`). The
kustomize base ships only the ServiceAccount declaratively
(`deploy/kubernetes/console-plugin/`, twin-safe via create-if-missing)
so `kubectl delete -k` sees it; the pods appear there because the
same controller manager runs the enabler.

**Gating:** the whole feature is discovery-gated on
`console.openshift.io/v1 consoleplugins`. Clusters without an OpenShift
Console (plain Kubernetes) get one log line — "console plugin
disabled" — and a quiet five-minute re-check; no objects, no error
conditions, no requeue storm, and operator health is unaffected. The
form degrades symmetrically: with the plugin down or absent, creating
`KubuSanStorage` via YAML keeps working unchanged.

**Removing it:** the integration lives and dies with the **operator**,
not with the storage. As long as the operator is installed, the
enabler keeps all four objects and the `kubusan` activation entry
armed — zero `KubuSanStorage` CRs is a normal empty state that the
KubuSAN page answers with its create-storage CTA, so an admin who
deleted the last setup builds the next one from the console alone.
Releasing belongs to operator removal: the enabler's shutdown hook
deregisters the integration (deletes the `ConsolePlugin` CR and the
`kubusan-dashboards` dashboard ConfigMap — issue #495 — and drops
the `kubusan` entry from the console operator's `spec.plugins`)
whenever its own `cluster-controller-manager` Deployment is deleted
or terminating and the RBAC outlives the pod — namespace cascade, an
OLM order that keeps permissions, a bare `kubectl delete deployment`.
The one case no in-operator mechanism can cover stays open and
honest: a teardown that starts at the manifests (`kubectl delete -k`)
deletes the operator's own RBAC before its Deployment, and nothing
can write from beyond its own permissions. The manual sequence below
is the final belt for that case — and the way to drop the console
integration while the operator **stays**:

```console
# deactivate first: drop kubusan from the console operator's
# activation list, keeping every other entry. Skipping this leaves the
# console-operator logging 'failed to get "kubusan" plugin' forever —
# the lab's live precedent was a leftover network-observability-plugin
# entry from an operator that had uninstalled without cleaning up.
oc get consoles.operator.openshift.io cluster -o json \
  | jq '{spec:{plugins:[.spec.plugins[]? | select(. != "kubusan")]}}' \
  | oc patch consoles.operator.openshift.io cluster --type=merge --patch-file=/dev/stdin
kubectl delete consoleplugin kubusan --ignore-not-found
kubectl delete configmap kubusan-dashboards -n openshift-config-managed --ignore-not-found
kubectl -n kubusan-system delete deployment kubusan-console-plugin
kubectl -n kubusan-system delete service kubusan-console-plugin
kubectl -n kubusan-system delete serviceaccount console-plugin
```

The history, honestly: issue #469 once released the integration
already at the deletion of the LAST `KubuSanStorage` CR — documented
uninstall step 1, the one teardown moment guaranteed to run while the
operator and its RBAC are still alive — with a
`kubusan.io/console-integration: released/<install-uid>` marker on
the operator's own ServiceAccount (the UID of the operator Deployment,
added by issue #508 after a leftover marker was found suppressing a
fresh install's wizard) holding the enabler down. Both mechanisms
were **reversed by issue #517**: the v0.25.x UAT rounds confirmed
twice, live, that the last-CR release removes exactly the UX an admin
needs next — the KubuSAN page and its wizard disappear with the CR,
OperatorHub's "Create" lands on the generic CRD form, and re-arming
took a CLI marker deletion plus a rollout restart. The marker
machinery is gone entirely: an install upgrading from v0.25.x with a
leftover `kubusan.io/console-integration` annotation (any value)
simply re-arms — the enabler reads the annotation for nothing and
clears it opportunistically on its pass.

The four objects carry no finalizers; among them the order does not
matter — only the `spec.plugins` cleanup must happen, on every cluster
where the plugin had been activated. The Uninstall walkthrough below
verifies both after step 2.

## The KubuSanStorage resource (storage onboarding wizard)

`kubusanstorages.kubusan.io` (one CR per shared volume group, in the
driver namespace) is the onboarding surface for the storage itself —
the automation of what docs/1 Step 2 documents as a runbook: which
LUNs the cluster should see, whether the volume group exists on them,
and (once authorized) creating and growing it. It is also where the
runtime tuning knobs live. Discovery runs even without the CRD being
used by anything else: every node reports, the cluster side aggregates.

```yaml
apiVersion: kubusan.io/v1alpha1
kind: KubuSanStorage
metadata:
  name: kubusan-vg          # convention: name = vgName
  namespace: kubusan-system
spec:
  vgName: kubusan-vg        # immutable; keep well under 40 bytes
  enableSetup: false        # the single mutation opt-in
  devices:                  # grow-only list; entries immutable
    - wwid: "36001405f2a..."    # the id discovery reports (cross-node join key)
      allowExistingContent: false
  tuning:                   # optional; every field maps to one ENV
    autoextendDisabled: false    # KUBUSAN_AUTOEXTEND_DISABLED
    autoextendInterval: 60s      # KUBUSAN_AUTOEXTEND_INTERVAL
    autoextendThreshold: 95      # KUBUSAN_AUTOEXTEND_THRESHOLD (1..100)
    autoextendPercent: 20        # KUBUSAN_AUTOEXTEND_PERCENT (1..100)
    hostCmdTimeout: 90s          # KUBUSAN_HOST_CMD_TIMEOUT
status:                     # system-written, never edited
  # nodes[]: one entry per node (each node writes only its own, via
  # server-side apply): deviceWWIDs, devicesWithContent, vgVisible,
  # pvWWIDs, vgSizeBytes/vgFreeBytes, vgWriteRateBytesPerSec (issue
  #   #652: this node's quantized write pace onto the VG), error,
  #   setupError, observedAt
  # vg: the size/free/PV/write-rate aggregate across fresh reports
  # candidateWWIDs: LUNs EVERY expected node sees (the wizard's
  #   "safe to declare" list; empty while any node is silent)
  # conditions: Covered / Configured / Setup / Abnormal (pain verdicts
  #   name the metric series that explains them - docs/15 "From
  #   conditions to metrics")
```

**Discovery** (always on): each node's controller probes its own view
of the world every 60 s — storage devices by canonical WWID, whether
`spec.vgName` is visible through the driver's devices file, which PVs
make it up, and which whole disks carry detectable content. The
cluster controller aggregates: `Covered` is True only when every
expected node (one with a pending/running node pod) reported within
three intervals AND sees every declared device — failures name the
nodes and the `device:node` pairs. `candidateWWIDs` lists what every
node sees, so declaring a device the wizard suggested can never be
based on one node's optimistic view.

**Setup** (`enableSetup: true`): the elected executor per device (the
lexicographically-first fresh node that sees it; `vgcreate` needs a
node seeing all of them) runs `pvcreate` / `vgcreate --shared
--metadatasize <spec.metadataSize>` / `vgextend` on its own node —
the exact command shape of docs/1 Step 2, through the driver's own
LVM wrapper (devices file scope, lvmlockd config).  The first shared
VG of a cluster bootstraps differently (issue #370): under
`use_lvmlockd = 1` a `pvcreate` demands the sanlock global lock that
only the first `vgcreate --shared` starts, so the executor opens the
never-created VG with the quickstart's `vgcreate --shared <vg>
<first-device>` (blank-device init: it creates the PV and the global
lock itself) and uses `pvcreate` + `vgextend` for the remaining
devices.  Nothing mutates
without ALL of: the opt-in, a fresh `Covered=True` (the quorum gate —
setup on a cluster where a node cannot see the LUN would create
exactly the half-onboarded state this exists to prevent), the
per-device `allowExistingContent` release value when the probe found
content, and the executor's live check of the device right before
`pvcreate` — and, on the bootstrap path, right before the bootstrap
`vgcreate` too (a PV of a foreign VG is refused by name even if the
status looked clean). The `Setup` condition always states where things
stand and why: `Completed`, `NoActionsPending`, `NoDevicesDeclared`
(empty `spec.devices` — the documented look-first state),
`BlockedCoverage`, `BlockedContent` (devices named), `NotAuthorized`,
`Failed` (executor and error quoted), `Running` (executor named).
Growing an existing VG is just adding an entry to `spec.devices` — the
same pipeline `vgextend`s it; removing an entry never shrinks anything
(the CEL schema keeps the list grow-only, and entries immutable — a
removed device that is still a PV would misreport the VG forever).

**Tuning → ENV**: `spec.tuning` is the primary configuration path for
the runtime knobs; the operand reconciler injects the effective values
as the KUBUSAN_* environment variables onto the node workload (the
only consumer), re-converging on every operand pass — removing a field
removes the variable and the workload returns to its built-in default
on the next pod start. Directly-set variables keep working as the
fallback for fields the CR does not set. Where several CRs set the
same knob, the oldest CR (creation timestamp, ties by name) wins and
the conflict is logged with both names. The operator reads the CRs
with a namespaced `get/list/watch` grant on `kubusanstorages`
(`operand_daemonsets.yaml`) — the operand pass itself never writes
them.

### Working from the web console

The console renders what the CRs carry: the Storage Setup list shows
the `SIZE` / `FREE` / `USED%` columns, and the Device Inventory
instance (`kdevinv`) answers "which LUN is already a PV of which
volume group" fleet-wide, before anything is declared. One honest
limitation shapes the workflow: a form field cannot offer a dropdown
built from the object's *own status* — the device list you edit is
typed before `status.candidateWWIDs` exists. So the console story is
deliberately two steps, look first, then edit:

1. **Look.** On the Storage Setup instance's *Details* tab the
   Conditions block tells the Covered/Configured/Setup story; the
   candidates and the device pool are one click away in the *YAML*
   tab (`status.candidateWWIDs`, `status.devices`) or one line in
   the terminal:
   `oc -n kubusan-system get kubusanstorage <name> -o jsonpath='{.status.candidateWWIDs}'`.
   Per-device ownership across the fleet — including foreign pools —
   is the Device Inventory's `status.devices` (`seenOnNodes` vs
   `pvOnNodes` shows partially zoned LUNs).
2. **Edit.** *YAML* (or *Forms view* → `spec.devices`) — append the
   chosen id, save, and watch the same page: `Covered` must go True,
   then `Setup` runs `vgextend` (with `enableSetup` already true).
   Capacity feedback needs no yaml dive: the list's `USED%` column
   updates within the probe's 60 s cadence.

Everything the console can do, `oc` can too; nothing in the wizard
requires the console and nothing in it bypasses the gates — the
`Covered` quorum and the `enableSetup` opt-in guard mutations no
matter which client submitted them.

## Metrics

The post-install acceptance run for the metrics surface — and for the
NBD containment policy that gates the scrape — is canonical in
[docs/1, "Acceptance: monitoring and isolation"](1-getting-started.md#acceptance-monitoring-and-isolation);
this section is the reference behind it.

The node manager exposes **per-device block I/O counters** on its
Prometheus endpoint (issue #285): cumulative `/proc/diskstats` values,
one row per LUN-level device, labelled `node`, `device` and `wwid` —
and the `wwid` is the same canonical id `kdevinv` uses, so load joins
onto the inventory without translation.

The NBD containment policy ships by default (issue #317): it selects
the whole node-manager pod, so it also gates the scrape on `:8080` —
the shipped rule admits
`openshift-monitoring`; adjust it to your own Prometheus namespace
with the relaxation companion `deploy/kubernetes/csi/nbd-allow.yaml`,
otherwise the policy silently empties these metrics (issue #320).

| Metric (per `node`,`device`,`wwid`) | Meaning |
|---|---|
| `kubusan_disk_reads_completed_total`, `..._writes_completed_total` | completed I/Os (cumulative) |
| `kubusan_disk_read_bytes_total`, `..._written_bytes_total` | bytes (cumulative) |
| `kubusan_disk_reads_merged_total`, `..._writes_merged_total` | merged requests (cumulative) |
| `kubusan_disk_read_seconds_total`, `..._write_seconds_total` | accumulated time in read/write (the `await` numerator) |
| `kubusan_disk_io_seconds_total` | time the device had I/O in flight (the `%util` numerator) |
| `kubusan_disk_io_weighted_seconds_total` | weighted in-flight time (queue depth) |
| `kubusan_disk_io_in_progress` | instantaneous queue depth |

**Multipath discipline:** a LUN behind multipath appears in
`/proc/diskstats` as the dm parent *and* once per path disk. The
exporter counts the parent only (its canonical id equals the
inventory's); path disks, LVM's own dm devices, partitions and
loop/ram are never emitted, so summing the fleet's numbers is honest.

**Scraping (OpenShift).** The endpoint (`:8080/metrics`,
`-metrics-bind-address 0` disables) is wired out of the box: the
operand reconciler creates the headless Service, the ServiceMonitor
and the recording-rule PrometheusRule as operands — the two
`monitoring.coreos.com` kinds deferring until the API exists — plus
the `kubusan-metrics-scrape` Role/RoleBinding for
`openshift-monitoring/prometheus-k8s`, and labels the driver namespace
`openshift.io/cluster-monitoring=true`.  That label is the partition
switch of the stock monitoring stack: namespaces marked this way are
scraped by the **platform Prometheus** (`openshift-monitoring/
prometheus-k8s`, present on every cluster) and deliberately *not* by
the user-workload one — user-workload monitoring is not a
prerequisite, and the console's default `prometheus` data source
(thanos-querier) finds the series with no extra configuration.

**Plain Kubernetes.** Apply the overlay once (it is deliberately not
in the base kustomization, since the monitoring API is optional):
`kubectl apply -k deploy/kubernetes/metrics`, then bind *your*
Prometheus service account to the `kubusan-metrics-scrape` Role in
the driver namespace.

**The iostat columns** are precomputed recording rules (5 m windows),
per device and rolled up per node:

| Recording rule | iostat equivalent |
|---|---|
| `kubusan:disk_read_kbytes_per_second` / `..._write_kbytes_per_second` | `kB_read/s`, `kB_wrtn/s` |
| `kubusan:disk_megabytes_per_second` | read+write throughput |
| `kubusan:disk_await_milliseconds` | `await` (avg I/O completion time) |
| `kubusan:disk_percent_busy` | `%util` |
| `kubusan:node_disk_*` (same suffixes, plus `node_disk_max_percent_busy`) | one row per node |

Example — the per-node table (a PromQL-metrics browser query or a
Grafana table):

```promql
sum by (node) (kubusan:node_disk_read_kbytes_per_second)
sum by (node) (kubusan:node_disk_write_kbytes_per_second)
max by (node) (kubusan:node_disk_max_percent_busy)
```

and per LUN, annotated with what the inventory says about the device:
`kubusan:disk_percent_busy * on (wwid) group_left(...) ` joined with
the inventory gauges.

**Inventory and capacity gauges** (issue #286) come from the cluster
controller (the fleet view already distilled onto the CRs):

| Metric | Labels | Meaning |
|---|---|---|
| `kubusan_inventory_device_size_bytes` | `wwid,vg` | fleet view: max size over fresh reporters |
| `kubusan_inventory_device_seen_on_nodes` | `wwid,vg` | fresh nodes seeing the disk (>1 = shared) |
| `kubusan_inventory_device_pv_on_nodes` | `wwid,vg` | fresh nodes seeing a PV on it |
| `kubusan_inventory_node_device_size_bytes` | `node,wwid,vg` | the node's own scan; stale nodes export nothing |
| `kubusan_storage_vg_exists` | `storage,vg` | managed VG seen by ≥1 fresh node |
| `kubusan_storage_vg_size_bytes` / `..._free_bytes` / `..._used_percent` | `storage,vg` | capacity trio from `status.vg` |

`storage` names the KubuSanStorage resource - which is why the
gauges appear only once a storage onboarding exists: an unmanaged
volume group (storage-class-only operation) deliberately produces no
`storage_vg_*` series. Scrape wiring: the same
overlay adds the cluster Service + a `kubusan-cluster` ServiceMonitor
(the `kubusan-metrics-scrape` Role already covers the namespace).
A device table joining load and inventory, straight from the metrics
browser — the `* 0 + 1` turns the inventory side into a label-only
attach (a bare `> 0` would return the size value itself and multiply
`%util` by bytes):

```promql
kubusan:disk_percent_busy
  * on (wwid) group_left (vg)
(kubusan_inventory_device_size_bytes * 0 + 1)
```

**Thin pool usage** (issue #484) is recorded by the node manager's
autoextend poll: each 30 s probe of an active pool (`lvs`) doubles
as the source of these gauges, so no second lvm invocation runs on the
scrape path.  The series exist only while the pool is active on the
node - an absent or inactive pool drops its rows instead of pinning
stale values (the same "stale nodes export nothing" rule as the
inventory gauges):

| Metric | Labels | Meaning |
|---|---|---|
| `kubusan_thinpool_data_usage_bytes` / `..._percent` | `node,vg,pool` | allocated data in the pool's data LV (`lv_size` x `data_percent`) |
| `kubusan_thinpool_data_free_bytes` / `kubusan_thinpool_metadata_free_bytes` | `node,vg,pool` | lvm's direct `data_free` / `metadata_free` readings - the absolute headroom of the data and metadata LVs (issue #641); absent when lvm omits those fields, zero meaning genuinely full |
| `kubusan_thinpool_metadata_usage_bytes` / `..._percent` | `node,vg,pool` | allocated metadata in the pool's `_tmeta` LV (`lv_metadata_size` x `metadata_percent`; the `_bytes` row needs `lv_metadata_size`, the percent is exported regardless) |

**Volume group capacity** (issue #646) is the node-side pair
complementing that table, owned by a single recorder fed by two
feeders - the freshest reading of a node wins, never two series:

| Metric | Labels | Meaning |
|---|---|---|
| `kubusan_vg_free_bytes` / `kubusan_vg_size_bytes` | `node,vg` | the node's own `vgs` reading of a volume group: every 60 s from its storage probe - so EVERY node whose probe sees the VG of a `KubuSanStorage` reports it, independent of thin-pool placement - and every 30 s from the autoextend poll on pool hosts, which additionally covers VGs no `KubuSanStorage` manages (alerting derives the free/total coverage ratio) |

A node's row exists while the node has a VIEW of the VG: when the
storage probe stops seeing it, its pools go blind, or the naming CR
is deleted, and no other view on this node remains, the row is
dropped - it never pins a birth value (before issue #646 only pool
hosts had rows at all, and a pool moving away froze the row of the
node it left).  Unlike the cluster-side `kubusan_storage_vg_*` trio
these are node-local readings.  The alert rules for pool high-water
marks consume exactly these series: the shipped set (issues #484,
plus the VG-space and status-drift alerts on the trio) and the
runbook behind every `runbook_url` are in
[docs/15-alert-runbooks.md](15-alert-runbooks.md).
The direction back works too: pain conditions on the CRs open their
message with the series their verdict reads (`see metric ...`) and -
where an alert rules over that series - close it with the alert's
runbook (`runbook <URL>`), mapped reason by reason in
[docs/15, "From conditions to metrics"](15-alert-runbooks.md#from-conditions-to-metrics).

**Console dashboard.** `deploy/kubernetes/metrics/dashboard.yaml` ships
a stock OpenShift console dashboard (VG capacity, per-node iostat
columns, per-LUN utilization/await/throughput) as a ConfigMap labelled
`console.openshift.io/dashboard=true` in `openshift-config-managed` —
the mechanism the built-in console aggregates into **Observe →
Dashboards** on every cluster, no plugin or extra operator involved.
The cluster controller manager's *console dashboard enabler*
(`internal/manager/cluster/console_dashboard.go`) applies and maintains
it on **both** install paths (issue #495 — before that this ConfigMap
was manifest-only and OperatorHub installs showed an empty Dashboards
page): server-side apply under field manager `kubusan-console-
dashboard` every five minutes, discovery-gated on
`console.openshift.io/v1` exactly like the plugin enabler, and released
with the plugin on shutdown (**Removing it** above).  The grant is a
ClusterRole rule on `configmaps` because RBAC cannot scope a ConfigMap
create to one namespace — deliberately broad, and the enabler writes
exactly the one object `openshift-config-managed/kubusan-dashboards`
with it.  This file stays the canonical content: a manual
`kubectl apply -f` remains the idempotent equivalent (the enabler
converges on the same bytes), and the operator's embedded copy
(`internal/manager/cluster/console_dashboard.yaml`) is byte-compared
against this file in CI (`hack/check-console-dashboard.sh` — edit
here, refresh there, commit together).  The panels query the default
`prometheus` data source, which is the platform Prometheus holding
these series.  The JSON must stay in the console's legacy dashboard
schema (rows; panel types `graph`/`singlestat`/`table` only — Grafana
8+ types such as `timeseries` render as nothing, silently).

## Install from a subscription

The complete operator install — the OperatorHub route (console or a
`redhat-operators` Subscription, Quickstart Step 1A) and the
self-hosted-catalog route for disconnected or must-be-current clusters
(the catalog recipe with its registry and push-credential traps),
namespace, OperatorGroup + Subscription,
and the verification block — is part of the linear install flow in
[docs/1-getting-started.md](1-getting-started.md#step-1a--install-from-operatorhub-openshift--olm)
(Steps 1A/1B). Nothing else is applied by hand; this section keeps the
semantics around that flow:

* The install is **per namespace**: the OperatorGroup's single target
  namespace is where the operator, the node DaemonSets and the
  `WATCH_NAMESPACE`-scoped workloads live (install mode OwnNamespace
  only, so the console pre-selects the operator's own namespace — see
  "How it works" for why AllNamespaces would contradict the RBAC).
* The namespace needs **no labels** — as long as its name is one of
  the two the operand RBAC pins (`kubusan-system`, `kubusan-storage`).
  Any other name (OLM lets the install pick one, #485) makes the
  platform deny the operator the namespace labels with a 403; the
  operand then converges **degraded**: every object except the PSA
  labels is kept converged, and the log line plus the Warning event
  `ForeignInstallNamespace` on the operator Deployment say so —
  pre-label the namespace privileged yourself (issue #497). The only
  cluster where even a pinned namespace needs an administrator's hand
  is one whose Pod-security policy enforces baseline/restricted by
  default even on unlabeled namespaces — such a policy rejects the
  operator's own pod before it could label anything, and it is right
  to do so; label the namespace privileged (or use your policy's
  exception mechanism) and the install proceeds normally. The operator
  keeps the labels converged level-triggered afterwards
  (covering label loss and reinstalls).
* The catalog index *references* the bundle, it does not embed it: OLM
  unpacks the bundle at resolve time, so the node running the catalog's
  pods must reach `quay.io`.
* Once the CSV reports `Succeeded`, the section "What the operator
  creates for you" above lists everything it keeps converged. Clusters
  upgraded from a
  bundle older than the self-service install may still list the two CSV
  service accounts in the privileged SCC users — stale grants from the
  privileged operator pods of that release, harmless to keep, safe for
  an administrator to remove.

A configMap-served CatalogSource without any image push also works —
its layout quirks are under "Full OLM install from a catalog" below;
the image-based index of Step 1B is the preferred path on OpenShift.

## Upgrading

* **Operator upgrades** follow ordinary OLM semantics (channel bump or
  an explicit `startingCSV`). After the CSV flips, every marked operand
  moves toward the new embedded spec within one pass (≤ 60 s).
  Admin-added labels and annotations survive; specs do not — put real
  workload changes into a GitOps overlay over `deploy/kubernetes` (and
  the release's bundle), not into live edits the operator will
  overwrite.
* **SCC membership consolidation (issue #556).** Releases through
  v0.25.x kept TWO membership records for the node service accounts:
  the scoped RBAC `use` grant, and a redundant one the operator wrote
  into the `kubusan-node` SCC's own `users` list. From the release
  after, the reconciler treats the RBAC rule as the one lifecycle: the
  first pass **retires** the legacy `users` entries — the two driver
  service accounts, in any namespace, so entries left behind by an
  install move go too — and preserves every other principal. No
  action needed and no admission gap: pod admission rides the `use`
  rule, which both install paths bind before workloads exist. The
  same pass now also converges policy drift on the marked
  `kubusan-node` SCC **in place**; deletion as the documented update
  mechanism through v0.25.x is obsolete (it opened an admission gap
  for every pod created while the object was gone). Fields the
  manifest does not declare — an administrator's `priority`, for
  instance — survive the convergence untouched.
* **RBAC object names** for a `deploy/kubernetes` (kustomize) install:
  from v0.17.1 the operand's ClusterRole and ClusterRoleBinding are
  `kubusan-manager-role` and `kubusan-manager-cluster-rolebinding`.
  The bare `manager-role` was operator-sdk's default name, and other
  operators' garbage collectors treat bare defaults as their own
  orphans — one on a hosted cluster was observed deleting
  `clusterrole/manager-role` periodically, silently stripping the
  driver's read access between re-applies.  After applying a v0.17.1
  manifest set over an older install, remove the unreferenced old
  objects: `kubectl delete clusterrole manager-role clusterrolebinding
  manager-cluster-rolebinding`.
* **The operator-owned SCC (v0.21.0, issue #318).** Releases through
  v0.20.x granted the node service accounts membership in the built-in
  `privileged` SCC and held `escalate` on it. From v0.21.0 the operator
  instead creates and grants **its own** `kubusan-node` SCC
  (`deploy/kubernetes/scc/scc.yaml`) — its `escalate`/`update` are
  pinned to that one name, and the built-in constraints are out of
  reach. The upgrade converges on its own: the first pass of the new
  operator creates `kubusan-node` and grants it; node pods are
  (re-)admitted through it via the `kubusan-privileged-scc` `use` rule.
  Leftovers from the old scheme stay behind and are **harmless but
  worth pruning**, because the new RBAC deliberately cannot remove
  them (that would require the very write on the shared SCC that was
  taken away):

  * the two node service accounts in the built-in `privileged` SCC's
    users list — take them out again:

    ```console
    oc adm policy remove-scc-from-user privileged -z node-controller-manager -n <install-namespace>
    oc adm policy remove-scc-from-user privileged -z csi-node-plugin -n <install-namespace>
    ```

  * an old CSV-derived grant surviving OLM's clusterPermission merge,
    if any — verify the token can no longer reach the built-in:

    ```console
    kubectl auth can-i escalate securitycontextconstraints/privileged \
      --as=system:serviceaccount:<install-namespace>:cluster-controller-manager   # must print "no"
    ```

  * kustomize installs of the OpenShift overlay also had the legacy
    `kubusan` SCC (its users list covered all four service accounts,
    the two operator pods included); it is unreferenced from
    v0.21.0 on: `oc delete scc kubusan`.
* **The OpenShift overlay's own namespace (issue #319).** Releases up
  to v0.21.0 rebased `deploy/openshift` into the shared
  `openshift-storage` namespace, and the docs told administrators to
  pre-label it enforce/audit/warn=privileged. Both are gone: the
  overlay now ships its **own** `kubusan-storage` namespace, and the
  privileged PSA labels ride the Namespace object itself, so the
  single apply needs no pre-labeling step. For existing installs:

  * an `openshift-storage` install **runs on** — nothing new reaches
    into it; the operand token's namespace-label grant now pins
    `kubusan-system` and `kubusan-storage` only, and the operator has
    no claim on `openshift-storage`'s own policy any more.
  * convergence into the new namespace is a **deliberate new
    install**, not an in-place rename: apply the new overlay (one
    `kubectl apply -k deploy/openshift`, namespace included), verify
    it the way docs/1 Step 1C verifies, then delete the old
    namespace's resources after the teardown — the Uninstall
    walkthrough below, read with `-n openshift-storage`. Do not run
    the two installs against one volume group at the same time;
    retire the old one when the new one is green.
  * the old documentation instruction to force privileged PSA levels
    onto `openshift-storage` is **withdrawn** — re-privileging a
    namespace other products may share was never KubuSAN's business,
    and its label policy is its owner's again (PSA hygiene).
  * an installation that deliberately picks a different namespace name
    still converges: the reconciler degrades the label step on the
    platform's 403 (log line + Warning event `ForeignInstallNamespace`,
    every other operand deployed — issue #497), so the namespace's
    privileged PSA labels are the administrator's to provide. Add the
    name to the `namespaces` `resourceNames` of
    `deploy/kubernetes/rbac/operand_bootstrap.yaml` (or the CSV) to
    have the operator manage them level-triggered as it does for the
    two shipped install shapes.
* **Immutable-field drift** (a DaemonSet `.spec.selector` or
  `CSIDriver.spec.attachRequired` changing across releases) cannot be
  updated in place. The reconciler logs `operand drift touches an
  immutable field; an administrator must delete the object to let the
  operator recreate it`; delete the object, the next pass recreates
  it.
* **The lock stack rolls itself, slowly.** `kubusan-lockd` is
  deliberately `OnDelete` (why, and the lease re-take on every lock-pod
  restart, is canonical in
  [docs/2](2-architecture.md#distributed-locking): no pod restarts on
  its own, and the operand reconciler drives the planned rollout). In
  practice that means: the reconciler deletes one old-template pod per
  pass (60 s apart, paused only while more than one replacement of the
  CURRENT template is unavailable - old-template pods that are wedged,
  e.g. on an unpullable image, are down either way and deleting them
  IS the recovery, so they never hold the walk (issue #278)), so an
  image bump converges the whole fleet without
  operator action — one node's lock stack down at a time. A kustomize
  install has no reconciler doing this: after `kubectl apply -k`,
  delete the lock pods yourself, **one at a time**, waiting for each
  to return to Ready —
  `kubectl -n kubusan-system get pods -l app.kubernetes.io/component=lockd`
  then `kubectl -n kubusan-system delete pod kubusan-lockd-<suffix>`,
  one pod per command.
* **From a kustomize install**: your objects carry no
  `kubusan.io/managed` marker, so the operator leaves them alone and
  only fills gaps (adoption matrix). To move under the operator,
  delete the operand objects you want handed over — DaemonSets,
  `CSIDriver`, `VolumeSnapshotClass`, the view ClusterRole — never
  PVCs or the driver's `Volume`/`Snapshot` CRs; the reconciler
  recreates them marked within 60 s. Volumes and snapshots on the
  shared VG are untouched by their Kubernetes objects changing owners.
* **Same-version reinstalls**: OLM can need delete-Subscription +
  delete-CSV + re-subscribe when a CSV version is re-published under
  the same name (OLM v0.46 behavior seen in the mini-lab during the
  rolling-beta era; released bundles are fixed-version, so normal
  upgrades move to a new CSV version).  The alpha-compatibility
  warning in [docs/1-getting-started.md](1-getting-started.md) applies
  to every v0.x upgrade.

### Upgrading through a self-hosted catalog (vN -> vN+1)

OLM steps an installed operator from vN to vN+1 only when both hold:

* the newer CSV **chains** to the installed one - `spec.replaces`
  naming the installed CSV (or a `spec.skipRange` covering the
  skipped versions), and
* the **catalog serves both bundles** - the installed vN and the
  target vN+1.

The released CSV carries the chain its predecessor shipped with:
`release.sh` inherits `spec.replaces` from the committed bundle CSV by
default (issue #653 - the CI bundle-sync job pins the same value, so a
flagless cut must keep the edge instead of dropping it).  A fresh
install from a single-version index (the docs/1 flow) only works while
the CSV carries no chain at all (a `replaces` target the catalog lacks
fails resolution); such a chainless cut happens exactly when the
committed CSV is chainless.  To name the immediate predecessor
explicitly, cut with the flag:

    ./release.sh --replaces v0.17.3 v0.17.2

which bakes a `spec.replaces` naming the previous CSV (here
v0.17.2) into the new one, and verifies it next to the CSV name
check.  Either way the cut prints the current channel head of both
hub publication targets (`--check-replaces` reruns that verdict
standalone): the edge must point at the channel head of the target
publication at hub-PR time, never at a fixed older version — see
docs/6-public-migration.md Step 4.  The community-operators
copy of such a release inherits the edge - docs/6 Step 4 needs no
manual CSV surgery as long as the head has not moved since the cut.

To serve the upgrade, rebuild the docs/1 Step 1B index so it carries
**both** versions, and repoint the CatalogSource.  An index must
resolve the replaces chain **completely**: `opm index add` rejects a
bundle whose `spec.replaces` target is absent ("replaces nonexistent
bundle"), and with `--permissive` it builds but silently drops the
bundle from the channel - OLM then reports "no operators found"
(both failure modes verified on the v0.17.3 → v0.17.4 test,
2026-12-10).  Releases cut with `release.sh --replaces` therefore
need every chained predecessor in the index, down to the first
release without `spec.replaces` (as of v0.17.4: v0.17.2, v0.17.3).

```console
# resolve each bundle to its digest (same recipe as docs/1 Step 1B)
podman pull quay.io/kubusan-csi/kubusan-operator-bundle:v0.17.2
BUNDLE_V0172=quay.io/kubusan-csi/kubusan-operator-bundle@$(podman inspect quay.io/kubusan-csi/kubusan-operator-bundle:v0.17.2 --format '{{.Digest}}')
podman pull quay.io/kubusan-csi/kubusan-operator-bundle:v0.17.3
BUNDLE_V0173=quay.io/kubusan-csi/kubusan-operator-bundle@$(podman inspect quay.io/kubusan-csi/kubusan-operator-bundle:v0.17.3 --format '{{.Digest}}')
# one index carrying both bundles
opm index add --bundles "${BUNDLE_V0172},${BUNDLE_V0173}" --generate
sed -i 's|^FROM .*|FROM quay.io/operator-framework/opm:v1.74.0|' index.Dockerfile
podman build -t "${REGISTRY}/kubusan-catalog-index:v0.17.3" -f index.Dockerfile .
podman push "${REGISTRY}/kubusan-catalog-index:v0.17.3"
kubectl -n openshift-marketplace patch catalogsource kubusan-catalog \
    -p '{"spec":{"image":"'"${REGISTRY}/kubusan-catalog-index:v0.17.3"'"}}'
# with installPlanApproval: Automatic the upgrade plan runs by itself
kubectl -n kubusan-system get csv    # the new CSV (v0.17.3) reads Succeeded
```

`opm` pulls the bundles with the container tool it finds - for a
registry that needs auth, log that tool in first (rootful podman:
point `REGISTRY_AUTH_FILE` at the right auth file).

Verified end-to-end on the ocp4bm trio (OpenShift 4.22, 2026-12-09,
v0.17.1 -> v0.17.2): index rebuilt from the two bundles, CatalogSource
repointed, the CSV stepped within a minute and every marked operand
moved to the new embedded spec. Unmarked operands keep running their
own spec (adoption matrix above); an operand image override survives
the step (next subsection).

### Overriding the operand image (emergency and dev builds)

The operand image is pinned into the operator binary (the embedded
manifest set), so shipping a hotfix used to mean label surgery: remove
`kubusan.io/managed`, patch the image, accept that OLM keeps fighting
you (issue #226). The supported knob instead: set the environment
variable **`RELATED_IMAGE_KUBUSAN`** and the operand reconciler points
every marked workload container that ships the driver image (the
`csi-plugin` and `manager` containers, the `qemu-storage-daemon`
sidecar, `lockd`) at that reference — every pass, like any other
drift. Sidecars from other registries are never touched.

An OLM bundle carries the variable itself: the generator writes
`RELATED_IMAGE_KUBUSAN` with the release reference onto the
`cluster-controller-manager` deployment's `manager` container — the
only CSV workload that reads it (the reconciler registers only in the
cluster-controller-manager flavor). `spec.relatedImages` stays in the
CSV, but as **catalog metadata** for mirroring and discovery tooling
only: OLM does *not* inject environment variables from it (issue
#551 — the pre-fix assumption is why RC bundles through v0.25.9
reported a Succeeded CSV while node workloads stayed on the tag
embedded in the image).

To override on an OLM install, set the variable through the
Subscription; OLM merges `config.env` after the CSV's own entries, so
the Subscription value wins (last entry wins in the env merge). That
override path remains supported; its live confirmation on top of the
explicit CSV entry is deferred to the issue #551 live acceptance run:

```yaml
spec:
  config:
    env:
      - name: RELATED_IMAGE_KUBUSAN
        value: registry.example.com/dev/kubusan:hotfix-123
```

On a kustomize install, on the cluster controller-manager directly:

```console
kubectl set env deployment/cluster-controller-manager -n kubusan-system \
  RELATED_IMAGE_KUBUSAN=registry.example.com/dev/kubusan:hotfix-123
```

Both converge the DaemonSets within one pass (60 s; the lock stack
rolls one node at a time, as above). Removing the variable/environment
entry makes the next pass converge back to the embedded image. What
the override deliberately does **not** cover: the two workloads OLM
owns — the operator itself and `csi-controller-plugin` — stay pinned to
the CSV, because patching them outside a new CSV is exactly the
unsupportable state this knob replaces. An override is a supported
state, not an upgrade: record it, and plan the release that carries
the fix.

## Removing the driver cleanly

The driver's custom resources — `Volume`, `Snapshot`, `ThinPoolLv` —
carry a `kubusan.io/finalizer` whose only owner is the driver itself,
so removal is order-sensitive: **delete the driver's CRs first, the
driver second, the CRDs last.** With the controllers still up, each
deletion finalizes cleanly (LVM teardown, detach); if the CRDs or the
controller Deployments go away first, every remaining CR hangs in
`Terminating` with no process left to release its finalizer — and a
driver namespace stuck deleting on those CRs never completes either.
Recovering from that means bringing the driver back (or clearing the
finalizers by hand, forfeiting the LVM cleanup) and starting over. The
section below is the full ordered walkthrough.

## Uninstall

The operands deliberately carry **no ownerReferences**: some of them
are cluster-scoped (CSIDriver, PriorityClass, the view role) and a
namespaced CSV cannot own cluster-scoped objects; the node DaemonSets
live in the target namespace but were never created by OLM (install
strategies support Deployments only). Consequence: **deleting the
Subscription does not tear the privileged node workloads down** —
they keep running until an administrator removes them. The order:

1. **User workloads and driver objects first.** Delete the Pods using
   KubuSAN PVCs, then the PVCs, and wait until the `Volume`,
   `Snapshot` and `ThinPoolLv` CRs in the driver namespace have
   finalized — with the controllers still up, their
   `kubusan.io/finalizer` owners release the LVM volumes cleanly; doing
   this after step 2 is the documented wall (see the gotchas further
   down).  (`LinearLv` requests finalize on their own once their LV is
   removed; watching `volumes` is the authoritative gate.)

   ```console
   kubectl -n kubusan-system get volumes,snapshots,thinpoollvs,linearlvs   # must end up empty
   ```

   **Uninstall is guarded while volumes are in use (issue #347).**
   The `KubuSanStorage` CR carries the guard finalizer
   `kubusan.io/uninstall-guard` (existing CRs pick it up on the
   operator's next ordinary pass). Deleting the CR while Volume CRs of
   its volume group still report attachments — or pending attaches, or
   a ThinPoolLv of it still active on a node — **does not proceed**:
   the CR hangs in `Terminating` with condition
   `UninstallBlockedVolumesInUse=True`, whose message names the
   blocking objects and their nodes and points at this step 1, and a
   `UninstallVolumesInUse` Warning event fires on the CR (once per
   distinct blocker set, not per retry). The guard deliberately never
   stops user workloads and never deletes LVM data — it only enforces
   this order; when the last attachment is gone, the finalizer
   releases and the deletion runs through on its own. Honest limit:
   the guard protects the deletion of *this CR*; deleting the CRDs
   (step 5) strips every finalizer unconditionally, and the gotchas
   section at the end of this document names what that leaves behind
   on the nodes.

   Deleting the LAST `KubuSanStorage` CR does **not** touch the
   console integration (issue #517, reversing issue #469): the KubuSAN
   nav page and its wizard stay available and simply show the empty
   state with the create CTA — the UX for building a replacement
   setup has to survive deleting the old one, and the live v0.25.x
   rounds proved the old release removed exactly that. The
   integration releases with the operator in step 2; see **Removing
   it** under the console plugin section.

2. **Subscription and CSV away.** OLM owns the two controller
   Deployments and everything its `permissions`/`clusterPermissions`
   derived (ServiceAccounts, Roles, ClusterRoles, bindings) and
   removes them with the CSV:

   ```console
   kubectl -n kubusan-system delete subscription.operators.coreos.com kubusan-csi
   kubectl -n kubusan-system get csv                    # delete it by name if the cascade left it
   ```

   The operand reconciler dies with the operator pod — from here on,
   everything that runs stays running. The console integration
   releases with the operator here (issue #517): the enabler's
   shutdown hook deregisters it whenever the RBAC outlives the pod
   (namespace cascade, bare Deployment removal, an OLM order that
   keeps permissions) — but not under `kubectl delete -k`, which
   tears the RBAC down before the Deployment and leaves the hook
   nothing to write with. Verify nothing remained, and run the manual
   sequence under **Removing it** at the console plugin section where
   something did:

   ```console
   kubectl get consoleplugin kubusan --ignore-not-found        # must print nothing
   kubectl get configmap kubusan-dashboards -n openshift-config-managed --ignore-not-found  # must print nothing (#495)
   oc get consoles.operator.openshift.io cluster -o jsonpath='{.spec.plugins}' \
     | grep -c kubusan || true                                 # must print 0
   ```

3. **Operand DaemonSets away, by label.** Everything the reconciler
   created carries the marker `kubusan.io/managed=true`:

   ```console
   kubectl -n kubusan-system delete daemonsets -l kubusan.io/managed=true
   ```

   This includes `kubusan-lockd`, whose containers are the node's
   `sanlock`/`lvmlockd`: the lock daemons go down with it,
   which is fine when the VG is no longer in use here and is a
   coordination point with your storage administration when other
   hosts still share the VG. A kustomize install has no marked
   objects — delete its DaemonSets from `deploy/kubernetes` (or the
   `daemonsets.yaml` copy in `deploy/operator/extras/`).

4. **Delete the KubuSAN SCC** (OpenShift). Since v0.21.0 the operator
   owns a single constraint — `kubusan-node`. Since issue #556 its
   users list is empty (membership rides the RBAC `use` rule, whose
   ClusterRole and binding leave with step 2); an install upgraded
   from a pre-#556 release may still show the two node service
   accounts there until a running operator prunes them —
   `oc adm policy remove-scc-from-user` does it by hand too:

   ```console
   oc delete scc kubusan-node
   ```

   Installs upgraded from v0.20.x may additionally still list the two
   node service accounts in the built-in `privileged` SCC's users (the
   grant of those releases; the current operator can neither see nor
   remove it by design):

   ```console
   oc adm policy remove-scc-from-user privileged -z node-controller-manager -n kubusan-system
   oc adm policy remove-scc-from-user privileged -z csi-node-plugin -n kubusan-system
   kubectl get scc privileged -o jsonpath='{.users}' | tr ',' '\n' | grep kubusan   # must print nothing
   ```

   The belt half — the `use` rule on the ClusterRole
   `kubusan-privileged-scc` — left with the CSV in step 2 (kustomize
   users: it is part of `deploy/kubernetes/rbac/`). Legacy kustomize
   overlay installs may also carry the pre-v0.21 `kubusan` SCC:
   `oc delete scc kubusan`.

5. **Cluster-scoped operands, then the CRDs — CRDs last.**

   ```console
   kubectl delete volumesnapshotclass kubusan.io
   kubectl delete csidriver kubusan.io
   kubectl delete priorityclass kubusan-node-critical
   kubectl delete clusterrole aggregate-kubusan-view
   kubectl delete crd volumes.kubusan.io snapshots.kubusan.io \
       thinpoollvs.kubusan.io linearlvs.kubusan.io nbdexports.kubusan.io
   ```

   Deleting a CRD deletes every remaining CR of that kind
   immediately — that is the point of doing it last: until this
   moment the finalizers still had their controllers. The same
   objects ship as plain YAML in `deploy/operator/extras/` for a
   one-shot `kubectl delete -f` of steps 3 and 5 (README there).

Finally the namespace (`kubectl delete namespace kubusan-system`) if
it holds nothing else; if it hangs on `kubusan.io/finalizer`, step 1
was incomplete — the gotchas section below names the recovery.

The console dashboard ConfigMap (`kubusan-dashboards` in
`openshift-config-managed`, see **Console dashboard**) is a console
integration satellite: since issue #495 the operator creates it, and
the shutdown release above removes it together with the ConsolePlugin.
The one honest release gap applies to it too — a teardown that starts
at the manifests (`kubectl delete -k`) deletes the operator's RBAC
before its Deployment and leaves the hook nothing to write with — so
verify it is gone after the teardown and, if it survived (or predates
#495 and was admin-applied), remove it as well, or the Metrics →
dashboards dropdown keeps advertising a product that is no longer
installed:

```console
kubectl delete configmap kubusan-dashboards -n openshift-config-managed --ignore-not-found
```

## When a pool reports ThinPoolNeedsCheck

If the node controller finds a thin pool the kernel flagged
`needs-check` (its marker for a pool that was not closed cleanly), the
pool is **not** activated: the ThinPoolLv goes `Available=False` with
reason `ThinPoolNeedsCheck`, a Warning event of the same name fires,
and reconciliation retries with a paced backoff.  The lease keeper
likewise refuses to re-lock such a pool (or one whose state it cannot
read).  The controller also validates the metadata itself before
activating an inactive pool - a dm-thin superblock that reads all zeros
on top of written metadata must not pass (a brand-new pool whose
metadata LV is entirely zero is legitimately unformatted and does), and
a full `thin_check` over a read-only copy of the pool's `_tmeta`
extents must pass - because a *torn* superblock carries no
needs-check flag at all; damage found that way surfaces as reason
`ThinPoolMetadataUnreadable` with the same event pattern and the same
procedure as below.  That is deliberate: activating a damaged pool
through the driver's fast, validation-skipping LVM configuration
silently re-initialised its metadata — the volume came back empty
while its data was still on disk (issue #165).  The pool stays down,
per volume, until the flag is cleared.

Check and repair it with LVM's thin tools:

```sh
# the pool's metadata LV stays readable while the pool is inactive
lvs -a -o lv_name,lv_attr <vg> | grep _tmeta

thin_dump  /dev/<vg>/<pool>_tmeta > /root/backup.dump   # back up first
thin_check /dev/<vg>/<pool>_tmeta                       # read-only check
thin_repair /dev/<vg>/<pool>_tmeta    # only if thin_check says repairable
thin_check --clear-needs-check-flag /dev/<vg>/<pool>_tmeta
```

Once `thin_check` returns 0 and needs-check is gone, the controller's
next retry activates the pool again — no restart of anything needed.

Tool availability, honestly: the **driver image** ships `thin_check`,
`thin_dump` and `thin_repair` next to `lvm` (under `/usr/sbin`), so
running them from that image always works:

```sh
podman run --rm --privileged --net host -v /dev:/dev -v /root:/backup \
  <kubusan-driver-image> thin_check /dev/<vg>/<pool>_tmeta
```

On the host it depends on the distro and packaging — Fedora/RHEL cloud
images ship the standalone tools, minimal images may not, and note
that distro LVM is commonly built `--with-thin=internal` (LVM itself
uses a built-in implementation; the standalone binaries are a separate
package).  Verify with `command -v thin_check` before planning around
them.

Limits you must know:

- `thin_repair` saves what it can parse; mappings it cannot
  reconstruct are **dropped**.  Expect data loss bounded to the
  unparseable range — far less than the blank re-initialisation this
  gate prevents, but not loss-free.  Keep the `thin_dump` backup
  before running it.
- `vgcfgrestore` restores LVM's *text* metadata (VG/LV structure) — it
  does **not** restore thin-pool mappings.  Against lost mappings it
  alone is no help.
- If `thin_check` reports unrepairable damage, restore the volume from
  backup; do not force activation.

## Troubleshooting the operand reconciler

When scripting against Subscriptions with `oc patch`, spell the
resource as `subscription.operators.coreos.com`: on clusters with ACM
installed, a bare `subscription` resolves to the ACM kind and the
patch silently targets the wrong object.


The reconciler runs inside the `cluster-controller-manager` Deployment
under the logger name `operand-reconciler`:

```console
kubectl -n kubusan-system logs deploy/cluster-controller-manager | grep operand-reconciler
```

| Log line | Meaning / action |
|---|---|
| `created operand` | Object was missing and is now operator-owned (`kubusan.io/managed=true`) — normal on fresh installs and after deletions |
| `operand exists without the kubusan.io/managed marker; leaving it to its installer (kustomize or manual apply) — delete it to have the operator adopt it` | The adoption matrix at work: an object of that name predates the operator (a kustomize install, or someone applied `deploy/operator/extras/` by hand). Nothing is broken — the operator will never touch it. Delete it if you *want* operator ownership (recreated, marked, within one pass) |
| `external-snapshotter CRDs are not installed yet; deferring the VolumeSnapshotClass (retried next pass)` | Harmless while the cluster has no snapshot CRDs; install them (docs/1) and the class appears within 60 s |
| `added privileged PSA labels` / `created the operator-owned node SCC (membership rides the RBAC `use` grants)` / `converged the node SCC (policy fields toward the embedded manifest; legacy user grants retired)` | The namespace/SCC bootstrap ran — expected on fresh clusters; a repeated `converged` line means something edits the SCC between passes (the `retiredUserGrants` field counts legacy users-list entries the operator cleaned up; policy fields drift on a marked SCC in place) |
| `ensuring namespace "…" PSA labels: namespace "…" did not accept label …: a cluster policy must be vetoing Pod security labels` | The label patch succeeded (or was silently stripped) but the labels do not stick — a cluster-policy webhook or default is overriding namespace Pod-security settings. The pass aborts before any privileged operand is created and retries every 10 s; an administrator must allow privileged Pods in this namespace (or exempt the operand pods) per their policy |
| `install namespace is foreign; privileged PSA labels are the administrator's responsibility` (+ Warning event `ForeignInstallNamespace` on the operator Deployment) | The install namespace is a third name — the `KSA-14`-pinned operand RBAC (or the cluster's PSA admission) denies its labels with a 403. A permanent platform verdict, not a fault: the pass continues, every other operand converges, and the node workloads run wherever the namespace's own Pod-security policy admits them. Pre-label the namespace privileged, or pin its name into the operand RBAC (issue #497) |
| `operand pass incomplete, retrying early` | One or more steps failed; the wrapped errors name them. The next pass runs after 10 s — fix the cause and everything converges without a restart |
| `operand drift touches an immutable field; ...` | Manual delete of that operand, see Upgrading |

Symptoms that used to bite fresh OLM installs (seen on the reference
OpenShift test cluster) and what
automates them now: driver pods in `CreateContainerConfigError` or
CrashLoop meant a missing privileged-SCC grant (the operator's own
`kubusan-node` SCC is now *created* before
the DaemonSets, and the node pods' admission of it rides the CSV `use`
rule OLM binds even earlier — issue #556 made that rule the one
membership record;
the operator pod itself needs neither, it is restricted); pods rejected at
admission meant an unlabeled namespace (now patched by the operator
before any privileged workload — if the operator pod itself is rejected,
the cluster's Pod-security default is stricter than namespace labels
can override, see the namespace bullet in "Install from a
subscription"); a missing `VolumeSnapshotClass` is almost
always the snapshot CRDs being absent (the deferral log line).

## Image references

The operand pin lives in exactly one place:
`deploy/kubernetes/kustomization.yaml` renames the bare `kubusan`
image to `ghcr.io/kubusan-csi/kubusan` and pins the tag (`newTag`,
currently `v0.17.1`). `config/operator/kustomization.yaml`
deliberately carries **no** `images:` block — as its file comment
records, an override there "used to rename 'kubusan' and
'quay.io/kubusan-csi/kubusan' to :latest — both entries matched nothing
after the base ran and only invited drift."

The bundle's operand reference is a mandatory generator input:
`hack/generate-bundle.sh` fails without `--image` (or the
`BUNDLE_IMAGE` environment variable); `make bundle` supplies it as the
Makefile's `BUNDLE_IMAGE` default, the operand repo at tag
`v$(BUNDLE_VERSION)`. The
generated CSV therefore shows on the pinned operand tag (currently
`ghcr.io/kubusan-csi/kubusan:v0.25.15`), never on `:latest`.

To cut a release: bump the version string in
`internal/common/config/config.go`, copy it to `newTag` in
`deploy/kubernetes/kustomization.yaml`, and regenerate with
`make bundle BUNDLE_VERSION=<X.Y.Z>` (plus a matching `BUNDLE_IMAGE`
when it differs from the Makefile default) so the CSV version and the
`containerImage` annotation agree. The generator fails if any rendered
image is neither the operand image nor a pinned `sig-storage` sidecar.

## Live check in the mini-lab (2026-11-18)

`install.spec.deployments` + `permissions`/`clusterPermissions` +
`extras/daemonsets.yaml` were extracted from the generated CSV into
plain YAMLs (`kubusan-operator-test` namespace, single-node replicas)
and applied to the k3s mini-lab: **all four workloads came up Ready
and `tests/lab/smoke.sh` printed `SMOKE PASSED`** (provision, mount,
snapshot, clone, block+fs expand) with nothing changed in the specs
except the image (`ghcr.io/kubusan-csi/kubusan:latest` was not pullable
at test time → one-line sed to the lab image `localhost/kubusan:lab`).
The lab was restored afterwards (`tests/lab/deploy.sh`, smoke green).

A full OLM install (`operator-sdk run bundle localhost/kubusan-bundle:v0.13.0`,
bundle image imported into k3s containerd) was started but not
completed within the time budget: operator-sdk v1.42 has no
`--install-olm` anymore (install upstream OLM first, see remaining
task 4), and cleaning up after the manual render consumed the rest
(see gotchas). The bundle image itself built fine (`bundle.Dockerfile`,
~76 kB) and validated from a local registry.

Lab gotchas found while testing (relevant for any driver cutover,
including future OLM installs):

* When the old and new `csi-node-plugin` overlap during a cutover, the
  kubelet can end up with `CSINode.spec.drivers: null` although the
  registrar logged `PluginRegistered:true` — a `kubectl rollout restart
  ds/csi-node-plugin` on the surviving set re-registers cleanly.
* Delete PVCs (and wait for their `Volume`s in the driver namespace to
  finalize) **before** tearing down the driver or deleting its
  namespace: with the controllers gone, `kubusan.io/finalizer`
  owners block namespace deletion, and you cannot restart the missing
  controllers inside a terminating namespace (their leader-election
  Lease cannot be created there either). Recovery used in the lab:
  one-shot driver stack in a *different* namespace with
  `WATCH_NAMESPACE` pinned at the dying namespace (minus
  `--leader-elect`), or — last resort — manual LV teardown plus
  stripping the finalizers, PVC/PV and orphaned dm devices.

## Running operator-scorecard against a live OLM (mini-lab recipe)

Verified 2026-11-22 on the k3s mini-lab VM with operator-sdk v1.42.3:
**all six tests in `bundle/tests/scorecard/config.yaml` pass** against a
real OLM install.

1. Install OLM into the cluster (CRDs must be applied server-side, the
   `clusterserviceversions` CRD exceeds the 256 KB
   `last-applied-configuration` annotation limit):
   `kubectl apply --server-side -f crds.yaml -f olm.yaml` from an
   [OLM release](https://github.com/operator-framework/operator-lifecycle-manager/releases)
   (v0.46.0 at the time of writing).
2. Scorecard installs the CSV itself (in the `--namespace` given), so
   scale down any manifest-deployed driver first and remove leftover
   PVCs/Volumes - two controller sets reconciling the same objects are
   asking for trouble. Scorecard's test pods need a few hundred MB of
   free memory on a single-node lab.
3. Run: `bin/operator-sdk-v1.42.3 scorecard bundle --config
   bundle/tests/scorecard/config.yaml --namespace scorecard-kubusan
   -w 480s`. The bundle is read from the local directory; the test,
   storage and untar images are pulled by the cluster from quay.io.
4. Quirks learned: `olm-spec-descriptors` compares `Descriptor.Path`
   against the **bare** spec field name (not `{.spec.field}`) across
   operator-sdk versions - keep the generator on bare names; and
   `olm-crds-have-resources` merely wants a non-empty `resources` list
   per owned CRD. Both are generated by `hack/generate_bundle.py`.

## Full OLM install from a catalog (verified end-to-end)

Verified 2026-11-22 in the mini-lab (OLM v0.46, single node): a
configMap-served CatalogSource + OperatorGroup + Subscription brought the
CSV to `Succeeded`; applying `deploy/operator/extras/daemonsets.yaml`
into the install namespace then gave a fully functional driver
(`tests/lab/smoke.sh` green). *That last applying step is what the
operand reconciler does by itself today; what is still current is the
catalog serving below — the fallback for disconnected clusters and for
releases newer than the OperatorHub catalog ships.* Quirks found with OLM v0.46:

* `CatalogSource` is `operators.coreos.com/v1alpha1` (not `v1`).
* `sourceType` is lowercase `configmap`, and the configMap uses the
  **legacy** layout, not FBC: three literal camelCase data keys -
  `customResourceDefinitions`, `clusterServiceVersions`, `packages` -
  each holding a YAML **list** of objects (not a `---` document
  stream). `opm render` FBC output does not load; convert with a few
  lines of Python (list-dump `bundle/manifests`, set the CSV's
  `metadata.namespace`; `packages` = `[{packageName, defaultChannel,
  channels: [{name, currentCSV}]}]`).
* A `Failed` CSV (e.g. unschedulable HA replicas on a 1-node VM) needs
  delete-subscription + delete-CSV + re-subscription; scaling the
  OLM-owned Deployments afterwards is reverted by the CSV sync. Keep
  `replicas: 1` in a lab copy of the CSV (upstream ships 2 for HA).
* The install strategy pins the driver image to the release tag (the
  generator rewrites `:latest` in the CSV workloads and the extras
  DaemonSets), so a lab run without registry access patches the image
  to a cluster-local build in the configMap copy as well.

## Upgrade contract (issue #482)

What an OLM upgrade of this operator promises, level **"Seamless
Upgrades"** of the [capability ladder](capability-levels.md):

* **No manual step, ever.** Upgrading from any catalog-reachable
  version to the newest is OLM's replaces chain alone; there is no
  migration job, no CR rewrite, no CLI procedure. If a future release
  ever needs one, that release must NOT ship as a plain upgrade.
* **CR schema evolution rule.** Today there is one version
  (`v1alpha1`) so no conversion exists. Should `v1beta1` arrive, the
  rule is fixed here in advance: `v1alpha1` stays served with a
  conversion webhook, `v1alpha1`-written CRs keep round-tripping
  losslessly, and the upgrade test below runs the
  `v1alpha1`-written-CRs-on-`v1beta1` case before the release cuts.
* **Data path survives.** Volumes stay attached and readable across
  the upgrade; operand rollouts go through the drain handshake (the
  NBD TLS flip in docs/13 is the model for disruptive operand
  changes - those are announced, the storage path itself is not).
* **Proof, not promise.** `tests/olm-upgrade.sh` (repo root of
  `tests/`) installs the previous release through OLM from a catalog
  index, writes data through a provisioned volume, upgrades to the
  committed bundle and verifies checksums and operand images. It
  runs on the lab as part of the release acceptance round; the
  verdict lands in docs/10 like any other test. The CI annotation
  flip `capabilities: Seamless Upgrades` happens in the release PR
  that carries a green run of this test.

## The OperatorHub listing — maintainer history

**Done: the listing is live** (package `kubusan-operator`, channel
`stable`; the hub PR chain landed December 2026). The task list below
is kept as the maintainer record — every item remains the standing
obligation behind the listing (maintainer responsiveness, icon
provenance, upgrade proof), not a to-do.

Estimates assume one maintainer familiar with this doc.  The ordered
end-to-end procedure (history purge → visibility flip → Quay → PRs)
is in [6-public-migration.md](6-public-migration.md).

1. **Maintainer contact** — settled: `kubusan-csi@kubusan.io` is the
   address in `hack/generate_bundle.py` (CSV maintainers/support).
   Answer CI/merge requests on it promptly; unanswered maintainers get
   OperatorHub PRs closed.
2. **Icon** — settled: "Kubu", the hippo whose body is a SAN storage
   array, is original project artwork: hand-drawn vector geometry in
   `img/kubu.svg` (Apache-2.0, copyright the KubuSAN CSI Community —
   no third-party or traced material; an early reference image was
   fully replaced).  `img/kubu-icon.png` is the 512x512 transparent render
   embedded base64 by `make_icon_bytes()`; regenerate it with the
   cairosvg command in the SVG header comment after design changes.
3. **community-operators PR** — the procedure canon is
   [docs/6-public-migration.md](6-public-migration.md) Step 4
   (`operators/kubusan-operator/<version>/`; `replaces`/`skipRange` empty
   and `supersedes` omitted for the first version; `containerImage`
   set to the Quay **bundle** image; plus the `ci.yaml`
   `reviewers` list per docs/6).
   Nothing is left to prepare here: the scorecard config already
   ships at `bundle/tests/scorecard/config.yaml` (6/6 green locally;
   test image pinned by digest, operator-sdk v1.42.3 =
   `sha256:2370b520...`). Remaining effort is the PRs themselves —
   the community pipeline also runs operator-scorecard, so budget
   ~1–2 d for debugging.
4. **Catalog/FBC plumbing** — no longer needed for *testing* (the
   configMap catalog above covers the single-bundle case end-to-end);
   only optional for CI polish: host an FBC image with `opm` so CI can
   serve a `CatalogSource` from an image instead of a configMap
   (~2–4 h). `opm` is in operator-registry releases (v1.74.0 used
   here); `opm render bundle` accepts the local `bundle/` directory.
5. **Privileged workloads** — node agents need
   `privileged: true`, `hostPID: true` and bidirectional mount
   propagation. Community Operators accepts storage drivers with
   privileged node agents (with rationale in the CSV description, see
   e.g. other CSI drivers), Red Hat *certification* likely will not →
   plan for the community directory, not certified. Document the
   rationale even more prominently (0.5 d).
6. **Upgrading from plain kustomize installs** — recipe now defined by
   the adoption matrix: Volumes/Snapshots CRs and the shared VG are
   untouched; unmarked objects stay with the kustomize install until an
   admin deletes them to hand them over (docs/5 "Upgrading"). Verify
   on a lab cluster that OLM adopts the owned CRDs when they carry no
   owner references (~0.5 d incl. lab test).
7. **Multi-arch bundle** — the published operand image is amd64-only
   today (`make container-multiarch` builds multi-arch locally, but no
   pipeline publishes it); the bundle image is content-addressed YAML
   in `scratch`, so build it with
   `--platform=linux/amd64,linux/arm64,...` (or `--all-platforms`) when
   publishing to ghcr so the index entry has no arch skew (~1 h).
8. **CSIDriver/StorageClass UX** — done in this beta line for
   everything the operator can own (CSIDriver, VolumeSnapshotClass,
   view role, SCC grants, PSA labels: operand reconciler).
   StorageClasses remain manual by design (site choices).
9. **CI job** — `make bundle && git diff --exit-code` (drift guard) +
   `make bundle-validate` in the existing workflow set (~1 h; note:
   generator needs python3+PyYAML and kubectl).
10. **Deprecation watch** — the `operatorhub` validator warns it is
    deprecated in favor of `operatorhub/v2` +
    `standardcapabilities/standardcategories`; switch when the
    community CI does.

## Gotchas

* `operator-sdk bundle validate` can validate the `bundle/` directory
  (that is what `make bundle-validate` does — no container tooling
  needed). To validate an *image*, it must be pullable: a
  `localhost:5000` registry container plus an insecure-registries
  drop-in works offline:
  `sudo podman run -d -p 127.0.0.1:5000:5000 registry:2` + push +
  `operator-sdk bundle validate localhost:5000/kubusan-bundle:vX.Y.Z
  --image-builder podman`.
* Rootless podman in a container may fail on `newuidmap` ("Operation
  not permitted"); run `sudo podman ...` there.
* The generator fails loudly on unknown kinds/images in the render —
  that is the drift alarm when `deploy/kubernetes` grows; teach
  `hack/generate_bundle.py` the new object on purpose then.
* KubuSAN node agents require kernel ≥ 5.14 and the
  external-snapshotter CRDs on the cluster regardless of install
  method; the lock daemons (`lvmlockd` + `sanlock`) need nothing on
  the hosts because the `kubusan-lockd` DaemonSet ships them (see
  `docs/1-getting-started.md`).  The DaemonSets in
  `deploy/operator/extras/daemonsets.yaml` already contain it.  The
  CSV's `minKubeVersion`
  is 1.31 (sidecar/CSI feature baseline).
* Uninstalling under running workloads wedges the **nodes**, not just
  the CRs (issue #347, observed live with two KubeVirt VMIs still
  running on KubuSAN volumes when the CRDs vanished).  Recognize the
  wall by these symptoms:
  - The kernel devices stay live on the nodes — dm-thin mapper and
    NBD clients — while no driver exists anymore to unmount or detach
    them; VMI Pods wedge in `Terminating` because the kubelet retries
    `NodeUnpublishVolume` against the missing driver forever.
  - PVs with `reclaimPolicy: Delete` wedge in `Terminating` too —
    `DeleteVolume` has no endpoint to answer them.
  - `dmsetup ls` / `lsblk` on the nodes show active KubuSAN mappers
    with no owning driver; the `kubusan-lockd` DaemonSet is gone, so
    the lock daemons that guarded those activations are gone as well.
  - Wiping (or re-provisioning) the underlying LUN while those mappers
    are active is exactly the stale-dm/D-state trap this document's
    lab lore describes: I/O hangs uninterruptibly in D, processes
    cannot be killed, and recovery costs a **node reboot**.
  The `kubusan.io/uninstall-guard` finalizer on `KubuSanStorage` keeps
  the documented CR-deletion path from ever reaching this state —
  it holds the CR until step 1 above is done.  Only the brachial
  order (CRDs deleted first, or the CRD of a still-attached Volume
  removed out of hand) bypasses it, because CRD deletion strips every
  finalizer unconditionally.  From the wedge there is no clean way
  back: bring the whole driver back so the finalizers can run their
  orderly teardown; for already-stale mapper and D-state victims,
  reboot the node (the LVM data on the LUN survives — it is the
  in-flight I/O that is lost), then finish the uninstall from step 1.
