// SPDX-License-Identifier: Apache-2.0
//
// node:test coverage for the pure overview roll-up (issue #435).
// Same runner convention as form.test.ts / inventory.test.ts.

import { strict as assert } from "node:assert";
import test from "node:test";

import {
  kubusanOverviewHealth,
  storageIssue,
  type OverviewObject,
} from "./overview.ts";

function obj(
  name: string,
  namespace: string | undefined,
  conditions: Record<string, string>,
): OverviewObject {
  return {
    metadata: namespace ? { name, namespace } : { name },
    status: {
      conditions: Object.entries(conditions).map(([type, status]) => ({
        type,
        status,
      })),
    },
  };
}

const loaded = <T extends OverviewObject>(data: T[]) => ({
  loaded: true,
  data,
});
const notLoaded = () => ({ loaded: false, data: [] as OverviewObject[] });

test("storageIssue maps the condition contract", () => {
  assert.equal(storageIssue(obj("s", "ns", {})), null);
  assert.equal(
    storageIssue(obj("s", "ns", { Covered: "True", Configured: "True" }))?.state,
    undefined,
  );
  assert.equal(storageIssue(obj("s", "ns", { Covered: "False" }))?.state, "WARNING");
  assert.equal(
    storageIssue(obj("s", "ns", { Configured: "False" }))?.state,
    "ERROR",
  );
  assert.equal(
    storageIssue(obj("s", "ns", { Abnormal: "True" }))?.state,
    "ERROR",
  );
  assert.equal(
    storageIssue(obj("s", "ns", { HostIDMismatch: "True" }))?.reason,
    "sanlock host_id mismatch",
  );
  // ERROR wins over WARNING when both are set.
  assert.equal(
    storageIssue(obj("s", "ns", { Covered: "False", Abnormal: "True" }))?.state,
    "ERROR",
  );
});

test("watch not yet loaded -> LOADING", () => {
  const h = kubusanOverviewHealth({ storages: notLoaded(), volumes: notLoaded() });
  assert.equal(h.state, "LOADING");
});

test("storage watch error -> ERROR", () => {
  const h = kubusanOverviewHealth({
    storages: { loaded: true, loadError: new Error("boom"), data: [] },
    volumes: notLoaded(),
  });
  assert.equal(h.state, "ERROR");
  assert.match(h.message ?? "", /could not load/);
});

test("no storage CR -> OK with a telling message", () => {
  const h = kubusanOverviewHealth({ storages: loaded([]), volumes: notLoaded() });
  assert.equal(h.state, "OK");
  assert.match(h.message ?? "", /no KubuSAN storage configured/);
});

test("healthy storages and volumes summarize", () => {
  const storages = loaded([
    obj("kubusan-storage", "kubusan-system", { Covered: "True", Configured: "True" }),
    obj("other", "ns2", { Covered: "True", Configured: "True" }),
  ]);
  const volumes = loaded([
    obj("pvc-1", "app", { Available: "True" }),
    obj("pvc-2", "app", {}),
  ]);
  const h = kubusanOverviewHealth({ storages, volumes });
  assert.equal(h.state, "OK");
  assert.equal(h.message, "2 storages, 2 volumes");
});

test("one degraded storage wins and names the reason", () => {
  const storages = loaded([
    obj("good", "kubusan-system", { Covered: "True", Configured: "True" }),
    obj("bad", "kubusan-system", { Configured: "False" }),
  ]);
  const h = kubusanOverviewHealth({ storages, volumes: loaded([]) });
  assert.equal(h.state, "ERROR");
  assert.match(h.message ?? "", /kubusan-system\/bad: volume group not configured/);
  assert.match(h.message ?? "", /^2 storages, 0 volumes; /);
});

test("degraded volumes raise a WARNING", () => {
  const storages = loaded([
    obj("s", "ns", { Covered: "True", Configured: "True" }),
  ]);
  const volumes = loaded([
    obj("pvc-1", "app", { Abnormal: "True" }),
    obj("pvc-2", "app", { Available: "True" }),
    obj("pvc-3", "app", { Available: "False" }), // provisioning, not degraded
  ]);
  const h = kubusanOverviewHealth({ storages, volumes });
  assert.equal(h.state, "WARNING");
  assert.match(h.message ?? "", /3 volumes \(1 degraded\)/);
});

test("storage ERROR outranks a volume WARNING", () => {
  const storages = loaded([obj("s", "ns", { Abnormal: "True" })]);
  const volumes = loaded([obj("pvc-1", "app", { Abnormal: "True" })]);
  const h = kubusanOverviewHealth({ storages, volumes });
  assert.equal(h.state, "ERROR");
  assert.match(h.message ?? "", /needs administrator attention/);
});

test("unloaded volumes do not block the storage verdict", () => {
  const storages = loaded([obj("s", "ns", { Covered: "False" })]);
  const h = kubusanOverviewHealth({ storages, volumes: notLoaded() });
  assert.equal(h.state, "WARNING");
  assert.match(h.message ?? "", /devices missing on some nodes/);
  assert.doesNotMatch(h.message ?? "", /volumes/);
});

test("warning alerts degrade an OK verdict and add counts", () => {
  const storages = loaded([obj("s", "ns", { Covered: "True", Configured: "True" })]);
  const h = kubusanOverviewHealth({ storages, volumes: notLoaded() }, { warnings: 2, errors: 0 });
  assert.equal(h.state, "WARNING");
  assert.match(h.message ?? "", /1 storage, 2 warnings/);
});

test("critical alerts outrank warnings in the tally", () => {
  const storages = loaded([obj("s", "ns", { Covered: "True", Configured: "True" })]);
  const h = kubusanOverviewHealth({ storages, volumes: notLoaded() }, { warnings: 1, errors: 3 });
  assert.equal(h.state, "ERROR");
  assert.match(h.message ?? "", /3 errors, 1 warning\b/);
});

test("CR ERROR wins over alert warnings", () => {
  const storages = loaded([obj("bad", "ns", { Configured: "False" })]);
  const h = kubusanOverviewHealth({ storages, volumes: notLoaded() }, { warnings: 1, errors: 0 });
  assert.equal(h.state, "ERROR");
  assert.match(h.message ?? "", /1 warning/);
});

test("zero-count alerts keep the summary clean", () => {
  const storages = loaded([obj("s", "ns", { Covered: "True", Configured: "True" })]);
  const h = kubusanOverviewHealth({ storages, volumes: loaded([]) }, { warnings: 0, errors: 0 });
  assert.equal(h.state, "OK");
  assert.equal(h.message, "1 storage, 0 volumes");
});

test("alert counts survive the empty-storage branch", () => {
  const h = kubusanOverviewHealth(
    { storages: loaded([]), volumes: notLoaded() },
    { warnings: 0, errors: 1 },
  );
  assert.equal(h.state, "ERROR");
  assert.match(h.message ?? "", /no KubuSAN storage configured, 1 error, 0 warnings/);
});
