// SPDX-License-Identifier: Apache-2.0

package validate

import (
	"os"
	"path/filepath"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// driverDevicePrefix is the device-mapper namespace the driver itself
// creates — /dev/mapper/kubusan-upper-* and /dev/mapper/kubusan-lower-*
// (internal/common/dm).  A request path that reaches outside the kubelet
// root through a symlink is accepted exactly when it lands under this
// prefix: the raw-block staging symlink names the dm wrapper deliberately
// (issue #411), and no other landing is excused.  A package variable so
// tests can fake the namespace without a real dm device; production
// never reassigns it.
var driverDevicePrefix = "/dev/mapper/kubusan-"

// SetDriverDevicePrefixForTest replaces the driver device namespace that
// Path's raw-block landing exception accepts and returns the restore
// function.  Test seam only (see driverDevicePrefix).
func SetDriverDevicePrefixForTest(prefix string) (restore func()) {
	old := driverDevicePrefix
	driverDevicePrefix = prefix
	return func() { driverDevicePrefix = old }
}

// Path validates a file-system path handed to the driver by a CSI
// request against the kubelet root directory (finding KSA-13, issue
// #302).  `field` names the request field in the error message.
//
// Every node RPC acts on a path that comes straight over the socket:
// bind mounts are created and torn down, symlinks are written, teardown
// removes paths, xfs_growfs is pointed at one.  The node plugin runs
// privileged with the host's mount namespace, so an unconfined path is
// an unconfined mount, unmount or delete anywhere on the host.
// Confining it costs nothing operationally: kubelet always stages under
// `<root>/plugins/...` and publishes under `<root>/pods/...` — upstream
// Kubernetes and OpenShift alike — so a real request satisfies this by
// construction.  A kubelet started with a relocated --root-dir is the
// one case that needs the escape hatch, KUBUSAN_KUBELET_ROOT_DIR
// (see config.KubeletRootDir).
//
// The checks, in order:
//   - the path must be non-empty and absolute;
//   - it must not contain a ".." element at all.  Cleaning alone is not
//     enough: the kernel resolves ".." AFTER following the symlinks in
//     front of it, so "/root/link/.." means two different things
//     depending on where "link" points.  Banning the element removes
//     that ambiguity;
//   - what is left is judged on the path it really leads to: the deepest
//     EXISTING prefix, with symlinks resolved, plus the remaining
//     elements verbatim (the tail of a kubelet path legitimately does
//     not exist yet — kubelet creates the leaf itself, and NodeStage is
//     called on the empty globalmount directory).  That result must lie
//     strictly inside the root, compared by whole path ELEMENTS, so the
//     sibling "/var/lib/kubelet-evil" of the root "/var/lib/kubelet" is
//     refused while "/var/lib/kubelet/plugins/..." is accepted.  A path
//     nothing of which exists at all is judged on its cleaned form.
//
// The root may be given in any of its spellings, and so may the path: a
// root that is itself a symlink (/var/lib/kubelet -> /mnt/kubelet) is
// confined by its resolved form as well, which is what makes a request
// written through either spelling work while an escape still fails.
//
// One landing outside the root is legitimate: RAW BLOCK volumes.  The
// driver stages a block volume by symlinking the staging path onto its
// own device-mapper wrapper (NodeStageVolume does
// os.Symlink(volume.Status.Path, stagingTargetPath), and publish chains
// a symlink through it), so the kubelet-shaped request path — staging
// dir under the root, device symlink inside it — resolves to
// /dev/mapper/kubusan-upper-<volume>, outside the root BY DESIGN (the
// supported shape, issue #411).  A containment failure that came
// through a symlink is therefore accepted when a hop of that symlink
// chain lies under the driver's dm namespace (driverDevicePrefix):
// udev spells /dev/mapper/<name> as a symlink onto ../dm-N, so the
// chain is consulted hop by hop, not just its final landing
// (issue #424).  The exception
// is name-scoped to the prefix the driver itself creates: an escape to
// any other target, /dev included, stays refused.  A dangling symlink
// keeps the ordinary rule — its not-yet-existing tail is judged
// verbatim, so it is accepted under the root like any missing leaf.
//
// A second, caller-vouched raw-block landing (issue #617): linear-mode
// volumes have no dm wrapper, so NodeStageVolume's staging symlink
// lands on the bare LVM device /dev/<vg>/<lv> — outside the root and
// outside the dm namespace.  Callers that know which volume a request
// addresses pass that volume's own Status.Path as a deviceLanding, and
// a symlink hop EXACTLY equal to it is accepted.  The exception is
// therefore narrower than the dm-prefix one (which excuses every name
// in the driver's namespace): only the device of the very volume the
// request names, as recorded by the controller, is excused — a hop
// that merely shares the device's name prefix, or another volume's
// device, stays refused.
func Path(p, root, field string, deviceLandings ...string) error {
	if p == "" {
		return status.Errorf(codes.InvalidArgument, "%s cannot be empty", field)
	}
	if !filepath.IsAbs(p) {
		return status.Errorf(codes.InvalidArgument, "%s must be an absolute path, got %q", field, p)
	}
	for _, elem := range strings.Split(p, string(filepath.Separator)) {
		if elem == ".." {
			return status.Errorf(codes.InvalidArgument, "%s must not contain a parent-directory element, got %q", field, p)
		}
	}

	root = filepath.Clean(root)
	if root == "." {
		// Not the caller's fault: a driver that starts without a kubelet
		// root must refuse every request rather than serve unconfined.
		return status.Error(codes.Internal, "no kubelet root directory configured")
	}
	// A root that is itself a symlink (or that contains one) is
	// legitimate: /var/lib/kubelet -> /mnt/kubelet.  Confine against both
	// spellings, so a request may use either, while anything that ends up
	// outside the real root is still refused.
	roots := []string{root}
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		if resolved = filepath.Clean(resolved); resolved != root {
			roots = append(roots, resolved)
		}
	}

	clean := filepath.Clean(p)
	resolved := resolveExistingPrefix(clean)
	if strictlyInside(resolved, roots) {
		return nil
	}
	if resolved != clean {
		// The failure came through a symlink.  Raw-block volumes
		// legitimately land on the driver's own dm wrapper (see the
		// Path doc) — but the CHAIN, not just its end, carries that
		// namespace: udev keeps /dev/mapper/<name> as a symlink onto
		// ../dm-N (issue #424), so the fully resolved landing
		// /dev/dm-N holds no name to match at all.  Walk the hops:
		// a landing inside the root or under the driver's dm
		// namespace is the staging shape kubelet drives us with.
		// The walk is bounded so a symlink loop cannot hang
		// validation, and a hop that is not a symlink stops it.
		hop := clean
		for depth := 0; depth < 8; depth++ {
			target, err := os.Readlink(hop)
			if err != nil {
				break
			}
			if !filepath.IsAbs(target) {
				target = filepath.Join(filepath.Dir(hop), target)
			}
			hop = filepath.Clean(target)
			if strictlyInside(hop, roots) {
				return nil
			}
			if driverDevicePrefix != "" && strings.HasPrefix(hop, driverDevicePrefix) {
				return nil
			}
			if hopOnVouchedDevice(hop, deviceLandings) {
				return nil
			}
		}
		return status.Errorf(codes.InvalidArgument,
			"%s %q leads outside the kubelet root %s through a symbolic link", field, p, root)
	}
	return status.Errorf(codes.InvalidArgument,
		"%s %q must stay inside the kubelet root %s", field, p, root)
}

// hopOnVouchedDevice reports whether a symlink hop is exactly one of
// the device paths the caller vouched for (issue #617, see Path).  The
// match is exact — a prefix test here would re-open the sibling hole
// KSA-13 closed for the root itself — and empty landings excuse
// nothing, so a caller that could not read the volume simply keeps the
// ordinary rule.
func hopOnVouchedDevice(hop string, deviceLandings []string) bool {
	for _, device := range deviceLandings {
		if device == "" {
			continue
		}
		if hop == filepath.Clean(device) {
			return true
		}
	}
	return false
}

// strictlyInside reports whether p lies below one of roots.  The test
// goes through Rel, i.e. over whole path elements: a string-prefix test
// would accept "/var/lib/kubelet-evil/x" for the root
// "/var/lib/kubelet" (finding KSA-13).  A path equal to a root is not
// "inside" it: no volume is ever staged at the kubelet root itself.
func strictlyInside(p string, roots []string) bool {
	for _, root := range roots {
		rel, err := filepath.Rel(root, p)
		if err != nil {
			continue
		}
		if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		return true
	}
	return false
}

// resolveExistingPrefix follows symlinks through the longest prefix of p
// that exists and appends the remaining (not yet existing) elements
// verbatim, so a request for a path kubelet has not created yet is still
// judged on the part that can hide a symlink escape.  A path whose root
// does not exist at all is returned unchanged: the cleaned request is
// then the best evidence available.
func resolveExistingPrefix(p string) string {
	tail := ""
	cur := p
	for {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			if tail == "" {
				return filepath.Clean(resolved)
			}
			return filepath.Join(resolved, tail)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return p
		}
		tail = filepath.Join(filepath.Base(cur), tail)
		cur = parent
	}
}
