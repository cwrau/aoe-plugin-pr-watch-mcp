package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cwrau/aoe-plugin-pr-watch-mcp/internal/aoeclient"
	"github.com/cwrau/aoe-plugin-pr-watch-mcp/internal/registry"
)

type staticLister []aoeclient.Summary

func (l staticLister) ListSessions(context.Context) ([]aoeclient.Summary, error) { return l, nil }

type uiCall struct{ Method, Slot, SessionID string }

func uiCalls(t *testing.T, buf *bytes.Buffer) []uiCall {
	t.Helper()
	var out []uiCall
	for line := range strings.SplitSeq(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var msg struct {
			Method string `json:"method"`
			Params struct {
				Slot      string `json:"slot"`
				SessionID string `json:"session_id"`
			} `json:"params"`
		}
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			t.Fatalf("decode outbound line: %v (%q)", err, line)
		}
		out = append(out, uiCall{msg.Method, msg.Params.Slot, msg.Params.SessionID})
	}
	return out
}

func TestPushUIStateLeavesNothingForSessionsAoeNoLongerHas(t *testing.T) {
	store, err := registry.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	now := time.Now()
	for i, sid := range []string{"live", "archived", "trashed", "deleted"} {
		if err := store.Add(t.Context(), registry.Registration{
			PRURL: "https://github.com/o/r/pull/" + string(rune('1'+i)), SessionID: sid, Provider: "github", NextDueAt: now, CreatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
	}
	aoe := aoeclient.New(staticLister{
		{ID: "live"}, {ID: "archived", Archived: true}, {ID: "trashed", Trashed: true},
	})
	if err := aoe.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	pushUIState(t.Context(), store, aoe, newHostRPC(&buf), slog.New(slog.NewTextHandler(io.Discard, nil)))

	sets := map[string]int{}
	for _, c := range uiCalls(t, &buf) {
		if c.Method == "ui.state.set" && c.SessionID != "" {
			sets[c.SessionID]++
		}
	}
	for sid, want := range map[string]bool{"live": true, "archived": true, "trashed": false, "deleted": false} {
		if got := sets[sid] > 0; got != want {
			t.Errorf("%s: pushed %d entries, want some = %v", sid, sets[sid], want)
		}
	}
	removed := map[string]map[string]bool{}
	for _, c := range uiCalls(t, &buf) {
		if c.Method == "ui.state.remove" {
			if removed[c.SessionID] == nil {
				removed[c.SessionID] = map[string]bool{}
			}
			removed[c.SessionID][c.Slot] = true
		}
	}
	for _, sid := range []string{"trashed", "deleted"} {
		if len(removed[sid]) != 3 {
			t.Errorf("%s: removed slots %v, want its badge, pane and row column cleared", sid, removed[sid])
		}
	}
}

func TestPushUIStateKeepsEverythingUntilAoesSessionsAreKnown(t *testing.T) {
	store, err := registry.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	now := time.Now()
	if err := store.Add(t.Context(), registry.Registration{
		PRURL: "https://github.com/o/r/pull/1", SessionID: "sess1", Provider: "github", NextDueAt: now, CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	pushUIState(t.Context(), store, aoeclient.New(nil), newHostRPC(&buf), slog.New(slog.NewTextHandler(io.Discard, nil)))
	for _, c := range uiCalls(t, &buf) {
		if c.Method == "ui.state.set" && c.SessionID == "sess1" {
			return
		}
	}
	t.Error("a worker that has not listed AoE's sessions yet pushed nothing for a registered session")
}

func TestHostRPCLogsEachDistinctRejectionOnce(t *testing.T) {
	var logs bytes.Buffer
	h := newHostRPC(io.Discard)
	h.log = slog.New(slog.NewTextHandler(&logs, nil))

	for range 5 {
		h.handleInboundLine([]byte(`{"jsonrpc":"2.0","id":1000001,"error":{"code":-32000,"message":"ui quota exceeded","data":{"kind":"quota_exceeded"}}}`))
	}
	h.handleInboundLine([]byte(`{"jsonrpc":"2.0","id":1000002,"error":{"code":-32602,"message":"payload too large"}}`))
	h.handleInboundLine([]byte(`{"jsonrpc":"2.0","id":1000003,"result":{}}`))

	if n := strings.Count(logs.String(), "ui quota exceeded"); n != 1 {
		t.Errorf("quota rejection logged %d times, want once:\n%s", n, logs.String())
	}
	if !strings.Contains(logs.String(), "payload too large") || !strings.Contains(logs.String(), "quota_exceeded") {
		t.Errorf("log = %q, want the other rejection and the error kind too", logs.String())
	}
	if strings.Count(logs.String(), "\n") != 2 {
		t.Errorf("log = %q, want a successful reply left out", logs.String())
	}
}
