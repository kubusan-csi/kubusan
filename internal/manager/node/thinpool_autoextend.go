// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/commands"
	"kubusan.io/kubusan/internal/manager/node/autoextend"
)

// lvmPoolOps implements autoextend.UsageReader and autoextend.Expander on top
// of the shared lvm command executor.  Following repo convention, every lvm
// invocation is scoped to the pool's volume group via --devicesfile; read-only
// reports do not need --metadataprofile.
type lvmPoolOps struct{}

var (
	_ autoextend.UsageReader = lvmPoolOps{}
	_ autoextend.Expander    = lvmPoolOps{}
)

// ReadPoolUsage probes pool data/metadata usage with a single `lvs` call.
// The JSON-report parsing pattern (usage fields are empty strings for
// inactive pools) follows openshift/topolvm's lvmd (Apache-2.0), see
// https://github.com/openshift/topolvm/blob/main/internal/lvmd/command/lvm.go
//
// Every successful probe doubles as the source of the node's thin-pool
// usage metrics (issue #484): recording here reuses the autoextend
// poll's data instead of adding a scrape-time lvm invocation.
//
// The absolute `data_free`/`metadata_free` columns (issue #641) exist on
// no released LVM: an older -or stock- lvm rejects the WHOLE command
// with "Unrecognised field" (issue #650 - it wedged provisioning on
// RHEL10's 2.03.36).  The probe therefore starts optimistically and, on
// that exact answer, drops the free-space columns permanently (per
// process): ParsePoolUsage already treats absent fields as unknown
// rather than zero, and the reserve math tolerates unknown headroom, so
// the correct degradation is "no free-space gauges", never "no probe".
var poolFreeFieldsUnsupported atomic.Bool

// poolUsageOptions returns the -o list for the usage probe; without the
// free-space columns once lvm has proven it does not know them.
func poolUsageOptions() string {
	if poolFreeFieldsUnsupported.Load() {
		return "lv_name,lv_size,data_percent,metadata_percent,lv_metadata_size"
	}
	return "lv_name,lv_size,data_percent,metadata_percent,lv_metadata_size,data_free,metadata_free"
}

// isUnrecognisedFieldReport is LVM's own verdict (JSON log channel) that a
// requested report field does not exist - narrower than any error, so a
// lockspace or device failure never gets misread as a capability answer.
func isUnrecognisedFieldReport(out string) bool {
	return strings.Contains(out, "Unrecognised field")
}

func (lvmPoolOps) ReadPoolUsage(ctx context.Context, vgName, poolName string) (*autoextend.PoolUsage, error) {
	probe := func() (string, commands.Output, error) {
		opts := poolUsageOptions()
		output, err := commands.Lvm(
			"lvs",
			"--devicesfile", vgName,
			"--reportformat", "json",
			"--nosuffix",
			"--units", "b",
			"--options", opts,
			vgName+"/"+poolName,
		)
		return opts, output, err
	}
	opts, output, err := probe()
	if err != nil && !poolFreeFieldsUnsupported.Load() && isUnrecognisedFieldReport(string(output.Combined)) {
		log.FromContext(ctx).Info("lvm does not report the thin-pool free-space columns; probing without them from now on (issue #650)",
			"rejectedOptions", opts)
		poolFreeFieldsUnsupported.Store(true)
		_, output, err = probe()
	}
	if err != nil {
		// NF-13 style: a pool LV that is gone from storage cannot be
		// polled; treat it like the "no rows" report instead of erroring.
		if strings.Contains(string(output.Combined), "ailed to find") {
			log.FromContext(ctx).Info("thin pool LV not found on storage; skipping usage probe",
				"pool", vgName+"/"+poolName)
			// The pool is gone from this node's storage: its usage
			// series must disappear with it, not linger at the last
			// observed value.
			poolUsageRecorder.recordPoolUsage(vgName, poolName, nil)
			// Issue #646: the pool's view on the VG gauges goes with
			// it - only the storage probe (or another active pool in
			// the same VG) can keep that row alive now.
			vgSpace.recordPoolProbe(vgName, poolName, nil)
			//nolint:nilnil // "absent pool" is a valid probe result meaning skip
			return nil, nil
		}
		return nil, err
	}
	// Stdout only: with DM_DISABLE_UDEV=1 LVM writes its udev warning to
	// stderr, which must never enter the JSON report (lab3 incident).
	usage, err := autoextend.ParsePoolUsage(output.Stdout)
	if err != nil {
		return nil, err
	}
	poolUsageRecorder.recordPoolUsage(vgName, poolName, usage)
	// Issue #646: mirror pool activity onto the VG view refcount - an
	// active pool holds its VG's row until the paired ReadVGSpace probe
	// refreshes it (below); a blind probe releases the view so a VG
	// whose pools went inactive stops exporting the frozen values.
	vgSpace.recordPoolProbe(vgName, poolName, usage)
	return usage, nil
}

func (lvmPoolOps) ReadVGSpace(ctx context.Context, vgName string) (autoextend.VGSpace, error) {
	output, err := commands.Lvm(
		"vgs",
		"--devicesfile", vgName,
		"--reportformat", "json",
		"--nosuffix",
		"--units", "b",
		"--options", "vg_name,vg_free,vg_size",
		vgName,
	)
	if err != nil {
		return autoextend.VGSpace{}, err
	}
	space, err := autoextend.ParseVGSpace(output.Stdout)
	if err != nil {
		return autoextend.VGSpace{}, err
	}
	// Issue #646: the row lives on the vgSpaceRecorder (single owner);
	// this pass already holds the pool view through recordPoolProbe,
	// so the write refreshes the (node,vg) row of the shared series.
	vgSpace.set(vgName, space)
	return space, nil
}

func (lvmPoolOps) ReadLVSizeBytes(ctx context.Context, vgName, lvName string) (int64, error) {
	return commands.LvmSize(vgName, lvName)
}

// ExtendPoolData grows the pool (data LV) to an absolute new total size,
// mirroring what `lvextend --use-policies` would do with the kubusan
// metadataprofile.  The idempotent wrapper suppresses "matches existing
// size", so racing with a host-side dmeventd is harmless.
func (lvmPoolOps) ExtendPoolData(ctx context.Context, vgName, poolName string, newTotalBytes int64) error {
	_, err := commands.LvmLvExtendIdempotent(
		"--devicesfile", vgName,
		"--autobackup", "y",
		"--size", fmt.Sprintf("%db", newTotalBytes),
		vgName+"/"+poolName,
	)
	return err
}

// ExtendPoolMetadata grows the pool's `_tmeta` LV by a relative amount.
func (lvmPoolOps) ExtendPoolMetadata(ctx context.Context, vgName, poolName string, growBytes int64) error {
	_, err := commands.LvmLvExtendIdempotent(
		"--devicesfile", vgName,
		"--autobackup", "y",
		"--size", fmt.Sprintf("+%db", growBytes),
		fmt.Sprintf("%s/%s_tmeta", vgName, poolName),
	)
	return err
}

// autoextend.Sink implementation on the reconciler: events go to the
// ThinPoolLv object; the Expandable condition is merged into status and only
// written when it changed.

func (r *ThinPoolLvNodeReconciler) Eventf(pool *v1alpha1.ThinPoolLv, eventType, reason, messageFmt string, args ...interface{}) {
	if r.recorder == nil {
		// Defensive: unit tests may drive the reconciler without a manager.
		log.FromContext(context.Background()).Info("ThinPoolLv event",
			"type", eventType, "reason", reason, "message", fmt.Sprintf(messageFmt, args...))
		return
	}
	r.recorder.Eventf(pool, eventType, reason, messageFmt, args...)
}

func (r *ThinPoolLvNodeReconciler) SetExpandable(ctx context.Context, pool *v1alpha1.ThinPoolLv, cond metav1.Condition) error {
	if !meta.SetStatusCondition(&pool.Status.Conditions, cond) {
		return nil // no change; avoid a status write every poll
	}
	return r.statusUpdate(ctx, pool)
}
