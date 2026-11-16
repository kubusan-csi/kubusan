// SPDX-License-Identifier: Apache-2.0

package node_test

import (
	"context"
	"fmt"
	"os"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"gitlab.com/kubesan/kubesan/internal/common/config"
)

// envtest-backed API server for the node reconcilers. External tools
// (lvm, dmsetup, ...) are intercepted with the fakeexec PATH stubs,
// mirroring what a real node manager would drive.
//
// Scope note: paths that consult the host device tree through
// /proc/1/root (commands.PathExistsOnHost) cannot run for unprivileged
// unit tests and are exercised by the integration suites instead.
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
	config.LocalNodeName = nodeA

	testEnv = &envtest.Environment{
		CRDDirectoryPaths: []string{"../../../deploy/kubernetes/crd"},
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

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: config.Namespace}}
	if err := apiClient.Create(context.Background(), ns); err != nil {
		return 0, err
	}

	return m.Run(), nil
}
