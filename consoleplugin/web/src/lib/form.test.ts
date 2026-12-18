// SPDX-License-Identifier: Apache-2.0
//
// node:test tests for the pure form-state helpers (issues #356,
// #385).  The assertions are a 1:1 port of the retired
// internal/consoleplugin/assets/device-form.test.mjs.  Runs on a
// plain node (>= 22.18, native TypeScript type stripping) — no npm
// packages involved.

import test from "node:test";
import assert from "node:assert/strict";

import {
  STORAGE,
  TUNING_DEFAULTS,
  classConflictWarning,
  crListPath,
  devicesFrom,
  ensureStorageClasses,
  isAlreadyExists,
  specFrom,
  storageClassConflicts,
  storageClassDocs,
  validateForm,
  type FormState,
} from "./form.ts";

test("devicesFrom collects selected inventories, keeping the content flag", () => {
  const devices = devicesFrom({
    "wwid-1": { selected: true, allow: false },
    "wwid-2": { selected: false, allow: true },
    "wwid-3": { selected: true, allow: true },
  });
  assert.deepEqual(devices, [
    { wwid: "wwid-1", allowExistingContent: false },
    { wwid: "wwid-3", allowExistingContent: true },
  ]);
});

test("storageClassDocs builds the two expandable classes for a fresh VG", () => {
  const docs = storageClassDocs("kubusan-storage", "kubusan-vg");
  assert.deepEqual(docs, [
    {
      apiVersion: "storage.k8s.io/v1",
      kind: "StorageClass",
      metadata: { name: "kubusan-storage-linear" },
      provisioner: "kubusan.io",
      parameters: { lvmVolumeGroup: "kubusan-vg", mode: "Linear" },
      allowVolumeExpansion: true,
    },
    {
      apiVersion: "storage.k8s.io/v1",
      kind: "StorageClass",
      metadata: { name: "kubusan-storage-thin" },
      provisioner: "kubusan.io",
      parameters: { lvmVolumeGroup: "kubusan-vg", mode: "Thin" },
      allowVolumeExpansion: true,
    },
  ]);
});

test("validateForm refuses what the CRD would refuse", () => {
  const ok: FormState = {
    name: "kubusan-storage",
    namespace: "kubusan-system",
    vgName: "kubusan-vg",
    metadataSize: "64",
    enableSetup: false,
    devices: [{ wwid: "36001405aaa", allowExistingContent: false }],
    // Pre-filled exactly as the wizard initializes them (issue #509):
    // defaults must validate clean.
    autoextendDisabled: false,
    autoextendInterval: "30s",
    autoextendThreshold: "95",
    autoextendPercent: "20",
    hostCmdTimeout: "300s",
  };
  assert.deepEqual(validateForm(ok), []);
  assert.deepEqual(validateForm({ ...ok, name: "" }), ["a resource name is required"]);
  assert.ok(validateForm({ ...ok, vgName: "" }).length > 0, "vgName is required");
  assert.ok(validateForm({ ...ok, vgName: "hat space" }).length > 0);
  assert.ok(validateForm({ ...ok, metadataSize: "7" }).length > 0);
  assert.ok(validateForm({ ...ok, metadataSize: "4097" }).length > 0);
  assert.ok(
    validateForm({ ...ok, devices: [{ wwid: "/dev/sda", allowExistingContent: false }] })
      .length > 0,
    "a device path is not a storage device id"
  );
});

test("specFrom only sets optional fields that are set", () => {
  assert.deepEqual(
    specFrom({
      name: "n",
      namespace: "ns",
      vgName: "vg",
      metadataSize: "",
      enableSetup: false,
      devices: [],
      autoextendDisabled: false,
      autoextendInterval: "",
      autoextendThreshold: "",
      autoextendPercent: "",
      hostCmdTimeout: "",
    }),
    { vgName: "vg", devices: [] }
  );
  assert.deepEqual(
    specFrom({
      name: "n",
      namespace: "ns",
      vgName: "vg",
      metadataSize: "64",
      enableSetup: true,
      devices: [{ wwid: "w", allowExistingContent: true }],
      autoextendDisabled: false,
      autoextendInterval: "30s",
      autoextendThreshold: "95",
      autoextendPercent: "20",
      hostCmdTimeout: "300s",
    }),
    {
      vgName: "vg",
      devices: [{ wwid: "w", allowExistingContent: true }],
      metadataSize: 64,
      enableSetup: true,
    }
  );
});

// --- Advanced (tuning) section (issue #509) --------------------------------

// The wizard pre-fills every tuning field with these values; the
// assertions here are the contract with the Go defaults stated in
// api/v1alpha1/kubusanstorage_types.go (kubebuilder default=64,
// autoextend.Default{Interval,Threshold,Percent},
// config.DefaultHostCmdTimeout = 300s).
test("TUNING_DEFAULTS mirror the Go defaults", () => {
  assert.deepEqual(TUNING_DEFAULTS, {
    metadataSize: "64",
    autoextendDisabled: false,
    autoextendInterval: "30s",
    autoextendThreshold: "95",
    autoextendPercent: "20",
    hostCmdTimeout: "300s",
  });
});

// A base state with only the required fields; tuning comes via `over`.
function tuningState(over: Partial<FormState>): FormState {
  return {
    name: "n",
    namespace: "ns",
    vgName: "vg",
    metadataSize: TUNING_DEFAULTS.metadataSize,
    enableSetup: false,
    devices: [],
    autoextendDisabled: TUNING_DEFAULTS.autoextendDisabled,
    autoextendInterval: TUNING_DEFAULTS.autoextendInterval,
    autoextendThreshold: TUNING_DEFAULTS.autoextendThreshold,
    autoextendPercent: TUNING_DEFAULTS.autoextendPercent,
    hostCmdTimeout: TUNING_DEFAULTS.hostCmdTimeout,
    ...over,
  };
}

test("specFrom writes no tuning when every field is at its default (or empty)", () => {
  assert.deepEqual(specFrom(tuningState({})), { vgName: "vg", devices: [], metadataSize: 64 });
  const emptied = tuningState({
    metadataSize: "",
    autoextendInterval: "",
    autoextendThreshold: "",
    autoextendPercent: "",
    hostCmdTimeout: "",
  });
  assert.deepEqual(specFrom(emptied), { vgName: "vg", devices: [] });
});

test("specFrom writes only the tuning fields that deviate from their defaults", () => {
  const spec = specFrom(
    tuningState({
      autoextendDisabled: true,
      autoextendInterval: "2m",
      autoextendThreshold: "80",
      // autoextendPercent stays at the default "20"
      hostCmdTimeout: "90s",
    })
  );
  assert.deepEqual(spec.tuning, {
    autoextendDisabled: true,
    autoextendInterval: "2m",
    autoextendThreshold: 80,
    hostCmdTimeout: "90s",
  });
  // Numeric defaults written with different spellings ("95.0" would
  // be a deviation; "95" is not).
  assert.equal((specFrom(tuningState({ autoextendPercent: "20.0" })).tuning as Record<string, unknown>)?.autoextendPercent, undefined);
});

test("validateForm checks the tuning fields against the CRD rules", () => {
  assert.deepEqual(validateForm(tuningState({})), []);
  // Empty is always fine: the documented default applies.
  assert.deepEqual(
    validateForm(tuningState({ autoextendInterval: "", hostCmdTimeout: "", autoextendThreshold: "", autoextendPercent: "" })),
    []
  );
  assert.ok(validateForm(tuningState({ autoextendThreshold: "0" })).length > 0);
  assert.ok(validateForm(tuningState({ autoextendThreshold: "101" })).length > 0);
  assert.ok(validateForm(tuningState({ autoextendThreshold: "9.5" })).length > 0, "integer on the CR surface");
  assert.ok(validateForm(tuningState({ autoextendPercent: "200" })).length > 0);
  assert.ok(validateForm(tuningState({ autoextendInterval: "soon" })).length > 0);
  assert.ok(validateForm(tuningState({ hostCmdTimeout: "90" })).length > 0, "a bare number is not a duration");
  // Compound Go durations are fine.
  assert.deepEqual(validateForm(tuningState({ autoextendInterval: "1h30m", hostCmdTimeout: "45s" })), []);
});

// --- StorageClass adoption (issue #510) ------------------------------------

// A stored class exactly as the API server would return one for a
// wizard-generated document (reclaimPolicy defaulted, resourceVersion
// and friends present — storageClassConflicts must ignore the rest).
function storedClass(over: Record<string, unknown> = {}) {
  return Object.assign(
    {
      provisioner: "kubusan.io",
      parameters: { lvmVolumeGroup: "kubusan-vg", mode: "Linear" },
      reclaimPolicy: "Delete",
      allowVolumeExpansion: true,
    },
    over
  );
}

test("storageClassConflicts: an equivalent existing class adopts (no diffs)", () => {
  const desired = storageClassDocs("ks", "kubusan-vg")[0];
  assert.deepEqual(storageClassConflicts(storedClass(), desired), []);
  // The form never writes reclaimPolicy; a stored Delete is the same
  // effective policy.
  assert.deepEqual(storageClassConflicts({ ...storedClass(), reclaimPolicy: undefined }, desired), []);
});

test("storageClassConflicts: a genuine conflict names the differing field", () => {
  const desired = storageClassDocs("ks", "kubusan-vg")[0];
  const wrongMode = storageClassConflicts(storedClass({ parameters: { lvmVolumeGroup: "kubusan-vg", mode: "Thin" } }), desired);
  assert.equal(wrongMode.length, 1);
  assert.match(wrongMode[0], /mode/);

  const extraParam = storageClassConflicts(storedClass({ parameters: { lvmVolumeGroup: "kubusan-vg", mode: "Linear", extra: "1" } }), desired);
  assert.equal(extraParam.length, 1);
  assert.match(extraParam[0], /extra/);

  const wrongProv = storageClassConflicts(storedClass({ provisioner: "kubernetes.io/lvm" }), desired);
  assert.equal(wrongProv.length, 1);
  assert.match(wrongProv[0], /provisioner/);

  const retain = storageClassConflicts(storedClass({ reclaimPolicy: "Retain" }), desired);
  assert.equal(retain.length, 1);
  assert.match(retain[0], /reclaim policy/);
});

test("isAlreadyExists recognises the SDK failure shapes, nothing else", () => {
  assert.equal(isAlreadyExists({ status: 409 }), true);
  assert.equal(isAlreadyExists({ reason: "AlreadyExists" }), true);
  assert.equal(isAlreadyExists({ response: { status: 409, reason: "AlreadyExists" } }), true);
  assert.equal(
    isAlreadyExists({ message: 'storageclasses.storage.k8s.io "ks-linear" already exists' }),
    true
  );
  // A bare status string is adoption material too — the GET read-back
  // still decides, so leniency here can never adopt a wrong class.
  assert.equal(isAlreadyExists('storageclasses.storage.k8s.io "ks-linear" already exists'), true);
  // A 403 (the non-admin case) is NOT adoption material.
  assert.equal(isAlreadyExists({ response: { status: 403 }, message: "forbidden" }), false);
  assert.equal(isAlreadyExists(undefined), false);
});

test("ensureStorageClasses adopts an equivalent existing class", async () => {
  const docs = storageClassDocs("ks", "kubusan-vg");
  const results = await ensureStorageClasses(
    docs,
    (doc) =>
      ((doc.metadata as { name: string }).name === "ks-thin"
        ? Promise.resolve({})
        : Promise.reject({ status: 409, reason: "AlreadyExists" })),
    () => Promise.resolve(storedClass())
  );
  assert.deepEqual(results, [
    { name: "ks-linear", status: "adopted" },
    { name: "ks-thin", status: "created" },
  ]);
});

test("ensureStorageClasses warns on a real conflict and on other failures", async () => {
  const docs = storageClassDocs("ks", "kubusan-vg");
  const results = await ensureStorageClasses(
    docs,
    (doc) => {
      const name = (doc.metadata as { name: string }).name;
      if (name === "ks-linear") {
        return Promise.reject({ status: 409, reason: "AlreadyExists" });
      }
      return Promise.reject({
        message: 'User "u" cannot create storageclasses: forbidden',
        response: { status: 403 },
      });
    },
    () => Promise.resolve(storedClass({ parameters: { lvmVolumeGroup: "other-vg", mode: "Linear" } }))
  );
  assert.equal(results.length, 2);
  assert.equal(results[0].status, "conflict");
  assert.match((results[0] as { detail: string }).detail, /lvmVolumeGroup/);
  assert.equal(results[1].status, "failed");
  assert.match((results[1] as { detail: string }).detail, /forbidden/);
});

test("ensureStorageClasses reports failure when an AlreadyExists class cannot be read back", async () => {
  const docs = storageClassDocs("ks", "kubusan-vg");
  const results = await ensureStorageClasses(
    docs,
    (doc) =>
      ((doc.metadata as { name: string }).name === "ks-thin"
        ? Promise.resolve({})
        : Promise.reject({ status: 409, reason: "AlreadyExists" })),
    () => Promise.reject({ message: "forbidden", response: { status: 403 } })
  );
  assert.equal(results[0].status, "failed");
  // The detail carries BOTH why we looked and why looking failed.
  assert.match((results[0] as { detail: string }).detail, /read.*back failed/i);
  assert.match((results[0] as { detail: string }).detail, /forbidden/);
});

test("crListPath builds the console's group~version~plural list route", () => {
  // Issue #518: the bare plural (/k8s/ns/<ns>/kubusanstorages) is NOT
  // a console route — custom resources resolve through the
  // group~version~plural model reference, the form the overview
  // health popup links carry too.
  assert.equal(
    crListPath(STORAGE, "kubusan-system"),
    "/k8s/ns/kubusan-system/kubusan.io~v1alpha1~kubusanstorages"
  );
});

test("classConflictWarning names the classes and the way out (issue #518)", () => {
  const text = classConflictWarning([
    {
      name: "kubusan-storage-linear",
      detail: "parameter “lvmVolumeGroup” is “test-vg1”, this form writes “test-vg2”",
    },
    {
      name: "kubusan-storage-thin",
      detail: "parameter “lvmVolumeGroup” is “test-vg1”, this form writes “test-vg2”",
    },
  ]);
  assert.match(text, /kept untouched and NOT overwritten/);
  assert.match(text, /kubusan-storage-linear \(parameter/);
  assert.match(text, /kubusan-storage-thin/);
  // The live-UAT way out: class names follow the resource name 1:1,
  // so a separate setup needs a new name (or deleting unused classes).
  assert.match(text, /StorageClass names follow this resource's name/);
  assert.match(text, /give it a new name \(which generates its own classes\)/);
  assert.match(text, /delete the old classes with kubectl when no volume uses them anymore/);
});
