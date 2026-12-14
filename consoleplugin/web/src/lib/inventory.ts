// SPDX-License-Identifier: Apache-2.0
//
// Pure inventory helpers for the KubuSAN console plugin form (issues
// #356, #385).  Exported separately from the component so `node:test`
// can run them without React, webpack or the console SDK present.
// The behaviour is a 1:1 port of the retired hand-written
// SystemJS module (internal/consoleplugin/assets/device-form.js).

// One entry of the well-known KubuSanDeviceInventory instance
// (api/v1alpha1/deviceinventory_types.go, shortName kdevinv, docs/1
// "Look first").  Only the fields the form renders are typed here.
export interface DeviceInventoryEntry {
  wwid: string;
  sizeBytes?: number;
  seenOnNodes?: string[];
  pvOnNodes?: string[];
  vgName?: string;
}

// One rendered device row (deterministic order, content flag folded
// in from the inventory signals).  Rows only ever describe disks that
// belong to no volume group - entriesToRows filters members out.
export interface DeviceRow {
  wwid: string;
  label: string;
  hasData: boolean;
}

// formatSize renders a byte count the way the label needs it:
// binary units, one decimal, "size unknown" for absent garbage.
export function formatSize(bytes: number | undefined): string {
  if (typeof bytes !== "number" || !isFinite(bytes) || bytes <= 0) {
    return "size unknown";
  }
  const units = ["B", "KiB", "MiB", "GiB", "TiB", "PiB"];
  let value = bytes;
  let i = 0;
  while (value >= 1024 && i < units.length - 1) {
    value = value / 1024;
    i += 1;
  }
  if (i === 0) {
    return Math.round(value) + " B";
  }
  return value.toFixed(1) + " " + units[i];
}

// deviceLabel is the row text: '<wwid> — <size> — visible on N
// node(s)'.  The node count is the sharing picture of the inventory
// (docs/1): a fully zoned LUN shows every node.
export function deviceLabel(entry: DeviceInventoryEntry): string {
  const seen = (entry.seenOnNodes || []).length;
  return (
    entry.wwid +
    " \u2014 " +
    formatSize(entry.sizeBytes) +
    " \u2014 visible on " +
    seen +
    (seen === 1 ? " node" : " nodes")
  );
}

// hasLvmData is the inventory's "this disk already carries a PV"
// signal (pvOnNodes non-empty, or the owning VG reported); it is
// what forces the per-device content confirmation.
export function hasLvmData(entry: DeviceInventoryEntry): boolean {
  return (entry.pvOnNodes || []).length > 0 || !!entry.vgName;
}

// vgNamesIn lists the volume group names the inventory reports
// (sorted, deduplicated) - what lets the form tell "new volume group"
// from "extend this existing one".
export function vgNamesIn(
  entries: DeviceInventoryEntry[] | undefined
): string[] {
  const names = new Set<string>();
  (entries || []).forEach((entry) => {
    if (entry.vgName) {
      names.add(entry.vgName);
    }
  });
  return Array.from(names).sort();
}

// entriesToRows turns status.devices into deterministic form rows
// (sorted by wwid: the inventory's set order is not).  Disks the
// inventory reports as members of an existing volume group are
// EXCLUDED: the create form creates fresh volume groups, and offering
// a foreign VG's member for "overwrite" invites destroying a running
// storage (the executor refuses it anyway).  Adopting an existing VG
// is the documented kubectl path (docs/1).
export function entriesToRows(
  entries: DeviceInventoryEntry[] | undefined
): DeviceRow[] {
  return (entries || [])
    .filter((entry) => !entry.vgName)
    .slice()
    .sort((a, b) => {
      if (a.wwid === b.wwid) {
        return 0;
      }
      return a.wwid < b.wwid ? -1 : 1;
    })
    .map((entry) => ({
      wwid: entry.wwid,
      label: deviceLabel(entry),
      hasData: hasLvmData(entry),
    }));
}
