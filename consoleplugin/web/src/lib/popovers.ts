// SPDX-License-Identifier: Apache-2.0
//
// Pure helpers behind the two Overview popovers of issue #461: the
// status-card popup (alerts + conditions) and the utilization-value
// popover (per-volume-group capacity).  Same node:test-safe split as
// ./overview.ts: no SDK, no React, structural types only.

import type { OverviewObject, StatusCondition } from "./overview.ts";

export type { OverviewObject, StatusCondition };

// ---------------------------------------------------------------------------
// Prometheus vector shape (the subset of the console's PrometheusResponse
// the popovers read).  Typed structurally so node:test can feed fixtures.
// ---------------------------------------------------------------------------

export interface VectorSample {
  metric: Record<string, string | undefined>;
  value?: [number, string];
}

export interface VectorResponse {
  resultType?: string;
  result?: VectorSample[];
}

// Firing alerts for KubuSAN.  ALERTS is Prometheus's own series per
// alert-rule evaluation (alertstate + every rule label); the case-
// insensitive name filter catches the rules the monitoring operand
// defines today (none yet beyond recording rules) and any it gains
// later - the popup then fills itself without a plugin change.  An
// absent/empty vector renders the honest "no firing alerts", never a
// guess about alerts we cannot see.
export const FIRING_ALERTS_QUERY =
  'ALERTS{alertstate="firing",alertname=~"(?i)kubusan.+"}';

// Raw VG gauges for the per-volume-group table (issue #286 exports;
// labels storage + vg, anti-flap max-over-fresh-nodes rule).  NOT the
// sum() the tile row uses - the popover's whole point is the breakdown.
export const VG_SIZE_QUERY = "kubusan_storage_vg_size_bytes";
export const VG_FREE_QUERY = "kubusan_storage_vg_free_bytes";

export interface FiringAlert {
  name: string;
  severity: string;
  storage: string;
}

export function firingAlerts(resp: VectorResponse | undefined): FiringAlert[] {
  const rows = resp?.resultType === "vector" ? (resp.result ?? []) : [];
  return rows
    .map((s) => ({
      name: s.metric?.alertname ?? "?",
      severity: s.metric?.severity ?? "",
      storage: s.metric?.storage ?? "",
    }))
    .sort((a, b) => a.name.localeCompare(b.name));
}

// Severity roll-up behind the status-card icon and subtitle counts.
// The KubuSAN rule contract uses the console's two degrading severities
// ("critical" and "warning"); anything else (info, an absent label) is
// listed in the popup but never degrades the icon - guessing a severity
// we cannot see would be a wrong verdict, not a cautious one.
export interface AlertTally {
  warnings: number;
  errors: number;
}

export function alertSeverityTally(alerts: FiringAlert[]): AlertTally {
  let warnings = 0;
  let errors = 0;
  for (const a of alerts) {
    if (a.severity === "critical") errors += 1;
    else if (a.severity === "warning") warnings += 1;
  }
  return { warnings, errors };
}

// Deep link for one alert: the console's query browser pre-filled with
// that alert's firing series.  Deliberately not /monitoring/alerts -
// the alert details route keys on the Alertmanager fingerprint, which
// the ALERTS Prometheus series does not carry, and the list page offers
// no URL-filterable name.  The query browser always exists and always
// shows exactly this alert's data.
export function alertDeepLink(name: string): string {
  // A quoted alertname label value would break the selector; the label
  // set comes from our own rules, but stay selector-safe anyway.
  const safe = name.replace(/["\\]/g, "");
  const query = `ALERTS{alertname="${safe}",alertstate="firing"}`;
  return `/monitoring/query-browser?query0=${encodeURIComponent(query)}`;
}

// ---------------------------------------------------------------------------
// Per-volume-group rows
// ---------------------------------------------------------------------------

export interface VgRow {
  storage: string;
  vg: string;
  size: number;
  free: number;
  used: number;
  // 0..1; NaN when size is unusable (absent series, zero extents).
  usedFraction: number;
}

function bySizeKey(a: { storage: string; vg: string }, b: { storage: string; vg: string }): number {
  return a.storage.localeCompare(b.storage) || a.vg.localeCompare(b.vg);
}

function gaugeMap(resp: VectorResponse | undefined): Map<string, number> {
  const out = new Map<string, number>();
  if (!resp || resp.resultType !== "vector") return out;
  for (const s of resp.result ?? []) {
    const storage = s.metric?.storage;
    const vg = s.metric?.vg;
    const raw = s.value ? parseFloat(s.value[1]) : NaN;
    if (!storage || !vg || isNaN(raw)) continue;
    out.set(`${storage}/${vg}`, raw);
  }
  return out;
}

// Joins the size and free vectors on their (storage, vg) identity.  A
// series only present in one of the two gauges still earns a row - the
// scrape rotation between the two queries is normal, and pretending the
// VG does not exist would hide it.  Used space floors at 0 exactly like
// the tile's humanize does (negative deltas are scrape-rotation noise).
export function vgRows(
  size: VectorResponse | undefined,
  free: VectorResponse | undefined,
): VgRow[] {
  const sizes = gaugeMap(size);
  const frees = gaugeMap(free);
  const keys = new Set<string>([...sizes.keys(), ...frees.keys()]);
  const rows: VgRow[] = [];
  for (const key of keys) {
    const [storage, vg] = key.split("/");
    const s = sizes.get(key) ?? NaN;
    const f = frees.get(key) ?? NaN;
    const usable = !isNaN(s) && !isNaN(f);
    rows.push({
      storage,
      vg,
      size: s,
      free: f,
      used: usable ? Math.max(s - f, 0) : NaN,
      usedFraction: usable && s > 0 ? Math.min(Math.max(s - f, 0) / s, 1) : NaN,
    });
  }
  return rows.sort(bySizeKey);
}

// ---------------------------------------------------------------------------
// Condition rows for the popup
// ---------------------------------------------------------------------------

export interface ConditionRow {
  type: string;
  status: string;
  message: string;
  // True when this condition is currently a problem - the types and the
  // polarity follow the KubuSanStorage/Volume contract in ./overview.ts.
  problem: boolean;
}

const PROBLEM_POLARITY: Record<string, "true" | "false"> = {
  Abnormal: "true", // True is bad
  HostIDMismatch: "true",
  Configured: "false", // False is bad
  Covered: "false",
  Available: "false",
};

export function conditionRows(obj: OverviewObject): ConditionRow[] {
  const conditions: StatusCondition[] = obj.status?.conditions ?? [];
  return conditions.map((c) => {
    const polarity = PROBLEM_POLARITY[c.type];
    const problem =
      polarity === "true"
        ? c.status === "True"
        : polarity === "false"
          ? c.status === "False"
          : false;
    return { type: c.type, status: c.status, message: c.message ?? "", problem };
  });
}

// ---------------------------------------------------------------------------
// Graph-click redirect (issue #461 follow-up)
// ---------------------------------------------------------------------------

export const DASHBOARD_PATH = "/monitoring/dashboards/kubusan-dashboards";

// Pure predicate behind the utilization-graph click redirect (see
// ../overview/dashboardLink.ts).  The console wraps every utilization
// chart in its own query-browser anchor (/monitoring/query-browser?
// query0=...) whose aria-label it builds from the row title - for our
// row that is "View KubuSAN storage metrics in query browser".  Only
// exactly that combination may be redirected; anything else keeps the
// console's own destination.
export function isStorageGraphLink(
  href: string,
  ariaLabel: string | null,
): boolean {
  return (
    href.startsWith("/monitoring/query-browser") &&
    (ariaLabel ?? "").includes("KubuSAN storage")
  );
}
