// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"k8s.io/mount-utils"
	"k8s.io/utils/exec"

	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/common/quiesce"
	csiclient "kubusan.io/kubusan/internal/csi/common/client"
	"kubusan.io/kubusan/internal/csi/common/validate"
)

type NodeServer struct {
	csi.UnimplementedNodeServer

	client *csiclient.CsiK8sClient

	// Keep around instances to avoid the cost of probing in mount.New("")
	// each time an instance is required.
	mounter mount.Interface
	exec    exec.Interface

	// kubeletRoot is the directory every path a node request supplies
	// must stay inside (finding KSA-13, issue #302); see
	// config.KubeletRootDir for the knob.
	kubeletRoot string
}

func NewNodeServer(client *csiclient.CsiK8sClient) *NodeServer {
	return &NodeServer{
		client:      client,
		mounter:     mount.New(""),
		exec:        exec.New(),
		kubeletRoot: config.KubeletRootDir(),
	}
}

// validatePath confines one request-supplied path to the kubelet root
// (finding KSA-13, issue #302).  Every path a node request carries is
// acted on with the host's mount namespace and root privileges, so an
// unconfined path is a mount, unmount or delete anywhere on the node.
// field names the request field in the InvalidArgument the caller gets
// back; kubelet logs it verbatim, which is what makes a misconfigured
// KUBUSAN_KUBELET_ROOT_DIR diagnosable.
func (s *NodeServer) validatePath(p, field string) error {
	return validate.Path(p, s.kubeletRoot, field)
}

// validateOptionalPath confines a path field the CSI spec makes
// optional — an absent one is simply not confined, and the RPC decides
// what its absence means.
func (s *NodeServer) validateOptionalPath(p, field string) error {
	if p == "" {
		return nil
	}
	return s.validatePath(p, field)
}

// preUnmountThaw is the freeze-leak guard every unmount site runs first
// (kernel 6.19 umounts a frozen superblock happily and pins the device
// forever afterwards - see internal/common/quiesce).  A variable so
// unprivileged unit tests can watch its call order; production never
// reassigns it.
var preUnmountThaw = quiesce.ThawBeforeUnmount

func (s *NodeServer) NodeGetInfo(ctx context.Context, req *csi.NodeGetInfoRequest) (*csi.NodeGetInfoResponse, error) {
	resp := &csi.NodeGetInfoResponse{
		NodeId: config.LocalNodeName,
	}

	return resp, nil
}

func (s *NodeServer) NodeGetCapabilities(ctx context.Context, req *csi.NodeGetCapabilitiesRequest) (*csi.NodeGetCapabilitiesResponse, error) {
	caps := []csi.NodeServiceCapability_RPC_Type{
		csi.NodeServiceCapability_RPC_STAGE_UNSTAGE_VOLUME,
		csi.NodeServiceCapability_RPC_SINGLE_NODE_MULTI_WRITER,
		csi.NodeServiceCapability_RPC_GET_VOLUME_STATS,
		csi.NodeServiceCapability_RPC_VOLUME_CONDITION,
		csi.NodeServiceCapability_RPC_EXPAND_VOLUME,
	}

	csiCaps := make([]*csi.NodeServiceCapability, len(caps))
	for i, capability := range caps {
		csiCaps[i] = &csi.NodeServiceCapability{
			Type: &csi.NodeServiceCapability_Rpc{
				Rpc: &csi.NodeServiceCapability_RPC{
					Type: capability,
				},
			},
		}
	}

	resp := &csi.NodeGetCapabilitiesResponse{
		Capabilities: csiCaps,
	}

	return resp, nil
}
