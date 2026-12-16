// SPDX-License-Identifier: Apache-2.0
//
// Popover behind the "KubuSAN storage" utilization value on the
// cluster Overview (issue #461): the used/total number renders as a
// link whose popover shows the per-volume-group breakdown (size /
// free / used / fill) - the value's "what is behind this bar"
// question, answered without leaving the Overview.  The trigger follows
// the console's own ConsumerPopover shape (Button variant=link inside a
// Popover), which is what makes the value a clickable link in the
// Utilization row rather than plain text.  Gauges ride the console's
// Prometheus proxy (zero new RBAC); the raw per-(storage, vg) series
// are exactly what lib/utilization.ts sums for the tile row.  Reaching
// the metrics dashboards is the graph click's job (dashboardLink.ts),
// so this popover carries no dashboard link of its own.

import * as React from "react";
import {
  PrometheusEndpoint,
  usePrometheusPoll,
  type PrometheusResponse,
  type TopConsumerPopoverProps,
} from "@openshift-console/dynamic-plugin-sdk";
import { Button, Popover, PopoverPosition } from "@patternfly/react-core";

import { humanizeBytes } from "../lib/utilization.ts";
import {
  VG_FREE_QUERY,
  VG_SIZE_QUERY,
  vgRows,
  type VectorResponse,
} from "../lib/popovers.ts";

function toVector(resp: PrometheusResponse | undefined): VectorResponse | undefined {
  return resp?.data as unknown as VectorResponse | undefined;
}

const num = (v: number): string =>
  Number.isNaN(v) ? "—" : humanizeBytes(v).string || "—";

const StoragePopover: React.FC<TopConsumerPopoverProps> = ({ current }) => {
  const [sizeResp, sizeLoaded] = usePrometheusPoll({
    endpoint: PrometheusEndpoint.QUERY,
    query: VG_SIZE_QUERY,
    delay: 60 * 1000,
  });
  const [freeResp, freeLoaded] = usePrometheusPoll({
    endpoint: PrometheusEndpoint.QUERY,
    query: VG_FREE_QUERY,
    delay: 60 * 1000,
  });
  const rows = vgRows(toVector(sizeResp), toVector(freeResp));

  // Same contract as the console's built-in popovers: no value, no
  // link to open.
  if (!current) {
    return null;
  }

  const body = (
    <div>
      {rows.length === 0 ? (
        sizeLoaded && freeLoaded ? (
          <div>
            No volume-group metrics reported yet — the gauges appear
            once a node reports fresh inventory.
          </div>
        ) : (
          <div>Loading volume groups&hellip;</div>
        )
      ) : (
        <table aria-label="KubuSAN volume groups" style={{ width: "100%" }}>
          <thead>
            <tr>
              <th style={{ textAlign: "left" }}>Storage</th>
              <th style={{ textAlign: "left" }}>Volume group</th>
              <th style={{ textAlign: "right" }}>Size</th>
              <th style={{ textAlign: "right" }}>Used</th>
              <th style={{ textAlign: "right" }}>Fill</th>
            </tr>
          </thead>
          <tbody>
            {rows.map((r) => (
              <tr key={`${r.storage}/${r.vg}`}>
                <td>{r.storage}</td>
                <td>{r.vg}</td>
                <td style={{ textAlign: "right" }}>{num(r.size)}</td>
                <td style={{ textAlign: "right" }}>{num(r.used)}</td>
                <td style={{ textAlign: "right" }}>
                  {Number.isNaN(r.usedFraction)
                    ? "—"
                    : `${Math.round(r.usedFraction * 100)}%`}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
    </div>
  );

  return (
    <Popover
      position={PopoverPosition.top}
      headerContent="KubuSAN storage"
      bodyContent={body}
      enableFlip
      maxWidth="24rem"
    >
      <Button variant="link" isInline>
        {current}
      </Button>
    </Popover>
  );
};

export default StoragePopover;
