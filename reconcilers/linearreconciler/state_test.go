/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package linearreconciler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// stateTestBotID is the viewer the mock server reports, and so the creator
// Load trusts for state attachments.
const stateTestBotID = "bot-1"

// testBotState is a sample bot domain struct used in tests.
type testBotState struct {
	Location string `json:"location"`
	Health   int    `json:"health"`
}

// newStateTestServer creates a mock server that serves attachment content
// and handles GraphQL mutations (comment create/update, file upload, attachment ops).
func newStateTestServer(t *testing.T, attachmentContent map[string][]byte) *httptest.Server {
	t.Helper()

	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Handle attachment content downloads (GET requests).
		if r.Method == http.MethodGet {
			for path, content := range attachmentContent {
				if strings.HasSuffix(r.URL.Path, path) {
					w.Header().Set("Content-Type", "application/json")
					w.Write(content)
					return
				}
			}
			http.NotFound(w, r)
			return
		}

		// Handle PUT for file upload.
		if r.Method == http.MethodPut {
			w.WriteHeader(http.StatusOK)
			return
		}

		// Handle GraphQL mutations.
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		var resp any
		switch {
		case strings.Contains(req.Query, "viewer"):
			resp = map[string]any{
				"viewer": map[string]any{"id": stateTestBotID, "name": "Test Bot"},
			}
		case strings.Contains(req.Query, "commentCreate"):
			resp = map[string]any{
				"commentCreate": map[string]any{
					"success": true,
					"comment": map[string]any{"id": "new-comment-1"},
				},
			}
		case strings.Contains(req.Query, "commentUpdate"):
			resp = map[string]any{
				"commentUpdate": map[string]any{"success": true},
			}
		case strings.Contains(req.Query, "fileUpload"):
			resp = map[string]any{
				"fileUpload": map[string]any{
					"uploadFile": map[string]any{
						"uploadUrl": "http://" + r.Host + "/upload",
						"assetUrl":  "https://uploads.linear.app/test/asset",
						"headers":   []any{},
					},
				},
			}
		case strings.Contains(req.Query, "attachmentDelete"):
			resp = map[string]any{
				"attachmentDelete": map[string]any{"success": true},
			}
		case strings.Contains(req.Query, "attachmentCreate"):
			resp = map[string]any{
				"attachmentCreate": map[string]any{"success": true},
			}
		default:
			resp = map[string]any{}
		}

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"data": resp})
	}))
}

func TestStateManager_LoadSave_RoundTrip(t *testing.T) {
	// State JSON with metadata injected.
	stateJSON := `{"location":"Engine Room","health":80,"_commentId":"comment-42","_lastProcessedCommentId":"lpc-1"}`

	srv := newStateTestServer(t, map[string][]byte{
		"/state.json": []byte(stateJSON),
	})
	defer srv.Close()

	client := NewClientWithAPIKey("test-token").
		WithHTTPClient(srv.Client()).
		WithEndpoint(srv.URL)
	client.statePrefix = "test"

	issue := &Issue{ID: "issue-1"}
	issue.Attachments.Nodes = []Attachment{
		{ID: "att-1", Title: "test_state", URL: srv.URL + "/state.json", Creator: &User{ID: stateTestBotID}},
	}

	sm := client.NewStateManager(issue)

	var state testBotState
	found, err := sm.Load(t.Context(), &state)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if !found {
		t.Fatalf("found: got = %t, want = %t", found, true)
	}

	// Bot data should be populated.
	if state.Location != "Engine Room" {
		t.Errorf("Location: got = %q, want = %q", state.Location, "Engine Room")
	}
	if state.Health != 80 {
		t.Errorf("Health: got = %d, want = %d", state.Health, 80)
	}

	// Metadata should be extracted into StateManager.
	if sm.commentID != "comment-42" {
		t.Errorf("commentID: got = %q, want = %q", sm.commentID, "comment-42")
	}
	if sm.lastProcessedCommentID != "lpc-1" {
		t.Errorf("lastProcessedCommentID: got = %q, want = %q", sm.lastProcessedCommentID, "lpc-1")
	}
}

func TestStateManager_BotStructStaysClean(t *testing.T) {
	stateJSON := `{"location":"Bridge","health":100,"_commentId":"c-1","_lastProcessedCommentId":"lpc-1","extra_field":"ignored"}`

	srv := newStateTestServer(t, map[string][]byte{
		"/state.json": []byte(stateJSON),
	})
	defer srv.Close()

	client := NewClientWithAPIKey("test-token").
		WithHTTPClient(srv.Client()).
		WithEndpoint(srv.URL)
	client.statePrefix = "test"

	issue := &Issue{ID: "issue-1"}
	issue.Attachments.Nodes = []Attachment{
		{ID: "att-1", Title: "test_state", URL: srv.URL + "/state.json", Creator: &User{ID: stateTestBotID}},
	}

	sm := client.NewStateManager(issue)

	// Unmarshal into a map to verify no metadata keys leak through.
	var raw map[string]json.RawMessage
	found, err := sm.Load(t.Context(), &raw)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if !found {
		t.Fatalf("found: got = %t, want = %t", found, true)
	}

	if _, ok := raw["_commentId"]; ok {
		t.Error("_commentId should not be in bot state")
	}
	if _, ok := raw["_lastProcessedCommentId"]; ok {
		t.Error("_lastProcessedCommentId should not be in bot state")
	}
	// Non-metadata fields should survive.
	if _, ok := raw["location"]; !ok {
		t.Error("location should be in bot state")
	}
}

func TestStateManager_LoadNoAttachment(t *testing.T) {
	client := NewClientWithAPIKey("test-token")
	client.statePrefix = "test"

	issue := &Issue{ID: "issue-1"}
	// No attachments.

	sm := client.NewStateManager(issue)

	var state testBotState
	found, err := sm.Load(t.Context(), &state)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if found {
		t.Errorf("found: got = %t, want = %t", found, false)
	}
}

func TestStateManager_UnprocessedComments_LoopPrevention(t *testing.T) {
	botID := "bot-1"

	issue := &Issue{ID: "issue-1"}
	issue.Comments.Nodes = []Comment{
		{ID: "c1", Body: "bot response", User: User{ID: botID}, CreatedAt: time.Now().Add(-2 * time.Minute)},
		{ID: "c2", Body: "player move", User: User{ID: "player-1"}, CreatedAt: time.Now().Add(-1 * time.Minute)},
	}

	client := NewClientWithAPIKey("test-token")
	sm := client.NewStateManager(issue)

	// First call: should return the unprocessed comment.
	unprocessed := sm.UnprocessedComments(botID)
	if len(unprocessed) != 1 {
		t.Fatalf("unprocessed comments: got = %d, want = %d", len(unprocessed), 1)
	}
	if unprocessed[0].ID != "c2" {
		t.Errorf("unprocessed[0].ID: got = %q, want = %q", unprocessed[0].ID, "c2")
	}

	// Simulate what Save does: mark pending comments as processed.
	sm.lastProcessedCommentID = sm.pendingComments[len(sm.pendingComments)-1].ID
	sm.pendingComments = nil

	// Second call (simulating re-reconciliation): should return nil.
	unprocessed = sm.UnprocessedComments(botID)
	if len(unprocessed) != 0 {
		t.Errorf("unprocessed comments after marking processed: got = %d, want = %d", len(unprocessed), 0)
	}
}

func TestStateManager_UnprocessedComments_NewCommentBreaksLoop(t *testing.T) {
	botID := "bot-1"

	issue := &Issue{ID: "issue-1"}
	issue.Comments.Nodes = []Comment{
		{ID: "c1", Body: "bot response", User: User{ID: botID}, CreatedAt: time.Now().Add(-2 * time.Minute)},
		{ID: "c2", Body: "player move", User: User{ID: "player-1"}, CreatedAt: time.Now().Add(-1 * time.Minute)},
	}

	client := NewClientWithAPIKey("test-token")
	sm := client.NewStateManager(issue)
	sm.lastProcessedCommentID = "c2" // Already processed c2.

	// Should return nil since c2 is already processed.
	unprocessed := sm.UnprocessedComments(botID)
	if len(unprocessed) != 0 {
		t.Fatalf("unprocessed comments: got = %d, want = %d", len(unprocessed), 0)
	}

	// Now a new comment arrives.
	issue.Comments.Nodes = append(issue.Comments.Nodes, Comment{
		ID: "c3", Body: "another move", User: User{ID: "player-1"}, CreatedAt: time.Now(),
	})

	// Should return the new comment.
	unprocessed = sm.UnprocessedComments(botID)
	if len(unprocessed) != 2 {
		t.Fatalf("unprocessed comments: got = %d, want = %d", len(unprocessed), 2)
	}
	if unprocessed[1].ID != "c3" {
		t.Errorf("unprocessed[1].ID: got = %q, want = %q", unprocessed[1].ID, "c3")
	}
}

func TestStateManager_SaveMarksProcessed(t *testing.T) {
	botID := "bot-1"

	srv := newStateTestServer(t, nil)
	defer srv.Close()

	client := NewClientWithAPIKey("test-token").
		WithHTTPClient(srv.Client()).
		WithEndpoint(srv.URL)
	client.statePrefix = "test"

	issue := &Issue{ID: "issue-1"}
	issue.Comments.Nodes = []Comment{
		{ID: "c1", Body: "bot response", User: User{ID: botID}, CreatedAt: time.Now().Add(-2 * time.Minute)},
		{ID: "c2", Body: "player move", User: User{ID: "player-1"}, CreatedAt: time.Now().Add(-1 * time.Minute)},
	}

	sm := client.NewStateManager(issue)

	// Get unprocessed comments — sets pendingComments.
	unprocessed := sm.UnprocessedComments(botID)
	if len(unprocessed) != 1 {
		t.Fatalf("unprocessed comments: got = %d, want = %d", len(unprocessed), 1)
	}

	// Save should mark them as processed.
	state := testBotState{Location: "Bridge", Health: 100}
	if err := sm.Save(t.Context(), &state); err != nil {
		t.Fatalf("Save failed: %v", err)
	}

	if sm.lastProcessedCommentID != "c2" {
		t.Errorf("lastProcessedCommentID: got = %q, want = %q", sm.lastProcessedCommentID, "c2")
	}
	if sm.pendingComments != nil {
		t.Error("pendingComments should be nil after Save")
	}
}

func TestStateManager_UpsertBotComment_TracksID(t *testing.T) {
	srv := newStateTestServer(t, nil)
	defer srv.Close()

	client := NewClientWithAPIKey("test-token").
		WithHTTPClient(srv.Client()).
		WithEndpoint(srv.URL)

	issue := &Issue{ID: "issue-1"}
	sm := client.NewStateManager(issue)

	// First call should create a new comment.
	if err := sm.UpsertBotComment(t.Context(), "hello"); err != nil {
		t.Fatalf("UpsertBotComment failed: %v", err)
	}
	if sm.commentID != "new-comment-1" {
		t.Errorf("commentID: got = %q, want = %q", sm.commentID, "new-comment-1")
	}

	// Second call should update (commentID is now set).
	if err := sm.UpsertBotComment(t.Context(), "updated"); err != nil {
		t.Fatalf("UpsertBotComment update failed: %v", err)
	}
	// ID should remain the same.
	if sm.commentID != "new-comment-1" {
		t.Errorf("commentID: got = %q, want = %q", sm.commentID, "new-comment-1")
	}
}

func TestStateManager_SaveInjectsMetadata(t *testing.T) {
	// Capture what gets uploaded.
	var uploadedData []byte

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			uploadedData, _ = json.Marshal(json.RawMessage(readBody(r)))
			w.WriteHeader(http.StatusOK)
			return
		}

		var req struct {
			Query string `json:"query"`
		}
		json.NewDecoder(r.Body).Decode(&req)

		var resp any
		switch {
		case strings.Contains(req.Query, "fileUpload"):
			resp = map[string]any{
				"fileUpload": map[string]any{
					"uploadFile": map[string]any{
						"uploadUrl": "http://" + r.Host + "/upload",
						"assetUrl":  "https://uploads.linear.app/test/asset",
						"headers":   []any{},
					},
				},
			}
		case strings.Contains(req.Query, "attachmentCreate"):
			resp = map[string]any{
				"attachmentCreate": map[string]any{"success": true},
			}
		default:
			resp = map[string]any{}
		}

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"data": resp})
	}))
	defer srv.Close()

	client := NewClientWithAPIKey("test-token").
		WithHTTPClient(srv.Client()).
		WithEndpoint(srv.URL)
	client.statePrefix = "test"

	issue := &Issue{ID: "issue-1"}
	sm := client.NewStateManager(issue)
	sm.commentID = "comment-42"
	sm.lastProcessedCommentID = "lpc-99"

	state := testBotState{Location: "Bridge", Health: 100}
	if err := sm.Save(t.Context(), &state); err != nil {
		t.Fatalf("Save failed: %v", err)
	}

	// Parse what was uploaded and verify metadata was injected.
	var uploaded map[string]json.RawMessage
	if err := json.Unmarshal(uploadedData, &uploaded); err != nil {
		t.Fatalf("failed to parse uploaded data: %v", err)
	}

	var commentID string
	if err := json.Unmarshal(uploaded[metaKeyCommentID], &commentID); err != nil {
		t.Fatalf("missing _commentId in uploaded data: %v", err)
	}
	if commentID != "comment-42" {
		t.Errorf("_commentId: got = %q, want = %q", commentID, "comment-42")
	}

	var lastProcessed string
	if err := json.Unmarshal(uploaded[metaKeyLastProcessedCommentID], &lastProcessed); err != nil {
		t.Fatalf("missing _lastProcessedCommentId in uploaded data: %v", err)
	}
	if lastProcessed != "lpc-99" {
		t.Errorf("_lastProcessedCommentId: got = %q, want = %q", lastProcessed, "lpc-99")
	}

	// Bot data should also be present.
	var location string
	if err := json.Unmarshal(uploaded["location"], &location); err != nil {
		t.Fatalf("missing location in uploaded data: %v", err)
	}
	if location != "Bridge" {
		t.Errorf("location: got = %q, want = %q", location, "Bridge")
	}
}

// newOrderingServer records GraphQL operations in order. When failUpload is
// set, the presigned PUT fails. When createFails is set, attachmentCreate
// answers success=false.
func newOrderingServer(t *testing.T, failUpload, createFails bool) (*httptest.Server, func() []string, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var ops, deleted []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			mu.Lock()
			ops = append(ops, "put")
			mu.Unlock()
			if failUpload {
				http.Error(w, "boom", http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusOK)
			return
		}
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)

		var resp any
		mu.Lock()
		switch {
		case strings.Contains(req.Query, "fileUpload"):
			resp = map[string]any{"fileUpload": map[string]any{"uploadFile": map[string]any{
				"uploadUrl": "http://" + r.Host + "/upload",
				"assetUrl":  "https://uploads.linear.app/test/asset",
				"headers":   []any{},
			}}}
		case strings.Contains(req.Query, "attachmentDelete"):
			ops = append(ops, "delete")
			id, _ := req.Variables["id"].(string)
			deleted = append(deleted, id)
			resp = map[string]any{"attachmentDelete": map[string]any{"success": true}}
		case strings.Contains(req.Query, "attachmentCreate"):
			ops = append(ops, "create")
			resp = map[string]any{"attachmentCreate": map[string]any{"success": !createFails}}
		default:
			resp = map[string]any{}
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": resp})
	}))
	t.Cleanup(srv.Close)
	return srv,
		func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), ops...) },
		func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), deleted...) }
}

func TestStateManager_SaveUploadsBeforeDeleting(t *testing.T) {
	srv, ops, deleted := newOrderingServer(t, false, false)

	client := NewClientWithAPIKey("test-token").
		WithHTTPClient(srv.Client()).
		WithEndpoint(srv.URL)
	client.statePrefix = "test"

	issue := &Issue{ID: "issue-1"}
	issue.Attachments.Nodes = []Attachment{
		{ID: "att-1", Title: "test_state"},
		{ID: "att-other", Title: "other"},
		{ID: "att-2", Title: "test_state"},
	}

	sm := client.NewStateManager(issue)
	if err := sm.Save(t.Context(), &testBotState{Location: "Bridge", Health: 1}); err != nil {
		t.Fatalf("Save failed: %v", err)
	}

	want := []string{"put", "create", "delete", "delete"}
	if got := ops(); !slices.Equal(got, want) {
		t.Errorf("ops: got = %v, want = %v", got, want)
	}
	if got, want := deleted(), []string{"att-1", "att-2"}; !slices.Equal(got, want) {
		t.Errorf("deleted: got = %v, want = %v", got, want)
	}
}

func TestStateManager_SaveCreateSuccessFalseDeletesNothing(t *testing.T) {
	srv, _, deleted := newOrderingServer(t, false, true)

	client := NewClientWithAPIKey("test-token").
		WithHTTPClient(srv.Client()).
		WithEndpoint(srv.URL)
	client.statePrefix = "test"

	issue := &Issue{ID: "issue-1"}
	issue.Attachments.Nodes = []Attachment{{ID: "att-1", Title: "test_state"}}

	sm := client.NewStateManager(issue)
	if err := sm.Save(t.Context(), &testBotState{Location: "Bridge", Health: 1}); err == nil {
		t.Fatal("Save succeeded, want error")
	}
	if got := deleted(); len(got) != 0 {
		t.Errorf("deleted: got = %v, want = none", got)
	}
}

func TestStateManager_SaveFailedUploadDeletesNothing(t *testing.T) {
	srv, ops, deleted := newOrderingServer(t, true, false)

	client := NewClientWithAPIKey("test-token").
		WithHTTPClient(srv.Client()).
		WithEndpoint(srv.URL)
	client.statePrefix = "test"

	issue := &Issue{ID: "issue-1"}
	issue.Attachments.Nodes = []Attachment{{ID: "att-1", Title: "test_state"}}

	sm := client.NewStateManager(issue)
	err := sm.Save(t.Context(), &testBotState{Location: "Bridge", Health: 1})
	if err == nil {
		t.Fatal("Save succeeded, want upload error")
	}
	if !strings.Contains(err.Error(), "uploading state attachment") {
		t.Errorf("error: got = %v, want = upload error", err)
	}
	if got := deleted(); len(got) != 0 {
		t.Errorf("deleted: got = %v, want = none", got)
	}
	if got := ops(); slices.Contains(got, "delete") {
		t.Errorf("ops: got = %v, want = no delete", got)
	}
}

func readBody(r *http.Request) []byte {
	defer r.Body.Close()
	data, _ := json.Marshal(json.RawMessage(mustReadAll(r.Body)))
	return data
}

func mustReadAll(r interface{ Read([]byte) (int, error) }) []byte {
	var buf []byte
	tmp := make([]byte, 1024)
	for {
		n, err := r.Read(tmp)
		buf = append(buf, tmp[:n]...)
		if err != nil {
			break
		}
	}
	return buf
}
