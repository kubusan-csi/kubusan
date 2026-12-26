// SPDX-License-Identifier: Apache-2.0

package cluster_test

import (
	"context"
	"fmt"
	"os"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/manager/cluster"
)

// envtest-backed API server shared by all tests in this package.
// Run via `make test-unit` (which sets KUBEBUILDER_ASSETS) or export
// KUBEBUILDER_ASSETS="$(bin/setup-envtest-* use 1.29.0 --bin-dir bin -p path)".
//
// Only the API server runs here: no controllers and no LVM. The tests
// invoke Reconcile directly and simulate the node manager by writing
// ThinPoolLv status updates the way the node would.
var (
	testEnv   *envtest.Environment
	apiClient client.Client
)

func TestMain(m *testing.M) {
	code, err := runSuite(m)
	if err != nil {
		fmt.Fprintln(os.Stderr, "envtest setup failed:", err)
		os.Exit(1)
	}
	os.Exit(code)
}

func runSuite(m *testing.M) (int, error) {
	// Cluster managers report as the node they run on; the thin-mode
	// reconciles below never touch LVM, but node-dependent bookkeeping
	// (spec.activeOnNode) expects a name to exist.
	config.LocalNodeName = "manager-node"

	testEnv = &envtest.Environment{
		CRDDirectoryPaths: []string{
			"../../../deploy/kubernetes/crd",
			// Issue #92: the SnapshotReconciler checks the existence of
			// the external VolumeSnapshot/Content behind a CR's binding.
			"../../../internal/testutil/crds",
		},
	}

	restCfg, err := testEnv.Start()
	if err != nil {
		return 0, err
	}
	defer func() { _ = testEnv.Stop() }()

	apiClient, err = client.New(restCfg, client.Options{Scheme: config.Scheme})
	if err != nil {
		return 0, err
	}
	// Issue #484: internal tests of this package drive unexported sweeps
	// against this same API server and read Events back through it.
	cluster.TestEnvClient = apiClient
	cluster.TestEnvConfig = restCfg

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: config.Namespace}}
	if err := apiClient.Create(context.Background(), ns); err != nil {
		return 0, err
	}

	return m.Run(), nil
}
