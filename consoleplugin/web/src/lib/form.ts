// SPDX-License-Identifier: Apache-2.0
//
// Pure form-state helpers for the KubuSAN console plugin form (issues
// #356, #385): what the submitted devices are, the exact YAML the
// form state describes, and the CRD-mirroring validation.  Exported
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

// A manually added device id the inventory does not know (yet).
export interface ManualDevice {
  wwid: string;
  allow: boolean;
}

// One inventory selection: picked? content confirmation armed?
export interface DeviceSelection {
  selected: boolean;
  allow: boolean;
}

// The whole form state (YAML tab and validation input).
export interface FormState {
  name: string;
  namespace: string;
  vgName: string;
  metadataSize: string;
  enableSetup: boolean;
  devices: SubmittedDevice[];
}

// devicesFrom collects the submitted spec.devices entries from
// inventory selections ({wwid -> {selected, allow}}) plus manually
// added ids.
export function devicesFrom(
  selections: Record<string, DeviceSelection>,
  manual: ManualDevice[] | undefined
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
  (manual || []).forEach((m) => {
    if (m && m.wwid) {
      devices.push({ wwid: m.wwid, allowExistingContent: !!m.allow });
    }
  });
  return devices;
}

// formToYaml renders the document the form state describes - the
// YAML tab's degrade path to the stock editor (issue #356: "the form
// must degrade to the stock YAML editor").
export function formToYaml(state: FormState): string {
  const lines: string[] = [];
  lines.push("apiVersion: " + STORAGE.group + "/" + STORAGE.version);
  lines.push("kind: " + STORAGE.kind);
  lines.push("metadata:");
  lines.push("  name: " + (state.name || DEFAULT_CR_NAME));
  lines.push("  namespace: " + (state.namespace || DEFAULT_NAMESPACE));
  lines.push("spec:");
  lines.push("  vgName: " + (state.vgName || "<volume-group-name>"));
  if (state.metadataSize) {
    lines.push("  metadataSize: " + state.metadataSize);
  }
  if (state.enableSetup) {
    lines.push("  enableSetup: true");
  }
  const devices = state.devices || [];
  if (!devices.length) {
    lines.push("  devices: []");
  } else {
    lines.push("  devices:");
    devices.forEach((d) => {
      lines.push("    - wwid: " + d.wwid);
      if (d.allowExistingContent) {
        lines.push("      allowExistingContent: true");
      }
    });
  }
  return lines.join("\n") + "\n";
}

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
  return spec;
}
