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
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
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

func TestApplyNbdTLSSecretFailureSuppressesInjection(t *testing.T) {
	t.Setenv(config.NbdTLSEnvVar, "enabled")
	// A Secret the pass cannot create must NOT leave the workload
	// pointing at credentials that do not exist (q-s-d would
	// crash-loop the node): the pass reports the error and defers.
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

	got, err := r.applyNbdTLS(context.Background(), []*unstructured.Unstructured{ds}, nbdTLSGate{enabled: true})
	if err == nil {
		t.Fatal("the secret error must reach the operand pass")
	}
	if got[0] != ds {
		t.Error("a failed secret ensure must leave the workload untouched")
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

func TestResolveNbdTLSGatePrecedence(t *testing.T) {
	t.Run("environment override wins both ways", func(t *testing.T) {
		r := newTLSTestReconciler(singleton())
		r.APIPresence = configPresence()
		t.Setenv(config.NbdTLSEnvVar, "disabled")
		gate := r.resolveNbdTLSGate(context.Background())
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
		if err := r.reportNbdTLS(context.Background(), gate); err != nil {
			t.Fatalf("reportNbdTLS: %v", err)
		}
		got := &v1alpha1.KubuSanConfig{}
		if err := r.Client.Get(context.Background(),
			client.ObjectKeyFromObject(singleton()), got); err != nil {
			t.Fatal(err)
		}
		cond := meta.FindStatusCondition(got.Status.Conditions, "Available")
		if cond == nil || cond.Reason != "EnvironmentOverride" {
			t.Errorf("Available = %+v, want reason EnvironmentOverride from the resolved gate", cond)
		}
		if got.Status.EffectiveNBDTLS != v1alpha1.NBDTLSxDisabled {
			t.Errorf("effectiveNBDTLS = %q, want the override's disabled", got.Status.EffectiveNBDTLS)
		}
	})
	t.Run("CR enables without any environment", func(t *testing.T) {
		r := newTLSTestReconciler(singleton())
		r.APIPresence = configPresence()
		t.Setenv(config.NbdTLSEnvVar, "")
		gate := r.resolveNbdTLSGate(context.Background())
		if !gate.enabled || gate.viaEnv || !gate.crFound {
			t.Errorf("gate = %+v, want CR-driven enabled", gate)
		}
	})
	t.Run("absent CRD or CR stays disabled", func(t *testing.T) {
		t.Setenv(config.NbdTLSEnvVar, "")
		noCRD := newTLSTestReconciler(singleton())
		if gate := noCRD.resolveNbdTLSGate(context.Background()); gate.enabled {
			t.Error("a cluster without the CRD must stay disabled, not resolve the CR")
		}
		noCR := newTLSTestReconciler()
		noCR.APIPresence = configPresence()
		if gate := noCR.resolveNbdTLSGate(context.Background()); gate.enabled || gate.crFound {
			t.Errorf("gate = %+v, want disabled and no singleton reported", gate)
		}
	})
}

func TestReportNbdTLS(t *testing.T) {
	t.Run("CR-driven pass publishes Reconciled", func(t *testing.T) {
		cfg := singleton()
		r := newTLSTestReconciler(cfg)
		r.APIPresence = configPresence()
		t.Setenv(config.NbdTLSEnvVar, "")
		if err := r.reportNbdTLS(context.Background(), nbdTLSGate{enabled: true, crFound: true}); err != nil {
			t.Fatalf("reportNbdTLS: %v", err)
		}
		got := &v1alpha1.KubuSanConfig{}
		if err := r.Client.Get(context.Background(),
			client.ObjectKeyFromObject(cfg), got); err != nil {
			t.Fatal(err)
		}
		if got.Status.EffectiveNBDTLS != v1alpha1.NBDTLSxEnabled {
			t.Errorf("effectiveNBDTLS = %q, want enabled", got.Status.EffectiveNBDTLS)
		}
		cond := meta.FindStatusCondition(got.Status.Conditions, "Available")
		if cond == nil || cond.Reason != "Reconciled" {
			t.Errorf("Available = %+v, want reason Reconciled", cond)
		}
		if got.Status.ObservedGeneration != got.Generation {
			t.Errorf("observedGeneration = %d, want %d", got.Status.ObservedGeneration, got.Generation)
		}
	})
	t.Run("environment override is named in the condition", func(t *testing.T) {
		cfg := singleton()
		r := newTLSTestReconciler(cfg)
		r.APIPresence = configPresence()
		t.Setenv(config.NbdTLSEnvVar, "disabled")
		if err := r.reportNbdTLS(context.Background(), nbdTLSGate{viaEnv: true, crFound: true}); err != nil {
			t.Fatalf("reportNbdTLS: %v", err)
		}
		got := &v1alpha1.KubuSanConfig{}
		if err := r.Client.Get(context.Background(),
			client.ObjectKeyFromObject(cfg), got); err != nil {
			t.Fatal(err)
		}
		if got.Status.EffectiveNBDTLS != v1alpha1.NBDTLSxDisabled {
			t.Errorf("effectiveNBDTLS = %q, want the override's disabled", got.Status.EffectiveNBDTLS)
		}
		cond := meta.FindStatusCondition(got.Status.Conditions, "Available")
		if cond == nil || cond.Reason != "EnvironmentOverride" {
			t.Errorf("Available = %+v, want reason EnvironmentOverride", cond)
		}
	})
	t.Run("steady state writes nothing", func(t *testing.T) {
		cfg := singleton()
		cfg.Status.EffectiveNBDTLS = v1alpha1.NBDTLSxEnabled
		cfg.Status.ObservedGeneration = cfg.Generation
		meta.SetStatusCondition(&cfg.Status.Conditions, metav1.Condition{
			Type: "Available", Status: metav1.ConditionTrue,
			Reason: "Reconciled", ObservedGeneration: cfg.Generation,
		})
		r := newTLSTestReconciler(cfg)
		r.APIPresence = configPresence()
		t.Setenv(config.NbdTLSEnvVar, "")
		if err := r.reportNbdTLS(context.Background(), nbdTLSGate{enabled: true, crFound: true}); err != nil {
			t.Fatalf("reportNbdTLS: %v", err)
		}
		got := &v1alpha1.KubuSanConfig{}
		if err := r.Client.Get(context.Background(),
			client.ObjectKeyFromObject(cfg), got); err != nil {
			t.Fatal(err)
		}
		if got.ResourceVersion != cfg.ResourceVersion {
			t.Errorf("steady state rewrote the object (%s -> %s), want no status write at all",
				cfg.ResourceVersion, got.ResourceVersion)
		}
	})
	t.Run("absent singleton reports nothing", func(t *testing.T) {
		r := newTLSTestReconciler()
		if err := r.reportNbdTLS(context.Background(), nbdTLSGate{}); err != nil {
			t.Fatalf("reportNbdTLS: %v", err)
		}
	})
}
