// SPDX-License-Identifier: Apache-2.0
//
// Pure logic behind the "NBD data path TLS" cluster-configuration
// toggle (issue #442).  The console renders it on Administration ->
// Cluster configuration (route /cluster-configuration); every
// decision the widget makes (what the CR says,
// what the operator actually applied, whether an environment override
// or a pending pass makes the switch a lie) lives here, node:test
// covered, free of React and SDK imports.

import type { K8sResourceCommon } from "@openshift-console/dynamic-plugin-sdk";

// The KubuSanConfig singleton (api/v1alpha1/kubusanconfig_types.go):
// cluster-scoped, THE instance name "kubusan" (KubuSanConfigSingleton-
// Name), spec.nbdTLS spelled like the KUBUSAN_NBD_TLS values.
export const CONFIG = {
  group: "kubusan.io",
  version: "v1alpha1",
  plural: "kubusanconfigs",
  kind: "KubuSanConfig",
} as const;

export const SINGLETON_NAME = "kubusan";

export const NBD_TLS_ENABLED = "enabled";
export const NBD_TLS_DISABLED = "disabled";

// The minimal shape of the CR the widget reads; unknown fields stay
// unknown (the operator owns them).
export type KubuSanConfig = K8sResourceCommon & {
  spec?: { nbdTLS?: string };
  status?: {
    observedGeneration?: number;
    effectiveNBDTLS?: string;
    conditions?: {
      type?: string;
      status?: string;
      reason?: string;
      message?: string;
    }[];
  };
};

// What the CR asks for; undefined means the field never was set
// (treat as disabled - the operator's documented default).
export const desiredTLS = (cfg?: KubuSanConfig | null): string | undefined =>
  cfg?.spec?.nbdTLS;

// What the operand pass ACTUALLY applied (docs/13: precedence env >
// CR > disabled).  Null while the operator has never reported.
export const effectiveTLS = (cfg?: KubuSanConfig | null): string | null =>
  cfg?.status?.effectiveNBDTLS ?? null;

// True when the operator's KUBUSAN_NBD_TLS environment shadows the
// spec - editing the switch then changes the wish, not the wire.
export const envOverride = (cfg?: KubuSanConfig | null): boolean =>
  (cfg?.status?.conditions ?? []).some(
    (c) =>
      c?.type === "Available" &&
      c?.status === "True" &&
      c?.reason === "EnvironmentOverride",
  );

// The operator pass runs every 60 s: a spec newer than the reported
// status means "accepted, not yet applied" - the widget must say so
// instead of pretending the flip is done.
export const pendingSync = (cfg?: KubuSanConfig | null): boolean => {
  const generation = cfg?.metadata?.generation ?? 0;
  const observed = cfg?.status?.observedGeneration ?? 0;
  return generation > 0 && observed < generation;
};

// The honest consequence text the confirmation dialog must state
// before the widget writes (issue #442: "confirmation dialog stating
// the honest consequences").  Kept as plain strings here so the test
// pins the wording contract.
export const toggleCopy = (
  toEnabled: boolean,
): { title: string; body: string[] } => ({
  title: toEnabled
    ? "Enable TLS on the NBD data path?"
    : "Disable TLS on the NBD data path?",
  body: toEnabled
    ? [
        "Every node's storage workload restarts to pick up the encrypted transport; running volumes ride the drain handshake.",
        "Afterwards the NBD server refuses plaintext connections.",
        "The key material is generated and owned by the operator (Secret kubusan-nbd-tls).",
      ]
    : [
        "Every node's storage workload restarts to drop back to the plaintext transport; running volumes ride the drain handshake.",
        "Afterwards NBD clients configured for TLS are refused.",
        "The Secret kubusan-nbd-tls stays in place; it is inert while TLS is disabled.",
      ],
});

// A 404 from the singleton watch is a STATE (no CR yet), not a fault -
// the console SDK surfaces it through the watch's error slot, so the
// widget must classify it before deciding "absent" (live ocp4bm
// acceptance on v0.24.0-rc1: treating the 404 as loading left the
// switch clickable with no CR behind it, and treating the CR's absence
// as "nothing to do" disabled the switch forever, so TLS could never
// be enabled from the GUI at all).
export const isNotFound = (err: unknown): boolean => {
  const e = err as { code?: number; status?: number; message?: string } | null;
  if (e && typeof e === "object") {
    if (e.code === 404 || e.status === 404) return true;
    if (typeof e.message === "string" && e.message.includes("404")) return true;
  }
  return String(err ?? "").includes("404");
};

export type ToggleState = {
  // settled: the watch (or its error) has spoken; until then the
  // widget shows a disabled switch because it cannot know the state.
  settled: boolean;
  // error: a real (non-404) watch failure, shown to the admin; the
  // switch stays disabled because "absent" vs. "unreachable" is
  // unknowable from here.
  error: string | null;
  // missing: settled, no CR, and the 404 (or plain absence) is the
  // only explanation - flipping on must CREATE the singleton.
  missing: boolean;
  // action: what the pending flip writes. "none" means the flip has
  // nothing to write (disabling while no singleton exists: the
  // operator's default already IS plaintext).
  action: "none" | "create" | "update";
};

// The single decision table behind the toggle, covering every watch
// outcome - loading, 404-absent, real error, CR present.  targetTLS is
// the value the flip is about to write (the component derives it from
// the CURRENT display state, so "off while absent" can only arrive
// here through a stale view and is reported as a no-op).
export const toggleState = (
  cfg: KubuSanConfig | null | undefined,
  loaded: boolean,
  loadError: unknown,
  targetTLS: string,
): ToggleState => {
  if (!loaded && !loadError) {
    return { settled: false, error: null, missing: false, action: "none" };
  }
  if (loadError && !isNotFound(loadError)) {
    const e = loadError as { message?: string };
    return {
      settled: true,
      error: (e && e.message) || String(loadError),
      missing: false,
      action: "none",
    };
  }
  if (!cfg) {
    return {
      settled: true,
      error: null,
      missing: true,
      action: targetTLS === NBD_TLS_ENABLED ? "create" : "none",
    };
  }
  return { settled: true, error: null, missing: false, action: "update" };
};

// The create body when the singleton does not exist yet and the admin
// flips TLS on (flipping "off" from a no-CR state is a no-op, the
// widget must not offer it).
export const newSingleton = (nbdTLS: string): KubuSanConfig => ({
  apiVersion: `${CONFIG.group}/${CONFIG.version}`,
  kind: CONFIG.kind,
  metadata: { name: SINGLETON_NAME },
  spec: { nbdTLS },
});

// The update body for k8sUpdate: the live object with spec.nbdTLS
// replaced and status stripped (a CRD status subresource ignores it on
// the root PUT anyway; sending it hides nothing we want to change).
export const withTLS = (cfg: KubuSanConfig, nbdTLS: string): KubuSanConfig => {
  const { status: _status, ...rest } = cfg;
  return { ...rest, spec: { ...cfg.spec, nbdTLS } };
};

// ---------------------------------------------------------------------
// The storage-setup wizard's optional TLS choice (issue #488): the
// create form offers "encrypt the NBD data path" as a checkbox and,
// when ticked, folds the KubuSanConfig singleton write into the SAME
// submit as the KubuSanStorage create.
// ---------------------------------------------------------------------

export type SetupTLSPlan =
  // "not-requested": checkbox off — the wizard never touches the
  // singleton; plaintext is the operator default and switching TLS
  // OFF again is the dedicated toggle's confirmed job, not this one.
  // "already-enabled": the CR says enabled — the wish is already the
  // state, writing would be a no-op PUT racing the cluster page.
  | { action: "none"; reason: "not-requested" | "already-enabled" }
  // "create": no singleton yet, the ticked box CREATEs it enabled.
  | { action: "create"; data: KubuSanConfig }
  // "update": the singleton exists (whatever it says), the ticked box
  // converges it to enabled through a read-modify-write of the LIVE
  // object (GET at submit, never the possibly-stale watch snapshot).
  | { action: "update"; data: KubuSanConfig };

// The single decision the wizard's submit makes about the singleton,
// given the FRESHLY-GET object (null/undefined = absent, i.e. the GET
// answered 404) and the checkbox.  Keep the enum vocabulary in
// NBD_TLS_* alone — this is the wizard's only TLS-writing authority.
export const setupTLSPlan = (
  cfg: KubuSanConfig | null | undefined,
  wantTLS: boolean,
): SetupTLSPlan => {
  if (!wantTLS) {
    return { action: "none", reason: "not-requested" };
  }
  if (!cfg) {
    return { action: "create", data: newSingleton(NBD_TLS_ENABLED) };
  }
  if (desiredTLS(cfg) === NBD_TLS_ENABLED) {
    return { action: "none", reason: "already-enabled" };
  }
  return { action: "update", data: withTLS(cfg, NBD_TLS_ENABLED) };
};

// The checkbox label (the wizard must not rephrase the cluster-page
// switch's subject differently, or an admin cannot tell they are the
// same setting).
export const SETUP_TLS_LABEL = "Encrypt the NBD data path between nodes (TLS)";

// The wizard's help text.  The disruptive-flip caveat from docs/13
// must be on screen (issue #442's "state the honest consequences"
// rule applied to a first-touch surface): a FRESH setup rides nothing
// — the nodes simply start TLS — but the switch is not free
// afterwards, so the admin learns that at the moment they choose.
// `alreadyEnabled` is the reflected-CR state (issue #488: prefer the
// existing value over blindly overwriting), which reads as "stay on",
// not "enable".
export const setupTLSCopy = (alreadyEnabled: boolean): string[] =>
  alreadyEnabled
    ? [
        "TLS is already enabled cluster-wide (KubuSanConfig “kubusan”) — this setup keeps it. Disabling it restarts the node storage workload over the drain handshake, so that flip lives on the dedicated Cluster settings switch, not here.",
      ]
    : [
        "Off keeps today's plaintext default (fail closed). Ticked, this submit also enables the KubuSanConfig “kubusan”, so a fresh setup starts encrypted with no restart.",
        "Changing TLS later is not free: it restarts the node storage workload over the drain handshake.",
      ];
