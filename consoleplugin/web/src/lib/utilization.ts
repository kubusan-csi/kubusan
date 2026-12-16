// SPDX-License-Identifier: Apache-2.0
//
// Pure helpers behind the cluster Overview utilization tile
// (issue #435 phase B).  Kept free of SDK/React imports so `node:test`
// runs them directly - the same split as ./overview.ts.
//
// The tile reports the managed volume-group capacity, i.e. the fleet
// view the cluster controllers already distill onto KubuSanStorage
// status and issue #286 exports as gauges:
//
//   kubusan_storage_vg_size_bytes{storage,vg}   total VG extents
//   kubusan_storage_vg_free_bytes{storage,vg}   allocatable VG space
//
// Both are max-over-fresh-nodes series (the inventory's anti-flap
// rule), so summing across vg/storage labels answers "how much of the
// provisioned storage pool is consumed, in total" for every common
// shape: one storage with one VG, one storage with several VGs, or
// (kustomize) several storages.  When the operator has never had a
// fresh node report, the series are simply absent and the tile renders
// empty - the honest "unknown", never a fake zero.

export const VG_USED_QUERY =
  "sum(kubusan_storage_vg_size_bytes - kubusan_storage_vg_free_bytes)";
export const VG_TOTAL_QUERY = "sum(kubusan_storage_vg_size_bytes)";

// The console passes the node-role filter to every utilization
// provider (the CPU/memory tiles restrict their queries with it).
// Storage capacity is not a per-node dimension - the gauges already
// distill the whole shared SAN across nodes - so the argument is
// accepted and deliberately ignored.
export function vgUtilizationQuery(_nodeTypes?: string[]): string {
  return VG_USED_QUERY;
}

export function vgTotalQuery(_nodeTypes?: string[]): string {
  return VG_TOTAL_QUERY;
}

// Binary (1024-based) byte humanization, matching the console's own
// bytes tiles.  The console hands us PromQL scalars as strings and
// calls back with NaN for gaps; an empty string is what the stock
// humanizeBytes yields there.
const BYTE_UNITS = ["", "KiB", "MiB", "GiB", "TiB", "PiB", "EiB"] as const;

export interface HumanizeBytesResult {
  string: string;
  value: number;
  unit: string;
}

export function humanizeBytes(
  value: string | number,
  _initialUnit?: string,
  _preferredUnit?: string,
): HumanizeBytesResult {
  const numeric = typeof value === "number" ? value : parseFloat(value);
  if (isNaN(numeric)) {
    return { string: "", value: NaN, unit: "" };
  }
  // Negative deltas only arise from a scrape mid-rotation (size <
  // free across two different fresh-node maxima); render the
  // magnitude's unit but keep the sign out of the table: the console
  // already shows the raw fraction bar, 0 is the truthful floor.
  const v = Math.max(numeric, 0);
  if (v < 1024) {
    return { string: `${v} B`, value: v, unit: "B" };
  }
  const exponent = Math.min(
    Math.floor(Math.log(v) / Math.log(1024)),
    BYTE_UNITS.length - 1,
  );
  const scaled = v / Math.pow(1024, exponent);
  const unit = BYTE_UNITS[exponent];
  // At most two decimals, trailing zeros trimmed - what the console's
  // own bytes tiles render ("1 KiB", not "1.00 KiB").
  const raw = scaled.toFixed(2).replace(/\.?0+$/, "");
  return { string: `${raw} ${unit}`, value: scaled, unit };
}
