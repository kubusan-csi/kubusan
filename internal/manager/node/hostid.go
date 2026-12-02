// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"fmt"
	"sort"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	k8serror "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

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

// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create;update;patch,namespace=kubusan-system
