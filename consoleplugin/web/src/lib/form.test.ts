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
  devicesFrom,
  formToYaml,
  specFrom,
  validateForm,
  type FormState,
} from "./form.ts";

test("devicesFrom merges selections and manual ids, keeping the content flag", () => {
  const devices = devicesFrom(
    {
      "wwid-1": { selected: true, allow: false },
      "wwid-2": { selected: false, allow: true },
      "wwid-3": { selected: true, allow: true },
    },
    [{ wwid: "manual-9", allow: false }]
  );
  assert.deepEqual(devices, [
    { wwid: "wwid-1", allowExistingContent: false },
    { wwid: "wwid-3", allowExistingContent: true },
    { wwid: "manual-9", allowExistingContent: false },
  ]);
});

test("formToYaml renders exactly the CR the form describes", () => {
  const yamlText = formToYaml({
    name: "kubusan-storage",
    namespace: "kubusan-system",
    vgName: "kubusan-vg",
    metadataSize: "64",
    enableSetup: true,
    devices: [
      { wwid: "36001405aaa", allowExistingContent: false },
      { wwid: "36001405bbb", allowExistingContent: true },
    ],
  });
  assert.equal(
    yamlText,
    [
      "apiVersion: kubusan.io/v1alpha1",
      "kind: KubuSanStorage",
      "metadata:",
      "  name: kubusan-storage",
      "  namespace: kubusan-system",
      "spec:",
      "  vgName: kubusan-vg",
      "  metadataSize: 64",
      "  enableSetup: true",
      "  devices:",
      "    - wwid: 36001405aaa",
      "    - wwid: 36001405bbb",
      "      allowExistingContent: true",
      "",
    ].join("\n")
  );
});

test("formToYaml keeps the documented empty-device-list entry point", () => {
  const yamlText = formToYaml({
    name: "kubusan-storage",
    namespace: "kubusan-system",
    vgName: "kubusan-vg",
    metadataSize: "",
    enableSetup: false,
    devices: [],
  });
  assert.match(yamlText, /devices: \[\]/);
  assert.doesNotMatch(yamlText, /metadataSize|enableSetup/);
});

test("validateForm refuses what the CRD would refuse", () => {
  const ok: FormState = {
    name: "kubusan-storage",
    namespace: "kubusan-system",
    vgName: "kubusan-vg",
    metadataSize: "64",
    enableSetup: false,
    devices: [{ wwid: "36001405aaa", allowExistingContent: false }],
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
    }),
    {
      vgName: "vg",
      devices: [{ wwid: "w", allowExistingContent: true }],
      metadataSize: 64,
      enableSetup: true,
    }
  );
});
