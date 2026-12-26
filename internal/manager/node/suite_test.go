// SPDX-License-Identifier: Apache-2.0

package node_test

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/common/dm"
	managernode "kubusan.io/kubusan/internal/manager/node"
)

// envtest-backed API server for the node reconcilers. External tools
// (lvm, dmsetup, ...) are intercepted with the fakeexec PATH stubs,
// mirroring what a real node manager would drive.
//
// Scope note: the host device-tree probe at the end of dm.Create is
// injected process-wide below (issue #567) so the fake-command cases
// are deterministic regardless of whether this host's /proc/1/root can
// be read; the privileged real-udev twin lives in the dm package
// (TestCreateRealMapperVisibility).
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

	// Issue #567: the fakeexec dmsetup stubs create no real devices, and
	// the un-injected probe outcome depended on the test machine --
	// unprivileged processes got a probe error (dm.Create trusted
	// dmsetup), while a host with a READABLE /proc/1/root/dev/mapper
	// made every dm.Create case wait the full 10 s mapper-path timeout
	// and fail "missing expected dm mapper path".  A stubbed create
	// stands for "the device is there", so the whole binary defaults to
	// a visible path with fast injected timing; cases needing another
	// outcome inject their own (see SetMapperPathProbeForTests).
	restoreMapperProbe := dm.SetMapperPathProbeForTests(
		func(string) (bool, error) { return true, nil }, 2*time.Second, 10*time.Millisecond)
	defer restoreMapperProbe()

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
	// Issue #484: internal tests of this package drive the unexported
	// reclaim sweeps against this same API server and read Events back
	// through it.
	managernode.TestEnvClient = apiClient
	managernode.TestEnvConfig = restCfg

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: config.Namespace}}
	if err := apiClient.Create(context.Background(), ns); err != nil {
		return 0, err
	}

	return m.Run(), nil
}
