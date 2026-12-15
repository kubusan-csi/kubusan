// SPDX-License-Identifier: Apache-2.0
//
// CodeRef target for the `resources` property of the cluster Overview
// health subsystem (issue #435): which K8s lists the console fetches
// and hands to the health handler.  Both watches are list watches
// across all namespaces; the storage watch is `optional` so a cluster
// whose kubusan.io CRDs are mid-install still renders a verdict
// instead of an endless error.

import type { WatchK8sResources } from "@openshift-console/dynamic-plugin-sdk";

import type { OverviewObject } from "../lib/overview.ts";

interface KubuSanStorageLike extends OverviewObject {}
interface VolumeLike extends OverviewObject {}

const resources: WatchK8sResources<{
  storages: KubuSanStorageLike[];
  volumes: VolumeLike[];
}> = {
  storages: {
    groupVersionKind: {
      group: "kubusan.io",
      version: "v1alpha1",
      kind: "KubuSanStorage",
    },
    isList: true,
    optional: true,
  },
  volumes: {
    groupVersionKind: {
      group: "kubusan.io",
      version: "v1alpha1",
      kind: "Volume",
    },
    isList: true,
    optional: true,
  },
};

export default resources;
