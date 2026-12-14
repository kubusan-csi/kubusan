// SPDX-License-Identifier: Apache-2.0
//
// node:test tests for the pure inventory helpers (issues #356, #385).
// The assertions are a 1:1 port of the retired
// internal/consoleplugin/assets/device-form.test.mjs.  Runs on a
// plain node (>= 22.18, native TypeScript type stripping) — no npm
// packages involved.

import test from "node:test";
import assert from "node:assert/strict";

import {
  deviceLabel,
  entriesToRows,
  formatSize,
  hasLvmData,
  vgNamesIn,
} from "./inventory.ts";

test("formatSize renders binary units", () => {
  assert.equal(formatSize(0), "size unknown");
  assert.equal(formatSize(undefined), "size unknown");
  assert.equal(formatSize(500), "500 B");
  assert.equal(formatSize(1024), "1.0 KiB");
  assert.equal(formatSize(1099511627776), "1.0 TiB");
});

test("deviceLabel is '<wwid> — <size> — visible on N node(s)'", () => {
  assert.equal(
    deviceLabel({ wwid: "36001405f2a", sizeBytes: 1099511627776, seenOnNodes: ["a", "b"] }),
    "36001405f2a \u2014 1.0 TiB \u2014 visible on 2 nodes"
  );
  assert.equal(
    deviceLabel({ wwid: "naa.1234", sizeBytes: 0, seenOnNodes: ["only"] }),
    "naa.1234 \u2014 size unknown \u2014 visible on 1 node"
  );
  assert.equal(
    deviceLabel({ wwid: "naa.9999" }),
    "naa.9999 \u2014 size unknown \u2014 visible on 0 nodes"
  );
});

test("hasLvmData flags PV presence and owning VGs", () => {
  assert.equal(hasLvmData({ wwid: "x" }), false);
  assert.equal(hasLvmData({ wwid: "x", pvOnNodes: ["n1"] }), true);
  assert.equal(hasLvmData({ wwid: "x", vgName: "foreign-vg" }), true);
});

test("entriesToRows sorts by wwid, flags disks with LVM data, excludes VG members", () => {
  const rows = entriesToRows([
    { wwid: "wwid-b", sizeBytes: 1024 },
    { wwid: "wwid-a", sizeBytes: 2048, seenOnNodes: ["n1"], pvOnNodes: ["n1"] },
    { wwid: "wwid-c", vgName: "foreign-vg" },
  ]);
  assert.deepEqual(
    rows.map((r) => r.wwid),
    ["wwid-a", "wwid-b"],
    "a member of an existing volume group is never offered"
  );
  assert.equal(rows[0].hasData, true, "pvOnNodes marks the disk as holding data");
  assert.equal(rows[1].hasData, false, "a bare disk carries no data");
});

test("entriesToRows accepts an absent inventory", () => {
  assert.deepEqual(entriesToRows(undefined), []);
});

test("vgNamesIn lists reported volume groups sorted and deduplicated", () => {
  assert.deepEqual(
    vgNamesIn([
      { wwid: "a", vgName: "test-vg1" },
      { wwid: "b", vgName: "other-vg" },
      { wwid: "c", vgName: "test-vg1" },
      { wwid: "d" },
    ]),
    ["other-vg", "test-vg1"]
  );
  assert.deepEqual(vgNamesIn(undefined), []);
});
