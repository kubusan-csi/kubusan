// SPDX-License-Identifier: Apache-2.0

// Package takeover holds the parts of the forced-takeover protocol
// (issue #65) that both the CSI node plugin and the node-side
// controllers execute, so the ONE-SHOT consumption semantics live in
// exactly one place.
package takeover

import (
	"context"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
)

// Consume removes the force-activate annotation from the Volume behind
// key once the takeover it commanded has been completed on this node,
// making the operator command ONE-SHOT: a leftover annotation would
// otherwise re-assert ownership level-triggered forever and could flip
// activation back from a later live owner.
//
// The takeover itself is fully functional while the annotation is
// present, with idempotent watch-driven retries; consumption runs only
// after the completion the caller verified.  A crash in between is
// level-triggered recovery material: the next pass finds the annotation
// still aimed here with the completion in place and consumes it again
// (no-op once gone).
//
// Re-arming: annotating the SAME node name again after consumption is a
// fresh, armed command (docs/1 runbook).  The optimistic-lock conflict
// retry only removes the annotation while it still names this node as
// read, and is a no-op when it no longer does -- including the case of
// an Update conflict against a takeover re-aimed at another node.  A
// missing Volume (deletion in progress) leaves no command to consume.
//
// completed describes, for the log line, how the takeover completed on
// this node ("takeover established", "takeover staged", ...).
func Consume(ctx context.Context, c client.Client, key client.ObjectKey, completed string) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		volume := &v1alpha1.Volume{}
		if err := c.Get(ctx, key, volume); err != nil {
			if apierrors.IsNotFound(err) {
				return nil // deletion raced us: no command left to consume
			}
			return err
		}
		if volume.GetAnnotations()[config.ForceActivateAnnotation] != config.LocalNodeName {
			return nil // already consumed, gone, or aimed elsewhere
		}
		delete(volume.Annotations, config.ForceActivateAnnotation)
		if err := c.Update(ctx, volume); err != nil {
			return err
		}
		log.FromContext(ctx).Info("force-activate "+completed+"; consumed the one-shot annotation "+
			"(annotate the same node again to command another takeover)",
			"volume", key.Name, "node", config.LocalNodeName)
		return nil
	})
}
