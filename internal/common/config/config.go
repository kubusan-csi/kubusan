// SPDX-License-Identifier: Apache-2.0

package config

import (
	"errors"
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
	Version         = "v0.17.0-beta"
	AppNameLabel    = "app.kubernetes.io/name"
	AppVersionLabel = "app.kubernetes.io/version"

	CsiSocketPath = "/run/csi/socket"

	// HostCmdTimeoutEnvVar overrides DefaultHostCmdTimeout, in whole
	// seconds.  "0" disables the default host-command timeout entirely
	// (everything becomes unbounded, the pre-K12 behavior); an unparsable
	// or negative value falls back to the default.  Read per call through
	// HostCmdTimeout so tests can tune it with t.Setenv.
	HostCmdTimeoutEnvVar = "KUBUSAN_HOST_CMD_TIMEOUT"

	// DefaultHostCmdTimeout bounds every host/container command run
	// through internal/common/commands (issue K12: one hung `lvs` wedged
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
)

var (
	Domain              = v1alpha1.Group
	Finalizer           = Domain + "/finalizer"
	CloneSourceLabel    = Domain + "/cloneSourcePool"
	PopulationNodeLabel = Domain + "/populationNode"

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

	// PvObservedAnnotation records, on a Volume CR that the abandoned-CR
	// sweep (issue #39) once saw a PersistentVolume for, the RFC3339 time of
	// that observation.  Deleting the PV object is the documented way to keep
	// a Retain-policy volume for later reuse, and afterwards the CR looks
	// exactly like an abandoned provisioning (no PV, no PVC); the annotation
	// is the evidence that the volume was real and makes it off-limits for
	// reclamation.  It is written by the sweep in
	// internal/manager/cluster/volume_gc.go and never removed.
	PvObservedAnnotation = Domain + "/pv-observed"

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
// production defaults - no stack traces on warnings, no DPanic panics
// (round-2 review D5a); developers can get the old development behavior
// back through this env var or the --zap-devel flag, which takes
// precedence over the env default once passed.
func DevLogsEnabled() bool {
	return os.Getenv("KUBUSAN_DEV_LOGS") == "true"
}
