/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package mcptools

import (
	"context"
	"crypto/rand"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"chainguard.dev/driftlessaf/agents/toolcall/mcpevents"
)

// termMissingEvent names the event type for a call to define that asked for
// a term the glossary does not define.
const termMissingEvent = "term.missing"

const (
	// maxMissing is how many events the server keeps for clients to replay.
	maxMissing = 100
	// maxTermBytes is the longest term the server keeps. Callers choose the
	// terms, so without a limit they could fill the memory.
	maxTermBytes = 64
)

// termMissing is the payload of a term.missing event. A caller of define
// wrote Term, so whoever polls for it must treat it as untrusted.
type termMissing struct {
	Term string `json:"term"`
}

// missingTerms keeps the last term.missing events in memory, which suits a
// server that runs as one process. Replicas need a log that they share, so
// that any of them can answer the next poll.
type missingTerms struct {
	// id tells this process's cursors from those of an earlier one, whose
	// events are gone.
	id string

	mu sync.Mutex
	// events are the last events, oldest first. The first one is event
	// number first.
	events []mcpevents.Event
	first  int
}

func newMissingTerms() *missingTerms {
	return &missingTerms{id: rand.Text()}
}

// add records that a caller asked for term.
func (m *missingTerms) add(term string) {
	if term == "" || len(term) > maxTermBytes {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.events = append(m.events, mcpevents.Event{
		ID:   m.cursor(m.first + len(m.events)),
		Time: time.Now(),
		Data: termMissing{Term: term},
	})
	if len(m.events) > maxMissing {
		m.events = m.events[1:]
		m.first++
	}
}

// source offers the events to clients.
func (m *missingTerms) source() mcpevents.Source {
	return mcpevents.Source{
		Type: mcpevents.EventType{
			Name:        termMissingEvent,
			Description: "A caller asked for a term that the glossary does not define.",
			InputSchema: map[string]any{"type": "object", "additionalProperties": false},
			PayloadSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"term": map[string]any{"type": "string"}},
				"required":   []string{"term"},
			},
		},
		// The token from NewHandler's verifier gives access to all of this
		// server. A server whose callers differ reads the caller with
		// auth.TokenInfoFromContext here, and refuses with
		// mcpevents.ErrForbidden.
		Authorize: mcpevents.AllowAll,
		Poll:      m.poll,
	}
}

// poll returns the events from the request's cursor on.
func (m *missingTerms) poll(_ context.Context, req mcpevents.PollRequest) (*mcpevents.Page, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	end := m.first + len(m.events)
	if req.Cursor == nil {
		return &mcpevents.Page{Cursor: new(m.cursor(end))}, nil
	}
	start, ok := m.position(*req.Cursor)
	if !ok || start < m.first || start > end {
		// The events after the cursor are gone, or the cursor is not one of
		// this process. Start from the oldest event, and report the gap.
		start, ok = m.first, false
	}
	next := min(end, start+req.Limit)
	return &mcpevents.Page{
		Events:    slices.Clone(m.events[start-m.first : next-m.first]),
		Cursor:    new(m.cursor(next)),
		Truncated: !ok,
		HasMore:   next < end,
	}, nil
}

// cursor returns the cursor of event number n, which is also its ID.
func (m *missingTerms) cursor(n int) string {
	return fmt.Sprintf("%s.%d", m.id, n)
}

// position returns the event number in cursor, and whether this process made
// the cursor. The number comes from the client: it can be any integer.
func (m *missingTerms) position(cursor string) (int, bool) {
	number, ok := strings.CutPrefix(cursor, m.id+".")
	if !ok {
		return 0, false
	}
	n, err := strconv.Atoi(number)
	return n, err == nil
}
