// SPDX-License-Identifier: Apache-2.0

package nbd

import (
	"context"
	"testing"

	"kubusan.io/kubusan/internal/testutil/fakeexec"
)

// Issue #374: when the NBD TLS gate is enabled, nbd-client records the
// TLS-indicating scheme (nbdtls://) as the kernel backend identifier
// while NBDExport.Status.URI keeps the plain nbd:// shape.  CheckClient
// must treat the two spellings as the SAME connection: a healthy TLS
// device must not be forced to disconnect merely because its backend
// carries the indicator, or every TLS attach would be torn down right
// after it succeeds.
//
// The dd probe reports "alive", so a disconnect verdict could only come
// from the identity comparison — isolating the scheme-normalization.
func TestCheckClientTLSBackendSpellingNotTornDown(t *testing.T) {
	fake := fakeexec.New(t)
	resetClients()
	clients.m[testURI] = devA

	// backend carries the TLS indicator; the export URI does not.
	fake.Add("cat", 0, "nbdtls://10.42.0.7/pvc-test")
	fake.Add("dd", 0, "4096 bytes copied") // transport alive

	export := availableExport()
	connected, disconnect, dead := CheckClient(context.Background(), newFakeClient(t, export), export)
	if !connected {
		t.Error("a TLS device is a live connection")
	}
	if disconnect {
		t.Error("the nbdtls:// backend spelling must not demand disconnection of the nbd:// export")
	}
	if dead {
		t.Error("a healthy TLS device is not a probed transport death")
	}
}

// The mirror case: a device attached before a gate flip carries the
// plain nbd:// backend while reconnects now run over TLS; it too must
// survive identity checks (both spellings belong to the same export).
func TestCheckClientPlainBackendSurvivesUnderTLSIdentity(t *testing.T) {
	fake := fakeexec.New(t)
	resetClients()
	clients.m[testURI] = devA

	fake.Add("cat", 0, "nbd://10.42.0.7/pvc-test")
	fake.Add("dd", 0, "4096 bytes copied")

	export := availableExport()
	connected, disconnect, _ := CheckClient(context.Background(), newFakeClient(t, export), export)
	if !connected || disconnect {
		t.Errorf("CheckClient() = (%t, %t), want (true, false) for a matching plain backend", connected, disconnect)
	}
}
