// SPDX-License-Identifier: Apache-2.0

package operands

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	crand "crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"

	"github.com/go-logr/logr"
)

// The NBD transport TLS wiring (issue #374, docs/13-nbd-tls.md): the
// gate is off by default, so every test here flips KUBUSAN_NBD_TLS via
// t.Setenv and none may run t.Parallel.

// nodeDaemonSetFixture returns a deep copy of the embedded node
// workload operand — the very object the production pass mutates.
func nodeDaemonSetFixture(t *testing.T) *unstructured.Unstructured {
	t.Helper()
	objs, err := Manifests()
	if err != nil {
		t.Fatalf("Manifests(): %v", err)
	}
	for _, o := range objs {
		if o.GetKind() == daemonSetKind && o.GetName() == nodeDaemonSetName {
			return o.DeepCopy()
		}
	}
	t.Fatalf("embedded operand set carries no %s", nodeDaemonSetName)
	return nil
}

func parseCertPEM(t *testing.T, data []byte) *x509.Certificate {
	t.Helper()
	block, rest := pem.Decode(data)
	if block == nil || block.Type != "CERTIFICATE" || len(rest) > 0 {
		t.Fatalf("not a single CERTIFICATE PEM block: %q", string(data[:min(len(data), 64)]))
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatalf("parsing certificate: %v", err)
	}
	return cert
}

func parseKeyPEM(t *testing.T, data []byte) any {
	t.Helper()
	block, rest := pem.Decode(data)
	if block == nil || block.Type != "PRIVATE KEY" || len(rest) > 0 {
		t.Fatal("not a single PRIVATE KEY PEM block")
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		t.Fatalf("parsing PKCS#8 key: %v", err)
	}
	return key
}

func TestGenerateNbdTLSMaterials(t *testing.T) {
	data, err := generateNbdTLSMaterials()
	if err != nil {
		t.Fatalf("generateNbdTLSMaterials: %v", err)
	}

	// Stable Secret key names (the volume projections select them).
	for _, key := range []string{"ca.crt", "ca.key", "server.crt", "server.key", "client.crt", "client.key"} {
		if len(data[key]) == 0 {
			t.Errorf("secret key %q missing or empty", key)
		}
	}

	ca := parseCertPEM(t, data["ca.crt"])
	if !ca.IsCA {
		t.Error("ca.crt must be a CA certificate")
	}
	if ca.Subject.CommonName != "kubusan-nbd-ca" {
		t.Errorf("CA CN = %q", ca.Subject.CommonName)
	}

	caPool := x509.NewCertPool()
	caPool.AddCert(ca)

	server := parseCertPEM(t, data["server.crt"])
	// Open unknown 1 (docs/13): DNS SAN, not IP — the client verifies
	// the static name (commands pass -H), never the pod IP.
	if err := server.VerifyHostname(config.NbdTLSServerName); err != nil {
		t.Errorf("server certificate must carry the SAN %q: %v", config.NbdTLSServerName, err)
	}
	if len(server.IPAddresses) != 0 {
		t.Errorf("server certificate must not carry IP SANs (pod IPs are dynamic): %v", server.IPAddresses)
	}
	if len(server.ExtKeyUsage) != 1 || server.ExtKeyUsage[0] != x509.ExtKeyUsageServerAuth {
		t.Errorf("server EKU = %v, want serverAuth", server.ExtKeyUsage)
	}

	clientCert := parseCertPEM(t, data["client.crt"])
	// The DN the authz-list allow rule matches verbatim:
	// "CN=kubusan-node" (single attribute — the qemu keyval parser
	// separates rule properties on commas, so the DN must stay
	// comma-free).
	if clientCert.Subject.CommonName != config.NbdTLSClientCommonName {
		t.Errorf("client CN = %q, want %q", clientCert.Subject.CommonName, config.NbdTLSClientCommonName)
	}
	// Organization included on purpose: v0.23.0 added it here and the
	// qemu authz-list then denied every attach with the FULL DN
	// "O=kubusan,CN=kubusan-node" (issue #428).
	if len(clientCert.Subject.Organization)+len(clientCert.Subject.Country)+
		len(clientCert.Subject.OrganizationalUnit)+
		len(clientCert.Subject.Locality)+len(clientCert.Subject.Province)+
		len(clientCert.Subject.StreetAddress)+len(clientCert.Subject.PostalCode) > 0 {
		t.Error("client subject must stay a single CN attribute (qemu authz-list matches the full DN verbatim)")
	}
	if len(clientCert.DNSNames) != 0 {
		t.Errorf("client certificate needs no DNS names: %v", clientCert.DNSNames)
	}
	if len(clientCert.ExtKeyUsage) != 1 || clientCert.ExtKeyUsage[0] != x509.ExtKeyUsageClientAuth {
		t.Errorf("client EKU = %v, want clientAuth", clientCert.ExtKeyUsage)
	}

	// Both leaves verify against the CA, with the matching usage.
	for name, cert := range map[string]*x509.Certificate{"server": server, "client": clientCert} {
		if _, err := cert.Verify(x509.VerifyOptions{
			Roots:     caPool,
			KeyUsages: cert.ExtKeyUsage[:1],
		}); err != nil {
			t.Errorf("%s certificate does not verify against the CA: %v", name, err)
		}
	}

	// Keys parse and pair with their certificates (gnutls refuses a
	// key/cert mismatch outright at q-s-d startup).
	serverKey, ok := parseKeyPEM(t, data["server.key"]).(*ecdsa.PrivateKey)
	if !ok {
		t.Fatal("server.key is not an ECDSA key")
	}
	if !serverKey.PublicKey.Equal(server.PublicKey) {
		t.Error("server.key does not pair with server.crt")
	}
	clientKey, ok := parseKeyPEM(t, data["client.key"]).(*ecdsa.PrivateKey)
	if !ok || clientKey == nil {
		t.Error("client.key is not an ECDSA key")
	}
	if _, ok := parseKeyPEM(t, data["ca.key"]).(*ecdsa.PrivateKey); !ok {
		t.Error("ca.key is not an ECDSA key")
	}
}

func newTLSTestReconciler(seed ...client.Object) *Reconciler {
	return &Reconciler{
		// KubuSanConfig carries a status subresource (issue #442) and
		// the fake client only serves Status().Update for types the
		// builder declares below.
		Client: fake.NewClientBuilder().WithScheme(config.Scheme).
			WithStatusSubresource(&v1alpha1.KubuSanConfig{}).
			WithObjects(seed...).Build(),
		Namespace: "kubusan-system",
	}
}

func TestApplyNbdTLSDisabledIsANoOp(t *testing.T) {
	t.Setenv(config.NbdTLSEnvVar, "") // the shipped default
	r := newTLSTestReconciler()
	objs := []*unstructured.Unstructured{nodeDaemonSetFixture(t)}

	got, err := r.applyNbdTLS(context.Background(), objs, nbdTLSGate{})
	if err != nil {
		t.Fatalf("applyNbdTLS: %v", err)
	}
	if len(got) != len(objs) {
		t.Fatalf("applyNbdTLS returned %d objects, want %d", len(got), len(objs))
	}
	for i := range objs {
		if got[i] != objs[i] {
			t.Error("disabled gate must return the very same objects (byte-identical pass)")
		}
	}
	secret := &corev1.Secret{}
	if err := r.Client.Get(context.Background(),
		client.ObjectKey{Namespace: r.Namespace, Name: config.NbdTLSSecretName}, secret); err == nil {
		t.Error("disabled gate must not create key material")
	}
}

func TestApplyNbdTLSEnabledWiresTheWorkload(t *testing.T) {
	t.Setenv(config.NbdTLSEnvVar, "enabled")
	r := newTLSTestReconciler()
	ds := nodeDaemonSetFixture(t)

	got, err := r.applyNbdTLS(context.Background(), []*unstructured.Unstructured{ds}, nbdTLSGate{enabled: true})
	if err != nil {
		t.Fatalf("applyNbdTLS: %v", err)
	}
	if got[0] == ds {
		t.Error("enabled gate must inject into a deep copy, never the embedded cache")
	}

	// The Secret exists, is marked managed, and carries the six keys.
	secret := &corev1.Secret{}
	if err := r.Client.Get(context.Background(),
		client.ObjectKey{Namespace: r.Namespace, Name: config.NbdTLSSecretName}, secret); err != nil {
		t.Fatalf("key material secret: %v", err)
	}
	if secret.Labels[ManagedLabel] != ManagedValue {
		t.Errorf("secret labels = %v, want the managed marker", secret.Labels)
	}
	for _, key := range []string{"ca.crt", "ca.key", "server.crt", "server.key", "client.crt", "client.key"} {
		if len(secret.Data[key]) == 0 {
			t.Errorf("secret key %q missing", key)
		}
	}

	// q-s-d command: both --object arguments plus the secured
	// --nbd-server value, max-connections preserved.
	raw, _, err := unstructured.NestedSlice(got[0].Object, "spec", "template", "spec", "initContainers")
	if err != nil || len(raw) != 1 {
		t.Fatalf("initContainers = %v (%v)", raw, err)
	}
	c := raw[0].(map[string]any)
	joined := fmt.Sprint(c["command"])
	for _, want := range []string{
		"--object",
		"tls-creds-x509,id=nbdtls,endpoint=server,dir=/etc/kubusan/nbd-tls/server",
		"authz-list,id=nbdauthz,policy=deny,rules.0.match=CN=kubusan-node,rules.0.policy=allow",
		"max-connections=$(KUBUSAN_NBD_MAX_CONNECTIONS),tls-creds=nbdtls,tls-authz=nbdauthz",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("q-s-d command must contain %q, got %v", want, c["command"])
		}
	}
	if !strings.Contains(fmt.Sprint(c["volumeMounts"]), "/etc/kubusan/nbd-tls/server") {
		t.Errorf("q-s-d container must mount the server material, got %v", c["volumeMounts"])
	}

	// manager container: gate env + client mount.
	containers, _, err := unstructured.NestedSlice(got[0].Object, "spec", "template", "spec", "containers")
	if err != nil {
		t.Fatalf("containers: %v", err)
	}
	var manager map[string]any
	for _, item := range containers {
		if c, ok := item.(map[string]any); ok && c["name"] == tuningContainerName {
			manager = c
		}
	}
	if manager == nil {
		t.Fatal("node workload lost its manager container")
	}
	if qsdEnvValue(manager, config.NbdTLSEnvVar) != "enabled" {
		t.Errorf("manager env %s = %q, want enabled", config.NbdTLSEnvVar,
			qsdEnvValue(manager, config.NbdTLSEnvVar))
	}
	if !strings.Contains(fmt.Sprint(manager["volumeMounts"]), "/etc/kubusan/nbd-tls/client") {
		t.Errorf("manager container must mount the client material, got %v", manager["volumeMounts"])
	}

	// The projected volumes carry mode 0400 and the qemu file names.
	volumes, _, err := unstructured.NestedSlice(got[0].Object, "spec", "template", "spec", "volumes")
	if err != nil {
		t.Fatalf("volumes: %v", err)
	}
	byName := map[string]map[string]any{}
	for _, v := range volumes {
		if m, ok := v.(map[string]any); ok {
			byName[fmt.Sprint(m["name"])] = m
		}
	}
	serverVol, ok := byName[nbdTLSServerVolumeName]
	if !ok {
		t.Fatalf("pod volumes lost %s: %v", nbdTLSServerVolumeName, volumes)
	}
	sec, _ := serverVol["secret"].(map[string]any)
	if sec["secretName"] != config.NbdTLSSecretName {
		t.Errorf("server volume secretName = %v", sec["secretName"])
	}
	if sec["defaultMode"] != int64(0400) {
		t.Errorf("server volume defaultMode = %v, want 0400", sec["defaultMode"])
	}
	items, _ := sec["items"].([]any)
	paths := fmt.Sprint(items)
	for _, want := range []string{"ca-cert.pem", "server-cert.pem", "server-key.pem"} {
		if !strings.Contains(paths, want) {
			t.Errorf("server volume must project %q (the qemu directory contract): %v", want, items)
		}
	}
	if _, ok := byName[nbdTLSClientVolumeName]; !ok {
		t.Errorf("pod volumes lost %s", nbdTLSClientVolumeName)
	}

	// Idempotence: a second pass over the wired object changes nothing
	// (no rollout churn from steady-state passes).
	second, err := r.applyNbdTLS(context.Background(), got, nbdTLSGate{enabled: true})
	if err != nil {
		t.Fatalf("second applyNbdTLS: %v", err)
	}
	if !reflect.DeepEqual(second[0].Object, got[0].Object) {
		t.Error("applyNbdTLS must be idempotent")
	}
}

// qsdEnvValue mirrors the external test helper for this internal
// package.
func qsdEnvValue(container map[string]any, name string) string {
	env, _, _ := unstructured.NestedSlice(container, "env")
	for _, e := range env {
		m, ok := e.(map[string]any)
		if !ok {
			continue
		}
		if m["name"] == name {
			v, _ := m["value"].(string)
			return v
		}
	}
	return ""
}

func TestApplyNbdTLSSecretFailureDropsNodeWorkload(t *testing.T) {
	t.Setenv(config.NbdTLSEnvVar, "enabled")
	// A Secret the pass cannot create must NOT leave the workload
	// pointing at credentials that do not exist (q-s-d would
	// crash-loop the node) AND must not fall back to applying the
	// plaintext base over a serving TLS template (issue #555): the
	// node workload is DROPPED from the pass, the live object stays
	// untouched, and the error reaches the operand pass.
	cl := fake.NewClientBuilder().WithScheme(config.Scheme).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*corev1.Secret); ok {
					return errors.New("nope")
				}
				return c.Create(ctx, obj, opts...)
			},
		}).Build()
	r := &Reconciler{Client: cl, Namespace: "kubusan-system"}
	ds := nodeDaemonSetFixture(t)
	other := nodeDaemonSetFixture(t)
	other.SetName("kubusan-lockd")

	got, err := r.applyNbdTLS(context.Background(), []*unstructured.Unstructured{other, ds}, nbdTLSGate{enabled: true})
	if err == nil {
		t.Fatal("the secret error must reach the operand pass")
	}
	if !errors.Is(err, errNbdTLSSecretUnready) {
		t.Errorf("error %v must carry the Secret-unavailable cause", err)
	}
	for _, obj := range got {
		if isTuningTarget(obj) {
			t.Error("a failed secret ensure must drop the node workload from the pass, not hand back the plaintext base")
		}
	}
	if len(got) != 1 || got[0] != other {
		t.Errorf("the other operands must pass through untouched, got %d objects", len(got))
	}
}

func TestApplyNbdTLSInjectionFailureDropsNodeWorkload(t *testing.T) {
	t.Setenv(config.NbdTLSEnvVar, "enabled")
	// A malformed generated node manifest must NOT degrade to
	// applying the plaintext base (issue #555): the injection error
	// drops the node workload and reaches the pass.
	ds := nodeDaemonSetFixture(t)
	unstructured.RemoveNestedField(ds.Object, "spec", "template", "spec", "initContainers")
	r := newTLSTestReconciler()

	got, err := r.applyNbdTLS(context.Background(), []*unstructured.Unstructured{ds}, nbdTLSGate{enabled: true})
	if err == nil {
		t.Fatal("the injection error must reach the operand pass")
	}
	if !errors.Is(err, errNbdTLSInjectionFailed) {
		t.Errorf("error %v must carry the injection cause", err)
	}
	for _, obj := range got {
		if isTuningTarget(obj) {
			t.Error("a failed injection must drop the node workload from the pass")
		}
	}
}

func TestApplyNbdTLSUncertainGateDropsNodeWorkload(t *testing.T) {
	t.Setenv(config.NbdTLSEnvVar, "")
	// An unresolved gate is neither enabled nor disabled: neither
	// injecting nor reverting may run — the node workload leaves the
	// pass entirely so the live object keeps its last confirmed form
	// (issue #555).
	ds := nodeDaemonSetFixture(t)
	other := nodeDaemonSetFixture(t)
	other.SetName("kubusan-lockd")
	r := newTLSTestReconciler()

	got, err := r.applyNbdTLS(context.Background(), []*unstructured.Unstructured{other, ds}, nbdTLSGate{uncertain: true})
	if err != nil {
		t.Fatalf("applyNbdTLS: %v", err)
	}
	for _, obj := range got {
		if isTuningTarget(obj) {
			t.Error("an uncertain gate must drop the node workload from the pass")
		}
	}
	if len(got) != 1 || got[0] != other {
		t.Errorf("the other operands must pass through untouched (same pointers), got %d objects", len(got))
	}
	// No key material gets minted for a gate nobody resolved.
	secret := &corev1.Secret{}
	if err := r.Client.Get(context.Background(),
		client.ObjectKey{Namespace: r.Namespace, Name: config.NbdTLSSecretName}, secret); err == nil {
		t.Error("an uncertain gate must not create key material")
	}
}

func TestEnsureNbdTLSSecretNeverOverwrites(t *testing.T) {
	t.Setenv(config.NbdTLSEnvVar, "enabled")
	keep := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "kubusan-system", Name: config.NbdTLSSecretName,
			Labels: map[string]string{ManagedLabel: ManagedValue},
		},
		Data: map[string][]byte{"marker": []byte("pre-existing")},
	}
	r := newTLSTestReconciler(keep)

	if err := r.ensureNbdTLSSecret(context.Background()); err != nil {
		t.Fatalf("ensureNbdTLSSecret: %v", err)
	}
	got := &corev1.Secret{}
	if err := r.Client.Get(context.Background(),
		client.ObjectKey{Namespace: r.Namespace, Name: config.NbdTLSSecretName}, got); err != nil {
		t.Fatal(err)
	}
	if string(got.Data["marker"]) != "pre-existing" {
		t.Error("ensure must not rewrite existing key material (rotation is delete-and-regenerate)")
	}
}

// forgeLegacyClientCert re-signs a v0.23.0-style client pair — CN plus
// an Organization RDN — under the CA carried by data, reproducing the
// subject the qemu authz-list denied on every attach (issue #428).
func forgeLegacyClientCert(t *testing.T, data map[string][]byte) map[string][]byte {
	t.Helper()
	caCert := parseCertPEM(t, data[nbdTLSCACertKey])
	caKey, ok := parseKeyPEM(t, data[nbdTLSCAKeyKey]).(*ecdsa.PrivateKey)
	if !ok {
		t.Fatal("stored CA key is not ECDSA")
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), crand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial, err := newSerial()
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: config.NbdTLSClientCommonName, Organization: []string{nbdTLSOrganization}},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(crand.Reader, tmpl, caCert, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]byte{}
	maps.Copy(out, data)
	out[nbdTLSClientCertKey] = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	out[nbdTLSClientKeyKey] = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyPEM})
	return out
}

func TestClientNeedsRerotate(t *testing.T) {
	good, err := generateNbdTLSMaterials()
	if err != nil {
		t.Fatal(err)
	}
	if clientNeedsRerotate(good) {
		t.Error("the freshly generated client certificate must not demand re-rotation")
	}
	if !clientNeedsRerotate(forgeLegacyClientCert(t, good)) {
		t.Error("the v0.23.0 subject (CN plus Organization) must demand re-rotation")
	}
	if clientNeedsRerotate(map[string][]byte{"marker": []byte("not a certificate")}) {
		t.Error("unparseable foreign material must stay untouched")
	}
	if clientNeedsRerotate(nil) {
		t.Error("a Secret without client.crt must stay untouched")
	}
}

// The whole point of #428: an already-installed Secret with the legacy
// subject must be healed WITHOUT touching the CA or server halves (the
// running q-s-d holds those in memory).
func TestEnsureNbdTLSSecretReRotatesLegacyClient(t *testing.T) {
	t.Setenv(config.NbdTLSEnvVar, "enabled")
	good, err := generateNbdTLSMaterials()
	if err != nil {
		t.Fatal(err)
	}
	legacy := forgeLegacyClientCert(t, good)
	existing := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "kubusan-system", Name: config.NbdTLSSecretName,
			Labels: map[string]string{ManagedLabel: ManagedValue},
		},
		Data: legacy,
	}
	r := newTLSTestReconciler(existing)

	if err := r.ensureNbdTLSSecret(context.Background()); err != nil {
		t.Fatalf("ensureNbdTLSSecret: %v", err)
	}
	got := &corev1.Secret{}
	if err := r.Client.Get(context.Background(),
		client.ObjectKey{Namespace: r.Namespace, Name: config.NbdTLSSecretName}, got); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.Data[nbdTLSCACertKey], legacy[nbdTLSCACertKey]) ||
		!bytes.Equal(got.Data[nbdTLSCAKeyKey], legacy[nbdTLSCAKeyKey]) ||
		!bytes.Equal(got.Data[nbdTLSServerCertKey], legacy[nbdTLSServerCertKey]) ||
		!bytes.Equal(got.Data[nbdTLSServerKeyKey], legacy[nbdTLSServerKeyKey]) {
		t.Error("re-rotation must not touch the CA or server halves (q-s-d caches them until restart)")
	}
	healed := parseCertPEM(t, got.Data[nbdTLSClientCertKey])
	if healed.Subject.CommonName != config.NbdTLSClientCommonName {
		t.Errorf("healed CN = %q, want %q", healed.Subject.CommonName, config.NbdTLSClientCommonName)
	}
	if len(healed.Subject.Organization) != 0 {
		t.Errorf("healed subject must carry no Organization: %v", healed.Subject.Organization)
	}
	caPool := x509.NewCertPool()
	caPool.AddCert(parseCertPEM(t, got.Data[nbdTLSCACertKey]))
	if _, err := healed.Verify(x509.VerifyOptions{Roots: caPool, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}}); err != nil {
		t.Errorf("healed client certificate must verify against the UNCHANGED CA: %v", err)
	}
	if clientNeedsRerotate(got.Data) {
		t.Error("second ensure pass must find the Secret healthy (idempotence)")
	}
}

// recordingSink collects every log line emitted while it is installed.
type recordingSink struct {
	mu    sync.Mutex
	lines []string
}

func (s *recordingSink) Init(logr.RuntimeInfo)                  {}
func (s *recordingSink) Enabled(int) bool                       { return true }
func (s *recordingSink) WithValues(...interface{}) logr.LogSink { return s }
func (s *recordingSink) WithName(string) logr.LogSink           { return s }
func (s *recordingSink) Error(err error, msg string, kv ...interface{}) {
	s.record(append([]any{msg}, kv...)...)
}
func (s *recordingSink) Info(_ int, msg string, kv ...interface{}) {
	s.record(append([]any{msg}, kv...)...)
}
func (s *recordingSink) record(parts ...interface{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lines = append(s.lines, fmt.Sprint(parts...))
}

// Key material stays out of the logs (docs/13: secret, events and CR
// status never carry it).  The operand pass logs through
// log.FromContext, so a recording sink on the context captures
// everything applyNbdTLS can say.
func TestNbdTLSKeyMaterialNeverLogged(t *testing.T) {
	t.Setenv(config.NbdTLSEnvVar, "enabled")
	sink := &recordingSink{}
	ctx := log.IntoContext(context.Background(), logr.New(sink))
	r := newTLSTestReconciler()

	_, err := r.applyNbdTLS(ctx, []*unstructured.Unstructured{nodeDaemonSetFixture(t)}, nbdTLSGate{enabled: true})
	if err != nil {
		t.Fatalf("applyNbdTLS: %v", err)
	}
	secret := &corev1.Secret{}
	if err := r.Client.Get(ctx,
		client.ObjectKey{Namespace: r.Namespace, Name: config.NbdTLSSecretName}, secret); err != nil {
		t.Fatal(err)
	}
	all := strings.Join(sink.lines, "\n")
	if strings.Contains(all, "PRIVATE KEY") {
		t.Error("private key material reached the logs")
	}
	for key, value := range secret.Data {
		if !strings.HasSuffix(key, ".key") {
			continue
		}
		if strings.Contains(all, string(value)) {
			t.Errorf("secret value %q reached the logs", key)
		}
	}
	// Sanity on the capture itself: the creation must have been logged
	// (name only), otherwise the assertions above are vacuous.
	if !strings.Contains(all, "created the cluster NBD TLS key material") {
		t.Error("the recording sink captured nothing — test is vacuous")
	}
}

// --- KubuSanConfig gate resolution (issue #442) --------------------------

// internalPresence answers discovery for the internal test package
// (the shared stubPresence lives in the external one).
type internalPresence struct{ byGroupVersion map[string][]string }

func (s internalPresence) ServerResourcesForGroupVersion(gv string) (*metav1.APIResourceList, error) {
	names, ok := s.byGroupVersion[gv]
	if !ok {
		return nil, fmt.Errorf("group version %q is not found", gv)
	}
	list := &metav1.APIResourceList{GroupVersion: gv}
	for _, n := range names {
		list.APIResources = append(list.APIResources, metav1.APIResource{Name: n})
	}
	return list, nil
}

func configPresence() internalPresence {
	return internalPresence{byGroupVersion: map[string][]string{
		"kubusan.io/v1alpha1": {"kubusanconfigs"},
	}}
}

func singleton() *v1alpha1.KubuSanConfig {
	return &v1alpha1.KubuSanConfig{
		ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.KubuSanConfigSingletonName, Generation: 3},
		Spec:       v1alpha1.KubuSanConfigSpec{NBDTLS: v1alpha1.NBDTLSxEnabled},
	}
}

// seedNodeWorkload plants a live node DaemonSet in a given transport
// state: wired (TLS-injected template) or plaintext base, operator-
// managed, generation 1, with either a fully rolled-out DaemonSet
// status or a pending one.  Neither envtest nor the fake client runs a
// DaemonSet controller, so the tests hand the controller's status the
// evidence the report demands (issue #555).
func seedNodeWorkload(t *testing.T, r *Reconciler, wired, rollout bool) {
	t.Helper()
	ds := nodeDaemonSetFixture(t)
	ds.SetNamespace(r.Namespace)
	if wired {
		if err := injectNbdTLS(ds); err != nil {
			t.Fatal(err)
		}
	}
	ds.SetLabels(map[string]string{ManagedLabel: ManagedValue})
	ds.SetGeneration(1)
	status := map[string]any{
		"observedGeneration":     int64(1),
		"desiredNumberScheduled": int64(2),
		"updatedNumberScheduled": int64(2),
		"numberUnavailable":      int64(0),
	}
	if !rollout {
		status["updatedNumberScheduled"] = int64(0)
	}
	if err := unstructured.SetNestedMap(ds.Object, status, "status"); err != nil {
		t.Fatal(err)
	}
	if err := r.Client.Create(context.Background(), ds); err != nil {
		t.Fatal(err)
	}
}

// setNodeRollout writes the DaemonSet controller's fleet numbers into
// the live node workload's status (the fake client and envtest serve
// the status subresource; neither runs the controller itself).
func setNodeRollout(t *testing.T, r *Reconciler, updated int64) {
	t.Helper()
	ds := &unstructured.Unstructured{}
	ds.SetGroupVersionKind(daemonSetGVK())
	if err := r.Client.Get(context.Background(),
		client.ObjectKey{Namespace: r.Namespace, Name: nodeDaemonSetName}, ds); err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedField(ds.Object, updated, "status", "updatedNumberScheduled"); err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedField(ds.Object, int64(0), "status", "numberUnavailable"); err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedField(ds.Object, ds.GetGeneration(), "status", "observedGeneration"); err != nil {
		t.Fatal(err)
	}
	if err := r.Client.SubResource("status").Update(context.Background(), ds); err != nil {
		t.Fatal(err)
	}
}

func getSingleton(t *testing.T, r *Reconciler) *v1alpha1.KubuSanConfig {
	t.Helper()
	got := &v1alpha1.KubuSanConfig{}
	if err := r.Client.Get(context.Background(),
		client.ObjectKeyFromObject(
			&v1alpha1.KubuSanConfig{ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.KubuSanConfigSingletonName}}), got); err != nil {
		t.Fatal(err)
	}
	return got
}

// wantCondition asserts one published condition's status and reason.
func wantCondition(t *testing.T, cfg *v1alpha1.KubuSanConfig, condType string,
	status metav1.ConditionStatus, reason string) {
	t.Helper()
	c := meta.FindStatusCondition(cfg.Status.Conditions, condType)
	if c == nil {
		t.Errorf("condition %s missing; have %+v", condType, cfg.Status.Conditions)
		return
	}
	if c.Status != status || c.Reason != reason {
		t.Errorf("condition %s = %s/%s, want %s/%s", condType, c.Status, c.Reason, status, reason)
	}
}

func TestResolveNbdTLSGatePrecedence(t *testing.T) {
	t.Run("environment override wins both ways", func(t *testing.T) {
		r := newTLSTestReconciler(singleton())
		r.APIPresence = configPresence()
		t.Setenv(config.NbdTLSEnvVar, "disabled")
		gate, err := r.resolveNbdTLSGate(context.Background())
		if err != nil {
			t.Fatalf("resolveNbdTLSGate: %v", err)
		}
		if gate.enabled || !gate.viaEnv {
			t.Errorf("gate = %+v, want the environment's disabled to shadow the CR's enabled", gate)
		}
		// The override must still find the singleton, or
		// reportNbdTLS refuses to publish and the GUI watches a
		// stale status forever (v0.24.0-rc2 acceptance finding).
		if !gate.crFound {
			t.Error("gate.crFound = false, want the shadowed singleton recorded for reporting")
		}
		// resolve+report round trip: the override reaches status.
		if err := r.reportNbdTLS(context.Background(), gate, nil); err != nil {
			t.Fatalf("reportNbdTLS: %v", err)
		}
		got := getSingleton(t, r)
		wantCondition(t, got, "Available", metav1.ConditionTrue, "EnvironmentOverride")
		if got.Status.EffectiveNBDTLS != v1alpha1.NBDTLSxDisabled {
			t.Errorf("effectiveNBDTLS = %q, want the override's disabled", got.Status.EffectiveNBDTLS)
		}
	})
	t.Run("CR enables without any environment", func(t *testing.T) {
		r := newTLSTestReconciler(singleton())
		r.APIPresence = configPresence()
		t.Setenv(config.NbdTLSEnvVar, "")
		gate, err := r.resolveNbdTLSGate(context.Background())
		if err != nil {
			t.Fatalf("resolveNbdTLSGate: %v", err)
		}
		if !gate.enabled || gate.viaEnv || !gate.crFound {
			t.Errorf("gate = %+v, want CR-driven enabled", gate)
		}
	})
	t.Run("absent CRD or CR stays disabled", func(t *testing.T) {
		t.Setenv(config.NbdTLSEnvVar, "")
		noCRD := newTLSTestReconciler(singleton())
		gate, err := noCRD.resolveNbdTLSGate(context.Background())
		if err != nil {
			t.Fatalf("an absent CRD must stay quiet, got error %v", err)
		}
		if gate.enabled || gate.uncertain {
			t.Errorf("gate = %+v, want quiet disabled, not an uncertain pass", gate)
		}
		noCR := newTLSTestReconciler()
		noCR.APIPresence = configPresence()
		gate, err = noCR.resolveNbdTLSGate(context.Background())
		if err != nil {
			t.Fatalf("an absent singleton must stay quiet, got error %v", err)
		}
		if gate.enabled || gate.crFound || gate.uncertain {
			t.Errorf("gate = %+v, want disabled and no singleton reported", gate)
		}
	})
}

// errorPresence answers every lookup with a genuine discovery failure
// (NOT a "not found", which means "absent" and stays quiet).
type errorPresence struct{}

func (errorPresence) ServerResourcesForGroupVersion(string) (*metav1.APIResourceList, error) {
	return nil, errors.New("the cached discovery refused to answer")
}

// TestResolveNbdTLSGateUncertainOnInputFailure is the #555 core: a
// transient read failure of a gate input must surface as reconciliation
// error and uncertainty — never as a silent flip toward plaintext (or
// toward TLS) on a guess.
func TestResolveNbdTLSGateUncertainOnInputFailure(t *testing.T) {
	t.Run("config read failure", func(t *testing.T) {
		t.Setenv(config.NbdTLSEnvVar, "")
		cl := fake.NewClientBuilder().WithScheme(config.Scheme).
			WithStatusSubresource(&v1alpha1.KubuSanConfig{}).
			WithObjects(singleton()).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*v1alpha1.KubuSanConfig); ok {
						return errors.New("etcdserver: request timed out")
					}
					return c.Get(ctx, key, obj, opts...)
				},
			}).Build()
		r := &Reconciler{Client: cl, Namespace: "kubusan-system", APIPresence: configPresence()}
		gate, err := r.resolveNbdTLSGate(context.Background())
		if err == nil {
			t.Fatal("a transient config read failure must surface as a reconciliation error")
		}
		if !gate.uncertain || gate.enabled {
			t.Errorf("gate = %+v, want the uncertain zero-value", gate)
		}
	})
	t.Run("discovery failure", func(t *testing.T) {
		t.Setenv(config.NbdTLSEnvVar, "")
		r := newTLSTestReconciler(singleton())
		r.APIPresence = errorPresence{}
		gate, err := r.resolveNbdTLSGate(context.Background())
		if err == nil {
			t.Fatal("a transient discovery failure must surface as a reconciliation error")
		}
		if !gate.uncertain {
			t.Errorf("gate = %+v, want uncertain", gate)
		}
	})
	t.Run("Forbidden is permanent RBAC, not uncertainty", func(t *testing.T) {
		// The least-privilege contract (TestOperandBootstrapLeastPrivilege):
		// an operand identity without sight of the CR must keep
		// converging the byte-identical default path, forever, without
		// stalling the whole pass on a permanent verdict.
		t.Setenv(config.NbdTLSEnvVar, "")
		denied := apierrors.NewForbidden(schema.GroupResource{
			Group:    v1alpha1.GroupVersion.Group,
			Resource: "kubusanconfigs",
		}, v1alpha1.KubuSanConfigSingletonName, errors.New("no kubusanconfigs grant"))
		cl := fake.NewClientBuilder().WithScheme(config.Scheme).
			WithObjects(singleton()).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*v1alpha1.KubuSanConfig); ok {
						return denied
					}
					return c.Get(ctx, key, obj, opts...)
				},
			}).Build()
		r := &Reconciler{Client: cl, Namespace: "kubusan-system", APIPresence: configPresence()}
		gate, err := r.resolveNbdTLSGate(context.Background())
		if err != nil || gate.uncertain {
			t.Errorf("gate = %+v, err = %v; Forbidden must stay quiet disabled (least-privilege install)", gate, err)
		}
		if gate.enabled || gate.crFound {
			t.Errorf("gate = %+v, want invisible-switch disabled", gate)
		}
	})
	t.Run("under an environment override the reads stay quiet", func(t *testing.T) {
		t.Setenv(config.NbdTLSEnvVar, "enabled")
		cl := fake.NewClientBuilder().WithScheme(config.Scheme).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*v1alpha1.KubuSanConfig); ok {
						return errors.New("etcdserver: request timed out")
					}
					return c.Get(ctx, key, obj, opts...)
				},
			}).Build()
		r := &Reconciler{Client: cl, Namespace: "kubusan-system", APIPresence: configPresence()}
		gate, err := r.resolveNbdTLSGate(context.Background())
		if err != nil || gate.uncertain {
			t.Errorf("gate = %+v, err = %v; the environment decides, a shadowed read may not stall the pass",
				gate, err)
		}
		if !gate.enabled || !gate.viaEnv {
			t.Errorf("gate = %+v, want the environment's enabled", gate)
		}
		r.APIPresence = errorPresence{}
		if gate, err = r.resolveNbdTLSGate(context.Background()); err != nil || gate.uncertain || !gate.enabled {
			t.Errorf("gate = %+v, err = %v; same under a discovery failure", gate, err)
		}
	})
}

// TestResolveNbdTLSGateCarriesProvenance pins issue #555 point 5: the
// gate carries the UID and generation of the singleton it was read
// from, and the report stamps THAT generation — never whatever a later
// re-read happens to show.
func TestResolveNbdTLSGateCarriesProvenance(t *testing.T) {
	t.Setenv(config.NbdTLSEnvVar, "")
	cfg := singleton()
	cfg.UID = types.UID("singleton-uid-1")
	r := newTLSTestReconciler(cfg)
	r.APIPresence = configPresence()

	gate, err := r.resolveNbdTLSGate(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if gate.uid != cfg.UID || gate.generation != cfg.Generation {
		t.Errorf("gate provenance = %q/%d, want %q/%d", gate.uid, gate.generation, cfg.UID, cfg.Generation)
	}
	if err := r.reportNbdTLS(context.Background(), gate, nil); err != nil {
		t.Fatalf("reportNbdTLS: %v", err)
	}
	got := getSingleton(t, r)
	if got.Status.ObservedGeneration != gate.generation {
		t.Errorf("observedGeneration = %d, want the gate's %d", got.Status.ObservedGeneration, gate.generation)
	}
	c := meta.FindStatusCondition(got.Status.Conditions, "Available")
	if c == nil || c.ObservedGeneration != gate.generation {
		t.Errorf("Available = %+v, want ObservedGeneration %d", c, gate.generation)
	}

	// A mid-pass delete+recreate (same name, different UID): the report
	// refuses to stamp the new object with the old object's read.
	recreated := singleton()
	recreated.UID = types.UID("singleton-uid-2")
	recreated.ResourceVersion = ""
	if err := r.Client.Delete(context.Background(), getSingleton(t, r)); err != nil {
		t.Fatal(err)
	}
	if err := r.Client.Create(context.Background(), recreated); err != nil {
		t.Fatal(err)
	}
	if err := r.reportNbdTLS(context.Background(), gate, nil); err != nil {
		t.Fatalf("reportNbdTLS over a recreated singleton: %v", err)
	}
	got = getSingleton(t, r)
	if got.Status.ObservedGeneration != 0 || got.Status.EffectiveNBDTLS != "" {
		t.Errorf("the recreated singleton inherited the old pass's status: %+v", got.Status)
	}
}

func TestReportNbdTLS(t *testing.T) {
	// gateFor mirrors what a resolved CR-driven pass hands the report.
	gateFor := func(cfg *v1alpha1.KubuSanConfig, enabled bool) nbdTLSGate {
		return nbdTLSGate{enabled: enabled, crFound: true, uid: cfg.UID, generation: cfg.Generation}
	}

	t.Run("CR-driven pass publishes Reconciled only with rollout evidence", func(t *testing.T) {
		cfg := singleton()
		r := newTLSTestReconciler(cfg)
		r.APIPresence = configPresence()
		t.Setenv(config.NbdTLSEnvVar, "")
		seedNodeWorkload(t, r, true, false) // wired, rollout pending

		if err := r.reportNbdTLS(context.Background(), gateFor(cfg, true), nil); err != nil {
			t.Fatalf("reportNbdTLS: %v", err)
		}
		got := getSingleton(t, r)
		wantCondition(t, got, "Available", metav1.ConditionTrue, "Reconciled")
		wantCondition(t, got, nbdTLSAppliedCondition, metav1.ConditionTrue, "Applied")
		wantCondition(t, got, nbdTLSReadyCondition, metav1.ConditionFalse, "RolloutPending")
		if got.Status.EffectiveNBDTLS == v1alpha1.NBDTLSxEnabled {
			t.Error("effectiveNBDTLS must not report Enabled before the rollout proves it (issue #555)")
		}
		if got.Status.ObservedGeneration != cfg.Generation {
			t.Errorf("observedGeneration = %d, want %d", got.Status.ObservedGeneration, cfg.Generation)
		}

		// The DaemonSet controller catches up (tests play its role):
		// the next pass proves Enabled.
		setNodeRollout(t, r, 2)
		if err := r.reportNbdTLS(context.Background(), gateFor(cfg, true), nil); err != nil {
			t.Fatalf("second reportNbdTLS: %v", err)
		}
		got = getSingleton(t, r)
		if got.Status.EffectiveNBDTLS != v1alpha1.NBDTLSxEnabled {
			t.Errorf("effectiveNBDTLS = %q, want enabled once the rollout is proven", got.Status.EffectiveNBDTLS)
		}
		wantCondition(t, got, nbdTLSReadyCondition, metav1.ConditionTrue, "RolloutObserved")

		// Steady state writes nothing (no event spam every 60 s).
		rvBefore := got.ResourceVersion
		if err := r.reportNbdTLS(context.Background(), gateFor(cfg, true), nil); err != nil {
			t.Fatalf("steady-state reportNbdTLS: %v", err)
		}
		if again := getSingleton(t, r); again.ResourceVersion != rvBefore {
			t.Errorf("steady state rewrote the object (%s -> %s), want no status write at all",
				rvBefore, again.ResourceVersion)
		}
	})

	t.Run("disable keeps the last confirmed Enabled through a pending plaintext rollout", func(t *testing.T) {
		cfg := singleton()
		cfg.Status.EffectiveNBDTLS = v1alpha1.NBDTLSxEnabled // confirmed serving TLS
		r := newTLSTestReconciler(cfg)
		r.APIPresence = configPresence()
		t.Setenv(config.NbdTLSEnvVar, "")
		seedNodeWorkload(t, r, false, false) // plaintext applied, pods still rolling

		if err := r.reportNbdTLS(context.Background(), gateFor(cfg, false), nil); err != nil {
			t.Fatalf("reportNbdTLS: %v", err)
		}
		got := getSingleton(t, r)
		wantCondition(t, got, nbdTLSAppliedCondition, metav1.ConditionTrue, "Applied")
		wantCondition(t, got, nbdTLSReadyCondition, metav1.ConditionFalse, "RolloutPending")
		if got.Status.EffectiveNBDTLS != v1alpha1.NBDTLSxEnabled {
			t.Errorf("effectiveNBDTLS = %q; while TLS pods still serve, the last confirmed value must stand",
				got.Status.EffectiveNBDTLS)
		}
	})

	t.Run("absent workload reports disabled honestly", func(t *testing.T) {
		cfg := singleton()
		r := newTLSTestReconciler(cfg)
		r.APIPresence = configPresence()
		t.Setenv(config.NbdTLSEnvVar, "")
		if err := r.reportNbdTLS(context.Background(), gateFor(cfg, true), nil); err != nil {
			t.Fatalf("reportNbdTLS: %v", err)
		}
		got := getSingleton(t, r)
		wantCondition(t, got, nbdTLSAppliedCondition, metav1.ConditionFalse, "WorkloadAbsent")
		if got.Status.EffectiveNBDTLS != v1alpha1.NBDTLSxDisabled {
			t.Errorf("effectiveNBDTLS = %q, want disabled: nothing serves the data path", got.Status.EffectiveNBDTLS)
		}
	})

	t.Run("a deferred pass names its cause and keeps the effective value", func(t *testing.T) {
		cfg := singleton()
		cfg.Status.EffectiveNBDTLS = v1alpha1.NBDTLSxEnabled // confirmed serving TLS
		r := newTLSTestReconciler(cfg)
		r.APIPresence = configPresence()
		t.Setenv(config.NbdTLSEnvVar, "")
		seedNodeWorkload(t, r, true, true) // serving TLS, proven rolled out
		nodeErr := fmt.Errorf("%w: ensuring the NBD TLS secret: %w", errNbdTLSSecretUnready, errors.New("nope"))

		if err := r.reportNbdTLS(context.Background(), gateFor(cfg, true), nodeErr); err != nil {
			t.Fatalf("reportNbdTLS: %v", err)
		}
		got := getSingleton(t, r)
		wantCondition(t, got, nbdTLSAppliedCondition, metav1.ConditionFalse, "SecretUnavailable")
		wantCondition(t, got, nbdTLSReadyCondition, metav1.ConditionFalse, "NotApplied")
		if got.Status.EffectiveNBDTLS != v1alpha1.NBDTLSxEnabled {
			t.Errorf("effectiveNBDTLS = %q, want the last confirmed value preserved while TLS serves",
				got.Status.EffectiveNBDTLS)
		}
	})

	t.Run("an uncertain pass publishes Unknowns and touches nothing else", func(t *testing.T) {
		cfg := singleton()
		cfg.Status.EffectiveNBDTLS = v1alpha1.NBDTLSxEnabled
		cfg.Status.ObservedGeneration = 2 // gate read before the spec moved
		meta.SetStatusCondition(&cfg.Status.Conditions, metav1.Condition{
			Type: "Available", Status: metav1.ConditionTrue, Reason: "Reconciled", ObservedGeneration: 2,
		})
		r := newTLSTestReconciler(cfg)
		r.APIPresence = configPresence()
		t.Setenv(config.NbdTLSEnvVar, "")
		seedNodeWorkload(t, r, true, true)

		if err := r.reportNbdTLS(context.Background(), nbdTLSGate{uncertain: true}, nil); err != nil {
			t.Fatalf("reportNbdTLS: %v", err)
		}
		got := getSingleton(t, r)
		wantCondition(t, got, "Available", metav1.ConditionUnknown, "InputUncertain")
		wantCondition(t, got, nbdTLSAppliedCondition, metav1.ConditionUnknown, "InputUncertain")
		wantCondition(t, got, nbdTLSReadyCondition, metav1.ConditionUnknown, "InputUncertain")
		if got.Status.EffectiveNBDTLS != v1alpha1.NBDTLSxEnabled {
			t.Errorf("effectiveNBDTLS = %q, want the last confirmed value", got.Status.EffectiveNBDTLS)
		}
		if got.Status.ObservedGeneration != 2 {
			t.Errorf("observedGeneration = %d, want the previous stamp 2 to stand (nothing was converged)",
				got.Status.ObservedGeneration)
		}
	})

	t.Run("environment override is named in the condition", func(t *testing.T) {
		cfg := singleton()
		r := newTLSTestReconciler(cfg)
		r.APIPresence = configPresence()
		t.Setenv(config.NbdTLSEnvVar, "disabled")
		gate := gateFor(cfg, false)
		gate.viaEnv = true
		if err := r.reportNbdTLS(context.Background(), gate, nil); err != nil {
			t.Fatalf("reportNbdTLS: %v", err)
		}
		got := getSingleton(t, r)
		if got.Status.EffectiveNBDTLS != v1alpha1.NBDTLSxDisabled {
			t.Errorf("effectiveNBDTLS = %q, want the override's disabled", got.Status.EffectiveNBDTLS)
		}
		wantCondition(t, got, "Available", metav1.ConditionTrue, "EnvironmentOverride")
	})

	t.Run("absent singleton reports nothing", func(t *testing.T) {
		r := newTLSTestReconciler()
		if err := r.reportNbdTLS(context.Background(), nbdTLSGate{}, nil); err != nil {
			t.Fatalf("reportNbdTLS: %v", err)
		}
	})
}
