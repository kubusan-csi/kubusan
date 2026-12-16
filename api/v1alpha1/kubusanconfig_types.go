// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// KubuSanConfig is the cluster's operator-configuration singleton
// (issue #442): the first-class, GUI-writable home for switches that
// are cluster-wide by nature and have no better CR to live on.  One
// well-known instance named "kubusan" is the contract - the operator
// reads exactly that name, and an absent CR means "every field at its
// default", so installing the operator changes nothing by itself.
//
// The environment variables these fields mirror stay working as the
// escape hatch for headless installs: an explicitly set variable on
// the operator process overrides the CR, and status.effectiveNBDTLS
// always reports what the operator ACTUALLY applied, so the GUI can
// show the override instead of silently contradicting the switch.
//
// Cluster-scoped on purpose (issue #442): TLS on the NBD data path is
// a property of the shared transport - one Secret, one
// qemu-storage-daemon argument set, every node - and a namespaced
// switch would suggest a per-namespace choice that cannot exist.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:categories=kubusan,scope=Cluster,shortName=kconfig;kconfigs
// +kubebuilder:printcolumn:name="NBD TLS",type=string,JSONPath=`.status.effectiveNBDTLS`,description='What the operator applied for TLS on the NBD data path (after any environment override)'
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`,description='Time since resource was created'
type KubuSanConfig struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   KubuSanConfigSpec   `json:"spec,omitempty"`
	Status KubuSanConfigStatus `json:"status,omitempty"`
}

// KubuSanConfigSingletonName is THE instance name the operator reads.
// A second cluster object is inert by this contract (status conditions
// of additional instances are never written, which is how a human
// discovers they edited the wrong object).
const KubuSanConfigSingletonName = "kubusan"

// NBDTLSx* are the accepted values of KubuSanConfigSpec.NBDTLS, spelled
// identically to the KUBUSAN_NBD_TLS environment values so the escape
// hatch and the CR cannot drift in vocabulary.
const (
	NBDTLSxEnabled  = "enabled"
	NBDTLSxDisabled = "disabled"
)

// KubuSanConfigSpec carries the switches.  Every field defaults to the
// pre-CR behavior, so "created but untouched" is a no-op.
type KubuSanConfigSpec struct {
	// NBDTLS gates TLS-x509 on the NBD data path (docs/13-nbd-tls.md):
	// "enabled" converges the operand toward the TLS transport - the
	// cluster key material Secret, the qemu-storage-daemon tls-creds
	// arguments and the node env that makes attaches speak TLS -
	// "disabled" re-converges toward plaintext.  The flip is disruptive
	// the way every operand rewrite is: the node workload restarts and
	// live exports ride the drain handshake.  A GUI writer must state
	// that to the human before writing (issue #442).
	// +optional
	// +kubebuilder:validation:Enum=enabled;disabled
	NBDTLS string `json:"nbdTLS,omitempty"`
}

// KubuSanConfigStatus is written by the operator's operand pass, on
// the leader only.
type KubuSanConfigStatus struct {
	// ObservedGeneration reports which spec generation this status
	// reflects; the GUI uses it to tell "accepted" from "not yet
	// picked up" (60 s operand pass, no watch).
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// EffectiveNBDTLS is the gate value the operand pass ACTUALLY
	// applied: "enabled" or "disabled", after the environment
	// override.  It is deliberately not the spec value echoed back -
	// an operator run with KUBUSAN_NBD_TLS set wins, and the human
	// editing the CR learns that from this field plus the
	// EnvOverride condition rather than from a silent no-op.
	// +optional
	EffectiveNBDTLS string `json:"effectiveNBDTLS,omitempty"`

	// Conditions follow the project contract (Available True/False +
	// Abnormal): today the only reported problem is the environment
	// override shadowing the spec (Reason EnvironmentOverride on
	// Available, Warning severity by message), which is informational
	// - the operator is healthy, the CR is just not in charge.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// KubuSanConfigList is a list of KubuSanConfig resources.
//
// +kubebuilder:object:root=true
type KubuSanConfigList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []KubuSanConfig `json:"items"`
}

func init() {
	SchemeBuilder.Register(&KubuSanConfig{}, &KubuSanConfigList{})
}
