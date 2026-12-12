// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"fmt"
	"math"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
)

type CsiK8sClient struct {
	client.Client
	cancel context.CancelFunc

	// healthMu guards failure, the message of the manager failure
	// ("" while healthy).  Issue #316 (KSA-17): a manager that died
	// used to be only a log line, and gRPC kept serving "ready"
	// against a dead cache.  Health() is the single truth the gRPC
	// server lifecycle and the identity Probe couple to.
	healthMu sync.Mutex
	failure  string
}

// Health reports whether the client's manager is healthy: it starts
// healthy and turns unhealthy when the manager goroutine dies with an
// error.  Recovery in production means a process restart (the gRPC
// server withdraws, see internal/csi/csi.go), which builds a fresh,
// healthy client.
func (c *CsiK8sClient) Health() bool {
	c.healthMu.Lock()
	defer c.healthMu.Unlock()
	return c.failure == ""
}

// HealthMessage explains why Health() returns false ("" while
// healthy).  It is the manager's own error, surfaced verbatim into
// the CSI Probe so operators see why the driver is not ready.
func (c *CsiK8sClient) HealthMessage() string {
	c.healthMu.Lock()
	defer c.healthMu.Unlock()
	return c.failure
}

func (c *CsiK8sClient) reportFailure(message string) {
	c.healthMu.Lock()
	defer c.healthMu.Unlock()
	c.failure = message
}

func NewCsiK8sClient(cluster bool) (*CsiK8sClient, <-chan struct{}, error) {
	log := log.FromContext(context.Background())
	ctrlOpts := ctrl.Options{
		Scheme: config.Scheme,
		Cache: cache.Options{
			DefaultNamespaces: map[string]cache.Config{
				config.Namespace: {},
			},
		},
	}
	log.Info("creating manager")
	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrlOpts)
	if err != nil {
		return nil, nil, err
	}

	clnt := &CsiK8sClient{
		Client: client.NewNamespacedClient(mgr.GetClient(), config.Namespace),
	}

	ctx, cancel := context.WithCancel(context.Background())
	clnt.cancel = cancel
	done := make(chan struct{})
	go func() {
		if err := mgr.Start(ctx); err != nil {
			// Issue #316 (KSA-17): mark the client unhealthy BEFORE
			// closing done, so whoever wakes on the channel can tell
			// a manager failure apart from a deliberate Cancel and
			// withdraw the gRPC server accordingly.
			clnt.reportFailure(err.Error())
			log.Error(err, "manager failed")
		}
		close(done)
	}()

	// Prime the cache to start watching Volumes and Snapshots by requesting an object that we know won't be found.
	key := client.ObjectKey{Name: "nosuch", Namespace: config.Namespace}
	volume := &v1alpha1.Volume{}
	_ = clnt.Get(ctx, key, volume)
	if cluster {
		snapshot := &v1alpha1.Snapshot{}
		_ = clnt.Get(ctx, key, snapshot)
	}

	return clnt, done, nil
}

// Trigger graceful shutdown of the client.
func (c *CsiK8sClient) Cancel() {
	c.cancel()
}

// Updates `volume` with its last seen state in the cluster. Tries condition once before starting to watch.
func (c *CsiK8sClient) WatchVolumeUntil(ctx context.Context, volume *v1alpha1.Volume, condition func() bool) error {
	return c.watchObjectUntil(ctx, volume, func(err error) (bool, error) {
		if err != nil {
			return false, client.IgnoreNotFound(err)
		}
		if terminal := terminalFailure("Volume", volume.Name, volume.Generation,
			volume.Status.ObservedGeneration, volume.Status.Conditions,
			v1alpha1.VolumeConditionFailed); terminal != nil {
			return false, terminal
		}
		return condition(), nil
	})
}

// Updates `snapshot` with its last seen state in the cluster. Tries condition once before starting to watch.
func (c *CsiK8sClient) WatchSnapshotUntil(ctx context.Context, snapshot *v1alpha1.Snapshot, condition func() bool) error {
	return c.watchObjectUntil(ctx, snapshot, func(err error) (bool, error) {
		if err != nil {
			return false, client.IgnoreNotFound(err)
		}
		if terminal := terminalFailure("Snapshot", snapshot.Name, snapshot.Generation,
			snapshot.Status.ObservedGeneration, snapshot.Status.Conditions,
			v1alpha1.SnapshotConditionFailed); terminal != nil {
			return false, terminal
		}
		return condition(), nil
	})
}

// Delete an object, and wait until the deletion is successful.
func (c *CsiK8sClient) DeleteAndConfirm(ctx context.Context, object client.Object) error {
	propagation := client.PropagationPolicy(metav1.DeletePropagationForeground)

	if err := c.Delete(ctx, object, propagation); err != nil {
		return client.IgnoreNotFound(err)
	}

	return c.watchObjectUntil(ctx, object, func(err error) (bool, error) {
		if err == nil {
			return false, nil
		} else if errors.IsNotFound(err) {
			return true, nil
		} else {
			return false, err
		}
	})
}

// Perform an exponential backoff wait on the given object until a condition is met.
func (c *CsiK8sClient) watchObjectUntil(ctx context.Context, object client.Object, condition func(error) (bool, error)) error {
	if done, err := condition(nil); err != nil {
		return err
	} else if done {
		return nil
	}

	log := log.FromContext(ctx).WithValues("object", object.GetName())
	return wait.Backoff{
		Duration: 250 * time.Millisecond,
		Factor:   1.4, // exponential backoff
		Jitter:   0.1,
		Steps:    math.MaxInt,
		Cap:      3 * time.Second,
	}.DelayFunc().Until(ctx, true, false, func(ctx context.Context) (bool, error) {
		log.Info("testing condition")
		return condition(c.Get(ctx, client.ObjectKeyFromObject(object), object))
	})
}

// TerminalConditionError reports that a wait ended not because the
// desired state arrived, but because the cluster manager stamped a
// fresh terminal failure on the watched object (issue #316,
// KSA-17).  The caller translates it into the CSI status the sidecar
// must see; the Message is the manager's own explanation, so "volume
// group missing" fails the RPC immediately and explained instead of
// suffocating in a timeout.
type TerminalConditionError struct {
	Kind    string // "Volume" or "Snapshot"
	Name    string
	Reason  string
	Message string
}

func (e *TerminalConditionError) Error() string {
	return fmt.Sprintf("%s %q failed in the kubusan manager (%s): %s",
		e.Kind, e.Name, e.Reason, e.Message)
}

// terminalFailure returns the terminal verdict carried by conditions,
// but only while it is FRESH: the verdict must have been computed for
// the object's current spec generation (status.observedGeneration ==
// metadata.generation).  A failure reported against an older
// generation is stale - the spec changed and the manager has not
// re-evaluated it - and must not abort waits for the new spec.
// Returns nil when no condition of type failedType reports True.
func terminalFailure(kind, name string, generation, observedGeneration int64,
	conditions []metav1.Condition, failedType string) *TerminalConditionError {
	if observedGeneration != generation {
		return nil
	}
	cond := meta.FindStatusCondition(conditions, failedType)
	if cond == nil || cond.Status != metav1.ConditionTrue {
		return nil
	}
	return &TerminalConditionError{
		Kind:    kind,
		Name:    name,
		Reason:  cond.Reason,
		Message: cond.Message,
	}
}
