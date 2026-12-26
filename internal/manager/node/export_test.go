// SPDX-License-Identifier: Apache-2.0

package node

import (
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Test-only handles onto the envtest API server the external test suite
// spins up (assigned by TestMain in suite_test.go).  Internal tests use
// them to drive the unexported reclaim sweeps against a real API server
// and read the Events it recorded back through the API (issue #484).
var (
	TestEnvClient client.Client
	TestEnvConfig *rest.Config
)
