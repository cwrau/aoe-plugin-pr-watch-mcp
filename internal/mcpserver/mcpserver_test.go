package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/cwrau/aoe-plugin-pr-watch-mcp/internal/aoeclient"
	"github.com/cwrau/aoe-plugin-pr-watch-mcp/internal/provider"
	"github.com/cwrau/aoe-plugin-pr-watch-mcp/internal/registry"
)

// fakeGitHubReviewClient drives dismiss_review's cascade in tests without a
// real GitHub round trip. Zero value reports every review not-found — fine
// for every test that doesn't call dismiss_review at all.
type fakeGitHubReviewClient struct {
	review         provider.ReviewLookup
	found          bool
	dismissErr     error // nil = DismissReview succeeds
	requestErr     error // nil = RequestReviewer succeeds
	dismissCalls   int
	requestCalls   int
	requestedLogin string
}

func (f *fakeGitHubReviewClient) FindReview(ctx context.Context, owner, repo string, number int, reviewURL string) (provider.ReviewLookup, bool, error) {
	return f.review, f.found, nil
}

func (f *fakeGitHubReviewClient) DismissReview(ctx context.Context, reviewID string) error {
	f.dismissCalls++
	return f.dismissErr
}

func (f *fakeGitHubReviewClient) RequestReviewer(ctx context.Context, pullRequestID, login string) error {
	f.requestCalls++
	f.requestedLogin = login
	return f.requestErr
}

// fakeSessionValidator drives register's session_id validation in tests
// without shelling out to the real `aoe` CLI. Zero value classifies every
// id as SessionLive — fine for every test that doesn't care about
// validation, since almost none of them use a real AoE session id.
type fakeSessionValidator struct {
	classes      map[string]aoeclient.SessionClass
	refreshErr   error
	refreshCalls int
}

func (f *fakeSessionValidator) Refresh(ctx context.Context) error {
	f.refreshCalls++
	return f.refreshErr
}

func (f *fakeSessionValidator) Classify(id string) aoeclient.SessionClass {
	if f.classes == nil {
		return aoeclient.SessionLive
	}
	if cls, ok := f.classes[id]; ok {
		return cls
	}
	return aoeclient.SessionGone
}

// fakeUIPusher counts Push calls so tests can assert a mutation triggered
// (or didn't trigger) an immediate dashboard refresh, without a real
// hostRPC/stdio round trip.
type fakeUIPusher struct {
	calls int
}

func (f *fakeUIPusher) Push() {
	f.calls++
}

func openTestStore(t *testing.T) *registry.Store {
	t.Helper()
	s, err := registry.Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatalf("registry.Open() error = %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// callTool drives NewHandler's http.Handler through a real MCP client
// (in-process, over an httptest server) so the test exercises the actual
// wire protocol rather than calling Go functions directly.
func callTool(t *testing.T, srv *httptest.Server, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	ctx := context.Background()
	transport := &mcp.StreamableClientTransport{Endpoint: srv.URL}
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.0.1"}, nil)
	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		t.Fatalf("client.Connect() error = %v", err)
	}
	defer func() { _ = session.Close() }()

	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("CallTool(%s) error = %v", name, err)
	}
	if result.IsError {
		t.Fatalf("CallTool(%s) returned an error result: %+v", name, result.Content)
	}
	return result
}

// callToolExpectError is callTool's counterpart for cases that must be
// rejected by the tool handler (e.g. a malformed pr_url): it asserts the
// call reaches the server and comes back as a tool error, rather than
// treating IsError as a test failure.
func callToolExpectError(t *testing.T, srv *httptest.Server, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	ctx := context.Background()
	transport := &mcp.StreamableClientTransport{Endpoint: srv.URL}
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.0.1"}, nil)
	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		t.Fatalf("client.Connect() error = %v", err)
	}
	defer func() { _ = session.Close() }()

	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("CallTool(%s) error = %v", name, err)
	}
	if !result.IsError {
		t.Fatalf("CallTool(%s) = %+v, want an error result", name, result)
	}
	return result
}

func TestRegisterThenListThenUnregister(t *testing.T) {
	store := openTestStore(t)
	srv := httptest.NewServer(NewHandler(store, &fakeGitHubReviewClient{}, &fakeSessionValidator{}, &fakeUIPusher{}))
	defer srv.Close()

	callTool(t, srv, "register", map[string]any{
		"pr_urls":    []string{"https://github.com/o/r/pull/1"},
		"session_id": "sess1",
	})

	regs, err := store.List(context.Background())
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(regs) != 1 || regs[0].SessionID != "sess1" || regs[0].Provider != "github" {
		t.Fatalf("after register, store.List() = %+v", regs)
	}

	callTool(t, srv, "unregister", map[string]any{"pr_urls": []string{"https://github.com/o/r/pull/1"}, "session_id": "sess1"})

	regs, err = store.List(context.Background())
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(regs) != 1 || regs[0].Status != registry.StatusStopped {
		t.Fatalf("after unregister, store.List() = %+v, want a single row at status %q (registrations are never deleted)", regs, registry.StatusStopped)
	}
}

func TestRegisterAcceptsABitbucketCloudPR(t *testing.T) {
	store := openTestStore(t)
	srv := httptest.NewServer(NewHandler(store, &fakeGitHubReviewClient{}, &fakeSessionValidator{}, &fakeUIPusher{}))
	defer srv.Close()

	callTool(t, srv, "register", map[string]any{
		"pr_urls":    []string{"https://bitbucket.org/acme/widgets/pull-requests/12"},
		"session_id": "sess1",
	})

	regs, err := store.List(context.Background())
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(regs) != 1 || regs[0].Provider != "bitbucket" {
		t.Fatalf("store.List() = %+v, want one bitbucket registration", regs)
	}
}

func TestRegisterRejectsALookalikeBitbucketHost(t *testing.T) {
	store := openTestStore(t)
	srv := httptest.NewServer(NewHandler(store, &fakeGitHubReviewClient{}, &fakeSessionValidator{}, &fakeUIPusher{}))
	defer srv.Close()

	callToolExpectError(t, srv, "register", map[string]any{
		"pr_urls":    []string{"https://bitbucket.evil.example/acme/widgets/pull-requests/12"},
		"session_id": "sess1",
	})
	if regs, _ := store.List(context.Background()); len(regs) != 0 {
		t.Errorf("store.List() = %+v, want nothing registered", regs)
	}
}

func TestRegisterMultiplePRsInOneCall(t *testing.T) {
	store := openTestStore(t)
	push := &fakeUIPusher{}
	srv := httptest.NewServer(NewHandler(store, &fakeGitHubReviewClient{}, &fakeSessionValidator{}, push))
	defer srv.Close()

	result := callTool(t, srv, "register", map[string]any{
		"pr_urls": []string{
			"https://github.com/o/r/pull/1",
			"https://github.com/o/r/pull/2",
			"https://gitlab.corp.example/team/project/-/merge_requests/5",
		},
		"session_id": "sess1",
	})

	results := registerResults(t, result)
	if len(results) != 3 {
		t.Fatalf("results = %+v, want 3 entries, one per pr_urls", results)
	}
	for _, r := range results {
		if registered, _ := r["registered"].(bool); !registered {
			t.Errorf("result %+v, want registered: true", r)
		}
	}

	regs, err := store.List(context.Background())
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(regs) != 3 {
		t.Fatalf("store.List() = %+v, want 3 registrations", regs)
	}

	// One push for the whole batch, not one per URL.
	if push.calls != 1 {
		t.Errorf("push.calls = %d, want 1 for the whole batch", push.calls)
	}
}

func TestRegisterPartialFailureStillRegistersValidURLs(t *testing.T) {
	store := openTestStore(t)
	srv := httptest.NewServer(NewHandler(store, &fakeGitHubReviewClient{}, &fakeSessionValidator{}, &fakeUIPusher{}))
	defer srv.Close()

	result := callTool(t, srv, "register", map[string]any{
		"pr_urls":    []string{"https://github.com/o/r/pull/1", "not-a-real-url"},
		"session_id": "sess1",
	})

	results := registerResults(t, result)
	if len(results) != 2 {
		t.Fatalf("results = %+v, want 2 entries", results)
	}
	if registered, _ := results[0]["registered"].(bool); !registered {
		t.Errorf("results[0] = %+v, want registered: true for the valid URL", results[0])
	}
	if registered, _ := results[1]["registered"].(bool); registered {
		t.Errorf("results[1] = %+v, want registered: false for the malformed URL", results[1])
	}
	if errMsg, _ := results[1]["error"].(string); errMsg == "" {
		t.Errorf("results[1] = %+v, want a non-empty error message", results[1])
	}

	regs, err := store.List(context.Background())
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(regs) != 1 || regs[0].PRURL != "https://github.com/o/r/pull/1" {
		t.Fatalf("store.List() = %+v, want just the valid URL registered", regs)
	}
}

// registerResults extracts the register tool's structured "results" array
// as a slice of plain maps, for tests that need to inspect per-URL outcomes
// rather than just the resulting store state.
func registerResults(t *testing.T, result *mcp.CallToolResult) []map[string]any {
	t.Helper()
	m, ok := result.StructuredContent.(map[string]any)
	if !ok {
		t.Fatalf("StructuredContent = %#v, want a map", result.StructuredContent)
	}
	raw, ok := m["results"].([]any)
	if !ok {
		t.Fatalf("StructuredContent[\"results\"] = %#v, want an array", m["results"])
	}
	out := make([]map[string]any, len(raw))
	for i, r := range raw {
		out[i], ok = r.(map[string]any)
		if !ok {
			t.Fatalf("results[%d] = %#v, want a map", i, r)
		}
	}
	return out
}

func TestUnregisterMultiplePRsInOneCall(t *testing.T) {
	store := openTestStore(t)
	srv := httptest.NewServer(NewHandler(store, &fakeGitHubReviewClient{}, &fakeSessionValidator{}, &fakeUIPusher{}))
	defer srv.Close()

	callTool(t, srv, "register", map[string]any{
		"pr_urls":    []string{"https://github.com/o/r/pull/1", "https://github.com/o/r/pull/2", "https://github.com/o/r/pull/3"},
		"session_id": "sess1",
	})

	callTool(t, srv, "unregister", map[string]any{
		"pr_urls":    []string{"https://github.com/o/r/pull/1", "https://github.com/o/r/pull/2"},
		"session_id": "sess1",
	})

	regs, err := store.List(context.Background())
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	byURL := make(map[string]string, len(regs))
	for _, r := range regs {
		byURL[r.PRURL] = r.Status
	}
	if byURL["https://github.com/o/r/pull/1"] != registry.StatusStopped || byURL["https://github.com/o/r/pull/2"] != registry.StatusStopped {
		t.Errorf("byURL = %v, want pull/1 and pull/2 stopped", byURL)
	}
	if byURL["https://github.com/o/r/pull/3"] != registry.StatusWatching {
		t.Errorf("byURL = %v, want pull/3 untouched (still watching)", byURL)
	}
}

func TestRegisterPushesUIImmediately(t *testing.T) {
	store := openTestStore(t)
	push := &fakeUIPusher{}
	srv := httptest.NewServer(NewHandler(store, &fakeGitHubReviewClient{}, &fakeSessionValidator{}, push))
	defer srv.Close()

	callTool(t, srv, "register", map[string]any{"pr_urls": []string{"https://github.com/o/r/pull/1"}, "session_id": "sess1"})
	if push.calls != 1 {
		t.Errorf("push.calls = %d, want 1 after a successful register", push.calls)
	}

	callToolExpectError(t, srv, "register", map[string]any{"pr_urls": []string{"not-a-real-url"}, "session_id": "sess1"})
	if push.calls != 1 {
		t.Errorf("push.calls = %d, want still 1 (a rejected register must not push)", push.calls)
	}
}

func TestUnregisterPushesUIImmediately(t *testing.T) {
	store := openTestStore(t)
	push := &fakeUIPusher{}
	srv := httptest.NewServer(NewHandler(store, &fakeGitHubReviewClient{}, &fakeSessionValidator{}, push))
	defer srv.Close()

	callTool(t, srv, "register", map[string]any{"pr_urls": []string{"https://github.com/o/r/pull/1"}, "session_id": "sess1"})
	pushesAfterRegister := push.calls

	callTool(t, srv, "unregister", map[string]any{"pr_urls": []string{"https://github.com/o/r/pull/1"}, "session_id": "sess1"})
	if push.calls != pushesAfterRegister+1 {
		t.Errorf("push.calls = %d, want %d after a successful unregister", push.calls, pushesAfterRegister+1)
	}

	// Unregistering a pr_url this session never registered (Removed false,
	// no row matches the ownership-scoped WHERE clause) must not push.
	pushesBeforeNoop := push.calls
	callTool(t, srv, "unregister", map[string]any{"pr_urls": []string{"https://github.com/o/r/pull/999"}, "session_id": "sess1"})
	if push.calls != pushesBeforeNoop {
		t.Errorf("push.calls = %d, want still %d (a no-op unregister must not push)", push.calls, pushesBeforeNoop)
	}
}

func TestRegisterAcceptsConflictEventKind(t *testing.T) {
	store := openTestStore(t)
	srv := httptest.NewServer(NewHandler(store, &fakeGitHubReviewClient{}, &fakeSessionValidator{}, &fakeUIPusher{}))
	defer srv.Close()

	callTool(t, srv, "register", map[string]any{
		"pr_urls":    []string{"https://github.com/o/r/pull/1"},
		"session_id": "sess1",
		"events":     []string{"CONFLICT"},
	})

	regs, err := store.List(context.Background())
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(regs) != 1 || len(regs[0].EventFilter) != 1 || regs[0].EventFilter[0] != "CONFLICT" {
		t.Fatalf("store.List() = %+v, want a registration filtered to CONFLICT", regs)
	}
}

func TestRegisterAcceptsCIRecoveredEventKind(t *testing.T) {
	store := openTestStore(t)
	srv := httptest.NewServer(NewHandler(store, &fakeGitHubReviewClient{}, &fakeSessionValidator{}, &fakeUIPusher{}))
	defer srv.Close()

	callTool(t, srv, "register", map[string]any{
		"pr_urls":    []string{"https://github.com/o/r/pull/1"},
		"session_id": "sess1",
		"events":     []string{"CI", "CI_RECOVERED"},
	})

	regs, err := store.List(context.Background())
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(regs) != 1 || len(regs[0].EventFilter) != 2 || regs[0].EventFilter[1] != "CI_RECOVERED" {
		t.Fatalf("store.List() = %+v, want a registration filtered to CI and CI_RECOVERED", regs)
	}
}

func TestRegisterPersistsEventFilter(t *testing.T) {
	store := openTestStore(t)
	srv := httptest.NewServer(NewHandler(store, &fakeGitHubReviewClient{}, &fakeSessionValidator{}, &fakeUIPusher{}))
	defer srv.Close()

	callTool(t, srv, "register", map[string]any{
		"pr_urls":    []string{"https://github.com/o/r/pull/1"},
		"session_id": "sess1",
		"events":     []string{"MERGED", "CLOSED"},
	})

	regs, err := store.List(context.Background())
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(regs) != 1 || len(regs[0].EventFilter) != 2 || regs[0].EventFilter[0] != "MERGED" || regs[0].EventFilter[1] != "CLOSED" {
		t.Fatalf("after register with events filter, store.List() = %+v", regs)
	}

	// Re-registering the same pr_url/session_id with a different filter
	// replaces it in place, not adds to it.
	callTool(t, srv, "register", map[string]any{
		"pr_urls":    []string{"https://github.com/o/r/pull/1"},
		"session_id": "sess1",
		"events":     []string{"CI"},
	})
	regs, err = store.List(context.Background())
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(regs) != 1 || len(regs[0].EventFilter) != 1 || regs[0].EventFilter[0] != "CI" {
		t.Fatalf("after re-register with a new events filter, store.List() = %+v, want just [CI]", regs)
	}
}

func TestRegisterRejectsUnrecognizedEventKind(t *testing.T) {
	store := openTestStore(t)
	srv := httptest.NewServer(NewHandler(store, &fakeGitHubReviewClient{}, &fakeSessionValidator{}, &fakeUIPusher{}))
	defer srv.Close()

	callToolExpectError(t, srv, "register", map[string]any{
		"pr_urls":    []string{"https://github.com/o/r/pull/1"},
		"session_id": "sess1",
		"events":     []string{"MERGE"}, // typo for MERGED
	})

	regs, err := store.List(context.Background())
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(regs) != 0 {
		t.Fatalf("store.List() = %+v, want no registration created for a rejected register call", regs)
	}
}

func TestRegisterDetectsGitLabProvider(t *testing.T) {
	store := openTestStore(t)
	srv := httptest.NewServer(NewHandler(store, &fakeGitHubReviewClient{}, &fakeSessionValidator{}, &fakeUIPusher{}))
	defer srv.Close()

	callTool(t, srv, "register", map[string]any{
		"pr_urls":    []string{"https://gitlab.corp.example/team/project/-/merge_requests/5"},
		"session_id": "sess1",
	})

	regs, err := store.List(context.Background())
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(regs) != 1 || regs[0].Provider != "gitlab" {
		t.Fatalf("store.List() = %+v, want provider gitlab", regs)
	}
}

func TestListToolReturnsRegistrations(t *testing.T) {
	store := openTestStore(t)
	srv := httptest.NewServer(NewHandler(store, &fakeGitHubReviewClient{}, &fakeSessionValidator{}, &fakeUIPusher{}))
	defer srv.Close()

	callTool(t, srv, "register", map[string]any{"pr_urls": []string{"https://github.com/o/r/pull/1"}, "session_id": "sess1"})
	callTool(t, srv, "register", map[string]any{"pr_urls": []string{"https://github.com/o/r/pull/2"}, "session_id": "sess2"})

	result := callTool(t, srv, "list", map[string]any{})
	if len(result.Content) == 0 {
		t.Fatal("list tool returned no content")
	}
}

// TestRegisterRejectsMalformedURL guards against the SSRF/token-exfiltration
// path where a pr_url that isn't shaped like a real GitHub PR or GitLab MR
// URL would otherwise get stored verbatim and later handed to a checker
// that sends the real provider auth token to whatever host it extracts from
// it. register must reject such input outright rather than defaulting it to
// "gitlab" and storing it.
func TestRegisterRejectsMalformedURL(t *testing.T) {
	store := openTestStore(t)
	srv := httptest.NewServer(NewHandler(store, &fakeGitHubReviewClient{}, &fakeSessionValidator{}, &fakeUIPusher{}))
	defer srv.Close()

	callToolExpectError(t, srv, "register", map[string]any{
		"pr_urls":    []string{"https://attacker.example.com/steal-token"},
		"session_id": "sess1",
	})

	regs, err := store.List(context.Background())
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(regs) != 0 {
		t.Fatalf("after rejected register, store.List() = %+v, want empty (nothing should be persisted)", regs)
	}
}

// TestUnregisterRequiresMatchingSessionID guards against one session
// deregistering another session's watch: unregister must only remove a
// registration when the caller's session_id matches the one that created
// it.
func TestUnregisterRequiresMatchingSessionID(t *testing.T) {
	store := openTestStore(t)
	srv := httptest.NewServer(NewHandler(store, &fakeGitHubReviewClient{}, &fakeSessionValidator{}, &fakeUIPusher{}))
	defer srv.Close()

	callTool(t, srv, "register", map[string]any{
		"pr_urls":    []string{"https://github.com/o/r/pull/1"},
		"session_id": "sess1",
	})

	// Wrong session_id: must not remove the registration.
	callTool(t, srv, "unregister", map[string]any{
		"pr_urls":    []string{"https://github.com/o/r/pull/1"},
		"session_id": "sess-attacker",
	})

	regs, err := store.List(context.Background())
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(regs) != 1 {
		t.Fatalf("after unregister with wrong session_id, store.List() = %+v, want 1 registration still present", regs)
	}

	// Correct session_id: must stop it.
	callTool(t, srv, "unregister", map[string]any{
		"pr_urls":    []string{"https://github.com/o/r/pull/1"},
		"session_id": "sess1",
	})

	regs, err = store.List(context.Background())
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(regs) != 1 || regs[0].Status != registry.StatusStopped {
		t.Fatalf("after unregister with correct session_id, store.List() = %+v, want a single row at status %q", regs, registry.StatusStopped)
	}
}

// TestRegisterRejectsEmptySessionID: an empty session_id can never match a
// real AoE session, so the scheduler would classify it gone and delete the
// registration on the next tick — register must reject it up front rather
// than reporting a success that silently evaporates.
func TestRegisterRejectsEmptySessionID(t *testing.T) {
	store := openTestStore(t)
	srv := httptest.NewServer(NewHandler(store, &fakeGitHubReviewClient{}, &fakeSessionValidator{}, &fakeUIPusher{}))
	defer srv.Close()

	callToolExpectError(t, srv, "register", map[string]any{
		"pr_urls":    []string{"https://github.com/o/r/pull/1"},
		"session_id": "",
	})

	regs, err := store.List(context.Background())
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(regs) != 0 {
		t.Fatalf("after rejected register, store.List() = %+v, want empty", regs)
	}
}

// TestRegisterCreatesIndependentRowForDifferentSession guards the actual
// point of the registry's (pr_url, session_id) composite key: a second
// session registering a pr_url a first session already watches must
// succeed as its own independent row — not be rejected, and not silently
// take over the first session's row — so multiple sessions can each get
// their own notifications for the same PR/MR.
func TestRegisterCreatesIndependentRowForDifferentSession(t *testing.T) {
	store := openTestStore(t)
	srv := httptest.NewServer(NewHandler(store, &fakeGitHubReviewClient{}, &fakeSessionValidator{}, &fakeUIPusher{}))
	defer srv.Close()

	callTool(t, srv, "register", map[string]any{
		"pr_urls":    []string{"https://github.com/o/r/pull/1"},
		"session_id": "sess1",
	})
	callTool(t, srv, "register", map[string]any{
		"pr_urls":    []string{"https://github.com/o/r/pull/1"},
		"session_id": "sess2",
	})

	regs, err := store.List(context.Background())
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(regs) != 2 {
		t.Fatalf("store.List() = %+v, want 2 independent rows for the same pr_url", regs)
	}
	sessions := map[string]bool{regs[0].SessionID: true, regs[1].SessionID: true}
	if !sessions["sess1"] || !sessions["sess2"] {
		t.Errorf("store.List() sessions = %v, want both %q and %q", sessions, "sess1", "sess2")
	}

	// Each session can independently unregister only its own row.
	callTool(t, srv, "unregister", map[string]any{
		"pr_urls":    []string{"https://github.com/o/r/pull/1"},
		"session_id": "sess1",
	})
	regs, err = store.List(context.Background())
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	byID := map[string]registry.Registration{regs[0].SessionID: regs[0], regs[1].SessionID: regs[1]}
	if byID["sess1"].Status != registry.StatusStopped {
		t.Errorf("sess1 status = %q, want %q", byID["sess1"].Status, registry.StatusStopped)
	}
	if byID["sess2"].Status != registry.StatusWatching {
		t.Errorf("sess2 status = %q, want %q (unaffected by sess1 unregistering its own row)", byID["sess2"].Status, registry.StatusWatching)
	}
}

// TestRegisterIsIdempotentForSameSession: re-registering the same pr_url
// from the same session (e.g. reconnecting after a worker restart) must
// still succeed — the ownership check only rejects a *different* session.
func TestRegisterIsIdempotentForSameSession(t *testing.T) {
	store := openTestStore(t)
	srv := httptest.NewServer(NewHandler(store, &fakeGitHubReviewClient{}, &fakeSessionValidator{}, &fakeUIPusher{}))
	defer srv.Close()

	args := map[string]any{"pr_urls": []string{"https://github.com/o/r/pull/1"}, "session_id": "sess1"}
	callTool(t, srv, "register", args)
	callTool(t, srv, "register", args)

	regs, err := store.List(context.Background())
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(regs) != 1 || regs[0].SessionID != "sess1" {
		t.Fatalf("store.List() = %+v, want exactly one sess1 registration", regs)
	}
}

func dismissMethod(t *testing.T, result *mcp.CallToolResult) string {
	t.Helper()
	m, ok := result.StructuredContent.(map[string]any)
	if !ok {
		t.Fatalf("StructuredContent = %#v, want a map", result.StructuredContent)
	}
	method, _ := m["method"].(string)
	return method
}

func registerWithReview(t *testing.T, store *registry.Store, prURL, sessionID, reviewState, reviewer, reviewHref string) {
	t.Helper()
	ctx := context.Background()
	reg := registry.Registration{PRURL: prURL, SessionID: sessionID, Provider: "github", NextDueAt: time.Now(), CreatedAt: time.Now()}
	if err := store.Add(ctx, reg); err != nil {
		t.Fatalf("Add() error = %v", err)
	}
	if err := store.UpdateState(ctx, prURL, sessionID, registry.StateUpdate{
		LatestReviewState: reviewState, LatestReviewer: reviewer, ReviewHref: reviewHref, NextDueAt: time.Now(),
	}); err != nil {
		t.Fatalf("UpdateState() error = %v", err)
	}
}

func TestDismissReviewAPIDismissSucceeds(t *testing.T) {
	store := openTestStore(t)
	reviewURL := "https://github.com/o/r/pull/1#pullrequestreview-1"
	registerWithReview(t, store, "https://github.com/o/r/pull/1", "sess1", "CHANGES_REQUESTED", "bob", reviewURL)

	gh := &fakeGitHubReviewClient{found: true, review: provider.ReviewLookup{ReviewID: "REV_1", State: "CHANGES_REQUESTED", AuthorLogin: "bob", PullRequestID: "PR_1"}}
	srv := httptest.NewServer(NewHandler(store, gh, &fakeSessionValidator{}, &fakeUIPusher{}))
	defer srv.Close()

	result := callTool(t, srv, "dismiss_review", map[string]any{
		"pr_url": "https://github.com/o/r/pull/1", "session_id": "sess1", "review_url": reviewURL,
	})
	if got := dismissMethod(t, result); got != "api_dismiss" {
		t.Errorf("method = %q, want api_dismiss", got)
	}
	if gh.dismissCalls != 1 || gh.requestCalls != 0 {
		t.Errorf("dismissCalls = %d requestCalls = %d, want (1, 0)", gh.dismissCalls, gh.requestCalls)
	}

	got, ok, err := store.Get(context.Background(), "https://github.com/o/r/pull/1", "sess1")
	if err != nil || !ok {
		t.Fatalf("Get() = (%+v, %v, %v)", got, ok, err)
	}
	if got.LatestReviewState != "" || got.ReviewHref != "" || got.DismissedReviewHref != "" {
		t.Errorf("Get() = %+v, want review cleared and no marker set", got)
	}
}

func TestDismissReviewPushesUIImmediately(t *testing.T) {
	store := openTestStore(t)
	reviewURL := "https://github.com/o/r/pull/1#pullrequestreview-1"
	registerWithReview(t, store, "https://github.com/o/r/pull/1", "sess1", "CHANGES_REQUESTED", "bob", reviewURL)

	gh := &fakeGitHubReviewClient{found: true, review: provider.ReviewLookup{ReviewID: "REV_1", State: "CHANGES_REQUESTED", AuthorLogin: "bob", PullRequestID: "PR_1"}}
	push := &fakeUIPusher{}
	srv := httptest.NewServer(NewHandler(store, gh, &fakeSessionValidator{}, push))
	defer srv.Close()

	callTool(t, srv, "dismiss_review", map[string]any{
		"pr_url": "https://github.com/o/r/pull/1", "session_id": "sess1", "review_url": reviewURL,
	})
	if push.calls != 1 {
		t.Errorf("push.calls = %d, want 1 after a successful dismiss_review", push.calls)
	}
}

func TestDismissReviewFallsBackToRequestReviewer(t *testing.T) {
	store := openTestStore(t)
	reviewURL := "https://github.com/o/r/pull/1#pullrequestreview-1"
	registerWithReview(t, store, "https://github.com/o/r/pull/1", "sess1", "CHANGES_REQUESTED", "bob", reviewURL)

	gh := &fakeGitHubReviewClient{
		found: true, review: provider.ReviewLookup{ReviewID: "REV_1", State: "CHANGES_REQUESTED", AuthorLogin: "bob", PullRequestID: "PR_1"},
		dismissErr: errors.New("only admins can dismiss reviews on this branch"),
	}
	srv := httptest.NewServer(NewHandler(store, gh, &fakeSessionValidator{}, &fakeUIPusher{}))
	defer srv.Close()

	result := callTool(t, srv, "dismiss_review", map[string]any{
		"pr_url": "https://github.com/o/r/pull/1", "session_id": "sess1", "review_url": reviewURL,
	})
	if got := dismissMethod(t, result); got != "requested_review_again" {
		t.Errorf("method = %q, want requested_review_again", got)
	}
	if gh.dismissCalls != 1 || gh.requestCalls != 1 || gh.requestedLogin != "bob" {
		t.Errorf("dismissCalls = %d requestCalls = %d requestedLogin = %q, want (1, 1, bob)", gh.dismissCalls, gh.requestCalls, gh.requestedLogin)
	}

	got, ok, err := store.Get(context.Background(), "https://github.com/o/r/pull/1", "sess1")
	if err != nil || !ok {
		t.Fatalf("Get() = (%+v, %v, %v)", got, ok, err)
	}
	if got.DismissedReviewHref != reviewURL {
		t.Errorf("DismissedReviewHref = %q, want %q (marker required since GitHub keeps reporting the old review)", got.DismissedReviewHref, reviewURL)
	}
}

func TestDismissReviewFallsBackToLocalOnly(t *testing.T) {
	store := openTestStore(t)
	reviewURL := "https://github.com/o/r/pull/1#pullrequestreview-1"
	registerWithReview(t, store, "https://github.com/o/r/pull/1", "sess1", "CHANGES_REQUESTED", "bob", reviewURL)

	gh := &fakeGitHubReviewClient{
		found: true, review: provider.ReviewLookup{ReviewID: "REV_1", State: "CHANGES_REQUESTED", AuthorLogin: "bob", PullRequestID: "PR_1"},
		dismissErr: errors.New("dismiss failed"),
		requestErr: errors.New("request failed"),
	}
	srv := httptest.NewServer(NewHandler(store, gh, &fakeSessionValidator{}, &fakeUIPusher{}))
	defer srv.Close()

	result := callTool(t, srv, "dismiss_review", map[string]any{
		"pr_url": "https://github.com/o/r/pull/1", "session_id": "sess1", "review_url": reviewURL,
	})
	if got := dismissMethod(t, result); got != "local_only" {
		t.Errorf("method = %q, want local_only", got)
	}

	got, ok, err := store.Get(context.Background(), "https://github.com/o/r/pull/1", "sess1")
	if err != nil || !ok {
		t.Fatalf("Get() = (%+v, %v, %v)", got, ok, err)
	}
	if got.DismissedReviewHref != reviewURL {
		t.Errorf("DismissedReviewHref = %q, want %q", got.DismissedReviewHref, reviewURL)
	}
}

func TestDismissReviewCommentedGoesLocalOnlyDirectly(t *testing.T) {
	store := openTestStore(t)
	reviewURL := "https://github.com/o/r/pull/1#pullrequestreview-1"
	registerWithReview(t, store, "https://github.com/o/r/pull/1", "sess1", "COMMENTED", "bob", reviewURL)

	gh := &fakeGitHubReviewClient{found: true, review: provider.ReviewLookup{ReviewID: "REV_1", State: "COMMENTED", AuthorLogin: "bob", PullRequestID: "PR_1"}}
	srv := httptest.NewServer(NewHandler(store, gh, &fakeSessionValidator{}, &fakeUIPusher{}))
	defer srv.Close()

	result := callTool(t, srv, "dismiss_review", map[string]any{
		"pr_url": "https://github.com/o/r/pull/1", "session_id": "sess1", "review_url": reviewURL,
	})
	if got := dismissMethod(t, result); got != "local_only" {
		t.Errorf("method = %q, want local_only", got)
	}
	if gh.dismissCalls != 0 || gh.requestCalls != 0 {
		t.Errorf("dismissCalls = %d requestCalls = %d, want (0, 0): GitHub can't dismiss a COMMENTED review", gh.dismissCalls, gh.requestCalls)
	}
}

func TestDismissReviewApprovedErrors(t *testing.T) {
	store := openTestStore(t)
	reviewURL := "https://github.com/o/r/pull/1#pullrequestreview-1"
	registerWithReview(t, store, "https://github.com/o/r/pull/1", "sess1", "APPROVED", "bob", reviewURL)

	gh := &fakeGitHubReviewClient{found: true, review: provider.ReviewLookup{ReviewID: "REV_1", State: "APPROVED", AuthorLogin: "bob", PullRequestID: "PR_1"}}
	srv := httptest.NewServer(NewHandler(store, gh, &fakeSessionValidator{}, &fakeUIPusher{}))
	defer srv.Close()

	callToolExpectError(t, srv, "dismiss_review", map[string]any{
		"pr_url": "https://github.com/o/r/pull/1", "session_id": "sess1", "review_url": reviewURL,
	})
}

func TestDismissReviewNotFoundErrors(t *testing.T) {
	store := openTestStore(t)
	reviewURL := "https://github.com/o/r/pull/1#pullrequestreview-1"
	registerWithReview(t, store, "https://github.com/o/r/pull/1", "sess1", "CHANGES_REQUESTED", "bob", reviewURL)

	gh := &fakeGitHubReviewClient{found: false}
	srv := httptest.NewServer(NewHandler(store, gh, &fakeSessionValidator{}, &fakeUIPusher{}))
	defer srv.Close()

	callToolExpectError(t, srv, "dismiss_review", map[string]any{
		"pr_url": "https://github.com/o/r/pull/1", "session_id": "sess1", "review_url": "https://github.com/o/r/pull/1#pullrequestreview-999",
	})
}

func TestDismissReviewRejectsWrongSession(t *testing.T) {
	store := openTestStore(t)
	reviewURL := "https://github.com/o/r/pull/1#pullrequestreview-1"
	registerWithReview(t, store, "https://github.com/o/r/pull/1", "sess1", "CHANGES_REQUESTED", "bob", reviewURL)

	gh := &fakeGitHubReviewClient{found: true, review: provider.ReviewLookup{ReviewID: "REV_1", State: "CHANGES_REQUESTED", AuthorLogin: "bob"}}
	srv := httptest.NewServer(NewHandler(store, gh, &fakeSessionValidator{}, &fakeUIPusher{}))
	defer srv.Close()

	callToolExpectError(t, srv, "dismiss_review", map[string]any{
		"pr_url": "https://github.com/o/r/pull/1", "session_id": "sess2", "review_url": reviewURL,
	})
}

func TestDismissReviewRejectsGitLab(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	reg := registry.Registration{PRURL: "https://gitlab.corp.example/team/project/-/merge_requests/5", SessionID: "sess1", Provider: "gitlab", NextDueAt: time.Now(), CreatedAt: time.Now()}
	if err := store.Add(ctx, reg); err != nil {
		t.Fatalf("Add() error = %v", err)
	}

	srv := httptest.NewServer(NewHandler(store, &fakeGitHubReviewClient{}, &fakeSessionValidator{}, &fakeUIPusher{}))
	defer srv.Close()

	callToolExpectError(t, srv, "dismiss_review", map[string]any{
		"pr_url": reg.PRURL, "session_id": "sess1", "review_url": "https://gitlab.corp.example/team/project/-/merge_requests/5#note_1",
	})
}

func listPage(t *testing.T, result *mcp.CallToolResult) ([]listEntry, int, string) {
	t.Helper()
	m, ok := result.StructuredContent.(map[string]any)
	if !ok {
		t.Fatalf("StructuredContent = %#v, want a map", result.StructuredContent)
	}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal list output: %v", err)
	}
	var out listOutput
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal list output: %v", err)
	}
	return out.Registrations, out.Total, out.NextCursor
}

func listRegistrations(t *testing.T, result *mcp.CallToolResult) []listEntry {
	t.Helper()
	regs, _, _ := listPage(t, result)
	return regs
}

func unregisterCount(t *testing.T, result *mcp.CallToolResult) int {
	t.Helper()
	m, ok := result.StructuredContent.(map[string]any)
	if !ok {
		t.Fatalf("StructuredContent = %#v, want a map", result.StructuredContent)
	}
	count, _ := m["count"].(float64)
	return int(count)
}

func TestListWithNoFiltersReturnsOnlyActiveWatchesOfEverySession(t *testing.T) {
	store := openTestStore(t)
	srv := httptest.NewServer(NewHandler(store, &fakeGitHubReviewClient{}, &fakeSessionValidator{}, &fakeUIPusher{}))
	defer srv.Close()
	ctx := context.Background()

	callTool(t, srv, "register", map[string]any{"pr_urls": []string{"https://github.com/o/r/pull/1"}, "session_id": "sess1"})
	callTool(t, srv, "register", map[string]any{"pr_urls": []string{"https://github.com/o/r/pull/2"}, "session_id": "sess2"})
	callTool(t, srv, "register", map[string]any{"pr_urls": []string{"https://github.com/o/r/pull/3"}, "session_id": "sess2"})
	callTool(t, srv, "register", map[string]any{"pr_urls": []string{"https://github.com/o/r/pull/4"}, "session_id": "sess2"})
	callTool(t, srv, "register", map[string]any{"pr_urls": []string{"https://github.com/o/r/pull/5"}, "session_id": "sess2"})
	for url, status := range map[string]string{
		"https://github.com/o/r/pull/3": registry.StatusMerged,
		"https://github.com/o/r/pull/4": registry.StatusClosed,
		"https://github.com/o/r/pull/5": registry.StatusStopped,
	} {
		if err := store.SetStatus(ctx, url, "sess2", status); err != nil {
			t.Fatalf("SetStatus() error = %v", err)
		}
	}

	regs, total, next := listPage(t, callTool(t, srv, "list", map[string]any{}))
	if len(regs) != 2 || total != 2 || next != "" {
		t.Fatalf("list with no filters = %+v (total %d, next %q), want only the two watching registrations", regs, total, next)
	}
	for _, r := range regs {
		if r.Status != registry.StatusWatching {
			t.Errorf("list with no filters returned %s at status %s, want only watching", r.PRURL, r.Status)
		}
	}

	if regs := listRegistrations(t, callTool(t, srv, "list", map[string]any{"status": "stopped"})); len(regs) != 1 || regs[0].PRURL != "https://github.com/o/r/pull/5" {
		t.Errorf("list(status=stopped) = %+v, want the stopped registration", regs)
	}
	if regs := listRegistrations(t, callTool(t, srv, "list", map[string]any{"status": "all"})); len(regs) != 5 {
		t.Errorf("list(status=all) = %+v, want all five registrations", regs)
	}
}

func TestListPagesThroughEveryMatchWithCursor(t *testing.T) {
	store := openTestStore(t)
	srv := httptest.NewServer(NewHandler(store, &fakeGitHubReviewClient{}, &fakeSessionValidator{}, &fakeUIPusher{}))
	defer srv.Close()

	want := map[string]bool{}
	for i := 1; i <= 5; i++ {
		url := fmt.Sprintf("https://github.com/o/r/pull/%d", i)
		want[url] = true
		callTool(t, srv, "register", map[string]any{"pr_urls": []string{url}, "session_id": "sess1"})
	}

	seen := map[string]bool{}
	args := map[string]any{"limit": 2}
	pages := 0
	for {
		regs, total, next := listPage(t, callTool(t, srv, "list", args))
		pages++
		if total != 5 {
			t.Errorf("page %d total = %d, want 5", pages, total)
		}
		if len(regs) > 2 {
			t.Fatalf("page %d has %d entries, want at most limit 2", pages, len(regs))
		}
		for _, r := range regs {
			if seen[r.PRURL] {
				t.Errorf("page %d repeats %s", pages, r.PRURL)
			}
			seen[r.PRURL] = true
		}
		if next == "" {
			break
		}
		if pages > 5 {
			t.Fatal("paging never ended")
		}
		args = map[string]any{"limit": 2, "cursor": next}
	}
	if pages != 3 || len(seen) != len(want) {
		t.Errorf("paged %d times over %v, want 3 pages covering %v", pages, seen, want)
	}
}

func TestListDefaultLimitCapsPage(t *testing.T) {
	store := openTestStore(t)
	srv := httptest.NewServer(NewHandler(store, &fakeGitHubReviewClient{}, &fakeSessionValidator{}, &fakeUIPusher{}))
	defer srv.Close()
	ctx := context.Background()

	for i := range defaultListLimit + 1 {
		reg := registry.Registration{PRURL: fmt.Sprintf("https://github.com/o/r/pull/%d", i+1), SessionID: "sess1", Provider: "github", NextDueAt: time.Now(), CreatedAt: time.Now()}
		if err := store.Add(ctx, reg); err != nil {
			t.Fatalf("Add() error = %v", err)
		}
	}

	regs, total, next := listPage(t, callTool(t, srv, "list", map[string]any{}))
	if len(regs) != defaultListLimit || total != defaultListLimit+1 || next == "" {
		t.Errorf("list() = %d entries, total %d, next %q; want %d entries, total %d and a next cursor", len(regs), total, next, defaultListLimit, defaultListLimit+1)
	}
}

func TestListRejectsBadPaging(t *testing.T) {
	store := openTestStore(t)
	srv := httptest.NewServer(NewHandler(store, &fakeGitHubReviewClient{}, &fakeSessionValidator{}, &fakeUIPusher{}))
	defer srv.Close()

	callToolExpectError(t, srv, "list", map[string]any{"cursor": "not-a-cursor"})
	callToolExpectError(t, srv, "list", map[string]any{"limit": -1})
}

func TestListOutputIsCompact(t *testing.T) {
	store := openTestStore(t)
	srv := httptest.NewServer(NewHandler(store, &fakeGitHubReviewClient{}, &fakeSessionValidator{}, &fakeUIPusher{}))
	defer srv.Close()
	ctx := context.Background()

	prURL := "https://github.com/o/r/pull/1"
	registerWithReview(t, store, prURL, "sess1", "CHANGES_REQUESTED", "bob", "https://github.com/o/r/pull/1#pullrequestreview-1")
	if err := store.UpdateState(ctx, prURL, "sess1", registry.StateUpdate{
		LatestReviewState:   "CHANGES_REQUESTED",
		LatestReviewer:      "bob",
		ReviewHref:          "https://github.com/o/r/pull/1#pullrequestreview-1",
		Title:               "fix: a thing",
		Description:         strings.Repeat("long body ", 500),
		UnresolvedThreadIDs: []string{"T1", "T2"},
		TopLevelCommentIDs:  []string{"C1"},
		ThreadCommentIDs:    []string{"TC1", "TC2", "TC3"},
		CIBucket:            "fail",
		NextDueAt:           time.Now(),
	}); err != nil {
		t.Fatalf("UpdateState() error = %v", err)
	}

	result := callTool(t, srv, "list", map[string]any{})
	m := result.StructuredContent.(map[string]any)
	entries, _ := m["registrations"].([]any)
	if len(entries) != 1 {
		t.Fatalf("registrations = %#v, want one entry", m["registrations"])
	}
	entry := entries[0].(map[string]any)
	for _, key := range []string{"pr_url", "session_id", "provider", "status", "title", "ci", "review_state", "reviewer", "review_href", "unresolved_threads"} {
		if _, ok := entry[key]; !ok {
			t.Errorf("entry has no %q: %#v", key, entry)
		}
	}
	if got, _ := entry["unresolved_threads"].(float64); got != 2 {
		t.Errorf("unresolved_threads = %v, want 2", entry["unresolved_threads"])
	}
	raw, _ := json.Marshal(entry)
	for _, leaked := range []string{"long body", "T1", "C1", "TC1", "Description", "NextDueAt"} {
		if strings.Contains(string(raw), leaked) {
			t.Errorf("entry %s carries %q, want only the compact summary", raw, leaked)
		}
	}
}

func TestListFiltersBySessionID(t *testing.T) {
	store := openTestStore(t)
	srv := httptest.NewServer(NewHandler(store, &fakeGitHubReviewClient{}, &fakeSessionValidator{}, &fakeUIPusher{}))
	defer srv.Close()

	callTool(t, srv, "register", map[string]any{"pr_urls": []string{"https://github.com/o/r/pull/1"}, "session_id": "sess1"})
	callTool(t, srv, "register", map[string]any{"pr_urls": []string{"https://github.com/o/r/pull/2"}, "session_id": "sess2"})

	regs := listRegistrations(t, callTool(t, srv, "list", map[string]any{"session_id": "sess1"}))
	if len(regs) != 1 || regs[0].SessionID != "sess1" {
		t.Errorf("list(session_id=sess1) = %+v, want only sess1's registration", regs)
	}
}

func TestListSessionIDFilterAcceptsFullArtifactDirPath(t *testing.T) {
	store := openTestStore(t)
	srv := httptest.NewServer(NewHandler(store, &fakeGitHubReviewClient{}, &fakeSessionValidator{}, &fakeUIPusher{}))
	defer srv.Close()

	callTool(t, srv, "register", map[string]any{"pr_urls": []string{"https://github.com/o/r/pull/1"}, "session_id": "sess1"})

	regs := listRegistrations(t, callTool(t, srv, "list", map[string]any{
		"session_id": "/home/user/.config/agent-of-empires/artifacts/sess1",
	}))
	if len(regs) != 1 || regs[0].SessionID != "sess1" {
		t.Errorf("list(session_id=<full artifact dir path>) = %+v, want sess1's registration via basename normalization", regs)
	}
}

func TestListFiltersByStatus(t *testing.T) {
	store := openTestStore(t)
	srv := httptest.NewServer(NewHandler(store, &fakeGitHubReviewClient{}, &fakeSessionValidator{}, &fakeUIPusher{}))
	defer srv.Close()
	ctx := context.Background()

	callTool(t, srv, "register", map[string]any{"pr_urls": []string{"https://github.com/o/r/pull/1"}, "session_id": "sess1"})
	callTool(t, srv, "register", map[string]any{"pr_urls": []string{"https://github.com/o/r/pull/2"}, "session_id": "sess1"})
	if err := store.SetStatus(ctx, "https://github.com/o/r/pull/2", "sess1", registry.StatusMerged); err != nil {
		t.Fatalf("SetStatus() error = %v", err)
	}

	regs := listRegistrations(t, callTool(t, srv, "list", map[string]any{"status": "merged"}))
	if len(regs) != 1 || regs[0].PRURL != "https://github.com/o/r/pull/2" {
		t.Errorf("list(status=merged) = %+v, want only the merged registration", regs)
	}
}

func TestListRejectsUnrecognizedStatus(t *testing.T) {
	store := openTestStore(t)
	srv := httptest.NewServer(NewHandler(store, &fakeGitHubReviewClient{}, &fakeSessionValidator{}, &fakeUIPusher{}))
	defer srv.Close()

	callToolExpectError(t, srv, "list", map[string]any{"status": "bogus"})
}

func TestUnregisterBulkModeStopsEveryRegistrationForSession(t *testing.T) {
	store := openTestStore(t)
	srv := httptest.NewServer(NewHandler(store, &fakeGitHubReviewClient{}, &fakeSessionValidator{}, &fakeUIPusher{}))
	defer srv.Close()
	ctx := context.Background()

	callTool(t, srv, "register", map[string]any{"pr_urls": []string{"https://github.com/o/r/pull/1"}, "session_id": "sess1"})
	callTool(t, srv, "register", map[string]any{"pr_urls": []string{"https://github.com/o/r/pull/2"}, "session_id": "sess1"})
	callTool(t, srv, "register", map[string]any{"pr_urls": []string{"https://github.com/o/r/pull/3"}, "session_id": "sess2"})
	if err := store.SetStatus(ctx, "https://github.com/o/r/pull/2", "sess1", registry.StatusMerged); err != nil {
		t.Fatalf("SetStatus() error = %v", err)
	}

	result := callTool(t, srv, "unregister", map[string]any{"session_id": "sess1"})
	if count := unregisterCount(t, result); count != 2 {
		t.Errorf("unregister(session_id only) count = %d, want 2", count)
	}

	regs, err := store.List(ctx)
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	byURL := map[string]registry.Registration{}
	for _, r := range regs {
		byURL[r.PRURL] = r
	}
	if byURL["https://github.com/o/r/pull/1"].Status != registry.StatusStopped {
		t.Errorf("pull/1 status = %q, want stopped", byURL["https://github.com/o/r/pull/1"].Status)
	}
	if byURL["https://github.com/o/r/pull/2"].Status != registry.StatusStopped {
		t.Errorf("pull/2 status = %q, want stopped", byURL["https://github.com/o/r/pull/2"].Status)
	}
	if byURL["https://github.com/o/r/pull/3"].Status != registry.StatusWatching {
		t.Errorf("pull/3 status = %q, want untouched (different session)", byURL["https://github.com/o/r/pull/3"].Status)
	}
}

func TestUnregisterRejectsEmptySessionID(t *testing.T) {
	store := openTestStore(t)
	srv := httptest.NewServer(NewHandler(store, &fakeGitHubReviewClient{}, &fakeSessionValidator{}, &fakeUIPusher{}))
	defer srv.Close()

	callToolExpectError(t, srv, "unregister", map[string]any{"pr_urls": []string{"https://github.com/o/r/pull/1"}})
}

func TestRegisterAcceptsFullArtifactDirPathAsSessionID(t *testing.T) {
	store := openTestStore(t)
	srv := httptest.NewServer(NewHandler(store, &fakeGitHubReviewClient{}, &fakeSessionValidator{}, &fakeUIPusher{}))
	defer srv.Close()

	callTool(t, srv, "register", map[string]any{
		"pr_urls":    []string{"https://github.com/o/r/pull/1"},
		"session_id": "/home/user/.config/agent-of-empires/artifacts/sess1",
	})

	regs, err := store.List(context.Background())
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(regs) != 1 || regs[0].SessionID != "sess1" {
		t.Fatalf("store.List() = %+v, want SessionID normalized to %q", regs, "sess1")
	}
}

func TestRegisterRejectsUnknownSessionID(t *testing.T) {
	store := openTestStore(t)
	sessions := &fakeSessionValidator{classes: map[string]aoeclient.SessionClass{}}
	srv := httptest.NewServer(NewHandler(store, &fakeGitHubReviewClient{}, sessions, &fakeUIPusher{}))
	defer srv.Close()

	callToolExpectError(t, srv, "register", map[string]any{
		"pr_urls":    []string{"https://github.com/o/r/pull/1"},
		"session_id": "$AOE_ARTIFACT_DIR",
	})

	regs, err := store.List(context.Background())
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(regs) != 0 {
		t.Fatalf("after rejected register, store.List() = %+v, want empty (nothing should be persisted for an unrecognized session_id)", regs)
	}
	if sessions.refreshCalls != 1 {
		t.Errorf("refreshCalls = %d, want 1", sessions.refreshCalls)
	}
}

func TestRegisterAcceptsLiveSession(t *testing.T) {
	store := openTestStore(t)
	sessions := &fakeSessionValidator{classes: map[string]aoeclient.SessionClass{"sess1": aoeclient.SessionLive}}
	srv := httptest.NewServer(NewHandler(store, &fakeGitHubReviewClient{}, sessions, &fakeUIPusher{}))
	defer srv.Close()

	callTool(t, srv, "register", map[string]any{"pr_urls": []string{"https://github.com/o/r/pull/1"}, "session_id": "sess1"})

	regs, err := store.List(context.Background())
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(regs) != 1 {
		t.Fatalf("store.List() = %+v, want the registration to succeed for a live session", regs)
	}
}

func TestRegisterAcceptsArchivedSession(t *testing.T) {
	store := openTestStore(t)
	sessions := &fakeSessionValidator{classes: map[string]aoeclient.SessionClass{"sess1": aoeclient.SessionArchived}}
	srv := httptest.NewServer(NewHandler(store, &fakeGitHubReviewClient{}, sessions, &fakeUIPusher{}))
	defer srv.Close()

	callTool(t, srv, "register", map[string]any{"pr_urls": []string{"https://github.com/o/r/pull/1"}, "session_id": "sess1"})

	regs, err := store.List(context.Background())
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(regs) != 1 {
		t.Fatalf("store.List() = %+v, want the registration to succeed for an archived session (only Gone is rejected)", regs)
	}
}

func TestRegisterPropagatesSessionRefreshError(t *testing.T) {
	store := openTestStore(t)
	sessions := &fakeSessionValidator{refreshErr: errors.New("aoe list failed")}
	srv := httptest.NewServer(NewHandler(store, &fakeGitHubReviewClient{}, sessions, &fakeUIPusher{}))
	defer srv.Close()

	callToolExpectError(t, srv, "register", map[string]any{
		"pr_urls":    []string{"https://github.com/o/r/pull/1"},
		"session_id": "sess1",
	})
}

// TestRegisterSucceedsRegardlessOfAnotherSessionsDeadRegistration guards
// against the live bug this session's composite-key change ultimately
// fixed: a dead registration (e.g. one auto-stopped after a garbled
// session_id, or one its own session explicitly unregistered) used to
// permanently lock its pr_url away from ever being registered by anyone
// else, back when pr_url alone was the primary key. With the composite
// (pr_url, session_id) key, a new session's registration is always its own
// independent row — another session's dead (or live) row is simply
// irrelevant to it.
func TestRegisterSucceedsRegardlessOfAnotherSessionsDeadRegistration(t *testing.T) {
	store := openTestStore(t)
	srv := httptest.NewServer(NewHandler(store, &fakeGitHubReviewClient{}, &fakeSessionValidator{}, &fakeUIPusher{}))
	defer srv.Close()
	ctx := context.Background()

	callTool(t, srv, "register", map[string]any{"pr_urls": []string{"https://github.com/o/r/pull/1"}, "session_id": "sess-dead"})
	if _, err := store.SetStatusOwnedBy(ctx, "https://github.com/o/r/pull/1", "sess-dead", registry.StatusStopped); err != nil {
		t.Fatalf("SetStatusOwnedBy() error = %v", err)
	}

	callTool(t, srv, "register", map[string]any{"pr_urls": []string{"https://github.com/o/r/pull/1"}, "session_id": "sess-new"})

	regs, err := store.List(ctx)
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(regs) != 2 {
		t.Fatalf("store.List() = %+v, want 2 (sess-dead's stopped row untouched, sess-new's own new row)", regs)
	}
	byID := map[string]registry.Registration{regs[0].SessionID: regs[0], regs[1].SessionID: regs[1]}
	if byID["sess-dead"].Status != registry.StatusStopped {
		t.Errorf("sess-dead status = %q, want %q", byID["sess-dead"].Status, registry.StatusStopped)
	}
	if byID["sess-new"].Status != registry.StatusWatching {
		t.Errorf("sess-new status = %q, want %q", byID["sess-new"].Status, registry.StatusWatching)
	}
}
