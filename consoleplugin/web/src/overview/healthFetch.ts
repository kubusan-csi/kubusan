// SPDX-License-Identifier: Apache-2.0
//
// Custom `fetch` for the cluster Overview health subsystem
// (console.dashboards/overview/health/url): one poll cycle gathers
// everything the status-card verdict needs - the firing KubuSAN alerts
// from Prometheus AND both watched K8s lists - so the icon and the
// subtitle counts can reflect alert severities, not only CR
// conditions.  The console's resource-variant health handler is a pure
// function of the K8s watch results (verified against the console
// 4.23 source: ResourceHealthItem never looks at Prometheus), so the
// URL variant with this fetch is the sanctioned way to widen the input
// while the console keeps polling adaptively and re-renders the row.
//
// The console hands this function `${k8sBasePath}/<url>` (the storages
// list); it is used as-is for storages and rewritten for volumes.  The
// Prometheus call goes through the console's own platform-Prometheus
// proxy on the same origin (session cookie, no extra RBAC beyond what
// the console monitoring pages need).  Each source degrades on its
// own: a failed alert query leaves the CR verdict intact and vice
// versa - only the health handler turns load state into a statement.

import { FIRING_ALERTS_QUERY } from "../lib/popovers.ts";
import type { VectorResponse } from "../lib/popovers.ts";
import type { OverviewObject } from "../lib/overview.ts";

interface Source<T> {
  loaded: boolean;
  loadError?: unknown;
  data: T;
}

export interface OverviewHealthFetchResult {
  storages: Source<OverviewObject[]>;
  volumes: Source<OverviewObject[]>;
  alerts: Source<VectorResponse | undefined>;
}

async function fetchJson<T>(
  url: string,
  treat404AsEmpty = false,
): Promise<Source<T | undefined>> {
  try {
    const resp = await fetch(url, {
      credentials: "same-origin",
      headers: { Accept: "application/json" },
    });
    if (resp.status === 404 && treat404AsEmpty) {
      // The kubusan.io CRDs are mid-install (or gone): the same
      // "optional watch" semantics the previous resource-variant
      // subsystem used - an absent CRD is an empty list, not an error.
      return { loaded: true, data: undefined };
    }
    if (!resp.ok) {
      return { loaded: false, loadError: new Error(`HTTP ${resp.status}`), data: undefined };
    }
    return { loaded: true, data: (await resp.json()) as T };
  } catch (error) {
    return { loaded: false, loadError: error, data: undefined };
  }
}

interface K8sList {
  items?: OverviewObject[];
}

const PROMETHEUS_QUERY_PATH = "/api/prometheus/api/v1/query";

const overviewHealthFetch = async (storagesURL: string): Promise<OverviewHealthFetchResult> => {
  const volumesURL = storagesURL.replace(/kubusanstorages\/?$/, "volumes");
  const alertsURL = `${PROMETHEUS_QUERY_PATH}?query=${encodeURIComponent(FIRING_ALERTS_QUERY)}`;
  const [storages, volumes, alerts] = await Promise.all([
    fetchJson<K8sList>(storagesURL, true),
    fetchJson<K8sList>(volumesURL, true),
    fetchJson<VectorResponse>(alertsURL),
  ]);
  return {
    storages: {
      loaded: storages.loaded,
      loadError: storages.loadError,
      data: storages.data?.items ?? [],
    },
    volumes: {
      loaded: volumes.loaded,
      loadError: volumes.loadError,
      data: volumes.data?.items ?? [],
    },
    alerts: {
      loaded: alerts.loaded,
      loadError: alerts.loadError,
      data: alerts.data,
    },
  };
};

export default overviewHealthFetch;
