/*
Copyright 2018 The Kubernetes Authors.
Copyright 2022 Google LLC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    https://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package driver

import (
	"errors"
	"net"
	"sync"

	csi "github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/util"
	"github.com/googlecloudplatform/gcs-fuse-csi-driver/proto/mounter"
	"google.golang.org/grpc"
	"k8s.io/klog/v2"
)

// Defines Non blocking GRPC server interfaces.
type NonBlockingGRPCServer interface {
	// Start services at the endpoint
	Start(endpoint string, ids csi.IdentityServer, cs csi.ControllerServer, ns csi.NodeServer, ms mounter.MounterServer)
	// Waits for the service to stop
	Wait()
	// Stops the service gracefully
	Stop()
	// Stops the service forcefully
	ForceStop()
}

func NewNonBlockingGRPCServer() NonBlockingGRPCServer {
	return &nonBlockingGRPCServer{}
}

// NonBlocking server.
type nonBlockingGRPCServer struct {
	wg     sync.WaitGroup
	server *grpc.Server
}

func (s *nonBlockingGRPCServer) Start(endpoint string, ids csi.IdentityServer, cs csi.ControllerServer, ns csi.NodeServer, ms mounter.MounterServer) {
	// The server is built here rather than in serve so that it exists as soon as
	// Start returns. A SIGTERM that arrives while serve is still reaching its own
	// assignment would otherwise leave Stop dereferencing a nil server.
	opts := []grpc.ServerOption{
		grpc.UnaryInterceptor(logGRPC),
	}
	server := grpc.NewServer(opts...)
	s.server = server

	if ids != nil {
		csi.RegisterIdentityServer(server, ids)
	}
	if cs != nil {
		csi.RegisterControllerServer(server, cs)
	}
	if ns != nil {
		csi.RegisterNodeServer(server, ns)
	}
	if ms != nil {
		mounter.RegisterMounterServer(server, ms)
	}

	s.wg.Add(1)

	go s.serve(endpoint)
}

func (s *nonBlockingGRPCServer) Wait() {
	s.wg.Wait()
}

func (s *nonBlockingGRPCServer) Stop() {
	if s.server == nil {
		return
	}
	s.server.GracefulStop()
}

func (s *nonBlockingGRPCServer) ForceStop() {
	if s.server == nil {
		return
	}
	s.server.Stop()
}

func (s *nonBlockingGRPCServer) serve(endpoint string) {
	defer s.wg.Done()

	scheme, addr, err := util.ParseEndpoint(endpoint, true)
	if err != nil {
		klog.Fatalf("failed to parse endpoint %v", err)
	}

	klog.Infof("Start listening with scheme %v, addr %v", scheme, addr)
	listener, err := net.Listen(scheme, addr)
	if err != nil {
		klog.Fatalf("Failed to listen: %v", err)
	}

	klog.Infof("Listening for connections on address: %#v", listener.Addr())

	// Shutdown can win the race against listening, which Serve reports rather
	// than treats as a failure.
	if err := s.server.Serve(listener); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
		klog.Fatal(err.Error())
	}
}
