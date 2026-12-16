// SPDX-License-Identifier: Apache-2.0
//
// node:test coverage for the TLS-toggle logic (issue #442).  Run by
// `npm test` like the other src/lib suites.

import { strict as assert } from "node:assert";
import { test } from "node:test";

import {
  NBD_TLS_ENABLED,
  SINGLETON_NAME,
  desiredTLS,
  effectiveTLS,
  envOverride,
  isNotFound,
  newSingleton,
  pendingSync,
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
