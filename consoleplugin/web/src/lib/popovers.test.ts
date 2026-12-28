// SPDX-License-Identifier: Apache-2.0
//
// node:test coverage for the pure popover helpers (issue #461).
// Same runner convention as overview.test.ts.

import { strict as assert } from "node:assert";
import test from "node:test";

import {
  alertDeepLink,
  alertSeverityTally,
  conditionRows,
  firingAlerts,
  isStorageGraphLink,
  vgRows,
  type OverviewObject,
  type VectorResponse,
} from "./popovers.ts";

function vector(
  samples: [Record<string, string | undefined>, number][] = [],
): VectorResponse {
  return {
    resultType: "vector",
    result: samples.map(([metric, v]) => ({ metric, value: [0, String(v)] })),
  };
}

test("firingAlerts keeps name, severity and storage, sorted by name", () => {
  const got = firingAlerts(
    vector([
      [
        { alertname: "KubuSANVGAlmostFull", severity: "warning", storage: "s2" },
        1,
      ],
      [
        { alertname: "KubuSANHostIDMismatch", severity: "critical", storage: "s1" },
        1,
      ],
    ]),
  );
  assert.deepEqual(got.map((a) => a.name), [
    "KubuSANHostIDMismatch",
    "KubuSANVGAlmostFull",
  ]);
  assert.equal(got[0].severity, "critical");
  assert.equal(got[1].storage, "s2");
});

test("firingAlerts renders absent or malformed data as empty", () => {
  assert.deepEqual(firingAlerts(undefined), []);
  assert.deepEqual(firingAlerts({ resultType: "matrix", result: [] }), []);
  assert.deepEqual(firingAlerts({ resultType: "vector" }), []);
});

test("vgRows joins size and free on (storage, vg)", () => {
  const rows = vgRows(
    vector([
      [{ storage: "b", vg: "vg2" }, 100],
      [{ storage: "a", vg: "vg1" }, 1000],
      [{ storage: "a", vg: "vg0" }, 500],
    ]),
    vector([
      [{ storage: "a", vg: "vg1" }, 250],
      [{ storage: "a", vg: "vg0" }, 500],
      [{ storage: "b", vg: "vg2" }, 100],
    ]),
  );
  assert.deepEqual(
    rows.map((r) => `${r.storage}/${r.vg}`),
    ["a/vg0", "a/vg1", "b/vg2"],
  );
  assert.equal(rows[1].used, 750);
  assert.ok(Math.abs(rows[1].usedFraction - 0.75) < 1e-9);
  assert.equal(rows[0].used, 0);
  assert.equal(rows[0].usedFraction, 0); // full free == 0% used, not NaN
  assert.equal(rows[2].used, 0);
});

test("vgRows renders a zero-size VG as an honest NaN fraction", () => {
  const rows = vgRows(
    vector([[{ storage: "s", vg: "empty" }, 0]]),
    vector([[{ storage: "s", vg: "empty" }, 0]]),
  );
  assert.equal(rows.length, 1);
  assert.equal(rows[0].used, 0);
  assert.ok(Number.isNaN(rows[0].usedFraction)); // 0/0 is unknown, never 0%
});

test("vgRows keeps VGs present in only one gauge, floors negative used at 0", () => {
  const rows = vgRows(vector([[{ storage: "s", vg: "only-size" }, 64]]), vector([]));
  // size-only series: row exists with NaN math until both gauges agree
  assert.equal(rows.length, 1);
  assert.ok(Number.isNaN(rows[0].used));

  const rotated = vgRows(
    vector([[{ storage: "s", vg: "vg" }, 100]]),
    vector([[{ storage: "s", vg: "vg" }, 130]]),
  );
  assert.equal(rotated[0].used, 0); // scrape rotation, not negative space
});

test("conditionRows flags problems by the CRD's polarity", () => {
  const obj: OverviewObject = {
    metadata: { name: "storage" },
    status: {
      conditions: [
        { type: "Available", status: "True" },
        { type: "Configured", status: "False", message: "vg missing" },
        { type: "Abnormal", status: "True", message: "thin pool down" },
        { type: "Covered", status: "True" },
        { type: "Whatever", status: "Unknown" },
      ],
    },
  };
  const rows = conditionRows(obj);
  assert.deepEqual(
    rows.map((r) => `${r.type}=${r.status}${r.problem ? "!" : ""}`),
    [
      "Available=True",
      "Configured=False!",
      "Abnormal=True!",
      "Covered=True",
      "Whatever=Unknown",
    ],
  );
  assert.equal(rows[1].message, "vg missing");
});

test("isStorageGraphLink matches only the console's KubuSAN storage query-browser anchor", () => {
  const href = "/monitoring/query-browser?query0=kubusan_storage_vg_size_bytes&namespace=openshift-monitoring";
  assert.equal(
    isStorageGraphLink(href, "View KubuSAN storage metrics in query browser"),
    true,
    "the console's own anchor around our sparkline redirects",
  );
  assert.equal(
    isStorageGraphLink(href, "View CPU metrics in query browser"),
    false,
    "another row's graph keeps its destination",
  );
  assert.equal(
    isStorageGraphLink("/monitoring/dashboards/kubusan-dashboards", "View KubuSAN storage metrics in query browser"),
    false,
    "our dashboard path must never be re-redirected",
  );
  assert.equal(isStorageGraphLink(href, null), false, "no label, no claim");
});

test("alertSeverityTally counts critical as errors and warning as warnings", () => {
  const tally = alertSeverityTally([
    { name: "A", severity: "critical", storage: "" },
    { name: "B", severity: "warning", storage: "" },
    { name: "C", severity: "warning", storage: "" },
    { name: "D", severity: "info", storage: "" },
    { name: "E", severity: "", storage: "" },
  ]);
  assert.deepEqual(tally, { warnings: 2, errors: 1 });
});

test("alertDeepLink targets the query browser with a firing-selector", () => {
  const link = alertDeepLink("KubuSanVGSpaceLow");
  assert.ok(link.startsWith("/monitoring/query-browser?query0="));
  assert.equal(
    decodeURIComponent(link.slice("/monitoring/query-browser?query0=".length)),
    'ALERTS{alertname="KubuSanVGSpaceLow",alertstate="firing"}',
  );
});

test("alertDeepLink stays selector-safe for hostile names", () => {
  const link = alertDeepLink('x",y');
  assert.ok(!decodeURIComponent(link).includes('",y'));
});
