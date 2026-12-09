package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

type glabCalls struct {
	config  map[string]string
	failing map[string]error
	calls   []string
}

func (g *glabCalls) run(_ context.Context, name string, args ...string) (string, error) {
	call := name + " " + strings.Join(args, " ")
	g.calls = append(g.calls, call)
	for needle, err := range g.failing {
		if strings.Contains(call, needle) {
			return "", err
		}
	}
	if len(args) >= 3 && args[0] == "config" && args[1] == "get" {
		return g.config[args[2]], nil
	}
	return "", nil
}

func TestGlabTokenRefreshesAnOAuthTokenThatIsAboutToExpire(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	for name, tc := range map[string]struct {
		config  map[string]string
		failing map[string]error
		refresh bool
	}{
		"personal access token": {config: map[string]string{"token": "pat"}},
		"oauth token with time left": {
			config:  map[string]string{"token": "tok", "is_oauth2": "true", "oauth2_expiry_date": now.Add(time.Hour).Format(time.RFC3339)},
			refresh: false,
		},
		"oauth token about to expire": {
			config:  map[string]string{"token": "tok", "is_oauth2": "true", "oauth2_expiry_date": now.Add(time.Minute).Format(time.RFC3339)},
			refresh: true,
		},
		"oauth token already expired": {
			config:  map[string]string{"token": "tok", "is_oauth2": "true", "oauth2_expiry_date": now.Add(-time.Hour).Format(time.RFC3339)},
			refresh: true,
		},
		"oauth token without a readable expiry": {
			config:  map[string]string{"token": "tok", "is_oauth2": "true", "oauth2_expiry_date": "soon"},
			refresh: true,
		},
		"refresh that fails": {
			config:  map[string]string{"token": "tok", "is_oauth2": "true", "oauth2_expiry_date": now.Add(-time.Hour).Format(time.RFC3339)},
			failing: map[string]error{"glab api": errors.New("offline")},
			refresh: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := &glabCalls{config: tc.config, failing: tc.failing}
			got, err := newGlabTokenFunc(g.run, func() time.Time { return now })(t.Context(), "gitlab.example.com")
			if err != nil || got != tc.config["token"] {
				t.Fatalf("token = %q, %v, want %q", got, err, tc.config["token"])
			}
			refreshed := slices.Contains(g.calls, "glab api --hostname gitlab.example.com user")
			if refreshed != tc.refresh {
				t.Errorf("refreshed = %v, want %v (calls %q)", refreshed, tc.refresh, g.calls)
			}
			if tc.refresh && !strings.HasPrefix(g.calls[len(g.calls)-1], "glab config get token") {
				t.Errorf("calls %q: the token must be read after the refresh", g.calls)
			}
		})
	}
}
