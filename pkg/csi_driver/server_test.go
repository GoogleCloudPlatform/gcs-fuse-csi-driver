/*
Copyright 2026 Google LLC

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
	"context"
	"path/filepath"
	"testing"
	"time"

	csi "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

func TestNonBlockingGRPCServerStopUnblocksWait(t *testing.T) {
	testCases := []struct {
		name string
		stop func(s NonBlockingGRPCServer)
	}{
		{
			name: "graceful stop unblocks wait",
			stop: func(s NonBlockingGRPCServer) { s.Stop() },
		},
		{
			name: "force stop unblocks wait",
			stop: func(s NonBlockingGRPCServer) { s.ForceStop() },
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			sockPath := filepath.Join(t.TempDir(), "csi.sock")
			endpoint := "unix:" + sockPath

			s := NewNonBlockingGRPCServer()
			s.Start(endpoint, newIdentityServer(nil), nil, nil, nil)

			conn, err := grpc.NewClient("unix://"+sockPath, grpc.WithTransportCredentials(insecure.NewCredentials()))
			if err != nil {
				t.Fatalf("failed to create grpc client: %v", err)
			}
			defer conn.Close()

			client := csi.NewIdentityClient(conn)
			deadline := time.Now().Add(5 * time.Second)
			var probeErr error
			for time.Now().Before(deadline) {
				ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
				_, probeErr = client.Probe(ctx, &csi.ProbeRequest{})
				cancel()
				if probeErr == nil {
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
			if probeErr != nil {
				t.Fatalf("gRPC server did not become ready: %v", probeErr)
			}

			_ = conn.Close()

			done := make(chan struct{})
			go func() {
				s.Wait()
				close(done)
			}()

			tc.stop(s)

			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatalf("Wait() did not return after %s", tc.name)
			}
		})
	}
}

func TestNonBlockingGRPCServerStopBeforeServing(t *testing.T) {
	testCases := []struct {
		name string
		stop func(s NonBlockingGRPCServer)
	}{
		{
			name: "graceful stop before serving",
			stop: func(s NonBlockingGRPCServer) { s.Stop() },
		},
		{
			name: "force stop before serving",
			stop: func(s NonBlockingGRPCServer) { s.ForceStop() },
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			sockPath := filepath.Join(t.TempDir(), "csi.sock")
			endpoint := "unix:" + sockPath

			s := NewNonBlockingGRPCServer()
			s.Start(endpoint, newIdentityServer(nil), nil, nil, nil)

			// No wait for readiness: a node that is already being removed sends
			// SIGTERM while the server is still coming up.
			tc.stop(s)

			done := make(chan struct{})
			go func() {
				s.Wait()
				close(done)
			}()

			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatalf("Wait() did not return after %s", tc.name)
			}
		})
	}
}
