// SPDX-License-Identifier: Apache-2.0
//
// "NBD data path TLS" on Settings -> Cluster configuration (issue
// #442): the GUI switch for the KubuSanConfig singleton.  The widget
// writes spec.nbdTLS through the signed-in user's own session (the
// plugin ServiceAccount keeps its zero RBAC - the console's access
// reviews below decide what the human may do), confirms the honest
// consequences before writing, and shows what the operator ACTUALLY
// applied next to what the CR asks for, so an environment override or
// a still-pending operand pass can never read as a silent lie.

import * as React from "react";
import { useState } from "react";
import {
  Alert,
  Button,
  Modal,
  ModalBody,
  ModalFooter,
  ModalHeader,
  Stack,
  StackItem,
  Switch,
} from "@patternfly/react-core";
import {
  k8sCreate,
  k8sUpdate,
  useK8sWatchResource,
  type K8sModel,
} from "@openshift-console/dynamic-plugin-sdk";

import {
  CONFIG,
  NBD_TLS_DISABLED,
  NBD_TLS_ENABLED,
  SINGLETON_NAME,
  desiredTLS,
  effectiveTLS,
  envOverride,
  newSingleton,
  pendingSync,
  toggleCopy,
  withTLS,
  type KubuSanConfig,
} from "../lib/tls.ts";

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

const watchSingleton = {
  groupVersionKind: {
    group: CONFIG.group,
    version: CONFIG.version,
    kind: CONFIG.kind,
  },
  name: SINGLETON_NAME,
  namespaced: false,
};

// ClusterConfigurationFieldType.custom component (see the SDK's
// cluster-configuration extension contract): `readonly` is the
// console's verdict from the extension's writeAccessReview.
const NbdTlsField: React.FC<{ readonly: boolean }> = ({ readonly }) => {
  const [cfg, loaded, loadError] =
    useK8sWatchResource<KubuSanConfig>(watchSingleton);
  const [confirming, setConfirming] = useState(false);
  const [busy, setBusy] = useState(false);
  const [writeError, setWriteError] = useState("");

  // Absent singleton (404) is a state, not an error: flipping TLS on
  // creates it; absent CRD surfaces as a load error and stays quiet.
  const missing = loaded && !cfg;
  const enabled = desiredTLS(cfg) === NBD_TLS_ENABLED;
  const effective = effectiveTLS(cfg);
  const override = envOverride(cfg);
  const pending = pendingSync(cfg);

  const target = enabled ? NBD_TLS_DISABLED : NBD_TLS_ENABLED;
  const copy = toggleCopy(target === NBD_TLS_ENABLED);

  function apply() {
    setBusy(true);
    setWriteError("");
    const request =
      missing && target === NBD_TLS_ENABLED
        ? k8sCreate<KubuSanConfig>({
            model: CONFIG_MODEL,
            data: newSingleton(target) as KubuSanConfig,
          })
        : k8sUpdate<KubuSanConfig>({
            model: CONFIG_MODEL,
            data: withTLS(cfg, target) as KubuSanConfig,
          });
    request.then(
      () => {
        setBusy(false);
        setConfirming(false);
      },
      (err: unknown) => {
        setBusy(false);
        const e = err as { message?: string; response?: unknown };
        setWriteError(
          (e && e.message) ||
            (e && e.response !== undefined && String(e.response)) ||
            String(err),
        );
      },
    );
  }

  // Flipping "off" while no singleton exists is a no-op - the
  // operator's default already IS plaintext; creating a disabled CR
  // only adds a file no one reads.
  const nothingToDisable = missing && !enabled;

  return (
    <Stack hasGutter>
      <StackItem>
        <Switch
          id="kubusan-nbd-tls-switch"
          label="TLS enabled"
          isChecked={enabled}
          isDisabled={readonly || busy || (!loaded && !loadError) || nothingToDisable}
          onChange={(_event, checked) => {
            void checked;
            setConfirming(true);
          }}
        />
      </StackItem>
      {loaded && cfg && (
        <StackItem isFilled>
          {override ? (
            <Alert
              variant="warning"
              isInline
              title="Environment override in effect"
            >
              The operator runs with KUBUSAN_NBD_TLS set; it shadows
              this switch. status.effectiveNBDTLS shows what is
              actually applied.
            </Alert>
          ) : pending ? (
            <Alert variant="info" isInline title="Operand pass pending" />
          ) : (
            effective !== null && (
              <span>
                Applied on the nodes: <b>{effective}</b>
              </span>
            )
          )}
        </StackItem>
      )}
      {writeError !== "" && (
        <StackItem>
          <Alert variant="danger" isInline title="Write failed">
            {writeError}
          </Alert>
        </StackItem>
      )}
      <Modal variant="small" isOpen={confirming} onClose={() => setConfirming(false)}>
        <ModalHeader title={copy.title} />
        <ModalBody>
          {copy.body.map((line) => (
            <p key={line}>{line}</p>
          ))}
        </ModalBody>
        <ModalFooter>
          <Button
            variant={target === NBD_TLS_ENABLED ? "primary" : "danger"}
            isLoading={busy}
            isDisabled={busy}
            onClick={apply}
          >
            {target === NBD_TLS_ENABLED ? "Enable TLS" : "Disable TLS"}
          </Button>
          <Button variant="link" onClick={() => setConfirming(false)}>
            Cancel
          </Button>
        </ModalFooter>
      </Modal>
    </Stack>
  );
};

export default NbdTlsField;
