// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Important: Run "make generate" to regenerate code after modifying this file
// NOTE: json tags are required.  Any new fields you add must have json tags for the fields to be serialized.

// Condition types of KubuSanStorageStatus, named here (the API
// package) because the node reconcilers read them as gates and the
// cluster reconciler writes them.
const (
	// StorageConditionCovered: every expected node reports fresh and
	// sees every declared device.
	StorageConditionCovered = "Covered"

	// StorageConditionConfigured: the volume group exists, is visible
	// on every reporting node, and its PV set matches spec.devices
	// exactly.
	StorageConditionConfigured = "Configured"

	// StorageConditionSetup: the state of the authorized onboarding
	// actions (pvcreate/vgcreate/vgextend) - see the status
	// conditions comment for the reasons.
	StorageConditionSetup = "Setup"

	// StorageConditionAbnormal: a human needs to look at something.
	StorageConditionAbnormal = "Abnormal"

	// StorageConditionHostIDMismatch: the sanlock daemon live on one
	// of the nodes disagrees with the host_id reserved for that node
	// (issue #351 - lvmlocal.conf was rewritten while the daemon kept
	// renewing leases under the old id, splitting lease ownership on
	// the shared VG).  Unlike the conditions above this one is
	// written by the NODE's HostProvisioner (server-side apply, field
	// owner "kubusan-host-provisioner/<node>"), because only the node
	// can ask its own daemon; the cluster controller neither writes
	// nor clears it.  True while the disagreement stands; the
	// provisioner flips it to False (reason DaemonHostIDAgrees) once
	// its daemon agrees again - removal is impossible once the cluster
	// controller's preservation loop co-owns the entry.
	StorageConditionHostIDMismatch = "HostIDMismatch"

	// StorageConditionUninstallBlockedVolumesInUse: the KubuSanStorage
	// CR is deleting (uninstall) while Volume CRs of its volume group
	// still report attachments or pending attaches, or ThinPoolLv CRs
	// of it are still active on a node (issue #347).  The cluster
	// controller holds the CR in Terminating on its guard finalizer
	// and keeps this condition True until every attachment is gone -
	// the message names the blocking objects, their nodes, and points
	// at step 1 of the docs/5-operator.md "Uninstall" sequence.  The
	// guard protects the documented uninstall path (deleting the CR);
	// deleting the CRD itself still bypasses every finalizer, as the
	// docs' gotchas section spells out.
	StorageConditionUninstallBlockedVolumesInUse = "UninstallBlockedVolumesInUse"
)

// KubuSanStorageSpec defines the desired storage onboarding state: one
// shared LVM volume group and the block devices it should span, plus
// runtime tuning overrides for the node workloads (issue #131).
//
// Onboarding is deliberately opt-in.  Creating the CR is safe: the
// controllers discover devices and report coverage, and nothing on a
// host changes until spec.enableSetup is true.  Setup is destructive to
// the listed devices' label areas (pvcreate), so a device that carries
// detectable content needs its own confirmation (StorageDevice).
type KubuSanStorageSpec struct {
	// Name of the shared volume group to manage.  Must match the
	// lvmVolumeGroup parameter of the StorageClasses that will use it
	// (docs/1 Step 3).
	//
	// The length limit is below lvm2's own VG-name limit on purpose:
	// lvmlockd derives the lockspace name "lvm_<vgname>" and rejects
	// names beyond its fixed 64-byte field, and with sanlock the name
	// is shortened again to SANLK_NAME_LEN (48 bytes) with silent
	// truncation rather than an error (docs/1 Step 2).
	// + Should be set from creation and never updated.
	// +kubebuilder:validation:XValidation:rule=oldSelf==self
	// + This pattern is only barely more permissive than lvm VG naming rules, other than a shorter length.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=40
	// +kubebuilder:validation:Pattern="^[a-zA-Z0-9_][-a-zA-Z0-9+_.]*$"
	// +required
	VgName string `json:"vgName"`

	// LVM metadata area size per device in MiB (vgcreate
	// --metadatasize).  Defaults to 64 MiB, the docs/1 Runbook value.
	// + Should be set from creation and never updated: changing the
	// + metadata size of an existing VG is a separate pvchange/vgextend
	// + decision per device.
	// +kubebuilder:validation:XValidation:rule=oldSelf==self
	// +kubebuilder:default=64
	// +kubebuilder:validation:Minimum=8
	// +kubebuilder:validation:Maximum=4096
	// +optional
	MetadataSize int32 `json:"metadataSize,omitempty"`

	// The shared block devices (LUNs) this volume group should span,
	// identified by the storage device id the discovery reports
	// (status.nodes[].deviceWWIDs: the WWID part of a stable
	// /dev/disk/by-id name, or the full by-id name).
	//
	// The list is grow-only: entries may be added (the VG then grows
	// via vgextend once setup is enabled and coverage agrees), but an
	// entry can never be removed - shrinking a shared VG is out of
	// scope (issue #131) and removing an entry would silently stop
	// watching a PV that still holds data.
	//
	// MaxItems is deliberately modest: the grow-only CEL is O(n²) in
	// the API server's rule-cost model, and 32 shared LUNs per volume
	// group stay inside the cost budget while far exceeding realistic
	// SAN setups.
	//
	// An EMPTY list is deliberately allowed (docs/1 step 1 of the
	// wizard: apply the CR first and read status.candidateWWIDs to
	// learn what to declare).  MinItems=1 rejected exactly that
	// documented entry point - found in the live E2E on ocp4bm.
	// +kubebuilder:validation:XValidation:rule="oldSelf.all(e, self.exists(d, d.wwid == e.wwid))"
	// +kubebuilder:validation:MaxItems=32
	// +listType=map
	// +listMapKey=wwid
	// +required
	Devices []StorageDevice `json:"devices"`

	// Authorizes the destructive onboarding actions this CR describes:
	// pvcreate/vgcreate for a not-yet-existing volume group, and
	// pvcreate/vgextend for listed devices that are not part of it
	// yet.  False (the default) keeps the controllers strictly
	// read-only: discovery and coverage reporting only.
	//
	// Turning this on is the single explicit opt-in the onboarding
	// needs (issue #131 design point 4); all actions stay idempotent,
	// and a device with detectable content additionally needs
	// StorageDevice.allowExistingContent.
	// +optional
	EnableSetup bool `json:"enableSetup,omitempty"`

	// Runtime tuning overrides for the node workloads.  These replace
	// the KUBUSAN_* environment-variable knobs as the primary
	// configuration path; the variables keep working as a fallback, an
	// unset field never injects an environment override (issue #131).
	// +optional
	Tuning *StorageTuning `json:"tuning,omitempty"`
}

// StorageDevice is one shared block device declared as part of the
// volume group.
type StorageDevice struct {
	// Storage device id as reported by discovery.  A WWID
	// ("36001405...") identifies the LUN across all nodes; the
	// controllers only consider a device provisionable when the same
	// id is visible on every node that must see it.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern="^[0-9A-Za-z][0-9A-Za-z._:-]*$"
	// +required
	WWID string `json:"wwid"`

	// Confirms that this device may be onboarded even though the
	// probe detects existing content on it (partition table,
	// filesystem, LVM PV or other metadata).  pvcreate wipes the
	// label area; without this flag such a device blocks setup with a
	// condition naming it.  Devices that look completely empty are
	// onboarded without this flag.
	// +optional
	AllowExistingContent bool `json:"allowExistingContent,omitempty"`
}

// StorageTuning overrides the runtime knobs the node workloads read
// from their environment.  Every field maps 1:1 to one environment
// variable that keeps working as the fallback: the operator injects
// the CR value into the operand workloads, which beats any value set
// directly on the workloads.  Removing a field re-converges the
// workloads to their built-in defaults on the next reconcile pass.
//
// Every field description names its built-in default (issue #509):
// the defaults come from the Go code (autoextend.Default* and
// config.DefaultHostCmdTimeout), and both forms — the generic CRD
// form and the setup wizard's Advanced (tuning) section — surface
// this description, so the doc comment is their single source of
// truth.  Keep the stated default in sync with the constants.
type StorageTuning struct {
	// Turn off the node thin-pool autoextend watcher
	// (KUBUSAN_AUTOEXTEND_DISABLED).  Defaults to false: the watcher
	// runs.
	// +optional
	AutoextendDisabled bool `json:"autoextendDisabled,omitempty"`

	// How often the autoextend watcher evaluates pool usage
	// (KUBUSAN_AUTOEXTEND_INTERVAL, e.g. "2m").  Defaults to 30s.
	// +optional
	AutoextendInterval *metav1.Duration `json:"autoextendInterval,omitempty"`

	// Pool usage percentage at which autoextend fires
	// (KUBUSAN_AUTOEXTEND_THRESHOLD, e.g. 95).  Integer on the CR
	// surface; the KUBUSAN_AUTOEXTEND_THRESHOLD fallback accepts
	// fractions.  Defaults to 95.
	// +optional
	// +kubebuilder:validation:XValidation:rule="self >= 1 && self <= 100"
	AutoextendThreshold *int32 `json:"autoextendThreshold,omitempty"`

	// By how much (percentage of the pool's current virtual size)
	// autoextend grows the pool (KUBUSAN_AUTOEXTEND_PERCENT, e.g. 20).
	// Defaults to 20.
	// +optional
	// +kubebuilder:validation:XValidation:rule="self >= 1 && self <= 100"
	AutoextendPercent *int32 `json:"autoextendPercent,omitempty"`

	// Upper bound for one host command execution
	// (KUBUSAN_HOST_CMD_TIMEOUT, e.g. "90s").  Defaults to 300s.
	// +optional
	HostCmdTimeout *metav1.Duration `json:"hostCmdTimeout,omitempty"`

	// Absolute floor of the CreateVolume capacity admission
	// (issue #641): a new volume is refused when it would leave the
	// volume group below this free space, so thin-pool auto-extend
	// keeps room to run.  0 reserves nothing (grants still must fit).
	// Defaults to 10.  Integer GiB on the CR surface (floats are
	// discouraged in CRDs).  The admission reads this field straight
	// from the KubuSanStorage whose volume group it is (issue #663);
	// installs without wizard CRs keep the KUBUSAN_RESERVE_FLOOR_GB
	// environment variable as the fallback, which accepts fractions.
	// +optional
	// +kubebuilder:validation:XValidation:rule="self >= 0 && self <= 1048576"
	ReserveFloorGB *int32 `json:"reserveFloorGB,omitempty"`

	// Percent term of the same admission floor (issue #641): percent
	// of the volume group's size; the larger of the absolute floor and
	// this percent wins.  Unset (the default) disables the percent
	// term.  Integer percent on the CR surface; read from the CR like
	// reserveFloorGB, with the KUBUSAN_RESERVE_PCT environment variable
	// as the env-install fallback (fractions allowed there).
	// +optional
	// +kubebuilder:validation:XValidation:rule="self >= 0 && self <= 100"
	ReservePct *int32 `json:"reservePct,omitempty"`

	// Rate term of the same reserve and of thin-pool auto-extend
	// (issue #652): the admission additionally keeps
	// observed-write-rate x window free, and a thin pool whose
	// projected time-to-threshold falls inside the window is extended
	// early (the 95% threshold stays the always-on backstop).  Unset
	// or 0 (the shipped default) disables the forecast term entirely;
	// 30m is the recommendation from the fire-demo measurements.  The
	// admission reads the declared window from the CR (a declared 0
	// disarms even an armed KUBUSAN_FORECAST_WINDOW); the node
	// auto-extend receives it as the KUBUSAN_FORECAST_WINDOW
	// environment variable injected by the operator (issue #663).
	// +optional
	ForecastWindow *metav1.Duration `json:"forecastWindow,omitempty"`
}

// KubuSanStorageStatus reports what the controllers observed; it is
// written by the system, never by users.
type KubuSanStorageStatus struct {
	// The generation of the spec used to produce this status.  Useful
	// as a witness when waiting for status to change.
	//
	// omitempty is load-bearing: the per-node probe server-side-applies
	// its status.nodes entry through this struct, and without it the
	// zero value would serialize into the apply configuration - the
	// node manager would claim (and zero) a field owned by the cluster
	// manager, and the monotonicity rule below rejected every such
	// apply once the cluster manager had written a real generation
	// (found in the live E2E on ocp4bm: status.nodes stayed empty
	// forever).  The field must also NOT be schema-required: the
	// per-node apply is a partial object and the API server enforces
	// required fields of it too (envtest caught that) - optional in
	// the schema, de-facto always set by the cluster manager.
	// +kubebuilder:validation:XValidation:rule=self>=oldSelf
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions
	// Covered: every reporting node sees every declared device (and
	//   the message names the nodes that do not, when it is False).
	// Configured: the volume group exists and its PV set matches
	//   spec.devices exactly.
	// Setup: the authorized onboarding actions (pvcreate/vgcreate/
	//   vgextend) - Running while they are due, BlockedCoverage or
	//   BlockedContent while a gate refuses them (named),
	//   NotAuthorized while enableSetup is false, NoDevicesDeclared
	//   while spec.devices is empty, Completed when Configured holds.
	// Abnormal: something needs an administrator: a device with
	//   detected content awaiting allowExistingContent, a refused or
	//   failed mutation, a stale probe.
	// HostIDMismatch: written by the NODE, not by the cluster
	//   controller (see StorageConditionHostIDMismatch): the node's
	//   live sanlock daemon still holds a different host_id than the
	//   one reserved in the host-id ConfigMap; the message names the
	//   node and both ids.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// Per-node discovery reports, one entry per node that runs the
	// operator's node workload.  Each node-controller-manager writes
	// only its own entry.
	// +optional
	// +listType=map
	// +listMapKey=name
	Nodes []NodeStorageState `json:"nodes,omitempty"`

	// Last observed facts about the managed volume group itself;
	// absent until some node reports seeing it.
	// +optional
	Vg *VolumeGroupState `json:"vg,omitempty"`

	// Storage device ids (the spec.devices.wwid domain) that EVERY
	// expected node currently reports visible - the safe candidates
	// for adding to spec.devices.  Computed by the
	// cluster-controller-manager; a device absent from this list is
	// not visible on at least one node (or a node has not reported
	// recently, see the Covered condition).
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=32
	CandidateWWIDs []string `json:"candidateWWIDs,omitempty"`

	// Fleet-wide device inventory: one entry per storage device id
	// that any fresh node report knows about, naming the volume
	// group its PV belongs to (empty while no reporting node sees a
	// PV on it) and which nodes see it as a PV (issue #270 - "which
	// LUN is already in which pool, also before spec.devices
	// declares it").  Computed by the cluster-controller-manager as
	// the union over fresh reports; like candidateWWIDs it only
	// reflects nodes that reported recently.  Bounded well below the
	// per-node raw-id lists because one entry covers the whole
	// fleet, not one node's view.
	// +optional
	// +listType=map
	// +listMapKey=wwid
	// +kubebuilder:validation:MaxItems=128
	Devices []DevicePoolEntry `json:"devices,omitempty"`
}

// DevicePoolEntry is the cluster-aggregated view of one storage
// device: its owning volume group and which nodes see its PV.
type DevicePoolEntry struct {
	// Storage device id (the spec.devices.wwid domain).
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern="^[0-9A-Za-z][0-9A-Za-z._:-]*$"
	// +required
	WWID string `json:"wwid"`

	// Volume group the device's PV belongs to as reported by the
	// nodes that see a PV on it; empty while no fresh report sees
	// a PV on this device (raw LUN or unlabelled).  Foreign VGs are
	// named just like the managed one - that is the point.
	// +optional
	// +kubebuilder:validation:MaxLength=40
	// +kubebuilder:validation:Pattern="^[a-zA-Z0-9_][-a-zA-Z0-9+_.]*$"
	VgName string `json:"vgName,omitempty"`

	// Names of the nodes whose fresh reports see a PV on this
	// device.  A shared LUN should show every node using it;
	// nodes that see only the raw device are not listed (they say
	// nothing about the PV's VG).
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=256
	PvOnNodes []string `json:"pvOnNodes,omitempty"`
}

// NodeStorageState is one node's read-only view of the storage the CR
// manages.
type NodeStorageState struct {
	// Name of the Kubernetes node this report belongs to.
	// +required
	Name string `json:"name"`

	// When this report was produced; an old observedAt with a live
	// node indicates a failing probe (Abnormal names it).
	// +required
	ObservedAt metav1.Time `json:"observedAt"`

	// Storage device ids (the spec.devices.wwid domain) visible on
	// this node right now.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=4096
	DeviceWWIDs []string `json:"deviceWWIDs,omitempty"`

	// Storage device ids (the spec.devices.wwid domain) that carry
	// detectable content on this node: a filesystem, a partition
	// table, or an LVM PV label.  Setup refuses such a device unless
	// its spec entry sets allowExistingContent (issue #131 design
	// point 4); devices that are already PVs of the managed VG are
	// content-free in this sense.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=4096
	DevicesWithContent []string `json:"devicesWithContent,omitempty"`

	// Whether this node can see and activate the volume group named
	// in the spec.
	// +required
	VgVisible bool `json:"vgVisible"`

	// Storage device ids of the devices whose PVs make up the volume
	// group, as this node sees it (empty while VgVisible is false).
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=32
	PVWWIDs []string `json:"pvWWIDs,omitempty"`

	// Every PV this node sees, as device id and owning volume
	// group - including foreign VGs and devices the spec does not
	// declare (issue #270).  The cluster distills status.devices
	// from these.  Devices without an LVM device id cannot be
	// matched across nodes and are left out.
	// +optional
	// +listType=map
	// +listMapKey=wwid
	// +kubebuilder:validation:MaxItems=256
	DeviceVGs []DeviceVG `json:"deviceVGs,omitempty"`

	// Total/free size of the volume group in bytes as this node sees
	// it, 0 while VgVisible is false.  The VG lives on the shared
	// disks, so reporting nodes agree; each node reports its own
	// view.
	// +optional
	VgSizeBytes int64 `json:"vgSizeBytes,omitempty"`

	// +optional
	VgFreeBytes int64 `json:"vgFreeBytes,omitempty"`

	// Write rate observed BY THIS NODE's kernel on the block devices
	// carrying the volume group's PVs (bytes/s, sliding average over
	// the node's rate window, quantized to whole MiB/s against status
	// churn; issue #652).  A shared VG's write counters are per-kernel:
	// a node only ever sees the writes it issues itself (remote writes
	// land on the export host's counters), so the cluster SUMS the
	// fresh entries for the fleet rate - and a node that restarted
	// (counter reset) or has not sampled long enough simply reports 0
	// until its own window fills: the rate term fails open, never a
	// blockade on missing data.
	// +optional
	VgWriteRateBytesPerSec int64 `json:"vgWriteRateBytesPerSec,omitempty"`

	// Last probe failure (empty means the probe succeeded).  A node
	// that cannot report at all never appears in status.nodes - the
	// Covered condition counts those too.
	// +optional
	// +kubebuilder:validation:MaxLength=1024
	Error string `json:"error,omitempty"`

	// Last setup/grow action failure this node executed as the wizard
	// executor (empty when no attempt failed or none was made).  The
	// Setup condition quotes it; the next successful attempt or pass
	// without a failure clears it.
	// +optional
	// +kubebuilder:validation:MaxLength=1024
	SetupError string `json:"setupError,omitempty"`
}

// DeviceVG is one node's pairing of a storage device id with the
// volume group its PV belongs to, from a scan that ignores the
// devices files (issue #270).  It rides the per-node partial SSA
// apply, so both fields follow the #258 discipline: only Name,
// ObservedAt and VgVisible stay required on this path.
type DeviceVG struct {
	// Storage device id (the spec.devices.wwid domain).
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern="^[0-9A-Za-z][0-9A-Za-z._:-]*$"
	// +required
	WWID string `json:"wwid"`

	// Owning volume group as this node's unscoped scan reports it;
	// empty for an orphan PV whose VG cannot be resolved (lvm
	// answers "[unknown]" there).
	// +optional
	// +kubebuilder:validation:MaxLength=40
	// +kubebuilder:validation:Pattern="^[a-zA-Z0-9_][-a-zA-Z0-9+_.]*$"
	VgName string `json:"vgName,omitempty"`
}

// VolumeGroupState aggregates what the cluster knows about the managed
// volume group.
type VolumeGroupState struct { // Whether the volume group exists (seen on at least one node).
	// +required
	Exists bool `json:"exists"`

	// Storage device ids of the devices whose PVs make up the volume
	// group.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=1024
	PvWWIDs []string `json:"pvWWIDs,omitempty"`

	// Total size of the volume group in bytes, 0 while absent.
	// +required
	SizeBytes int64 `json:"sizeBytes"`

	// Free (allocatable) space in the volume group in bytes.
	// +optional
	FreeBytes int64 `json:"freeBytes,omitempty"`

	// Percent of the volume group's extents in use, derived from
	// sizeBytes-freeBytes (rounded down, clamped to 0..100; free and
	// size are both maxed over reporting nodes, so a briefly
	// disagreeing fleet could otherwise compute a negative or
	// over-hundred value).  A pointer so a completely FREE group
	// serializes 0 - value+omitempty would drop the zero and the
	// printer column would read <none> exactly where "0%" is the
	// answer.  Absent while the VG is.
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	UsedPercent *int64 `json:"usedPercent,omitempty"`

	// WriteRateBytesPerSec is the fleet write rate onto the volume
	// group's PV devices: the SUM over the fresh per-node reports
	// (node-side diskstats observations, issue #652).  Summing is
	// honest here because a kernel only counts the I/O it issues
	// itself - writes a node sends over NBD show up on the export
	// host, not twice; silent or restarted nodes contribute 0, so the
	// rate can only be under-estimated, which keeps the #652 rate
	// term of the reserve fail-open like the rest of this status.
	// +optional
	// +kubebuilder:validation:Minimum=0
	WriteRateBytesPerSec int64 `json:"writeRateBytesPerSec,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:categories=kubusan,shortName=kstorages
// +kubebuilder:printcolumn:name="VG",type=string,JSONPath=`.spec.vgName`,description='Shared volume group name'
// +kubebuilder:printcolumn:name="Configured",type=date,JSONPath=`.status.conditions[?(@.type=="Configured")].lastTransitionTime`,description='Time since the volume group last matched the spec'
// +kubebuilder:printcolumn:name="Covered",type=string,JSONPath=`.status.conditions[?(@.type=="Covered")].status`,description='Whether every node sees every declared device'
// +kubebuilder:printcolumn:name="SIZE",type=integer,JSONPath=`.status.vg.sizeBytes`,description='Volume group size in bytes (issue #273)'
// +kubebuilder:printcolumn:name="FREE",type=integer,JSONPath=`.status.vg.freeBytes`,description='Free extents in bytes'
// +kubebuilder:printcolumn:name="USED%",type=integer,JSONPath=`.status.vg.usedPercent`,description='Percent of extents in use'
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`,description='Time since resource was created'
// +kubebuilder:selectablefield:JSONPath=`.spec.vgName`

// KubuSanStorage manages the onboarding of the shared volume group the
// driver provisions from: discovery of shared block devices across
// nodes, coverage checks, opt-in creation and growth of the volume
// group, and runtime tuning of the node workloads (issue #131).
type KubuSanStorage struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   KubuSanStorageSpec   `json:"spec,omitempty"`
	Status KubuSanStorageStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// KubuSanStorageList contains a list of KubuSanStorage
type KubuSanStorageList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []KubuSanStorage `json:"items"`
}

func init() {
	SchemeBuilder.Register(&KubuSanStorage{}, &KubuSanStorageList{})
}
