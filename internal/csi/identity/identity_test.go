// SPDX-License-Identifier: Apache-2.0

package identity

import (
	"context"
	"strings"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"kubusan.io/kubusan/internal/common/config"
)

func TestGetPluginInfo(t *testing.T) {
	t.Parallel()

	resp, err := (&IdentityServer{}).GetPluginInfo(context.Background(), &csi.GetPluginInfoRequest{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.Name != config.Domain {
		t.Errorf("Name = %q, want %q", resp.Name, config.Domain)
	}
	if resp.VendorVersion != config.Version {
		t.Errorf("VendorVersion = %q, want %q", resp.VendorVersion, config.Version)
	}
}

func TestGetPluginCapabilities(t *testing.T) {
	t.Parallel()

	resp, err := (&IdentityServer{}).GetPluginCapabilities(context.Background(), &csi.GetPluginCapabilitiesRequest{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var haveController, haveOnlineExpansion bool
	for _, capability := range resp.Capabilities {
		if svc := capability.GetService(); svc != nil && svc.Type == csi.PluginCapability_Service_CONTROLLER_SERVICE {
			haveController = true
		}
		if exp := capability.GetVolumeExpansion(); exp != nil && exp.Type == csi.PluginCapability_VolumeExpansion_ONLINE {
			haveOnlineExpansion = true
		}
	}
	if !haveController {
		t.Error("missing CONTROLLER_SERVICE capability")
	}
	if !haveOnlineExpansion {
		t.Error("missing ONLINE volume expansion capability (thin mode relies on it)")
	}
}

func TestProbe(t *testing.T) {
	t.Parallel()

	resp, err := (&IdentityServer{}).Probe(context.Background(), &csi.ProbeRequest{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.Ready == nil || !resp.Ready.Value {
		t.Error("Probe must report ready")
	}
}

// fakeHealth is a settable HealthSource for the lifecycle-coupling
// tests (issue #316).
type fakeHealth struct {
	healthy bool
	message string
}

func (f *fakeHealth) Health() bool { return f.healthy }

func (f *fakeHealth) HealthMessage() string { return f.message }

// Issue #316 (KSA-17): Probe must report the driver not ready while the
// Kubernetes client manager is unhealthy, carrying the manager's message
// in an Unavailable status (the only channel that reaches operators),
// and become ready again when the client recovers.
func TestProbeTracksClientHealth(t *testing.T) {
	t.Parallel()

	health := &fakeHealth{healthy: true}
	s := &IdentityServer{Health: health}

	resp, err := s.Probe(context.Background(), &csi.ProbeRequest{})
	if err != nil {
		t.Fatalf("healthy client: unexpected error: %v", err)
	}
	if resp.Ready == nil || !resp.Ready.Value {
		t.Error("healthy client: Probe must report ready")
	}

	health.healthy = false
	health.message = `controller-runtime manager: failed to start controllers`

	resp, err = s.Probe(context.Background(), &csi.ProbeRequest{})
	if resp == nil || resp.Ready == nil || resp.Ready.Value {
		t.Errorf("unhealthy client: Ready = %+v, want false", resp.GetReady())
	}
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("unhealthy client: err = %v, want an Unavailable status", err)
	}
	if !strings.Contains(err.Error(), "failed to start controllers") {
		t.Errorf("unhealthy client: err = %v, want it to carry the manager's message", err)
	}

	// Recovery (in production: a process restart with a fresh client)
	// must restore Ready=true.
	health.healthy = true
	health.message = ""

	resp, err = s.Probe(context.Background(), &csi.ProbeRequest{})
	if err != nil {
		t.Fatalf("recovered client: unexpected error: %v", err)
	}
	if resp.Ready == nil || !resp.Ready.Value {
		t.Error("recovered client: Probe must report ready again")
	}
}
