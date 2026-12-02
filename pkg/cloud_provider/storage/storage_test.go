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

package storage

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/storage/control/apiv2/controlpb"
	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/util"
	"golang.org/x/oauth2"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

func TestCompareBuckets(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name               string
		a                  *ServiceBucket
		b                  *ServiceBucket
		expectedMismatches []string
	}{
		{
			name: "matches equal",
			a: &ServiceBucket{
				Name:      "name",
				Project:   "project",
				Location:  "location",
				SizeBytes: 10 * util.MiB,
			},
			b: &ServiceBucket{
				Name:      "name",
				Project:   "project",
				Location:  "location",
				SizeBytes: 10 * util.MiB,
			},
		},
		{
			name: "nothing matches",
			a: &ServiceBucket{
				Name:      "name1",
				Project:   "project1",
				Location:  "location1",
				SizeBytes: 10 * util.MiB,
			},
			b: &ServiceBucket{
				Name:      "name2",
				Project:   "project2",
				Location:  "location2",
				SizeBytes: 20 * util.MiB,
			},
			expectedMismatches: []string{
				"bucket name",
				"bucket project",
				"bucket location",
				"bucket size",
			},
		},
	}

	for _, test := range cases {
		err := CompareBuckets(test.a, test.b)
		if len(test.expectedMismatches) == 0 {
			if err != nil {
				t.Errorf("test %v failed:\nexpected match,\ngot error %q", test.name, err)
			}
		} else {
			if err == nil {
				t.Errorf("test %v failed:\nexpected mismatches %q,\ngot success", test.expectedMismatches, test.name)
			} else {
				missedMismatches := []string{}
				for _, mismatch := range test.expectedMismatches {
					if !strings.Contains(err.Error(), mismatch) {
						missedMismatches = append(missedMismatches, mismatch)
					}
				}
				if len(missedMismatches) > 0 {
					t.Errorf("test %q failed:\nexpected mismatches %q,\nmissed mismatches %q", test.name, test.expectedMismatches, missedMismatches)
				}
			}
		}
	}
}

type countingTokenSource struct {
	calls  atomic.Int32
	expiry time.Time
}

func (c *countingTokenSource) Token() (*oauth2.Token, error) {
	c.calls.Add(1)
	return &oauth2.Token{
		AccessToken: "test-token",
		TokenType:   "Bearer",
		Expiry:      c.expiry,
	}, nil
}

type fakeStorageControlServer struct {
	controlpb.UnimplementedStorageControlServer
}

func (*fakeStorageControlServer) GetStorageLayout(_ context.Context, _ *controlpb.GetStorageLayoutRequest) (*controlpb.StorageLayout, error) {
	return &controlpb.StorageLayout{LocationType: "multi-region"}, nil
}

func TestSetupServiceReusesToken(t *testing.T) {
	t.Parallel()

	tlsServer := httptest.NewTLSServer(nil)
	tlsServer.Close()

	certPool := x509.NewCertPool()
	certPool.AddCert(tlsServer.Certificate())
	serverCreds := credentials.NewTLS(&tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: tlsServer.TLS.Certificates,
	})
	clientCreds := credentials.NewTLS(&tls.Config{
		MinVersion: tls.VersionTLS12,
		RootCAs:    certPool,
	})

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen() error = %v", err)
	}
	grpcServer := grpc.NewServer(grpc.Creds(serverCreds))
	controlpb.RegisterStorageControlServer(grpcServer, &fakeStorageControlServer{})
	go func() {
		_ = grpcServer.Serve(lis)
	}()
	t.Cleanup(grpcServer.Stop)

	testCases := []struct {
		name      string
		nilTS     bool
		expiry    time.Time
		wantCalls int32
		wantErr   bool
	}{
		{
			name:    "nil token source returns error",
			nilTS:   true,
			wantErr: true,
		},
		{
			name:      "valid token is reused across setup and BucketLocationType",
			expiry:    time.Now().Add(time.Hour),
			wantCalls: 1,
		},
		{
			name:      "expired token is refreshed on BucketLocationType",
			expiry:    time.Now().Add(-time.Minute),
			wantCalls: 2,
		},
	}

	sm := &gcsServiceManager{
		controlClientOpts: []option.ClientOption{
			option.WithGRPCDialOption(grpc.WithTransportCredentials(clientCreds)),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var ts oauth2.TokenSource
			var countingTS *countingTokenSource
			if !tc.nilTS {
				countingTS = &countingTokenSource{expiry: tc.expiry}
				ts = countingTS
			}
			svc, err := sm.SetupService(context.Background(), ts, lis.Addr().String())
			if tc.wantErr {
				if err == nil {
					t.Fatalf("SetupService() error = nil, want non-nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("SetupService() error = %v", err)
			}
			defer svc.Close()

			locationType, err := svc.BucketLocationType(context.Background(), &ServiceBucket{Name: "test-bucket"})
			if err != nil {
				t.Fatalf("BucketLocationType() error = %v", err)
			}
			if locationType != "multi-region" {
				t.Errorf("BucketLocationType() = %q, want %q", locationType, "multi-region")
			}
			if got := countingTS.calls.Load(); got != tc.wantCalls {
				t.Errorf("Token() calls = %d, want %d", got, tc.wantCalls)
			}
		})
	}
}
