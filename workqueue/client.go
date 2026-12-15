/*
Copyright 2024 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package workqueue

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	delegate "chainguard.dev/go-grpc-kit/pkg/options"
	"golang.org/x/oauth2"
	"google.golang.org/api/idtoken"
	grpc "google.golang.org/grpc"
	"google.golang.org/grpc/credentials/oauth"
)

type Client interface {
	WorkqueueServiceClient

	Close() error
}

func NewWorkqueueClient(ctx context.Context, endpoint string, addlOpts ...grpc.DialOption) (Client, error) {
	conn, err := dial(ctx, "NewWorkqueueClient", endpoint, addlOpts...)
	if err != nil {
		return nil, err
	}

	return &clients{
		WorkqueueServiceClient: NewWorkqueueServiceClient(conn),
		conn:                   conn,
	}, nil
}

// QueueClient calls a queue receiver's QueueService and its WorkqueueService
// over one connection.
type QueueClient interface {
	QueueServiceClient
	WorkqueueServiceClient

	Close() error
}

// NewQueueClient connects to the queue receiver at endpoint, as
// NewWorkqueueClient does, and returns a client of both of its services.
func NewQueueClient(ctx context.Context, endpoint string, addlOpts ...grpc.DialOption) (QueueClient, error) {
	conn, err := dial(ctx, "NewQueueClient", endpoint, addlOpts...)
	if err != nil {
		return nil, err
	}
	return queueClientFor(conn), nil
}

// queueClientFor returns a QueueClient that calls both services on conn and
// closes conn.
func queueClientFor(conn *grpc.ClientConn) QueueClient {
	return &queueClients{
		QueueServiceClient:     NewQueueServiceClient(conn),
		WorkqueueServiceClient: NewWorkqueueServiceClient(conn),
		conn:                   conn,
	}
}

// dial connects to the gRPC server at endpoint, a URL, with addlOpts applied
// last. caller names the constructor in the error for a failed connection.
func dial(ctx context.Context, caller, endpoint string, addlOpts ...grpc.DialOption) (*grpc.ClientConn, error) {
	return dialWith(ctx, caller, endpoint, func(ctx context.Context, audience string) (oauth2.TokenSource, error) {
		return idtoken.NewTokenSource(ctx, audience)
	}, addlOpts...)
}

// dialWith is dial with the source of ID tokens for an https endpoint.
func dialWith(ctx context.Context, caller, endpoint string, newTokenSource func(context.Context, string) (oauth2.TokenSource, error), addlOpts ...grpc.DialOption) (*grpc.ClientConn, error) {
	apiURI, err := url.Parse(endpoint)
	if err != nil {
		return nil, fmt.Errorf("failed to parse service address, must be a url: %w", err)
	}

	target, opts := delegate.GRPCOptions(*apiURI)
	opts = append(opts, keepaliveOptions(apiURI.Scheme)...)

	// If the endpoint is TLS terminated (not on K8s), then we are running on
	// Cloud Run and we should authenticate with an ID token.
	if strings.HasPrefix(endpoint, "https://") {
		ts, err := newTokenSource(ctx, endpoint)
		if err != nil {
			return nil, fmt.Errorf("google identity token source: %w", err)
		}
		opts = append(opts, grpc.WithPerRPCCredentials(oauth.TokenSource{
			TokenSource: oauth2.ReuseTokenSource(nil, ts),
		}))
	}

	opts = append(opts, addlOpts...)

	conn, err := grpc.NewClient(target, opts...)
	if err != nil {
		return nil, fmt.Errorf("%s: failed to connect to the server: %w", caller, err)
	}
	return conn, nil
}

// keepaliveOptions returns the keepalive dial options for a target with the
// given URL scheme. An https target is a Cloud Run service reached through
// Google's frontend, where an outbound VPC connection that sits idle for ten
// minutes is severed without notice; pinging it keeps a long unary RPC's
// connection alive and surfaces a dead one within the ping timeout instead of
// on the next write. Any other target talks to a gRPC server directly, and a
// server on gRPC's default enforcement policy answers these pings with a
// too_many_pings GOAWAY, so those targets get none. Callers can still supply
// their own keepalive parameters through addlOpts, which apply last.
func keepaliveOptions(scheme string) []grpc.DialOption {
	if scheme != "https" {
		return nil
	}
	return []grpc.DialOption{delegate.KeepaliveDialOption()}
}

type clients struct {
	WorkqueueServiceClient

	conn *grpc.ClientConn
}

// Close implements Client
func (c *clients) Close() error {
	return c.conn.Close()
}

type queueClients struct {
	QueueServiceClient
	WorkqueueServiceClient

	conn *grpc.ClientConn
}

// Close implements QueueClient.
func (c *queueClients) Close() error {
	return c.conn.Close()
}
