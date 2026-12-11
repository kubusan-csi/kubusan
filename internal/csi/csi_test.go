// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"fmt"
	"strings"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/protobuf/proto"
)

// The gRPC interceptor logs requests before the handler runs (and
// responses after success), so secret material must be stripped at the
// log boundary while the handler still sees the untouched original
// (assessment KSA-12, issue #301).
func TestSanitizeForLogStripsSecrets(t *testing.T) {
	req := &csi.NodePublishVolumeRequest{
		VolumeId:   "pvc-123",
		TargetPath: "/var/lib/kubelet/pods/x/volumes/kubernetes.io~csi/pvc-123/mount",
		Secrets:    map[string]string{"token": "sentinel-do-not-log"},
	}
	got, ok := sanitizeForLog(req).(*csi.NodePublishVolumeRequest)
	if !ok {
		t.Fatal("sanitizeForLog must return the same message type")
	}
	if len(got.Secrets) != 0 {
		t.Errorf("secrets survived sanitisation: %v", got.Secrets)
	}
	if strings.Contains(got.String(), "sentinel-do-not-log") {
		t.Error("serialised sanitised request still contains the sentinel")
	}
	if got.VolumeId != "pvc-123" || got.TargetPath != req.TargetPath {
		t.Error("sanitisation must keep non-secret fields for diagnostics")
	}
	// The value handed to the handler must remain untouched.
	if req.Secrets["token"] != "sentinel-do-not-log" {
		t.Error("handler input was mutated by sanitisation")
	}
}

// Every CSI message with a Secrets field must be covered generically.
func TestSanitizeForLogAllSecretBearingRequests(t *testing.T) {
	cases := []proto.Message{
		&csi.CreateVolumeRequest{Name: "pvc-1", Secrets: map[string]string{"a": "sentinel-do-not-log"}},
		&csi.NodeStageVolumeRequest{VolumeId: "pvc-1", Secrets: map[string]string{"a": "sentinel-do-not-log"}},
		&csi.NodePublishVolumeRequest{VolumeId: "pvc-1", Secrets: map[string]string{"a": "sentinel-do-not-log"}},
		&csi.ControllerPublishVolumeRequest{VolumeId: "pvc-1", Secrets: map[string]string{"a": "sentinel-do-not-log"}},
		&csi.ControllerExpandVolumeRequest{VolumeId: "pvc-1", Secrets: map[string]string{"a": "sentinel-do-not-log"}},
		&csi.CreateSnapshotRequest{SourceVolumeId: "pvc-1", Secrets: map[string]string{"a": "sentinel-do-not-log"}},
	}
	for _, req := range cases {
		sanitized := sanitizeForLog(req)
		if strings.Contains(fmt.Sprintf("%v", sanitized), "sentinel-do-not-log") {
			t.Errorf("%T: sentinel survived sanitisation", req)
		}
		if !strings.Contains(fmt.Sprintf("%v", req), "sentinel-do-not-log") {
			t.Errorf("%T: test fixture lost its sentinel", req)
		}
	}
}

// Secret-free responses and non-protobuf values must pass through
// unchanged (the interceptor logs every RPC, including ones without
// secrets at all).
func TestSanitizeForLogPassesThrough(t *testing.T) {
	resp := &csi.GetPluginInfoResponse{Name: "kubusan.io", VendorVersion: "v0.19.0"}
	got := sanitizeForLog(resp).(proto.Message)
	if !proto.Equal(resp, got) {
		t.Errorf("secret-free response changed: %v", got)
	}
	if s := sanitizeForLog("plain value"); s != "plain value" {
		t.Errorf("non-proto value must pass through, got %v", s)
	}
	if s := sanitizeForLog(nil); s != nil {
		t.Errorf("nil must pass through, got %v", s)
	}
}
