// SPDX-License-Identifier: Apache-2.0
//
// Popup behind the "KubuSAN storage" health line on the cluster
// Overview status card (issue #461): like the OpenShift
// Virtualization entry, the line is a link that opens a small window
// showing the firing alerts and the conditions behind the roll-up
// verdict.  Data sources: the watched KubuSanStorage/Volume lists
// (passed through by the console, the same watch the health handler
// consumes) and the ALERTS series via the console's Prometheus proxy
// (zero new RBAC; the selector names KubuSAN rules, so the alerts
// section fills itself when the monitoring operand gains rules).

import * as React from "react";
import {
  PrometheusEndpoint,
  usePrometheusPoll,
  useK8sWatchResources,
  type PrometheusResponse,
} from "@openshift-console/dynamic-plugin-sdk";
import { Stack, StackItem } from "@patternfly/react-core";
import {
  CogIcon,
  ExclamationCircleIcon,
  ExclamationTriangleIcon,
  InfoCircleIcon,
  ServerIcon,
  WrenchIcon,
} from "@patternfly/react-icons";

import { storageIssue, type OverviewObject } from "../lib/overview.ts";
import {
  FIRING_ALERTS_QUERY,
  alertDeepLink,
  conditionRows,
  firingAlerts,
} from "../lib/popovers.ts";
import resources from "./resources.ts";

const STORAGES_LIST_PATH = "/k8s/all-namespaces/kubusan.io~v1alpha1~kubusanstorages";
const VOLUMES_LIST_PATH = "/k8s/all-namespaces/kubusan.io~v1alpha1~volumes";

// One recognizable icon per KubuSanStorage condition type (issue #461
// follow-up): the popup reads as a status list instead of a text wall.
// The mapping mirrors each condition's meaning in the CRD contract
// (api/v1alpha1/kubusanstorage_types.go); unknown types fall back to a
// plain info icon rather than a wrong guess.
const CONDITION_ICONS: Record<string, typeof CogIcon> = {
  Covered: ServerIcon, // every expected node reports fresh
  Configured: CogIcon, // the volume group matches spec.devices
  Setup: WrenchIcon, // authorized onboarding actions (pv/vgcreate)
  Abnormal: ExclamationCircleIcon, // a human needs to look
  HostIDMismatch: ExclamationTriangleIcon, // sanlock host_id disagreement
};
const DEFAULT_CONDITION_ICON: typeof CogIcon = InfoCircleIcon;

const heading: React.CSSProperties = { fontWeight: 600, marginTop: 12 };
const conditionLine: React.CSSProperties = { fontSize: "0.85rem", marginLeft: 12 };

// Severity icon per firing alert, same visual language as the row
// icon: critical red, warning yellow, anything else informational.
function alertSeverity(severity: string): {
  Icon: typeof InfoCircleIcon;
  color: string;
} {
  if (severity === "critical") {
    return {
      Icon: ExclamationCircleIcon,
      color: "var(--pf-t--global--color--status--danger--default)",
    };
  }
  if (severity === "warning") {
    return {
      Icon: ExclamationTriangleIcon,
      color: "var(--pf-t--global--color--status--warning--default)",
    };
  }
  return { Icon: InfoCircleIcon, color: "inherit" };
}

function alertData(resp: PrometheusResponse | undefined) {
  // The SDK response wraps the vector in data; the pure helper reads
  // the structural {resultType, result} shape (node:test fixtures).
  const data = resp?.data as unknown as Parameters<typeof firingAlerts>[0];
  return firingAlerts(data);
}

const HealthPopup: React.FC = () => {
  // The URL-variant subsystem hands the popup only its fetch payload;
  // the popup keeps its own live watches (same definitions the previous
  // resource subsystem used) so conditions and volumes stay watch-live
  // while the popup is open.
  const { storages, volumes } = useK8sWatchResources(resources);
  const [alertsResp, alertsLoaded] = usePrometheusPoll({
    endpoint: PrometheusEndpoint.QUERY,
    query: FIRING_ALERTS_QUERY,
    delay: 60 * 1000,
  });
  const alerts = alertData(alertsResp);
  const storageList: OverviewObject[] = storages?.data ?? [];
  const volumeList: OverviewObject[] = volumes?.data ?? [];
  const degraded = volumeList.filter(
    (v) =>
      (v.status?.conditions ?? []).some(
        (c) => c.type === "Abnormal" && c.status === "True",
      ),
  ).length;

  return (
    <div>
      <Stack hasGutter>
        <StackItem>
          <div style={heading}>Alerts</div>
          {!alertsLoaded ? (
            <div>Loading alerts&hellip;</div>
          ) : alerts.length === 0 ? (
            <div>No firing alerts.</div>
          ) : (
            alerts.map((a) => {
              const { Icon, color } = alertSeverity(a.severity);
              return (
                <div key={`${a.name}/${a.storage}`} style={conditionLine}>
                  <Icon aria-hidden style={{ marginRight: 6, color }} />
                  <a href={alertDeepLink(a.name)}>
                    <strong>{a.name}</strong>
                  </a>
                  {a.severity ? ` (${a.severity})` : ""}
                  {a.storage ? ` — storage ${a.storage}` : ""}
                </div>
              );
            })
          )}
        </StackItem>
        <StackItem>
          <div style={heading}>Conditions</div>
          {!storages?.loaded ? (
            <div>Loading storage status&hellip;</div>
          ) : storages?.loadError ? (
            <div>Could not load KubuSAN storage status.</div>
          ) : storageList.length === 0 ? (
            <div>
              No KubuSAN storage configured.{" "}
              <a href={STORAGES_LIST_PATH}>View storage</a>
            </div>
          ) : (
            storageList.map((s) => {
              const issue = storageIssue(s);
              const rows = conditionRows(s);
              return (
                <div key={`${s.metadata?.namespace}/${s.metadata?.name}`}>
                  <div style={{ marginTop: 8 }}>
                    <strong>{s.metadata?.name}</strong>
                    {s.metadata?.namespace ? ` (${s.metadata.namespace})` : ""}
                    {issue ? ` — ${issue.reason}` : ""}
                  </div>
                  {rows.map((r) => {
                    const Icon = CONDITION_ICONS[r.type] ?? DEFAULT_CONDITION_ICON;
                    return (
                      <div
                        key={r.type}
                        style={{
                          ...conditionLine,
                          color: r.problem ? "var(--pf-t--global--color--status--danger--default)" : undefined,
                        }}
                      >
                        <Icon aria-hidden style={{ marginRight: 6 }} />
                        {r.type}: {r.status}
                        {r.message ? ` — ${r.message}` : ""}
                      </div>
                    );
                  })}
                </div>
              );
            })
          )}
        </StackItem>
        <StackItem>
          <div style={heading}>Volumes</div>
          {volumes?.loaded && !volumes?.loadError ? (
            <div>
              {volumeList.length} volume{volumeList.length === 1 ? "" : "s"}
              {degraded > 0 ? ` (${degraded} degraded)` : ""}.{" "}
              <a href={VOLUMES_LIST_PATH}>View volumes</a>
            </div>
          ) : (
            <div>
              <a href={VOLUMES_LIST_PATH}>View volumes</a>
            </div>
          )}
        </StackItem>
      </Stack>
    </div>
  );
};

export default HealthPopup;
