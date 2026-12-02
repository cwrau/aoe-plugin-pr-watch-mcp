package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cwrau/aoe-plugin-pr-watch-mcp/internal/registry"
)

func TestHostRPCSendWritesOneJSONLine(t *testing.T) {
	var buf bytes.Buffer
	h := newHostRPC(&buf)

	if err := h.send("ui.state.set", map[string]any{"slot": "home-pane"}); err != nil {
		t.Fatalf("send() error = %v", err)
	}

	line := strings.TrimSuffix(buf.String(), "\n")
	if strings.Contains(line, "\n") {
		t.Fatalf("send() wrote more than one line: %q", buf.String())
	}

	var msg map[string]any
	if err := json.Unmarshal([]byte(line), &msg); err != nil {
		t.Fatalf("written line is not valid JSON: %v (%q)", err, line)
	}
	if msg["jsonrpc"] != "2.0" {
		t.Errorf("jsonrpc = %v, want %q", msg["jsonrpc"], "2.0")
	}
	if msg["method"] != "ui.state.set" {
		t.Errorf("method = %v, want %q", msg["method"], "ui.state.set")
	}
	if msg["id"] == nil {
		t.Error("id is missing, want a request id present")
	}
	params, ok := msg["params"].(map[string]any)
	if !ok {
		t.Fatalf("params = %T, want an object", msg["params"])
	}
	if params["slot"] != "home-pane" {
		t.Errorf("params.slot = %v, want %q", params["slot"], "home-pane")
	}
}

func TestHostRPCSendUsesDistinctIDsPerCall(t *testing.T) {
	var buf bytes.Buffer
	h := newHostRPC(&buf)

	if err := h.send("a", nil); err != nil {
		t.Fatalf("send() error = %v", err)
	}
	if err := h.send("b", nil); err != nil {
		t.Fatalf("send() error = %v", err)
	}

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("wrote %d lines, want 2", len(lines))
	}
	var first, second map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
		t.Fatalf("decode line 1: %v", err)
	}
	if err := json.Unmarshal([]byte(lines[1]), &second); err != nil {
		t.Fatalf("decode line 2: %v", err)
	}
	if first["id"] == second["id"] {
		t.Errorf("both calls got id %v, want distinct ids", first["id"])
	}
}

func TestHostRPCSendIsConcurrencySafe(t *testing.T) {
	var buf bytes.Buffer
	h := newHostRPC(&buf)

	const n = 50
	var wg sync.WaitGroup
	for range n {
		wg.Go(func() {
			if err := h.send("concurrent", map[string]any{"x": 1}); err != nil {
				t.Errorf("send() error = %v", err)
			}
		})
	}
	wg.Wait()

	scanner := bufio.NewScanner(&buf)
	count := 0
	for scanner.Scan() {
		var msg map[string]any
		if err := json.Unmarshal(scanner.Bytes(), &msg); err != nil {
			t.Fatalf("concurrent sends produced an interleaved/invalid line: %v (%q)", err, scanner.Text())
		}
		count++
	}
	if count != n {
		t.Errorf("decoded %d complete lines, want %d", count, n)
	}
}

func TestHostRPCSetRowBadgeSendsCorrectSlotIDAndSession(t *testing.T) {
	var buf bytes.Buffer
	h := newHostRPC(&buf)

	payload := rowBadgePayload{Items: []badgeChip{{Icon: "eye", Tone: "success", Tooltip: "hi", Href: "https://example.com"}}}
	if err := h.setRowBadge("sess1", payload); err != nil {
		t.Fatalf("setRowBadge() error = %v", err)
	}

	var msg map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &msg); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if msg["method"] != "ui.state.set" {
		t.Errorf("method = %v, want %q", msg["method"], "ui.state.set")
	}
	params := msg["params"].(map[string]any)
	if params["slot"] != rowBadgeSlot {
		t.Errorf("slot = %v, want %q", params["slot"], rowBadgeSlot)
	}
	if params["id"] != rowBadgeID {
		t.Errorf("id = %v, want %q", params["id"], rowBadgeID)
	}
	if params["session_id"] != "sess1" {
		t.Errorf("session_id = %v, want %q", params["session_id"], "sess1")
	}
	pushedPayload, ok := params["payload"].(map[string]any)
	if !ok {
		t.Fatalf("payload = %T, want an object", params["payload"])
	}
	items, ok := pushedPayload["items"].([]any)
	if !ok || len(items) != 1 {
		t.Fatalf("payload.items = %v, want a 1-element array", pushedPayload["items"])
	}
}

func TestHostRPCRemoveRowBadgeSendsCorrectSlotIDAndSession(t *testing.T) {
	var buf bytes.Buffer
	h := newHostRPC(&buf)

	if err := h.removeRowBadge("sess1"); err != nil {
		t.Fatalf("removeRowBadge() error = %v", err)
	}

	var msg map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &msg); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if msg["method"] != "ui.state.remove" {
		t.Errorf("method = %v, want %q", msg["method"], "ui.state.remove")
	}
	params := msg["params"].(map[string]any)
	if params["slot"] != rowBadgeSlot {
		t.Errorf("slot = %v, want %q", params["slot"], rowBadgeSlot)
	}
	if params["id"] != rowBadgeID {
		t.Errorf("id = %v, want %q", params["id"], rowBadgeID)
	}
	if params["session_id"] != "sess1" {
		t.Errorf("session_id = %v, want %q", params["session_id"], "sess1")
	}
	if _, hasPayload := params["payload"]; hasPayload {
		t.Error("ui.state.remove params carry a payload key, want none")
	}
}

func TestHostRPCHandleInboundLineRepliesMethodNotFoundForRequest(t *testing.T) {
	var buf bytes.Buffer
	h := newHostRPC(&buf)

	h.handleInboundLine([]byte(`{"jsonrpc":"2.0","id":42,"method":"some.unknown.method","params":{}}`))

	var msg map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &msg); err != nil {
		t.Fatalf("decode auto-reply: %v (%q)", err, buf.String())
	}
	if msg["id"] != float64(42) {
		t.Errorf("auto-reply id = %v, want 42", msg["id"])
	}
	errObj, ok := msg["error"].(map[string]any)
	if !ok {
		t.Fatalf("auto-reply error = %T, want an object", msg["error"])
	}
	if errObj["code"] != float64(-32601) {
		t.Errorf("auto-reply error.code = %v, want -32601 (method not found)", errObj["code"])
	}
}

func TestHostRPCHandleInboundLineIgnoresMalformedOrNotification(t *testing.T) {
	var buf bytes.Buffer
	h := newHostRPC(&buf)

	h.handleInboundLine([]byte("not json at all"))
	h.handleInboundLine([]byte(`{"jsonrpc":"2.0","method":"plugin.settings.changed","params":{}}`))
	h.handleInboundLine([]byte(`{"jsonrpc":"2.0","id":999,"result":{}}`)) // reply to nothing we're waiting on

	if buf.Len() != 0 {
		t.Errorf("handleInboundLine() wrote %q for malformed/notification/stray-reply input, want nothing", buf.String())
	}
}

func sessionStatusLine(sessionID, from, to string) []byte {
	return []byte(`{"jsonrpc":"2.0","method":"session.status.changed","params":{"session_id":"` + sessionID + `","title":"t","from":"` + from + `","to":"` + to + `","at":"2026-10-03T14:00:00Z"}}`)
}

// TestHostRPCSessionStatusChangedIdleNotifies: AoE pushes every status
// transition as an id-less notification; only a transition *to* Idle ("the
// agent stopped working") is worth a discovery pass, and a notification is
// never replied to.
func TestHostRPCSessionStatusChangedIdleNotifies(t *testing.T) {
	var buf bytes.Buffer
	h := newHostRPC(&buf)
	var idle []string
	h.onSessionIdle = func(sessionID string) { idle = append(idle, sessionID) }

	h.handleInboundLine(sessionStatusLine("abc", "Running", "Idle"))
	h.handleInboundLine(sessionStatusLine("def", "Idle", "Running"))
	h.handleInboundLine(sessionStatusLine("ghi", "Running", "Waiting"))
	h.handleInboundLine(sessionStatusLine("jkl", "Running", "Idle"))

	if len(idle) != 2 || idle[0] != "abc" || idle[1] != "jkl" {
		t.Errorf("onSessionIdle calls = %v, want [abc jkl] (only transitions to Idle)", idle)
	}
	if buf.Len() != 0 {
		t.Errorf("handleInboundLine() wrote %q for a notification, want nothing", buf.String())
	}
}

func TestHostRPCSessionStatusChangedWithoutHandlerIsIgnored(t *testing.T) {
	h := newHostRPC(&bytes.Buffer{})
	h.handleInboundLine(sessionStatusLine("abc", "Running", "Idle")) // must not panic
}

func sessionLifecycleLine(kind, sessionID, summary string) []byte {
	s := `{"jsonrpc":"2.0","method":"session.lifecycle.changed","params":{"session_id":"` + sessionID + `","kind":"` + kind + `","at":"2026-10-05T10:00:00Z"`
	if summary != "" {
		s += `,"summary":` + summary
	}
	return []byte(s + `}}`)
}

// TestHostRPCSessionLifecycleChangedDelivers: every lifecycle kind reaches
// the handler with its summary (absent for "deleted"), and a notification
// is never replied to.
func TestHostRPCSessionLifecycleChangedDelivers(t *testing.T) {
	var buf bytes.Buffer
	h := newHostRPC(&buf)
	type got struct{ kind, id, summary string }
	var calls []got
	h.onSessionLifecycle = func(kind, sessionID string, summary json.RawMessage) {
		calls = append(calls, got{kind, sessionID, string(summary)})
	}

	h.handleInboundLine(sessionLifecycleLine("created", "abc", `{"id":"abc","title":"T"}`))
	h.handleInboundLine(sessionLifecycleLine("deleted", "abc", ""))

	want := []got{{"created", "abc", `{"id":"abc","title":"T"}`}, {"deleted", "abc", ""}}
	if len(calls) != 2 || calls[0] != want[0] || calls[1] != want[1] {
		t.Errorf("onSessionLifecycle calls = %+v, want %+v", calls, want)
	}
	if buf.Len() != 0 {
		t.Errorf("handleInboundLine() wrote %q for a notification, want nothing", buf.String())
	}
}

func TestHostRPCSessionLifecycleMalformedIsIgnored(t *testing.T) {
	h := newHostRPC(&bytes.Buffer{})
	called := false
	h.onSessionLifecycle = func(string, string, json.RawMessage) { called = true }

	h.handleInboundLine([]byte(`{"jsonrpc":"2.0","method":"session.lifecycle.changed","params":"nope"}`))
	h.handleInboundLine([]byte(`{"jsonrpc":"2.0","method":"session.lifecycle.changed","params":{"kind":"created"}}`)) // no session_id
	if called {
		t.Error("onSessionLifecycle called for a malformed notification, want it ignored")
	}
}

func TestHostRPCCallErrorCarriesTheStableKind(t *testing.T) {
	h := newReplyingHost(`{}`)
	h.replyErr = true
	h.errData = `{"kind":"session_archived"}`

	_, err := h.rpc.call(t.Context(), "sessions.message.send", map[string]any{"session_id": "s", "message": "m"})
	if err == nil {
		t.Fatal("call() error = nil, want the host's error")
	}
	if !strings.Contains(err.Error(), "session_archived") || !strings.Contains(err.Error(), "boom") {
		t.Errorf("call() error = %q, want it to carry both the message and data.kind", err)
	}
}

func TestHostRPCCallExportedWrapperMatchesCall(t *testing.T) {
	h := newReplyingHost(`{"ok":true}`)
	got, err := h.rpc.Call(t.Context(), "any.method", nil)
	if err != nil || string(got) != `{"ok":true}` {
		t.Errorf("Call() = %s, %v, want the reply result", got, err)
	}
}

func TestHostRPCListSessionsParsesTheHostReply(t *testing.T) {
	h := newReplyingHost(`{"sessions":[{"id":"a","title":"One","archived":true},{"id":"b","trashed":true}]}`)

	got, err := h.rpc.ListSessions(t.Context())
	if err != nil {
		t.Fatalf("ListSessions() error = %v", err)
	}
	if len(got) != 2 || got[0].ID != "a" || !got[0].Archived || !got[1].Trashed {
		t.Errorf("ListSessions() = %+v", got)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.seen) != 1 || h.seen[0] != "sessions.list" {
		t.Errorf("methods called = %v, want exactly [sessions.list]", h.seen)
	}
	// No "exclude": the directory needs archived and trashed sessions too,
	// to tell them apart from deleted ones.
	if strings.Contains(h.params[0], "exclude") {
		t.Errorf("params = %s, want no exclude filter", h.params[0])
	}
}

func TestHostRPCListSessionsPropagatesErrors(t *testing.T) {
	h := newReplyingHost(`{}`)
	h.replyErr = true
	if _, err := h.rpc.ListSessions(t.Context()); err == nil {
		t.Error("ListSessions() error = nil on an RPC error, want it propagated")
	}
}

func paneRenderLine(id int, sessionID string) []byte {
	return fmt.Appendf(nil, `{"jsonrpc":"2.0","id":%d,"method":"ui.pane.render","params":{"id":"pr_pane","session_id":%q}}`, id, sessionID)
}

// TestSessionPaneRendererBuildsTheSessionsPane: the lazy pane's content is
// that session's registrations, rendered from the registry on request.
func TestSessionPaneRendererBuildsTheSessionsPane(t *testing.T) {
	store, err := registry.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("registry.Open() error = %v", err)
	}
	defer func() { _ = store.Close() }()
	now := time.Now()
	for _, r := range []registry.Registration{
		{PRURL: "https://github.com/o/r/pull/1", SessionID: "sess1", Provider: "github", Title: "mine", NextDueAt: now, CreatedAt: now},
		{PRURL: "https://github.com/o/r/pull/2", SessionID: "sess2", Provider: "github", Title: "theirs", NextDueAt: now, CreatedAt: now},
	} {
		if err := store.Add(t.Context(), r); err != nil {
			t.Fatalf("Add() error = %v", err)
		}
	}
	render := sessionPaneRenderer(store)

	got, err := render(sessionPaneID, "sess1")
	if err != nil {
		t.Fatalf("render() error = %v", err)
	}
	raw, _ := json.Marshal(got)
	if !strings.Contains(string(raw), "mine") || strings.Contains(string(raw), "theirs") {
		t.Errorf("pane = %s, want only sess1's PR", raw)
	}

	if _, err := render("other_pane", "sess1"); err == nil {
		t.Error("render(other_pane) error = nil, want an unknown pane error")
	}

	empty, err := render(sessionPaneID, "nothing-watched")
	if err != nil {
		t.Fatalf("render(session without watches) error = %v", err)
	}
	raw, _ = json.Marshal(empty)
	if !strings.Contains(string(raw), `"blocks"`) {
		t.Errorf("pane = %s, want a pane with a blocks array even with nothing watched", raw)
	}
}

// TestHostRPCPaneRenderRepliesWithTheRenderedPane: the host asks for a lazy
// pane's content with a request and waits for the result.
func TestHostRPCPaneRenderRepliesWithTheRenderedPane(t *testing.T) {
	var buf bytes.Buffer
	h := newHostRPC(&buf)
	var gotID, gotSession string
	h.onPaneRender = func(id, sessionID string) (any, error) {
		gotID, gotSession = id, sessionID
		return panePayload{Title: "PR Watch", Blocks: []any{dividerBlock{Kind: "divider"}}}, nil
	}

	h.handleInboundLine(paneRenderLine(7, "sess-1"))
	h.renders.Wait()

	if gotID != "pr_pane" || gotSession != "sess-1" {
		t.Errorf("handler got (%q, %q), want (pr_pane, sess-1)", gotID, gotSession)
	}
	var msg struct {
		ID     int            `json:"id"`
		Result map[string]any `json:"result"`
		Error  any            `json:"error"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &msg); err != nil {
		t.Fatalf("decode reply: %v (%q)", err, buf.String())
	}
	if msg.ID != 7 || msg.Error != nil || msg.Result["title"] != "PR Watch" {
		t.Errorf("reply = %+v, want id 7 with the pane as result", msg)
	}
}

func TestHostRPCPaneRenderFailureRepliesWithAnError(t *testing.T) {
	var buf bytes.Buffer
	h := newHostRPC(&buf)
	h.onPaneRender = func(string, string) (any, error) { return nil, errors.New("registry down") }

	h.handleInboundLine(paneRenderLine(8, "sess-1"))
	h.renders.Wait()

	var msg struct {
		ID    int `json:"id"`
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &msg); err != nil {
		t.Fatalf("decode reply: %v (%q)", err, buf.String())
	}
	if msg.ID != 8 || !strings.Contains(msg.Error.Message, "registry down") {
		t.Errorf("reply = %+v, want an error naming the failure", msg)
	}
}

func TestHostRPCPaneRenderWithoutAHandlerIsMethodNotFound(t *testing.T) {
	var buf bytes.Buffer
	h := newHostRPC(&buf)

	h.handleInboundLine(paneRenderLine(9, "sess-1"))

	if !strings.Contains(buf.String(), "-32601") {
		t.Errorf("reply = %q, want method-not-found", buf.String())
	}
}

func TestHostRPCAnswersRequestsWithTheHostsStringIDs(t *testing.T) {
	for name, tc := range map[string]struct {
		handler func(string, string) (any, error)
		method  string
		check   func(t *testing.T, msg map[string]any)
	}{
		"pane rendered": {
			handler: func(string, string) (any, error) { return panePayload{Title: "PR Watch"}, nil },
			method:  paneRenderMethod,
			check: func(t *testing.T, msg map[string]any) {
				if result, _ := msg["result"].(map[string]any); result["title"] != "PR Watch" {
					t.Errorf("reply = %v, want the pane as result", msg)
				}
			},
		},
		"pane failed": {
			handler: func(string, string) (any, error) { return nil, errors.New("registry down") },
			method:  paneRenderMethod,
			check: func(t *testing.T, msg map[string]any) {
				if e, _ := msg["error"].(map[string]any); !strings.Contains(fmt.Sprint(e["message"]), "registry down") {
					t.Errorf("reply = %v, want the failure named", msg)
				}
			},
		},
		"unknown method": {
			method: "no.such.method",
			check: func(t *testing.T, msg map[string]any) {
				if e, _ := msg["error"].(map[string]any); e["code"] != float64(-32601) {
					t.Errorf("reply = %v, want method-not-found", msg)
				}
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			h := newHostRPC(&buf)
			h.onPaneRender = tc.handler
			h.handleInboundLine(fmt.Appendf(nil, `{"jsonrpc":"2.0","id":"h-12","method":%q,"params":{"id":"pr_pane","session_id":"sess-1"}}`, tc.method))
			h.renders.Wait()

			var msg map[string]any
			if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &msg); err != nil {
				t.Fatalf("decode reply: %v (%q)", err, buf.String())
			}
			if msg["id"] != "h-12" {
				t.Errorf("reply id = %#v, want the host's string id echoed", msg["id"])
			}
			tc.check(t, msg)
		})
	}
}

func TestHostRPCStillMatchesRepliesToItsOwnNumericIDs(t *testing.T) {
	h := newReplyingHost(`{"sessions":[]}`)
	if _, err := h.rpc.ListSessions(t.Context()); err != nil {
		t.Errorf("ListSessions() error = %v", err)
	}
}

// TestHostRPCPushSessionPaneSendsOnlyAStub: a lazy pane's pushed state is a
// stub, the content rides on ui.pane.render instead of every ui-state poll.
func TestHostRPCPushSessionPaneSendsOnlyAStub(t *testing.T) {
	var buf bytes.Buffer
	h := newHostRPC(&buf)

	if err := h.pushSessionPane("sess-1"); err != nil {
		t.Fatalf("pushSessionPane() error = %v", err)
	}

	var msg struct {
		Params struct {
			Slot      string         `json:"slot"`
			ID        string         `json:"id"`
			SessionID string         `json:"session_id"`
			Payload   map[string]any `json:"payload"`
		} `json:"params"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &msg); err != nil {
		t.Fatalf("decode: %v", err)
	}
	p := msg.Params
	if p.Slot != "pane" || p.ID != "pr_pane" || p.SessionID != "sess-1" {
		t.Errorf("params = %+v, want pane/pr_pane for sess-1", p)
	}
	if _, has := p.Payload["blocks"]; has {
		t.Errorf("payload = %v, want a stub without blocks", p.Payload)
	}
	if p.Payload["title"] != "PR Watch" {
		t.Errorf("payload title = %v, want PR Watch", p.Payload["title"])
	}
}
