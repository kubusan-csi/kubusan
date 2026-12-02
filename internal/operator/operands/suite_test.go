// SPDX-License-Identifier: Apache-2.0

package operands_test

import (
	"context"
	"fmt"
	"os"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/discovery"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/operator/operands"
)

// envtest-backed API server shared by the tests in this package (same
// pattern as internal/manager/cluster): API server only, the operand
// reconciler is invoked directly.  CRDs: the driver's own plus
// volumesnapshotclasses (testdata) so the VolumeSnapshotClass creation
// path runs for real; the deferral path is covered with a stubbed
// discovery (TestVolumeSnapshotClassDeferred), and the OpenShift SCC path
// with a fake client (TestSCCGrant*) because envtest has no
// security.openshift.io.
var (
	testEnv   *envtest.Environment
	apiClient client.Client
	// apiPresence is the live discovery client of the envtest server.
	apiPresence discovery.DiscoveryInterface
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
	testEnv = &envtest.Environment{
		CRDDirectoryPaths: []string{
			"../../../deploy/kubernetes/crd",
			"../../../internal/testutil/crds",
			"testdata",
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
	apiPresence, err = discovery.NewDiscoveryClientForConfig(restCfg)
	if err != nil {
		return 0, err
	}

	ns := &namespaceObject
	if err := apiClient.Create(context.Background(), ns.DeepCopy()); err != nil {
		return 0, err
	}

	return m.Run(), nil
}

func newReconciler() *operands.Reconciler {
	return &operands.Reconciler{
		Client:      apiClient,
		APIPresence: apiPresence,
		Namespace:   testNamespace,
	}
}

// stubPresence answers resource lookups from a fixed map
// (groupVersion -> resource names).  A groupVersion that is not a key is
// reported as "not found" the way the cached discovery helper does for
// clusters that do not serve it.
type stubPresence struct {
	byGroupVersion map[string][]string
}

func (s stubPresence) ServerResourcesForGroupVersion(gv string) (*metav1.APIResourceList, error) {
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
