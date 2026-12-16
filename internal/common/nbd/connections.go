// SPDX-License-Identifier: Apache-2.0

package nbd

import (
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
)

// NbdServerDefaultPort is the TCP port the qemu-storage-daemon NBD server
// listens on.  It mirrors the --nbd-server argument of the sidecar in
// deploy/kubernetes/manager/node.yaml (and its operand copies); the URI
// StartExport publishes carries no explicit port, so this constant is
// the one place the port is spelled in Go.
const NbdServerDefaultPort = 10809

// EstablishedClientIPs returns the remote IPs of every ESTABLISHED TCP
// connection whose LOCAL endpoint is localPort.  For the node-side
// export server this is the set of machines that are actually wired to
// it right now (issue #448): an entry in NbdExport.spec.clients whose
// node is absent from this set provably reads nothing from the export,
// no matter which bookkeeping failed to remove it.
//
// It reads the kernel tables of the network namespace this process runs
// in — the node workloads are host-network, so that is the host's own
// table.  Both address families are consulted; a family file missing
// (IPv6 disabled) is not an error.
func EstablishedClientIPs(localPort int) (map[string]bool, error) {
	ips := map[string]bool{}
	var problems []string
	for _, table := range []struct {
		path string
		v6   bool
	}{
		{"/proc/net/tcp", false},
		{"/proc/net/tcp6", true},
	} {
		data, err := os.ReadFile(table.path)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			problems = append(problems, fmt.Sprintf("%s: %v", table.path, err))
			continue
		}
		for ip := range parseEstablishedRemotes(string(data), localPort, table.v6) {
			ips[ip] = true
		}
	}
	if len(problems) > 0 {
		return nil, fmt.Errorf("reading the kernel connection tables: %s", strings.Join(problems, "; "))
	}
	return ips, nil
}

// parseEstablishedRemotes extracts the canonical remote-IP strings of
// all ESTABLISHED (kernel state 01) rows of one /proc/net/tcp{,6}
// dump whose local port is localPort.  The kernel renders addresses as
// 32-bit little-endian hex words (8 hex digits per word, words in
// order for IPv6); ports are plain big-endian hex.
func parseEstablishedRemotes(procNetTCP string, localPort int, v6 bool) map[string]bool {
	remotes := map[string]bool{}
	lines := strings.Split(procNetTCP, "\n")
	if len(lines) > 0 && strings.Contains(lines[0], "local_address") {
		lines = lines[1:] // header
	}
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		if fields[3] != "01" { // ESTABLISHED
			continue
		}
		_, port, err := splitProcAddress(fields[1], v6)
		if err != nil || port != localPort {
			continue
		}
		ip, _, err := splitProcAddress(fields[2], v6)
		if err != nil {
			continue
		}
		remotes[ip] = true
	}
	return remotes
}

// splitProcAddress decodes one "ADDRESS:PORT" pair of a /proc/net/tcp
// row into the canonical IP string (net.IP.String(), so IPv4-mapped
// IPv6 renders as dotted quad) and the decimal port.
func splitProcAddress(addr string, v6 bool) (string, int, error) {
	hexAddr, hexPort, ok := strings.Cut(addr, ":")
	if !ok {
		return "", 0, fmt.Errorf("no port in %q", addr)
	}
	port, err := strconv.ParseInt(hexPort, 16, 32)
	if err != nil {
		return "", 0, fmt.Errorf("port %q: %w", hexPort, err)
	}
	want := 8
	if v6 {
		want = 32
	}
	if len(hexAddr) != want {
		return "", 0, fmt.Errorf("address %q is not %d hex digits", hexAddr, want)
	}
	raw, err := hex.DecodeString(hexAddr)
	if err != nil {
		return "", 0, fmt.Errorf("address %q: %w", hexAddr, err)
	}
	// Undo the per-word little-endian byte order of the kernel.
	ip := make(net.IP, len(raw))
	for word := 0; word < len(raw); word += 4 {
		for b := 0; b < 4; b++ {
			ip[word+b] = raw[word+3-b]
		}
	}
	s := ip.String()
	if s == "" {
		return "", 0, fmt.Errorf("address %q does not render", hexAddr)
	}
	return s, int(port), nil
}
