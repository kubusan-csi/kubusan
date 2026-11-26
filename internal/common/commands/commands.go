// SPDX-License-Identifier: Apache-2.0

package commands

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	k8serror "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"kubusan.io/kubusan/internal/common/config"
)

type Output struct {
	ExitCode int
	// Stdout is the command's standard output, unpolluted.  Report
	// parsers (lvs/vgs/dmsetup tables, sizes, tag lists) must read this
	// field: LVM and libdevmapper write their warnings ("Udev is running
	// and DM_DISABLE_UDEV environment variable is set...") to stderr, and
	// the lab3 incident showed those warnings wedging provisioning once
	// they reached a strconv.ParseInt.
	Stdout []byte
	// Stderr is the command's standard error, kept so callers can log or
	// match error text.  Never feed it to a report parser.
	Stderr []byte
	// Combined is Stdout followed by Stderr.  Use it only for matching
	// error strings on failed commands (LVM reports failures such as
	// "Failed to find logical volume" on stderr) and for error messages,
	// never to parse a successful report.
	Combined []byte
}

// If the command exits with a non-zero status, an error is returned alongside the output.
func RunInContainerContext(ctx context.Context, command ...string) (Output, error) {
	cmd := exec.CommandContext(ctx, command[0], command[1:]...) //nolint:gosec
	cmd.Env = append(cmd.Environ(), "LC_ALL=C")
	cmd.Stdin = nil

	// Capture the streams separately (NOT CombinedOutput): stderr
	// diagnostics must never be spliced into report bytes.  Combined is
	// reconstructed below purely for error-text matching.
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()

	combined := make([]byte, 0, stdout.Len()+stderr.Len())
	combined = append(combined, stdout.Bytes()...)
	combined = append(combined, stderr.Bytes()...)

	output := Output{
		Stdout:   stdout.Bytes(),
		Stderr:   stderr.Bytes(),
		Combined: combined,
	}

	switch e := err.(type) {
	case nil:
		output.ExitCode = 0

	case *exec.ExitError:
		output.ExitCode = e.ExitCode()
		err = fmt.Errorf(
			"command \"%s\" failed with exit code %d: %s",
			strings.Join(command, " "), output.ExitCode, combined,
		)
	default:
		output.ExitCode = -1
		err = fmt.Errorf("command \"%s\" failed: %s: %s", strings.Join(command, " "), err, combined)
	}

	return output, err
}

func RunInContainer(command ...string) (Output, error) {
	return RunInContainerContext(context.Background(), command...)
}

func RunOnHostContext(ctx context.Context, command ...string) (Output, error) {
	return RunInContainerContext(ctx, append([]string{"nsenter", "--target", "1", "--all"}, command...)...)
}

func RunOnHost(command ...string) (Output, error) {
	return RunOnHostContext(context.Background(), command...)
}

func PathExistsOnHost(hostPath string) (bool, error) {
	// We run with hostPID: true so we can see the host's root file system
	containerPath := path.Join("/proc/1/root", hostPath)
	_, err := os.Stat(containerPath)
	if err == nil {
		return true, nil
	} else if errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else {
		return false, err
	}
}

func Dmsetup(args ...string) (Output, error) {
	log := log.FromContext(context.Background())
	log.Info("dmsetup command", "args", args)
	// Use the host's dmsetup
	return RunOnHost(append([]string{"dmsetup"}, args...)...)
}

func DmsetupCreateIdempotent(args ...string) (Output, error) {
	output, err := Dmsetup(append([]string{"create"}, args...)...)

	if err != nil && strings.Contains(string(output.Combined), "resource busy") {
		err = nil // suppress error for idempotency
	}

	return output, err
}

func DmsetupSuspendIdempotent(args ...string) (Output, error) {
	output, err := Dmsetup(append([]string{"suspend"}, args...)...)

	if err != nil && strings.Contains(string(output.Combined), "No such device or address") {
		err = nil // suppress error for idempotency
	}

	return output, err
}

func DmsetupRemoveIdempotent(args ...string) (Output, error) {
	output, err := Dmsetup(append([]string{"remove"}, args...)...)

	if err != nil && strings.Contains(string(output.Combined), "No such device or address") {
		err = nil // suppress error for idempotency
	}

	return output, err
}

// Atomic. Overwrites the profile if it already exists.
func LvmCreateProfile(name string, contents string) error {
	// This should never happen but be extra careful since the name is used to build a path outside the container's
	// mount namespace and container escapes must be prevented.
	if strings.ContainsAny(name, "/") {
		return fmt.Errorf("lvm profile name \"%s\" must not contain a '/' character", name)
	}
	if name == ".." {
		return fmt.Errorf("lvm profile name \"%s\" must not be \"..\"", name)
	}

	// This process runs in the host PID namespace, so the host's root dir is accessible through the init process.
	profileDir := "/proc/1/root/etc/lvm/profile"
	profilePath := path.Join(profileDir, name+".profile")

	f, err := os.CreateTemp(profileDir, "kubusan-*")
	if err != nil {
		return fmt.Errorf("failed to create temporary file for lvm profile \"%s\": %s", name, err)
	}
	fClosed := false
	fRenamed := false
	defer func() {
		if !fClosed {
			if err := f.Close(); err != nil {
				panic(fmt.Sprintf("failed to close lvm profile \"%s\": %s", name, err))
			}
		}
		if !fRenamed {
			if err := os.Remove(f.Name()); err != nil {
				panic(fmt.Sprintf("failed to remove temporary file for lvm profile \"%s\": %s", name, err))
			}
		}
	}()

	if err := f.Chmod(0644); err != nil {
		return fmt.Errorf("failed to chmod lvm profile \"%s\": %s", name, err)
	}
	if _, err := f.WriteString(contents); err != nil {
		return fmt.Errorf("failed to write lvm profile \"%s\": %s", name, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("failed to close lvm profile \"%s\": %s", name, err)
	}
	fClosed = true
	if err := os.Rename(f.Name(), profilePath); err != nil {
		return fmt.Errorf("failed to rename lvm profile \"%s\": %s", name, err)
	}
	fRenamed = true
	return nil
}

// Call an lvm command.
func Lvm(args ...string) (Output, error) {
	log := log.FromContext(context.Background())
	log.Info("LVM command", "args", args)
	// Use the host's lvm
	return RunOnHost(append([]string{"lvm"}, args...)...)
}

// Munge a string into bytes suitable for lvchange --addtag.
func munge(input string) string {
	var sb strings.Builder
	for _, b := range []byte(input) {
		switch {
		case b >= 'a' && b <= 'z':
			fallthrough
		case b >= 'A' && b <= 'Z':
			fallthrough
		case b >= '0' && b <= '9':
			fallthrough
		case b == '/' || b == '=' || b == '.' || b == '-' || b == '_':
			sb.WriteByte(b)
		default:
			sb.WriteString(fmt.Sprintf("#%02X", b))
		}
	}
	return sb.String()
}

// ManagedTag is stamped onto every logical volume the driver creates.
// Crash recovery (docs/4-power-failure-spike.md NF-14) requires it as proof
// of KubuSAN ownership before orphan LVs are reclaimed; LVs predating the
// tag fall back to the binding tag or report-only handling.
var ManagedTag = config.Domain + "/managed"

// Call lvcreate, and filter out errors if device already exists.
func LvmLvCreateIdempotent(binding string, args ...string) (Output, error) {
	prefixArgs := []string{"lvcreate", "--addtag", ManagedTag}
	if binding != "" {
		prefixArgs = append(prefixArgs, "--addtag", config.Domain+"/binding="+munge(binding))
	}
	output, err := Lvm(append(prefixArgs, args...)...)

	if err != nil && strings.Contains(string(output.Combined), "already exists") {
		err = nil // suppress error for idempotency
	}

	return output, err
}

// Call lvcreate, and filter out errors if device is already removed.
func LvmLvRemoveIdempotent(args ...string) (Output, error) {
	output, err := Lvm(append([]string{"lvremove"}, args...)...)

	// ignore both "failed to find" and "Failed to find"
	if err != nil && strings.Contains(string(output.Combined), "ailed to find") {
		err = nil // suppress error for idempotency
	}

	return output, err
}

// Call lvextend, and filter out errors if device is already sized large enough.
func LvmLvExtendIdempotent(args ...string) (Output, error) {
	output, err := Lvm(append([]string{"lvextend"}, args...)...)

	if err != nil && (strings.Contains(string(output.Combined), "matches existing size") || strings.Contains(string(output.Combined), "not larger than existing size")) {
		err = nil // suppress error for idempotency
	}

	return output, err
}

// Low-level check for an exact tag match.
func LvmLvHasTag(vgName string, lvName string, tag string) (bool, error) {
	output, err := Lvm(
		"lvs",
		"--devicesfile", vgName,
		"--select", fmt.Sprintf("lv_tags = {\"%s\"}", tag),
		fmt.Sprintf("%s/%s", vgName, lvName),
	)
	if err != nil {
		return false, err
	}

	// there is output only if the tag is present (stdout only: a stderr
	// warning must not be mistaken for a report row)
	return len(bytes.TrimSpace(output.Stdout)) > 0, nil
}

// Low-level creation of a complete tag.
func LvmLvAddTag(vgName string, lvName string, tag string) error {
	// lvchange succeeds if the tag is already present
	_, err := Lvm(
		"lvchange",
		"--devicesfile", vgName,
		"--addtag", tag,
		fmt.Sprintf("%s/%s", vgName, lvName),
	)
	return err
}

// Low-level removal of a complete tag.
func LvmLvDelTag(vgName string, lvName string, tag string) error {
	// lvchange succeeds if the tag is already removed
	_, err := Lvm(
		"lvchange",
		"--devicesfile", vgName,
		"--deltag", tag,
		fmt.Sprintf("%s/%s", vgName, lvName),
	)
	return err
}

// Low-level grab of all tags on an lv.
func LvmLvGetTags(vgName string, lvName string) ([]string, error) {
	output, err := Lvm(
		"lvs",
		"--devicesfile", vgName,
		"--options", "lv_tags",
		"--noheadings",
		fmt.Sprintf("%s/%s", vgName, lvName),
	)
	if err != nil {
		return nil, err
	}
	return strings.Split(strings.TrimSpace(string(output.Stdout)), ","), nil
}

// We are going to emulate a key=counter store on top of lvm tags,
// where counter is a monotonically-increasing integer.  To do this,
// we read all tags, select only the tags with matching key, and
// ignore any tags with value smaller than the maximum.  If no tag
// matches, assume value is 0.

// Return the current value of the counter.  Does not modify the lv.
func LvmLvGetCounter(vgName string, lvName string, key string) (int64, error) {
	tags, err := LvmLvGetTags(vgName, lvName)
	if err != nil {
		return 0, err
	}
	value := int64(0)
	for _, tag := range tags {
		suffix, ok := strings.CutPrefix(tag, key+"=")
		if !ok {
			continue
		}
		candidate, err := strconv.ParseInt(suffix, 10, 64)
		if err == nil && candidate > value {
			value = candidate
		}
	}
	return value, nil
}

// Idempotently update the value of a counter.  Attempts to remove
// any lower values, but succeeds even if that cleanup fails.  Returns
// the latest value, which may be larger than the input.
func LvmLvUpdateCounterIfLower(vgName string, lvName string, key string, value int64) (int64, error) {
	// First, stick in the requested value.
	if err := LvmLvAddTag(vgName, lvName, fmt.Sprintf("%s=%d", key, value)); err != nil {
		return 0, err
	}

	// Then walk the keys, pruning as we go.
	tags, err := LvmLvGetTags(vgName, lvName)
	if err != nil {
		return 0, err
	}
	value = 0
	for _, tag := range tags {
		suffix, ok := strings.CutPrefix(tag, key+"=")
		if !ok {
			continue
		}
		candidate, err := strconv.ParseInt(suffix, 10, 64)
		switch {
		case err != nil:
			_ = LvmLvDelTag(vgName, lvName, tag)
		case candidate > value:
			_ = LvmLvDelTag(vgName, lvName, fmt.Sprintf("%s=%d", key, value))
			value = candidate
		case candidate < value:
			_ = LvmLvDelTag(vgName, lvName, tag)
		}
	}
	return value, nil
}

// Return the current size of the LV.
func LvmSize(vgName string, lvName string) (int64, error) {
	output, err := Lvm(
		"lvs",
		"--devicesfile", vgName,
		"--options", "lv_size",
		"--units", "b",
		"--no-headings",
		"--no-suffix",
		vgName+"/"+lvName,
	)
	if err != nil {
		return 0, err
	}
	// stdout only: an LVM warning on stderr must not reach ParseInt
	// (lab3 incident with DM_DISABLE_UDEV=1).
	return strconv.ParseInt(strings.TrimSpace(string(output.Stdout)), 10, 64)
}

// BlockDeviceSize reports the current size of a block device path on the
// host, in bytes.
func BlockDeviceSize(devicePath string) (int64, error) {
	output, err := RunOnHost("blockdev", "--getsize64", devicePath)
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(strings.TrimSpace(string(output.Stdout)), 10, 64)
}

// LvmLvInfo describes one logical volume as reported by lvs.
type LvmLvInfo struct {
	Name      string
	Role      string // lv_role: "thin", "thin_pool", "thick", ...
	Pool      string // thin pool of a thin LV or snapshot; empty otherwise
	SizeBytes int64
	// CreatedAt is the LV creation time (lv_time).  It is the zero time
	// when LVM did not report a parseable value, so age-based decisions
	// can skip such LVs gracefully.
	CreatedAt time.Time
	Tags      []string
}

// IsThin reports whether the LV is a thin LV or a snapshot of one.
func (i LvmLvInfo) IsThin() bool {
	return i.Pool != ""
}

// IsThinPool reports whether the LV is itself a thin pool.
func (i LvmLvInfo) IsThinPool() bool {
	return strings.Contains(i.Role, "thin_pool")
}

// List the logical volumes of a volume group.  LVM's default report hides
// internal LVs (thin pool metadata, outer LVs of raids); they disappear
// together with their parent and must never be handled individually.
func LvmListLVs(vgName string) ([]LvmLvInfo, error) {
	output, err := Lvm(
		"lvs",
		"--devicesfile", vgName,
		vgName,
		"--options", "lv_name,lv_role,pool_lv,lv_size,lv_time,lv_tags",
		"--separator", "|",
		"--noheadings",
		"--nosuffix",
		"--units", "b",
	)
	if err != nil {
		return nil, err
	}

	// stdout only, so stderr warnings cannot produce phantom rows.
	lines := strings.Split(string(output.Stdout), "\n")
	listed := make([]LvmLvInfo, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Split(line, "|")
		if len(fields) < 6 {
			return nil, fmt.Errorf("unexpected lvs output line %q", line)
		}
		size, err := strconv.ParseInt(strings.TrimSpace(fields[3]), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("could not parse LV size in %q: %w", line, err)
		}
		info := LvmLvInfo{
			Name:      strings.TrimSpace(fields[0]),
			Role:      strings.TrimSpace(fields[1]),
			Pool:      strings.TrimSpace(fields[2]),
			SizeBytes: size,
		}
		if info.Pool == "-" {
			info.Pool = ""
		}
		// lv_time comes as "YYYY-MM-DD HH:MM:SS +ZZZZ" (verified on a
		// live host); an unparsable time leaves CreatedAt zero, which
		// the orphan predicate treats as "keep".
		if created, err := time.Parse("2006-01-02 15:04:05 -0700", strings.TrimSpace(fields[4])); err == nil {
			info.CreatedAt = created
		}
		for _, tag := range strings.Split(fields[5], ",") {
			if tag = strings.TrimSpace(tag); tag != "" && tag != "-" {
				info.Tags = append(info.Tags, tag)
			}
		}
		listed = append(listed, info)
	}
	return listed, nil
}

// Run a command with nbd-client.
func nbdClient(args ...string) (Output, error) {
	log := log.FromContext(context.Background())
	log.Info("nbd-client command", "args", args)
	// nbd-client lives in our container, so sharing --mount (part
	// of --all) would cause ENOENT (if the host has not installed
	// nbd) or other problems (if the host version lacks -i). But
	// netlink sockets may cause EACCES if we don't share --net.
	return RunInContainer(append([]string{"nsenter", "--target", "1", "--net", "nbd-client"}, args...)...)
}

var (
	nbdClientURIPattern       = regexp.MustCompile(`nbd://([^/]*)/(\S*)`)
	nbdClientConnectedPattern = regexp.MustCompile(`Connected /dev/(\S*)`)
)

// Connect to the NBD server at uri, and return the nbdX device that was
// allocated. For safety, /sys/block/nbdX/backend will contain uri.
func NBDClientConnect(uri string) (string, error) {
	// nbd-client doesn't take URIs, so we have to break up the input
	matches := nbdClientURIPattern.FindStringSubmatch(uri)
	if matches == nil {
		return "", k8serror.NewBadRequest("could not parse NBD URI")
	}

	output, err := nbdClient("--identifier", uri, "--connections", "8", "--name", matches[2], matches[1])
	if err != nil {
		return "", err
	}

	match := nbdClientConnectedPattern.FindSubmatch(output.Combined)
	if match == nil {
		log := log.FromContext(context.Background())
		log.Info("nbd-client output", "output", output.Combined)
		return "", k8serror.NewBadRequest("could not parse NBD device from nbd-client")
	}

	return string(match[1]), nil
}

// Return the backend uri associated with the NBD client device, or the
// empty string if it does not appear to be a kubusan nbd client.
func NBDClientBackend(device string) (string, error) {
	output, err := RunOnHost("cat", "/sys/block/"+device+"/backend")
	if err != nil {
		return "", err
	}

	return strings.TrimSuffix(string(output.Stdout), "\n"), nil
}

// Disconnect the NBD client device, if it is still associated with the
// given backend uri (if the device is already disconnected or is associated
// with a different uri, this command is a safe no-op).
func NBDClientDisconnect(uri, device string) error {
	// By itself, this function has a TOCTTOU race. But as long as
	// the caller uses a mutex around this function, we know that
	// no other kubusan thread can win the race between our
	// backend check and the actual disconnect call.
	if backend, err := NBDClientBackend(device); err != nil || backend != uri {
		return err
	}
	// TODO: Once the kernel and nbd-client support it, we should pass
	// --identifier uri to the disconnect call for even more safety.
	// See upstream project issue #88.
	_, err := nbdClient("--disconnect", "/dev/"+device)
	return err
}

// NBDClientReachable probes the NBD transport behind a client device with a
// single direct 4 KiB read (issue #86).  The sysfs attributes of an nbd
// device (backend identifier, pid) SURVIVE a dead socket: the kernel keeps
// the device configured while anything (our dm stack) references it, so
// reading the identifier says "connected" even when every data connection
// to the export has been torn down.  Reading through the device is the only
// reality check for "the export is still reachable over this connection".
// Returns:
//   - true, nil  - the read succeeded: the transport is alive;
//   - false, nil - the read failed with EIO: the connection is dead and I/O
//     against it errors immediately;
//   - false, err - inconclusive (device unopenable, transport HUNG so the
//     probe timed out, ...): callers must keep treating the connection as
//     alive and let other signals decide.
func NBDClientReachable(device string) (bool, error) {
	const probeSeconds = 5
	// The outer context deadline is generous: the host-side `timeout`
	// wrapper fires first, so even a dd stuck in uninterruptible D state
	// against a hung transport is SIGILL-killed inside the host without
	// this process having to wait for it.
	ctx, cancel := context.WithTimeout(context.Background(), (2*probeSeconds+5)*time.Second)
	defer cancel()
	output, err := RunOnHostContext(ctx, "timeout", "-s", "KILL", strconv.Itoa(probeSeconds),
		"dd", "if=/dev/"+device, "of=/dev/null", "bs=4k", "count=1", "iflag=direct")
	if err == nil {
		return true, nil
	}
	if strings.Contains(string(output.Combined), "Input/output error") {
		return false, nil
	}
	return false, err
}
