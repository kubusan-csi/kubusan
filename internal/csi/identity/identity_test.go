// SPDX-License-Identifier: Apache-2.0

package identity

import (
	"context"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"

	"gitlab.com/kubesan/kubesan/internal/common/config"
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
	for _, cap := range resp.Capabilities {
		if svc := cap.GetService(); svc != nil && svc.Type == csi.PluginCapability_Service_CONTROLLER_SERVICE {
			haveController = true
		}
		if exp := cap.GetVolumeExpansion(); exp != nil && exp.Type == csi.PluginCapability_VolumeExpansion_ONLINE {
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
