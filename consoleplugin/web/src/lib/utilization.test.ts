// SPDX-License-Identifier: Apache-2.0
//
// node:test coverage for the utilization-tile helpers (issue #435
// phase B).  Run by `npm test` like ./form.test.ts and ./overview.test.ts.

import { strict as assert } from "node:assert";
import { test } from "node:test";

import {
  humanizeBytes,
  vgTotalQuery,
  vgUtilizationQuery,
  VG_TOTAL_QUERY,
  VG_USED_QUERY,
} from "./utilization.ts";

test("queries target the issue #286 capacity gauges", () => {
  assert.equal(
    vgUtilizationQuery(),
    "sum(kubusan_storage_vg_size_bytes - kubusan_storage_vg_free_bytes)",
  );
  assert.equal(vgTotalQuery(), "sum(kubusan_storage_vg_size_bytes)");
  // The console passes node roles; storage capacity ignores them.
  assert.equal(vgUtilizationQuery(["worker", "master"]), VG_USED_QUERY);
  assert.equal(vgTotalQuery(["worker"]), VG_TOTAL_QUERY);
});

test("humanizeBytes renders binary units", () => {
  assert.deepEqual(humanizeBytes(0), { string: "0 B", value: 0, unit: "B" });
  assert.deepEqual(humanizeBytes(1023), {
    string: "1023 B",
    value: 1023,
    unit: "B",
  });
  assert.deepEqual(humanizeBytes(1024), {
    string: "1 KiB",
    value: 1,
    unit: "KiB",
  });
  assert.deepEqual(humanizeBytes("1610612736"), {
    string: "1.5 GiB",
    value: 1.5,
    unit: "GiB",
  });
  assert.deepEqual(humanizeBytes(1024 ** 4), {
    string: "1 TiB",
    value: 1,
    unit: "TiB",
  });
});

test("humanizeBytes caps at EiB and floors negatives", () => {
  const exbibytes = humanizeBytes(1024 ** 6 * 3);
  assert.equal(exbibytes.unit, "EiB");
  // size-free across different fresh-node maxima may go negative
  // mid-rotation; the truthful floor for a bar is 0.
  const neg = humanizeBytes(-5);
  assert.deepEqual(neg, { string: "0 B", value: 0, unit: "B" });
});

test("humanizeBytes yields empty for gaps", () => {
  const gap = humanizeBytes(NaN);
  assert.equal(gap.string, "");
  assert.ok(Number.isNaN(gap.value));
  const junk = humanizeBytes("not-a-number");
  assert.equal(junk.string, "");
});
