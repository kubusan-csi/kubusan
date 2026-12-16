// SPDX-License-Identifier: Apache-2.0

package nbd

import (
	"os"
	"testing"
)

// The kernel renders /proc/net/tcp rows as little-endian hex words:
// 10.128.3.218 -> DA03800A, port 10809 -> 2A39.  These fixtures are
// verbatim-shaped from an ocp4bm node serving an export (issue #448).
const tcpFixture = `  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: DA03800A:2A39 CD01820A:C9A4 01 00000000:00000000 03:00000A62 00000000     0        0 465941 2 0000000000000000 20 4 28 10 -1
   1: DA03800A:2A39 02000A0A:D512 01 00000000:00000000 00:00000000 00000000     0        0 465942 2 0000000000000000 20 4 26 10 -1
   2: DA03800A:2A39 0B000A0A:AF00 06 00000000:00000000 03:00000A62 00000000     0        0 0 3 0000000000000000
   3: 0100007F:4E2B 0100007F:D8B2 01 00000000:00000000 00:00000000 00000000     0        0 465123 2 0000000000000000 20 4 12 10 -1
`

const tcp6Fixture = `  sl  local_address                         remote_address                        st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 00000000000000000000FFFFDA03800A:2A39 B80D0120000000000000000001000000:C9A4 01 00000000:00000000 00:00000000 00000000     0        0 465943 2 0000000000000000 20 4 28 10 -1
`

func TestParseEstablishedRemotes(t *testing.T) {
	got := parseEstablishedRemotes(tcpFixture, NbdServerDefaultPort, false)
	// row 0: 10.130.1.205 ESTABLISHED on the NBD port   -> in
	// row 1: 10.10.0.2    ESTABLISHED on the NBD port   -> in
	// row 2: TIME_WAIT (06)                             -> out
	// row 3: ESTABLISHED but not on the NBD port        -> out
	want := map[string]bool{"10.130.1.205": true, "10.10.0.2": true}
	if len(got) != len(want) {
		for ip := range got {
			if !want[ip] {
				t.Errorf("unexpected remote %s in %v", ip, got)
			}
		}
	}
	for ip := range want {
		if !got[ip] {
			t.Errorf("missing remote %s in %v", ip, got)
		}
	}
}

func TestParseEstablishedRemotesV6(t *testing.T) {
	got := parseEstablishedRemotes(tcp6Fixture, NbdServerDefaultPort, true)
	if !got["2001:db8::1"] {
		t.Errorf("remote 2001:db8::1 missing from %v", got)
	}
	if len(got) != 1 {
		t.Errorf("unexpected set %v", got)
	}
}

func TestEstablishedClientIPsSmoke(t *testing.T) {
	// Real /proc read on any Linux: must not error on a normal host and
	// must return a usable map.  No CI host listens on 10809 with an
	// established connection, so emptiness is the expected shape too.
	ips, err := EstablishedClientIPs(NbdServerDefaultPort)
	if os.Getenv("CI") == "" && err != nil {
		t.Skipf("no readable proc tables on this host: %v", err)
	}
	if err != nil {
		t.Fatalf("EstablishedClientIPs: %v", err)
	}
	if ips == nil {
		t.Fatal("nil map on success")
	}
}
