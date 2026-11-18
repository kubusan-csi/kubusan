// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"slices"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"

	"gitlab.com/kubesan/kubesan/internal/common/config"
)

func TestNodeGetInfo(t *testing.T) {
	oldNode := config.LocalNodeName
	config.LocalNodeName = "node-42"
	t.Cleanup(func() { config.LocalNodeName = oldNode })

	s := &NodeServer{}
	resp, err := s.NodeGetInfo(context.Background(), &csi.NodeGetInfoRequest{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.NodeId != "node-42" {
		t.Errorf("NodeId = %q, want %q", resp.NodeId, "node-42")
	}
}

func TestNodeGetCapabilities(t *testing.T) {
	t.Parallel()

	s := &NodeServer{}
	resp, err := s.NodeGetCapabilities(context.Background(), &csi.NodeGetCapabilitiesRequest{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	want := []csi.NodeServiceCapability_RPC_Type{
		csi.NodeServiceCapability_RPC_STAGE_UNSTAGE_VOLUME,
		csi.NodeServiceCapability_RPC_SINGLE_NODE_MULTI_WRITER,
		csi.NodeServiceCapability_RPC_GET_VOLUME_STATS,
		csi.NodeServiceCapability_RPC_VOLUME_CONDITION,
		csi.NodeServiceCapability_RPC_EXPAND_VOLUME,
	}

	var got []csi.NodeServiceCapability_RPC_Type
	for _, c := range resp.Capabilities {
		if rpc := c.GetRpc(); rpc != nil {
			got = append(got, rpc.Type)
		}
	}
	for _, w := range want {
		if !slices.Contains(got, w) {
			t.Errorf("capability %v missing, got %v", w, got)
		}
	}
}
