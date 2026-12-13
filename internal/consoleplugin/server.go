// SPDX-License-Identifier: Apache-2.0

// Package consoleplugin serves the OpenShift Console dynamic plugin
// assets (issues #356, #385): the webpack Module-Federation build of
// consoleplugin/web plus a static index, all compiled into the
// operator binary.  The Console (not the browser directly) fetches
// these assets, so the server needs no authentication layer; the form
// talks to the API server through the console proxy with the
// signed-in user's token, which is why this process holds no
// kubeconfig and no RBAC at all.
//
// TLS is the OpenShift service-CA pattern: the Service carries the
// annotation service.beta.openshift.io/serving-cert-secret-name, the
// console-operator's CA injector writes (and rotates) tls.crt/tls.key
// into the mounted secret, and this server waits for the files to
// appear and reloads them when they change — no cert-manager, no
// self-signed generation, no fsnotify dependency (a 30 s mtime poll is
// ample for a rotation cycle measured in hours).
package consoleplugin

import (
	"context"
	"crypto/tls"
	_ "embed" // for the //go:embed directive below
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	pluginassets "kubusan.io/kubusan/consoleplugin"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// DefaultAddress is the HTTPS listen address the plugin Service's
// targetPort points at (docs/5 "Console plugin").
const DefaultAddress = ":9443"

// DefaultCertDir is where the Service CA injected secret is mounted by
// the console-plugin Deployment.
const DefaultCertDir = "/var/serving-cert"

const (
	certFile = "tls.crt"
	keyFile  = "tls.key"

	// waitForCertificate polls with certWaitInitial, doubling up to
	// certWaitMax: fast while the secret is merely lagging behind pod
	// startup, cheap if the injection never comes (non-OpenShift).
	certWaitInitial = 500 * time.Millisecond
	certWaitMax     = 30 * time.Second

	// certPollInterval is the rotation watch cadence (task brief:
	// "Poll mtime alle 30s genuegt").
	certPollInterval = 30 * time.Second
)

// indexPage is the human-facing landing page of the plugin asset
// server (the console fetches structured paths, not this).
//
//go:embed index.html
var indexPage []byte

// NewHandler returns the plugin's HTTP handler: /healthz for the
// readiness probe, the static index at / and the embedded
// Module-Federation asset file server for everything else.
// http.FileServer on an http.FS resolves names inside the embedded set
// only — "../" segments are cleaned away by ServeMux and fs just
// reports the name as missing, so path traversal cannot escape the
// bundle (covered by TestServerServesManifestAndAssets).
func NewHandler() (http.Handler, error) {
	sub, err := pluginassets.Dist()
	if err != nil {
		return nil, fmt.Errorf("unpacking embedded plugin assets: %w", err)
	}
	fileServer := contentTypeForExtension(http.FileServer(http.FS(sub)))
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			fileServer.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(indexPage)
	})
	return mux, nil
}

// contentTypeForExtension pins the media types the console loader
// expects (a sniffed text/javascript would do too, but the console's
// script import is strict about the type it executes).  http.ServeContent
// only sniffs when no Content-Type is set yet, so setting it here wins.
func contentTypeForExtension(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch strings.ToLower(filepath.Ext(r.URL.Path)) {
		case ".js":
			w.Header().Set("Content-Type", "application/javascript")
		case ".json":
			w.Header().Set("Content-Type", "application/json")
		}
		next.ServeHTTP(w, r)
	})
}

// loadCertificate reads the service-CA key pair from dir.
func loadCertificate(dir string) (tls.Certificate, error) {
	return tls.LoadX509KeyPair(filepath.Join(dir, certFile), filepath.Join(dir, keyFile))
}

// certSource hands the TLS stack the current certificate; the reload
// watch swaps it in without restarting the listener.
type certSource struct {
	mu   sync.RWMutex
	cert *tls.Certificate
}

func (s *certSource) set(cert *tls.Certificate) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cert = cert
}

func (s *certSource) getCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.cert == nil {
		return nil, errors.New("consoleplugin: serving certificate not loaded yet")
	}
	return s.cert, nil
}

// waitForCertificate blocks until the key pair in dir loads, backing
// off from initial to max between attempts.  The CA injector races
// pod startup by design; leaving the process up while waiting is what
// keeps the Deployment's rollout quiet about it (log line, not
// CrashLoop).
func waitForCertificate(ctx context.Context, dir string, initial, delayMax time.Duration) (tls.Certificate, error) {
	logger := log.FromContext(ctx).WithName("console-plugin")
	delay := initial
	first := true
	for {
		cert, err := loadCertificate(dir)
		if err == nil {
			return cert, nil
		}
		if first {
			logger.Info("waiting for serving certificate", "certDir", dir, "reason", err.Error())
			first = false
		} else {
			logger.V(1).Info("serving certificate still not ready", "certDir", dir, "reason", err.Error())
		}
		select {
		case <-ctx.Done():
			return tls.Certificate{}, fmt.Errorf("waiting for serving certificate in %s: %w", dir, ctx.Err())
		case <-time.After(delay):
		}
		if delay *= 2; delay > delayMax {
			delay = delayMax
		}
	}
}

// certStamp identifies the key-pair files by modification time; the
// CA injector rewrites both files on rotation.
type certStamp struct{ crt, key time.Time }

func stampCertificate(dir string) certStamp {
	st := certStamp{}
	if fi, err := os.Stat(filepath.Join(dir, certFile)); err == nil {
		st.crt = fi.ModTime()
	}
	if fi, err := os.Stat(filepath.Join(dir, keyFile)); err == nil {
		st.key = fi.ModTime()
	}
	return st
}

// certWatcher reloads the certificate into src when the files changed.
// Separated from the loop so the reload unit is testable directly.
type certWatcher struct {
	dir   string
	src   *certSource
	stamp certStamp
}

// refresh reloads iff the files' stamps moved.  A load failure keeps
// the previous certificate AND the old stamp (a half-written rotation
// must be retried on the next pass, not swallowed).  Returns whether
// a new certificate went live.
func (w *certWatcher) refresh() bool {
	st := stampCertificate(w.dir)
	if st == w.stamp {
		return false
	}
	cert, err := loadCertificate(w.dir)
	if err != nil {
		return false
	}
	w.src.set(&cert)
	w.stamp = st
	return true
}

// watchCertificate keeps the served certificate current until ctx ends.
func watchCertificate(ctx context.Context, dir string, src *certSource, poll time.Duration) {
	logger := log.FromContext(ctx).WithName("console-plugin")
	w := &certWatcher{dir: dir, src: src, stamp: stampCertificate(dir)}
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(poll):
		}
		if w.refresh() {
			logger.Info("serving certificate reloaded", "certDir", dir)
		}
	}
}

// Run parses the console-plugin flavor arguments and serves the plugin
// assets over HTTPS until ctx ends.  Certificate wait, reload watch
// and graceful shutdown are the whole lifecycle; there is nothing else
// to configure.
func Run(args []string, ctx context.Context) error {
	flags := flag.NewFlagSet("console-plugin", flag.ContinueOnError)
	address := flags.String("address", DefaultAddress,
		"Address the plugin asset server listens on (HTTPS).")
	certDir := flags.String("cert-dir", DefaultCertDir,
		"Directory holding tls.crt and tls.key (the injected serving-cert secret).")
	if err := flags.Parse(args); err != nil {
		return err
	}

	handler, err := NewHandler()
	if err != nil {
		return err
	}
	cert, err := waitForCertificate(ctx, *certDir, certWaitInitial, certWaitMax)
	if err != nil {
		return err
	}
	src := &certSource{}
	src.set(&cert)
	go watchCertificate(ctx, *certDir, src, certPollInterval)

	server := &http.Server{
		Addr:    *address,
		Handler: handler,
		TLSConfig: &tls.Config{
			// GetCertificate is required (not Certificates) so the
			// reload watch can swap the pair underneath the listener.
			GetCertificate: src.getCertificate,
			MinVersion:     tls.VersionTLS12,
		},
		ReadHeaderTimeout: 10 * time.Second,
	}

	serveErr := make(chan error, 1)
	go func() {
		log.Log.WithName("console-plugin").Info("serving console plugin assets",
			"address", *address, "certDir", *certDir)
		// Empty file names: the certificate comes from GetCertificate.
		if err := server.ListenAndServeTLS("", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErr <- err
			return
		}
		serveErr <- nil
	}()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return server.Shutdown(shutdownCtx)
	case err := <-serveErr:
		return err
	}
}
