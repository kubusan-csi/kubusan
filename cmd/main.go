// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"log"
	"os"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/consoleplugin"
	"kubusan.io/kubusan/internal/csi"
	"kubusan.io/kubusan/internal/lockd"
	"kubusan.io/kubusan/internal/manager"
	"kubusan.io/kubusan/internal/preflight"
)

func badUsage() {
	fmt.Fprintf(os.Stderr, "usage: kubusan csi-controller-plugin [options...]\n")
	fmt.Fprintf(os.Stderr, "       kubusan csi-node-plugin [options...]\n")
	fmt.Fprintf(os.Stderr, "       kubusan cluster-controller-manager [options...]\n")
	fmt.Fprintf(os.Stderr, "       kubusan node-controller-manager [options...]\n")
	fmt.Fprintf(os.Stderr, "       kubusan preflight-storage [--vg NAME]...\n")
	fmt.Fprintf(os.Stderr, "       kubusan lvmlockd\n")
	fmt.Fprintf(os.Stderr, "       kubusan console-plugin [--address ADDR]\n")
	os.Exit(2)
}

func main() {
	if len(os.Args) < 2 {
		badUsage()
	}

	// Shuffle out our non-option, so that flag.Parse works on rest of command line
	flavor := os.Args[1]
	os.Args = os.Args[1:]

	// The storage preflight never talks to the API server (it inspects
	// the host through nsenter, like the node pods already do), so it
	// must not require the watch namespace the controller flavors all
	// need.  Keep this branch ahead of the NamespaceErr check.
	if flavor == "preflight-storage" {
		if err := preflight.Run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	// The lvmlockd sidecar likewise needs no Kubernetes API (sanlock and
	// lvmlockd are pure host-daemon work): the node pods run it to bring
	// the lock-manager stack to every node without host packages.  Same
	// reasoning: keep it ahead of the NamespaceErr check.
	if flavor == "lvmlockd" {
		ctrl.SetLogger(zap.New(zap.UseDevMode(config.DevLogsEnabled())))
		if err := lockd.RunDefault(ctrl.SetupSignalHandler()); err != nil {
			fmt.Fprintln(os.Stderr, err)
			// Non-zero exit is the restart signal: kubelet brings the
			// container (and with it a consistent sanlock+lvmlockd
			// pair) back up.
			os.Exit(1)
		}
		return
	}

	// The console plugin asset server likewise needs no Kubernetes API:
	// it only serves the embedded plugin assets over HTTPS (issue #356)
	// — the Console fetches them, and the form talks to the API through
	// the console proxy with the user's token, so this process has no
	// service account and no watch namespace by design.  Same reasoning
	// as above: keep it ahead of the NamespaceErr check.
	if flavor == "console-plugin" {
		ctrl.SetLogger(zap.New(zap.UseDevMode(config.DevLogsEnabled())))
		if err := consoleplugin.Run(os.Args[1:], ctrl.SetupSignalHandler()); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	// Every flavor needs the watch namespace.  config.init() no longer
	// panics (so importing the package from tests is safe); fail loudly
	// here instead, before any controller or gRPC server starts.
	if config.NamespaceErr != nil {
		log.Fatalf("unable to determine namespace: %v", config.NamespaceErr)
	}

	var err error

	switch flavor {
	case "csi-controller-plugin":
		err = csi.RunControllerPlugin()

	case "csi-node-plugin":
		err = csi.RunNodePlugin()

	case "cluster-controller-manager":
		err = manager.RunClusterControllers()

	case "node-controller-manager":
		err = manager.RunNodeControllers()

	default:
		badUsage()
	}

	if err != nil {
		log.Fatalln(err)
	}
}
