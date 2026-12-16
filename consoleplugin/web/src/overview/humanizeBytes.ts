// SPDX-License-Identifier: Apache-2.0
//
// CodeRef target for the `humanize` property of the cluster Overview
// utilization tile (issue #435 phase B): binary bytes, e.g.
// "1.5 GiB" - the unit the capacity gauges speak.

import { humanizeBytes } from "../lib/utilization.ts";

export default humanizeBytes;
