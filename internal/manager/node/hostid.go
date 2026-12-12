// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	corev1 "k8s.io/api/core/v1"
	k8serror "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"kubusan.io/kubusan/internal/common/commands"
	"kubusan.io/kubusan/internal/common/config"
)

// The sanlock lock manager behind lvmlockd identifies each host of a
// shared VG by a numeric host_id that (a) must be unique among all hosts
// touching the VG and (b) must survive reboots - it is baked into the
// lockspace bookkeeping on the shared disk.  lvm reads it from
// local/host_id in the host's /etc/lvm/lvmlocal.conf.
//
// docs/1 made that the admin's problem ("must be unique per node ...
// write each node's file through a channel that can vary per machine").
// The driver can hand the ids out collision-free by itself: the node
// controller reserves one entry per node in a single ConfigMap, where
// every write carries a resourceVersion (optimistic concurrency), so two
// nodes booting at the same instant can never claim the same id.  The
// id is bound to the node name and therefore stable across reboots and
// driver upgrades.  Entries of deleted nodes are deliberately kept:
// reusing a historical host_id on a VG that host once registered on
// would be exactly the collision sanlock is looking for, and 2000 slots
// outlive any realistic node churn.  (A GC that forgets ids only once
// their VGs demonstrably hold no sanlock state is a future refinement,
// not a prerequisite.)
//
// RE-KEYS (issue #351): writing a DIFFERENT id over one the running
// lock stack already registered is the dangerous direction.  The
// effective host_id of the live sanlock daemon is fixed per lockspace
// at add_lockspace time (the id the lvm client that ran
// "vgchange --lock-start" carried in from lvmlocal.conf); a later
// rewrite of lvmlocal.conf does NOT reach the running pair.  While the
// two disagree, leases are renewed under the old id and claimed under
// the new one - a split-brain on the shared VG (measured in the
// v0.21.0-rc1 lab: takeover stalls, D-state cascades).  The
// HostProvisioner therefore verifies the daemon's view after every
// (re-)write and restarts the KubuSAN-managed lock stack on a
// disagreement, instead of reporting success.  Two consequences are
// worth spelling out for anyone tempted to recycle the ConfigMap:
//
//   - Re-keying nodes of a VG whose lease area still carries the
//     PREVIOUS registration requires a lease reset of that VG (or
//     stable ids across installs): the old id's delta-lease slot on
//     disk stays written until sanlock cleans it, so ids of nodes that
//     ever touched the VG must never be handed out again - the reason
//     entries survive node deletion (see above).
//   - Host-managed lock stacks (docs/1 adoption mode) are honoured,
//     never fought: on those hosts the provisioner reports the
//     mismatch (event + status condition) and waits; restarting
//     systemd-managed sanlock/lvmlockd stays the administrator's call.

// reserveHostID returns this node's host_id, reserving the lowest free
// id in config.MinHostID..config.MaxHostID on first sight of the node.
// A conflict against another node's concurrent reservation is not
// retried here: the caller (HostProvisioner) re-runs the whole step on
// its next pass, which re-reads the map and picks the next free id.
func reserveHostID(ctx context.Context, c client.Client, nodeName string) (int, error) {
	cm := &corev1.ConfigMap{}
	key := client.ObjectKey{Namespace: config.Namespace, Name: config.HostIDConfigMapName}
	if err := c.Get(ctx, key, cm); err != nil {
		if !k8serror.IsNotFound(err) {
			return 0, fmt.Errorf("could not read ConfigMap %s/%s: %w", config.Namespace, config.HostIDConfigMapName, err)
		}
		return createHostIDMap(ctx, c, nodeName)
	}

	if raw, ok := cm.Data[nodeName]; ok {
		id, err := parseHostID(raw)
		if err != nil {
			// Our own record is corrupt (someone hand-edited the map).
			// Replace it with a fresh reservation; the node's
			// lvmlocal.conf follows on the next write.
			id = 0
		}
		if id != 0 {
			return id, nil
		}
	}

	used := usedHostIDs(cm.Data, nodeName)
	id, err := freeHostID(used)
	if err != nil {
		return 0, err
	}
	if cm.Data == nil {
		cm.Data = map[string]string{}
	}
	cm.Data[nodeName] = strconv.Itoa(id)
	if err := c.Update(ctx, cm); err != nil {
		return 0, fmt.Errorf("could not reserve host_id %d for node %s: %w", id, nodeName, err)
	}
	return id, nil
}

// createHostIDMap publishes a brand-new assignment map containing just
// this node.  A AlreadyExists race with another node is surfaced as an
// error; the retry reads the winner's map and extends it.
func createHostIDMap(ctx context.Context, c client.Client, nodeName string) (int, error) {
	id := config.MinHostID
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: config.Namespace,
			Name:      config.HostIDConfigMapName,
			Labels:    config.CommonLabels,
			Annotations: map[string]string{
				config.Domain + "/managed": "reserves unique sanlock host_ids per node; do not edit (see kubusan docs, docs/1-getting-started.md)",
			},
		},
		Data: map[string]string{nodeName: strconv.Itoa(id)},
	}
	if err := c.Create(ctx, cm); err != nil {
		return 0, fmt.Errorf("could not create ConfigMap %s/%s: %w", config.Namespace, config.HostIDConfigMapName, err)
	}
	return id, nil
}

// usedHostIDs collects the ids taken by OTHER nodes.  Entries that do
// not parse, or parse out of range, count as taken: hand-edited garbage
// must never be "recycled" into a collision with whatever the number
// once meant on disk.
func usedHostIDs(data map[string]string, self string) map[int]bool {
	used := map[int]bool{}
	for node, raw := range data {
		if node == self {
			continue
		}
		id, err := strconv.Atoi(raw)
		if err != nil || id < config.MinHostID || id > config.MaxHostID {
			// Pin an in-range placeholder so freeHostID skips a slot:
			// conservatively treat every unparseable entry as if it
			// claimed the lowest id.
			used[config.MinHostID] = true
			continue
		}
		used[id] = true
	}
	return used
}

// freeHostID returns the lowest id in MinHostID..MaxHostID that no other
// node claims.  Sorting is not needed for correctness; scanning the
// 2000-slot range keeps this trivially correct under any map content.
func freeHostID(used map[int]bool) (id int, err error) {
	for candidate := config.MinHostID; candidate <= config.MaxHostID; candidate++ {
		if !used[candidate] {
			return candidate, nil
		}
	}
	ids := make([]int, 0, len(used))
	for u := range used {
		ids = append(ids, u)
	}
	sort.Ints(ids)
	return 0, fmt.Errorf(
		"host_id space exhausted: all %d ids in %d..%d of ConfigMap %s are taken",
		len(ids), config.MinHostID, config.MaxHostID, config.HostIDConfigMapName)
}

// parseHostID reads one ConfigMap entry into an id; 0 (returned with an
// error) means "not usable".
func parseHostID(raw string) (int, error) {
	id, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("host_id %q is not an integer: %w", raw, err)
	}
	if id < config.MinHostID || id > config.MaxHostID {
		return 0, fmt.Errorf("host_id %d out of range %d..%d", id, config.MinHostID, config.MaxHostID)
	}
	return id, nil
}

// lvmLocalConf renders the complete /etc/lvm/lvmlocal.conf for this
// node.  The "managed, do not edit" header follows the convention of
// config.LvmProfile: this small file is KubuSAN territory, and the
// warning names where the value actually comes from so an admin chasing
// a host_id fixes the ConfigMap, not the file (which would be rewritten
// on the next pass).
func lvmLocalConf(hostID int) string {
	return "# This file is part of the KubuSAN CSI driver and is maintained\n" +
		"# automatically. Do not edit!\n" +
		"#\n" +
		"# The sanlock/lvmlockd host_id below is reserved for this node in\n" +
		"# the ConfigMap " + config.HostIDConfigMapName + " in namespace " + config.Namespace + ",\n" +
		"# which keeps it unique among all nodes of this cluster.  A manual\n" +
		"# change here is temporary and, worse, silently diverges this node\n" +
		"# from its reserved id (sanlock rejects a reused or mismatched\n" +
		"# host_id when the node joins a shared volume group).\n" +
		"\n" +
		"local {\n" +
		"        host_id = " + strconv.Itoa(hostID) + "\n" +
		"}\n"
}

// hostProcRoot is the process tree the lock-stack inspection scans.
// A variable so unit tests can point it at a canned directory; the
// node pod runs hostPID, so "/proc" IS the host's process tree.
var hostProcRoot = "/proc"

// sanlockStatusTimeout bounds the read-only daemon query.  The
// sanlock client answers from daemon memory in milliseconds; a bound
// keeps a wedged daemon from stalling the provisioning pass.
const sanlockStatusTimeout = 10 * time.Second

// sanlockDaemonHostIDs reads the EFFECTIVE host_id of the running
// sanlock daemon: one entry per lockspace this host has registered.
//
// The channel is "sanlock client status" run in the daemon's mount
// namespace (nsenter --target <daemon pid> --mount, the same trick
// internal/preflight's lockProbe uses for lvmlockctl --info, because
// the node pod does not mount the host's /run and the sanlock binary
// is only guaranteed inside the lockd container / the daemon's own
// environment).  sanlock 5.1.1 (the version Containerfile installs)
// prints one "s <lockspace>:<host_id>:<path>:<offset>" line per
// registered lockspace - the host_id in that line is the id THIS
// daemon registered for THIS host, i.e. exactly the id live lease
// renewals are written under.  A daemon that answers but has no
// lockspace registered yet, and a host without any lock daemon at
// all, both yield an empty map: nothing stale can exist (the next
// lock-start reads the freshly written lvmlocal.conf).
func sanlockDaemonHostIDs() (map[string]int, error) {
	pid := findLockDaemonPID("sanlock", "lvmlockd")
	if pid == "" {
		// No daemon: an empty registration set - nothing stale can
		// exist, the next lock-start reads the freshly written file.
		return map[string]int{}, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), sanlockStatusTimeout)
	defer cancel()
	out, err := commands.RunInContainerContext(ctx,
		"nsenter", "--target", pid, "--mount", "sanlock", "client", "status")
	if err != nil {
		return nil, fmt.Errorf("could not query the sanlock daemon (pid %s) for its lockspace host_ids: %w (%s)",
			pid, err, firstLineOf(string(out.Combined)))
	}
	return parseSanlockStatusLockspaceIDs(string(out.Stdout)), nil
}

// firstLineOf returns the first non-empty line of s, trimmed - for
// error messages that must quote a failing command without embedding
// its whole (multi-line) report.
func firstLineOf(s string) string {
	for _, line := range strings.Split(s, "\n") {
		if t := strings.TrimSpace(line); t != "" {
			return t
		}
	}
	return ""
}

// parseSanlockStatusLockspaceIDs extracts the "s <name>:<host_id>:..."
// registration lines of the sanlock client status output (sanlock
// 5.1.1's src/client_cmd.c status_lockspace).  Lines other than "s "
// (daemon banner, client pids, resources) and malformed entries are
// ignored: an unparseable line must not fake a registration, and the
// caller treats "no registrations" as the safe direction (a restart
// of the stack clears the truth to the written file).  The trailing
// " ADD"/" REM" list marker of a lockspace in the add/remove queue is
// irrelevant: its host_id field sits before the disk path.
func parseSanlockStatusLockspaceIDs(out string) map[string]int {
	ids := map[string]int{}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		// printf("s %s:%llu:%s:%llu") is exactly two fields (the
		// disk paths come back with spaces/colons escaped, so no
		// embedded blanks), plus one list-marker field for lockspaces
		// still in the add/remove/orphan queue.
		if (len(fields) != 2 && len(fields) != 3) || fields[0] != "s" {
			continue
		}
		parts := strings.Split(fields[1], ":")
		if len(parts) < 2 {
			continue
		}
		id, err := strconv.Atoi(parts[1])
		if err != nil || parts[0] == "" {
			continue
		}
		ids[parts[0]] = id
	}
	return ids
}

// findLockDaemonPID returns the first process whose comm (basename of
// argv[0]) matches one of names, in argument order (preference).  The
// scan reads hostProcRoot; "" means none - callers must treat that as
// "no lock stack", not as an error.
func findLockDaemonPID(names ...string) string {
	entries, err := os.ReadDir(hostProcRoot)
	if err != nil {
		return ""
	}
	wanted := map[string]bool{}
	for _, n := range names {
		wanted[n] = true
	}
	// Preference order: complete the pass for each name rather than
	// race the directory order.
	for _, want := range names {
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			if _, err := strconv.Atoi(entry.Name()); err != nil {
				continue
			}
			if procComm(hostProcRoot, entry.Name()) == want {
				return entry.Name()
			}
		}
	}
	return ""
}

// procComm reads /proc/<pid>/cmdline's argv[0] basename (the same
// reading internal/preflight uses to find the lock daemon; falls back
// to "" on any error - a process we cannot inspect is not ours to
// touch).
func procComm(root, pid string) string {
	// #nosec G304 -- /proc process tree; callers pass only directory
	// entries that parsed as numeric pids.
	data, err := os.ReadFile(root + "/" + pid + "/cmdline")
	if err != nil {
		return ""
	}
	arg0 := strings.SplitN(string(data), "\x00", 2)[0]
	if arg0 == "" {
		return ""
	}
	return filepath.Base(arg0)
}

// procArgs reads /proc/<pid>/cmdline into argv (NUL-separated,
// mirroring internal/lockd's foreign-daemon inspection).
func procArgs(root, pid string) []string {
	// #nosec G304 -- /proc process tree; callers pass only directory
	// entries that parsed as numeric pids.
	data, err := os.ReadFile(root + "/" + pid + "/cmdline")
	if err != nil {
		return nil
	}
	parts := strings.Split(string(data), "\x00")
	if len(parts) > 0 && parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	}
	return parts
}

// cmdlineIsKubusanLockd / cmdlineIsKubusanSanlock mirror the exact
// spawn signatures of internal/lockd's Supervisor.Run (see
// internal/lockd/foreign.go, whose comment holds: "change one, change
// the other" - these matchers must track that spawn).  They exist
// here because the provisioner may only signal daemons it can name as
// KubuSAN's own; a daemon it cannot identify is host-managed territory
// (docs/1 adoption mode) and is left alone.
func cmdlineIsKubusanLockd(argv []string) bool {
	if len(argv) < 2 || filepath.Base(argv[0]) != "lvmlockd" {
		return false
	}
	hasPidFile, hasForeground := false, false
	for i, a := range argv {
		if a == "--pid-file" && i+1 < len(argv) && strings.HasPrefix(argv[i+1], "/run") {
			hasPidFile = true
		}
		if a == "--foreground" {
			hasForeground = true
		}
	}
	return hasPidFile && hasForeground
}

func cmdlineIsKubusanSanlock(argv []string) bool {
	if len(argv) < 3 || argv[1] != "daemon" {
		return false
	}
	hasD, hasW0 := false, false
	for i, a := range argv {
		if a == "-D" {
			hasD = true
		}
		if a == "-w" && i+1 < len(argv) && argv[i+1] == "0" {
			hasW0 = true
		}
	}
	return hasD && hasW0
}

// signalHostPid is the signal seam for the restart (production:
// kill(2) from the privileged, hostPID node pod).
var signalHostPid = syscall.Kill

// restartKubusanLockStack terminates the KubuSAN-spawned lock-manager
// pair so the lockd container's supervisor exits and kubelet brings a
// consistent fresh pair up (internal/lockd runPair: a daemon that dies
// on its own restarts the whole container).  The fresh pair carries
// no lockspace registrations, so the LockspaceStarter's next
// "vgchange --lock-start" registers the id freshly written to
// lvmlocal.conf - which is the point (issue #351).  The lease window
// this opens is the same planned-restart window the kubusan-lockd
// rollout drives deliberately (DaemonSet OnDelete + the supervisor's
// lease keeper re-taking the locks of still-active LVs).
//
// It reports (false, nil) when no KubuSAN pair exists: either no lock
// stack at all (nothing stale can exist), or ONLY host-managed
// daemons, which KubuSAN honours and never kills (docs/1 posture) -
// the caller keeps reporting the mismatch for the administrator.
func restartKubusanLockStack() (bool, error) {
	lockdPID, sanlockPIDs := findKubusanPair()
	if lockdPID != "" {
		// Signaling lvmlockd alone suffices: the supervisor TERM's
		// sanlock and exits with it, and the container restarts both.
		pid, err := strconv.Atoi(lockdPID)
		if err != nil {
			return false, fmt.Errorf("unparsable lvmlockd pid %q", lockdPID)
		}
		if err := signalHostPid(pid, syscall.SIGTERM); err != nil {
			return false, fmt.Errorf("could not terminate the KubuSAN lvmlockd (pid %d): %w", pid, err)
		}
		return true, nil
	}
	if len(sanlockPIDs) > 0 {
		for _, s := range sanlockPIDs {
			pid, err := strconv.Atoi(s)
			if err != nil {
				continue
			}
			if err := signalHostPid(pid, syscall.SIGTERM); err != nil {
				return false, fmt.Errorf("could not terminate the KubuSAN sanlock (pid %d): %w", pid, err)
			}
		}
		return true, nil
	}
	return false, nil
}

// findKubusanPair scans hostProcRoot for the supervisor-spawned
// lvmlockd and sanlock processes (classification before signaling,
// like internal/lockd: an unidentifiable daemon is never touched).
func findKubusanPair() (lockdPID string, sanlockPIDs []string) {
	entries, err := os.ReadDir(hostProcRoot)
	if err != nil {
		return "", nil
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if _, err := strconv.Atoi(entry.Name()); err != nil {
			continue
		}
		switch procComm(hostProcRoot, entry.Name()) {
		case "lvmlockd":
			if cmdlineIsKubusanLockd(procArgs(hostProcRoot, entry.Name())) {
				lockdPID = entry.Name()
			}
		case "sanlock":
			if cmdlineIsKubusanSanlock(procArgs(hostProcRoot, entry.Name())) {
				sanlockPIDs = append(sanlockPIDs, entry.Name())
			}
		}
	}
	return lockdPID, sanlockPIDs
}

// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create;update;patch,namespace=kubusan-system
