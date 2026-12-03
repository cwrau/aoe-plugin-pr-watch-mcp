package scheduler

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/cwrau/aoe-plugin-pr-watch-mcp/internal/provider"
	"github.com/cwrau/aoe-plugin-pr-watch-mcp/internal/registry"
)

const (
	pr1 = "https://github.com/o/r/pull/1"
	pr2 = "https://github.com/o/r/pull/2"
	pr3 = "https://github.com/o/r/pull/3"
)

func (st *subTest) snooze(rules ...SnoozeRule) (open func()) {
	closed := true
	st.sched.Snooze = func() []SnoozeRule { return rules }
	st.sched.RunGate = func(context.Context, string) (bool, error) { return !closed, nil }
	return func() { closed = false }
}

func gated(match ...string) SnoozeRule { return SnoozeRule{Match: match, Gate: "gate"} }

func (st *subTest) isWatched(url string) bool {
	st.t.Helper()
	reg, ok, err := st.store.Get(context.Background(), url, "sess1")
	if err != nil {
		st.t.Fatal(err)
	}
	return ok && reg.Status == registry.StatusWatching
}

func TestScanSkipsTheSearchWhileARuleCoversTheWholeScope(t *testing.T) {
	scope := func(kind, path string) func(*registry.Subscription) {
		return func(s *registry.Subscription) { s.ScopeKind, s.ScopePath = kind, path }
	}
	repo, org, platform := scope("repo", "o/r"), scope("org", "o"), scope("platform", "")
	for name, tc := range map[string]struct {
		sub      func(*registry.Subscription)
		rule     SnoozeRule
		searches int
	}{
		"catch-all":                    {repo, gated("*"), 0},
		"the host":                     {platform, gated("github.com/*"), 0},
		"the repo, with scheme":        {repo, gated("https://github.com/o/r/*"), 0},
		"the owner, other case":        {repo, gated("GitHub.com/O/*"), 0},
		"the org of an org scope":      {org, gated("github.com/o/*"), 0},
		"one of several patterns":      {repo, gated("gitlab.example.com/*", "github.com/*"), 0},
		"one PR of the repo":           {repo, gated(pr1), 1},
		"the repo URL without a star":  {repo, gated("github.com/o/r"), 1},
		"one org of a platform scope":  {platform, gated("github.com/o/*"), 1},
		"another host":                 {repo, gated("gitlab.example.com/*"), 1},
		"a rule with an exclusion":     {repo, SnoozeRule{Match: []string{"*"}, Exclude: []string{pr1}, Gate: "gate"}, 1},
		"a rule for the other persona": {repo, SnoozeRule{Match: []string{"*"}, Persona: registry.PersonaAuthor, Gate: "gate"}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			st := newSubTest(t, "alice")
			st.subscribe(tc.sub)
			st.snooze(tc.rule)
			st.scan()
			if len(st.gh.queries) != tc.searches {
				t.Errorf("searches = %d, want %d", len(st.gh.queries), tc.searches)
			}
		})
	}
}

func TestScanSkippedForSnoozeRetriesSoonAndKeepsTheFirstScanSilent(t *testing.T) {
	st := newSubTest(t, "alice")
	ctx := context.Background()
	id := st.subscribe(nil)
	st.gh.result.Matches = []provider.ScanMatch{ghMatch(1, "bob")}
	open := st.snooze(gated("*"))

	st.scan()
	sub, _, err := st.store.GetSubscription(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if sub.Scanned || st.isWatched(pr1) {
		t.Errorf("subscription = %+v, want nothing scanned while snoozed", sub)
	}
	if due, _ := st.store.DueSubscriptions(ctx, st.now.Add(SnoozeRecheckInterval-time.Second)); len(due) != 0 {
		t.Errorf("due before the recheck interval: %+v", due)
	}
	if due, _ := st.store.DueSubscriptions(ctx, st.now.Add(SnoozeRecheckInterval)); len(due) != 1 {
		t.Errorf("due after the recheck interval = %+v, want the subscription", due)
	}

	open()
	if sent := st.scan(); len(sent) != 0 || !st.isWatched(pr1) {
		t.Errorf("sent %q, watched %v, want the baseline registered silently", sent, st.isWatched(pr1))
	}
}

func TestScanHeldMatchesTakeNoPlaceUnderTheCap(t *testing.T) {
	st := newSubTest(t, "alice")
	st.subscribe(func(s *registry.Subscription) { s.MaxWatches = 1 })
	st.scan()
	st.snooze(gated(pr2))

	st.gh.result.Matches = []provider.ScanMatch{ghMatch(2, "bob"), ghMatch(3, "carol")}
	sent := st.scan()
	if len(sent) != 1 || !strings.Contains(sent[0], "o/r#3: MATCHED") || strings.Contains(sent[0], "#2") || strings.Contains(sent[0], "max_watches") {
		t.Errorf("sent %q, want only #3 announced and the held PR not counted as overflow", sent)
	}
	if st.isWatched(pr2) || !st.isWatched(pr3) {
		t.Errorf("watched #2 = %v, #3 = %v, want only #3", st.isWatched(pr2), st.isWatched(pr3))
	}
}

func TestScanAnnouncesAHeldMatchOnceTheGateOpens(t *testing.T) {
	st := newSubTest(t, "alice")
	st.subscribe(nil)
	st.scan()
	open := st.snooze(gated(pr2))
	st.gh.result.Matches = []provider.ScanMatch{ghMatch(2, "bob")}
	if sent := st.scan(); len(sent) != 0 || st.isWatched(pr2) {
		t.Fatalf("sent %q, watched %v, want the match held", sent, st.isWatched(pr2))
	}
	open()
	if sent := st.scan(); len(sent) != 1 || !strings.Contains(sent[0], "o/r#2: MATCHED") || !st.isWatched(pr2) {
		t.Errorf("sent %q, watched %v, want it announced and watched", sent, st.isWatched(pr2))
	}
}

func TestScanFirstPassRegistersSnoozedMatchesUnlessItWouldAnnounceThem(t *testing.T) {
	for _, report := range []bool{false, true} {
		st := newSubTest(t, "alice")
		st.subscribe(func(s *registry.Subscription) { s.ReportExisting = report })
		st.snooze(gated(pr1))
		st.gh.result.Matches = []provider.ScanMatch{ghMatch(1, "bob")}
		if sent := st.scan(); len(sent) != 0 {
			t.Errorf("report_existing %v: sent %q while snoozed", report, sent)
		}
		if got := st.isWatched(pr1); got == report {
			t.Errorf("report_existing %v: watched = %v, want a silent baseline registered and an announcement held", report, got)
		}
	}
}

func TestScanDoesNotReleaseASnoozedWatch(t *testing.T) {
	st := newSubTest(t, "alice")
	st.subscribe(func(s *registry.Subscription) { s.ReleaseWhenUnmatched = true })
	st.gh.result.Matches = []provider.ScanMatch{ghMatch(1, "bob")}
	st.scan()
	open := st.snooze(gated(pr1))
	st.gh.result.Matches = nil
	st.scan()
	if !st.isWatched(pr1) {
		t.Fatal("a snoozed watch was released")
	}
	open()
	st.scan()
	if st.isWatched(pr1) {
		t.Error("the watch was not released once the gate opened")
	}
}

func TestNotifyModeHoldsSnoozedMatchesUntilTheirGateOpens(t *testing.T) {
	st := newSubTest(t, "alice")
	ctx := context.Background()
	id := st.notifySub(nil)
	draft := ghMatch(1, "bob")
	draft.Draft = true
	st.gh.result.Matches = []provider.ScanMatch{draft, ghMatch(2, "bob")}
	st.scan()
	open := st.snooze(gated("github.com/o/r/pull/?"))

	st.gh.result.Matches = []provider.ScanMatch{ghMatch(1, "bob"), ghMatch(3, "carol")}
	st.gh.states = map[string]provider.PRState{pr2: {State: "merged"}}
	if sent := st.scan(); len(sent) != 0 || len(st.gh.stateCalls) != 0 {
		t.Fatalf("sent %q after %d state lookups, want everything held", sent, len(st.gh.stateCalls))
	}
	if tracked, _ := st.store.TrackedMatches(ctx, id); len(tracked) != 2 || !tracked[pr1] {
		t.Errorf("tracked = %v, want the state from before the snooze", tracked)
	}

	open()
	sent := strings.Join(st.scan(), "\n")
	for _, want := range []string{"o/r#1: READY_FOR_REVIEW", "o/r#2: MERGED", "o/r#3: MATCHED"} {
		if !strings.Contains(sent, want) {
			t.Errorf("sent %q, want %s", sent, want)
		}
	}
}
