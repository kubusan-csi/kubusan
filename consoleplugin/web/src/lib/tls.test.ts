// SPDX-License-Identifier: Apache-2.0
//
// node:test coverage for the TLS-toggle logic (issue #442).  Run by
// `npm test` like the other src/lib suites.

import { strict as assert } from "node:assert";
import { test } from "node:test";

import {
  NBD_TLS_ENABLED,
  SETUP_TLS_LABEL,
  SINGLETON_NAME,
  desiredTLS,
  effectiveTLS,
  envOverride,
  isNotFound,
  newSingleton,
  pendingSync,
  setupTLSCopy,
  setupTLSPlan,
  toggleCopy,
  toggleState,
  withTLS,
  type KubuSanConfig,
} from "./tls.ts";

const cfg = (over: Partial<KubuSanConfig>): KubuSanConfig => ({
  metadata: { name: SINGLETON_NAME, generation: 2 },
  ...over,
});

test("gate views read spec, status and conditions", () => {
  assert.equal(desiredTLS(cfg({ spec: { nbdTLS: "enabled" } })), NBD_TLS_ENABLED);
  // absent spec field is the documented default, not a lie of "enabled"
  assert.equal(desiredTLS(cfg({})), undefined);
  assert.equal(desiredTLS(null), undefined);

  assert.equal(effectiveTLS(cfg({})), null); // operator never reported
  assert.equal(
    effectiveTLS(cfg({ status: { effectiveNBDTLS: "enabled" } })),
    NBD_TLS_ENABLED,
  );

  const overridden = cfg({
    status: {
      conditions: [
        { type: "Available", status: "True", reason: "EnvironmentOverride" },
      ],
    },
  });
  assert.equal(envOverride(overridden), true);
  const reconciled = cfg({
    status: {
      conditions: [{ type: "Available", status: "True", reason: "Reconciled" }],
    },
  });
  assert.equal(envOverride(reconciled), false);
  assert.equal(envOverride(cfg({})), false);
});

test("pendingSync only when the pass has not caught up", () => {
  assert.equal(
    pendingSync(cfg({ status: { observedGeneration: 1 } })),
    true, // generation 2 > observed 1
  );
  assert.equal(
    pendingSync(cfg({ status: { observedGeneration: 2 } })),
    false,
  );
  // a CR the operator never observed at all still counts as written
  assert.equal(pendingSync(cfg({})), true);
  assert.equal(pendingSync(cfg({ metadata: {} })), false);
});

test("toggleCopy states the honest consequences both ways", () => {
  const on = toggleCopy(true);
  assert.match(on.title, /Enable TLS/);
  assert.ok(on.body.some((l) => /restart/i.test(l)));
  assert.ok(on.body.some((l) => /drain handshake/i.test(l)));
  assert.ok(on.body.some((l) => /refuses plaintext/i.test(l)));

  const off = toggleCopy(false);
  assert.match(off.title, /Disable TLS/);
  assert.ok(off.body.some((l) => /drain handshake/i.test(l)));
  assert.ok(off.body.some((l) => /configured for TLS are refused/i.test(l)));
});

test("payloads match the API contract", () => {
  const created = newSingleton(NBD_TLS_ENABLED) as Record<string, unknown>;
  assert.equal(created.apiVersion, "kubusan.io/v1alpha1");
  assert.equal(created.kind, "KubuSanConfig");
  assert.deepEqual(created.metadata, { name: "kubusan" });
  assert.deepEqual(created.spec, { nbdTLS: "enabled" });

  const live = cfg({
    spec: { nbdTLS: "disabled" },
    status: { effectiveNBDTLS: "disabled" },
  }) as KubuSanConfig;
  const updated = withTLS(live, NBD_TLS_ENABLED) as Record<string, unknown>;
  assert.deepEqual(updated.spec, { nbdTLS: "enabled" });
  // the root PUT must not carry status (subresource territory)
  assert.equal("status" in updated, false);
  // everything identity-carrying survives
  assert.deepEqual(updated.metadata, live.metadata);
});

test("isNotFound classifies the absent-singleton 404 shapes", () => {
  assert.equal(isNotFound({ code: 404 }), true);
  assert.equal(isNotFound({ status: 404 }), true);
  assert.equal(isNotFound(new Error("Not found (404): kubusanconfigs")), true);
  assert.equal(isNotFound("StatusError 404"), true);
  assert.equal(isNotFound({ code: 403 }), false);
  assert.equal(isNotFound(new Error("internal error")), false);
  assert.equal(isNotFound(null), false);
  assert.equal(isNotFound(undefined), false);
});

// The live ocp4bm acceptance on v0.24.0-rc1 found the widget stranded
// in both directions around the absent singleton: the SDK surfaces a
// 404 through the watch's error slot (so "loaded" alone never became
// true), and the old nothingToDisable condition disabled the switch
// exactly when the only meaningful flip was "on -> create".  These
// cases pin the decision table that replaced it.
test("toggleState covers loading, absent, error and present", () => {
  // still loading: no verdict, switch stays disabled.
  let s = toggleState(undefined, false, undefined, NBD_TLS_ENABLED);
  assert.equal(s.settled, false);
  assert.equal(s.action, "none");

  // 404 through the error slot, flipping ON: create the singleton.
  s = toggleState(undefined, false, { code: 404 }, NBD_TLS_ENABLED);
  assert.equal(s.settled, true);
  assert.equal(s.missing, true);
  assert.equal(s.error, null);
  assert.equal(s.action, "create");

  // plainly absent after a settled watch, flipping ON: create.
  s = toggleState(undefined, true, undefined, NBD_TLS_ENABLED);
  assert.equal(s.action, "create");

  // absent while the flip targets disabled (stale view): honest no-op.
  s = toggleState(undefined, true, undefined, "disabled");
  assert.equal(s.action, "none");
  assert.equal(s.error, null);

  // real (non-404) watch failure: surface it, write nothing.
  s = toggleState(undefined, false, new Error("internal"), NBD_TLS_ENABLED);
  assert.equal(s.settled, true);
  assert.equal(s.missing, false);
  assert.match(s.error || "", /internal/);
  assert.equal(s.action, "none");

  // the singleton exists: plain update, even when it was just created.
  s = toggleState(cfg({ spec: { nbdTLS: "enabled" } }), true, undefined, "disabled");
  assert.equal(s.settled, true);
  assert.equal(s.missing, false);
  assert.equal(s.action, "update");
});

// Issue #488: the storage-setup wizard folds the singleton write into
// the SAME submit as the KubuSanStorage create.  setupTLSPlan is the
// wizard's only TLS-writing authority; these cases pin that it never
// flips TLS off, never writes when the wish already holds, and builds
// the right body for create vs. update from the FRESH GET's object.
test("setupTLSPlan covers the wizard's whole decision space", () => {
  // Unticked (the default): the wizard never touches the singleton —
  // not even to "confirm" disabled, and never to disable an enabled
  // cluster (that flip is the cluster page's confirmed toggle).
  let p = setupTLSPlan(null, false);
  assert.deepEqual(p, { action: "none", reason: "not-requested" });
  p = setupTLSPlan(cfg({ spec: { nbdTLS: "enabled" } }), false);
  assert.deepEqual(p, { action: "none", reason: "not-requested" });

  // Ticked, no singleton (the 404 the GET maps to undefined): create
  // it enabled — the same body the cluster page's toggle uses.
  p = setupTLSPlan(undefined, true);
  assert.equal(p.action, "create");
  assert.deepEqual(
    p.action === "create" && p.data,
    newSingleton(NBD_TLS_ENABLED)
  );

  // Ticked, singleton exists but never had the field: update the LIVE
  // object to enabled (read-modify-write, identity survives).
  const live = cfg({ metadata: { name: SINGLETON_NAME, generation: 3, resourceVersion: "77" } });
  p = setupTLSPlan(live, true);
  assert.equal(p.action, "update");
  const body = p.action === "update" && p.data;
  assert.deepEqual((body as KubuSanConfig).metadata, live.metadata);
  assert.deepEqual((body as KubuSanConfig).spec, { nbdTLS: "enabled" });

  // Ticked, explicitly disabled before: converge to enabled.
  p = setupTLSPlan(cfg({ spec: { nbdTLS: "disabled" } }), true);
  assert.equal(p.action, "update");

  // Ticked while the CR already says enabled: no write — the wish is
  // the state, and a PUT here would race the cluster page.
  p = setupTLSPlan(cfg({ spec: { nbdTLS: "enabled" } }), true);
  assert.deepEqual(p, { action: "none", reason: "already-enabled" });
});

// The checkbox wording is a contract, not decoration: the disruptive-
// flip caveat from docs/13 must be on the wizard (issue #442's
// "state the honest consequences"), while a FRESH setup is worded as
// the non-disruptive choice it actually is.
test("the wizard's TLS copy keeps the docs/13 caveat honest", () => {
  assert.equal(SETUP_TLS_LABEL, "Encrypt the NBD data path between nodes (TLS)");

  const fresh = setupTLSCopy(false).join(" ");
  assert.match(fresh, /plaintext default/); // today's fail-closed default
  assert.match(fresh, /no restart/); // fresh setup is not disruptive
  assert.match(fresh, /restarts the node storage workload over the drain handshake/);
  // the caveat must be about the LATER flip, not the current choice
  assert.match(fresh, /Changing TLS later/);

  const on = setupTLSCopy(true).join(" ");
  assert.match(on, /already enabled cluster-wide/);
  assert.match(on, /Cluster settings/); // where the flip-back lives
});
