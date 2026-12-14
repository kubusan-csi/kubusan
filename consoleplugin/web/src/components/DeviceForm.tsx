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
  Form,
  FormGroup,
  HelperText,
  HelperTextItem,
  Label,
  TextInput,
} from "@patternfly/react-core";
import {
  k8sCreate,
  useK8sWatchResource,
  type K8sModel,
  type K8sResourceCommon,
} from "@openshift-console/dynamic-plugin-sdk";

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
  devicesFrom,
  specFrom,
  storageClassDocs,
  validateForm,
  type DeviceSelection,
  type FormState,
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

// Core v1 StorageClass model for the optional class creation
// (cluster-scoped, like the console's own StorageModel).
const SC_MODEL: K8sModel = {
  abbr: "SC",
  kind: "StorageClass",
  label: "StorageClass",
  labelPlural: "StorageClasses",
  plural: "storageclasses",
  apiVersion: "v1",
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

  const [crName, setCrName] = useState(DEFAULT_CR_NAME);
  const [vgName, setVgName] = useState("");
  const [metadataSize, setMetadataSize] = useState("");
  const [enableSetup, setEnableSetup] = useState(false);
  // selections: { wwID -> { selected, allow } }
  const [selections, setSelections] = useState<
    Record<string, DeviceSelection>
  >({});
  const [submitError, setSubmitError] = useState("");
  const [created, setCreated] = useState<K8sResourceCommon | null>(null);
  const [createdClasses, setCreatedClasses] = useState(false);
  const [classError, setClassError] = useState("");
  const [createClasses, setCreateClasses] = useState(true);
  const [busy, setBusy] = useState(false);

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
  };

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

  function onSubmit(event: React.FormEvent) {
    event.preventDefault();
    const problems = validateForm(state);
    if (problems.length) {
      setSubmitError(problems.join("; "));
      return;
    }
    setSubmitError("");
    setBusy(true);
    const withClasses = createClasses && !vgExists;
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
          finish(obj, false, "");
          return;
        }
        // The CR exists by now; class failures must never hide that.
        Promise.all(
          storageClassDocs(state.name, state.vgName).map((doc) =>
            k8sCreate<K8sResourceCommon>({ model: SC_MODEL, data: doc as K8sResourceCommon })
          )
        ).then(
          () => finish(obj, true, ""),
          (err: unknown) => {
            const e = err as { message?: string; response?: unknown };
            const detail =
              (e && e.message) || (e && e.response !== undefined && String(e.response));
            finish(obj, false, detail || String(err));
          }
        );
      },
      (err: unknown) => {
        setBusy(false);
        const e = err as { message?: string; response?: unknown };
        const detail =
          (e && e.message) || (e && e.response !== undefined && String(e.response));
        setSubmitError(detail || String(err));
      }
    );
  }

  function finish(obj: K8sResourceCommon, classes: boolean, err: string) {
    setBusy(false);
    setCreatedClasses(classes);
    setClassError(err);
    setCreated(obj);
    // The console create page navigates back when a callback is
    // supplied; only after the class creations so the page does not
    // disappear mid-chain.
    if (props && typeof props.callback === "function") {
      props.callback(obj);
    }
  }

  if (created) {
    const scNames = state.name + "-linear and " + state.name + "-thin";
    return (
      <div className="co-create-page">
        <Alert variant="success" isInline title="KubuSanStorage created">
          {`KubuSanStorage ${state.name} created in ${namespace}. `}
          {createdClasses ? `StorageClasses ${scNames} created. ` : ""}
          <a href={`/k8s/ns/${namespace}/${STORAGE.plural}`}>
            View all KubuSanStorage resources
          </a>
        </Alert>
        {classError ? (
          <Alert variant="warning" isInline title="StorageClass creation failed" style={{ marginTop: "16px" }}>
            {`The KubuSanStorage exists, but a StorageClass could not be created (${classError}) — the signed-in user needs storageclasses.create; alternatively apply the classes from docs/1 with kubectl.`}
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
      <FormGroup label="Name">
        <TextInput
          aria-label="resource name"
          value={crName}
          onChange={(_e, value) => setCrName(value)}
        />
      </FormGroup>
      <FormGroup label="Volume group name (spec.vgName) *" isRequired>
        <TextInput
          aria-label="volume group name"
          value={vgName}
          placeholder="kubusan-vg"
          onChange={(_e, value) => setVgName(value)}
        />
        <HelperText>
          <HelperTextItem variant="indeterminate">
            Must match the lvmVolumeGroup parameter of the StorageClasses
            that will use it (docs/1).
          </HelperTextItem>
        </HelperText>
      </FormGroup>
      <FormGroup label="LVM metadata area size, MiB (optional)">
        <TextInput
          aria-label="metadata size in MiB"
          type="number"
          min={8}
          max={4096}
          placeholder="64"
          value={metadataSize}
          onChange={(_e, value) => setMetadataSize(value)}
        />
      </FormGroup>
      <Checkbox
        id="kubusan-enable-setup"
        label="Authorize onboarding actions (spec.enableSetup)"
        isChecked={enableSetup}
        onChange={(_e, checked) => setEnableSetup(checked)}
      />
      <HelperText>
        <HelperTextItem variant="indeterminate">
          Until this is set the operator stays strictly read-only; turning
          it on allows pvcreate/vgcreate/vgextend on the devices listed
          below.
        </HelperTextItem>
      </HelperText>
      {vgName && !vgExists ? (
        <>
          <Checkbox
            id="kubusan-create-classes"
            label={`Create the StorageClasses ${crName}-linear and ${crName}-thin for this volume group`}
            isChecked={createClasses}
            onChange={(_e, checked) => setCreateClasses(checked)}
          />
          <HelperText>
            <HelperTextItem variant="indeterminate">
              A StorageClass serves exactly one volume group (docs/1),
              so a fresh volume group gets its own pair; the Thin pool
              creates itself on first use. VolumeSnapshotClasses span
              the whole driver and stay untouched. Class creation runs
              with the signed-in user's permission
              (storageclasses.create).
            </HelperTextItem>
          </HelperText>
        </>
      ) : null}
      {vgExists ? (
        <HelperText>
          <HelperTextItem variant="indeterminate">
            Volume group {vgName} already exists — this onboarding
            extends it; the StorageClasses serving it stay as they are,
            so no new classes are offered.
          </HelperTextItem>
        </HelperText>
      ) : null}

      <h3>Devices</h3>
      <HelperText>
        <HelperTextItem variant="indeterminate">
          Disks that already belong to a volume group are not listed —
          remove the volume group first, or adopt an existing one with
          the documented kubectl flow (docs/1). The inventory fills
          about a minute after the node pods start.
        </HelperTextItem>
      </HelperText>
      {!loaded && !loadError ? (
        <p>Loading the device inventory…</p>
      ) : null}
      {loadError ? (
        <Alert variant="danger" isInline title="Could not read the device inventory">
          {`${String(loadError)} — reload this page once the inventory (kubectl -n ${namespace} get kdevinv) answers.`}
        </Alert>
      ) : null}
      {inventoryMissing ? (
        <p>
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
                label={row.label}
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
                      label="allow overwriting existing data"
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
      {submitError ? (
        <Alert variant="danger" isInline title="The form has problems">
          {submitError}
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
