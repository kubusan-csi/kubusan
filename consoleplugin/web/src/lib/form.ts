// SPDX-License-Identifier: Apache-2.0
//
// Pure form-state helpers for the KubuSAN console plugin form (issues
// #356, #385): what the submitted devices are and the CRD-mirroring
// validation.  Exported
// separately from the component so `node:test` can run them without
// React, webpack or the console SDK present.  The behaviour is a 1:1
// port of the retired hand-written SystemJS module
// (internal/consoleplugin/assets/device-form.js).

// The well-known device inventory instance (api/v1alpha1/
// deviceinventory_types.go, shortName kdevinv, internal/common/
// config DeviceInventoryCRName) and the resource this form creates.
export const INVENTORY = {
  group: "kubusan.io",
  version: "v1alpha1",
  plural: "kubusandeviceinventories",
  name: "device-inventory",
} as const;

export const STORAGE = {
  group: "kubusan.io",
  version: "v1alpha1",
  plural: "kubusanstorages",
  kind: "KubuSanStorage",
} as const;

export const DEFAULT_NAMESPACE = "kubusan-system";
export const DEFAULT_CR_NAME = "kubusan-storage";

// --- Operator-context view links (issue #528) ------------------------------
//
// Issue #518 replaced the bare plural with the group~version~plural
// CR LIST route — and that route is dead too on OCP 4.22 (maintainer
// screenshot: the same empty view as the bare plural ever was).  The
// console simply serves no stable CR-list route across versions, so
// the confirmation box now links to the operator's INSTANCES view,
// which lists the created resource in its operator context and is
// stable because the ClusterServiceVersion model is built into the
// console.  <csv> comes from the just-created resource itself: OLM
// stamps every resource its operator owns with annotation keys of
// the form operators.coreos.com/<csv>.<namespace>.  Without such a
// key (a kustomize install runs no OLM to stamp anything) the honest
// target is the namespace's Installed Operators page.

// The OLM ownership annotation prefix on created resources.
export const OLM_ANNOTATION_PREFIX = "operators.coreos.com/";

// ownerCSVName defensively extracts the owning ClusterServiceVersion
// from whatever shape the POST response has: only keys of the exact
// form operators.coreos.com/<csv>.<namespace> with a non-empty,
// slash-free csv count.  OLM keeps one key per CSV that ever owned
// the resource, so an upgraded install can carry several; the link
// is display-only, so the last key in sort order is the
// deterministic pick — resolving the currently SERVING csv would
// need an extra cluster-scoped read the wizard deliberately does not
// do (and either owning csv's instances view lists the resource).
export function ownerCSVName(created: unknown, namespace: string): string | undefined {
  const meta = ((created || {}) as { metadata?: { annotations?: Record<string, unknown> } })
    .metadata;
  const annotations = (meta && meta.annotations) || {};
  const suffix = "." + namespace;
  const names: string[] = [];
  Object.keys(annotations).forEach((key) => {
    if (!key.startsWith(OLM_ANNOTATION_PREFIX) || !key.endsWith(suffix)) {
      return;
    }
    const csv = key.slice(OLM_ANNOTATION_PREFIX.length, key.length - suffix.length);
    if (csv && csv.indexOf("/") < 0) {
      names.push(csv);
    }
  });
  names.sort();
  return names.length ? names[names.length - 1] : undefined;
}

// operatorInstancesPath is the console's INSTANCES route of one CSV
// (issue #528): the same group~version~kind model-reference form.
export function operatorInstancesPath(csv: string, namespace: string): string {
  return (
    `/k8s/ns/${namespace}/operators.coreos.com~v1alpha1~ClusterServiceVersion/` +
    encodeURIComponent(csv) +
    "/instances"
  );
}

// owningCsvName picks the operator CSV that OWNS our storage CRD
// out of a namespace's ClusterServiceVersion list (issue #528
// re-test: OLM stamps no ownership annotation on user-created
// instances, so the #528 annotation fast path never fires; the CSV
// list is the remaining OLM-sourced truth, and the confirmation box
// names the console menu when even that cannot be read).  The
// sorted-last pick matches ownerCSVName's documented upgrade rule:
// one CSV per namespace ever owns the CRD, and a re-install leaves
// the higher version sorted last.
export function owningCsvName(
  csvs: { metadata?: { name?: string }; spec?: { customresourcedefinitions?: { owned?: { name?: string }[] } } }[]
): string | undefined {
  const names = csvs
    .filter((csv) =>
      (csv?.spec?.customresourcedefinitions?.owned || []).some(
        (owned) => owned?.name === "kubusanstorages.kubusan.io"
      )
    )
    .map((csv) => csv?.metadata?.name)
    .filter((name): name is string => Boolean(name));
  names.sort();
  return names.length ? names[names.length - 1] : undefined;
}

// The CSI driver name all created StorageClasses carry.
export const CSI_DRIVER = "kubusan.io";

// storageClassDocs builds the two StorageClasses a fresh volume group
// needs: Linear and Thin volumes, both expandable.  One StorageClass
// serves exactly one volume group (the driver reads a single
// lvmVolumeGroup parameter, internal/csi/controller/volume.go, and
// pins it immutable per volume), and a Thin pool self-creates on
// first use (docs/12), so both are safe to create up front.  Volume-
// snapshot classes are driver-wide, never per VG - the form does not
// touch them.  Names derive from the (DNS-validated) resource name.
export function storageClassDocs(
  crName: string,
  vgName: string
): Array<{ [key: string]: unknown }> {
  return ["Linear", "Thin"].map((mode) => ({
    apiVersion: "storage.k8s.io/v1",
    kind: "StorageClass",
    metadata: { name: crName + "-" + mode.toLowerCase() },
    provisioner: CSI_DRIVER,
    parameters: { lvmVolumeGroup: vgName, mode: mode },
    allowVolumeExpansion: true,
  }));
}

// errorDetail flattens the SDK request failures to text (the console
// proxy surfaces either a message or a raw status response).
export function errorDetail(err: unknown): string {
  const e = err as { message?: string; response?: unknown };
  return (
    (e && e.message) ||
    (e && e.response !== undefined && String(e.response)) ||
    String(err)
  );
}

// --- StorageClass adoption (issue #510) ------------------------------------
//
// A deleted KubuSanStorage deliberately leaves its generated
// StorageClasses behind (the uninstall order in docs/5 — the classes
// may still bind live claims), so re-creating the SAME setup through
// the wizard used to end with "StorageClass creation failed — ...
// already exists" even though the existing classes were exactly the
// ones the wizard would have written.  That warning is honest but
// misleading, so the post-CR step now ADOPTS an already-existing
// class: a create that answers AlreadyExists triggers a read-back and
// an equivalence check, and only a genuine difference (or a failure
// that is not "already exists", like the missing storageclasses.create
// right a non-admin hits) warns.  Equivalence covers the three fields
// that define what the class does to a PVC: provisioner, parameters
// and the effective reclaim policy.  allowVolumeExpansion is not part
// of the check — the issue scopes the adoption to
// provisioner/parameters/reclaim policy, and a stored class the user
// hand-tuned on that one flag still serves the same volumes; the
// wizard never edits a class it adopted either way.

// The wizard's class documents never spell out reclaimPolicy, so the
// API server's default is their effective policy (and every stored
// class carries the field explicitly).
export const DEFAULT_RECLAIM_POLICY = "Delete";

// The three compared fields of a StorageClass (typed loosely so
// node:test can feed plain fixtures without the console SDK).
export interface StorageClassLike {
  provisioner?: string;
  parameters?: Record<string, string>;
  reclaimPolicy?: string;
}

// isAlreadyExists recognises the API server's 409 "the object you
// want already exists" answer in the shapes the console SDK request
// failures take (a typed status/reason, a nested response object, or
// the flattened status string).  Anything else — 403, timeouts — is
// NOT adoption material and stays a failure.
export function isAlreadyExists(err: unknown): boolean {
  const e = err as {
    status?: number;
    reason?: string;
    message?: string;
    response?: { status?: number; reason?: string } | string;
  };
  if (!e) {
    return false;
  }
  if (typeof e === "string") {
    return /already exists/i.test(e);
  }
  if (e.status === 409 || e.reason === "AlreadyExists") {
    return true;
  }
  const r = e.response;
  if (r && typeof r === "object" && (r.status === 409 || r.reason === "AlreadyExists")) {
    return true;
  }
  const text = (e.message || (typeof r === "string" ? r : "")) || "";
  return /already exists/i.test(text);
}

// storageClassConflicts lists, in human words, why `existing` is NOT
// the class `desired` describes; an empty list means the wizard may
// adopt the existing class without any behaviour change.
export function storageClassConflicts(
  existing: StorageClassLike | undefined,
  desired: StorageClassLike
): string[] {
  const diffs: string[] = [];
  const wantProv = desired.provisioner || "";
  const haveProv = (existing && existing.provisioner) || "";
  if (haveProv !== wantProv) {
    diffs.push(`provisioner is “${haveProv}”, this form writes “${wantProv}”`);
  }
  const want = (desired && desired.parameters) || {};
  const have = (existing && existing.parameters) || {};
  const keys = Object.keys(want)
    .concat(Object.keys(have).filter((k) => !(k in want)))
    .sort();
  keys.forEach((k) => {
    if (have[k] === want[k]) {
      return;
    }
    if (have[k] === undefined) {
      diffs.push(`parameter “${k}” is absent, this form sets it to “${want[k]}”`);
    } else if (want[k] === undefined) {
      diffs.push(`parameter “${k}” is set to “${have[k]}”, this form does not set it`);
    } else {
      diffs.push(`parameter “${k}” is “${have[k]}”, this form writes “${want[k]}”`);
    }
  });
  const wantPolicy = (desired && desired.reclaimPolicy) || DEFAULT_RECLAIM_POLICY;
  const havePolicy = (existing && existing.reclaimPolicy) || DEFAULT_RECLAIM_POLICY;
  if (havePolicy !== wantPolicy) {
    diffs.push(`reclaim policy is “${havePolicy}”, this form writes “${wantPolicy}”`);
  }
  return diffs;
}

// One class's verdict in the post-CR step: created now, adopted from
// an equivalent existing object, conflicting (with what differs), or
// failed for a non-existence reason (with the raw detail).
export type ClassOutcome =
  | { name: string; status: "created" }
  | { name: string; status: "adopted" }
  | { name: string; status: "conflict"; detail: string }
  | { name: string; status: "failed"; detail: string };

// ensureStorageClasses creates every class document; an AlreadyExists
// answer reads the live class back and adopts it when equivalent
// (issue #510).  create/get are injected so node:test can run the
// whole decision chain without the console SDK; the component wires
// them to k8sCreate/k8sGet.
export async function ensureStorageClasses(
  docs: Array<{ [key: string]: unknown }>,
  create: (doc: { [key: string]: unknown }) => Promise<unknown>,
  get: (name: string) => Promise<unknown>
): Promise<ClassOutcome[]> {
  return Promise.all(
    docs.map(async (doc): Promise<ClassOutcome> => {
      const meta = (doc && doc.metadata) || {};
      const name = String((meta as { name?: unknown }).name || "");
      try {
        await create(doc);
        return { name, status: "created" };
      } catch (err) {
        if (!isAlreadyExists(err)) {
          return { name, status: "failed", detail: errorDetail(err) };
        }
        let existing: StorageClassLike;
        try {
          existing = (await get(name)) as StorageClassLike;
        } catch (readErr) {
          // Cannot prove equivalence — be honest that nothing was
          // verified instead of silently claiming adoption.
          return {
            name,
            status: "failed",
            detail: errorDetail(err) + " (reading it back failed too: " + errorDetail(readErr) + ")",
          };
        }
        const diffs = storageClassConflicts(existing, doc as StorageClassLike);
        if (!diffs.length) {
          return { name, status: "adopted" };
        }
        return { name, status: "conflict", detail: diffs.join("; ") };
      }
    })
  );
}

// classConflictWarning is the confirmation page's conflict-alert body
// (issue #510; copy extended from live v0.25.1 UAT, issue #518): the
// differing classes stay untouched because they may still serve live
// volumes - but their names derive from the resource name 1:1
// (storageClassDocs), so the wizard can never write a second setup
// under the same name.  The honest way out is therefore a DIFFERENT
// resource name, which generates its own class pair, or removing the
// old classes once no volume uses them.
export function classConflictWarning(
  conflicts: Array<{ name: string; detail: string }>
): string {
  return (
    "The KubuSanStorage exists; these already-existing classes were kept untouched and NOT overwritten: " +
    conflicts.map((o) => `${o.name} (${o.detail})`).join("; ") +
    ". They may serve existing volumes — align them with kubectl or docs/1 only if that is what you want. " +
    "StorageClass names follow this resource's name; to create a separate setup, give it a new name (which generates its own classes) or delete the old classes with kubectl when no volume uses them anymore."
  );
}

// --- Pre-submit conflict checks (issue #520) --------------------------------
//
// The wizard used to submit FIRST and report conflicts AFTER: reusing
// a resource name whose previous setup's StorageClasses still pointed
// at the old VG CREATED the new CR (new vgName) and only then warned
// that the old classes were kept — a half-wired state no warning can
// undo (the setup manages vg2 while its 1:1-named classes provision
// from vg1).  Create must therefore validate BEFORE creating
// anything, and "do nothing" on any hit:
//
//   1. the resource NAME is not taken by a KubuSANStorage in the
//      target namespace;
//   2. the VG is not claimed by ANOTHER KubuSANStorage CR in the same
//      namespace (an on-disk VG claimed by no CR stays legal — the
//      documented docs/1 flow has the admin create the VG and the
//      first CR claim it; OwnNamespace install, so same-namespace
//      CRs are the whole claiming set);
//   3. an already-existing generated class <name>-linear/-thin must
//      be EQUIVALENT to this form under issue #510's adoption
//      comparison (storageClassConflicts); a divergence is an upfront
//      error, not a post-create warning.  An equivalent class is NOT
//      a hit: the silent-adoption path keeps working (the create
//      still answers 409 and ensureStorageClasses adopts).
//
// All checks are plain GET/LIST through the injected callbacks (the
// component wires them to k8sList/k8sGet; node:test drives the whole
// decision chain without the SDK).  The function NEVER writes: the
// real create calls stay the component's job and the racy backstop.
// A read that fails for a non-absence reason (403, outage) is a hit
// of kind "read" — without proof the checks cannot promise "no
// conflict", so Create still does nothing and says why.

// A listed KubuSANStorage, typed down to the two fields the checks
// read (loose so node:test can feed plain fixtures).
export interface StorageLike {
  metadata?: { name?: string };
  spec?: { vgName?: string };
}

// One pre-flight hit: which rule tripped plus the full sentence for
// the alert.
export interface PreflightHit {
  kind: "name" | "vg" | "class" | "read";
  message: string;
}

export type PreflightVerdict = { ok: true } | { ok: false; hits: PreflightHit[] };

// nameInUseMessage is the single wording for "this name is taken" —
// both the pre-flight hit and the racy 409 backstop on the create
// surface it (the backstop must not read like a raw error).
export function nameInUseMessage(name: string, namespace: string): string {
  return (
    `The name “${name}” is already in use by a KubuSANStorage in ${namespace}. ` +
    "A setup's StorageClasses are named after it, so a separate setup needs a different name (which generates its own class pair). Nothing was created."
  );
}

// vgClaimedMessage names the claiming resource (rule 2).
function vgClaimedMessage(vgName: string, claimant: string, namespace: string): string {
  return (
    `Volume group “${vgName}” is already managed by the KubuSANStorage “${claimant}” in ${namespace} — one volume group is served by exactly one resource. ` +
    "Choose a different volume group or edit that resource. Nothing was created."
  );
}

// classConflictMessage reuses #510's diff sentences for rule 3.
function classConflictMessage(className: string, diffs: string[]): string {
  return (
    `The StorageClass “${className}” already exists and differs from what this form writes (${diffs.join("; ")}). ` +
    "Align it with kubectl (or delete it when no volume uses it), or give this setup a different name, which generates its own classes. Nothing was created."
  );
}

// preflightCreate runs the three checks for a would-be submit.
// `withClasses` is the component's verdict on whether the class step
// would run at all (checkbox ticked and not an extend-existing-VG
// flow) — outside that case the form never touches the classes, so
// divergent ones are no concern here.  listStorages lists the
// KubuSANStorages of the target namespace; getClass resolves an
// existing StorageClass or undefined when it is absent (404), and
// rejects on any real failure.  The returned verdict lists every hit
// (checks do not short-circuit — the user sees all conflicts at
// once); ok means the submit may proceed.
export async function preflightCreate(
  state: Pick<FormState, "name" | "namespace" | "vgName">,
  withClasses: boolean,
  listStorages: () => Promise<StorageLike[]>,
  getClass: (name: string) => Promise<StorageClassLike | undefined>
): Promise<PreflightVerdict> {
  const hits: PreflightHit[] = [];
  let storages: StorageLike[];
  try {
    storages = (await listStorages()) || [];
  } catch (err) {
    hits.push({
      kind: "read",
      message:
        `Could not list the KubuSANStorages in ${state.namespace} (${errorDetail(err)}) — name and volume-group conflicts cannot be checked. ` +
        "Nothing was created; the signed-in user needs kubusanstorages list.",
    });
    storages = [];
  }
  storages.forEach((s) => {
    const other = (s && s.metadata && s.metadata.name) || "";
    if (other === state.name) {
      hits.push({ kind: "name", message: nameInUseMessage(state.name, state.namespace) });
    } else if (s && s.spec && s.spec.vgName === state.vgName) {
      hits.push({ kind: "vg", message: vgClaimedMessage(state.vgName, other, state.namespace) });
    }
  });
  if (withClasses) {
    const classHits = await Promise.all(
      storageClassDocs(state.name, state.vgName).map(async (doc): Promise<PreflightHit | undefined> => {
        const meta = (doc && doc.metadata) || {};
        const className = String((meta as { name?: unknown }).name || "");
        let existing: StorageClassLike | undefined;
        try {
          existing = await getClass(className);
        } catch (err) {
          return {
            kind: "read",
            message:
              `Could not read the StorageClass “${className}” (${errorDetail(err)}) — it cannot be checked against what this form writes. ` +
              "Nothing was created.",
          };
        }
        if (!existing) {
          return undefined;
        }
        const diffs = storageClassConflicts(existing, doc as StorageClassLike);
        if (!diffs.length) {
          // Equivalent: today's silent adoption (#510) stays the path.
          return undefined;
        }
        return { kind: "class", message: classConflictMessage(className, diffs) };
      })
    );
    classHits.forEach((hit) => {
      if (hit) {
        hits.push(hit);
      }
    });
  }
  return hits.length ? { ok: false, hits } : { ok: true };
}

// --- Device requirement for a to-be-built volume group (issue #527) --------
//
// The v0.25.2 live UAT let Create through with NO device selected and
// got a KubuSanStorage with devices: [] — Setup=True,
// NoActionsPending, and a volume group that is never built: a setup
// that can NEVER provision (the same dead end the generic CRD form
// produced in the v0.25.0 round).  An empty device list is only
// meaningful when the volume group ALREADY exists on the nodes — the
// resource then merely declares/extends it.  Same discipline as
// preflightCreate (issue #520): decide BEFORE any write and do
// nothing on a miss.  Pure and side-effect-free: `vgExists` is the
// component's inventory-derived fact (the very flag that also hides
// the StorageClass checkbox), so this gate needs no reads of its own.
//
// The rules (issue #527):
//   * volume group exists (any enableSetup, any device count) ->
//     fine; zero devices is the legal extension/read-only
//     declaration;
//   * volume group fresh, onboarding authorised (enableSetup) -> at
//     least ONE device, because pvcreate/vgcreate run over exactly
//     the selected devices and with none the group never appears;
//   * volume group fresh, onboarding NOT authorised -> error either
//     way, whatever the count: with enableSetup off the operator
//     runs nothing, so nothing would ever create the declared group.

export function deviceRequirementProblem(
  state: Pick<FormState, "vgName" | "enableSetup" | "devices">,
  vgExists: boolean
): string | null {
  if (vgExists) {
    return null;
  }
  if (!state.enableSetup) {
    return (
      `The device inventory does not report volume group “${state.vgName}”, and onboarding is not authorized (spec.enableSetup unticked) — nothing would ever create the group, so the resource would only declare a volume group that never appears. ` +
      "Tick “Authorize onboarding actions” and select at least one device below, or name a volume group the inventory does report. Nothing was created."
    );
  }
  if (!(state.devices || []).length) {
    return (
      `The device inventory does not report volume group “${state.vgName}”, so the operator would have to build it — but no device is selected, and the volume group is created (pvcreate/vgcreate) over exactly the selected devices. ` +
      "Select at least one device below, or name a volume group the inventory does report. Nothing was created."
    );
  }
  return null;
}

// CRD validation patterns mirrored from the Go types so the form
// refuses what the API server would refuse anyway.
export const WWID_PATTERN = /^[0-9A-Za-z][0-9A-Za-z._:-]*$/;
export const VGNAME_PATTERN = /^[a-zA-Z0-9_][-a-zA-Z0-9+_.]*$/;
export const NAME_PATTERN = /^[a-z0-9]([-a-z0-9]*[a-z0-9])?$/;

// A device as it lands in spec.devices (allowExistingContent is only
// ever set true; the CRD defaults it away otherwise).
export interface SubmittedDevice {
  wwid: string;
  allowExistingContent: boolean;
}

// One inventory selection: picked? content confirmation armed?
export interface DeviceSelection {
  selected: boolean;
  allow: boolean;
}

// --- Advanced (tuning) knobs (issue #509) ----------------------------------
//
// The device-inventory wizard must cover the same surface as the
// generic CRD form, so it re-offers every user-settable KubuSanStorage
// knob except the ones covered elsewhere (vgName, devices,
// enableSetup).  These are the built-in defaults, mirrored from the Go
// single source of truth (api/v1alpha1/kubusanstorage_types.go now
// states each default in its field description): metadataSize is the
// kubebuilder default; autoextendInterval/Threshold/Percent are
// autoextend.Default{Interval,Threshold,Percent}
// (internal/manager/node/autoextend); hostCmdTimeout is
// config.DefaultHostCmdTimeout (internal/common/config).  Keep these
// in sync when the Go constants move.
//
// The wizard PRE-FILLS every field with its default and names the
// default in the help text, so leaving a field empty visibly selects
// the default.  On submit, specFrom only writes fields that DEVIATE
// from the default: the CRD/operand defaults then still apply
// server-side, and — the load-bearing part for tuning — an unset
// tuning field never injects a KUBUSAN_* environment override
// (issue #131), so pre-filled defaults do not silently pin the
// env-var fallback.
export const TUNING_DEFAULTS = {
  metadataSize: "64",
  autoextendDisabled: false,
  autoextendInterval: "30s",
  autoextendThreshold: "95",
  autoextendPercent: "20",
  hostCmdTimeout: "300s",
  // Capacity reserve (issues #641/#652, exposed to the wizard by
  // issue #663): the floor defaults to 10 GiB; the percent term and
  // the forecast window ship OFF (empty), so pre-filling them must
  // keep them empty - a value there is always a deliberate deviation.
  reserveFloorGB: "10",
  reservePct: "",
  forecastWindow: "",
} as const;

// The whole form state (validation input).
export interface FormState {
  name: string;
  namespace: string;
  vgName: string;
  metadataSize: string;
  enableSetup: boolean;
  devices: SubmittedDevice[];
  autoextendDisabled: boolean;
  autoextendInterval: string;
  autoextendThreshold: string;
  autoextendPercent: string;
  hostCmdTimeout: string;
  reserveFloorGB: string;
  reservePct: string;
  forecastWindow: string;
}

// devicesFrom collects the submitted spec.devices entries from the
// inventory selections ({wwid -> {selected, allow}}).
export function devicesFrom(
  selections: Record<string, DeviceSelection>
): SubmittedDevice[] {
  const devices: SubmittedDevice[] = [];
  Object.keys(selections || {})
    .sort()
    .forEach((wwid) => {
      const s = selections[wwid];
      if (s && s.selected) {
        devices.push({ wwid: wwid, allowExistingContent: !!s.allow });
      }
    });
  return devices;
}

// A Go duration string as metav1.Duration (and the KUBUSAN_* fallback)
// parses it: one or more <number><unit> components, e.g. "30s", "2m",
// "1h30m".  The API server accepts any string here (metav1.Duration
// has no schema pattern) and the operator drops unparseable values at
// the workload, so the form refuses them up front instead.
export const DURATION_PATTERN = /^(\d+(\.\d+)?(ns|µs|us|ms|s|m|h))+$/;

// validateForm returns human-readable problems, empty when the state
// would survive CRD validation.
export function validateForm(state: FormState): string[] {
  const problems: string[] = [];
  const name = state.name || "";
  if (!name) {
    problems.push("a resource name is required");
  } else if (name.length > 253 || !NAME_PATTERN.test(name)) {
    problems.push(
      "the name must be lowercase alphanumeric or '-', start with a letter and end alphanumeric"
    );
  }
  const vg = state.vgName || "";
  if (!vg) {
    problems.push("vgName is required");
  } else if (vg.length > 40 || !VGNAME_PATTERN.test(vg)) {
    problems.push("vgName must be at most 40 characters matching " + String(VGNAME_PATTERN));
  }
  if (state.metadataSize) {
    const size = Number(state.metadataSize);
    if (!/^[0-9]+$/.test(String(state.metadataSize)) || size < 8 || size > 4096) {
      problems.push("metadataSize must be a whole number between 8 and 4096 (MiB)");
    }
  }
  // Tuning validation mirrors the CRD (issue #509): empty is always
  // fine (the documented default applies), a set value must survive
  // the schema and CEL checks.
  ["autoextendThreshold", "autoextendPercent"].forEach((field) => {
    const value = state[field as "autoextendThreshold" | "autoextendPercent"];
    if (value) {
      const n = Number(value);
      if (!/^[0-9]+$/.test(value) || n < 1 || n > 100) {
        problems.push(field + " must be a whole number between 1 and 100 (percent)");
      }
    }
  });
  ["autoextendInterval", "hostCmdTimeout"].forEach((field) => {
    const value = state[field as "autoextendInterval" | "hostCmdTimeout"];
    if (value && !DURATION_PATTERN.test(value)) {
      problems.push(field + ' must be a duration like "30s" or "2m"');
    }
  });
  // Capacity reserve (issue #663): floor is integer GiB (CRD surface),
  // percent 0..100, forecastWindow a duration - empty is always fine.
  if (state.reserveFloorGB) {
    const gib = Number(state.reserveFloorGB);
    if (!/^[0-9]+$/.test(state.reserveFloorGB) || gib < 0 || gib > 1048576) {
      problems.push("reserveFloorGB must be a whole number between 0 and 1048576 (GiB)");
    }
  }
  if (state.reservePct) {
    const pct = Number(state.reservePct);
    if (!/^[0-9]+$/.test(state.reservePct) || pct < 0 || pct > 100) {
      problems.push("reservePct must be a whole number between 0 and 100 (percent)");
    }
  }
  if (state.forecastWindow && !DURATION_PATTERN.test(state.forecastWindow)) {
    problems.push('forecastWindow must be a duration like "30m" or "1h"');
  }
  (state.devices || []).forEach((d) => {
    if (!d.wwid || d.wwid.length > 128 || !WWID_PATTERN.test(d.wwid)) {
      problems.push("'" + d.wwid + "' is not a valid storage device id");
    }
  });
  return problems;
}

// specFrom builds the submitted spec from the form state.
export function specFrom(state: FormState): Record<string, unknown> {
  const spec: Record<string, unknown> = {
    vgName: state.vgName,
    devices: state.devices || [],
  };
  if (state.metadataSize) {
    spec.metadataSize = Number(state.metadataSize);
  }
  if (state.enableSetup) {
    spec.enableSetup = true;
  }
  // Tuning: only deviating fields are written (see TUNING_DEFAULTS) —
  // a field left at its default (or emptied) stays unset in the CR, so
  // it never injects a KUBUSAN_* environment override and the
  // server-side default remains the single live definition (issue
  // #131 discipline behind the issue #509 pre-fill).
  const tuning: Record<string, unknown> = {};
  if (state.autoextendDisabled) {
    tuning.autoextendDisabled = true;
  }
  if (state.autoextendInterval && state.autoextendInterval !== TUNING_DEFAULTS.autoextendInterval) {
    tuning.autoextendInterval = state.autoextendInterval;
  }
  if (state.autoextendThreshold && Number(state.autoextendThreshold) !== Number(TUNING_DEFAULTS.autoextendThreshold)) {
    tuning.autoextendThreshold = Number(state.autoextendThreshold);
  }
  if (state.autoextendPercent && Number(state.autoextendPercent) !== Number(TUNING_DEFAULTS.autoextendPercent)) {
    tuning.autoextendPercent = Number(state.autoextendPercent);
  }
  if (state.hostCmdTimeout && state.hostCmdTimeout !== TUNING_DEFAULTS.hostCmdTimeout) {
    tuning.hostCmdTimeout = state.hostCmdTimeout;
  }
  if (
    state.reserveFloorGB &&
    Number(state.reserveFloorGB) !== Number(TUNING_DEFAULTS.reserveFloorGB)
  ) {
    tuning.reserveFloorGB = Number(state.reserveFloorGB);
  }
  if (state.reservePct && Number(state.reservePct) !== 0) {
    tuning.reservePct = Number(state.reservePct);
  }
  if (state.forecastWindow) {
    tuning.forecastWindow = state.forecastWindow;
  }
  if (Object.keys(tuning).length) {
    spec.tuning = tuning;
  }
  return spec;
}
