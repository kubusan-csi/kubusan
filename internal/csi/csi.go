// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	"kubusan.io/kubusan/internal/common/config"
	csiclient "kubusan.io/kubusan/internal/csi/common/client"
	"kubusan.io/kubusan/internal/csi/controller"
	"kubusan.io/kubusan/internal/csi/identity"
	"kubusan.io/kubusan/internal/csi/node"
)

func RunControllerPlugin() error {
	return serve(true, func(server *grpc.Server, client *csiclient.CsiK8sClient) {
		csi.RegisterIdentityServer(server, &identity.IdentityServer{Health: client})
		csi.RegisterControllerServer(server, controller.NewControllerServer(client))
	})
}

func RunNodePlugin() error {
	return serve(false, func(server *grpc.Server, client *csiclient.CsiK8sClient) {
		// A relocated kubelet root is the one supported reason request
		// paths would otherwise be rejected (finding KSA-13, issue #302);
		// say what the plugin is confining itself to, so a typo in the
		// knob is diagnosable from the pod log instead of a thousand
		// InvalidArgument teardown retries.
		if root := config.KubeletRootDir(); root != config.DefaultKubeletRootDir {
			log.FromContext(context.Background()).Info("confining node request paths to a non-default kubelet root",
				"kubeletRoot", root, "env", config.KubeletRootEnvVar)
		}
		csi.RegisterIdentityServer(server, &identity.IdentityServer{Health: client})
		csi.RegisterNodeServer(server, node.NewNodeServer(client))
	})
}

// sanitizeForLog strips CSI secret material from a value before it is
// logged.  The gRPC interceptor logs every request before the handler
// runs - i.e. before any validation or rejection - and CSI request
// messages carry Secrets maps (CreateVolume, NodeStage/NodePublish,
// ControllerPublish/Expand...).  Without this, a secret forwarded by
// kubelet lands verbatim in every node-plugin log at Info (assessment
// KSA-12, issue #301).  proto.Clone + reflection covers every message
// type generically; the handler still receives the untouched original.
// Anything that is not a protobuf message is returned unchanged.
func sanitizeForLog(msg interface{}) interface{} {
	pb, ok := msg.(proto.Message)
	if !ok {
		return msg
	}
	clone := proto.Clone(pb)
	clone.ProtoReflect().Range(func(fd protoreflect.FieldDescriptor, _ protoreflect.Value) bool {
		if fd.Name() == "secrets" {
			clone.ProtoReflect().Clear(fd)
		}
		return true
	})
	return clone
}

// listenCsiSocket creates the unix-domain listener the gRPC server
// serves on, with the permissions a plugin's control interface needs
// (finding KSA-13, issue #302).
//
// A fresh unix socket is created 0777 & ~umask, so the mode of the
// socket that answers kubelet depended on whatever umask the container
// happened to run with; at umask 0000 every process on the node that can
// reach the path could drive the driver — mount, unmount and delete
// through a privileged plugin.  Both halves of the path are therefore
// set explicitly:
//
//   - the directory: 0750 when this call creates it (MkdirAll would
//     apply the umask), never loosened when it already exists, and a
//     world-writable directory is tightened to 0750 — in a
//     world-writable directory any local process can replace the socket
//     file and take the driver's identity.  Tightening rather than
//     refusing is what makes the controller plugin work: its socket
//     directory is a Kubernetes emptyDir, which the kubelet always
//     creates 0777 (issue #418).  A non-root plugin cannot chmod that
//     kubelet-owned volume at all (EPERM) — serving then continues with
//     a group-accessible socket (0770), which is safe because the
//     volume's reach is exactly this pod and its trusted sidecars; a
//     tightening that succeeds yet leaves the bit set stays a refusal;
//   - the socket itself: 0700 after Listen, i.e. the plugin's own user
//     only — or 0770 with the fallback above, which still closes it to
//     everyone outside the pod.  The consumers are kubelet (root on the
//     host, exempt from the check) and the sidecars of this very pod,
//     which share the socket's user, or, under restricted admission
//     with per-container random UIDs, its fsGroup.
//
// chmodFn is the chmod(2) entry point used to tighten a pre-existing
// world-writable socket directory; a package var so the fallback (chmod
// cannot succeed) and the refusal (chmod without effect) are testable
// without privileges.
var chmodFn = os.Chmod

// Extracted from serve so the mode contract is unit-testable.
func listenCsiSocket(path string) (net.Listener, error) {
	dir := filepath.Dir(path)

	info, err := os.Stat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return nil, fmt.Errorf("failed to create socket directory %s: %v", dir, err)
		}
		// MkdirAll masks the requested mode with the umask; the socket
		// directory is ours, so insist on it.
		if err := os.Chmod(dir, 0o750); err != nil { //nolint:gosec // G302: a directory must be traversable; 0750 is the tightest mode that still lets this pod's own containers reach the socket
			return nil, fmt.Errorf("failed to set mode of socket directory %s: %v", dir, err)
		}
		info, err = os.Stat(dir)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to inspect socket directory %s: %v", dir, err)
	}
	// socketMode widens only for a socket directory that provably
	// belongs to this pod and cannot be tightened; see below.
	socketMode := os.FileMode(0o700)
	if info.Mode().Perm()&0o002 != 0 {
		// Kubernetes creates mounted emptyDirs world-writable, and the
		// controller pod's socket directory is exactly one: refuse
		// nothing yet, tighten first (issue #418), then re-verify.
		if err := chmodFn(dir, 0o750); err != nil {
			// A non-root plugin (restricted admission — the posture
			// the self-service install is built on, see the
			// controller-plugin manifest) cannot chmod a
			// kubelet-owned emptyDir: EPERM.  Serving anyway is
			// still safe, because the volume's reach IS the pod:
			// only this pod's own containers — the driver's trusted
			// sidecars — can see or replace the socket, and the
			// kubelet keeps the directory group-managed (setgid +
			// fsGroup).  The socket therefore goes to 0770 below:
			// reachable by exactly those containers, closed to
			// everyone else.  A tightening that a root plugin could
			// not perform stays a hard refusal.
			socketMode = 0o770
		} else {
			info, err = os.Stat(dir)
			if err != nil {
				return nil, fmt.Errorf("failed to inspect socket directory %s: %v", dir, err)
			}
			if info.Mode().Perm()&0o002 != 0 {
				return nil, fmt.Errorf("refusing to serve on %s: socket directory %s remains world-writable after tightening (%04o)",
					path, dir, info.Mode().Perm())
			}
		}
	}

	// remove any leftover socket file
	err = os.Remove(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("failed to remove stale socket %s: %v", path, err)
	}

	listener, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("failed to listen: %v", err)
	}
	if err := os.Chmod(path, socketMode); err != nil { //nolint:gosec // G302: a unix socket needs its execute bit to be connectable; socketMode is owner-only (0700) unless the directory proved to be an unchmodable pod volume, see above
		_ = listener.Close()
		return nil, fmt.Errorf("failed to restrict socket %s: %v", path, err)
	}
	return listener, nil
}

func serve(cluster bool, register func(*grpc.Server, *csiclient.CsiK8sClient)) error {
	// Set up structured logging

	// Production logging for the shipped driver:
	// KUBUSAN_DEV_LOGS=true or --zap-devel restores development mode.
	opts := zap.Options{
		Development: config.DevLogsEnabled(),
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	log.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	// create Kubernetes client

	client, done, err := csiclient.NewCsiK8sClient(cluster)
	if err != nil {
		return err
	}

	// create gRPC server

	listener, err := listenCsiSocket(config.CsiSocketPath)
	if err != nil {
		return err
	}

	loggingInterceptor := func(
		ctx context.Context,
		req interface{},
		info *grpc.UnaryServerInfo,
		handler grpc.UnaryHandler,
	) (interface{}, error) {
		log := log.FromContext(ctx).WithValues("method", info.FullMethod)
		log.Info("gRPC entry", "request", sanitizeForLog(req))
		resp, err := handler(ctx, req)
		if err == nil {
			log.Info("gRPC success", "response", sanitizeForLog(resp))
		} else {
			log.Error(err, "gRPC failure")
		}
		return resp, err
	}

	server := grpc.NewServer(grpc.ChainUnaryInterceptor(loggingInterceptor))

	register(server, client)

	// Handle SIGTERM gracefully.

	log := log.FromContext(context.Background())
	c := make(chan os.Signal, 2)
	signal.Notify(c, os.Interrupt, syscall.SIGTERM)
	log.Info("registered for shutdown signals")
	go func() {
		<-c
		log.Info("shutdown signal received, initiating graceful shutdown")
		timer := time.AfterFunc(5*time.Second, func() {
			log.Info("graceful shutdown taking too long, forcing stop")
			server.Stop()
		})
		defer timer.Stop()
		go func() {
			client.Cancel()
		}()
		server.GracefulStop()
		<-done
		log.Info("server stopped gracefully")
	}()

	// Withdraw the gRPC server when the client manager dies.
	//
	// The manager goroutine closes `done` whether it returned from an
	// error or from a deliberate Cancel (issue #316, KSA-17): only the
	// client's health tells the two apart.  Serving on means answering
	// RPCs from the manager's cache, so a dead manager must end the
	// gRPC server - otherwise the plugin lies "ready" against a dead
	// cache until its sidecars time out.  Stopping the listener makes
	// kubelet see connection failures, and the process exiting lets
	// the kubelet restart the plugin with a fresh, healthy client.
	// The SIGTERM path above cancels while the client is still
	// healthy, so it does not trip this watchdog.
	go func() {
		<-done
		if client.Health() {
			return
		}
		log.Error(fmt.Errorf("%s", client.HealthMessage()),
			"kubernetes client manager failed, withdrawing the gRPC server")
		server.Stop()
	}()

	// run gRPC server

	err = server.Serve(listener)
	if err == nil && !client.Health() {
		// Stop() above ends Serve without an error; surface the real
		// cause so the process exit is diagnosable.
		err = fmt.Errorf("kubernetes client manager failed: %s", client.HealthMessage())
	}
	return err
}
