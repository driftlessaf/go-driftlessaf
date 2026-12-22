/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package mcpeventsreconciler

import (
	"context"
	"errors"
	"sync"
	"time"

	"chainguard.dev/driftlessaf/agents/toolcall/mcpevents"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// connectTimeout bounds how long a reconcile waits for a session, whether it
// opens one or waits for another reconcile to open it.
const connectTimeout = 30 * time.Second

// sessions shares one MCP session between reconciles.
type sessions struct {
	connect func(context.Context) (*mcp.ClientSession, error)
	// connecting holds a token while a reconcile opens a session.
	connecting chan struct{}

	mu sync.Mutex
	// current is the session for new reconciles, or nil.
	current *session
}

// session is one MCP session. Several reconciles can use it at a time, so it
// is closed when the last of them releases it.
type session struct {
	client *mcpevents.Client
	conn   *mcp.ClientSession
	// users is guarded by sessions.mu.
	users int
}

func newSessions(connect func(context.Context) (*mcp.ClientSession, error)) *sessions {
	return &sessions{connect: connect, connecting: make(chan struct{}, 1)}
}

// acquire returns the current session, and opens one if there is none. The
// caller releases it.
func (p *sessions) acquire(ctx context.Context) (*session, error) {
	if s := p.use(); s != nil {
		return s, nil
	}
	ctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	select {
	case p.connecting <- struct{}{}:
		defer func() { <-p.connecting }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	// Another reconcile may have opened one in the meantime.
	if s := p.use(); s != nil {
		return s, nil
	}
	conn, err := p.connect(ctx)
	if err != nil {
		return nil, err
	}
	if conn == nil {
		return nil, errors.New("connect returned no session")
	}
	client, err := mcpevents.NewClient(conn)
	if err != nil {
		return nil, errors.Join(err, conn.Close())
	}
	s := &session{client: client, conn: conn, users: 1}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.current = s
	return s, nil
}

// use returns the current session with one more user, or nil.
func (p *sessions) use() *session {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.current != nil {
		p.current.users++
	}
	return p.current
}

// release ends one use of s. When broken is set, later reconciles open a new
// session.
func (p *sessions) release(s *session, broken bool) error {
	p.mu.Lock()
	s.users--
	if broken && p.current == s {
		p.current = nil
	}
	unused := p.current != s && s.users == 0
	p.mu.Unlock()
	if unused {
		return s.conn.Close()
	}
	return nil
}

// close drops the current session. It closes it now if no reconcile uses it,
// and otherwise when the last one releases it.
func (p *sessions) close() error {
	p.mu.Lock()
	s := p.current
	p.current = nil
	unused := s != nil && s.users == 0
	p.mu.Unlock()
	if unused {
		return s.conn.Close()
	}
	return nil
}
