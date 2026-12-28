// SPDX-License-Identifier: Apache-2.0
//
// CodeRef target for the `healthHandler` property of the cluster
// Overview health subsystem (issue #435, alert severities added for
// the status-card icon request): adapts the one-poll payload of
// ./healthFetch.ts to the pure roll-up in ../lib/overview.ts.  Keep
// this file dumb - all logic belongs in the lib.
//
// The console (dashboards 4.23) calls this with
// (healthResult, healthResultError, k8sResult); we read the first two.
// A missing result is the first poll still in flight -> LOADING; a
// hard fetch failure (every source threw outside its own guard) is
// reported as ERROR, mirroring the storage-loadError path of the lib.

import type { SubsystemHealth } from "../lib/overview.ts";
import { kubusanOverviewHealth } from "../lib/overview.ts";
import type { OverviewHealthFetchResult } from "./healthFetch.ts";
import { alertSeverityTally, firingAlerts } from "../lib/popovers.ts";

const notLoaded = { loaded: false, loadError: undefined, data: [] as never[] };

function healthHandler(
  result?: OverviewHealthFetchResult,
  loadError?: unknown,
): SubsystemHealth {
  if (!result) {
    return loadError
      ? { state: "ERROR", message: "could not load KubuSAN storage status" }
      : { state: "LOADING" };
  }
  // Only tally alerts that actually loaded; a monitoring outage (or a
  // user without Prometheus proxy access) must not silence severities
  // nor invent them - the CR verdict continues alone, as before.
  const tally = result.alerts.loaded
    ? alertSeverityTally(firingAlerts(result.alerts.data))
    : undefined;
  return kubusanOverviewHealth(
    {
      storages: { ...result.storages, data: result.storages.data ?? [] },
      volumes: result.volumes.loaded
        ? { ...result.volumes, data: result.volumes.data ?? [] }
        : notLoaded,
    },
    tally,
  );
}

export default healthHandler;
