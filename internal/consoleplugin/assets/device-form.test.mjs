// SPDX-License-Identifier: Apache-2.0
//
// Node tests for the console plugin form (issue #356).  There is no
// npm install step anywhere near the repo: this file shims just enough
// of SystemJS to load the hand-written module, injects inert mocks for
// its two externals, and asserts the pure helpers plus the manifest
// shape.  Run with:
//   node --test internal/consoleplugin/assets/device-form.test.mjs

import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";

const moduleSource = readFileSync(new URL("./device-form.js", import.meta.url), "utf8");

// loadForm evaluates device-form.js through a minimal System.register
// shim and returns the module's exports after running its setters
// against mock "react" and "@openshift-console/dynamic-plugin-sdk"
// namespaces.
function loadForm() {
  const exported = {};
  let registered = null;
  const sandbox = {
    System: {
      register: (deps, factory) => {
        registered = { deps, factory };
      },
    },
  };
  // The file is a plain script whose only global reference is System,
  // so a function wrapper with System injected is the whole shim.
  new Function("System", moduleSource)(sandbox.System);
  assert.ok(registered, "device-form.js must call System.register");
  assert.deepEqual(
    registered.deps,
    ["react", "@openshift-console/dynamic-plugin-sdk"],
    "the module must depend on exactly the two console externals"
  );

  const reactMock = {
    default: { createElement: (type, props, ...children) => ({ type, props, children }) },
    useState: (initial) => [initial, () => {}],
    useMemo: (fn) => fn(),
  };
  const sdkMock = {
    useK8sWatchResource: () => [null, false, null],
    k8sCreate: async () => ({}),
  };
  const mocks = { react: reactMock, "@openshift-console/dynamic-plugin-sdk": sdkMock };

  const { setters, execute } = registered.factory(
    (name, value) => {
      exported[name] = value;
    },
    { id: "device-form" }
  );
  registered.deps.forEach((dep, i) => setters[i](mocks[dep]));
  execute();
  return exported;
}

test("module exports the form component and the pure helpers", () => {
  const m = loadForm();
  assert.equal(typeof m.default, "function", "default export is the form component");
  for (const helper of [
    "formatSize",
    "deviceLabel",
    "hasLvmData",
    "entriesToRows",
    "devicesFrom",
    "formToYaml",
    "validateForm",
  ]) {
    assert.equal(typeof m[helper], "function", helper + " is exported as a function");
  }
});

test("formatSize renders binary units", () => {
  const { formatSize } = loadForm();
  assert.equal(formatSize(0), "size unknown");
  assert.equal(formatSize(undefined), "size unknown");
  assert.equal(formatSize(500), "500 B");
  assert.equal(formatSize(1024), "1.0 KiB");
  assert.equal(formatSize(1099511627776), "1.0 TiB");
});

test("deviceLabel is '<wwid> — <size> — visible on N node(s)'", () => {
  const { deviceLabel } = loadForm();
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

test("entriesToRows sorts by wwid and flags disks with LVM data", () => {
  const { entriesToRows } = loadForm();
  const rows = entriesToRows([
    { wwid: "wwid-b", sizeBytes: 1024 },
    { wwid: "wwid-a", sizeBytes: 2048, seenOnNodes: ["n1"], pvOnNodes: ["n1"] },
    { wwid: "wwid-c", vgName: "foreign-vg" },
  ]);
  assert.deepEqual(rows.map((r) => r.wwid), ["wwid-a", "wwid-b", "wwid-c"]);
  assert.equal(rows[0].hasData, true, "pvOnNodes marks the disk as holding data");
  assert.equal(rows[1].hasData, false, "a bare disk carries no data");
  assert.equal(rows[2].hasData, true, "a reporting owning VG marks the disk");
  assert.equal(rows[2].vgName, "foreign-vg");
});

test("devicesFrom merges selections and manual ids, keeping the content flag", () => {
  const { devicesFrom } = loadForm();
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
  const { formToYaml } = loadForm();
  const yamlText = formToYaml({
    name: "kubusan-storage",
    namespace: "kubusan-system",
    vgName: "kubusan-vg",
    metadataSize: 64,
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
  const { formToYaml } = loadForm();
  const yamlText = formToYaml({
    name: "kubusan-storage",
    namespace: "kubusan-system",
    vgName: "kubusan-vg",
    devices: [],
  });
  assert.match(yamlText, /devices: \[\]/);
  assert.doesNotMatch(yamlText, /metadataSize|enableSetup/);
});

test("validateForm refuses what the CRD would refuse", () => {
  const { validateForm } = loadForm();
  const ok = {
    name: "kubusan-storage",
    vgName: "kubusan-vg",
    metadataSize: "64",
    devices: [{ wwid: "36001405aaa" }],
  };
  assert.deepEqual(validateForm(ok), []);
  assert.deepEqual(validateForm({ ...ok, name: "" }), ["a resource name is required"]);
  assert.ok(validateForm({ ...ok, vgName: "" }).length > 0, "vgName is required");
  assert.ok(validateForm({ ...ok, vgName: "hat space" }).length > 0);
  assert.ok(validateForm({ ...ok, metadataSize: "7" }).length > 0);
  assert.ok(validateForm({ ...ok, metadataSize: "4097" }).length > 0);
  assert.ok(validateForm({ ...ok, devices: [{ wwid: "/dev/sda" }] }).length > 0,
    "a device path is not a storage device id");
});
