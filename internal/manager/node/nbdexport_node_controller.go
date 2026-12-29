// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"errors"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/conditions"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/common/nbd"
)

type NBDExportNodeReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	// APIReader answers Node lookups straight from the API server: Nodes
	// are cluster-scoped and outside the driver's cached namespace, and the
	// dead-client prune must judge them from reality.  Nil falls back
	// to the cached client (unit tests).
	APIReader client.Reader

	// recorder emits the Warning ActivationDrainPrunedClients event when
	// the dead-client prune drops clients from an export that is going away.
	recorder record.EventRecorder

	// WireClientIPs reports the remote IPs that currently hold an
	// ESTABLISHED TCP connection to this node's NBD server port -- the
	// on-the-wire reality behind the issue #448 deletion escape.  Nil
	// reads the kernel tables via nbd.EstablishedClientIPs; tests stub it.
	WireClientIPs func() (map[string]bool, error)

	// DeletionWireGrace bounds the deletion wait for clients that hold
	// no wire connection (issue #448).  Zero means the shared
	// ActivationHandoffTimeout; tests shorten it, production does not.
	DeletionWireGrace time.Duration

	// CheckExportHealth probes the serving health of this node's export
	// server.  Nil uses nbd.CheckExportHealth; tests stub the verdict
	// (the WireClientIPs seam pattern).
	CheckExportHealth func(context.Context, string) error
}

func SetUpNBDExportNodeReconciler(mgr ctrl.Manager) error {
	r := &NBDExportNodeReconciler{
		Client:    client.NewNamespacedClient(mgr.GetClient(), config.Namespace),
		Scheme:    mgr.GetScheme(),
		APIReader: mgr.GetAPIReader(),
		recorder:  mgr.GetEventRecorderFor("kubusan-nbdexport-node"),
	}

	nbd.Startup()

	// Issue #86: among the connections inherited from the kernel may be
	// devices bound to exports that were deleted while this manager was
	// down -- the volume reconcile no longer knows those names, so such a
	// connection would never be released again.  Sweep them now, against a
	// direct API read (the informer cache is not running yet).
	nbd.SweepGone(context.Background(), mgr.GetAPIReader())

	// We are only interested in NBDExports on this node; set up
	// an indexer so that we can filter lists.
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &v1alpha1.NBDExport{}, "spec.host", func(rawObj client.Object) []string {
		export := rawObj.(*v1alpha1.NBDExport)
		return []string{export.Spec.Host}
	}); err != nil {
		return err
	}

	// Time for some magic.  The default ctrl.SetupSignalHandler
	// points to signals.SetupSignalHandler() that does not let us
	// inject any cleanup between the arrival of SIGTERM and when
	// it starts cancelling all controllers.  But we can replace
	// it with our own variant that lets us delay the cancel()
	// after SIGTERM is first detected until we are satisfied that
	// we are not stranding any active NBDExports.  Note that if
	// our efforts for a clean shutdown fail to act quickly,
	// kubelet will still force an exit after the pod's
	// terminationGracePeriodSeconds.
	ctrl.SetupSignalHandler = func() context.Context {
		ctx, cancel := context.WithCancel(context.Background())
		log := ctrl.Log.WithName("shutdown")
		ctx = ctrl.LoggerInto(ctx, log)
		c := make(chan os.Signal, 2)
		signal.Notify(c, os.Interrupt, syscall.SIGTERM)
		log.Info("shutdown context created")
		go func() {
			<-c
			log.Info("signal received, starting shutdown")
			done := nbd.StopServer(ctx)
			if err := triggerCleanup(ctx, r.Client); err != nil {
				log.Error(err, "safe shutdown failed")
			}
			select {
			case <-done:
				log.Info("shutdown proceeding to cancel context")
				cancel()
				<-c
			case <-c:
			}
			log.Info("shutdown got second signal")
			os.Exit(1) // Exit directly on second signal.
		}()

		return ctx
	}

	// Now to create the controller.

	return ctrl.NewControllerManagedBy(mgr).
		WithOptions(controller.Options{MaxConcurrentReconciles: config.MaxConcurrentReconciles}).
		// We are only interested in Spec changes to the
		// NBDExports hosted on this node.
		For(&v1alpha1.NBDExport{}, builder.WithPredicates(predicate.And(predicate.NewPredicateFuncs(func(object client.Object) bool {
			export := object.(*v1alpha1.NBDExport)
			return export.Spec.Host == config.LocalNodeName
		}), predicate.GenerationChangedPredicate{}))).
		Complete(r)
}

// Inform all NBDExports on this node that SIGTERM has been seen.
func triggerCleanup(ctx context.Context, c client.Client) error {
	log := log.FromContext(ctx)
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		nbdExportList := &v1alpha1.NBDExportList{}
		if err := c.List(ctx, nbdExportList, client.MatchingFields{"spec.host": config.LocalNodeName}); err != nil {
			return err
		}
		var lastErr error = nil
		for i := range nbdExportList.Items {
			export := &nbdExportList.Items[i]
			if export.Spec.Host != config.LocalNodeName || export.Status.URI == "" || export.Spec.Path == "" {
				continue
			}
			log.Info("triggering export shutdown", "export", export.Name)
			export.Spec.Path = ""
			if err := c.Update(ctx, export); client.IgnoreNotFound(err) != nil {
				lastErr = err
			}
		}
		return lastErr
	})
}

// +kubebuilder:rbac:groups=kubusan.io,resources=nbdexports,verbs=get;list;watch;create;update;patch;delete,namespace=kubusan-system
// +kubebuilder:rbac:groups=kubusan.io,resources=nbdexports/status,verbs=get;update;patch,namespace=kubusan-system
// +kubebuilder:rbac:groups=kubusan.io,resources=nbdexports/finalizers,verbs=update,namespace=kubusan-system

func (r *NBDExportNodeReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := log.FromContext(ctx).WithValues("node", config.LocalNodeName)

	log.Info("NBDExportNodeReconciler entered")
	defer log.Info("NBDExportNodeReconciler exited")

	export := &v1alpha1.NBDExport{}
	if err := r.Get(ctx, req.NamespacedName, export); err != nil {
		// The degraded gauge is verdict-owned: a GONE CR can never be
		// degraded, and this is the pass that forgets its row (delete
		// is idempotent).  A transient read error keeps the row - the
		// verdict still stands until proven otherwise.
		if client.IgnoreNotFound(err) == nil {
			nbd.RecordExportDegraded(req.Name, false)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if export.Spec.Host != config.LocalNodeName {
		return ctrl.Result{}, nil
	}

	if export.DeletionTimestamp != nil {
		log.Info("Attempting deletion")
		return r.reconcileDeleting(ctx, export)
	}

	if controllerutil.AddFinalizer(export, config.Finalizer) {
		if err := r.Update(ctx, export); err != nil {
			return ctrl.Result{}, err
		}
	}

	if export.Spec.Path == "" && meta.IsStatusConditionTrue(export.Status.Conditions, v1alpha1.NBDExportConditionAvailable) {
		// Set condition["available"] to false only if it was true
		condition := metav1.Condition{
			Type:    v1alpha1.NBDExportConditionAvailable,
			Status:  metav1.ConditionFalse,
			Reason:  "Stopping",
			Message: "server stop requested, waiting for clients to disconnect",
		}
		meta.SetStatusCondition(&export.Status.Conditions, condition)
		if err := r.statusUpdate(ctx, export); err != nil {
			return ctrl.Result{}, err
		}
	}

	if export.Status.URI == "" && !nbd.Shutdown {
		log.Info("Starting NBD export")

		uri, err := nbd.StartExport(ctx, export.Spec.Export, export.Spec.Path)
		if err != nil {
			return ctrl.Result{}, err
		}
		export.Status.URI = uri
		condition := metav1.Condition{
			Type:    v1alpha1.NBDExportConditionAvailable,
			Status:  metav1.ConditionTrue,
			Reason:  "Ready",
			Message: "NBD Export is ready",
		}
		meta.SetStatusCondition(&export.Status.Conditions, condition)
		if err = r.statusUpdate(ctx, export); err != nil {
			return ctrl.Result{}, err
		}
	}

	if len(export.Spec.Clients) > 0 {
		log.Info("Checking NBD export status")
		checkHealth := r.CheckExportHealth
		if checkHealth == nil {
			checkHealth = nbd.CheckExportHealth
		}
		if err := checkHealth(ctx, export.Spec.Export); err != nil {
			// Mirror the verdict onto the metric surface (issue #484
			// wave 2): a serving export whose health check failed is
			// exactly what the degraded gauge pins while it stands.
			nbd.RecordExportDegraded(export.Name, true)
			// Don't check prior state of condition["available"],
			// because this Reason takes priority even if the
			// export had already started clean shutdown
			//
			// Issue #484 gap 3: the verdict message names the degraded
			// gauge it just pinned and the KubuSanNBDExportDegraded
			// runbook, so `kubectl describe nbdexport` resolves the
			// whole chain (docs/15 "From conditions to metrics").
			condition := metav1.Condition{
				Type:   v1alpha1.NBDExportConditionAvailable,
				Status: metav1.ConditionFalse,
				Reason: "DeviceError",
				Message: conditions.Message("NBDExport", v1alpha1.NBDExportConditionAvailable, "DeviceError",
					map[string]string{thinPoolLabelNode: config.LocalNodeName, "export": export.Name},
					"unexpected NBD server error"),
			}
			if meta.SetStatusCondition(&export.Status.Conditions, condition) {
				if err := r.statusUpdate(ctx, export); err != nil {
					return ctrl.Result{}, err
				}
			}
			return ctrl.Result{}, err
		}
		// Health confirmed: unpin the row (idempotent delete).
		nbd.RecordExportDegraded(export.Name, false)
	}

	return ctrl.Result{}, nil
}

func (r *NBDExportNodeReconciler) reconcileDeleting(ctx context.Context, export *v1alpha1.NBDExport) (ctrl.Result, error) {
	// Mark the export unavailable, so no new clients attach
	if !nbd.ExportDegraded(export) {
		condition := metav1.Condition{
			Type:    v1alpha1.NBDExportConditionAvailable,
			Status:  metav1.ConditionFalse,
			Reason:  "Deleting",
			Message: "deletion requested, waiting for clients to disconnect",
		}
		meta.SetStatusCondition(&export.Status.Conditions, condition)
		if err := r.statusUpdate(ctx, export); err != nil {
			return ctrl.Result{}, err
		}
	}

	// This wait used to have no deadline of its own, and a
	// client whose node is gone or NotReady can never send the
	// DisconnectClient that would release it (the same reasoning that
	// bounds the drain handshake in awaitActivationDrain).  Prune the
	// provably unhealthy clients first -- loudly -- so an export deleted
	// under a dead client (including a cascade delete from the Volume)
	// still finishes instead of pinning its backing LV and thin pool on
	// this node forever.  Clients on healthy nodes are never pruned here.
	if _, err := pruneUnhealthyClients(ctx, r.Client, r.APIReader, export, export, r.recorder); err != nil {
		return ctrl.Result{}, err
	}

	// Wait for all existing clients to detach -- now bounded by the
	// issue #448 escape.  A healthy client node whose process died
	// before its DisconnectClient (crashed workload, out-of-band CR
	// delete) sends nothing ever again, and every reconcile of such an
	// export pinned its backing device on this node forever (twice
	// reproduced on the ocp4bm lab).  Past the grace, the wire decides:
	// a client that holds no ESTABLISHED connection to this node's NBD
	// port is provably not reading the export, whatever bookkeeping
	// failed to unregister it, and is pruned with a Warning event.  A
	// client that IS on the wire stays waited for without bound -- it
	// is verifiably still attached -- exactly as the contract asked.
	if len(export.Spec.Clients) > 0 {
		grace := r.DeletionWireGrace
		if grace <= 0 {
			grace = ActivationHandoffTimeout
		}
		elapsed := time.Since(export.DeletionTimestamp.Time)
		if elapsed >= grace {
			if err := r.pruneDisconnectedClients(ctx, export); err != nil {
				return ctrl.Result{}, err
			}
		}
		if len(export.Spec.Clients) > 0 {
			// Requeue rather than rely on events: the wedging client is
			// by definition no longer patching this CR, and the
			// escalation (or a connected client's eventual departure)
			// must fire without external input.
			if remaining := grace - elapsed; remaining > 0 {
				return ctrl.Result{RequeueAfter: remaining}, nil
			}
			return ctrl.Result{RequeueAfter: deletionWireRecheck}, nil
		}
	}

	if err := nbd.StopExport(ctx, export.Spec.Export); err != nil {
		return ctrl.Result{}, err
	}

	// Now the CR can be deleted
	controllerutil.RemoveFinalizer(export, config.Finalizer)
	return ctrl.Result{}, r.Update(ctx, export)
}

// deletionWireRecheck is how often a deletion re-reads the wire for
// clients that were still connected at the previous pass.
const deletionWireRecheck = 5 * time.Second

// pruneDisconnectedClients is the issue #448 escape of reconcileDeleting:
// past the grace it drops every client entry whose node holds no
// ESTABLISHED connection to this node's NBD server port.  The wait stays
// open -- fail closed, like pruneUnhealthyClients -- for clients that are
// on the wire, for nodes that cannot be read or carry no address, and
// when the kernel tables themselves cannot be read: this authorises the
// abrupt teardown of THIS export only after the client was proven to
// consume nothing, never an eviction on a guess.
func (r *NBDExportNodeReconciler) pruneDisconnectedClients(ctx context.Context, export *v1alpha1.NBDExport) error {
	log := log.FromContext(ctx).WithValues("export", export.Name)
	wire := r.WireClientIPs
	if wire == nil {
		wire = func() (map[string]bool, error) {
			return nbd.EstablishedClientIPs(nbd.NbdServerDefaultPort)
		}
	}
	connected, err := wire()
	if err != nil {
		log.Error(err, "could not read the established NBD connections; keeping deletion clients (fail closed)")
		return nil
	}
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	var kept, pruned []string
	for _, nodeName := range export.Spec.Clients {
		node := &corev1.Node{}
		if err := reader.Get(ctx, types.NamespacedName{Name: nodeName}, node); err != nil {
			log.Error(err, "could not read an NBD deletion client's node; keeping the client (fail closed)", "client", nodeName)
			kept = append(kept, nodeName)
			continue
		}
		wired, known := nodeWiredTo(node, connected)
		if wired {
			kept = append(kept, nodeName)
			continue
		}
		if !known {
			log.Info("deletion client's node advertises no address to match the wire against; keeping the client (fail closed)",
				"client", nodeName)
			kept = append(kept, nodeName)
			continue
		}
		pruned = append(pruned, nodeName)
	}
	if len(pruned) == 0 {
		return nil
	}
	export.Spec.Clients = kept
	if err := r.Update(ctx, export); err != nil {
		return err
	}
	log.Error(errors.New("releasing an NBD export whose remaining clients hold no connection"),
		"AUTO-REPAIR: dropping deletion clients that provably read nothing (issue #448)",
		"prunedClients", strings.Join(pruned, ", "),
		"remainingClients", strings.Join(kept, ", "))
	handoffEvent(r.recorder, export, corev1.EventTypeWarning, ReasonDeletionPrunedDisconnected,
		"clients held no established connection to this export past the deletion grace; "+
			"removed them so the deletion can finish: "+strings.Join(pruned, ", "))
	return nil
}

// nodeWiredTo reports whether any address of the node appears in the
// set of remote IPs with an established connection to the local NBD
// port, and whether the node offered any address to judge by at all.
// A node without usable addresses is indeterminate -- callers must
// fail closed and keep its client.
func nodeWiredTo(node *corev1.Node, connected map[string]bool) (wired, known bool) {
	for _, addr := range node.Status.Addresses {
		if addr.Type != corev1.NodeInternalIP && addr.Type != corev1.NodeExternalIP {
			continue
		}
		ip := net.ParseIP(addr.Address)
		if ip == nil {
			continue
		}
		known = true
		if connected[ip.String()] {
			return true, true
		}
	}
	return false, known
}

func (r *NBDExportNodeReconciler) statusUpdate(ctx context.Context, export *v1alpha1.NBDExport) error {
	export.Status.ObservedGeneration = export.Generation
	return r.Status().Update(ctx, export)
}
