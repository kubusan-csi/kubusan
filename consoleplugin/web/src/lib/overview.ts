// SPDX-License-Identifier: Apache-2.0
//
// Pure roll-up helpers for the cluster Overview status provider
// (issue #435).  Exported separately from the extension glue (the
// CodeRef modules under src/overview/) so `node:test` can run them
// without React, webpack or the console SDK present - the same
// pattern as ./form.ts and ./inventory.ts.
//
// The severity mapping follows the condition contract of
// KubuSanStorage (api/v1alpha1/kubusanstorage_types.go):
//   - Abnormal True          -> ERROR   (something needs an administrator)
//   - HostIDMismatch True    -> ERROR   (node-written sanlock host_id drift)
//   - Configured False       -> ERROR   (volume group missing or mismatched)
//   - Covered False          -> WARNING (a node does not see every device)
//   - everything else        -> OK
// A degraded Volume (Available False) raises a WARNING on its own;
// the worst state across storages and volumes wins.

export type SubsystemHealthState = "OK" | "WARNING" | "ERROR" | "LOADING";

export interface SubsystemHealth {
  state: SubsystemHealthState;
  message?: string;
}

export interface StatusCondition {
  type: string;
  status: string; // "True" | "False" | "Unknown"
  message?: string;
}

// The minimal shape both watched kinds share; typed structurally so
// the lib stays free of SDK imports (node:test runs it directly).
export interface OverviewObject {
  metadata?: { name?: string; namespace?: string };
  status?: { conditions?: StatusCondition[] };
}

export interface OverviewWatchResult<T extends OverviewObject> {
  loaded: boolean;
  loadError?: unknown;
  data: T[];
}

export interface OverviewInput<
  S extends OverviewObject,
  V extends OverviewObject,
> {
  storages: OverviewWatchResult<S>;
  volumes: OverviewWatchResult<V>;
}

function conditionStatus(obj: OverviewObject, type: string): string {
  return (
    (obj.status?.conditions ?? []).find((c) => c.type === type)?.status ?? ""
  );
}

function fullName(obj: OverviewObject): string {
  const ns = obj.metadata?.namespace;
  const name = obj.metadata?.name ?? "?";
  return ns ? `${ns}/${name}` : name;
}

interface StorageIssue {
  state: Exclude<SubsystemHealthState, "LOADING">;
  reason: string;
}

// One storage's own severity; first match wins (ERROR before WARNING).
export function storageIssue(storage: OverviewObject): StorageIssue | null {
  if (conditionStatus(storage, "HostIDMismatch") === "True") {
    return { state: "ERROR", reason: "sanlock host_id mismatch" };
  }
  if (conditionStatus(storage, "Abnormal") === "True") {
    return { state: "ERROR", reason: "needs administrator attention" };
  }
  if (conditionStatus(storage, "Configured") === "False") {
    return { state: "ERROR", reason: "volume group not configured" };
  }
  if (conditionStatus(storage, "Covered") === "False") {
    return { state: "WARNING", reason: "devices missing on some nodes" };
  }
  return null;
}

const RANK: Record<SubsystemHealthState, number> = {
  LOADING: 0,
  OK: 1,
  WARNING: 2,
  ERROR: 3,
};

export function kubusanOverviewHealth(
  input: OverviewInput<OverviewObject, OverviewObject>,
  alerts?: { warnings: number; errors: number },
): SubsystemHealth {
  const { storages, volumes } = input;
  if (storages.loadError) {
    return {
      state: "ERROR",
      message: "could not load KubuSAN storage status",
    };
  }
  if (!storages.loaded) {
    return { state: "LOADING" };
  }
  if (storages.data.length === 0) {
    // Even with nothing configured, firing KubuSAN alerts (e.g. a
    // storage just deleted under a live rule) must not stay green.
    const state: SubsystemHealthState =
      alerts && alerts.errors > 0
        ? "ERROR"
        : alerts && alerts.warnings > 0
          ? "WARNING"
          : "OK";
    const extra =
      alerts && alerts.errors + alerts.warnings > 0
        ? `, ${alerts.errors} error${alerts.errors === 1 ? "" : "s"}, ${alerts.warnings} warning${alerts.warnings === 1 ? "" : "s"}`
        : "";
    return { state, message: `no KubuSAN storage configured${extra}` };
  }

  let worst: Exclude<SubsystemHealthState, "LOADING"> = "OK";
  const problems: string[] = [];
  for (const storage of storages.data) {
    const issue = storageIssue(storage);
    if (!issue) continue;
    if (RANK[issue.state] > RANK[worst]) worst = issue.state;
    problems.push(`${fullName(storage)}: ${issue.reason}`);
  }

  // Firing-alert severities ride on the same verdict (status-card icon
  // request): a critical alert is an ERROR, a warning alert at least a
  // WARNING, and a worse CR problem still wins.  An alert-load failure
  // never reaches here as a tally - the caller passes none - so the
  // icon keeps telling the CR truth instead of flashing an unrelated
  // "monitoring is down" verdict.
  if (alerts) {
    if (alerts.errors > 0 && RANK.ERROR > RANK[worst]) worst = "ERROR";
    else if (alerts.warnings > 0 && RANK.WARNING > RANK[worst]) worst = "WARNING";
  }

  // Volume degradation only counts once the list actually loaded; a
  // slow volume watch must not hold back the storage verdict.  The
  // marker is Volume's own Abnormal condition (VolumeStatus,
  // api/v1alpha1/volume_types.go) - Available False alone merely
  // means "still provisioning", which a fresh PVC always is.
  let degradedVolumes = 0;
  if (volumes.loaded && !volumes.loadError) {
    degradedVolumes = volumes.data.filter(
      (v) => conditionStatus(v, "Abnormal") === "True",
    ).length;
    if (degradedVolumes > 0 && RANK.WARNING > RANK[worst]) worst = "WARNING";
  }

  const parts: string[] = [];
  parts.push(`${storages.data.length} storage${storages.data.length === 1 ? "" : "s"}`);
  if (volumes.loaded && !volumes.loadError) {
    parts.push(
      `${volumes.data.length} volume${volumes.data.length === 1 ? "" : "s"}` +
        (degradedVolumes > 0 ? ` (${degradedVolumes} degraded)` : ""),
    );
  }
  if (alerts) {
    if (alerts.errors > 0) parts.push(`${alerts.errors} error${alerts.errors === 1 ? "" : "s"}`);
    if (alerts.warnings > 0)
      parts.push(`${alerts.warnings} warning${alerts.warnings === 1 ? "" : "s"}`);
  }
  const summary = parts.join(", ");
  if (worst !== "OK") {
    return { state: worst, message: `${summary}; ${problems.join("; ")}` };
  }
  return { state: "OK", message: summary };
}
