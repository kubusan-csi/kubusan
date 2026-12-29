// SPDX-License-Identifier: Apache-2.0
//
// The KubuSAN console plugin's KubuSanStorage create form (issues
// #356, #385), wired up by the console.resource/create extension in
// console-extensions.json.
//
// This is the webpack Module-Federation port of the retired
// hand-written SystemJS module
// (internal/consoleplugin/assets/device-form.js); the behaviour
// started as a deliberate 1:1 copy, down to the wording of every
// label and the content-confirmation rule of StorageDevice: a disk
// with detectable data only becomes selectable once its own "allow
// overwriting existing data" box is ticked, and un-ticking it takes
// the selection away again.  The pure state helpers live in
// ../lib/form.ts and ../lib/inventory.ts (node:test covered).
//
// GA click-through follow-up 1 (v0.22.1): the inherited Form/YAML tab
// pair was dropped - inside the console's create page the inactive
// TabContent rendered BELOW the form (the live YAML document showed
// up under the Create button) while its own tab showed nothing, a
// confusing no-op.  The stock console paths (list-page YAML,
// kubectl) already cover apply-by-document.
//
// GA click-through follow-up 2: the manual "add device id" entry is
// gone (the inventory fills within a minute; a hand-typed id skipped
// all data detection), and disks the inventory reports as members of
// an existing volume group are not offered at all - "overwrite" on a
// running storage's member must not even be clickable (the executor
// refuses it anyway).  Adopting an existing volume group stays the
// documented kubectl flow (docs/1).
//
// GA click-through follow-up 3: a fresh volume group gets its two
// StorageClasses (<name>-linear, <name>-thin) created with the
// resource (one StorageClass serves exactly one VG and is immutable;
// the Thin pool self-creates on first use, docs/12), offered as an
// on-by-default checkbox that disappears for an existing VG (extend
// flow - the serving classes stay untouched).  VolumeSnapshotClasses
// span the driver, never per VG, so the form never touches them.
//
// GA click-through follow-up 4: enableSetup arrives ticked (the form
// exists for the guided create; un-ticking keeps the declaration
// read-only) and the lvmVolumeGroup cross-reference line is gone as
// redundancy - the StorageClass pairing is this form's own job.
//
// Issue #510: the post-CR class step ADOPTS an already-existing
// StorageClass instead of warning.  A deleted KubuSanStorage keeps
// its classes by design (docs/5 uninstall order - they may still bind
// live claims), so re-creating the same setup through the wizard used
// to end with "StorageClass creation failed — ... already exists"
// over classes exactly equal to what the wizard would have written.
// lib/form.ts ensureStorageClasses now reads an AlreadyExists class
// back and adopts it when provisioner, parameters and effective
// reclaim policy all match; a genuine difference warns with the
// naming of every differing field, and any other failure (the 403 a
// non-admin hits without storageclasses.create) keeps the old,
// still-correct permission guidance.
//
// Issue #509: the generic CRD form is the fallback path, so the
// wizard must cover the WHOLE user-settable spec surface.  Everything
// except vgName/devices/enableSetup (covered above) now lives in an
// "Advanced (tuning)" collapsible: metadataSize plus the eight
// spec.tuning knobs.  Every field is PRE-FILLED with its built-in
// default (lib/form.ts TUNING_DEFAULTS, mirrored from the Go
// doc-comment defaults) and its help text names that default, so
// leaving a field blank is visibly a choice of the default — and
// specFrom then leaves it out of the CR, keeping the server-side
// default (and the KUBUSAN_* env fallback behind it) live.
//
// Issue #488: the form also offers the NBD data path TLS choice
// (shape "b" of the issue).  A ticked box folds the KubuSanConfig
// singleton write into the SAME submit as the storage create - no
// second page, and no silent half-install: the config write runs
// FIRST (fresh GET, then create/update through lib/tls.ts
// setupTLSPlan), so a failure there aborts before anything is
// created; a later storage-create failure says so honestly and the
// TLS write is idempotent on retry.  The checkbox reflects an
// existing kubusanconfig (a cluster-wide "enabled" cannot be silently
// overwritten or flipped off here - that stays the cluster page's
// confirmed toggle).
//
// Issue #520 (v0.25.1 maintainer UAT): the wizard submitted FIRST
// and reported conflicts AFTER — reusing a resource name whose old
// setup's classes still pointed at the previous VG CREATED the new
// CR and only then warned, leaving a half-wired state.  Create now
// runs lib/form.ts preflightCreate BEFORE any write (name taken /
// VG claimed by another CR in this namespace / generated classes
// exist and DIVERGE under #510's equivalence comparison) and shows
// every hit as one in-place error alert while creating nothing.
// Equivalent classes stay a silent go-ahead (#510's adoption path,
// unchanged), and a 409 on the racy create surfaces the same
// "name already in use" wording as the pre-flight hit.
//
// Issue #518 (v0.25.1 console UAT, three polish items): every
// clickable control LABEL (FormGroup label, Checkbox label) renders
// bold so it reads apart from the regular-weight help text beneath
// it; the "Advanced (tuning)" collapsible moved from the top of the
// form to its END - the common path (name, volume group, TLS,
// devices) is what you see first; and the confirmation alert's
// "View all KubuSanStorage resources" link now uses the console's
// custom-resource list route (group~version~plural model reference;
// a route since superseded by issue #528 below) - the bare plural
// /k8s/ns/<ns>/kubusanstorages renders an empty/404 view, live-
// confirmed on the v0.25.1 console.
//
// Issue #527 (v0.25.2 console UAT): Create went through with NO
// device selected and produced a KubuSanStorage with devices: [] —
// Setup=True, NoActionsPending, a volume group that is never built
// and a setup that can never provision.  Before the pre-flight reads
// (let alone any POST) the submit now runs lib/form.ts
// deviceRequirementProblem: a volume group the inventory does not
// report needs at least one device when onboarding is authorised,
// and cannot be created at all when it is not; zero devices stay
// legal only for an existing volume group.  A miss renders as an
// inline error at the Devices section and creates nothing.
//
// Issue #528 (v0.25.2 console UAT, reopened after the v0.25.6
// re-test): #518's replacement link is dead too
// (/k8s/ns/<ns>/kubusan.io~v1alpha1~kubusanstorages does not exist
// on this OCP 4.22 console either), AND the #528 mechanism never
// fires: OLM stamps no ownership annotation on instance CRs a user
// creates (live check 2026-12-19: a wizard-created
// kubusan-storage2 carries no annotations at all), so the box took
// the /operators/<ns>?... fallback — which the OCP 4.22 console
// serves no route for either (maintainer-reported dead link).  The
// confirmation box now resolves the owning CSV from the namespace's
// ClusterServiceVersion list (the CSV owning
// kubusanstorages.kubusan.io) and links its INSTANCES view
// (/k8s/ns/<ns>/operators.coreos.com~v1alpha1~ClusterServiceVersion/
// <csv>/instances); when no CSV can be read (kustomize install, or
// a user without CSV rights) the box names the console menu instead
// of shipping a deep link that may not exist.
//
// Security: the inventory is read through the console proxy with the
// signed-in user's token (SDK hooks; the plugin deployment itself
// holds no kubeconfig and no RBAC), and the document is created with
// k8sCreate so the API server's admission checks are the user's own.

import * as React from "react";
import { useMemo, useState } from "react";
import {
  Alert,
  Button,
  Checkbox,
  ExpandableSection,
  Form,
  FormGroup,
  Label,
  TextInput,
} from "@patternfly/react-core";
import {
  k8sCreate,
  k8sGet,
  k8sListItems,
  k8sUpdate,
  useK8sWatchResource,
  type K8sModel,
  type K8sResourceCommon,
} from "@openshift-console/dynamic-plugin-sdk";

import {
  CONFIG,
  NBD_TLS_ENABLED,
  SETUP_TLS_LABEL,
  SINGLETON_NAME,
  desiredTLS,
  isNotFound,
  setupTLSCopy,
  setupTLSPlan,
  type KubuSanConfig,
} from "../lib/tls.ts";

import {
  entriesToRows,
  vgNamesIn,
  type DeviceInventoryEntry,
} from "../lib/inventory.ts";
import {
  DEFAULT_CR_NAME,
  DEFAULT_NAMESPACE,
  INVENTORY,
  STORAGE,
  TUNING_DEFAULTS,
  classConflictWarning,
  deviceRequirementProblem,
  devicesFrom,
  ensureStorageClasses,
  errorDetail,
  owningCsvName,
  isAlreadyExists,
  nameInUseMessage,
  operatorInstancesPath,
  ownerCSVName,
  preflightCreate,
  specFrom,
  storageClassDocs,
  validateForm,
  type ClassOutcome,
  type DeviceSelection,
  type FormState,
  type PreflightHit,
  type StorageClassLike,
  type StorageLike,
} from "../lib/form.ts";

// The inventory watch: the well-known KubuSanDeviceInventory
// instance the operator self-maintains (docs/1 "Look first"), in the
// driver namespace the create page is scoped to.
const STORAGE_MODEL: K8sModel = {
  abbr: "KSS",
  kind: STORAGE.kind,
  label: STORAGE.kind,
  labelPlural: "KubuSanStorages",
  plural: STORAGE.plural,
  apiGroup: STORAGE.group,
  apiVersion: STORAGE.version,
  namespaced: true,
};

// StorageClass model for the optional class creation (cluster-scoped
// in the storage.k8s.io group - omitting apiGroup makes the console
// proxy build a core /api/ path and the create 404s; user-reported
// after the v0.22.2-rc1 test).
// The OLM CSV list of the driver namespace (#528 re-test): the CSV
// that owns kubusanstorages.kubusan.io is the operator the created
// resource belongs to; its INSTANCES view is the one console route
// the confirmation box can trust.
const CSV_MODEL: K8sModel = {
  abbr: "CSV",
  kind: "ClusterServiceVersion",
  label: "ClusterServiceVersion",
  labelPlural: "ClusterServiceVersions",
  plural: "clusterserviceversions",
  apiGroup: "operators.coreos.com",
  apiVersion: "v1alpha1",
};

const SC_MODEL: K8sModel = {
  abbr: "SC",
  kind: "StorageClass",
  label: "StorageClass",
  labelPlural: "StorageClasses",
  plural: "storageclasses",
  apiGroup: "storage.k8s.io",
  apiVersion: "v1",
  namespaced: false,
};

// KubuSanConfig model for the optional TLS write (issue #488) — the
// same cluster-scoped singleton the cluster-configuration switch
// writes (lib/tls.ts CONFIG).
const CONFIG_MODEL: K8sModel = {
  abbr: "KSC",
  kind: CONFIG.kind,
  label: CONFIG.kind,
  labelPlural: "KubuSanConfigs",
  plural: CONFIG.plural,
  apiGroup: CONFIG.group,
  apiVersion: CONFIG.version,
  namespaced: false,
};

// Minimal device inventory view: only status.devices is read.
interface DeviceInventory extends K8sResourceCommon {
  status?: {
    devices?: DeviceInventoryEntry[];
  };
}

// The console create page may pass the active namespace and a
// created-resource callback; both stay optional so the form works
// rendered bare.
interface DeviceFormProps {
  namespace?: string;
  callback?: (resource: K8sResourceCommon) => void;
}

// What the submit's TLS step did, for the honest success/failure copy.
type TLSOutcome = "written" | "already" | "none";

// Issue #518: clickable control labels (FormGroup/Checkbox) carry
// this style so they stand apart from the regular-weight description
// lines underneath them (the console's PatternFly renders both at the
// same weight by default).
const boldLabel: React.CSSProperties = { fontWeight: 600 };

// Description paragraphs.  Two layouts coexist in this form and need
// different treatments:
//
// (a) The top of the form stacks controls as DIRECT children of
//     <Form>.  PF6's Form is a CSS grid whose row-gap (the
//     group-to-group spacer, ~24 px) is what the maintainer reads as
//     the blank line between fields - and #525's per-paragraph margins
//     could not remove it, because a grid gap sits BETWEEN items:
//     control and description were separate items, so every
//     description followed a blank line.  The fix is structural: one
//     <Field> wrapper per logical field (control + its paragraphs),
//     so the grid gap falls between fields only and the stack inside
//     a Field is flat (2 px between the control and its copy, and
//     between consecutive lines of one description).
// (b) Inside the collapsed Advanced (tuning) section the content is
//     plain block flow - there the description's own margins are the
//     ONLY separator, which is exactly why #525's look reads well
//     there (maintainer-confirmed on v0.25.5) and must not change.
const desc: React.CSSProperties = { marginTop: 2, marginBottom: 12 };
const descFlat: React.CSSProperties = { margin: 0 };
const Field: React.FC<{ children: React.ReactNode }> = ({ children }) => (
  <div style={{ display: "flex", flexDirection: "column", gap: 2 }}>{children}</div>
);
const bold = (text: React.ReactNode) => <span style={boldLabel}>{text}</span>;

const KubuSanStorageCreateForm: React.FC<DeviceFormProps> = (props) => {
  const namespace = (props && props.namespace) || DEFAULT_NAMESPACE;

  const watchResource = useMemo(
    () => ({
      groupVersionKind: {
        group: INVENTORY.group,
        version: INVENTORY.version,
        kind: "KubuSanDeviceInventory",
      },
      name: INVENTORY.name,
      namespace,
      namespaced: true,
    }),
    [namespace]
  );
  const [inventory, loaded, loadError] =
    useK8sWatchResource<DeviceInventory>(watchResource);

  // The KubuSanConfig singleton watch, purely to REFLECT the current
  // cluster-wide TLS wish in the checkbox (issue #488).  The submit
  // never trusts this snapshot - it GETs fresh (below).
  const watchConfig = useMemo(
    () => ({
      groupVersionKind: {
        group: CONFIG.group,
        version: CONFIG.version,
        kind: CONFIG.kind,
      },
      name: SINGLETON_NAME,
      namespaced: false,
    }),
    []
  );
  const [tlsCfg, tlsCfgLoaded, tlsCfgError] =
    useK8sWatchResource<KubuSanConfig>(watchConfig);

  const [crName, setCrName] = useState(DEFAULT_CR_NAME);
  const [vgName, setVgName] = useState("");
  // The tuning fields start at their documented defaults (issue
  // #509): a visible default plus help text naming it makes "leave it
  // alone" and "choose the default" the same honest gesture.
  const [metadataSize, setMetadataSize] = useState<string>(TUNING_DEFAULTS.metadataSize);
  const [autoextendDisabled, setAutoextendDisabled] = useState<boolean>(TUNING_DEFAULTS.autoextendDisabled);
  const [autoextendInterval, setAutoextendInterval] = useState<string>(TUNING_DEFAULTS.autoextendInterval);
  const [autoextendThreshold, setAutoextendThreshold] = useState<string>(TUNING_DEFAULTS.autoextendThreshold);
  const [autoextendPercent, setAutoextendPercent] = useState<string>(TUNING_DEFAULTS.autoextendPercent);
  const [hostCmdTimeout, setHostCmdTimeout] = useState<string>(TUNING_DEFAULTS.hostCmdTimeout);
  // Capacity reserve (issues #641/#652, issue #663): the floor shows
  // its 10 GiB default; percent and forecast window ship OFF, so they
  // start EMPTY and only ever land in the CR when typed.
  const [reserveFloorGB, setReserveFloorGB] = useState<string>(TUNING_DEFAULTS.reserveFloorGB);
  const [reservePct, setReservePct] = useState<string>(TUNING_DEFAULTS.reservePct);
  const [forecastWindow, setForecastWindow] = useState<string>(TUNING_DEFAULTS.forecastWindow);
  // Onboarding authorisation defaults ON: the form's whole purpose is
  // the guided create (un-ticking keeps the resource read-only, and
  // nothing mutates without declared devices either way).
  const [enableSetup, setEnableSetup] = useState(true);
  // selections: { wwID -> { selected, allow } }
  const [selections, setSelections] = useState<
    Record<string, DeviceSelection>
  >({});
  const [submitError, setSubmitError] = useState("");
  // Pre-flight hits from the last submit attempt (issue #520); null
  // while nothing is on file.  Kept apart from submitError (CRD-rule
  // problems) because the alert tells the user WHICH existing
  // resources conflict.
  const [preflightHits, setPreflightHits] = useState<PreflightHit[] | null>(null);
  // Whether the last submit attempt tripped the device gate (issue
  // #527).  The message itself is DERIVED (deviceProblem below), so
  // selecting a device clears the error without another submit —
  // this flag only keeps the error from nagging before the first
  // attempt.
  const [deviceCheckShown, setDeviceCheckShown] = useState(false);
  const [created, setCreated] = useState<K8sResourceCommon | null>(null);
  // #528 re-test: the owning CSV, resolved after the create (the
  // annotation path stays as a free fast lane, but OLM does not
  // stamp instances - see the header comment).
  const [resolvedCsv, setResolvedCsv] = useState<string | undefined>(undefined);
  // One verdict per generated class (created/adopted/conflict/failed,
  // issue #510); null while no submit has finished.
  const [classOutcomes, setClassOutcomes] = useState<ClassOutcome[] | null>(null);
  const [createClasses, setCreateClasses] = useState(true);
  const [busy, setBusy] = useState(false);
  // TLS checkbox (issue #488): null = "follow what the CR shows", so
  // an existing kubusanconfig with nbdTLS enabled reflects as ticked
  // instead of being silently ignored (or overwritten on submit).
  const [tlsChoice, setTlsChoice] = useState<boolean | null>(null);
  const [tlsDone, setTlsDone] = useState<TLSOutcome>("none");
  const tlsOnCR = desiredTLS(tlsCfg) === NBD_TLS_ENABLED;
  const tlsWanted = tlsChoice === null ? tlsOnCR : tlsChoice;
  // A real (non-404) watch failure means the box cannot reflect the
  // CR; the submit's fresh GET still decides, so say that honestly.
  const tlsCfgUnreadable =
    !tlsCfgLoaded && !!tlsCfgError && !isNotFound(tlsCfgError);

  const deviceEntries =
    inventory && inventory.status ? inventory.status.devices : [];
  const rows = entriesToRows(deviceEntries);
  // Volume groups the inventory knows - a typed name that matches one
  // means "extend this existing VG" (no classes to create).
  const vgExists = !!vgName && vgNamesIn(deviceEntries).indexOf(vgName) >= 0;
  const devices = devicesFrom(selections);
  const state: FormState = {
    name: crName,
    namespace,
    vgName,
    metadataSize,
    enableSetup,
    devices,
    autoextendDisabled,
    autoextendInterval,
    autoextendThreshold,
    autoextendPercent,
    hostCmdTimeout,
    reserveFloorGB,
    reservePct,
    forecastWindow,
  };
  // Issue #527: would this setup build its volume group from the
  // current selection?  Derived, so a later selection change clears
  // the rendered error by itself.
  const deviceProblem = deviceRequirementProblem(state, vgExists);

  function toggleDevice(wwid: string, selected: boolean) {
    setSelections((prev) => {
      const next = Object.assign({}, prev);
      const entry = next[wwid] || { selected: false, allow: false };
      next[wwid] = { selected, allow: entry.allow };
      return next;
    });
  }

  function toggleAllow(wwid: string, allow: boolean) {
    setSelections((prev) => {
      const next = Object.assign({}, prev);
      next[wwid] = { selected: false, allow };
      // Un-arming the confirmation takes the selection with it: an
      // unconfirmed device must never ride along.
      return next;
    });
  }

  // writeTLS is the submit's TLS step (issue #488): a FRESH GET of the
  // singleton (never the possibly-stale watch), setupTLSPlan's verdict
  // on the live object, then the create/update it prescribes.  The
  // 404 means "absent" (create path); any other GET failure rejects
  // so the whole submit aborts before the KubuSanStorage exists.
  function writeTLS(): Promise<TLSOutcome> {
    if (!tlsWanted) {
      return Promise.resolve<TLSOutcome>("none");
    }
    return k8sGet<KubuSanConfig>({ model: CONFIG_MODEL, name: SINGLETON_NAME })
      .then(
        (cfg) => cfg,
        (err: unknown) => {
          if (isNotFound(err)) {
            return undefined;
          }
          return Promise.reject(err);
        }
      )
      .then((cfg) => {
        const plan = setupTLSPlan(cfg, true);
        if (plan.action === "none") {
          // Only "already-enabled" is reachable with the box ticked.
          return Promise.resolve<TLSOutcome>("already");
        }
        const request =
          plan.action === "create"
            ? k8sCreate<KubuSanConfig>({ model: CONFIG_MODEL, data: plan.data })
            : k8sUpdate<KubuSanConfig>({ model: CONFIG_MODEL, data: plan.data });
        return request.then(() => "written" as TLSOutcome);
      });
  }

  function onSubmit(event: React.FormEvent) {
    event.preventDefault();
    const problems = validateForm(state);
    if (problems.length) {
      setSubmitError(problems.join("; "));
      return;
    }
    setSubmitError("");
    setPreflightHits(null);
    // Issue #527: a fresh volume group needs devices to be built at
    // all — gate BEFORE the pre-flight reads, so a miss reaches
    // neither them nor any POST; the error renders at the Devices
    // section (where the fix is).
    if (deviceProblem) {
      setDeviceCheckShown(true);
      return;
    }
    setDeviceCheckShown(false);
    setBusy(true);
    const withClasses = createClasses && !vgExists;
    // Issue #520: validate BEFORE any write — the TLS config write
    // included.  Reads only (LIST of the namespace's
    // KubuSANStorages, GET of the two generated class names; a 404
    // class GET means "absent", any other failure becomes an honest
    // "read" hit).  On any hit: nothing is created, the hits render
    // in place.
    preflightCreate(
      state,
      withClasses,
      // k8sListItems takes the namespace through queryParams (the SDK
      // builds /apis/<group>/<version>/namespaces/<ns>/<plural>); the
      // intersection lets the SDK's K8sResourceCommon constraint carry
      // the two fields preflightCreate reads.
      () =>
        k8sListItems<K8sResourceCommon & StorageLike>({
          model: STORAGE_MODEL,
          queryParams: { ns: namespace },
        }),
      (name) =>
        k8sGet<K8sResourceCommon & StorageClassLike>({ model: SC_MODEL, name }).then(
          (cls) => cls,
          (err: unknown) => (isNotFound(err) ? undefined : Promise.reject(err))
        )
    ).then(
      (verdict) => {
        if (!verdict.ok) {
          setBusy(false);
          setPreflightHits(verdict.hits);
          return;
        }
        // TLS config FIRST: a config failure aborts with NOTHING created
        // (no half-install), and the storage create's admission checks
        // stay the user's own either way.
        writeTLS().then(
          (tlsOutcome) => {
            setTlsDone(tlsOutcome);
            k8sCreate<K8sResourceCommon>({
              model: STORAGE_MODEL,
              data: {
                apiVersion: STORAGE.group + "/" + STORAGE.version,
                kind: STORAGE.kind,
                metadata: { name: state.name, namespace },
                spec: specFrom(state),
              } as K8sResourceCommon,
            }).then(
              (obj) => {
                if (!withClasses) {
                  finish(obj, []);
                  return;
                }
                // The CR exists by now; class failures must never hide that.
                // An AlreadyExists answer is resolved through a read-back +
                // equivalence check (issue #510) inside ensureStorageClasses.
                ensureStorageClasses(
                  storageClassDocs(state.name, state.vgName),
                  (doc) =>
                    k8sCreate<K8sResourceCommon>({
                      model: SC_MODEL,
                      data: doc as K8sResourceCommon,
                    }),
                  (name) => k8sGet<K8sResourceCommon>({ model: SC_MODEL, name })
                ).then(
                  (outcomes) => finish(obj, outcomes),
                  // ensureStorageClasses resolves per-class verdicts and
                  // never rejects itself; a rejection here would be a bug
                  // in the wiring, reported the same honest way.
                  (err: unknown) =>
                    finish(obj, [
                      { name: state.name, status: "failed", detail: errorDetail(err) },
                    ])
                );
              },
              (err: unknown) => {
                setBusy(false);
                // The pre-flight is not atomic: a create that still
                // answers AlreadyExists (issue #520) surfaces the SAME
                // "name already in use" sentence as the pre-flight hit,
                // never the raw status blob.
                let detail = isAlreadyExists(err)
                  ? nameInUseMessage(state.name, namespace)
                  : errorDetail(err);
                if (tlsOutcome !== "none") {
                  // The TLS write survived a failed storage create; say
                  // so and that a retry re-applies it idempotently.
                  detail +=
                    " — the NBD TLS choice is already saved on the KubuSanConfig “kubusan” (harmless without storage; submitting again keeps it).";
                }
                setSubmitError(detail);
              }
            );
          },
          (err: unknown) => {
            setBusy(false);
            setSubmitError(
              "Could not read or write the NBD TLS setting on the KubuSanConfig “kubusan” (" +
                errorDetail(err) +
                "). Nothing was created: the TLS choice needs kubusanconfigs get and update (or untick it and submit again)."
            );
          }
        );
      },
      // preflightCreate resolves a verdict for every outcome it can
      // reach — a rejection here would be a wiring bug, reported the
      // same honest "nothing was created" way.
      (err: unknown) => {
        setBusy(false);
        setSubmitError(
          "The pre-submit conflict check failed (" +
            errorDetail(err) +
            "). Nothing was created; try again."
        );
      }
    );
  }

  function finish(obj: K8sResourceCommon, outcomes: ClassOutcome[]) {
    setBusy(false);
    setClassOutcomes(outcomes);
    setCreated(obj);
    // Resolve the operator's CSV for the instances link (#528
    // re-test).  A failure to list CSVs (kustomize install, rights)
    // is expected and silent: the box then names the console menu.
    k8sListItems<K8sResourceCommon>({
      model: CSV_MODEL,
      queryParams: { ns: namespace },
    }).then(
      (csvs) => setResolvedCsv(owningCsvName(csvs)),
      () => undefined
    );
    // The console create page navigates back when a callback is
    // supplied; only after the class creations so the page does not
    // disappear mid-chain.
    if (props && typeof props.callback === "function") {
      props.callback(obj);
    }
  }

  if (created) {
    const outcomes = classOutcomes || [];
    // Issue #528: the operator's INSTANCES view needs the owning
    // CSV, read off the POST response's OLM annotations; a kustomize
    // install stamps none, and then the Installed Operators page of
    // the namespace is the honest target.  No CR-list route — the
    // console has no stable one (the live repro behind #528).
    const createdCsv = ownerCSVName(created, namespace) || resolvedCsv;
    const join = (names: string[]) =>
      names.length < 2 ? names.join("") : names.slice(0, -1).join(", ") + " and " + names[names.length - 1];
    const createdNames = outcomes.filter((o) => o.status === "created").map((o) => o.name);
    const adoptedNames = outcomes.filter((o) => o.status === "adopted").map((o) => o.name);
    const conflicts = outcomes.filter((o) => o.status === "conflict");
    const failures = outcomes.filter((o) => o.status === "failed");
    return (
      <div className="co-create-page">
        <Alert variant="success" isInline title="KubuSanStorage created">
          {`KubuSanStorage ${state.name} created in ${namespace}. `}
          {createdNames.length ? `StorageClasses ${join(createdNames)} created. ` : ""}
          {adoptedNames.length
            ? `The already-existing StorageClasses ${join(adoptedNames)} match what this form writes and stay as they are. `
            : ""}
          {tlsDone === "written"
            ? "NBD data path TLS enabled on the KubuSanConfig “kubusan” — the operator converges the nodes onto the encrypted transport (Secret kubusan-nbd-tls). "
            : tlsDone === "already"
              ? "NBD data path TLS stays enabled cluster-wide (KubuSanConfig “kubusan”). "
              : ""}
          {createdCsv ? (
            <a href={operatorInstancesPath(createdCsv, namespace)}>
              View the operator's instances in this namespace
            </a>
          ) : (
            " Open Operators → Installed Operators in the console menu to watch the operator converge the volume group."
          )}
        </Alert>
        {conflicts.length ? (
          <Alert
            variant="warning"
            isInline
            title="An existing StorageClass differs from this form's settings"
            style={{ marginTop: "16px" }}
          >
            {classConflictWarning(
              conflicts.map((o) => ({
                name: o.name,
                detail: (o as { detail: string }).detail,
              }))
            )}
          </Alert>
        ) : null}
        {failures.length ? (
          <Alert variant="warning" isInline title="StorageClass creation failed" style={{ marginTop: "16px" }}>
            {`The KubuSanStorage exists, but a StorageClass could not be created (${failures
              .map((o) => `${o.name}: ${(o as { detail: string }).detail}`)
              .join("; ")}) — the signed-in user needs storageclasses.create; alternatively apply the classes from docs/1 with kubectl.`}
          </Alert>
        ) : null}
      </div>
    );
  }

  const inventoryMissing =
    loaded &&
    (!inventory || !inventory.status || !(inventory.status.devices || []).length);

  const formTab = (
    <Form onSubmit={onSubmit} aria-label="KubuSanStorage create form">
      <FormGroup label={bold("Name")}>
        <TextInput
          aria-label="resource name"
          value={crName}
          onChange={(_e, value) => setCrName(value)}
        />
      </FormGroup>
      <Field>
        <FormGroup label={bold("Volume group name (spec.vgName) *")} isRequired>
          <TextInput
            aria-label="volume group name"
            value={vgName}
            placeholder="kubusan-vg"
            onChange={(_e, value) => setVgName(value)}
          />
        </FormGroup>
        {vgExists ? (
          // The notice describes THIS field, so it sits inside the
          // field block - not several fields down.
          <p style={descFlat}>
            Volume group {vgName} already exists — this onboarding
            extends it; the StorageClasses serving it stay as they
            are, so no new classes are offered.
          </p>
        ) : null}
      </Field>
      <Field>
      <Checkbox
        id="kubusan-enable-setup"
        label={bold("Authorize onboarding actions (spec.enableSetup)")}
        isChecked={enableSetup}
        onChange={(_e, checked) => setEnableSetup(checked)}
      />
      <p style={descFlat}>
        While ticked (the default) the operator may run
        pvcreate/vgcreate/vgextend on the devices listed below; untick
        to create a strictly read-only declaration.
      </p>
      </Field>
      <Field>
      <Checkbox
        id="kubusan-nbd-tls"
        label={bold(SETUP_TLS_LABEL)}
        isChecked={tlsWanted}
        // A cluster-wide "enabled" is not this wizard's to undo: the
        // dedicated Cluster-settings toggle owns the (disruptive)
        // flip-back (issue #488).
        isDisabled={busy || tlsOnCR}
        onChange={(_e, checked) => setTlsChoice(checked)}
      />
      {setupTLSCopy(tlsOnCR).map((line) => (
        <p key={line} style={descFlat}>
          {line}
        </p>
      ))}
      {tlsCfgUnreadable ? (
        <p style={descFlat}>
          The current KubuSanConfig could not be read, so the box
          cannot show the cluster&rsquo;s present TLS state; submitting
          with it ticked re-reads it and any failure aborts the whole
          create.
        </p>
      ) : null}
      </Field>
      {vgName && !vgExists ? (
        <Field>
          <Checkbox
            id="kubusan-create-classes"
            label={bold(`Create the StorageClasses ${crName}-linear and ${crName}-thin for this volume group`)}
            isChecked={createClasses}
            onChange={(_e, checked) => setCreateClasses(checked)}
          />
          <p style={descFlat}>
            A StorageClass serves exactly one volume group (docs/1), so
            a fresh volume group gets its own pair; the Thin pool
            creates itself on first use. VolumeSnapshotClasses span the
            whole driver and stay untouched. Class creation runs with
            the signed-in user's permission (storageclasses.create).
          </p>
        </Field>
      ) : null}

      <Field>
        <h3 style={boldLabel}>Devices</h3>
        <p style={descFlat}>
          Disks that already belong to a volume group are not listed;
          remove the volume group first, or adopt an existing one with
          the documented kubectl flow (docs/1). The inventory fills
          about a minute after the node pods start.
        </p>
      </Field>
      {deviceCheckShown && deviceProblem ? (
        // Issue #527: inline at the section whose checkboxes fix it,
        // not buried with the other submit alerts.
        <Alert
          variant="danger"
          isInline
          title="Nothing was created — this setup cannot build its volume group"
        >
          {deviceProblem}
        </Alert>
      ) : null}
      <Field>
      {!loaded && !loadError ? (
        <p style={descFlat}>Loading the device inventory…</p>
      ) : null}
      {loadError ? (
        <Alert variant="danger" isInline title="Could not read the device inventory">
          {`${String(loadError)} — reload this page once the inventory (kubectl -n ${namespace} get kdevinv) answers.`}
        </Alert>
      ) : null}
      {inventoryMissing ? (
        <p style={descFlat}>
          No inventorised devices reported yet. The operator builds the
          KubuSanDeviceInventory (&lsquo;kubectl -n {namespace} get
          kdevinv&rsquo;) by itself within a minute of the node pods
          starting; devices appear here as it fills.
        </p>
      ) : null}
      <div>
        {rows.map((row) => {
          const sel = selections[row.wwid] || { selected: false, allow: false };
          const selectable = !row.hasData || sel.allow;
          return (
            <div key={row.wwid}>
              <Checkbox
                id={`kubusan-device-${row.wwid}`}
                label={bold(row.label)}
                isChecked={sel.selected && selectable}
                isDisabled={!selectable}
                onChange={(_e, checked) => toggleDevice(row.wwid, checked)}
              />
              {row.hasData ? (
                <>
                  {" "}
                  <Label color="yellow">has LVM data</Label>
                  <div style={{ marginLeft: "24px" }}>
                    <Checkbox
                      id={`kubusan-device-${row.wwid}-allow`}
                      label={bold("allow overwriting existing data")}
                      isChecked={sel.allow}
                      onChange={(_e, checked) => toggleAllow(row.wwid, checked)}
                    />
                  </div>
                </>
              ) : null}
            </div>
          );
        })}
      </div>
      </Field>
      {/* Issue #509: the generic CRD form is the fallback path, so
          the wizard covers the whole user-settable spec surface.
          Everything except vgName/devices/enableSetup (handled above)
          lives here, pre-filled with the documented defaults.
          Issue #518: the collapsible sits at the END of the
          form - the common path above is what the user sees
          first. */}
      <ExpandableSection toggleText="Advanced (tuning)">
        <p style={desc}>
          Every field below is pre-filled with its default and repeats
          that default in the help text, so leaving a field alone (or
          emptying it) visibly selects the default — and a field at
          its default is not written to the resource, keeping the
          operator&rsquo;s built-in default and its documented
          environment-variable fallback the live definition.
        </p>
        <FormGroup label={bold("LVM metadata area size, MiB (spec.metadataSize)")}>
          <TextInput
            aria-label="metadata size in MiB"
            type="number"
            min={8}
            max={4096}
            value={metadataSize}
            onChange={(_e, value) => setMetadataSize(value)}
          />
          <p style={desc}>
            The metadata area vgcreate carves out on every device;
            defaults to 64 MiB.  Applies when the volume group is
            created and cannot change afterwards (8–4096).
          </p>
        </FormGroup>
        <Checkbox
          id="kubusan-autoextend-disabled"
          label={bold("Turn off the thin-pool autoextend watcher (spec.tuning.autoextendDisabled)")}
          isChecked={autoextendDisabled}
          onChange={(_e, checked) => setAutoextendDisabled(checked)}
        />
        <p style={desc}>Defaults to off: the watcher keeps thin pools growing on their own.</p>
        <FormGroup label={bold("Autoextend check interval (spec.tuning.autoextendInterval)")}>
          <TextInput
            aria-label="autoextend check interval"
            value={autoextendInterval}
            placeholder="30s"
            onChange={(_e, value) => setAutoextendInterval(value)}
          />
          <p style={desc}>
            How often the watcher evaluates pool usage; defaults to
            30s (a duration like 45s, 2m or 1h30m).
          </p>
        </FormGroup>
        <FormGroup label={bold("Autoextend threshold, percent (spec.tuning.autoextendThreshold)")}>
          <TextInput
            aria-label="autoextend threshold percent"
            type="number"
            min={1}
            max={100}
            value={autoextendThreshold}
            onChange={(_e, value) => setAutoextendThreshold(value)}
          />
          <p style={desc}>
            Pool usage percentage at which autoextend fires (1–100);
            defaults to 95.
          </p>
        </FormGroup>
        <FormGroup label={bold("Autoextend growth, percent (spec.tuning.autoextendPercent)")}>
          <TextInput
            aria-label="autoextend growth percent"
            type="number"
            min={1}
            max={100}
            value={autoextendPercent}
            onChange={(_e, value) => setAutoextendPercent(value)}
          />
          <p style={desc}>
            How much the pool grows per extension, percent of its
            current size (1–100); defaults to 20.
          </p>
        </FormGroup>
        <FormGroup label={bold("Host command timeout (spec.tuning.hostCmdTimeout)")}>
          <TextInput
            aria-label="host command timeout"
            value={hostCmdTimeout}
            placeholder="300s"
            onChange={(_e, value) => setHostCmdTimeout(value)}
          />
          <p style={desc}>
            Upper bound for one host command execution before it is
            killed; defaults to 300s (a duration like 90s or 5m).
          </p>
        </FormGroup>
        <FormGroup label={bold("Capacity floor, GiB (spec.tuning.reserveFloorGB)")}>
          <TextInput
            aria-label="capacity floor gib"
            type="number"
            min={0}
            max={1048576}
            value={reserveFloorGB}
            onChange={(_e, value) => setReserveFloorGB(value)}
          />
          <p style={desc}>
            Free space a volume group must keep for new volumes to be
            granted (0–1048576); defaults to 10 GiB.  0 reserves
            nothing — grants still must fit.  Keeps room so thin-pool
            auto-extend can keep running (issue #641).
          </p>
        </FormGroup>
        <FormGroup label={bold("Capacity floor, percent (spec.tuning.reservePct)")}>
          <TextInput
            aria-label="capacity floor percent"
            type="number"
            min={0}
            max={100}
            value={reservePct}
            placeholder="off"
            onChange={(_e, value) => setReservePct(value)}
          />
          <p style={desc}>
            Percent of the volume group kept free in addition; the
            larger of floor and percent wins.  Empty (the default)
            disables the percent term.
          </p>
        </FormGroup>
        <FormGroup label={bold("Forecast window (spec.tuning.forecastWindow)")}>
          <TextInput
            aria-label="forecast window"
            value={forecastWindow}
            placeholder="off"
            onChange={(_e, value) => setForecastWindow(value)}
          />
          <p style={desc}>
            Keep observed write rate × window free, and extend thin
            pools whose projected time-to-threshold falls inside it
            (the 95% threshold stays the backstop).  Empty or 0s
            (the shipped default) disables it; 30m is the measured
            recommendation (issue #652).
          </p>
        </FormGroup>
      </ExpandableSection>
      {submitError ? (
        <Alert variant="danger" isInline title="The form has problems">
          {submitError}
        </Alert>
      ) : null}
      {preflightHits ? (
        <Alert
          variant="danger"
          isInline
          title="Nothing was created — this setup conflicts with existing resources"
        >
          {preflightHits.map((hit) => (
            <p key={hit.kind + ":" + hit.message}>{hit.message}</p>
          ))}
        </Alert>
      ) : null}
      <Button variant="primary" type="submit" isLoading={busy}>
        Create
      </Button>
    </Form>
  );

  return <div className="co-create-page">{formTab}</div>;
};

export default KubuSanStorageCreateForm;
