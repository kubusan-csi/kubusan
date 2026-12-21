// SPDX-License-Identifier: Apache-2.0

package operands

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"os"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
)

// NBD transport TLS (issue #374, decision record docs/13-nbd-tls.md).
//
// The gate is KUBUSAN_NBD_TLS, read on the OPERATOR process itself
// (config.NbdTLSEnabled).  When it is disabled — the shipped default —
// this file contributes nothing at all: no Secret, no volumes, no
// qemu arguments, so the operands stay byte-identical to every release
// before it.  The decision record left the wiring open ("args
// conditional on a mount-time flag script or two container arg sets");
// this is the third, simplest honest option, mirroring how
// applyStorageTuning already conditions the node workload: when the
// gate is enabled the operand pass (1) generates the cluster key
// material as the Secret kubusan-nbd-tls, and (2) mutates the desired
// node DaemonSet toward the TLS form — the qemu-storage-daemon command
// gains the tls-creds-x509/authz-list objects and the tls-creds/
// tls-authz properties on --nbd-server, both containers gain the read-
// only Secret mounts, and the manager container gains
// KUBUSAN_NBD_TLS=enabled so its attach flow (internal/common/
// commands.NBDClientConnect) speaks TLS too.  Disabling the gate again
// re-converges toward the static embedded manifest — the reconciler's
// full-object Update removes everything this file injected.
//
// Consequences of that wiring, stated honestly:
//
//   - Only operator installs get the flip.  A kustomize install owns
//     its own DaemonSets (the operand reconciler never rewrites objects
//     without the kubusan.io/managed marker); enabling TLS there means
//     editing deploy/kubernetes/manager/node.yaml by hand — the
//     injection function documents the exact arguments to paste.
//   - Flipping the gate rewrites the node pod template, which restarts
//     qemu-storage-daemon and therefore drops every live export.  The
//     cutover rides the existing drain handshake exactly like a version
//     upgrade does (docs/13-nbd-tls.md, implementation item 4); the
//     operand reports the flip as the rollout-evidence conditions on
//     the KubuSanConfig singleton (issue #555) — status.effectiveNBDTLS
//     only says Enabled while the DaemonSet controller proves the
//     current template rolled out.
//   - Key rotation is deliberately recreate-if-missing today: the
//     reconciler never updates an existing Secret.  The runbook is
//     "delete the Secret; the next pass regenerates it"; leaf
//     expiry fails as a clean handshake/refusal, never as silent
//     plaintext (TLS is mandatory once tls-creds is set).  An
//     expiry-driven automatic rotation is deferred, tracked on #374.
//
// Key material never leaves this file and the Secret: no value is
// logged, put on an event, or copied into any CR.

const (
	// qemu object ids referenced by --nbd-server and the credentials.
	nbdTLSCredsID = "nbdtls"
	nbdTLSAuthzID = "nbdauthz"

	// nbdTLSCredsVolumeName/nbdTLSClientVolumeName are the pod volumes
	// projected from the Secret; the paths match the directory halves
	// of the config constants so the injection and the client/server
	// code cannot drift apart.
	nbdTLSServerVolumeName = "kubusan-nbd-tls-server"
	nbdTLSClientVolumeName = "kubusan-nbd-tls-client"

	qemuStorageDaemonContainerName = "qemu-storage-daemon"

	// Secret data keys.  Stable API: the volume projections below
	// select them by name.
	nbdTLSCACertKey     = "ca.crt"
	nbdTLSCAKeyKey      = "ca.key"
	nbdTLSServerCertKey = "server.crt"
	nbdTLSServerKeyKey  = "server.key"
	nbdTLSClientCertKey = "client.crt"
	nbdTLSClientKeyKey  = "client.key"

	// keyName is the JSON key for object names in the unstructured pod
	// spec (the package's string-occurrence lint asks for a constant;
	// the tuning.go helper predates it with literals).
	keyName = "name"

	// Validity: the CA is long-lived (the cluster identity root); the
	// leaves are ordinary one-year certificates — see the rotation note
	// above for what happens when they expire.
	nbdTLSCAValidFor    = 3650 * 24 * time.Hour
	nbdTLSLeafValidFor  = 365 * 24 * time.Hour
	nbdTLSCertClockSkew = time.Hour
	nbdTLSCACommonName  = "kubusan-nbd-ca"
	nbdTLSOrganization  = "kubusan"

	// PEM block types for the generated material (goconst discipline).
	pemTypeCertificate = "CERTIFICATE"
	pemTypePrivateKey  = "PRIVATE KEY"
)

// generateNbdTLSMaterials builds the cluster NBD TLS key pair set with
// Go's crypto/x509 (docs/13 open unknown 4 resolved that way: no new
// binary in the image, rotation stays a reconcile):
//
//   - CA: self-signed P-256, cert-signing only.
//   - server: signed by the CA, DNS SAN config.NbdTLSServerName.  The
//     SAN is NOT an IP SAN: NBDExport.Status.URI carries the server pod
//     IP (StartExport builds it from config.PodIP), which the operand
//     reconciler cannot know and which changes with every pod instance;
//     the client therefore verifies the static DNS name against this
//     dedicated CA (commands.NBDClientConnect passes -H).  The binding
//     is unchanged: only a key the cluster CA signed can finish the
//     handshake.  (Open unknown 1 decision.)
//   - client: signed by the CA, subject CN=config.NbdTLSClientCommonName
//     — the exact DN the server's default-deny authz-list allows.  The
//     DN must stay a single attribute — no Organization, nothing else:
//     qemu's authz-list compares the FULL peer DN verbatim (authz/list.c
//     g_str_equal), and its keyval parser separates rule properties on
//     commas so a multi-RDN match string cannot even be written.  A
//     client certificate with e.g. an Organization RDN therefore gets
//     denied by the default policy on every attach (issue #428, lab-
//     proven: "TLS x509 authz check for O=kubusan,CN=kubusan-node is
//     denied").  ensureNbdTLSSecret below re-rotates such legacy pairs.
func generateNbdTLSMaterials() (map[string][]byte, error) {
	now := time.Now().Add(-nbdTLSCertClockSkew)

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generating the NBD TLS CA key: %w", err)
	}
	caSerial, err := newSerial()
	if err != nil {
		return nil, err
	}
	caTmpl := &x509.Certificate{
		SerialNumber: caSerial,
		Subject: pkix.Name{
			CommonName:   nbdTLSCACommonName,
			Organization: []string{nbdTLSOrganization},
		},
		NotBefore:             now,
		NotAfter:              now.Add(nbdTLSCAValidFor),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		return nil, fmt.Errorf("self-signing the NBD TLS CA: %w", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		return nil, fmt.Errorf("parsing back the generated NBD TLS CA: %w", err)
	}

	// The server certificate may carry the Organization: the authz-list
	// only ever inspects the identity of the presenting CLIENT, so the
	// single-attribute constraint (see above) applies to the client
	// leaf alone.
	serverKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generating the NBD TLS server key: %w", err)
	}
	serverSerial, err := newSerial()
	if err != nil {
		return nil, err
	}
	serverTmpl := &x509.Certificate{
		SerialNumber: serverSerial,
		Subject:      pkix.Name{CommonName: config.NbdTLSServerName, Organization: []string{nbdTLSOrganization}},
		DNSNames:     []string{config.NbdTLSServerName},
		NotBefore:    now,
		NotAfter:     now.Add(nbdTLSLeafValidFor),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	serverDER, err := x509.CreateCertificate(rand.Reader, serverTmpl, caCert, &serverKey.PublicKey, caKey)
	if err != nil {
		return nil, fmt.Errorf("signing the NBD TLS server certificate: %w", err)
	}
	serverKeyPEM, err := x509.MarshalPKCS8PrivateKey(serverKey)
	if err != nil {
		return nil, fmt.Errorf("marshalling the NBD TLS server key: %w", err)
	}
	clientCert, clientKey, err := signNbdTLSClientLeaf(caCert, caKey, now)
	if err != nil {
		return nil, err
	}

	return map[string][]byte{
		nbdTLSCACertKey:     pem.EncodeToMemory(&pem.Block{Type: pemTypeCertificate, Bytes: caDER}),
		nbdTLSCAKeyKey:      encodePKCS8(caKey),
		nbdTLSServerCertKey: pem.EncodeToMemory(&pem.Block{Type: pemTypeCertificate, Bytes: serverDER}),
		nbdTLSServerKeyKey:  pem.EncodeToMemory(&pem.Block{Type: pemTypePrivateKey, Bytes: serverKeyPEM}),
		nbdTLSClientCertKey: clientCert,
		nbdTLSClientKeyKey:  clientKey,
	}, nil
}

// signNbdTLSClientLeaf mints the NBD TLS client key pair signed by the
// given CA.  The subject is exactly one attribute (CN) — see the
// generateNbdTLSMaterials doc comment for why anything more breaks the
// qemu authz-list match (issue #428): qemu compares the FULL peer DN
// verbatim (authz/list.c g_str_equal), so the presented identity must
// be byte-for-byte the rule's match string "CN=<CommonName>".  Shared
// by first-time generation and the legacy self-heal in
// ensureNbdTLSSecret.
func signNbdTLSClientLeaf(caCert *x509.Certificate, caKey *ecdsa.PrivateKey, now time.Time) ([]byte, []byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("generating the NBD TLS client key: %w", err)
	}
	serial, err := newSerial()
	if err != nil {
		return nil, nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: config.NbdTLSClientCommonName},
		NotBefore:    now,
		NotAfter:     now.Add(nbdTLSLeafValidFor),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &key.PublicKey, caKey)
	if err != nil {
		return nil, nil, fmt.Errorf("signing the NBD TLS client certificate: %w", err)
	}
	keyPEM, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, nil, fmt.Errorf("marshalling the NBD TLS client key: %w", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: pemTypeCertificate, Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: pemTypePrivateKey, Bytes: keyPEM}), nil
}

// clientNeedsRerotate reports whether a stored NBD TLS client
// certificate would be denied by the server's authz-list.  The allow
// rule matches the single-attribute DN verbatim (issue #428), so any
// subject beyond "CN=<config.NbdTLSClientCommonName>" — in particular
// the v0.23.0 material that also carried the Organization RDN, which
// qemu presents as "O=kubusan,CN=kubusan-node" — falls into the
// default-deny policy on every attach.  Material that cannot be
// parsed stays untouched: that Secret is someone else's to police
// (the never-overwrite contract above).
func clientNeedsRerotate(data map[string][]byte) bool {
	block, _ := pem.Decode(data[nbdTLSClientCertKey])
	if block == nil {
		return false
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return false
	}
	sub := cert.Subject
	if sub.CommonName != config.NbdTLSClientCommonName {
		return true
	}
	return len(sub.Organization)+len(sub.OrganizationalUnit)+len(sub.Country)+
		len(sub.Locality)+len(sub.Province)+len(sub.StreetAddress)+len(sub.PostalCode) > 0
}

// rehomeLegacyClient re-signs a stored client key pair that carries a
// legacy (multi-attribute) subject under the EXISTING CA, so the CA
// and server halves of the Secret — which q-s-d loaded at startup —
// stay untouched and no workload rollout is required: the node
// managers re-read their client files on every attach (commands.
// NBDClientConnect) and the server re-runs the authz check per
// connection against the unchanged CA.
func (r *Reconciler) rehomeLegacyClient(ctx context.Context, existing *corev1.Secret) error {
	if !clientNeedsRerotate(existing.Data) {
		return nil
	}
	logger := log.FromContext(ctx).WithName("operand-reconciler").WithValues(
		"secret", config.NbdTLSSecretName)

	caBlock, _ := pem.Decode(existing.Data[nbdTLSCACertKey])
	caKeyBlock, _ := pem.Decode(existing.Data[nbdTLSCAKeyKey])
	if caBlock == nil || caKeyBlock == nil {
		// Not material this function could sign with; keep serving the
		// previous state and stay loud (same contract as the creation
		// path suppressing its pass).
		return errors.New("legacy NBD TLS client certificate needs re-rotation but the stored CA cannot sign")
	}
	caCert, err := x509.ParseCertificate(caBlock.Bytes)
	if err != nil {
		return fmt.Errorf("parsing the stored NBD TLS CA: %w", err)
	}
	keyAny, err := x509.ParsePKCS8PrivateKey(caKeyBlock.Bytes)
	if err != nil {
		return fmt.Errorf("parsing the stored NBD TLS CA key: %w", err)
	}
	caKey, ok := keyAny.(*ecdsa.PrivateKey)
	if !ok {
		return errors.New("the stored NBD TLS CA key is not an EC key")
	}
	clientCert, clientKey, err := signNbdTLSClientLeaf(caCert, caKey, time.Now().Add(-nbdTLSCertClockSkew))
	if err != nil {
		return err
	}
	existing.Data[nbdTLSClientCertKey] = clientCert
	existing.Data[nbdTLSClientKeyKey] = clientKey
	if err := r.Client.Update(ctx, existing); err != nil {
		return err
	}
	// Names and reasons only — never a byte of key material (docs/13).
	logger.Info("re-rotated the NBD TLS client key pair under the existing CA (legacy multi-attribute subject)")
	return nil
}

func newSerial() (*big.Int, error) {
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, fmt.Errorf("drawing an NBD TLS certificate serial: %w", err)
	}
	return serial, nil
}

func encodePKCS8(key *ecdsa.PrivateKey) []byte {
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		// MarshalPKCS8PrivateKey of a freshly generated P-256 key
		// cannot fail; fail loud rather than ship half a Secret.
		panic("operands: PKCS#8 encoding of a generated P-256 key failed: " + err.Error())
	}
	return pem.EncodeToMemory(&pem.Block{Type: pemTypePrivateKey, Bytes: der})
}

// ensureNbdTLSSecret creates the cluster NBD TLS Secret when missing
// (recreate-if-missing; the rotation runbook is to delete it).  It
// never logs or returns key material.
func (r *Reconciler) ensureNbdTLSSecret(ctx context.Context) error {
	logger := log.FromContext(ctx).WithName("operand-reconciler").WithValues(
		"secret", config.NbdTLSSecretName)

	existing := &corev1.Secret{}
	err := r.Client.Get(ctx, client.ObjectKey{Namespace: r.Namespace, Name: config.NbdTLSSecretName}, existing)
	if err == nil {
		return r.rehomeLegacyClient(ctx, existing)
	}
	if !apierrors.IsNotFound(err) {
		return err
	}

	data, err := generateNbdTLSMaterials()
	if err != nil {
		return err
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: r.Namespace,
			Name:      config.NbdTLSSecretName,
			Labels:    map[string]string{ManagedLabel: ManagedValue},
		},
		Type: corev1.SecretTypeOpaque,
		Data: data,
	}
	if err := r.Client.Create(ctx, secret); err != nil {
		if apierrors.IsAlreadyExists(err) {
			// Another pass (or a racing leader that should not exist —
			// the reconciler runs only on the leader) won; its
			// material is as valid as ours.
			return nil
		}
		return err
	}
	// Name only, never a byte of the data (docs/13: the material stays
	// out of logs, events and CRs).
	logger.Info("created the cluster NBD TLS key material")
	return nil
}

// nbdTLSGate is the TLS gate resolved for one operand pass
// (issue #442).  Precedence: an explicitly set KUBUSAN_NBD_TLS on the
// operator process wins - the escape hatch for headless installs,
// byte-identical to the original #374 contract - otherwise the
// KubuSanConfig singleton "kubusan" spec.nbdTLS, otherwise disabled.
// With neither env nor CR, every operand path stays byte-identical to
// the releases before the gate.
//
// The gate is the RESOLVED INTENT of the pass, and it carries its
// provenance (issue #555): the UID and generation of the singleton the
// answer came from, so reportNbdTLS can never stamp a generation this
// read did not see onto the status.  When a gate INPUT failed to read,
// the gate is uncertain rather than silently defaulted: the pass
// preserves the last confirmed node template and surfaces the error
// instead of flipping the transport toward plaintext on a guess.
type nbdTLSGate struct {
	enabled bool // what this pass applies
	viaEnv  bool // the environment set it; the CR is shadowed
	crFound bool // the singleton exists and was readable
	// uncertain: a gate input failed transiently and neither
	// enabled nor disabled is trustworthy (issue #555).
	uncertain bool
	// uid/generation: provenance of the readable singleton; empty /
	// zero when there is none (no CRD, no CR, or an uncertain pass).
	uid        types.UID
	generation int64
}

// resolveNbdTLSGate reads the two gate sources.  A CRD that has not
// landed yet is the same quiet disabled as with no CR at all (the
// tuning pass has the same rule), and so is an absent singleton —
// nobody asked for anything.  A genuine read failure is neither
// (issue #555): the old "fail closed toward plaintext" was
// fail-OPEN toward plaintext for an ENABLED installation — a transient
// discovery or config-read blip converged a serving TLS node
// DaemonSet back to plaintext.  The gate instead comes back uncertain
// with an error: applyNbdTLS preserves the last confirmed node
// template (the operand loop never sees it), the Reconcile error
// drives the retry, and the conditions report the uncertainty.  Under
// an environment override the read failure cannot change the applied
// gate, so it stays quiet there.
func (r *Reconciler) resolveNbdTLSGate(ctx context.Context) (nbdTLSGate, error) {
	gate := nbdTLSGate{}
	if v, ok := os.LookupEnv(config.NbdTLSEnvVar); ok && v != "" {
		gate.enabled = v == v1alpha1.NBDTLSxEnabled
		gate.viaEnv = true
		// No early return: reportNbdTLS only publishes when crFound,
		// and an override over an EXISTING singleton is exactly the
		// state the GUI must see (issue #442; found live on the
		// v0.24.0-rc2 acceptance: the early return left
		// EnvironmentOverride unreachable and the status stuck on the
		// stale pre-override value).  The probe below never changes
		// the gate's enabled/viaEnv - it only records existence.
	}
	if r.APIPresence == nil {
		return gate, nil // no discovery: same quiet disabled as an absent CRD
	}
	present, err := resourcePresent(r.APIPresence, v1alpha1.GroupVersion.String(), "kubusanconfigs")
	if err != nil {
		// A Forbidden on discovery says the operator identity was not
		// given sight of the switch at all: that is the documented,
		// least-privilege state TestOperandBootstrapLeastPrivilege
		// pins, permanent like an absent CRD — quiet disabled, never a
		// stalling uncertainty.  Under an environment override the
		// read cannot change the applied gate either.  Anything else
		// is a transient failure: uncertainty, not a guess.
		if apierrors.IsForbidden(err) || gate.viaEnv {
			return gate, nil
		}
		return nbdTLSGate{uncertain: true},
			fmt.Errorf("resolving the NBD TLS gate: checking the KubuSanConfig API: %w", err)
	}
	if !present {
		return gate, nil // CRD not installed: quiet disabled, byte-identical path
	}
	cfg := &v1alpha1.KubuSanConfig{}
	if err := r.Client.Get(ctx, client.ObjectKeyFromObject(
		&v1alpha1.KubuSanConfig{ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.KubuSanConfigSingletonName}}), cfg); err != nil {
		if apierrors.IsNotFound(err) {
			return gate, nil // no singleton: every field at its default
		}
		if apierrors.IsForbidden(err) || gate.viaEnv {
			// Forbidden is permanent RBAC, not a blip: an install that
			// did not grant the operand identity sight of the CR
			// opts out of CR control (the byte-identical pre-CR path,
			// proven by TestOperandBootstrapLeastPrivilege).  Under an
			// environment override the read failure cannot change the
			// applied gate either; stay quiet.
			return gate, nil
		}
		log.FromContext(ctx).WithName("operand-reconciler").Error(err,
			"could not read the KubuSanConfig singleton; preserving the last confirmed NBD transport (issue #555)")
		return nbdTLSGate{uncertain: true},
			fmt.Errorf("resolving the NBD TLS gate: reading the KubuSanConfig singleton: %w", err)
	}
	gate.crFound = true
	gate.uid = cfg.UID
	gate.generation = cfg.Generation
	if !gate.viaEnv {
		gate.enabled = cfg.Spec.NBDTLS == v1alpha1.NBDTLSxEnabled
	}
	return gate, nil
}

// Condition types that separate the three different truths of the NBD
// transport on the KubuSanConfig singleton (issue #555):
//
//   - Available — the REQUESTED view: what the gate resolved to and
//     why (Reconciled / EnvironmentOverride / InputUncertain).
//   - NBDTLSApplied — whether the node workload operand converged onto
//     the transport the gate wants; every failure that made the pass
//     skip the DaemonSet (read uncertainty, Secret unavailability,
//     injection failure, rollout prerequisite, operand apply error)
//     reports False with the cause as the reason.
//   - NBDTLSReady — applied AND backed by current rollout evidence on
//     the live DaemonSet, the same generation/observedGeneration +
//     fleet-numbers idiom the lockd coverage gate uses.
//
// status.effectiveNBDTLS — the EFFECTIVE transport — moves to "enabled"
// only with that rollout evidence; while a flip converges or the gate
// inputs are uncertain it keeps its last confirmed value instead of
// anticipating a transport the data path does not (yet) speak.
const (
	nbdTLSAppliedCondition = "NBDTLSApplied"
	nbdTLSReadyCondition   = "NBDTLSReady"

	// reasonInputUncertain marks all three conditions when a gate
	// input could not be read (issue #555).
	reasonInputUncertain = "InputUncertain"
)

var (
	// errNbdTLSSecretUnready and errNbdTLSInjectionFailed tag WHY a
	// pass deferred the node workload, so the NBDTLSApplied condition
	// can name the cause through the wrapped error (issue #555).
	errNbdTLSSecretUnready   = errors.New("NBD TLS key material unavailable")
	errNbdTLSInjectionFailed = errors.New("NBD TLS manifest injection failed")
)

// reportNbdTLS publishes, onto the singleton's status, what the pass
// ACTUALLY did (issue #442, hardened by issue #555): the requested
// gate view, whether the node workload converged, and whether the
// live transport carries rollout evidence — the effective transport
// only reports "enabled" with current proof, never merely because the
// gate resolved enabled.  It runs at the END of the operand pass for
// exactly that reason; stamping before apply was the #555 lie.  The
// ObservedGeneration it stamps is the generation the gate was RESOLVED
// from (carried on the gate), not whatever a re-read happens to show,
// and it refuses to touch the status when the object in the meantime
// became a different one (UID change).  Best-effort by design: the
// operand pass must converge even when the status write loses a race,
// the next pass (RetryInterval) retries.
func (r *Reconciler) reportNbdTLS(ctx context.Context, gate nbdTLSGate, nodeErr error) error {
	if !gate.crFound && !gate.uncertain {
		return nil
	}
	logger := log.FromContext(ctx).WithName("operand-reconciler")
	cfg := &v1alpha1.KubuSanConfig{}
	key := client.ObjectKeyFromObject(
		&v1alpha1.KubuSanConfig{ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.KubuSanConfigSingletonName}})
	if err := r.Client.Get(ctx, key, cfg); err != nil {
		if apierrors.IsNotFound(err) {
			return nil // deleted mid-pass; nothing to report to
		}
		return err
	}
	if gate.uid != "" && cfg.UID != gate.uid {
		// The singleton the gate was resolved from is gone and the one
		// in front of us is a different object (delete+recreate
		// mid-pass).  Stamping anything onto it would attribute the old
		// object's read to the new one; the next pass re-resolves.
		logger.V(1).Info("KubuSanConfig was recreated mid-pass; skipping this pass's NBD TLS report")
		return nil
	}

	live, err := r.nbdTLSLiveState(ctx)
	if err != nil {
		// No trustworthy view of the live transport this pass: change
		// nothing (effective keeps its last confirmed value) and let
		// the retry revisit.
		return fmt.Errorf("reading the live node workload for the NBD TLS report: %w", err)
	}

	observed := gate.generation
	if gate.uncertain {
		// Nothing was resolved or converged: keep the previous stamp
		// rather than claiming a generation this pass did not see.
		observed = cfg.Status.ObservedGeneration
	}

	requested := metav1.Condition{
		Type:               "Available",
		Status:             metav1.ConditionTrue,
		Reason:             "Reconciled",
		Message:            "spec.nbdTLS is in charge",
		ObservedGeneration: observed,
	}
	switch {
	case gate.uncertain:
		requested.Status = metav1.ConditionUnknown
		requested.Reason = reasonInputUncertain
		requested.Message = "a gate input could not be read this pass; the last confirmed NBD transport is preserved and the pass retries"
	case gate.viaEnv:
		requested.Reason = "EnvironmentOverride"
		requested.Message = fmt.Sprintf("the %s environment variable on the operator overrides spec.nbdTLS", config.NbdTLSEnvVar)
	}

	applied := metav1.Condition{Type: nbdTLSAppliedCondition, ObservedGeneration: observed}
	ready := metav1.Condition{Type: nbdTLSReadyCondition, ObservedGeneration: observed}
	effective := cfg.Status.EffectiveNBDTLS // last confirmed; only the evidence branches move it
	switch {
	case gate.uncertain:
		applied.Status, applied.Reason = metav1.ConditionUnknown, reasonInputUncertain
		applied.Message = "the gate could not be resolved; the node workload was left on its last confirmed template"
		ready.Status, ready.Reason = metav1.ConditionUnknown, reasonInputUncertain
		ready.Message = "the gate could not be resolved; the effective transport is the last confirmed one"
	case nodeErr != nil:
		// This pass could not converge the node workload (or its
		// prerequisites).  Even when the live template happens to
		// still match the wanted transport — e.g. a serving TLS
		// DaemonSet whose Secret vanished — the operand step FAILED,
		// so Applied is False with the cause named, and effective
		// keeps its last confirmed value rather than either flipping
		// or claiming fresh proof (issue #555).
		applied.Status = metav1.ConditionFalse
		applied.Reason = "ApplyDeferred"
		switch {
		case errors.Is(nodeErr, errNbdTLSSecretUnready):
			applied.Reason = "SecretUnavailable"
		case errors.Is(nodeErr, errNbdTLSInjectionFailed):
			applied.Reason = "ManifestInjectionFailed"
		}
		applied.Message = nodeErr.Error()
		ready.Status, ready.Reason = metav1.ConditionFalse, "NotApplied"
		ready.Message = "the transport flip did not complete this pass"
	case !live.exists:
		applied.Status, applied.Reason = metav1.ConditionFalse, "WorkloadAbsent"
		applied.Message = "the node workload does not exist yet; nothing serves the NBD data path"
		ready.Status, ready.Reason = metav1.ConditionFalse, "WorkloadAbsent"
		ready.Message = applied.Message
		effective = v1alpha1.NBDTLSxDisabled // nothing serving is honestly not TLS
	case !live.managed:
		applied.Status, applied.Reason = metav1.ConditionFalse, "UnmanagedWorkload"
		applied.Message = "the node workload exists without the kubusan.io/managed marker; its transport is its owner's (kustomize install)"
		ready.Status, ready.Reason = metav1.ConditionFalse, "UnmanagedWorkload"
		ready.Message = applied.Message
	case live.wired == gate.enabled:
		applied.Status, applied.Reason = metav1.ConditionTrue, "Applied"
		applied.Message = "the node workload pod template carries the wanted transport"
		if live.rollout {
			ready.Status, ready.Reason = metav1.ConditionTrue, "RolloutObserved"
			ready.Message = "the DaemonSet controller reports the current template fully rolled out"
			// The one branch that may move the effective transport:
			// the live fleet provably runs the wanted template.
			effective = v1alpha1.NBDTLSxDisabled
			if live.wired {
				effective = v1alpha1.NBDTLSxEnabled
			}
		} else {
			ready.Status, ready.Reason = metav1.ConditionFalse, "RolloutPending"
			ready.Message = "the node DaemonSet rollout of the current template is not complete yet"
		}
	default:
		// The live template does not carry what the gate wants and
		// this pass reported no failure: it did not get to the operand
		// (an earlier pass failure deferred it, or the report runs
		// before the flip converged).  Effective keeps its last
		// confirmed value.
		applied.Status, applied.Reason = metav1.ConditionFalse, "Converging"
		applied.Message = "the live node workload does not carry the wanted transport yet"
		ready.Status, ready.Reason = metav1.ConditionFalse, "NotApplied"
		ready.Message = applied.Message
	}

	if cfg.Status.EffectiveNBDTLS == effective &&
		cfg.Status.ObservedGeneration == observed &&
		nbdTLSConditionCurrent(cfg.Status.Conditions, requested) &&
		nbdTLSConditionCurrent(cfg.Status.Conditions, applied) &&
		nbdTLSConditionCurrent(cfg.Status.Conditions, ready) {
		return nil // steady state: no write, no event spam
	}
	cfg.Status.EffectiveNBDTLS = effective
	cfg.Status.ObservedGeneration = observed
	meta.SetStatusCondition(&cfg.Status.Conditions, requested)
	meta.SetStatusCondition(&cfg.Status.Conditions, applied)
	meta.SetStatusCondition(&cfg.Status.Conditions, ready)
	if err := r.Client.Status().Update(ctx, cfg); err != nil {
		if apierrors.IsConflict(err) {
			logger.V(1).Info("KubuSanConfig status update lost the race; the next pass retries")
			return nil
		}
		return err
	}
	return nil
}

// nbdTLSConditionCurrent reports whether the stored condition already
// carries the wanted status and reason (the steady-state comparison;
// the ObservedGeneration is compared at the status level).
func nbdTLSConditionCurrent(conds []metav1.Condition, want metav1.Condition) bool {
	c := meta.FindStatusCondition(conds, want.Type)
	return c != nil && c.Status == want.Status && c.Reason == want.Reason
}

// nbdTLSLive is the picture of the LIVE node workload the effective
// report is judged against (issue #555).
type nbdTLSLive struct {
	exists  bool
	managed bool // carries the kubusan.io/managed marker
	wired   bool // pod template carries the NBD TLS wiring
	rollout bool // current template provably rolled out (evidence)
}

// nbdTLSLiveState reads the live node workload for the effective
// report.  A missing workload is not an error — "absent" is a state
// the report renders honestly.
func (r *Reconciler) nbdTLSLiveState(ctx context.Context) (nbdTLSLive, error) {
	ds := &unstructured.Unstructured{}
	ds.SetGroupVersionKind(daemonSetGVK())
	err := r.Client.Get(ctx, client.ObjectKey{Namespace: r.Namespace, Name: nodeDaemonSetName}, ds)
	if apierrors.IsNotFound(err) {
		return nbdTLSLive{}, nil
	}
	if err != nil {
		return nbdTLSLive{}, err
	}
	live := nbdTLSLive{exists: true, managed: ds.GetLabels()[ManagedLabel] == ManagedValue}
	wired, err := nodeTemplateWired(ds)
	if err != nil {
		return nbdTLSLive{}, err
	}
	live.wired = wired
	live.rollout = daemonSetRolloutComplete(ds)
	return live, nil
}

// nodeTemplateWired reports whether a node workload's pod template
// carries the NBD TLS wiring: the server-half marker (the q-s-d
// credentials object on the command) AND the client-half marker (the
// manager container's gate variable).  Both must be present for a pod
// to serve AND attach over TLS, so both define "wired".
func nodeTemplateWired(obj *unstructured.Unstructured) (bool, error) {
	initContainers, found, err := unstructured.NestedSlice(obj.Object, "spec", "template", "spec", "initContainers")
	if err != nil {
		return false, fmt.Errorf("reading initContainers: %w", err)
	}
	serverWired := false
	if found {
		for _, item := range initContainers {
			c, ok := item.(map[string]any)
			if !ok || c[keyName] != qemuStorageDaemonContainerName {
				continue
			}
			command, _, err := unstructured.NestedSlice(c, "command")
			if err != nil {
				return false, fmt.Errorf("reading the q-s-d command: %w", err)
			}
			for _, a := range command {
				if s, ok := a.(string); ok && strings.Contains(s, "id="+nbdTLSCredsID) {
					serverWired = true
				}
			}
		}
	}
	containers, found, err := unstructured.NestedSlice(obj.Object, "spec", "template", "spec", "containers")
	if err != nil {
		return false, fmt.Errorf("reading containers: %w", err)
	}
	clientWired := false
	if found {
		for _, item := range containers {
			c, ok := item.(map[string]any)
			if !ok || c[keyName] != tuningContainerName {
				continue
			}
			env, _, err := unstructured.NestedSlice(c, "env")
			if err != nil {
				return false, fmt.Errorf("reading the manager env: %w", err)
			}
			for _, e := range env {
				if m, ok := e.(map[string]any); ok && m[keyName] == config.NbdTLSEnvVar &&
					m["value"] == v1alpha1.NBDTLSxEnabled {
					clientWired = true
				}
			}
		}
	}
	return serverWired && clientWired, nil
}

// daemonSetRolloutComplete proves from the DaemonSet's own status that
// its CURRENT spec generation is what the fleet runs: the controller
// caught up (observedGeneration), every desired pod is on the updated
// template, and none is unavailable — the generation/observedGeneration
// evidence idiom the lockd coverage gate uses.  "Enabled" is a claim
// about the serving transport, so it needs this serving proof
// (issue #555).  desiredNumberScheduled == 0 (no node wants the pod)
// is complete by the same vacuity the lockd budget applies.
func daemonSetRolloutComplete(ds *unstructured.Unstructured) bool {
	observed, _, _ := unstructured.NestedInt64(ds.Object, "status", "observedGeneration")
	if observed < ds.GetGeneration() {
		return false
	}
	desired, _, _ := unstructured.NestedInt64(ds.Object, "status", "desiredNumberScheduled")
	if desired == 0 {
		return true
	}
	updated, _, _ := unstructured.NestedInt64(ds.Object, "status", "updatedNumberScheduled")
	unavailable, _, _ := unstructured.NestedInt64(ds.Object, "status", "numberUnavailable")
	return updated >= desired && unavailable == 0
}

// applyNbdTLS returns objs with the node workload converged onto the
// TLS transport when the gate is enabled and the Secret is in place.
// With the gate disabled the very same objects come back (untouched
// pointers), keeping the operand pass byte-identical.
//
// Every failure path DROPS the node workload from the returned set
// instead of handing back the plaintext base (issue #555): the operand
// loop applies whatever this list carries, so the old "keep the
// unmodified object and log loudly" behaviour actively reverted a
// serving TLS node DaemonSet toward plaintext on a transient Secret
// error while the status still said Enabled.  Absent from the list,
// the live object stays exactly as it is — the last confirmed
// template — and the error (appended by Reconcile) drives the retry
// and the NBDTLSApplied condition.  A Secret this pass could not
// create would likewise crash-loop the node workload if injected
// against credentials that do not exist: deferring keeps the previous
// state serving until the retry succeeds.
func (r *Reconciler) applyNbdTLS(ctx context.Context, objs []*unstructured.Unstructured, gate nbdTLSGate) ([]*unstructured.Unstructured, error) {
	if gate.uncertain {
		// The gate could not be resolved: "unknown" is neither enabled
		// nor disabled, so neither injecting TLS nor reverting to
		// plaintext is safe — preserve the last confirmed node
		// template.  resolveNbdTLSGate already returned the error this
		// pass reports.
		return withoutNodeDaemonSet(objs), nil
	}
	if !gate.enabled {
		return objs, nil
	}
	if err := r.ensureNbdTLSSecret(ctx); err != nil {
		return withoutNodeDaemonSet(objs),
			fmt.Errorf("%w: ensuring the NBD TLS secret: %w", errNbdTLSSecretUnready, err)
	}
	out := slices.Clone(objs)
	for i, obj := range out {
		if !isTuningTarget(obj) {
			continue
		}
		clone := obj.DeepCopy()
		if err := injectNbdTLS(clone); err != nil {
			// A structural surprise in the embedded node workload (the
			// shape the operand generator writes): this is the
			// malformed-manifest case — dropping the operand keeps the
			// serving transport intact, applying the base would not.
			log.FromContext(ctx).WithName("operand-reconciler").Error(err,
				"could not wire NBD transport TLS into the node workload",
				"operand", obj.GetName())
			return withoutNodeDaemonSet(objs),
				fmt.Errorf("%w: wiring NBD transport TLS into %q: %w",
					errNbdTLSInjectionFailed, obj.GetName(), err)
		}
		out[i] = clone
	}
	return out, nil
}

// withoutNodeDaemonSet removes the node workload operand from a pass.
// The operand loop only ever writes what the returned list carries, so
// removal is the "leave the live object untouched" primitive.
func withoutNodeDaemonSet(objs []*unstructured.Unstructured) []*unstructured.Unstructured {
	out := make([]*unstructured.Unstructured, 0, len(objs))
	for _, obj := range objs {
		if isTuningTarget(obj) {
			continue
		}
		out = append(out, obj)
	}
	return out
}

// injectNbdTLS rewrites the node workload toward the enabled form.  It
// is idempotent: an already-wired container spec is left alone, so
// steady-state passes produce no pod-template churn.  For the kustomize
// escape hatch this is the exact argument set to add to the
// qemu-storage-daemon command of
// deploy/kubernetes/manager/node.yaml:
//
//	--object tls-creds-x509,id=nbdtls,endpoint=server,dir=/etc/kubusan/nbd-tls/server
//	--object authz-list,id=nbdauthz,policy=deny,rules.0.match=CN=kubusan-node,rules.0.policy=allow
//
// appended to the --nbd-server value: ,tls-creds=nbdtls,tls-authz=nbdauthz
// plus the Secret volumes/mounts below and KUBUSAN_NBD_TLS=enabled on
// the manager container.
func injectNbdTLS(obj *unstructured.Unstructured) error {
	podSpec, found, err := unstructured.NestedMap(obj.Object, "spec", "template", "spec")
	if err != nil || !found {
		return errors.New("workload has no pod spec")
	}

	if err := addNbdTLSVolumes(podSpec); err != nil {
		return err
	}
	if err := wireNbdTLSServer(podSpec); err != nil {
		return err
	}
	if err := wireNbdTLSClient(podSpec); err != nil {
		return err
	}
	return unstructured.SetNestedMap(obj.Object, podSpec, "spec", "template", "spec")
}

func addNbdTLSVolumes(podSpec map[string]any) error {
	volumes, _, err := unstructured.NestedSlice(podSpec, "volumes")
	if err != nil {
		return fmt.Errorf("reading pod volumes: %w", err)
	}
	// defaultMode 0400: the containers run as root (no USER in the
	// image) and qemu refuses world-readable key files.
	const mode int64 = 0400
	have := map[string]bool{}
	for _, v := range volumes {
		if m, ok := v.(map[string]any); ok {
			if name, ok := m[keyName].(string); ok {
				have[name] = true
			}
		}
	}
	project := func(name string, items []any) map[string]any {
		return map[string]any{
			keyName: name,
			"secret": map[string]any{
				"secretName":  config.NbdTLSSecretName,
				"defaultMode": mode,
				"items":       items,
			},
		}
	}
	item := func(key, path string) any {
		return map[string]any{"key": key, "path": path}
	}
	// The qemu tls-creds-x509 directory contract is fixed file names
	// (crypto/tlscredsx509.c: ca-cert.pem, server-cert.pem,
	// server-key.pem); the client side chooses its own names because
	// nbd-client takes them explicitly (-A/-F/-K).
	if !have[nbdTLSServerVolumeName] {
		volumes = append(volumes, project(nbdTLSServerVolumeName, []any{
			item(nbdTLSCACertKey, "ca-cert.pem"),
			item(nbdTLSServerCertKey, "server-cert.pem"),
			item(nbdTLSServerKeyKey, "server-key.pem"),
		}))
	}
	if !have[nbdTLSClientVolumeName] {
		volumes = append(volumes, project(nbdTLSClientVolumeName, []any{
			item(nbdTLSCACertKey, nbdTLSCACertKey),
			item(nbdTLSClientCertKey, nbdTLSClientCertKey),
			item(nbdTLSClientKeyKey, nbdTLSClientKeyKey),
		}))
	}
	return unstructured.SetNestedSlice(podSpec, volumes, "volumes")
}

// wireNbdTLSServer adds the credentials/authz objects to the
// qemu-storage-daemon startup command and the read-only server mount.
// The objects must ride the command line (they cannot be hot-added to
// the already-started server instance — docs/13 a), which is also why
// the gate flip restarts q-s-d and rides the drain handshake.
func wireNbdTLSServer(podSpec map[string]any) error {
	containers, found, err := unstructured.NestedSlice(podSpec, "initContainers")
	if err != nil || !found {
		return errors.New("workload has no init containers")
	}
	for _, item := range containers {
		c, ok := item.(map[string]any)
		if !ok || c[keyName] != qemuStorageDaemonContainerName {
			continue
		}
		if err := mountReadOnly(c, nbdTLSServerVolumeName, config.NbdTLSServerDir); err != nil {
			return err
		}
		raw, _, err := unstructured.NestedSlice(c, "command")
		if err != nil {
			return fmt.Errorf("reading the q-s-d command: %w", err)
		}
		command := make([]string, 0, len(raw)+4)
		for _, e := range raw {
			s, ok := e.(string)
			if !ok {
				return fmt.Errorf("q-s-d command carries %T, want a string", e)
			}
			command = append(command, s)
		}
		if containsArg(command, "id="+nbdTLSCredsID) {
			// Already wired; mount above stays idempotent too.
			continue
		}
		serverFlag := -1
		for i, a := range command {
			if a == "--nbd-server" {
				serverFlag = i
				break
			}
		}
		if serverFlag < 0 || serverFlag+1 >= len(command) {
			return errors.New("q-s-d command has no --nbd-server argument to secure")
		}
		// --object properties are plain keyval strings; the client DN
		// stays a single CN attribute precisely so it carries no comma
		// (see generateNbdTLSMaterials).
		objects := []string{
			"--object",
			"tls-creds-x509,id=" + nbdTLSCredsID + ",endpoint=server,dir=" + config.NbdTLSServerDir,
			"--object",
			"authz-list,id=" + nbdTLSAuthzID + ",policy=deny" +
				",rules.0.match=CN=" + config.NbdTLSClientCommonName + ",rules.0.policy=allow",
		}
		secured := command[serverFlag+1] + ",tls-creds=" + nbdTLSCredsID + ",tls-authz=" + nbdTLSAuthzID
		rewired := make([]string, 0, len(command)+len(objects)+1)
		rewired = append(rewired, command[:serverFlag]...)
		rewired = append(rewired, objects...)
		rewired = append(rewired, "--nbd-server", secured)
		rewired = append(rewired, command[serverFlag+2:]...)
		if err := unstructured.SetNestedStringSlice(c, rewired, "command"); err != nil {
			return fmt.Errorf("writing the q-s-d command: %w", err)
		}
	}
	return unstructured.SetNestedSlice(podSpec, containers, "initContainers")
}

// wireNbdTLSClient gives the node manager container (the process that
// runs nbd-client) the read-only client mount and the gate variable
// its attach flow reads.  Note the container choice: the CSI
// node-plugin never dials NBD (internal/common/nbd/client.go runs in
// the node controller manager), so it gets nothing.
func wireNbdTLSClient(podSpec map[string]any) error {
	containers, found, err := unstructured.NestedSlice(podSpec, "containers")
	if err != nil || !found {
		return errors.New("workload has no containers")
	}
	for _, item := range containers {
		c, ok := item.(map[string]any)
		if !ok || c[keyName] != tuningContainerName {
			continue
		}
		if err := mountReadOnly(c, nbdTLSClientVolumeName, config.NbdTLSClientDir); err != nil {
			return err
		}
		if err := setEnv(c, config.NbdTLSEnvVar, "enabled"); err != nil {
			return err
		}
	}
	return unstructured.SetNestedSlice(podSpec, containers, "containers")
}

func containsArg(command []string, needle string) bool {
	return slices.ContainsFunc(command, func(a string) bool { return strings.Contains(a, needle) })
}

func mountReadOnly(container map[string]any, volumeName, path string) error {
	mounts, _, err := unstructured.NestedSlice(container, "volumeMounts")
	if err != nil {
		return fmt.Errorf("reading container volumeMounts: %w", err)
	}
	for _, m := range mounts {
		if mm, ok := m.(map[string]any); ok && mm[keyName] == volumeName {
			return nil // already mounted
		}
	}
	mounts = append(mounts, map[string]any{
		keyName:     volumeName,
		"mountPath": path,
		"readOnly":  true,
	})
	return unstructured.SetNestedSlice(container, mounts, "volumeMounts")
}

func setEnv(container map[string]any, name, value string) error {
	env, _, err := unstructured.NestedSlice(container, "env")
	if err != nil {
		return fmt.Errorf("reading container env: %w", err)
	}
	for _, e := range env {
		if m, ok := e.(map[string]any); ok && m[keyName] == name {
			if m["value"] == value {
				return nil
			}
			m["value"] = value
			return unstructured.SetNestedSlice(container, env, "env")
		}
	}
	env = append(env, map[string]any{keyName: name, "value": value})
	return unstructured.SetNestedSlice(container, env, "env")
}
