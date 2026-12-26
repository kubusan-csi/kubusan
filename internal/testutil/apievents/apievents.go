// SPDX-License-Identifier: Apache-2.0

// Package apievents provides test helpers for asserting Kubernetes
// Events the way an operator reads them (issue #484): a REAL
// client-go event recorder writes Event objects against the envtest
// API server, and the assertions read those Event objects back through
// the API - "kubectl describe" fidelity, not an in-memory fake.
package apievents

import (
	"context"
	"fmt"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"kubusan.io/kubusan/internal/common/config"
)

// Recorder returns an event recorder that writes real Event objects to
// the API server reachable through cfg, tagged with the given component
// as its source.  The broadcaster is shut down (and flushed) when the
// test ends.
func Recorder(t *testing.T, cfg *rest.Config, component string) record.EventRecorder {
	t.Helper()
	clientSet, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatalf("apievents: client set: %v", err)
	}
	broadcaster := record.NewBroadcaster()
	broadcaster.StartRecordingToSink(&typedcorev1.EventSinkImpl{
		Interface: clientSet.CoreV1().Events(metav1.NamespaceAll),
	})
	t.Cleanup(broadcaster.Shutdown)
	return broadcaster.NewRecorder(config.Scheme, corev1.EventSource{Component: component})
}

// EventsOf lists every Event recorded for obj (matched on the involved
// object's kind and name in the object's namespace), newest first is
// NOT guaranteed - callers filter by type/reason.
func EventsOf(t *testing.T, c client.Client, obj client.Object) []corev1.Event {
	t.Helper()
	kinds, _, err := config.Scheme.ObjectKinds(obj)
	if err != nil || len(kinds) == 0 {
		t.Fatalf("apievents: no GVK for %T: %v", obj, err)
	}
	var list corev1.EventList
	if err := c.List(context.Background(), &list, client.InNamespace(obj.GetNamespace())); err != nil {
		t.Fatalf("apievents: list events: %v", err)
	}
	var out []corev1.Event
	for _, e := range list.Items {
		if e.InvolvedObject.Kind == kinds[0].Kind && e.InvolvedObject.Name == obj.GetName() {
			out = append(out, e)
		}
	}
	return out
}

// Require polls until an Event of the given type and reason is recorded
// for obj and returns it.  Event delivery is asynchronous (broadcaster
// -> sink), so a plain Get would race the write.
func Require(t *testing.T, c client.Client, obj client.Object, eventType, reason string) corev1.Event {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		for _, e := range EventsOf(t, c, obj) {
			if e.Type == eventType && e.Reason == reason {
				return e
			}
		}
		if time.Now().After(deadline) {
			var seen []string
			for _, e := range EventsOf(t, c, obj) {
				seen = append(seen, fmt.Sprintf("%s/%s", e.Type, e.Reason))
			}
			t.Fatalf("apievents: no %s event %q for %s %s within the deadline (seen: %v)",
				eventType, reason, obj.GetName(), fmt.Sprintf("%T", obj), seen)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// RequireCount polls until exactly want Event objects of the given type
// and reason exist for obj, then returns the matches.  Use want=0 to
// pin "this story must not be told"; give the async sink a head start
// (the settle wait) so a late write cannot sneak past a want=0 check.
func RequireCount(t *testing.T, c client.Client, obj client.Object, eventType, reason string, want int) []corev1.Event {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var matches []corev1.Event
		for _, e := range EventsOf(t, c, obj) {
			if e.Type == eventType && e.Reason == reason {
				matches = append(matches, e)
			}
		}
		if len(matches) == want {
			return matches
		}
		if time.Now().After(deadline) {
			t.Fatalf("apievents: want %d %s events %q for %T %s, got %d",
				want, eventType, reason, obj, obj.GetName(), len(matches))
		}
		time.Sleep(50 * time.Millisecond)
	}
}
