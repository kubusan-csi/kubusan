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

// crListPath builds the console's custom-resource LIST route (issue
// #518): the console resolves a list page through its
// group~version~plural model reference - the bare plural
// (/k8s/ns/<ns>/kubusanstorages) renders an empty/404 view, live-
// confirmed on the v0.25.1 console.  The overview health popup links
// (src/overview/healthPopup.tsx) carry the same reference form for
// the all-namespaces scope; here the create page stays in its own
// namespace.
export function crListPath(
  resource: { group: string; version: string; plural: string },
  namespace: string
): string {
  return `/k8s/ns/${namespace}/${resource.group}~${resource.version}~${resource.plural}`;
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
  if (Object.keys(tuning).length) {
    spec.tuning = tuning;
  }
  return spec;
}
