# Storage preflight

One command per node — deployed at once to the whole cluster — that
answers the scariest question of the manual Runbook in
[docs/1](../../../docs/1-getting-started.md) ("Shared VG
configuration"): *does every node see the same shared LUNs, the same
devices file, the same (shared) volume group, with locking started?*
It changes nothing; creating PVs/VG remains the admin's Runbook job.

## Run it

The manifests carry no `metadata.namespace` (issue #328): the target
namespace is decided at apply time — by `-n` below or by a namespace
transformer in your own overlay.  The preflight belongs in the
driver's own namespace: `kubusan-system` on the operator and plain-
kustomize installs, `openshift-storage` on the `deploy/openshift`
overlay.  Applying into a namespace that does not exist fails with a
named NotFound — run the driver install first.

```console
NS=kubusan-system           # or openshift-storage on the deploy/openshift install
oc adm policy add-scc-to-user privileged -z storage-preflight -n "$NS"   # OpenShift only; see below
kubectl -n "$NS" apply -k deploy/kubernetes/preflight
tests/preflight/preflight.sh collect
```

`preflight.sh collect` reads from `KUBUSAN_PREFLIGHT_NS` (default
`kubusan-system`) — export the same value you applied into.  Use the
explicit `kubectl -n` apply above rather than `preflight.sh apply`:
the script's apply pipes plain `kubectl kustomize` output and would
land in the current context's namespace.

The `scc` grant is needed on OpenShift only: the DaemonSet runs under
its own `storage-preflight` service account (shipped by the
kustomization) and OpenShift admits privileged pods only through the
`privileged` SCC (issue #204).  When done: delete the DaemonSet first,
then revoke with `remove-scc-from-user` — revoking while the DaemonSet
still lives makes rescheduled pods fail until it is gone.  On plain
Kubernetes no grant exists and nothing is needed.

Before applying, edit `preflight-daemonset.yaml` and replace `kubusan-vg`
with one `--vg` per shared volume group your StorageClasses reference.
A custom image works without editing the manifest:

```console
kubectl kustomize deploy/kubernetes/preflight |
    sed -E 's#image: ghcr.io/kubusan-csi/kubusan:.*#image: my.registry/kubusan:tag#' |
    kubectl -n "$NS" apply -f -
```

The DaemonSet uses exactly the driver node pods' privileges (privileged
+ `hostPID`, needed to inspect the host through `nsenter` — see
`internal/common/commands`) and no Kubernetes access at all (no service
account token).  All cluster-side reading (`kubectl logs`, and the
DaemonSet itself) is done with *your* kubectl credentials.  The pod
also mounts the host's `/run`: the lock-daemon check runs the
`lvmlockctl` shipped in the preflight image against the driver
sidecar's `/run/lvm/lvmlockd.socket`, joining the daemon's network
namespace for the reply (an abstract socket) through the shared host
PID namespace — because since issue #138 hosts carry no lock tooling
of their own (a node without a running lock daemon is reported as
`lvmlockd-unavailable`, never as a mount or binary failure).

## Reading the result

Per node, the pod prints one JSON report on stdout and a compact
summary on stderr; the exit code is 0 when the local node is ok and 1
otherwise.  `tests/preflight/preflight.sh` collects the JSON from all
node logs and prints the cross-node QUORUM TABLE:
```
resource                        agent1      agent2      server
vg kubusan                         yes         yes         yes
vg-visible kubusan                  yes         yes          no
wwid 6001405f30000001              yes         yes          no
FAIL: node server does NOT see vg-visible kubusan
FAIL: node server: vg-not-visible:kubusan
FAIL: node server: devices-file-missing:kubusan
```

Exit code 0 means every node saw every shared resource and every local
report passed.

The collected reports live in `./preflight-report-<date-and-time>/`
(`KUBUSAN_PREFLIGHT_OUT` overrides): per reporting node a `<node>.json`
with exactly the JSON document and a `<node>.txt` with the human
summary — a node whose log carried no JSON line keeps its raw log in
the `.txt` and is named in the FAIL lines.

## Teardown

```console
kubectl -n "$NS" delete daemonset/storage-preflight
```
