// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"
	"flag"
	"fmt"
	"net"
	"os"
	"os/signal"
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

	// remove any leftover socket file

	err = os.Remove(config.CsiSocketPath)
	if err != nil && !os.IsNotExist(err) {
		return err
	}

	// create gRPC server

	listener, err := net.Listen("unix", config.CsiSocketPath)
	if err != nil {
		return fmt.Errorf("failed to listen: %v", err)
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
