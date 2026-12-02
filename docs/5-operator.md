# KubuSAN operator bundle (OperatorHub / OLM)

Status: **foundation** — an offline-validated, static-operand operator
bundle exists; what is still missing for an OperatorHub pull request is
listed at the bottom. Written for maintainers; user-facing install docs
will live next to the catalog once published.

## What exists

| Path | What |
|---|---|
| `bundle/manifests/` | Generated CSV `kubusan-operator.vX.Y.Z` + the 4 owned CRDs. Never hand-edit. |
| `bundle/metadata/annotations.yaml` | Generated package/channel metadata (`kubusan-csi`, channel `stable`). |
| `bundle.Dockerfile` | Bundle image (`scratch` + `manifests/` + `metadata/` + `operators.operatorframework.io.bundle.*` labels). |
| `config/operator/kustomization.yaml` | Rendering input: `deploy/kubernetes` with the image ref pinned for the bundle. |
| `hack/generate-bundle.sh`, `hack/generate_bundle.py` | The generator (needs `kubectl`'s kustomize and `python3` + PyYAML). |
| `internal/operator/operands/` | Operand reconciler + the manifests it embeds (`manifests.yaml`, generated; see "Things the CSV deliberately does not contain"). |
| `deploy/operator/extras/` | The same object set as plain YAML — reference and uninstall aid; since 0.18 the operator applies it itself, admins apply nothing (see its README). |
| Makefile | `bundle`, `bundle-build`, `bundle-validate`, `operator-sdk` targets. |

Regenerate after any change to `deploy/kubernetes/**`, and commit the
result:

```console
$ make bundle             # or: hack/generate-bundle.sh --version 0.13.0
$ make bundle-validate    # downloads operator-sdk to bin/, runs the OperatorHub validator
$ make bundle-build       # podman build -t localhost/kubusan-bundle:v0.13.0 -f bundle.Dockerfile .
```

`createdAt` in the CSV defaults to the git committer date, so
re-generation is deterministic (override with `BUNDLE_CREATED_AT`).

## How it works (static operand style)

KubuSAN has no operand CR: the driver works exactly as with plain
`kubectl apply -k deploy/kubernetes`. The bundle therefore only
re-packages the existing workloads; no operator reconcile loop was
written and none is needed:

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
* `deploymentStrategy: deployment`; install modes OwnNamespace +
  SingleNamespace + AllNamespaces (MultiNamespace false).
* Owned CRDs: `Volume`, `Snapshot`, `ThinPoolLv`, `NBDExport`
  (group `kubusan.io`, v1alpha1), with `alm-examples` and
  short descriptions for the OperatorHub CRD table.

### Things the CSV deliberately does *not* contain — the operand reconciler does

OLM cannot create these from a bundle, so since 0.18 the **operator
itself** does: the operand reconciler
(`internal/operator/operands`) runs inside `cluster-controller-manager`,
applies the manifest set embedded at build time
(`internal/operator/operands/manifests.yaml`, generated from the same
`deploy/kubernetes` render by `hack/generate-operands.sh`; the CI `bundle`
job fails on drift) and re-runs at startup, then every 60 s (10 s after a
failed pass — level-triggered, converges without restarts):

* **The two node DaemonSets** (`csi-node-plugin`,
  `node-controller-manager`). OLM install strategies only support
  `Deployment`
  ([operator-lifecycle-manager#1022](https://github.com/operator-framework/operator-lifecycle-manager/issues/1022)),
  and `DaemonSet` is not on the
  [bundle object allow-list](https://github.com/operator-framework/operator-registry/blob/main/pkg/lib/bundle/supported_resources.go)
  either. Putting them into `install.spec.deployments` would validate but
  OLM would create single-replica Deployments — rejected.
* The `CSIDriver` object, `VolumeSnapshotClass` and the
  `aggregate-kubusan-view` ClusterRole (cluster-scoped; namespaced OLM
  operators cannot own them). The VolumeSnapshotClass is deferred with a
  clear log until the external-snapshotter CRDs exist.
* The privileged **PSA labels** on the install namespace (merge-patched,
  labels only) and — when the cluster serves `security.openshift.io/v1`
  — the **privileged SCC grants** for the four driver service accounts.

Ordering is deliberate (ocp4bm UAT lessons): PSA labels → SCC grants →
ClusterRole/CSIDriver → **DaemonSets last**; pods created before the
grant sit in `CreateContainerConfigError`/CrashLoop, and SCC admission is
checked at pod creation, so grants racing the DaemonSets are too late.
If the SCC step fails, the pass aborts and retries early.

**Adoption matrix** (marker label `kubusan.io/managed=true`):

| Existing object | Origin | Behavior |
|---|---|---|
| none | fresh OLM install | operator creates it, stamped with the marker; later operator versions update it (OLM = operator is owner) |
| marked | earlier operator version | updated toward the embedded release spec |
| unmarked | kustomize install or manual `kubectl apply` of the extras | left untouched; the installer stays owner (the operator only fills what is missing; delete the object to hand it over) |

Two bootstrap limits no operator-side automation can remove on a cold
OpenShift cluster: the install **namespace must carry the privileged PSA
labels before the operator pod itself runs** (a pod cannot lift its own
admission gate), and the operator's own privileged Deployment must pass
SCC admission. The latter is solved in the CSV: the RBAC `use` rule on the
privileged SCC (`kubusan-privileged-scc` in
`deploy/kubernetes/rbac/operand_bootstrap.yaml`) flows into the CSV
clusterPermissions for all four driver service accounts, which OLM binds
*before* it creates the workloads — the explicit `oc adm policy`-style
grant by the reconciler is the belt, the RBAC rule the braces.
`deploy/operator/extras/` remains generated as the plain reference and
uninstall aid (its README says so); applying it manually is no longer
part of the install flow.

## Image references

The CSV and the workloads it embeds point at
`ghcr.io/kubusan-csi/kubusan:latest` (set in
`config/operator/kustomization.yaml`). For a release, pin the tag there
(and pass `BUNDLE_IMAGE=...:vX.Y.Z` / `BUNDLE_VERSION` to `make bundle`
so the `containerImage` annotation and CSV version match), same
procedure as for `deploy/kubernetes/kustomization.yaml`. The generator
fails if any rendered image is neither the operand image nor a pinned
`sig-storage` sidecar.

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
(`tests/lab/smoke.sh` green). That is exactly the flow an OperatorHub
user gets, minus the public catalog. Quirks found with OLM v0.46:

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
3. **community-operators PR structure** — the PR lives in
   `operator-framework/community-operators`
   (`operators/kubusan-csi/0.13.0/`): bundle + `tests/scorecard/`
   config (already in-repo at `bundle/tests/scorecard/config.yaml`,
   6/6 green locally; test image pinned by digest, v1.42.3 =
   `sha256:2370b520...`) + `supersedes:`/`replaces:` empty for the
   first version, plus an `OWNERS_ALIASES` PR. The pipeline also runs
   operator-scorecard; budget debugging time (~1–2 d).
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
6. **Upgrading from plain kustomize installs** — Volumes/Snapshots CRs
   survive, but OLM refuses to take over CRDs/workloads it doesn't own.
   Write a migration recipe: `kubectl delete -k deploy/kubernetes`
   (CRDs included? — CRs of owned CRDs must not be deleted; verify OLM
   adopts the CRDs when they carry no owner references), install the
   operator, apply extras (~0.5 d incl. lab test).
7. **Multi-arch bundle** — the published operand image is amd64-only
   today (`make container-multiarch` builds multi-arch locally, but no
   pipeline publishes it); the bundle image is content-addressed YAML
   in `scratch`, so build it with
   `--platform=linux/amd64,linux/arm64,...` (or `--all-platforms`) when
   publishing to ghcr so the index entry has no arch skew (~1 h).
8. **CSIDriver/StorageClass UX** — done in 0.18 for everything the
   operator can own (CSIDriver, VolumeSnapshotClass, view role, SCC
   grants, PSA labels: operand reconciler). StorageClasses remain manual
   by design (site choices).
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
  `operator-sdk bundle validate localhost:5000/kubusan-bundle:v0.13.0
  --image-builder podman`.
* Rootless podman in a container may fail on `newuidmap` ("Operation
  not permitted"); run `sudo podman ...` there.
* The generator fails loudly on unknown kinds/images in the render —
  that is the drift alarm when `deploy/kubernetes` grows; teach
  `hack/generate_bundle.py` the new object on purpose then.
* KubuSAN node agents require kernel ≥ 5.14 and the
  external-snapshotter CRDs on the cluster regardless of install
  method; the lock daemons (`lvmlockd` + `sanlock`) need nothing on
  the hosts because the node DaemonSet ships them as a sidecar (see
  `docs/1-getting-started.md`).  The DaemonSets in
  `deploy/operator/extras/daemonsets.yaml` already contain the
  sidecar.  The CSV's `minKubeVersion`
  is 1.31 (sidecar/CSI feature baseline).
