// SPDX-License-Identifier: Apache-2.0
//
// CodeRef target for the `getUtilizationQuery` property of the cluster
// Overview utilization tile (issue #435 phase B).  Dumb glue - the
// query and its reasoning live in ../lib/utilization.ts.
//
// The module also arms the graph-click redirect (issue #461
// follow-up): this codeRef is resolved whenever the Utilization card
// renders, so the capture listener exists before the chart can be
// clicked, and it costs nothing on pages without the card.

import { vgUtilizationQuery } from "../lib/utilization.ts";
import { installStorageGraphLinkRedirect } from "./dashboardLink.ts";

installStorageGraphLinkRedirect();

export default vgUtilizationQuery;
