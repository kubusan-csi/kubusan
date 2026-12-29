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
  TUNING_DEFAULTS,
  classConflictWarning,
  deviceRequirementProblem,
  devicesFrom,
  ensureStorageClasses,
  owningCsvName,
  isAlreadyExists,
  nameInUseMessage,
  operatorInstancesPath,
  ownerCSVName,
  preflightCreate,
  specFrom,
  storageClassConflicts,
  storageClassDocs,
  validateForm,
  type FormState,
  type PreflightVerdict,
  type StorageClassLike,
  type StorageLike,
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
    reserveFloorGB: "10",
    reservePct: "",
    forecastWindow: "",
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
      reserveFloorGB: "",
      reservePct: "",
      forecastWindow: "",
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
      reserveFloorGB: "10",
      reservePct: "",
      forecastWindow: "",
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
    reserveFloorGB: "10",
    reservePct: "",
    forecastWindow: "",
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
    reserveFloorGB: TUNING_DEFAULTS.reserveFloorGB,
    reservePct: TUNING_DEFAULTS.reservePct,
    forecastWindow: TUNING_DEFAULTS.forecastWindow,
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

// --- Operator-context links (issue #528) -----------------------------------
//
// #518's group~version~plural LIST route is dead on OCP 4.22 too
// (maintainer screenshot, same empty view), so crListPath is gone and
// the confirmation box links through these instead.

test("(#528) ownerCSVName reads the OLM ownership annotation off the POST response", () => {
  // The shape OLM stamps on every resource its operator owns.
  const created = {
    apiVersion: "kubusan.io/v1alpha1",
    kind: "KubuSanStorage",
    metadata: {
      name: "kubusan-storage",
      namespace: "kubusan-system",
      annotations: {
        "operators.coreos.com/kubusan-operator.v0.25.2.kubusan-system": "",
      },
    },
  };
  assert.equal(ownerCSVName(created, "kubusan-system"), "kubusan-operator.v0.25.2");
});

test("(#528) ownerCSVName is defensive: wrong shapes, foreign keys, empty middles", () => {
  assert.equal(ownerCSVName(undefined, "ns"), undefined);
  assert.equal(ownerCSVName(null, "ns"), undefined);
  assert.equal(ownerCSVName({}, "ns"), undefined);
  assert.equal(ownerCSVName({ metadata: {} }, "ns"), undefined);
  assert.equal(ownerCSVName({ metadata: { annotations: null } }, "ns"), undefined);
  assert.equal(
    ownerCSVName({ metadata: { annotations: { "kubectl.kubernetes.io/last-applied-configuration": "{}" } } }, "ns"),
    undefined,
    "foreign annotation keys are ignored"
  );
  assert.equal(
    ownerCSVName({ metadata: { annotations: { "operators.coreos.com/kubusan.v1.other-ns": "" } } }, "ns"),
    undefined,
    "a key for another namespace is not this resource's owner"
  );
  assert.equal(
    ownerCSVName({ metadata: { annotations: { "operators.coreos.com/.ns": "" } } }, "ns"),
    undefined,
    "an empty csv name is malformed, not an owner"
  );
});

test("(#528) ownerCSVName picks deterministically when an upgrade left several keys", () => {
  // OLM keeps one key per CSV that ever owned the resource; the link
  // is display-only, so the sorted-last key is the documented pick.
  const created = {
    metadata: {
      annotations: {
        "operators.coreos.com/kubusan.v0.25.1.kubusan-system": "",
        "operators.coreos.com/kubusan.v0.25.2.kubusan-system": "",
      },
    },
  };
  assert.equal(ownerCSVName(created, "kubusan-system"), "kubusan.v0.25.2");
});

test("(#528) the instances route", () => {
  assert.equal(
    operatorInstancesPath("kubusan-operator.v0.25.2", "kubusan-system"),
    "/k8s/ns/kubusan-system/operators.coreos.com~v1alpha1~ClusterServiceVersion/kubusan-operator.v0.25.2/instances"
  );
});

test("(#528 re-test) owningCsvName finds the CSV that owns kubusanstorages", () => {
  const owns = (name: string) => ({
    metadata: { name },
    spec: { customresourcedefinitions: { owned: [{ name: "kubusanstorages.kubusan.io" }] } },
  });
  assert.equal(
    owningCsvName([
      { metadata: { name: "some-other-operator.v1.0.0" }, spec: { customresourcedefinitions: { owned: [{ name: "widgets.example.io" }] } } },
      owns("kubusan-operator.v0.25.6"),
    ]),
    "kubusan-operator.v0.25.6"
  );
  assert.equal(
    owningCsvName([owns("kubusan-operator.v0.25.5"), owns("kubusan-operator.v0.25.6")]),
    "kubusan-operator.v0.25.6",
    "a re-install leaves the higher version sorted last (same rule as ownerCSVName)"
  );
  assert.equal(owningCsvName([]), undefined, "no CSVs (kustomize install) - no link");
  assert.equal(
    owningCsvName([{ metadata: { name: "broken" } }, { metadata: { name: "no-structs" } }]),
    undefined,
    "CSVs without the owned-CRD structure are not owners"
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

// --- Pre-submit conflict checks (issue #520) --------------------------------

// The acceptance fixtures mirror the live repro: a reused name whose
// old classes still point at test-vg1 while the form writes test-vg2.
function preflightFixture(over: Partial<FormState> = {}): FormState {
  return tuningState({
    name: "kubusan-storage",
    namespace: "kubusan-system",
    vgName: "test-vg2",
    ...over,
  });
}

// The class documents a live wizard run wrote for kubusan-storage /
// test-vg1, exactly as the API server would return them (defaults
// present, plus a 409-throwing fake create — the #510 backstop the
// real submit still uses for classes).
function classesFor(vg: string, mode: string): StorageClassLike {
  return {
    provisioner: "kubusan.io",
    parameters: { lvmVolumeGroup: vg, mode: mode },
    reclaimPolicy: "Delete",
  };
}

// Runs the component's exact submit order over injected fixtures:
// preflight FIRST, and the writes (CR create, then the #510 class
// step) only when the verdict is clean.  Every create call is
// recorded so each error path can assert it stayed at zero.
async function submitLikeForm(
  state: FormState,
  withClasses: boolean,
  fixtures: {
    storages?: StorageLike[];
    classes?: Record<string, StorageClassLike | undefined>;
    listError?: unknown;
    classGetError?: unknown;
  }
): Promise<{
  verdict: PreflightVerdict;
  creates: string[];
  outcomes: Array<{ name: string; status: string }>;
}> {
  const creates: string[] = [];
  const verdict = await preflightCreate(
    state,
    withClasses,
    () =>
      fixtures.listError !== undefined
        ? Promise.reject(fixtures.listError)
        : Promise.resolve(fixtures.storages || []),
    (name) =>
      fixtures.classGetError !== undefined
        ? Promise.reject(fixtures.classGetError)
        : Promise.resolve(fixtures.classes ? fixtures.classes[name] : undefined)
  );
  if (!verdict.ok) {
    return { verdict, creates, outcomes: [] };
  }
  creates.push(state.name); // the KubuSanStorage create
  const outcomes = withClasses
    ? await ensureStorageClasses(
        storageClassDocs(state.name, state.vgName),
        (doc) => {
          const n = String((doc.metadata as { name: string }).name);
          creates.push(n);
          return fixtures.classes && fixtures.classes[n]
            ? Promise.reject({ status: 409, reason: "AlreadyExists" })
            : Promise.resolve({});
        },
        (n) => Promise.resolve(fixtures.classes ? fixtures.classes[n] : undefined)
      )
    : [];
  return { verdict, creates, outcomes };
}

const bothModes = (vg: string) => ({
  "kubusan-storage-linear": classesFor(vg, "Linear"),
  "kubusan-storage-thin": classesFor(vg, "Thin"),
});

test("(a) an existing name errors with no create call", async () => {
  const run = await submitLikeForm(
    preflightFixture(),
    true,
    { storages: [{ metadata: { name: "kubusan-storage" }, spec: { vgName: "test-vg1" } }] }
  );
  assert.equal(run.verdict.ok, false);
  const hits = (run.verdict as { hits: Array<{ kind: string; message: string }> }).hits;
  assert.deepEqual(hits.map((h) => h.kind), ["name"]);
  assert.match(hits[0].message, /already in use/);
  assert.match(hits[0].message, /kubusan-storage/);
  // The 409 backstop uses the SAME sentence (no raw status blob).
  assert.equal(hits[0].message, nameInUseMessage("kubusan-storage", "kubusan-system"));
  assert.deepEqual(run.creates, []);
});

test("(b) a VG claimed by another CR errors naming it, no create", async () => {
  const run = await submitLikeForm(
    preflightFixture(),
    true,
    { storages: [{ metadata: { name: "old-setup" }, spec: { vgName: "test-vg2" } }] }
  );
  assert.equal(run.verdict.ok, false);
  const hits = (run.verdict as { hits: Array<{ kind: string; message: string }> }).hits;
  assert.deepEqual(hits.map((h) => h.kind), ["vg"]);
  assert.match(hits[0].message, /test-vg2/);
  assert.match(hits[0].message, /old-setup/); // names the claimer
  assert.match(hits[0].message, /Nothing was created/);
  assert.deepEqual(run.creates, []);
});

test("(b') an on-disk VG claimed by NO CR stays legal (docs/1 flow)", async () => {
  // The inventory may KNOW the VG (that is the extend flow the form
  // handles separately); preflight only refuses when a CR in the
  // namespace claims it.  Other CRs with other VGs are no concern.
  const run = await submitLikeForm(
    preflightFixture(),
    true,
    { storages: [{ metadata: { name: "other-setup" }, spec: { vgName: "different-vg" } }] }
  );
  assert.equal(run.verdict.ok, true);
  assert.deepEqual(run.creates, ["kubusan-storage", "kubusan-storage-linear", "kubusan-storage-thin"]);
});

test("(b'') the same-name CR is the name hit, never a VG hit too", async () => {
  const run = await submitLikeForm(
    preflightFixture({ vgName: "test-vg1" }),
    false,
    { storages: [{ metadata: { name: "kubusan-storage" }, spec: { vgName: "test-vg1" } }] }
  );
  const hits = (run.verdict as { hits: Array<{ kind: string }> }).hits;
  assert.deepEqual(hits.map((h) => h.kind), ["name"]);
  assert.deepEqual(run.creates, []);
});

test("(c) equivalent existing classes adopt silently — flow unchanged", async () => {
  // The legal recreate after deleting the CR (issue #510): the
  // pre-flight stays quiet and the class step adopts on its 409.
  const run = await submitLikeForm(preflightFixture({ vgName: "test-vg1" }), true, {
    classes: bothModes("test-vg1"),
  });
  assert.equal(run.verdict.ok, true);
  assert.deepEqual(run.creates, [
    "kubusan-storage",
    "kubusan-storage-linear",
    "kubusan-storage-thin",
  ]);
  assert.deepEqual(run.outcomes.map((o) => o.status), ["adopted", "adopted"]);
});

test("(d) divergent existing classes error BEFORE any create call", async () => {
  // The live repro: reused-adjacent name, classes still on test-vg1,
  // form writes test-vg2 — the wizard must NOT create the CR.
  const run = await submitLikeForm(preflightFixture(), true, {
    classes: bothModes("test-vg1"),
  });
  assert.equal(run.verdict.ok, false);
  const hits = (run.verdict as { hits: Array<{ kind: string; message: string }> }).hits;
  assert.deepEqual(hits.map((h) => h.kind), ["class", "class"]);
  assert.match(hits[0].message, /kubusan-storage-linear/);
  assert.match(hits[0].message, /lvmVolumeGroup/);
  assert.match(hits[0].message, /test-vg1/);
  assert.match(hits[1].message, /kubusan-storage-thin/);
  assert.deepEqual(run.creates, []); // no CR, no classes
});

test("(e) a fresh setup flows exactly as before", async () => {
  const run = await submitLikeForm(preflightFixture(), true, {});
  assert.equal(run.verdict.ok, true);
  assert.deepEqual(run.creates, [
    "kubusan-storage",
    "kubusan-storage-linear",
    "kubusan-storage-thin",
  ]);
  assert.deepEqual(run.outcomes.map((o) => o.status), ["created", "created"]);
});

test("unreadable KubuSANStorages are an honest read hit, no create", async () => {
  const run = await submitLikeForm(preflightFixture(), true, {
    listError: { message: "forbidden", response: { status: 403 } },
  });
  assert.equal(run.verdict.ok, false);
  const hits = (run.verdict as { hits: Array<{ kind: string; message: string }> }).hits;
  assert.deepEqual(hits.map((h) => h.kind), ["read"]);
  assert.match(hits[0].message, /forbidden/);
  assert.match(hits[0].message, /Nothing was created/);
  assert.deepEqual(run.creates, []);
});

test("a StorageClass that cannot be read (403) is a read hit, no create", async () => {
  const run = await submitLikeForm(preflightFixture(), true, {
    classGetError: { message: "storageclasses is forbidden", response: { status: 403 } },
  });
  assert.equal(run.verdict.ok, false);
  const hits = (run.verdict as { hits: Array<{ kind: string; message: string }> }).hits;
  assert.deepEqual(hits.map((h) => h.kind), ["read", "read"]);
  assert.deepEqual(run.creates, []);
});

test("without a class step, existing classes are not checked (extend flow)", async () => {
  // Unticked checkbox or extend-existing-VG: the wizard never
  // touches the classes, so divergent ones stay today's business-as-
  // usual (no upfront error).
  const run = await submitLikeForm(preflightFixture(), false, {
    classes: bothModes("test-vg1"),
  });
  assert.equal(run.verdict.ok, true);
  assert.deepEqual(run.creates, ["kubusan-storage"]);
});

test("all hits are reported at once (name and class together)", async () => {
  const run = await submitLikeForm(preflightFixture(), true, {
    storages: [{ metadata: { name: "kubusan-storage" }, spec: { vgName: "test-vg1" } }],
    classes: bothModes("test-vg1"),
  });
  const hits = (run.verdict as { hits: Array<{ kind: string }> }).hits;
  assert.deepEqual(hits.map((h) => h.kind), ["name", "class", "class"]);
  assert.deepEqual(run.creates, []);
});

// --- Device requirement for a to-be-built volume group (issue #527) --------
//
// The live repro: a fresh VG name, onboarding ticked, NO device
// selected, Create accepted -> a KubuSanStorage with devices: [] that
// can never provision.  The gate is pure (the component supplies the
// inventory-derived vgExists); these are its rules plus the
// component's submit ORDER: gate first, so a miss never reaches the
// pre-flight reads or any POST.

function gatedSubmit(
  state: FormState,
  vgExists: boolean,
  withClasses: boolean,
  fixtures: Parameters<typeof submitLikeForm>[2]
): Promise<{
  problem: string | null;
  run: Awaited<ReturnType<typeof submitLikeForm>> | null;
}> {
  const problem = deviceRequirementProblem(state, vgExists);
  if (problem) {
    // The component renders the message at the Devices section and
    // returns — no preflightCreate call, hence no run at all.
    return Promise.resolve({ problem, run: null });
  }
  return submitLikeForm(state, withClasses, fixtures).then((run) => ({
    problem: null,
    run,
  }));
}

test("(#527) fresh VG, onboarding ticked, zero devices: error naming the section, zero POSTs", async () => {
  const run = await gatedSubmit(
    preflightFixture({ enableSetup: true, devices: [] }),
    false,
    true,
    {}
  );
  assert.ok(run.problem, "the gate fires");
  assert.match(run.problem as string, /does not report volume group “test-vg2”/);
  assert.match(run.problem as string, /pvcreate\/vgcreate/);
  assert.match(run.problem as string, /Select at least one device below/);
  assert.match(run.problem as string, /Nothing was created\./);
  assert.equal(run.run, null); // no pre-flight, no CR create, no class creates
});

test("(#527) fresh VG, onboarding unticked: error with ANY device count, zero POSTs", async () => {
  // With enableSetup off the operator runs nothing, so even a full
  // device list would leave the declared volume group never created.
  const runNone = await gatedSubmit(
    preflightFixture({ enableSetup: false, devices: [] }),
    false,
    true,
    {}
  );
  assert.ok(runNone.problem);
  assert.match(runNone.problem as string, /onboarding is not authorized/);
  assert.match(runNone.problem as string, /Tick “Authorize onboarding actions”/);
  assert.equal(runNone.run, null);
  const runSome = await gatedSubmit(
    preflightFixture({ enableSetup: false, devices: [{ wwid: "36001405aaa", allowExistingContent: false }] }),
    false,
    false,
    {}
  );
  assert.ok(runSome.problem, "devices do not substitute for the authorization");
  assert.equal(runSome.run, null);
});

test("(#527) existing VG: zero devices stays legal (extension / read-only)", async () => {
  const run = await gatedSubmit(
    preflightFixture({ devices: [] }),
    true, // vgExists
    false, // the extend flow never creates classes
    {}
  );
  assert.equal(run.problem, null);
  assert.equal(run.run && run.run.verdict.ok, true);
  assert.deepEqual(run.run && run.run.creates, ["kubusan-storage"]);
});

test("(#527) fresh VG with one device: unchanged success path", async () => {
  const run = await gatedSubmit(
    preflightFixture({
      enableSetup: true,
      devices: [{ wwid: "36001405aaa", allowExistingContent: false }],
    }),
    false,
    true,
    {}
  );
  assert.equal(run.problem, null);
  assert.equal(run.run && run.run.verdict.ok, true);
  assert.deepEqual(run.run && run.run.creates, [
    "kubusan-storage",
    "kubusan-storage-linear",
    "kubusan-storage-thin",
  ]);
});

// Issue #663: the capacity reserve knobs (reserveFloorGB, reservePct,
// forecastWindow) follow the same discipline - defaults never land in
// the CR, deviations are written typed, validation mirrors the CRD.
test("capacity reserve knobs: defaults unwritten, deviations typed, CRD-shaped validation", () => {
  const base = specFrom(tuningState({}));
  assert.equal(base.tuning, undefined, "all-default tuning stays absent");
  const spec = specFrom(
    tuningState({ reserveFloorGB: "0", reservePct: "5", forecastWindow: "30m" })
  );
  assert.deepEqual(spec.tuning, {
    reserveFloorGB: 0,
    reservePct: 5,
    forecastWindow: "30m",
  });
  // reservePct "0" equals the shipped off-default: never written.
  assert.equal(
    (specFrom(tuningState({ reservePct: "0" })).tuning as Record<string, unknown>)
      ?.reservePct,
    undefined
  );
  assert.deepEqual(
    validateForm(
      tuningState({ reserveFloorGB: "", reservePct: "", forecastWindow: "" })
    ),
    [],
    "empty is always fine"
  );
  assert.ok(validateForm(tuningState({ reserveFloorGB: "2.5" })).length > 0, "integer on the CR surface");
  assert.ok(validateForm(tuningState({ reservePct: "101" })).length > 0);
  assert.ok(validateForm(tuningState({ forecastWindow: "half" })).length > 0);
  assert.deepEqual(
    validateForm(
      tuningState({ reserveFloorGB: "0", reservePct: "100", forecastWindow: "1h30m" })
    ),
    []
  );
});
