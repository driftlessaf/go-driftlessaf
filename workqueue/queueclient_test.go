/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package workqueue

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"

	"golang.org/x/oauth2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
)

// bothServices serves QueueService and WorkqueueService, and records the
// authorization each call carries.
type bothServices struct {
	UnimplementedQueueServiceServer
	UnimplementedWorkqueueServiceServer

	mu   sync.Mutex
	auth []string
}

func (s *bothServices) record(ctx context.Context) {
	md, _ := metadata.FromIncomingContext(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.auth = append(s.auth, md.Get("authorization")...)
}

func (s *bothServices) authorizations() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.auth)
}

func (s *bothServices) ListKeys(ctx context.Context, _ *ListKeysRequest) (*ListKeysResponse, error) {
	s.record(ctx)
	return &ListKeysResponse{Keys: []*KeyState{{Key: "k"}}}, nil
}

func (s *bothServices) Process(ctx context.Context, _ *ProcessRequest) (*ProcessResponse, error) {
	s.record(ctx)
	return &ProcessResponse{}, nil
}

// callBoth calls one method of each service through c.
func callBoth(t *testing.T, c QueueClient) {
	t.Helper()
	resp, err := c.ListKeys(t.Context(), &ListKeysRequest{Queue: "q"})
	if err != nil {
		t.Fatalf("ListKeys: %v", err)
	}
	if len(resp.GetKeys()) != 1 {
		t.Errorf("ListKeys: got = %v, want one key", resp.GetKeys())
	}
	if _, err := c.Process(t.Context(), &ProcessRequest{Key: "k"}); err != nil {
		t.Fatalf("Process: %v", err)
	}
}

func newBothServer() (*grpc.Server, *bothServices) {
	srv := grpc.NewServer()
	svc := &bothServices{}
	RegisterQueueServiceServer(srv, svc)
	RegisterWorkqueueServiceServer(srv, svc)
	return srv, svc
}

func TestQueueClientHTTPS(t *testing.T) {
	srv, svc := newBothServer()
	ts := httptest.NewUnstartedServer(srv)
	ts.EnableHTTP2 = true
	ts.StartTLS()
	t.Cleanup(ts.Close)

	var gotAudience string
	newTokenSource := func(_ context.Context, audience string) (oauth2.TokenSource, error) {
		gotAudience = audience
		return oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "id-token"}), nil
	}
	roots := x509.NewCertPool()
	roots.AddCert(ts.Certificate())
	conn, err := dialWith(t.Context(), "test", ts.URL, newTokenSource,
		grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12})))
	if err != nil {
		t.Fatalf("dialWith: %v", err)
	}
	c := queueClientFor(conn)
	t.Cleanup(func() { _ = c.Close() })

	callBoth(t, c)
	if gotAudience != ts.URL {
		t.Errorf("token audience: got = %q, want = %q", gotAudience, ts.URL)
	}
	if want := []string{"Bearer id-token", "Bearer id-token"}; !slices.Equal(svc.authorizations(), want) {
		t.Errorf("authorization: got = %v, want = %v", svc.authorizations(), want)
	}
}

func TestQueueClientPlain(t *testing.T) {
	srv, svc := newBothServer()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	c, err := NewQueueClient(t.Context(), "http://"+lis.Addr().String())
	if err != nil {
		t.Fatalf("NewQueueClient: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	callBoth(t, c)
	if got := svc.authorizations(); len(got) != 0 {
		t.Errorf("authorization: got = %v, want none on a plain endpoint", got)
	}
}
