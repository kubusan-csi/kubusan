// SPDX-License-Identifier: Apache-2.0
//
// CodeRef target for the `healthHandler` property of the cluster
// Overview health subsystem (issue #435): adapts the console's watch
// results to the pure roll-up in ../lib/overview.ts (node:test
// covered).  Keep this file dumb - all logic belongs in the lib.

import type {
  WatchK8sResults,
} from "@openshift-console/dynamic-plugin-sdk";

import {
  kubusanOverviewHealth,
  type OverviewObject,
  type SubsystemHealth,
} from "../lib/overview.ts";

interface ResourcesLike {
  [key: string]: OverviewObject[];
  storages: OverviewObject[];
  volumes: OverviewObject[];
}

const emptyResult = { loaded: false, loadError: undefined, data: [] as OverviewObject[] };

function healthHandler(results: WatchK8sResults<ResourcesLike>): SubsystemHealth {
  return kubusanOverviewHealth({
    storages: results?.storages ?? emptyResult,
    volumes: results?.volumes ?? emptyResult,
  });
}

export default healthHandler;
