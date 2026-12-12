// SPDX-License-Identifier: Apache-2.0

package identity

import (
	"context"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"kubusan.io/kubusan/internal/common/config"
)

// HealthSource reports the health of the Kubernetes client the driver
// serves from (implemented by the CSI k8s client).  Issue #316
// (KSA-17): Probe used to answer Ready=true unconditionally, so
// kubelet and sidecars considered the driver healthy even after the
// manager - and with it the whole cache the RPCs run against - had
// died.
type HealthSource interface {
	// Health reports whether the client can currently serve.
	Health() bool
	// HealthMessage explains why it cannot ("" when it can).
	HealthMessage() string
}

type IdentityServer struct {
	csi.UnimplementedIdentityServer

	// Health couples Probe to the client's health.  A nil Health
	// keeps Probe unconditionally ready, for constructions that have
	// no cache to lose (tests).
	Health HealthSource
}

func (s *IdentityServer) GetPluginInfo(ctx context.Context, in *csi.GetPluginInfoRequest) (*csi.GetPluginInfoResponse, error) {
	resp := &csi.GetPluginInfoResponse{
		Name:          config.Domain,
		VendorVersion: config.Version,
	}
	return resp, nil
}

func (s *IdentityServer) GetPluginCapabilities(ctx context.Context, req *csi.GetPluginCapabilitiesRequest) (*csi.GetPluginCapabilitiesResponse, error) {
	caps := []*csi.PluginCapability{
		{
			Type: &csi.PluginCapability_Service_{
				Service: &csi.PluginCapability_Service{
					Type: csi.PluginCapability_Service_CONTROLLER_SERVICE,
				},
			},
		},
		{
			Type: &csi.PluginCapability_VolumeExpansion_{
				VolumeExpansion: &csi.PluginCapability_VolumeExpansion{
					Type: csi.PluginCapability_VolumeExpansion_ONLINE,
				},
			},
		},
	}

	resp := &csi.GetPluginCapabilitiesResponse{
		Capabilities: caps,
	}
	return resp, nil
}

func (s *IdentityServer) Probe(ctx context.Context, req *csi.ProbeRequest) (*csi.ProbeResponse, error) {
	if s.Health != nil && !s.Health.Health() {
		message := s.Health.HealthMessage()
		if message == "" {
			message = "the driver's kubernetes client manager is not running"
		}
		// Issue #316 (KSA-17): say "not ready" on both channels.
		// Ready:false is the in-band verdict; the Unavailable status
		// carries the manager's message, which is the only channel
		// that reaches operators (livenessprobe logs it, csi.sock
		// callers see it).  A caller that survives the unhealthy
		// phase must never read a stale Ready=true.
		return &csi.ProbeResponse{
			Ready: &wrapperspb.BoolValue{Value: false},
		}, status.Error(codes.Unavailable, "driver not ready: "+message)
	}

	resp := &csi.ProbeResponse{
		Ready: &wrapperspb.BoolValue{
			Value: true,
		},
	}
	return resp, nil
}
