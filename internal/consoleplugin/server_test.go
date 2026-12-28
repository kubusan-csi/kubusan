// SPDX-License-Identifier: Apache-2.0

package consoleplugin

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// semverLike accepts the versions the SDK-generated manifest carries
// (release versions and the checked-in dev stamp 0.0.0-dev).
var semverLike = regexp.MustCompile(`^\d+\.\d+\.\d+([-.+][0-9A-Za-z.-]+)?$`)

func TestMain(m *testing.M) {
	log.SetLogger(logr.Discard())
	os.Exit(m.Run())
}

// selfSignedCert builds a throwaway leaf with the given serial so a
// reload can be identified by the serial it swapped in.
func selfSignedCert(t *testing.T, serial int64) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		Subject:      pkix.Name{CommonName: "kubusan-console-plugin.kubusan-system.svc"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		DNSNames:     []string{"kubusan-console-plugin.kubusan-system.svc"},
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatalf("X509KeyPair: %v", err)
	}
	return cert
}

func writeCertPair(t *testing.T, dir string, cert tls.Certificate) {
	t.Helper()
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]})
	if err := os.WriteFile(filepath.Join(dir, certFile), certPEM, 0o600); err != nil {
		t.Fatalf("write crt: %v", err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
	if err != nil {
		t.Fatalf("marshal private key: %v", err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	if err := os.WriteFile(filepath.Join(dir, keyFile), keyPEM, 0o600); err != nil {
		t.Fatalf("write key: %v", err)
	}
}

// pluginManifest mirrors the fields of the SDK-generated
// plugin-manifest.json that the console 4.22 loader depends on.
type pluginManifest struct {
	Name               string              `json:"name"`
	Version            string              `json:"version"`
	RegistrationMethod string              `json:"registrationMethod"`
	BaseURL            string              `json:"baseURL"`
	LoadScripts        []string            `json:"loadScripts"`
	BuildHash          string              `json:"buildHash"`
	Dependencies       map[string]string   `json:"dependencies"`
	Extensions         []manifestExtension `json:"extensions"`
}

// manifestExtension is one contribution entry; named so the assert
// helpers can pass entries around and stay inside the gocyclo budget
// as contributions grow.
type manifestExtension struct {
	Type       string `json:"type"`
	Properties struct {
		Title string `json:"title"`
		Model struct {
			Group   string `json:"group"`
			Version string `json:"version"`
			Plural  string `json:"plural"`
			Kind    string `json:"kind"`
		} `json:"model"`
		Component struct {
			CodeRef string `json:"$codeRef"`
		} `json:"component"`
		Resources struct {
			CodeRef string `json:"$codeRef"`
		} `json:"resources"`
		URL   string `json:"url"`
		Fetch struct {
			CodeRef string `json:"$codeRef"`
		} `json:"fetch"`
		HealthHandler struct {
			CodeRef string `json:"$codeRef"`
		} `json:"healthHandler"`
		GetUtilizationQuery struct {
			CodeRef string `json:"$codeRef"`
		} `json:"getUtilizationQuery"`
		GetTotalQuery struct {
			CodeRef string `json:"$codeRef"`
		} `json:"getTotalQuery"`
		Humanize struct {
			CodeRef string `json:"$codeRef"`
		} `json:"humanize"`
		ID      string `json:"id"`
		GroupID string `json:"groupId"`
		Label   string `json:"label"`
		Field   struct {
			Type      string `json:"type"`
			Component struct {
				CodeRef string `json:"$codeRef"`
			} `json:"component"`
		} `json:"field"`
		ReadAccessReview  []map[string]string `json:"readAccessReview"`
		WriteAccessReview []map[string]string `json:"writeAccessReview"`
	} `json:"properties"`
}

// fetchManifest GETs the manifest and decodes it, asserting the
// media type the console bridge expects.
func fetchManifest(t *testing.T, client *http.Client, srvURL string) pluginManifest {
	t.Helper()
	resp, err := client.Get(srvURL + "/plugin-manifest.json")
	if err != nil {
		t.Fatalf("GET /plugin-manifest.json: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("manifest status = %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Type"); got != "application/json" {
		t.Fatalf("manifest Content-Type = %q, want application/json", got)
	}
	var manifest pluginManifest
	if err := json.NewDecoder(resp.Body).Decode(&manifest); err != nil {
		t.Fatalf("decode manifest: %v", err)
	}
	return manifest
}

// assertLoadScripts fetches every loadScripts entry: this is the
// request chain the old hand-written manifest never made it far
// enough to issue (issue #385).
func assertLoadScripts(t *testing.T, client *http.Client, srvURL string, scripts []string) {
	t.Helper()
	for _, script := range scripts {
		scriptPath := "/" + strings.TrimPrefix(script, "/")
		resp, err := client.Get(srvURL + scriptPath)
		if err != nil {
			t.Fatalf("GET %s: %v", scriptPath, err)
		}
		body, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			t.Fatalf("read %s: %v", scriptPath, readErr)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", scriptPath, resp.StatusCode)
		}
		if got := resp.Header.Get("Content-Type"); got != "application/javascript" {
			t.Fatalf("%s Content-Type = %q, want application/javascript", scriptPath, got)
		}
		// The federation container registers its chunks under the
		// webpackChunk global; a wrong file cannot pass for it.
		if !bytes.Contains(body, []byte("webpackChunk")) {
			t.Fatalf("%s does not look like the webpack federation entry", scriptPath)
		}
	}
}

// assertManifestExtensions checks the contribution list the console
// loader will register: exactly the create form (issue #379), the
// Overview status provider (issue #435 phase A), the capacity tile
// (issue #435 phase B) and the NBD TLS cluster-configuration toggle
// (issue #442), each wired to the exposedModules keys of
// consoleplugin/web/package.json.  A helper keeps the parent test
// inside the gocyclo budget as contributions grow.
func assertManifestExtensions(t *testing.T, manifest pluginManifest) {
	t.Helper()
	if len(manifest.Extensions) != 5 {
		t.Fatalf("want five extensions (create form + overview health + utilization + config group + TLS item), got %d", len(manifest.Extensions))
	}
	var createForm, overviewHealth, utilization, group, tlsItem int
	for _, ext := range manifest.Extensions {
		switch ext.Type {
		case "console.resource/create":
			createForm++
			if ext.Properties.Model.Kind != "KubuSanStorage" ||
				ext.Properties.Model.Group != "kubusan.io" ||
				ext.Properties.Model.Version != "v1alpha1" ||
				ext.Properties.Model.Plural != "kubusanstorages" {
				t.Fatalf("extension model = %+v, want kubusan.io/v1alpha1 KubuSanStorage/kubusanstorages",
					ext.Properties.Model)
			}
			if ext.Properties.Component.CodeRef != "deviceForm" {
				t.Fatalf("$codeRef = %q, want deviceForm", ext.Properties.Component.CodeRef)
			}
		case "console.dashboards/overview/health/url":
			overviewHealth++
			// The URL variant is deliberate: alert severities can only
			// reach the status-card icon through a custom fetch (the
			// resource variant never sees Prometheus in console 4.23).
			if ext.Properties.URL == "" {
				t.Fatal("health url subsystem lacks the proxied storages URL")
			}
			if ext.Properties.Fetch.CodeRef != "overviewHealthFetch" {
				t.Fatalf("health fetch $codeRef = %q, want overviewHealthFetch", ext.Properties.Fetch.CodeRef)
			}
			if ext.Properties.HealthHandler.CodeRef != "overviewHealthHandler" {
				t.Fatalf("health healthHandler $codeRef = %q, want overviewHealthHandler", ext.Properties.HealthHandler.CodeRef)
			}
		case "console.cluster-overview/utilization-item":
			utilization++
			// The capacity tile names its two PromQL providers and
			// its bytes humanizer.
			if ext.Properties.Title != "KubuSAN storage" {
				t.Fatalf("utilization title = %q, want KubuSAN storage", ext.Properties.Title)
			}
			if ext.Properties.GetUtilizationQuery.CodeRef != "storageUtilizationQuery" {
				t.Fatalf("utilization query $codeRef = %q, want storageUtilizationQuery", ext.Properties.GetUtilizationQuery.CodeRef)
			}
			if ext.Properties.GetTotalQuery.CodeRef != "storageTotalQuery" {
				t.Fatalf("utilization total $codeRef = %q, want storageTotalQuery", ext.Properties.GetTotalQuery.CodeRef)
			}
			if ext.Properties.Humanize.CodeRef != "humanizeBytes" {
				t.Fatalf("utilization humanize $codeRef = %q, want humanizeBytes", ext.Properties.Humanize.CodeRef)
			}
		case "console.cluster-configuration/group":
			group++
			if ext.Properties.ID != "kubusan" || ext.Properties.Label != "KubuSAN" {
				t.Fatalf("configuration group = %q/%q, want kubusan/KubuSAN",
					ext.Properties.ID, ext.Properties.Label)
			}
		case "console.cluster-configuration/item":
			tlsItem++
			assertClusterConfigItem(t, ext)
		default:
			t.Fatalf("unexpected extension type %q", ext.Type)
		}
	}
	if createForm != 1 || overviewHealth != 1 || utilization != 1 || group != 1 || tlsItem != 1 {
		t.Fatalf("want exactly one create form, overview health, utilization, configuration group and TLS item, got %d, %d, %d, %d and %d",
			createForm, overviewHealth, utilization, group, tlsItem)
	}
}

// assertClusterConfigItem pins the NBD TLS toggle (issue #442): it
// names its group, writes through a custom component and declares
// both access reviews - the console then renders read-only/disabled
// for users who cannot update kubusanconfigs.
func assertClusterConfigItem(t *testing.T, ext manifestExtension) {
	t.Helper()
	if ext.Properties.GroupID != "kubusan" {
		t.Fatalf("configuration item groupId = %q, want kubusan", ext.Properties.GroupID)
	}
	if ext.Properties.Label != "NBD data path TLS" {
		t.Fatalf("configuration item label = %q, want NBD data path TLS", ext.Properties.Label)
	}
	if ext.Properties.Field.Type != "custom" {
		t.Fatalf("configuration item field type = %q, want custom", ext.Properties.Field.Type)
	}
	if ext.Properties.Field.Component.CodeRef != "nbdTlsField" {
		t.Fatalf("configuration item $codeRef = %q, want nbdTlsField", ext.Properties.Field.Component.CodeRef)
	}
	if len(ext.Properties.ReadAccessReview) != 1 || len(ext.Properties.WriteAccessReview) != 1 {
		t.Fatalf("configuration item access reviews = %v / %v, want one each",
			ext.Properties.ReadAccessReview, ext.Properties.WriteAccessReview)
	}
}

func TestServerServesManifestAndAssets(t *testing.T) {
	handler, err := NewHandler()
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	srv := httptest.NewTLSServer(handler)
	defer srv.Close()
	client := srv.Client() // trusts the httptest cert

	t.Run("healthz", func(t *testing.T) {
		resp, err := client.Get(srv.URL + "/healthz")
		if err != nil {
			t.Fatalf("GET /healthz: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("healthz status = %d, want 200", resp.StatusCode)
		}
	})

	t.Run("plugin manifest is JSON and wires the create form", func(t *testing.T) {
		manifest := fetchManifest(t, client, srv.URL)
		// The console 4.22 loader discards manifests without the
		// webpack Module-Federation fields (issue #385 — the exact
		// failure mode of the old hand-written manifest).
		if manifest.Name != "kubusan" {
			t.Fatalf("manifest name = %q, want kubusan", manifest.Name)
		}
		if manifest.RegistrationMethod != "callback" {
			t.Fatalf("registrationMethod = %q, want callback", manifest.RegistrationMethod)
		}
		if manifest.BaseURL == "" {
			t.Fatal("manifest lacks baseURL")
		}
		if len(manifest.LoadScripts) == 0 {
			t.Fatal("manifest lacks loadScripts")
		}
		if manifest.BuildHash == "" {
			t.Fatal("manifest lacks buildHash")
		}
		if !semverLike.MatchString(manifest.Version) {
			t.Fatalf("manifest version %q is not semver-like; the console loader needs it as the cache buster", manifest.Version)
		}
		if manifest.Dependencies["@console/pluginAPI"] == "" {
			t.Fatal("manifest lacks the @console/pluginAPI dependency pin")
		}
		assertManifestExtensions(t, manifest)
		assertLoadScripts(t, client, srv.URL, manifest.LoadScripts)
	})

	t.Run("index page", func(t *testing.T) {
		resp, err := client.Get(srv.URL + "/")
		if err != nil {
			t.Fatalf("GET /: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("index status = %d, want 200", resp.StatusCode)
		}
	})

	t.Run("path traversal cannot escape the embedded set", func(t *testing.T) {
		// Escaped dots survive client-side URL handling; the mux
		// decodes and cleans them, and the embedded fs then simply has
		// no such name.  Either way nothing outside assets/ is served.
		for _, path := range []string{
			"/%2e%2e/%2e%2e/etc/passwd",
			"/..%2f..%2fetc%2fpasswd",
			"/%2e%2e%2f%2e%2e%2finternal%2fconsoleplugin%2fserver.go",
		} {
			resp, err := client.Get(srv.URL + path)
			if err != nil {
				t.Fatalf("GET %s: %v", path, err)
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK || strings.Contains(string(body), "root:") {
				t.Fatalf("GET %s escaped the asset set (status %d)", path, resp.StatusCode)
			}
		}
	})
}

func TestCertWatcherReloadsSwappedPair(t *testing.T) {
	dir := t.TempDir()
	old := selfSignedCert(t, 1)
	writeCertPair(t, dir, old)

	src := &certSource{}
	cert, err := loadCertificate(dir)
	if err != nil {
		t.Fatalf("loadCertificate: %v", err)
	}
	src.set(&cert)
	w := &certWatcher{dir: dir, src: src, stamp: stampCertificate(dir)}

	if w.refresh() {
		t.Fatal("refresh with untouched files must be a no-op")
	}

	// CA rotation: both files move to a new pair.
	writeCertPair(t, dir, selfSignedCert(t, 2))
	if !w.refresh() {
		t.Fatal("refresh after rotation did not reload")
	}
	live, err := src.getCertificate(nil)
	if err != nil {
		t.Fatalf("getCertificate after reload: %v", err)
	}
	if live.Leaf == nil || live.Leaf.SerialNumber.Int64() != 2 {
		t.Fatalf("reloaded certificate is not the new one (leaf %+v)", live.Leaf)
	}

	// Half-written rotation (new crt, old key): keep serving the old
	// pair and retry on the next pass - do NOT swallow the stamp.
	fresh := selfSignedCert(t, 3)
	rotatedPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: fresh.Certificate[0]})
	if err := os.WriteFile(filepath.Join(dir, certFile), rotatedPEM, 0o600); err != nil {
		t.Fatalf("write rotated crt: %v", err)
	}
	if w.refresh() {
		t.Fatal("refresh must refuse a mismatched key pair")
	}
	live, err = src.getCertificate(nil)
	if err != nil {
		t.Fatalf("getCertificate during mismatch: %v", err)
	}
	if live.Leaf == nil || live.Leaf.SerialNumber.Int64() != 2 {
		t.Fatal("mismatched rotation replaced the live certificate")
	}
	writeCertPair(t, dir, fresh)
	if !w.refresh() {
		t.Fatal("refresh did not recover after the pair completed")
	}
	live, _ = src.getCertificate(nil)
	if live.Leaf == nil || live.Leaf.SerialNumber.Int64() != 3 {
		t.Fatal("recovery did not load the completed pair")
	}
}

func TestWaitForCertificate(t *testing.T) {
	t.Run("returns once the pair exists", func(t *testing.T) {
		dir := t.TempDir()
		writeCertPair(t, dir, selfSignedCert(t, 10))
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		cert, err := waitForCertificate(ctx, dir, time.Millisecond, 5*time.Millisecond)
		if err != nil {
			t.Fatalf("waitForCertificate with present pair: %v", err)
		}
		if len(cert.Certificate) == 0 {
			t.Fatal("empty certificate returned")
		}
	})

	t.Run("honours context timeout while files are missing", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		_, err := waitForCertificate(ctx, t.TempDir(), time.Millisecond, 5*time.Millisecond)
		if err == nil {
			t.Fatal("expected an error when the certificate never appears")
		}
	})

	t.Run("returns when the pair appears late", func(t *testing.T) {
		dir := t.TempDir()
		go func() {
			time.Sleep(50 * time.Millisecond)
			writeCertPair(t, dir, selfSignedCert(t, 11))
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := waitForCertificate(ctx, dir, time.Millisecond, 20*time.Millisecond); err != nil {
			t.Fatalf("waitForCertificate while waiting for the injector: %v", err)
		}
	})
}
