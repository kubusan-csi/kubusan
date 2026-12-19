// SPDX-License-Identifier: Apache-2.0

package cluster

import (
	"context"
	_ "embed"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/discovery"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/yaml"

	"kubusan.io/kubusan/internal/common/config"
)

// The console dashboard enabler (issue #495): the stock KubuSAN
// dashboard is a ConfigMap labelled console.openshift.io/dashboard=true
// in openshift-config-managed - the mechanism the stock OpenShift
// Console aggregates into Observe -> Dashboards (the mechanism and the
// legacy-Grafana-schema constraints are documented in the header of
// deploy/kubernetes/metrics/dashboard.yaml, the canonical object).
// Until now that ConfigMap was the manifest-only half of the console
// integration: OLM/OperatorHub installs showed an empty Dashboards
// page because nothing ever created it.  This enabler closes the gap
// next to ConsolePluginEnabler, under the same gate (the dashboard is
// pointless where no console exists) and the same release discipline
// (releaseConsoleIntegration deletes it with the plugin, so a released
// integration never leaves a dashboard advertising a product that is
// no longer installed - the outcome docs/5 "Removing it" previously
// asked admins to do by hand).
//
// Why a Runnable and not a static bundle extra: the same argument the
// plugin enabler makes for its object set - the console API does not
// exist on plain Kubernetes, an owner of record must not fail on that,
// and the write target (openshift-config-managed) is outside every
// manifest set the operator could pre-render per namespace.  The
// single-source-of-truth rule replaces the file-path one: the object
// is embedded from console_dashboard.yaml (go:embed cannot reach
// ../deploy), whose body is byte-identical to the canonical manifest,
// enforced by hack/check-console-dashboard.sh (CI's console-plugin
// job).  Editing deploy/kubernetes/metrics/dashboard.yaml without the
// embedded copy therefore fails the build, not the lab round.
//
// Ownership uses server-side apply under a dedicated field manager,
// level-triggered: every pass re-applies the canonical content, so
// drift or deletion converges within one interval and the object
// stays editable in flight exactly like the plugin objects (an
// administrator who edits the dashboard sees the edit survive until
// the next pass, same as with the ConsolePlugin set before #517 made
// the integration permanent; a deliberate permanent customisation
// means renaming the ConfigMap, which the console honours equally).
const (
	// consoleDashboardFieldOwner is this enabler's SSA field manager;
	// deliberately distinct from the plugin enabler's so the two never
	// claim each other's fields.
	consoleDashboardFieldOwner = "kubusan-console-dashboard"

	// The ConfigMap identity, repeated here (not parsed out at init)
	// because releaseConsoleIntegration deletes it by coordinates and
	// the embedded parse validates against these constants.
	consoleDashboardConfigMapName = "kubusan-dashboards"
	consoleDashboardNamespace     = "openshift-config-managed"
	consoleDashboardLabelKey      = "console.openshift.io/dashboard"
)

// The dashboard ConfigMap create cannot be scoped: RBAC cannot limit a
// ConfigMap create to one namespace - the same constraint the header of
// deploy/kubernetes/metrics/dashboard.yaml documents for the manifest
// path ("RBAC cannot scope a ConfigMap create to one namespace") - so
// the grant rides as a ClusterRole rule rather than a namespace-scoped
// Role; the enabler writes exactly the single object named by
// consoleDashboardConfigMapName with it.  create;patch drive the
// level-triggered SSA, get;list;update keep the object as readable and
// repairable as the namespaced configmaps grant in the node manager,
// and delete serves the shutdown release (releaseConsoleIntegration).
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=create;delete;get;list;patch;update

// consoleDashboardManifest is the operator's copy of the canonical
// dashboard ConfigMap; see the header inside console_dashboard.yaml
// for the provenance and hack/check-console-dashboard.sh for what
// enforces the match.
//
//go:embed console_dashboard.yaml
var consoleDashboardManifest []byte

// consoleDashboardConfigMap parses the embedded ConfigMap and stamps
// the TypeMeta the SSA apply needs on a typed object.  The parse also
// validates the copy against the coordinates the release path deletes
// by, so a drifted embedded object fails here loudly instead of
// stranding a ConfigMap the operator never applies.
func consoleDashboardConfigMap() (*corev1.ConfigMap, error) {
	cm := &corev1.ConfigMap{}
	if err := yaml.Unmarshal(consoleDashboardManifest, cm); err != nil {
		return nil, fmt.Errorf("parsing the embedded console dashboard ConfigMap: %w", err)
	}
	if cm.Name != consoleDashboardConfigMapName || cm.Namespace != consoleDashboardNamespace {
		return nil, fmt.Errorf("embedded console dashboard ConfigMap is %s/%s, want %s/%s",
			cm.Namespace, cm.Name, consoleDashboardNamespace, consoleDashboardConfigMapName)
	}
	cm.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"}
	return cm, nil
}

// ConsoleDashboardEnabler is a Runnable poller in the shape of
// ConsolePluginEnabler: same consoleAPIPresent gate (plain Kubernetes
// sees no action and no error), same cadences, direct (uncached)
// client, level-triggered SSA of the one object.  One object needs no
// dependency-ordered set and no activation step, which keeps the pass
// trivially honest.
//
// Shutdown needs no hook of its own: the dashboard is released by
// releaseConsoleIntegration, which ConsolePluginEnabler's shutdown
// release drives for the whole integration - one release point for
// all console satellites, as before.
type ConsoleDashboardEnabler struct {
	// Client talks to the API server directly (no cache): the target
	// namespace is outside the manager's namespaced cache, and drift
	// must be read from the source of truth.
	Client client.Client
	// APIPresence answers whether the console API exists (the same
	// discovery slice and gate the plugin enabler uses).
	APIPresence consoleAPIPresence
}

var _ interface {
	Start(ctx context.Context) error
} = &ConsoleDashboardEnabler{}

// SetUpConsoleDashboardEnabler registers the enabler with the cluster
// controller manager (both install paths run it; it self-disables
// where the console API is absent).
func SetUpConsoleDashboardEnabler(mgr ctrl.Manager) error {
	cl, err := client.New(mgr.GetConfig(), client.Options{Scheme: config.Scheme})
	if err != nil {
		return err
	}
	disc, err := discovery.NewDiscoveryClientForConfig(mgr.GetConfig())
	if err != nil {
		return err
	}
	return mgr.Add(&ConsoleDashboardEnabler{Client: cl, APIPresence: disc})
}

// Start runs one pass, then one per pass interval (retry interval
// after errors), until ctx ends.  Errors are logged, never fatal -
// same discipline as the plugin enabler: a broken dashboard pass must
// not take the operator down.
func (e *ConsoleDashboardEnabler) Start(ctx context.Context) error {
	logger := log.FromContext(ctx).WithName("console-dashboard-enabler")
	skipLogged := false
	interval := time.Duration(0)
	for {
		applied, err := e.pass(ctx)
		switch {
		case err != nil:
			logger.Error(err, "console dashboard pass failed, retrying early",
				"retryIn", consolePluginRetryInterval.String())
			interval = consolePluginRetryInterval
		case !applied:
			if !skipLogged {
				// The common case on plain Kubernetes: say it once,
				// then stay quiet while re-checking discovery.
				logger.Info("no console.openshift.io/v1 API; "+
					"console dashboard disabled (re-checked periodically, no action taken)",
					"groupVersion", consoleAPIGroupVersion)
				skipLogged = true
			}
			interval = consolePluginPassInterval
		default:
			skipLogged = false
			interval = consolePluginPassInterval
		}
		select {
		case <-ctx.Done():
			// No release here on purpose: the shutdown release of the
			// whole console integration (plugin CR, activation entry,
			// dashboard ConfigMap) runs once from the plugin
			// enabler's releaseOnShutdown via releaseConsoleIntegration.
			return nil
		case <-time.After(interval):
		}
	}
}

// pass runs one ensure cycle.  The bool reports whether the console
// API was present (and the ConfigMap ensured or attempted).
func (e *ConsoleDashboardEnabler) pass(ctx context.Context) (bool, error) {
	present, err := consoleAPIPresent(e.APIPresence)
	if err != nil {
		return false, fmt.Errorf("checking %s availability: %w", consoleAPIGroupVersion, err)
	}
	if !present {
		return false, nil
	}
	cm, err := consoleDashboardConfigMap()
	if err != nil {
		return true, err
	}
	if err := e.Client.Patch(ctx, cm, client.Apply,
		client.FieldOwner(consoleDashboardFieldOwner), client.ForceOwnership); err != nil {
		return true, fmt.Errorf("applying console dashboard ConfigMap %s/%s: %w",
			cm.Namespace, cm.Name, err)
	}
	return true, nil
}
