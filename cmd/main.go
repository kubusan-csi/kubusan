// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"log"
	"os"

	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/csi"
	"kubusan.io/kubusan/internal/manager"
	"kubusan.io/kubusan/internal/preflight"
)

func badUsage() {
	fmt.Fprintf(os.Stderr, "usage: kubusan csi-controller-plugin [options...]\n")
	fmt.Fprintf(os.Stderr, "       kubusan csi-node-plugin [options...]\n")
	fmt.Fprintf(os.Stderr, "       kubusan cluster-controller-manager [options...]\n")
	fmt.Fprintf(os.Stderr, "       kubusan node-controller-manager [options...]\n")
	fmt.Fprintf(os.Stderr, "       kubusan preflight-storage [--vg NAME]...\n")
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
