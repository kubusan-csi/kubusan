// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/commands"
	"kubusan.io/kubusan/internal/common/config"
)

// The issue #354 alert bridge: a SIGKILL-after-TERM escalation of an
// endangered LVM command must become a Warning event naming the node
// and the clearing steps, recorded on a driver object of the affected
// VG (the commands layer itself has no cluster context; see
// lvmwedge.go).

func wedgePool(name, vg string) *v1alpha1.ThinPoolLv {
	return &v1alpha1.ThinPoolLv{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: config.Namespace},
		Spec:       v1alpha1.ThinPoolLvSpec{VgName: vg},
	}
}

func wedgeVolume(name, vg string) *v1alpha1.Volume {
	return &v1alpha1.Volume{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: config.Namespace},
		Spec:       v1alpha1.VolumeSpec{VgName: vg},
	}
}

func wedgeStorage(name, vg string) *v1alpha1.KubuSanStorage {
	return &v1alpha1.KubuSanStorage{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: config.Namespace},
		Spec:       v1alpha1.KubuSanStorageSpec{VgName: vg},
	}
}

func wedgeTestClient(objs ...client.Object) client.Client {
	return crfake.NewClientBuilder().
		WithScheme(config.Scheme).
		WithObjects(objs...).
		Build()
}

func lvchangeAlert(vg string) commands.LvmWedgeAlert {
	return commands.LvmWedgeAlert{
		Command: "lvm lvchange --activate ey --devicesfile " + vg + " " + vg + "/pvc-23a74069",
		Args: []string{
			"lvm", "lvchange", "--activate", "ey",
			"--devicesfile", vg, vg + "/pvc-23a74069",
		},
	}
}

func TestWedgeEventHandlerRecordsWarning(t *testing.T) {
	old := config.LocalNodeName
	config.LocalNodeName = "acm1"
	t.Cleanup(func() { config.LocalNodeName = old })

	c := wedgeTestClient(
		wedgePool("pvc-aaa-pool", "test-vg1"),
		wedgeVolume("pvc-aaa", "other-vg"),
	)
	rec := record.NewFakeRecorder(16)

	handler := lvmWedgeEventHandler(c, rec)
	handler(lvchangeAlert("test-vg1"))

	select {
	case e := <-rec.Events:
		for _, want := range []string{
			"Warning",
			"LvmKillSuspectedWedge",
			"acm1",
			"P_global",
			"losetup",
		} {
			if !strings.Contains(e, want) {
				t.Errorf("event %q lacks %q", e, want)
			}
		}
	default:
		t.Fatal("no event recorded for the wedge alert")
	}
}

func TestWedgeEventHandlerWithoutTargetOnlyLogs(t *testing.T) {
	// No driver objects at all: the handler must not panic and must not
	// invent an event target; the commands-layer log is the record.
	c := wedgeTestClient()
	rec := record.NewFakeRecorder(16)
	handler := lvmWedgeEventHandler(c, rec)
	handler(lvchangeAlert("test-vg1"))
	select {
	case e := <-rec.Events:
		t.Fatalf("unexpected event %q without any target object", e)
	default:
	}
}

func TestFindWedgeEventTargetPrefersPoolOfVG(t *testing.T) {
	c := wedgeTestClient(
		wedgePool("pool-other", "vg-other"),
		wedgePool("pool-wanted", "test-vg1"),
		wedgeVolume("vol-x", "vg-other"),
	)

	got := findWedgeEventTarget(context.Background(), c, "test-vg1")
	pool, ok := got.(*v1alpha1.ThinPoolLv)
	if !ok || pool.Name != "pool-wanted" {
		t.Fatalf("target = %v, want ThinPoolLv pool-wanted", got)
	}

	// The VG of a KubuSanStorage with no pool/volume yet still resolves.
	c2 := wedgeTestClient(wedgeStorage("kss", "test-vg1"))
	if got := findWedgeEventTarget(context.Background(), c2, "test-vg1"); got == nil {
		t.Fatal("KubuSanStorage of the VG must serve as target")
	}

	// Unknown VG: fall back to any driver object rather than drop the
	// alert; a completely empty namespace yields nil.
	if got := findWedgeEventTarget(context.Background(), c, "vg-nowhere"); got == nil {
		t.Fatal("unknown VG must fall back to some driver object")
	}
	if got := findWedgeEventTarget(context.Background(), wedgeTestClient(), "vg-nowhere"); got != nil {
		t.Fatalf("target = %v, want nil with no objects", got)
	}
}

func TestWedgeAlertVGReadsDevicesfile(t *testing.T) {
	if got := wedgeAlertVG([]string{"lvm", "vgchange", "--devicesfile", "vg0", "--lock-start", "vg0"}); got != "vg0" {
		t.Errorf("wedgeAlertVG = %q, want vg0", got)
	}
	if got := wedgeAlertVG([]string{"lvm", "scan"}); got != "" {
		t.Errorf("wedgeAlertVG = %q, want empty", got)
	}
}
