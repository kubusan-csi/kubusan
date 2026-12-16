# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash

# This test directly tests the NBDExport CRD without using Volumes or
# StorageClass at all.
ksan-supported-modes Any
ksan-requires-nodes 2                 # exercises exports to a second node
ksan-requires-feature test-image      # needs nbdexport-helper.sh of the test image
ksan-requires-feature spare-block-device # cheats with the spare device
# (default /dev/vdc; export KSAN_SPARE_DEVICE to use a different one, e.g.
# /dev/sdf on a lab whose spare LUN is not virtio) and set KSAN_SPARE_DEVICE
# accordingly when invoking run.sh

ksan-stage "Creating NBDExport..."

# Manually create an NBDExport CR. Most users will never do this directly,
# but instead rely on KubuSAN to do it automatically based on CSI actions.
kubectl create -f - <<EOF
apiVersion: kubusan.io/v1alpha1
kind: NBDExport
metadata:
  name: export
  namespace: kubusan-system
spec:
  export: pvc-00000000-0000-0000-0000-000000000000-thin
  # The CRD needs a block device in /dev. Cheat and reuse the second VG
  # that this test is otherwise not using; however, this is unsafe to
  # do in a production environment.
  path: "${KSAN_SPARE_DEVICE:-/dev/vdc}"
  host: $(__ksan-get-node-name 0)
  sizeBytes: $((1024*1024))
EOF

# Wait for Status.Conditions["Available"]
ksan-poll 1 30 '[[ "$(ksan-get-condition nbdexport export Available)" == True ]]'

ksan-stage "Adding client..."
kubectl patch --namespace kubusan-system nbdexport export --type merge -p "
spec:
  clients:
    - $(__ksan-get-node-name 1)
"

# With the NBD TLS gate on (issue #374, docs/13) the server refuses
# plaintext, so the helper needs the client key material (issue #449):
# copy the kubusan-nbd-tls Secret into the test namespace (its keys
# are named ca.crt/client.crt/client.key, exactly what the helper's
# nbd-client -A/-F/-K want) and hand the mount path to the helper.
# The gate env is probed on the workloads that can carry it - the node
# DaemonSet and cluster Deployment (kustomize installs and the
# operator's operand injection) and the kubusan-operator Deployment
# (the operator's own gate) - first non-empty wins.  KSAN_NBD_TLS
# overrides the probe (enabled/disabled or 1/0).
tls_mode="${KSAN_NBD_TLS:-}"
if [[ -z "${tls_mode}" ]]; then
    for target in daemonset/node-controller-manager deployment/cluster-controller-manager deployment/kubusan-operator; do
        tls_mode=$(kubectl -n kubusan-system get "${target}" \
            -o jsonpath='{.spec.template.spec.containers[*].env[?(@.name=="KUBUSAN_NBD_TLS")].value}' \
            2>/dev/null || true)
        [[ -n "${tls_mode}" ]] && break
    done
fi
case "${tls_mode}" in
    1 | true) tls_mode=enabled ;;
    0 | false) tls_mode=disabled ;;
esac
tls_helper_arg=""
tls_mount_item=""
tls_volume_item=""
if [[ "${tls_mode}" == "enabled" ]]; then
    ksan-stage "Copying the NBD TLS client material..."
    cert_dir=$(mktemp -d)
    for cert_key in ca.crt client.crt client.key; do
        kubectl -n kubusan-system get secret kubusan-nbd-tls \
            -o "jsonpath={.data.${cert_key//./\\.}}" | base64 -d > "${cert_dir}/${cert_key}"
    done
    kubectl create secret generic nbd-tls-client --from-file="${cert_dir}" \
        --dry-run=client -o yaml | kubectl apply -f -
    rm -rf "${cert_dir}"
    tls_helper_arg="            - /etc/nbd-tls"
    tls_mount_item="            - name: nbd-tls
              mountPath: /etc/nbd-tls
              readOnly: true"
    tls_volume_item="        - name: nbd-tls
          secret:
            secretName: nbd-tls-client"
fi

# Run a pod with two containers: one to keep the pod alive indefinitely
# (useful for debugging), the other that checks the NBD connection via
# the accompanying test script
kubectl create -f - <<EOF
    apiVersion: v1
    kind: Pod
    metadata:
      name: test-pod
    spec:
      nodeName: $(__ksan-get-node-name 1)
      # The client must be in the host's network namespace: a real NBD
      # consumer is the host kernel's nbd-client, and the driver's
      # kubusan-nbd-restrict NetworkPolicy admits only the host-network
      # policy group to port 10809.  (Stacks without NetworkPolicy
      # enforcement, e.g. kind, ran this fine without the flag.)
      hostNetwork: true
      terminationGracePeriodSeconds: 0
      restartPolicy: Never
      containers:
        - name: test
          image: $TEST_IMAGE
          command:
            - ./nbdexport-helper.sh
            - "$(kubectl -n kubusan-system get nbdexports export -o jsonpath='{.status.uri}')"
            - "${KSAN_SPARE_DEVICE:-/dev/vdc}"
${tls_helper_arg}
          volumeMounts:
            - name: dev
              mountPath: /dev
${tls_mount_item}
          securityContext:
            privileged: true
        - name: sleep
          image: $TEST_IMAGE
          command:
            - sleep
            - infinity
      volumes:
        - name: dev
          hostPath:
            path: /dev
            type: Directory
${tls_volume_item}
EOF

# The exit-code jsonpath lives in a variable because the ksan-poll below
# references it as \${jsonpath} inside its quoted command string: the
# expansion deliberately happens at every retry attempt in this shell,
# which is also why shellcheck cannot see the use (SC2034).
# shellcheck disable=SC2034
jsonpath='{.status.containerStatuses[?(@.name=="test")].state.terminated.exitCode}'
ksan-poll 1 60 "[[ \"\$( kubectl get pod test-pod -o jsonpath=\"\${jsonpath}\" )\" = 0 ]]"

ksan-stage "Marking export degraded..."
kubectl patch --namespace kubusan-system nbdexport export --type merge -p "
spec:
  path: ""
"
ksan-poll 1 30 '[[ "$(ksan-get-condition nbdexport export Available)" == False ]]'

ksan-stage "Deleting export..."
kubectl delete pod test-pod --timeout=30s
kubectl delete --namespace kubusan-system --wait=false nbdexport export
kubectl delete secret nbd-tls-client --ignore-not-found

ksan-stage "Dropping client..."
kubectl patch --namespace kubusan-system nbdexport export --type merge -p "
spec:
  clients: []
"
ksan-poll 1 30 "[[ -z \"\$(kubectl get --no-headers --namespace kubusan-system nbdexport 2>/dev/null)\" ]]"
