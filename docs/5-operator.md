# KubuSAN operator (OLM / OperatorHub)

Status: **installable** — a subscription-only install converges to a
fully working driver with no manual object application (validated
end-to-end on a 3-node OCP 4.22 cluster). The OperatorHub listing is
the remaining step; until it is live you subscribe through your own
catalog (see "Install from a subscription" below). The remaining
OperatorHub-PR tasks are listed at the bottom for maintainers.

Component versions: bundle package `kubusan-csi`,
channel `stable`, CSV `kubusan-operator.v0.17.1`; operand image
`ghcr.io/kubusan-csi/kubusan:v0.17.1`; CSV `minKubeVersion` 1.31.
The operand automation described here (the operand reconciler) landed
with PRs #140/#141.  Releases are fixed-version: every release
publishes its own bundle image tag
(`quay.io/kubusan-csi/kubusan-operator-bundle:vX.Y.Z`) built from the
release tag; the rolling `v0.17.0-beta` tag of the pre-release line is
history.

## What exists

| Path | What |
|---|---|
| `bundle/manifests/` | Generated CSV `kubusan-operator.v0.17.1` + the 4 owned CRDs. Never hand-edit. |
| `bundle/metadata/annotations.yaml` | Generated package/channel metadata (`kubusan-csi`, channel `stable`). |
| `bundle.Dockerfile` | Bundle image (`scratch` + `manifests/` + `metadata/` + `operators.operatorframework.io.bundle.*` labels). |
| `config/operator/kustomization.yaml` | Rendering input: renders the `deploy/kubernetes` base unchanged; the image pin lives in the base and the bundle's operand ref comes via `--image`/`BUNDLE_IMAGE` (see Image references). |
| `hack/generate-bundle.sh`, `hack/generate_bundle.py` | The generator (needs `kubectl`'s kustomize and `python3` + PyYAML). |
| `internal/operator/operands/` | Operand reconciler + the manifests it embeds (`manifests.yaml`, generated; see "What the operator creates for you"). |
| `deploy/operator/extras/` | The same object set as plain YAML — reference and uninstall aid; the operator applies it itself, admins apply nothing (see its README). |
| Makefile | `bundle`, `bundle-build`, `bundle-validate`, `operator-sdk` targets. |

Regenerate after any change to `deploy/kubernetes/**`, and commit the
result:

```console
$ make bundle             # or: hack/generate-bundle.sh --version X.Y.Z --image ghcr.io/kubusan-csi/kubusan:v0.17.1
$ make bundle-validate    # downloads operator-sdk to bin/, runs the OperatorHub validator
$ make bundle-build       # podman build -t localhost/kubusan-bundle:vX.Y.Z -f bundle.Dockerfile .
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
* `deploymentStrategy: deployment`; install modes **OwnNamespace +
  SingleNamespace** only (MultiNamespace and AllNamespaces false). An
  AllNamespaces install would make OLM widen the CSV's namespaced
  `permissions` — the operand bootstrap's node-DaemonSet Role among
  them — to cluster-wide grants, undoing the least-privilege scoping;
  the driver is a per-namespace install anyway (one OperatorGroup,
  one target namespace).
* Owned CRDs: `Volume`, `Snapshot`, `ThinPoolLv`, `NBDExport`
  (group `kubusan.io`, v1alpha1), with `alm-examples` and
  short descriptions for the OperatorHub CRD table.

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
| `VolumeSnapshotClass` `kubusan.io` | cluster | created only while the external-snapshotter CRDs exist; otherwise deferred with a log line and retried — it appears within one pass (≤ 60 s) after the CRDs arrive |
| ClusterRole `aggregate-kubusan-view` | cluster | aggregated `view`-aggregator storage view role |
| PriorityClass `kubusan-node-critical` | cluster | the node workloads' pod templates reference it and kubelet/cluster-autoscaler take it seriously: below the 1e9 user ceiling, above every default workload class (system-node-critical is reserved for kube-system, so it cannot be used). Applied **before** the DaemonSets — pods referencing a missing class are rejected |
| privileged **PSA labels** on the install namespace | namespace | merge-patched, labels only; an administrator's additional labels survive |
| privileged **SCC grants** (OpenShift only) | cluster | the two **node** service accounts (`node-controller-manager`, `csi-node-plugin`) are added to the `privileged` SCC's users — the same change `oc adm policy add-scc-to-user privileged -z <sa>` makes, so the principals show up where admins expect them. The two CSV service accounts are deliberately *not* granted: their pods are restricted and must be admitted by restricted-v2 |

The semantics:

* **Level-triggered, not one-shot.** The pass runs at startup, then
  every 60 s, and 10 s after a failed pass. A deleted operand, a
  late-installed snapshot CRD, or a manual repair converges without
  restarting anything.
* **Order is deliberate** (acceptance-run lessons from the reference
  OpenShift test cluster): PSA labels → SCC
  grants → PriorityClass → ClusterRole → CSIDriver → **DaemonSets** →
  VolumeSnapshotClass. SCC admission is checked at pod creation, so a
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
| present, unmarked | kustomize install, or a manual `kubectl apply` of `deploy/operator/extras/` | left untouched — the installer stays owner; the operator only fills what is missing. Delete the object to hand it over (it is recreated, marked, within one pass) |

The CSV's own pods — the operator and the CSI controller plugin — carry
no privileged container, no host PID namespace and no hostPath
(`internal/operator/csvpolicy/csvpolicy_test.go` pins this against the
generated bundle), so they **pass restricted admission in an unlabeled
namespace**. That is the precondition of the self-service install: the
operator starts in a plain namespace, patches its privileged PSA labels
as the first step of every reconcile pass, and only then creates the
privileged node workloads (the ordering itself is enforced — see the
next section). The two node service accounts reach the privileged SCC
through the RBAC `use` rule (`kubusan-privileged-scc` in
`deploy/kubernetes/rbac/operand_bootstrap.yaml`) that flows into the CSV
clusterPermissions and that OLM binds *before* it creates the
workloads; the reconciler's explicit SCC-users grant is the belt. The
operator's own service accounts are deliberately **not** granted `use`:
SCC admission picks the most privileged SCC a service account can use,
so even an unused grant would silently re-privilege the operator pod;
instead the operand-bootstrap rules carry `escalate` for the named
`privileged` SCC, which is what lets a restricted operator keep
granting it.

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

## Install from a subscription

This is the intended OLM flow (identical to
[README quick start A](../README.md#quick-start-a-install-with-the-operator-openshift--olm));
nothing else is applied by hand. It works on OpenShift (built-in OLM)
and on vanilla Kubernetes with OLM installed. The install is **per
namespace**: the OperatorGroup's single target namespace is where the
operator, the node DaemonSets and the `WATCH_NAMESPACE`-scoped
workloads live (install modes OwnNamespace/SingleNamespace only — see
"How it works" for why AllNamespaces would contradict the RBAC).

**Prerequisite 1 — a catalog that serves the package `kubusan-csi`.**
The operator is **not yet listed on OperatorHub** (remaining steps at
the bottom); `source`/`sourceNamespace` in the Subscription must point
at a catalog you serve yourself until it is. Six numbered steps, each
copy-pasteable in order; paste the value a step prints into the
placeholder the next step uses. Work them on a machine with `kubectl`
(or `oc`) logged in to the target cluster and a container tool
(`podman` below — substitute `docker` where it reads `podman`).

> **The namespace trap, stated once:** create the `CatalogSource`
> **in the `openshift-marketplace` namespace**. OLM resolves a
> catalog only from there or from the Subscription's own namespace; a
> catalog anywhere else reads READY while every Subscription against it
> reports `targeted catalogsource … missing` (verified on OpenShift
> 2026-12-03).

1. **Install `opm`** (one-off; needs no cluster access and no root).
   Pin the same version as the index base image in step 4:

   ```console
   $ mkdir -p ~/bin
   $ curl -sL -o ~/bin/opm \
       https://github.com/operator-framework/operator-registry/releases/download/v1.74.0/linux-amd64-opm
   $ chmod +x ~/bin/opm
   $ opm version   # reports v1.74.0
   ```

   Many distributions add `~/bin` to `PATH` automatically once the
   directory exists; if `opm version` says "command not found", export
   the path for this shell (only steps 1–4 use `opm`):

   ```console
   $ export PATH="$HOME/bin:$PATH"
   ```

   (Prefer a system-wide install? Use `/usr/local/bin/opm` and skip
   the export — that needs root.)

2. **Resolve the public bundle to its digest.** The catalog should pin
   the digest, not the mutable tag:

   ```console
   $ podman pull quay.io/kubusan-csi/kubusan-operator-bundle:v0.17.1
   $ podman inspect quay.io/kubusan-csi/kubusan-operator-bundle:v0.17.1 --format '{{.RepoDigests}}'
   # → quay.io/kubusan-csi/kubusan-operator-bundle@sha256:…  — use the sha256 value:
   $ BUNDLE=quay.io/kubusan-csi/kubusan-operator-bundle@sha256:<paste-the-sha256>
   ```

   (Without podman: the `curl -sI` manifest GET in
   [docs/6-public-migration.md](6-public-migration.md) "Anti-stale
   gate" returns the digest in the `docker-content-digest` header.)

3. **Choose a pull registry the cluster can reach, and make it
   pullable by the marketplace.** Any registry you may push to works —
   log in once (`podman login <registry>`) and set `REGISTRY` to
   `registry.example.org/kubusan-catalog`. To use the cluster's own
   internal OpenShift registry instead, query everything you need:

   ```console
   $ oc get route default-route -n openshift-image-registry -o jsonpath='{.spec.host}'
   ```

   If that prints nothing, an administrator enables the route once:

   ```console
   $ oc patch configs.imageregistry.operator.cluster --type merge -p '{"spec":{"defaultRoute":true}}'
   $ oc get route default-route -n openshift-image-registry -o jsonpath='{.spec.host}'   # re-run until non-empty
   ```

   Then finish the internal-registry setup:

   ```console
   $ oc new-project kubusan-catalog 2>/dev/null || true    # the project owns the pushed image
   $ oc registry login                                      # podman/docker credentials for the internal registry
   $ export REGISTRY=$(oc get route default-route -n openshift-image-registry -o jsonpath='{.spec.host}')/kubusan-catalog
   $ oc policy add-role-to-group system:image-puller system:serviceaccounts:openshift-marketplace -n kubusan-catalog
   ```

   The last command is what lets the catalog's own pods (running as
   service accounts of `openshift-marketplace`) pull the index from a
   project they do not own. The subject is the **colon**-separated
   virtual group `system:serviceaccounts:<namespace>` — the same form
   the platform's own auto-managed puller bindings use. The command
   prints `Warning: Group '…' not found` for virtual groups because
   no Group object exists behind the name; the warning is expected
   and the binding works (verified on OpenShift 4.22, 2026-12-07:
   the resulting RoleBinding subject reads
   `Group system:serviceaccounts:openshift-marketplace`). A dot
   instead of the colon binds a subject that never matches, and the
   later index pull fails as *unauthorized*. Note that the node
   running those pods must also reach `quay.io`: the index
   *references* the bundle, it does not embed it — OLM unpacks the
   bundle at resolve time.

   **Push-credential traps** (seen live 2026-12-07): `oc registry
   login` writes the *current* `oc` login token into the *current
   user's* container auth file, scoped to the route host — and
   `podman push` must run with that same tool and user. A
   `podman push` failing with `authentication required` during the
   blob copy means one of the credential paths broke:

   * the token expired → `oc login` again, then `oc registry login`
     again, immediately before pushing;
   * build/push ran as another user (rootful `sudo podman` reads the
     *root* auth store, which `oc registry login` never writes) →
     give that store credentials directly, without leaving the token
     in shell history:

     ```console
     $ oc whoami -t | sudo podman login "${REGISTRY%%/*}" \
         --username "$(oc whoami)" --password-stdin
     ```

     (`${REGISTRY%%/*}` trims the project path off the route host.)

   Check what any of these stores currently holds with
   `podman login --get-login <route-host>` (prints the logged-in
   user, errors when unset).

4. **Build the index image and push it** (steps 1–4 need no further
   cluster access):

   ```console
   $ opm index add --bundles "${BUNDLE}" --generate          # writes index.Dockerfile
   $ sed -i 's|^FROM .*|FROM quay.io/operator-framework/opm:v1.74.0|' index.Dockerfile   # pin the base
   $ podman build -t "${REGISTRY}/kubusan-catalog-index:v0.17.1" -f index.Dockerfile .
   $ podman push "${REGISTRY}/kubusan-catalog-index:v0.17.1"
   ```

5. **Serve it as a CatalogSource** (in `openshift-marketplace` — see
   the trap above):

   ```console
   $ kubectl apply -f - <<EOF
   apiVersion: operators.coreos.com/v1alpha1
   kind: CatalogSource
   metadata:
     name: kubusan-catalog
     namespace: openshift-marketplace
   spec:
     displayName: KubuSAN (beta)
     publisher: kubusan-csi
     sourceType: grpc
     image: ${REGISTRY}/kubusan-catalog-index:v0.17.1
   EOF
   ```

6. **Verify the catalog resolves before subscribing:**

   ```console
   $ kubectl -n openshift-marketplace wait catalogsource/kubusan-catalog \
       --for=jsonpath='{.status.connectionState.lastObservedState}'=READY --timeout=180s
   catalogsource.operators.coreos.com/kubusan-catalog condition met
   $ kubectl get packagemanifest kubusan-csi -n openshift-marketplace -o jsonpath='{.status.defaultChannel}'
   stable
   ```

   If the wait times out, the CatalogSource's own image failed to
   pull: `kubectl -n openshift-marketplace describe catalogsource
   kubusan-catalog` names the event — on an internal-registry setup
   the usual suspect is the missing `system:image-puller` grant from
   step 3.

Then point the Subscription below at `source: kubusan-catalog`,
`sourceNamespace: openshift-marketplace`. Once the OperatorHub listing
is live, use `source: redhat-operators` /
`sourceNamespace: openshift-marketplace` instead. (A configMap-served
CatalogSource without any image push also works — the layout quirks it
needs are recorded under "Full OLM install from a catalog" below; the
image-based index above is the preferred path on OpenShift.)

**Prerequisite 2 — the target namespace exists. That is all.** Create
it any way you like (`oc new-project kubusan-system`, `kubectl create
namespace kubusan-system`, or the plain object below) — **no labels are
needed on it**. The operator's own pods pass restricted admission, and
its first reconcile pass patches the privileged PSA labels onto the
namespace *before* it creates any privileged workload (SCC grants next,
then the DaemonSets; an operand pass that cannot get the labels applied
aborts early with a log line rather than creating doomed pods):

```yaml
apiVersion: v1
kind: Namespace
metadata:
  name: kubusan-system
```

The only cluster where the namespace needs an administrator's hand is
one whose Pod-security policy enforces baseline/restricted by default
even on unlabeled namespaces — such a policy rejects the operator's own
pod before it could label anything, and it is right to do so; label the
namespace privileged (or use your policy's exception mechanism) and the
install proceeds normally. The operator keeps the labels converged
level-triggered afterwards (covering label loss and reinstalls).

Then OperatorGroup + Subscription — after the operator pod is up, it
does everything else by itself (see "What the operator creates for
you"):

```yaml
apiVersion: operators.coreos.com/v1
kind: OperatorGroup
metadata:
  name: kubusan-operator-group
  namespace: kubusan-system
spec:
  targetNamespaces:
    - kubusan-system
---
apiVersion: operators.coreos.com/v1alpha1
kind: Subscription
metadata:
  name: kubusan-csi
  namespace: kubusan-system
spec:
  channel: stable
  name: kubusan-csi
  source: kubusan-catalog               # name of your CatalogSource; redhat-operators once listed
  sourceNamespace: openshift-marketplace  # OLM resolves catalogs here
  startingCSV: kubusan-operator.v0.17.1
  installPlanApproval: Automatic
```

Verify (all of it should hold within about a minute of the CSV
reporting `Succeeded`):

```console
$ kubectl -n kubusan-system get csv          # kubusan-operator.v0.17.1  Succeeded
$ kubectl -n kubusan-system get pods         # operator Deployments + all node DaemonSets Ready
$ kubectl -n kubusan-system get ds -l kubusan.io/managed=true
$ kubectl get csidriver kubusan.io -o jsonpath='{.metadata.labels.kubusan\.io/managed}'
true
$ kubectl get clusterrole aggregate-kubusan-view -o jsonpath='{.metadata.labels.kubusan\.io/managed}'
true
$ kubectl get volumesnapshotclass kubusan.io # present once the external-snapshotter CRDs exist
$ kubectl get scc privileged -o jsonpath='{.users}' | tr ',' '\n' | grep kubusan
system:serviceaccount:kubusan-system:node-controller-manager
system:serviceaccount:kubusan-system:csi-node-plugin
```

(The last command is OpenShift-only; clusters upgraded from a bundle
older than the self-service install may still list the two CSV service
accounts in the SCC users — stale grants from the privileged operator
pods of that release, harmless to keep, safe for an administrator to
remove.) What the driver still needs from
the administrator — the shared volume group and the LUNs behind it —
is in [docs/1-getting-started.md](1-getting-started.md).

## Upgrading

* **Operator upgrades** follow ordinary OLM semantics (channel bump or
  an explicit `startingCSV`). After the CSV flips, every marked operand
  moves toward the new embedded spec within one pass (≤ 60 s).
  Admin-added labels and annotations survive; specs do not — put real
  workload changes into a GitOps overlay over `deploy/kubernetes` (and
  the release's bundle), not into live edits the operator will
  overwrite.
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
  pass (60 s apart, paused while more than one lock pod is
  unavailable), so an image bump converges the whole fleet without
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
   down).

   ```console
   $ kubectl -n kubusan-system get volumes,snapshots,thinpoollvs   # must end up empty
   ```

2. **Subscription and CSV away.** OLM owns the two controller
   Deployments and everything its `permissions`/`clusterPermissions`
   derived (ServiceAccounts, Roles, ClusterRoles, bindings) and
   removes them with the CSV:

   ```console
   $ kubectl -n kubusan-system delete subscription.operators.coreos.com kubusan-csi
   $ kubectl -n kubusan-system get csv                    # delete it by name if the cascade left it
   ```

   The operand reconciler dies with the operator pod — from here on,
   everything that runs stays running.

3. **Operand DaemonSets away, by label.** Everything the reconciler
   created carries the marker `kubusan.io/managed=true`:

   ```console
   $ kubectl -n kubusan-system delete daemonsets -l kubusan.io/managed=true
   ```

   This includes `kubusan-lockd`, whose containers are the node's
   `sanlock`/`lvmlockd`: the lock daemons go down with it,
   which is fine when the VG is no longer in use here and is a
   coordination point with your storage administration when other
   hosts still share the VG. A kustomize install has no marked
   objects — delete its DaemonSets from `deploy/kubernetes` (or the
   `daemonsets.yaml` copy in `deploy/operator/extras/`).

4. **Revoke the privileged SCC grants** (OpenShift). The reconciler
   added the two node service accounts to the `privileged` SCC's user
   list; take them out again and verify:

   ```console
   $ oc adm policy remove-scc-from-user privileged -z node-controller-manager -n kubusan-system
   $ oc adm policy remove-scc-from-user privileged -z csi-node-plugin -n kubusan-system
   $ kubectl get scc privileged -o jsonpath='{.users}' | tr ',' '\n' | grep kubusan   # must print nothing
   ```

   The belt half — the `use` rule on the ClusterRole
   `kubusan-privileged-scc` — left with the CSV in step 2 (kustomize
   users: it is part of `deploy/kubernetes/rbac/`).

5. **Cluster-scoped operands, then the CRDs — CRDs last.**

   ```console
   $ kubectl delete volumesnapshotclass kubusan.io
   $ kubectl delete csidriver kubusan.io
   $ kubectl delete priorityclass kubusan-node-critical
   $ kubectl delete clusterrole aggregate-kubusan-view
   $ kubectl delete crd volumes.kubusan.io snapshots.kubusan.io \
       thinpoollvs.kubusan.io nbdexports.kubusan.io
   ```

   Deleting a CRD deletes every remaining CR of that kind
   immediately — that is the point of doing it last: until this
   moment the finalizers still had their controllers. The same
   objects ship as plain YAML in `deploy/operator/extras/` for a
   one-shot `kubectl delete -f` of steps 3 and 5 (README there).

Finally the namespace (`kubectl delete namespace kubusan-system`) if
it holds nothing else; if it hangs on `kubusan.io/finalizer`, step 1
was incomplete — the gotchas section below names the recovery.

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
$ kubectl -n kubusan-system logs deploy/cluster-controller-manager | grep operand-reconciler
```

| Log line | Meaning / action |
|---|---|
| `created operand` | Object was missing and is now operator-owned (`kubusan.io/managed=true`) — normal on fresh installs and after deletions |
| `operand exists without the kubusan.io/managed marker; leaving it to its installer (kustomize or manual apply) — delete it to have the operator adopt it` | The adoption matrix at work: an object of that name predates the operator (a kustomize install, or someone applied `deploy/operator/extras/` by hand). Nothing is broken — the operator will never touch it. Delete it if you *want* operator ownership (recreated, marked, within one pass) |
| `external-snapshotter CRDs are not installed yet; deferring the VolumeSnapshotClass (retried next pass)` | Harmless while the cluster has no snapshot CRDs; install them (docs/1) and the class appears within 60 s |
| `added privileged PSA labels` / `granted the privileged SCC to the driver service accounts` | The namespace/SCC bootstrap ran — expected on fresh clusters; a `granted` line reappearing means something removed the grants |
| `ensuring namespace "…" PSA labels: namespace "…" did not accept label …: a cluster policy must be vetoing Pod security labels` | The label patch succeeded (or was silently stripped) but the labels do not stick — a cluster-policy webhook or default is overriding namespace Pod-security settings. The pass aborts before any privileged operand is created and retries every 10 s; an administrator must allow privileged Pods in this namespace (or exempt the operand pods) per their policy |
| `operand pass incomplete, retrying early` | One or more steps failed; the wrapped errors name them. The next pass runs after 10 s — fix the cause and everything converges without a restart |
| `operand drift touches an immutable field; ...` | Manual delete of that operand, see Upgrading |

Symptoms that used to bite fresh OLM installs (seen on the reference
OpenShift test cluster) and what
automates them now: driver pods in `CreateContainerConfigError` or
CrashLoop meant a missing privileged-SCC grant (now granted *before*
the DaemonSets, with the CSV `use` rule covering the node pods — the
operator pod itself needs neither, it is restricted); pods rejected at
admission meant an unlabeled namespace (now patched by the operator
before any privileged workload — if the operator pod itself is rejected,
the cluster's Pod-security default is stricter than namespace labels
can override, see Prerequisite 2); a missing `VolumeSnapshotClass` is almost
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
`ghcr.io/kubusan-csi/kubusan:v0.17.1`), never on `:latest`.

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
catalog serving below — it is the "manual bundle loading" path while
the OperatorHub listing is pending.* Quirks found with OLM v0.46:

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

## Remaining until an OperatorHub PR

Estimates assume one maintainer familiar with this doc.  The ordered
end-to-end procedure (history purge → visibility flip → Quay → PRs)
is in [6-public-migration.md](6-public-migration.md).

1. **Maintainer contact** — settled: `kubusan-csi@kubusan.io` is the
   address in `hack/generate_bundle.py` (CSV maintainers/support).
   Answer CI/merge requests on it promptly; unanswered maintainers get
   OperatorHub PRs closed.
2. **Icon** — settled: "Kubu", the hippo whose body is a SAN storage
   array, is original project artwork: hand-drawn vector geometry in
   `hack/kubu.svg` (Apache-2.0, copyright the KubuSAN CSI Community —
   no third-party or traced material; an early reference image was
   fully replaced).  `hack/icon.png` is the 512x512 transparent render
   embedded base64 by `make_icon_bytes()`; regenerate it with the
   cairosvg command in the SVG header comment after design changes.
3. **community-operators PR** — the procedure canon is
   [docs/6-public-migration.md](6-public-migration.md) Step 4
   (`operators/kubusan-csi/<version>/`; `replaces`/`skipRange` empty
   and `supersedes` omitted for the first version; `containerImage`
   set to the Quay **bundle** image; plus an `OWNERS_ALIASES` PR).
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
