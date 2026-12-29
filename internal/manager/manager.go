// SPDX-License-Identifier: Apache-2.0

package manager

import (
	"flag"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"kubusan.io/kubusan/internal/common/commands"
	"kubusan.io/kubusan/internal/common/config"
	clustercontrollers "kubusan.io/kubusan/internal/manager/cluster"
	nodecontrollers "kubusan.io/kubusan/internal/manager/node"
	"kubusan.io/kubusan/internal/operator/operands"
)

var (
	setupLog = ctrl.Log.WithName("setup")
)

// newZapOptions builds the logger options for the shipped driver: zap
// production defaults - stack traces only at
// error level, DPanic disabled, info level.  The controller-runtime
// flags keep working (--zap-devel restores the old behavior), and
// KUBUSAN_DEV_LOGS=true does the same without editing deployment args.
func newZapOptions() zap.Options {
	return zap.Options{
		Development: config.DevLogsEnabled(),
	}
}

func RunClusterControllers() error {
	var enableLeaderElection bool
	var probeAddr string
	var metricsAddr string
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080",
		"The address the Prometheus metrics endpoint binds to (0 disables it).")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.IntVar(&config.MaxConcurrentReconciles, "max-concurrent-reconciles", 10, "The number of objects that a given controller can reconcile at once.")
	opts := newZapOptions()
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	ctrlOpts := ctrl.Options{
		Scheme: config.Scheme,
		Cache: cache.Options{
			DefaultNamespaces: map[string]cache.Config{
				config.Namespace: {},
			},
		},
		HealthProbeBindAddress:  probeAddr,
		Metrics:                 metricsserver.Options{BindAddress: metricsAddr},
		LeaderElection:          enableLeaderElection,
		LeaderElectionID:        "dbe08e41." + config.Domain,
		LeaderElectionNamespace: config.Namespace,
		// LeaderElectionReleaseOnCancel defines if the leader should step down voluntarily
		// when the Manager ends. This requires the binary to immediately end when the
		// Manager is stopped, otherwise, this setting is unsafe. Setting this significantly
		// speeds up voluntary leader transitions as the new leader don't have to wait
		// LeaseDuration time first.
		//
		// In the default scaffold provided, the program ends immediately after
		// the manager stops, so would be fine to enable this option. However,
		// if you are doing or is intended to do any operation such as perform cleanups
		// after the manager stops then its usage might be unsafe.
		LeaderElectionReleaseOnCancel: true,
	}

	// No host access here, deliberately (docs/5-operator.md, self-service
	// install): every controller below is pure Kubernetes API, so this
	// process runs without privileged/hostPID in the CSV and in an
	// unlabeled namespace.  Host work belongs to the node manager; the
	// ThinPoolLv pool LV create/remove moved to
	// node.ThinPoolLvNodeReconciler for exactly that reason.
	return runManager(ctrlOpts, []func(ctrl.Manager) error{
		// Creates and maintains the operands an OLM subscription cannot
		// install (node DaemonSets, CSIDriver, VolumeSnapshotClass, view
		// role, privileged SCC grants, PSA labels); see
		// internal/operator/operands and docs/5-operator.md.
		operands.SetUpOperandReconciler,
		clustercontrollers.SetUpSnapshotReconciler,
		clustercontrollers.SetUpVolumeReconciler,
		clustercontrollers.SetUpKubuSanStorageReconciler,
		clustercontrollers.SetUpDeviceInventoryReconciler,
		// Declarative Day-2 node maintenance (issue #483, docs/14):
		// gates the in-use guard per node and observes the relocation
		// the node managers perform.
		clustercontrollers.SetUpNodeMaintenanceReconciler,
		// Device inventory and VG capacity as Prometheus gauges
		// (issue #286; docs/5 "Metrics").
		clustercontrollers.SetUpInventoryMetrics,
		// OpenShift console plugin (KubuSanStorage create form from
		// the device inventory, issue #356); self-disables where the
		// console.openshift.io API is absent.
		clustercontrollers.SetUpConsolePluginEnabler,
		// KubuSAN console dashboard ConfigMap in
		// openshift-config-managed (issue #495); same console-API gate
		// as the plugin enabler, released with it on shutdown.
		clustercontrollers.SetUpConsoleDashboardEnabler,
	})
}

func RunNodeControllers() error {
	var probeAddr string
	var metricsAddr string
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080",
		"The address the Prometheus metrics endpoint binds to (0 disables it).")
	flag.IntVar(&config.MaxConcurrentReconciles, "max-concurrent-reconciles", 10, "The number of objects that a given controller can reconcile at once.")
	opts := newZapOptions()
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	// KubuSAN VGs use their own LVM profile to avoid interfering with the
	// system-wide lvm.conf config. This profile is hardcoded here and is
	// put in place before creating LVs that get their config from the
	// profile.  Node-only: this manager is the only process that runs LVM
	// commands on the host (cluster controllers are pure Kubernetes API,
	// see RunClusterControllers), and writing the profile onto the host
	// requires the privileged/hostPID pod this DaemonSet runs in.
	if err := commands.LvmCreateProfile(config.LvmProfileName, config.LvmProfile); err != nil {
		return err
	}

	ctrlOpts := ctrl.Options{
		Scheme: config.Scheme,
		Cache: cache.Options{
			DefaultNamespaces: map[string]cache.Config{
				config.Namespace: {},
			},
		},
		HealthProbeBindAddress: probeAddr,
		Metrics:                metricsserver.Options{BindAddress: metricsAddr},
	}

	return runManager(ctrlOpts, []func(ctrl.Manager) error{
		nodecontrollers.SetUpHostProvisioner,
		nodecontrollers.SetUpLockspaceStarter,
		// SIGKILL-after-TERM escalations of driver LVM commands become
		// Warning events here (issue #354, see lvmwedge.go).  Register
		// before the components that run endangered verbs.
		nodecontrollers.SetUpLvmWedgeEvents,
		nodecontrollers.SetUpNBDExportNodeReconciler,
		nodecontrollers.SetUpThinPoolLvNodeReconciler,
		nodecontrollers.SetUpLinearLvNodeReconciler,
		nodecontrollers.SetUpVolumeNodeReconciler,
		nodecontrollers.SetUpKubuSanStorageNodeReconciler,
		nodecontrollers.SetUpDeviceInventoryRunner,
		// Block I/O counters on the manager's metrics endpoint
		// (issue #285; -metrics-bind-address, docs/5 "Metrics").
		nodecontrollers.SetUpBlockIOMetrics,
		// Thin-pool usage gauges fed by the autoextend poll
		// (issue #484; same endpoint, docs/5 "Metrics").
		nodecontrollers.SetUpThinPoolUsageMetrics,
		// Volume group gauges fed by the storage probe and the
		// autoextend poll (issue #646; same endpoint, docs/5 "Metrics").
		nodecontrollers.SetUpVGSpaceMetrics,
		// NBD transport/export counters and the degraded-export gauge
		// (issue #484 alert wave 2; same endpoint).
		nodecontrollers.SetUpNBDMetrics,
		// lvmlockd/sanlock pain counters and the host_id mismatch gauge
		// (issue #484 alert wave 2; same endpoint).
		nodecontrollers.SetUpLockdMetrics,
	})
}

func runManager(ctrlOpts ctrl.Options, controllerSetUpFuncs []func(ctrl.Manager) error) error {
	// No host preparation here: it belongs to whichever Run* entry point
	// is allowed host access (see RunNodeControllers).  A cluster-scoped
	// manager must reach the API server and nothing else.
	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrlOpts)
	if err != nil {
		return err
	}

	for _, f := range controllerSetUpFuncs {
		if err := f(mgr); err != nil {
			return err
		}
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return err
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		return err
	}

	setupLog.Info("starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		return err
	}

	return nil
}
