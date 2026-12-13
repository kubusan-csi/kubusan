// SPDX-License-Identifier: Apache-2.0
//
// The KubuSAN console plugin's KubuSanStorage create form (issues
// #356, #385), wired up by the console.resource/create extension in
// console-extensions.json.
//
// This is the webpack Module-Federation port of the retired
// hand-written SystemJS module
// (internal/consoleplugin/assets/device-form.js); the behaviour is a
// deliberate 1:1 copy, down to the wording of every label and the
// content-confirmation rule of StorageDevice: a disk with detectable
// data only becomes selectable once its own "allow overwriting
// existing data" box is ticked, and un-ticking it takes the
// selection away again.  The pure state helpers live in ../lib/form.ts
// and ../lib/inventory.ts (node:test covered).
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
  Tab,
  TabContent,
  Tabs,
  TextArea,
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
  type DeviceInventoryEntry,
} from "../lib/inventory.ts";
import {
  DEFAULT_CR_NAME,
  DEFAULT_NAMESPACE,
  INVENTORY,
  STORAGE,
  devicesFrom,
  formToYaml,
  specFrom,
  validateForm,
  type DeviceSelection,
  type FormState,
  type ManualDevice,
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
  // manual devices the inventory does not know (yet): [{wwid, allow}]
  const [manualDevices, setManualDevices] = useState<ManualDevice[]>([]);
  const [manualInput, setManualInput] = useState("");
  const [manualAllow, setManualAllow] = useState(false);
  const [submitError, setSubmitError] = useState("");
  const [created, setCreated] = useState<K8sResourceCommon | null>(null);
  const [busy, setBusy] = useState(false);
  const [activeTab, setActiveTab] = useState("form");

  const rows = entriesToRows(inventory && inventory.status ? inventory.status.devices : []);
  const devices = devicesFrom(selections, manualDevices);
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

  function addManualDevice() {
    const wwid = manualInput.trim();
    if (!wwid) {
      return;
    }
    setManualDevices((prev) => {
      if (prev.some((m) => m.wwid === wwid)) {
        return prev;
      }
      return prev.concat([{ wwid, allow: manualAllow }]);
    });
    setManualInput("");
    setManualAllow(false);
  }

  function removeManualDevice(wwid: string) {
    setManualDevices((prev) => prev.filter((m) => m.wwid !== wwid));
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
        setBusy(false);
        setCreated(obj);
        // The console create page navigates back when a callback is
        // supplied; the success panel keeps working without one.
        if (props && typeof props.callback === "function") {
          props.callback(obj);
        }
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

  if (created) {
    return (
      <div className="co-create-page">
        <Alert variant="success" isInline title="KubuSanStorage created">
          {`KubuSanStorage ${state.name} created in ${namespace}. `}
          <a href={`/k8s/ns/${namespace}/${STORAGE.plural}`}>
            View all KubuSanStorage resources
          </a>
        </Alert>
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

      <h3>Devices</h3>
      {!loaded && !loadError ? (
        <p>Loading the device inventory…</p>
      ) : null}
      {loadError ? (
        <Alert variant="danger" isInline title="Could not read the device inventory">
          {`${String(loadError)} — you can still add device ids by hand below.`}
        </Alert>
      ) : null}
      {inventoryMissing ? (
        <p>
          No inventorised devices reported yet. The operator builds the
          KubuSanDeviceInventory (&lsquo;kubectl -n {namespace} get
          kdevinv&rsquo;) by itself within a minute of the node pods
          starting; devices appear here as it fills. Device ids can also
          be typed by hand below.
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
                  {row.vgName ? (
                    <span> {row.vgName}</span>
                  ) : null}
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
      <div>
        {manualDevices.map((m) => (
          <div key={`manual-${m.wwid}`}>
            <Checkbox
              id={`kubusan-manual-device-${m.wwid}`}
              label={m.wwid}
              isChecked
              onChange={() => removeManualDevice(m.wwid)}
            />{" "}
            {m.allow ? <Label color="green">content allowed</Label> : null}{" "}
            <Button
              variant="link"
              isInline
              onClick={() => removeManualDevice(m.wwid)}
            >
              remove
            </Button>
          </div>
        ))}
      </div>
      <FormGroup label="add device id">
        <TextInput
          aria-label="add device id"
          value={manualInput}
          placeholder="36001405f2a…"
          onChange={(_e, value) => setManualInput(value)}
        />{" "}
        <Button variant="control" onClick={addManualDevice}>
          Add
        </Button>
        <div>
          <Checkbox
            id="kubusan-manual-allow"
            label="allow overwriting existing data (required for disks with content)"
            isChecked={manualAllow}
            onChange={(_e, checked) => setManualAllow(checked)}
          />
        </div>
      </FormGroup>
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

  const yamlTab = (
    <div>
      <p>
        The document the form describes, live. Apply it with kubectl or
        paste it into the stock YAML editor - the YAML path always stays
        available.
      </p>
      <TextArea
        aria-label="KubuSanStorage YAML"
        readOnlyVariant="default"
        readOnly
        spellCheck={false}
        rows={20}
        value={formToYaml(state)}
      />
    </div>
  );

  return (
    <div className="co-create-page">
      <Tabs
        activeKey={activeTab}
        onSelect={(_event, eventKey) => setActiveTab(String(eventKey))}
        aria-label="KubuSanStorage create modes"
      >
        <Tab eventKey="form" title="Form" tabContentId="kubusan-create-form-tab" />
        <Tab eventKey="yaml" title="YAML" tabContentId="kubusan-create-yaml-tab" />
      </Tabs>
      <TabContent
        id="kubusan-create-form-tab"
        eventKey="form"
        activeKey={activeTab}
        aria-label="Form"
      >
        {formTab}
      </TabContent>
      <TabContent
        id="kubusan-create-yaml-tab"
        eventKey="yaml"
        activeKey={activeTab}
        aria-label="YAML"
      >
        {yamlTab}
      </TabContent>
    </div>
  );
};

export default KubuSanStorageCreateForm;
