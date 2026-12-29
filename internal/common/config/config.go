// SPDX-License-Identifier: Apache-2.0

package config

import (
	"errors"
	"math"
	"os"
	"strconv"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"

	"kubusan.io/kubusan/api/v1alpha1"
)

const (
	// + Don't forget to update deploy/kubernetes/kustomization.yaml
	// + when bumping this version string for a release.
	Version         = "v0.25.14"
	AppNameLabel    = "app.kubernetes.io/name"
	AppVersionLabel = "app.kubernetes.io/version"

	CsiSocketPath = "/run/csi/socket"

	// KubeletRootEnvVar overrides DefaultKubeletRootDir, the directory
	// the node plugin confines every request-supplied path to (finding
	// KSA-13, issue #302).  The CSI contract keeps all of kubelet's
	// volume paths under this root, so shipped clusters never need the
	// variable; it is the escape hatch for a kubelet started with a
	// relocated --root-dir.  Read once when the node server is built —
	// changing it takes a plugin restart.
	KubeletRootEnvVar = "KUBUSAN_KUBELET_ROOT_DIR"

	// DefaultKubeletRootDir is upstream kubelet's --root-dir and the
	// OpenShift default as well (both keep pod volumes under it; the
	// node plugin's own socket directory is a hostPath below it too).
	DefaultKubeletRootDir = "/var/lib/kubelet"

	// HostCmdTimeoutEnvVar overrides DefaultHostCmdTimeout, in whole
	// seconds.  "0" disables the default host-command timeout entirely
	// (everything becomes unbounded, the pre-timeout behavior); an unparsable
	// or negative value falls back to the default.  Read per call through
	// HostCmdTimeout so tests can tune it with t.Setenv.
	HostCmdTimeoutEnvVar = "KUBUSAN_HOST_CMD_TIMEOUT"

	// ReserveFloorEnvVar, ReservePctEnvVar and ForecastWindowEnvVar
	// tune the reserve floor of issue #641 (completed by issue #652).
	// Percentage thresholds alone are the wrong anchor for a thin pool
	// ladder - 5% of a 20 GiB pool is seconds of burst headroom while
	// 5% of a 10 TiB pool is years - so the CreateVolume admission (see
	// internal/csi/controller) reserves free space in the volume group:
	//
	//	reserve = max(RESERVE_FLOOR_GB, RESERVE_PCT% of the group,
	//	             observed_write_rate x FORECAST_WINDOW)
	//
	// The ForecastWindow term (issue #652) projects the fleet's
	// observed write pace: the fire-demo cliff of #641 walked 99.3% to
	// 99.7% in minutes, which no percent anchor can see coming, while
	// rate x window says "at this pace the group runs out in N
	// minutes".  The observed rate reaches the admission through the
	// KubuSanStorage CR bus (per-node diskstats observations in
	// status.nodes, fleet sum in status.vg.writeRateBytesPerSec) - see
	// internal/manager/node/writerate.go for who measures.
	//
	// The window DEFAULTS OFF (unset/0): unlike the static floor it can
	// refuse a volume on extrapolated data alone, so the knob must earn
	// an operator's trust explicitly (docs/1 recommends 30m, roughly
	// ten times the #641 cliff duration).  Every unknown rate fails
	// open to 0; see ForecastReserveBytes.
	ReserveFloorEnvVar   = "KUBUSAN_RESERVE_FLOOR_GB"
	ReservePctEnvVar     = "KUBUSAN_RESERVE_PCT"
	ForecastWindowEnvVar = "KUBUSAN_FORECAST_WINDOW"

	// DefaultReserveFloorGiB is the absolute reserve floor of issue
	// #641: 10 GiB is minutes-to-hours of auto-extend headroom on
	// every pool size, where a percent ring is only meaningful
	// relative to one.
	DefaultReserveFloorGiB = 10

	// DefaultHostCmdTimeout bounds every host/container command run
	// through internal/common/commands (without it, one hung `lvs` wedged
	// a volume's reconciles forever).  Audited long-running-by-design
	// commands and their realistic worst cases on spinning storage:
	// lvcreate of a thick LV (zeroing + activation) stays in the minutes;
	// lvextend (incl. thin-pool autoextend) and lvconvert --type
	// thin-pool (metadata init) are seconds; dmsetup
	// suspend/resume/remove against busy devices should complete in
	// seconds once in-flight I/O drains; lvs/lvchange/lvremove are
	// sub-second (lab3).  Commands that legitimately run for hours (dd
	// clone population, blkdiscard --zeroout wipe) go through the
	// *Context variants, which this default does NOT apply.  300 s is
	// roughly two orders of magnitude above the healthy worst case, so
	// it only ever fires on commands that would otherwise wedge a
	// reconciler permanently.
	DefaultHostCmdTimeout = 300 * time.Second

	LvmProfileName = "kubusan"
	LvmProfile     = "" +
		"# This file is part of the KubuSAN CSI plugin and may be automatically\n" +
		"# updated. Do not edit!\n" +
		"\n" +
		"activation {\n" +
		"        thin_pool_autoextend_threshold=95\n" +
		"        thin_pool_autoextend_percent=20\n" +
		"}\n"

	// LvmLockdConfig is the LVM configuration the driver injects into
	// every lvm command it runs (see commands.Lvm), replacing the
	// "/etc/lvm/lvm.conf edits" step of the docs/1 getting-started guide.
	//
	// LVM has no conf.d, and the driver must not rewrite the host's
	// lvm.conf (that file belongs to the host and to every other LVM
	// user on it), so the settings travel on each command line instead.
	// Verified against the lvm2 build we ship (2.03.43, Fedora 45): the
	// exact string parses in one line, and an unknown setting is only a
	// stderr warning ("Configuration setting ... unknown."), never a
	// failed command - so on hosts with lvm2 older than 2.03.28 the
	// version-gated validate_metadata below degrades to a log line.
	// Driver report parsers read stdout only, so that warning is inert.
	//
	// The settings, each from docs/1-getting-started.md "LVM
	// configuration":
	//   - global/use_lvmlockd=1: mandatory to use a shared VG.  Read-only
	//     reports never talk to lvmlockd, and plain (non-shared) VGs stay
	//     fully usable: lvmlockd guards them with its in-memory global
	//     lock (upstream lib/locking/lvmlockd.c: plain VGs are fine, only
	//     the daemon must answer for metadata changes and activation).
	//   - global/io_memory_size=32768: supports more volumes.
	//   - global/thin_check_options: the lvm defaults plus
	//     --skip-mappings, the documented speed-up for thin volumes.
	//   - config/validate_metadata="none": faster thin processing
	//     (lvm >= 2.03.28, see above).
	//   - devices/{multipath,md}_component_detection=0: better
	//     interaction with shared storage.
	//   - backup/archive=0: stop filling the host disk with metadata
	//     copies the driver cannot use.
	//   - activation/reserved_memory=0: supports more volumes.
	//
	// Deliberately NOT in here: any devicesfile setting - the driver
	// keeps scoping every command with its own "--devicesfile <vg>"
	// convention (the one exception is LvmLockdConfigUnscoped, see
	// there); and local/host_id, which belongs into the host's
	// lvmlocal.conf (written from the central host-id ConfigMap by the
	// node controller, see internal/manager/node/hostid.go) so that
	// admin tools and the sidecar see the same identity.
	//
	// The devices/global_filter IS in here (lvmDeviceScanFilter): the
	// one class of host device that must never even be OPENED by the
	// driver's LVM commands, because a scan through it can wedge a node
	// permanently (issue #354, see there).
	LvmLockdConfig = "global { use_lvmlockd = 1 io_memory_size = 32768 " +
		"thin_check_options = [ \"-q\", \"--clear-needs-check-flag\", \"--skip-mappings\" ] } " +
		"config { validate_metadata = \"none\" } " +
		"devices { multipath_component_detection = 0 md_component_detection = 0 " +
		lvmDeviceScanFilter + " } " +
		lvmConfigTail

	// lvmDeviceScanFilter is the devices/global_filter both config
	// variants inject, and the reason it exists even though every
	// command is already scoped with "--devicesfile <vg>":
	//
	//   - The wedge (v0.21.0-rc2 acceptance, ocp4bm trio; maintainer
	//     dossiers ~/tmp/kubusan/vmrun-v0.21.0-rc2/forensics/ and
	//     ~/tmp/kubusan/trio-debug-rc2/, issue #354): after a KubeVirt
	//     live-migration switch-over the source node can carry a
	//     read-only /dev/loopN whose backing file is the kubelet
	//     volumeDevices globalMap path of the migrated volume - a bind
	//     of the very kubusan-upper dm handoff bridge.  That stack is
	//     circular (loop -> dm bridge -> LV), and an AIO label scan
	//     running into it blocks uninterruptibly; when the driver's
	//     bounded host-command wrapper then kills the scan, the dying
	//     process stays in D (exit_aio) holding /run/lock/lvm/P_global
	//     WRITE forever and every subsequent LVM command on the node
	//     hangs.  Only releasing the loop (losetup -d) and error-table
	//     loading the dm target clears it by hand.
	//
	//   - Why --devicesfile scoping does not cover this: a devices file
	//     restricts which devices LVM USES for VG operations, but label
	//     DISCOVERY still probes the rest of the device tree -
	//     vgimportdevices, which every node pass runs to learn about
	//     grown VGs, exists precisely because new PVs must be found
	//     OUTSIDE the file, and the wedged scan's open fds (loop0-3,
	//     sda..sdf, kubusan-upper-pvc-...) show it doing exactly that.
	//     global_filter is the one knob that keeps a device unopened:
	//     "Devices rejected by global_filter are not opened by LVM"
	//     (lvm.conf(5)).  Filtered families are the loop devices (the
	//     circular edge) and /dev/mapper/kubusan-*, the driver's own
	//     dm handoff bridge (internal/common/dm): a linear mirror of
	//     the LV that carries no LVM metadata of its own, so scanning
	//     it adds nothing but another path into the blocking stack.
	//
	//   - Why this cannot blind the driver to a legitimate PV: the
	//     wizard declares storage by WWID, resolves it through
	//     /dev/disk/by-id and identifies devices by lsblk WWN/SERIAL
	//     (internal/manager/node/blockio.go); the inventory never
	//     reports loop or ram devices (docs/5 "Metrics").  A KubuSAN PV
	//     is a real LUN and neither its by-wwid spellings nor its sd/
	//     cciss/nvme names match either pattern.  (The historical T1
	//     mini-lab hand-built a VG on a loopback LUN - docs/10 retires
	//     that tier; a hand-made loop-PV VG is exactly what the filter
	//     refuses to see, and by design.)
	//
	// The kubelet globalMap path itself needs no filter entry: it is
	// not a device node; the circularity is reached THROUGH the loop
	// device, and that is the edge this filter cuts.
	lvmDeviceScanFilter = "global_filter = [ \"r|^/dev/loop[0-9]|\", \"r|^/dev/mapper/kubusan-|\" ]"

	// LvmLockdConfigUnscoped is LvmLockdConfig plus
	// devices/use_devicesfile = 0, for the one query that must see a
	// device OUTSIDE every devices file: the wizard's pre-pvcreate PV
	// check on a raw LUN (internal/manager/node deviceIsPV).  On hosts
	// with use_devicesfile on - the lvm2 2.03 default, and KubuSAN's
	// lockspace starter maintains per-VG devices files - a plain
	// `lvm pvs <path>` consults the host's active devices file and
	// answers with "Cannot use ...: device is not in devices file"
	// instead of the clean no-label verdict, which wedged the first
	// live grow (issue #265).  Create verbs (pvcreate, vgextend) take
	// their command-line device past the filter themselves, so ONLY
	// this label scan needs the unscoped variant; everything else
	// keeps the driver's --devicesfile scoping.
	LvmLockdConfigUnscoped = "global { use_lvmlockd = 1 io_memory_size = 32768 " +
		"thin_check_options = [ \"-q\", \"--clear-needs-check-flag\", \"--skip-mappings\" ] } " +
		"config { validate_metadata = \"none\" } " +
		"devices { multipath_component_detection = 0 md_component_detection = 0 use_devicesfile = 0 " +
		lvmDeviceScanFilter + " } " +
		lvmConfigTail

	// lvmConfigTail is the trailing sections shared by both LVM config
	// variants above.
	lvmConfigTail = "backup { backup = 0 archive = 0 } " +
		"activation { reserved_memory = 0 }"

	// NbdTLSEnvVar gates TLS on the NBD data path (issue #374,
	// docs/13-nbd-tls.md): only the exact value "enabled" turns it on,
	// anything else (including "disabled" and unset) keeps today's
	// plaintext behavior until the documented minor-version flip.  The
	// variable is read on every call through NbdTLSEnabled, and lives
	// on BOTH sides of the data path: the operator operand reconciler
	// turns it into the qemu-storage-daemon TLS arguments (it reads
	// its own copy of the variable), and the node manager turns it
	// into the nbd-client proxy options at attach time.
	NbdTLSEnvVar = "KUBUSAN_NBD_TLS"

	// NbdTLSMaterialDir is the read-only Secret mount holding the
	// cluster NBD TLS key material (operand Secret NbdTLSSecretName).
	// NbdTLSServerDir is what qemu's tls-creds-x509 dir= property
	// points at (ca-cert.pem, server-cert.pem, server-key.pem — the
	// file names qemu requires); NbdTLSClientDir holds the nbd-client
	// proxy material (ca.crt, client.crt, client.key — names we pass
	// explicitly through -A/-F/-K).
	NbdTLSMaterialDir = "/etc/kubusan/nbd-tls"
	NbdTLSServerDir   = NbdTLSMaterialDir + "/server"
	NbdTLSClientDir   = NbdTLSMaterialDir + "/client"

	// NbdTLSSecretName is the operand-managed Secret carrying the
	// cluster CA plus the server and client key pairs.  It is the
	// Secret's NAME, not any key material (the value never enters a
	// log or CR), so gosec's credential-name heuristic is a false
	// positive here.
	NbdTLSSecretName = "kubusan-nbd-tls" // #nosec G101 -- object name, not a secret value

	// NbdTLSServerName is the DNS name the NBD server certificate
	// carries and the name nbd-client verifies against with -H.  It
	// is deliberately NOT the dialed host: NBDExport.Status.URI
	// carries the server POD IP (StartExport builds the URI from
	// config.PodIP), which is dynamic per pod instance and unknown to
	// the operand reconciler that generates the cluster-wide
	// certificate — a static name verified against the dedicated
	// cluster CA gives the same binding (only a CA-signed key can
	// complete the handshake).  This is step 2's decision on
	// docs/13-nbd-tls.md open unknown 1.
	NbdTLSServerName = "nbd.kubusan.internal"

	// NbdTLSClientCommonName is the subject CN of the client
	// certificate; the server's default-deny authz-list allows exactly
	// this DN (docs/13-nbd-tls.md Decision).
	NbdTLSClientCommonName = "kubusan-node"

	// HostIDConfigMapName is the ConfigMap (in the driver namespace)
	// holding the central sanlock/lvmlockd host_id assignment: one key
	// per node name, one host_id per key.  lvm's sanlock lock manager
	// needs every host of a shared VG to present a host_id that is
	// unique among all hosts touching that VG and stable across reboots
	// (docs/1-getting-started.md "LVM configuration"); on OpenShift the
	// MCO-managed /etc makes per-node lvmlocal.conf editing painful, so
	// the node controller reserves the ids here - the API server is the
	// only place that can hand them out without collisions (updates run
	// under optimistic concurrency) - and writes each node's file from
	// its own entry.
	HostIDConfigMapName = "kubusan-host-ids"

	// DeviceInventoryCRName is the well-known name of the single
	// KubuSanDeviceInventory instance the operator maintains in its
	// own namespace (issue #272): the cluster controller ensures the
	// object exists, every node writes only its own status.nodes
	// entry, and no user action is required for the picture to be
	// there before any KubuSanStorage CR is ever created.
	DeviceInventoryCRName = "device-inventory"

	// Sanlock's own limit (docs/1, lvmlocal.conf section): host_id is an
	// integer in 1..2000.
	MinHostID = 1
	MaxHostID = 2000
)

var (
	Domain              = v1alpha1.Group
	Finalizer           = Domain + "/finalizer"
	CloneSourceLabel    = Domain + "/cloneSourcePool"
	PopulationNodeLabel = Domain + "/populationNode"

	// UninstallGuardFinalizer guards the KubuSanStorage CR against an
	// uninstall that races live attachments (issue #347): while any
	// Volume of the CR's volume group still reports attachments (or
	// pending attaches) - or any ThinPoolLv of it is active on a node -
	// the cluster controller refuses to release this finalizer, keeps
	// the CR Terminating with condition UninstallBlockedVolumesInUse,
	// and fires the matching Warning event.  It deliberately never
	// stops user workloads and never touches LVM data; it only holds
	// the CR until the documented order (docs/5 "Uninstall" step 1) is
	// followed.  Deleting the CRD bypasses it - honestly.
	UninstallGuardFinalizer = Domain + "/uninstall-guard"

	// ClaimRefAnnotation records, on a Volume CR created by CreateVolume,
	// the PersistentVolumeClaim that provisioning was started for, as
	// "<namespace>/<name>".  It is the claim identity the cluster
	// controller needs to recognise an abandoned provisioning (a CR with no
	// PV and no PVC); spec.binding cannot serve that purpose because it
	// also carries the raw CSI volume name when the name had to be hashed.
	// CRs created before this annotation existed simply lack it and are
	// never reclaimed.
	ClaimRefAnnotation = Domain + "/claimRef"

	// StaleAttachSinceAnnotation records, on a Volume CR whose
	// spec.attachToNodes still names a node that no pod uses (issue #44),
	// the RFC3339 time the node controller first observed that state.  It
	// anchors the reclamation grace period across node-controller restarts
	// and is written exclusively by the stale-attach sweep in
	// internal/manager/node/attach_reclaim.go; the sweep removes it when
	// the volume comes back into use or when it reclaims the stale entry.
	StaleAttachSinceAnnotation = Domain + "/staleAttachSince"

	// PvObservedAnnotation records, on a Volume CR that the driver once saw
	// a PersistentVolume for, the RFC3339 time of that observation.  Deleting
	// the PV object is the documented way to keep a Retain-policy volume for
	// later reuse, and afterwards the CR looks exactly like an abandoned
	// provisioning (no PV, no PVC); the annotation is the evidence that the
	// volume was real and makes it off-limits for reclamation.  It is written
	// by the sweep AND by every Volume reconcile that observes the PV (issue
	// #308 - before, only a sweep pass that happened to look at the right
	// moment stamped it) in internal/manager/cluster/volume_gc.go, and never
	// removed.
	PvObservedAnnotation = Domain + "/pv-observed"

	// PvGoneSinceAnnotation records, on a Volume CR the abandoned-CR sweep
	// first judged abandoned, the RFC3339 time of that judgement - when the
	// driver first OBSERVED the PersistentVolume and the claim to be absent
	// (issue #308).  It anchors the reclaim grace period to the disappearance
	// instead of to the CR's creation, which is what keeps a volume whose PV
	// lived and died between two sweeps from being condemned by a CR that is
	// simply old, and it makes the reclaim intent durable across manager
	// restarts.  The sweep writes it on a first sight of abandonment (and
	// only reports that pass), refreshes it away when the volume is live
	// again, and deletes only once it has aged past the grace period under
	// UID/resourceVersion preconditions; an unparseable or future-dated value
	// is treated as ambiguous evidence and stays report-only.
	PvGoneSinceAnnotation = Domain + "/pv-gone-since"

	// PvObservationAnnotation is the durable binding-intent record of
	// issue #568 (DATA-01).  The pv-gone-since record above proves WHEN the
	// driver first saw the PersistentVolume and the claim absent; it says
	// nothing about whether a PV existed BEFORE that record.  During a total
	// operator outage a Retain-policy PV can be created and deleted entirely
	// unseen, and once the absence record has aged the abandoned-CR sweep
	// would delete the Volume CR - and with it the backing storage the
	// operator meant to keep.  The sweep therefore deletes an aged
	// disappearance only on top of a provable never-bound chain:
	//
	//   - "birth/<RFC3339>": written atomically by CreateVolume when it
	//     creates the Volume CR.  The provisioner writes the PV - the name
	//     CreateVolume was called under - only AFTER CreateVolume returns,
	//     so no PV can exist at the CR's birth.  The stamp proves
	//     "never bound" only while the CR was born within the current
	//     cluster-manager process's lifetime: no process, no observation,
	//     and any gap may hide a PV that lived and died unseen.
	//   - "seen/<RFC3339>": written by the cluster manager's abandoned-CR
	//     sweep on every pass that finds the CR PersistentVolume-less and
	//     keeps it (recording the absence or waiting out its grace).  It is
	//     only advanced from an already-creditable value (or an explicit
	//     "admin"), so a live chain means "continuously observed PV-less in
	//     this manager process since <time>".
	//   - "admin": the administrator ASSERTS the volume is genuinely
	//     abandoned (never bound or its retained data no longer wanted) and
	//     re-arms the reclamation.  This is the documented explicit action
	//     for legacy CRs whose intent was never persisted, e.g.
	//     "kubectl -n kubusan-system annotate volume <cr> kubusan.io/pv-observation=admin".
	//
	// Anything else - a missing annotation (CRs predating this contract), an
	// unparseable or future-dated timestamp, or a stamp whose chain crosses an
	// unobserved manager gap - proves nothing.  The sweep never deletes on
	// it; the pass that would have deleted instead records the Warning event
	// AbandonedVolumeCrIntentUnproven and leaves the CR (and its storage)
	// alone until an operator acts (recreate the PV under the recorded
	// handle to keep the volume, or set "admin" to reclaim it).
	PvObservationAnnotation = Domain + "/pv-observation"

	// PvObservationBirthPrefix marks a PvObservationAnnotation written at
	// CR creation by CreateVolume (see there).
	PvObservationBirthPrefix = "birth/"

	// PvObservationSeenPrefix marks a PvObservationAnnotation written by a
	// cluster-manager observation that confirmed the CR's PersistentVolume
	// absent.
	PvObservationSeenPrefix = "seen/"

	// PvObservationAdminValue is the explicit administrator re-arm value of
	// the PvObservationAnnotation (see there).
	PvObservationAdminValue = "admin"

	// ForceActivateAnnotation commands a forced activation takeover on the
	// node named as its value (issue #65): the operator ASSERTS that the
	// node currently holding the volume's LVM activation is powered off /
	// fenced, and orders the ThinPoolLv to be activated on the named node
	// now, bypassing the issue #60 drain handshake (a dead owner's NBD
	// clients are already hung and reconnect through the normal watch-driven
	// attach flow once the export is recreated).  An empty value or a
	// different node name is inert.
	//
	// The command is ONE-SHOT: it stays armed (and keeps the takeover
	// working through idempotent retries) until the takeover is
	// established on the named node, at which point the node controller
	// consumes it by removing the annotation.  A consumed command can
	// therefore never re-flip activation away from a later, live owner;
	// annotating the SAME node again re-arms a fresh takeover (docs/1
	// runbook).  The ForceActivated condition on the ThinPoolLv keeps the
	// takeover auditable (and the stale-owner stand-down guard armed)
	// from latching until that node deactivates the pool.
	//
	// DANGER: the assertion is operator judgment, not driver knowledge.
	// Activating a thin LV whose previous owner still holds it writable
	// risks on-storage corruption.  Every takeover is emitted as event
	// ActivationForcedTakeover on the Volume and ThinPoolLv and documented
	// in docs/2-architecture.md ("Forced takeover").
	ForceActivateAnnotation = Domain + "/force-activate"

	CommonLabels = map[string]string{
		AppNameLabel:    "kubusan",
		AppVersionLabel: Version,
	}

	LocalNodeName = os.Getenv("NODE_NAME")
	PodName       = os.Getenv("POD_NAME")
	PodIP         = os.Getenv("POD_IP")

	Namespace string

	// NamespaceErr records why Namespace could not be determined during
	// package initialization.  Binaries must fail fast when it is set
	// (see cmd/main.go); importing code — most importantly tests — must
	// not panic, so init() never does.
	NamespaceErr error

	Scheme = runtime.NewScheme()

	MaxConcurrentReconciles int

	ErrCannotDetermineNamespace = errors.New("could not determine namespace from service account or WATCH_NAMESPACE env var")
)

func init() {
	Namespace, NamespaceErr = getNamespace()

	utilruntime.Must(clientgoscheme.AddToScheme(Scheme))

	utilruntime.Must(v1alpha1.AddToScheme(Scheme))
	// +kubebuilder:scaffold:scheme
}

// serviceAccountNamespaceFile is a variable so tests can point it at a
// temporary file.
var serviceAccountNamespaceFile = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"

// HostCmdTimeout returns the default bounded-execution timeout for host
// and container commands (see DefaultHostCmdTimeout).  The result is
// read from the environment on every call; zero means "no default
// timeout".
func HostCmdTimeout() time.Duration {
	raw, present := os.LookupEnv(HostCmdTimeoutEnvVar)
	if !present || raw == "" {
		return DefaultHostCmdTimeout
	}
	seconds, err := strconv.Atoi(raw)
	if err != nil || seconds < 0 {
		// A broken knob must not silently unbound everything: fall back
		// to the safe default.
		return DefaultHostCmdTimeout
	}
	return time.Duration(seconds) * time.Second
}

// KubeletRootDir reports the kubelet root directory that every path a
// node request supplies must stay inside (see KubeletRootEnvVar).  An
// unset or empty variable keeps the default.
func KubeletRootDir() string {
	raw, present := os.LookupEnv(KubeletRootEnvVar)
	if !present || raw == "" {
		return DefaultKubeletRootDir
	}
	return raw
}

// ReserveFloorBytes returns the static hybrid floor of issue #641 for
// a volume group of vgTotalBytes: max(KUBUSAN_RESERVE_FLOOR_GB in
// bytes, KUBUSAN_RESERVE_PCT percent of the group), so a small pool
// keeps an absolute cushion and a huge one a proportional one.  Like
// HostCmdTimeout the knobs are read per call so tests can tune them
// with t.Setenv; invalid values fall back to the defaults instead of
// silently disabling the floor.  The rate term of issue #652
// (KUBUSAN_FORECAST_WINDOW) is NOT included here - call
// ReserveFloorBytesWithForecast when the observed write rate is at
// hand.
func ReserveFloorBytes(vgTotalBytes int64) int64 {
	reserve := int64(DefaultReserveFloorGiB) << 30
	if raw := os.Getenv(ReserveFloorEnvVar); raw != "" {
		if gib, err := strconv.ParseFloat(raw, 64); err == nil && gib >= 0 {
			reserve = int64(math.Round(gib * float64(int64(1)<<30)))
		}
	}
	// A negative or unparsable percent keeps the floor; clamping above
	// 100 keeps a typo from reserving more than the group has.
	if raw := os.Getenv(ReservePctEnvVar); raw != "" && vgTotalBytes > 0 {
		if pct, err := strconv.ParseFloat(raw, 64); err == nil && pct > 0 {
			pct = math.Min(pct, 100)
			if pctBytes := int64(math.Round(float64(vgTotalBytes) * pct / 100)); pctBytes > reserve {
				reserve = pctBytes
			}
		}
	}
	return reserve
}

// ForecastWindow reports the forecast window KUBUSAN_FORECAST_WINDOW
// of issue #652 in time.ParseDuration syntax (e.g. "30m").  Unset,
// empty, zero, unparsable or negative values DISABLE the term - the
// shipped default: the window extrapolates a rejection from observed
// write pace, so unlike HostCmdTimeout a broken value must NOT fall
// back to an armed window; it fails open to off.  Read per call like
// the other knobs so tests can tune it with t.Setenv.
func ForecastWindow() time.Duration {
	raw := os.Getenv(ForecastWindowEnvVar)
	if raw == "" {
		return 0
	}
	window, err := time.ParseDuration(raw)
	if err != nil || window < 0 {
		return 0
	}
	return window
}

// ForecastReserveBytes is the rate term of the issue #652 reserve
// formula: observed_write_rate x forecast_window, i.e. the free space
// a volume group must keep so auto-extend can keep ahead of one full
// forecast window of writes at the pace the fleet is actually writing.
// Everything unknown fails OPEN to 0 - window off (default), rate
// absent/zero, or a nonsense rate (NaN/Inf) - because the term exists
// to see the #641 cliff earlier, never to block provisioning on
// missing data (a node restart resets the counters, a cluster that
// never wrote has no rate, an upgraded operand may not report one).
// Absurd products clamp to MaxInt64 instead of overflowing.
func ForecastReserveBytes(observedWriteRateBytesPerSec float64) int64 {
	return forecastBytes(observedWriteRateBytesPerSec, ForecastWindow())
}

// forecastBytes is the rate term for an already-resolved window.
func forecastBytes(observedWriteRateBytesPerSec float64, window time.Duration) int64 {
	if window <= 0 || observedWriteRateBytesPerSec <= 0 ||
		math.IsNaN(observedWriteRateBytesPerSec) || math.IsInf(observedWriteRateBytesPerSec, 0) {
		return 0
	}
	bytes := observedWriteRateBytesPerSec * window.Seconds()
	if bytes >= float64(math.MaxInt64) {
		return math.MaxInt64
	}
	return int64(math.Round(bytes))
}

// ReserveOverrides carries the issue #663 CR-declared capacity terms
// (the KubuSanStorage wizard's spec.tuning) into the reserve formula.
// A nil field means the CR declared nothing for that term and the
// environment knob (with its built-in default) keeps applying; a set
// field wins for this volume group even when it is SMALLER than the
// environment value - the wizard CR is the primary configuration path
// (docs/1 Tuning), and the admission is the one reader that runs in a
// workload the operand pass does not own (the CSI controller Deployment
// belongs to the installer, exactly like the operator Deployment), so
// it reads the CRs directly instead of waiting for injection.
type ReserveOverrides struct {
	// ReserveFloorGB is spec.tuning.reserveFloorGB (GiB).
	ReserveFloorGB *float64
	// ReservePct is spec.tuning.reservePct (0..100).
	ReservePct *float64
	// ForecastWindow is spec.tuning.forecastWindow.  A declared 0
	// DISABLES the rate term even with an armed
	// KUBUSAN_FORECAST_WINDOW: an explicit off is a decision, not an
	// absence (the same fail-open discipline, inverted by intent).
	ForecastWindow *time.Duration
}

// forecastWindowResolved is the window with one override applied: a
// declared window (including 0) replaces the env reading entirely.
func forecastWindowResolved(o ReserveOverrides) time.Duration {
	if o.ForecastWindow != nil {
		if w := *o.ForecastWindow; w > 0 {
			return w
		}
		return 0
	}
	return ForecastWindow()
}

// ReserveFloorBytesWithForecastOverrides is
// ReserveFloorBytesWithForecast with the CR's declared terms applied
// per field (CR > env > code default).  With no field declared it
// takes the plain env path unchanged.
func ReserveFloorBytesWithForecastOverrides(vgTotalBytes int64, observedWriteRateBytesPerSec float64, o ReserveOverrides) int64 {
	if o.ReserveFloorGB == nil && o.ReservePct == nil {
		reserve := ReserveFloorBytes(vgTotalBytes)
		if f := forecastBytes(observedWriteRateBytesPerSec, forecastWindowResolved(o)); f > reserve {
			return f
		}
		return reserve
	}

	reserve := int64(DefaultReserveFloorGiB) << 30
	switch {
	case o.ReserveFloorGB != nil:
		gib := *o.ReserveFloorGB
		if gib < 0 || math.IsNaN(gib) {
			// The CRD rejects these; belt-and-braces like the env
			// parser's "invalid keeps the default" - but a declared
			// 0 stays an explicit 0.
			gib = 0
		}
		reserve = int64(math.Round(gib * float64(int64(1)<<30)))
	default:
		if raw := os.Getenv(ReserveFloorEnvVar); raw != "" {
			if gib, err := strconv.ParseFloat(raw, 64); err == nil && gib >= 0 {
				reserve = int64(math.Round(gib * float64(int64(1)<<30)))
			}
		}
	}

	pct := 0.0
	switch {
	case o.ReservePct != nil:
		pct = math.Min(math.Max(*o.ReservePct, 0), 100)
	default:
		if raw := os.Getenv(ReservePctEnvVar); raw != "" {
			if p, err := strconv.ParseFloat(raw, 64); err == nil && p > 0 {
				pct = math.Min(p, 100)
			}
		}
	}
	if pct > 0 && vgTotalBytes > 0 {
		if pctBytes := int64(math.Round(float64(vgTotalBytes) * pct / 100)); pctBytes > reserve {
			reserve = pctBytes
		}
	}
	if f := forecastBytes(observedWriteRateBytesPerSec, forecastWindowResolved(o)); f > reserve {
		reserve = f
	}
	return reserve
}

// ReserveFloorBytesWithForecast is the full reserve of issue #641 as
// completed by #652: the static hybrid floor of ReserveFloorBytes and
// the rate term of ForecastReserveBytes, whichever is larger.  With
// the window off (default) or the rate unknown it equals
// ReserveFloorBytes exactly, so every cluster that has not opted in
// behaves exactly as before.
func ReserveFloorBytesWithForecast(vgTotalBytes int64, observedWriteRateBytesPerSec float64) int64 {
	return ReserveFloorBytesWithForecastOverrides(vgTotalBytes, observedWriteRateBytesPerSec, ReserveOverrides{})
}

func getNamespace() (string, error) {
	namespace, present := os.LookupEnv("WATCH_NAMESPACE")
	if present {
		return namespace, nil
	}

	data, err := os.ReadFile(serviceAccountNamespaceFile)
	if err != nil {
		return "", errors.Join(ErrCannotDetermineNamespace, err)
	}

	return string(data), nil
}

// DevLogsEnabled reports whether development-mode logging was explicitly
// requested via KUBUSAN_DEV_LOGS=true.  The shipped driver logs with zap
// production defaults - no stack traces on warnings, no DPanic panics;
// developers can get the old development behavior
// back through this env var or the --zap-devel flag, which takes
// precedence over the env default once passed.
func DevLogsEnabled() bool {
	return os.Getenv("KUBUSAN_DEV_LOGS") == "true"
}

// NbdTLSEnabled reports whether the NBD data path must use TLS-x509
// transport (issue #374, docs/13-nbd-tls.md).  Only the exact value
// "enabled" turns TLS on; anything else — including "disabled",
// typos, and unset — keeps the shipped plaintext behavior, so the
// gate can never fail open.  Read per call like HostCmdTimeout so
// tests can flip it with t.Setenv.
func NbdTLSEnabled() bool {
	return os.Getenv(NbdTLSEnvVar) == "enabled"
}
