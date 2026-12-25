// SPDX-License-Identifier: Apache-2.0

package validate

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Finding KSA-13 (issue #302): every path a CSI request supplies is
// acted on by the privileged node plugin, so Path must refuse anything
// that leaves the kubelet root — including the two shapes that hide from
// a naive check: a ".." element behind a prefix that looks legitimate,
// and a sibling whose name merely starts with the root's name.

const testRoot = "/var/lib/kubelet"

func TestPathAcceptsKubeletPaths(t *testing.T) {
	tests := []struct {
		name string
		root string
		path string
	}{
		{"staging globalmount", testRoot, "/var/lib/kubelet/plugins/kubernetes.io/csi/driver/volumes/0a1b2c3d/globalmount"},
		{"pod mount target", testRoot, "/var/lib/kubelet/pods/6f1e2d3c-0b0a-4567-89ab-cdef01234567/volumes/kubernetes.io~csi/pvc-1/mount"},
		{"pod volumeDevices symlink target", testRoot, "/var/lib/kubelet/plugins/kubernetes.io/csi/volumeDevices/publish/pvc-1/6f1e2d3c"},
		{"openshift node plugin path", testRoot, "/var/lib/kubelet/plugins/kubusan-node/socket"},
		{"custom root", "/srv/kubelet", "/srv/kubelet/pods/uid/volumes/kubernetes.io~csi/pvc-1/mount"},
		{"root with trailing slash", testRoot + "/", "/var/lib/kubelet/pods/uid/mount"},
		{"path with redundant separators", testRoot, "/var/lib/kubelet//pods/uid/./mount"},
		{"tail that does not exist yet", testRoot, "/var/lib/kubelet/pods/uid/volumes/kubernetes.io~csi/pvc-nothing/mount"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if err := Path(tc.path, tc.root, "target path"); err != nil {
				t.Errorf("Path(%q, %q) = %v, want nil", tc.path, tc.root, err)
			}
		})
	}
}

func TestPathRejectsEscapes(t *testing.T) {
	tests := []struct {
		name     string
		root     string
		path     string
		wantCode codes.Code
		wantMsg  string // substring; names the field
	}{
		{"empty", testRoot, "", 0, "cannot be empty"},
		{"relative", testRoot, "pods/uid/mount", 0, "absolute path"},
		{"dot-relative", testRoot, "./pods/uid/mount", 0, "absolute path"},
		{"traversal from the root", testRoot, "/var/lib/kubelet/../../etc/shadow", 0, "parent-directory element"},
		{"leading traversal", testRoot, "../../etc/shadow", 0, "absolute path"},
		{"embedded traversal", testRoot, "/etc/passwd/../../var/lib/kubelet/x", 0, "parent-directory element"},
		{"parent link then traversal", testRoot, "/var/lib/kubelet/pods/../../etc/shadow", 0, "parent-directory element"},
		// The boundary case: string-prefix confinement would accept
		// this, path-element confinement does not.
		{"sibling with the root as name prefix", testRoot, "/var/lib/kubelet-evil/pvc-1/mount", 0, "kubelet root"},
		{"root itself", testRoot, testRoot, 0, "kubelet root"},
		{"outside", testRoot, "/etc/shadow", 0, "kubelet root"},
		{"filesystem root", testRoot, "/", 0, "kubelet root"},
		{"host root under a custom root", "/srv/kubelet", "/etc", 0, "kubelet root"},
		{"empty root rejects everything", "", testRoot + "/pods/uid/mount", codes.Internal, "no kubelet root"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			want := tc.wantCode
			if want == 0 {
				want = codes.InvalidArgument
			}
			err := Path(tc.path, tc.root, "target path")
			if err == nil {
				t.Fatalf("Path(%q, %q) = nil, want rejection", tc.path, tc.root)
			}
			if got := status.Code(err); got != want {
				t.Errorf("code = %v, want %v (%v)", got, want, err)
			}
			if want == codes.InvalidArgument && !strings.Contains(err.Error(), "target path") {
				t.Errorf("error must name the request field: %v", err)
			}
			if !strings.Contains(err.Error(), tc.wantMsg) {
				t.Errorf("error = %v, want it to mention %q", err, tc.wantMsg)
			}
		})
	}
}

// A symlink anywhere along the path may not lead out of the root; a
// path whose last elements simply do not exist yet is still fine.
func TestPathSymlinkConfinement(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()

	link := filepath.Join(root, "pods")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	inner := filepath.Join(root, "plugins")
	if err := os.MkdirAll(inner, 0o750); err != nil {
		t.Fatal(err)
	}
	innerLink := filepath.Join(inner, "kubusan-node")
	if err := os.Symlink(filepath.Join(root, "real-node"), innerLink); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "real-node"), 0o750); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name    string
		path    string
		wantErr bool
	}{
		{"through an escaping symlink", filepath.Join(link, "uid", "volumes", "kubernetes.io~csi", "pvc-1", "mount"), true},
		{"at the escaping symlink itself", link, true},
		{"through a symlink that stays inside", filepath.Join(innerLink, "socket"), false},
		{"plain path inside the root", filepath.Join(inner, "kubernetes.io", "pvc-1", "globalmount"), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := Path(tc.path, root, "staging target path")
			if tc.wantErr && err == nil {
				t.Fatalf("Path(%q) = nil, want rejection", tc.path)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("Path(%q) = %v, want nil", tc.path, err)
			}
			if tc.wantErr && !strings.Contains(err.Error(), "symbolic link") {
				t.Errorf("error = %v, want it to name the symbolic link", err)
			}
		})
	}
}

// A root that is itself a symlink is a legitimate installation (an
// admin moved the kubelet data directory); either spelling of a path
// under it is valid, and neither may escape the resolved root.
func TestPathSymlinkedRoot(t *testing.T) {
	realRoot := t.TempDir()
	parent := t.TempDir()
	link := filepath.Join(parent, "kubelet")
	if err := os.Symlink(realRoot, link); err != nil {
		t.Fatal(err)
	}

	for _, root := range []string{link, realRoot} {
		inside := filepath.Join(link, "pods", "uid", "mount")
		if err := Path(inside, root, "target path"); err != nil {
			t.Errorf("Path(%q, %q) with root %q = %v, want nil", inside, root, root, err)
		}
		resolvedInside := filepath.Join(realRoot, "pods", "uid", "mount")
		if err := Path(resolvedInside, root, "target path"); err != nil {
			t.Errorf("Path(%q, %q) with root %q = %v, want nil", resolvedInside, root, root, err)
		}
	}

	elsewhere := filepath.Join(t.TempDir(), "elsewhere")
	if err := Path(elsewhere, link, "target path"); err == nil {
		t.Errorf("Path(%q, %q) = nil, want rejection", elsewhere, link)
	}
}

// Issue #411: a raw-block volume is staged by symlinking the staging
// path onto the driver's own device-mapper wrapper, so a symlink that
// lands under the driver's dm namespace is the supported shape and must
// be accepted once the device exists.  The exception is name-scoped to
// the prefix the driver itself creates; every other landing outside the
// root stays refused, and a dangling symlink keeps the ordinary
// not-yet-existing-tail rule unchanged.
func TestPathBlockLandingOnDriverDevice(t *testing.T) {
	dmDir := filepath.Join(t.TempDir(), "mapper")
	restore := SetDriverDevicePrefixForTest(filepath.Join(dmDir, "kubusan-"))
	defer restore()

	root := t.TempDir()
	if err := os.MkdirAll(dmDir, 0o750); err != nil {
		t.Fatal(err)
	}
	write := func(p string) string {
		t.Helper()
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	// Plain files stand in for the dm devices; Path only resolves.
	upper := write(driverDevicePrefix + "upper-pvc-1")
	lower := write(driverDevicePrefix + "lower-pvc-1")
	// A name in the same directory without the driver prefix is not
	// part of the driver's namespace.
	foreign := write(filepath.Join(dmDir, "system-disk"))

	stageDir := filepath.Join(root, "plugins/kubernetes.io/csi/driver/volumes/0a1b")
	if err := os.MkdirAll(stageDir, 0o750); err != nil {
		t.Fatal(err)
	}
	land := func(name, target string) string {
		t.Helper()
		p := filepath.Join(stageDir, name)
		if err := os.Symlink(target, p); err != nil {
			t.Fatal(err)
		}
		return p
	}

	// The udev spelling of a dm device (issue #424): udev keeps
	// /dev/mapper/<name> as a symlink onto ../dm-N, so the final
	// landing (/dev/dm-N) carries no name to match at all — the
	// exception must consult the intermediate hop that does.
	dmNodes := filepath.Dir(dmDir)
	write(filepath.Join(dmNodes, "dm-7"))
	write(filepath.Join(dmNodes, "dm-8"))
	udevName := filepath.Join(dmDir, "kubusan-upper-pvc-udev")
	if err := os.Symlink("../dm-7", udevName); err != nil {
		t.Fatal(err)
	}
	foreignName := filepath.Join(dmDir, "system-dm-8")
	if err := os.Symlink("../dm-8", foreignName); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name    string
		path    string
		wantErr bool
	}{
		{"staging symlink onto the upper device", land("globalmount", upper), false},
		{"staging symlink onto the lower device", land("lowermount", lower), false},
		{"chain through the staging symlink", land("chain", filepath.Join(stageDir, "globalmount")), false},
		{"staging symlink through the udev indirection", land("udev", udevName), false},
		{"dangling symlink onto the device namespace", land("gone", driverDevicePrefix+"upper-pvc-removed"), false},
		{"dangling symlink to a foreign path", land("gone-elsewhere", "/nonexistent/kubusan-thing"), false},
		{"symlink into the dm directory outside the prefix", land("foreign", foreign), true},
		{"udev indirection under a foreign name", land("foreign-udev", foreignName), true},
		{"symlink to a plain outside file", land("etc", "/etc/passwd"), true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := Path(tc.path, root, "staging target path")
			if tc.wantErr && err == nil {
				t.Fatalf("Path(%q) = nil, want rejection", tc.path)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("Path(%q) = %v, want nil", tc.path, err)
			}
			if tc.wantErr && !strings.Contains(err.Error(), "symbolic link") {
				t.Errorf("error = %v, want it to name the symbolic link", err)
			}
		})
	}
}

// Issue #617: a linear-mode raw-block volume has no dm wrapper, so
// NodeStageVolume's staging symlink lands on the bare LVM device
// /dev/<vg>/<lv> - neither inside the kubelet root nor in the driver's
// dm namespace.  Path therefore accepts an extra landing the caller
// vouches for: the request volume's own device, matched EXACTLY (the
// caller learns it from the Volume CR addressed by the request's
// volumeId, so the exception is device-scoped, not a blanket /dev
// allowance).
func TestPathBlockLandingOnVolumeDevice(t *testing.T) {
	root := t.TempDir()
	vgDir := filepath.Join(t.TempDir(), "test-vg1")
	if err := os.MkdirAll(vgDir, 0o750); err != nil {
		t.Fatal(err)
	}
	// Plain files stand in for the LVM device nodes; Path only resolves.
	device := filepath.Join(vgDir, "pvc-1")
	other := filepath.Join(vgDir, "pvc-2")
	suffix := device + "-tail"
	for _, p := range []string{device, other, suffix} {
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	stageDir := filepath.Join(root, "plugins/kubernetes.io/csi/driver/volumes/0a1b")
	if err := os.MkdirAll(stageDir, 0o750); err != nil {
		t.Fatal(err)
	}
	land := func(name, target string) string {
		t.Helper()
		p := filepath.Join(stageDir, name)
		if err := os.Symlink(target, p); err != nil {
			t.Fatal(err)
		}
		return p
	}

	vouched := land("globalmount", device)

	tests := []struct {
		name    string
		path    string
		devices []string
		wantErr bool
	}{
		{"staging symlink onto the vouched device", vouched, []string{device}, false},
		{"chain through the staging symlink", land("chain", filepath.Join(stageDir, "globalmount")), []string{device}, false},
		{"same shape without a vouched device", vouched, nil, true},
		{"empty vouched device excuses nothing", vouched, []string{""}, true},
		{"another volume's device", land("other", other), []string{device}, true},
		{"name-extension of the device", land("suffix", suffix), []string{device}, true},
		{"foreign target despite a vouched device", land("etc", "/etc/passwd"), []string{device}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := Path(tc.path, root, "staging target path", tc.devices...)
			if tc.wantErr && err == nil {
				t.Fatalf("Path(%q) = nil, want rejection", tc.path)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("Path(%q) = %v, want nil", tc.path, err)
			}
			if tc.wantErr && !strings.Contains(err.Error(), "symbolic link") {
				t.Errorf("error = %v, want it to name the symbolic link", err)
			}
		})
	}
}

// The landing exception is name-scoped, not a blanket /dev allowance:
// against the production prefix constant, a symlink onto another device
// (/dev/null exists on every Linux machine) stays refused.
func TestPathBlockLandingExceptionIsNameScoped(t *testing.T) {
	if driverDevicePrefix != "/dev/mapper/kubusan-" {
		t.Fatalf("production prefix = %q, want the driver's dm namespace", driverDevicePrefix)
	}
	root := t.TempDir()
	link := filepath.Join(root, "globalmount")
	if err := os.Symlink("/dev/null", link); err != nil {
		t.Fatal(err)
	}
	err := Path(link, root, "staging target path")
	if err == nil {
		t.Fatalf("Path(%q) = nil, want rejection — only %s* names may land outside the root",
			link, driverDevicePrefix)
	}
	if !strings.Contains(err.Error(), "symbolic link") {
		t.Errorf("error = %v, want it to name the symbolic link", err)
	}
}
