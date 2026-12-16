// SPDX-License-Identifier: Apache-2.0
//
// Route clicks on the "KubuSAN storage" sparkline in the cluster
// Overview's Cluster-utilization card to the KubuSAN metrics dashboards
// (issue #461 follow-up): the graph click is the entry point to the
// dashboards, not the query browser.
//
// The `console.cluster-overview/utilization-item` contract (SDK 4.23)
// offers no hook for the graph's destination - the console hard-wraps
// every utilization chart in its own query-browser link (console-shared
// UtilizationItem -> AreaChart -> PrometheusGraphLink).  The plugin
// cannot re-render that row, so it intercepts the click in the capture
// phase: the console's anchor carries a deterministic aria-label built
// from our row title, and the pure predicate in ../lib/popovers.ts pins
// exactly that shape.  Navigating with history.pushState alone would
// leave the SPA stale, so a synthetic popstate tells the router about
// the new location - the same signal the browser fires for back/forward.
//
// Honest limits: non-primary clicks (new tab, middle mouse) still reach
// the query browser, and a translated console renders a translated
// aria-label - then the predicate does not match and the link keeps
// the console's own destination.  Never a wrong one.

import { DASHBOARD_PATH, isStorageGraphLink } from "../lib/popovers.ts";

let installed = false;

export function installStorageGraphLinkRedirect(): void {
  if (installed || typeof document === "undefined") {
    return;
  }
  installed = true;
  document.addEventListener(
    "click",
    (event) => {
      const mouse = event as MouseEvent;
      if (
        mouse.defaultPrevented ||
        mouse.button !== 0 ||
        mouse.metaKey ||
        mouse.ctrlKey ||
        mouse.shiftKey ||
        mouse.altKey
      ) {
        return;
      }
      const target = mouse.target;
      if (!(target instanceof Element)) {
        return;
      }
      const anchor = target.closest("a[href]");
      if (!anchor) {
        return;
      }
      if (!isStorageGraphLink(anchor.getAttribute("href") ?? "", anchor.getAttribute("aria-label"))) {
        return;
      }
      // Stop the console's router from navigating to the query browser,
      // then hand the dashboard path to it the way the browser would.
      mouse.preventDefault();
      mouse.stopPropagation();
      window.history.pushState({}, "", DASHBOARD_PATH);
      window.dispatchEvent(new PopStateEvent("popstate", { state: {} }));
    },
    true,
  );
}
