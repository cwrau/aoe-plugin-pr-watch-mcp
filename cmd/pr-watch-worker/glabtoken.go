package main

import (
	"context"
	"time"
)

type commandRunner func(ctx context.Context, name string, args ...string) (string, error)

const oauthRefreshWindow = 2 * time.Minute

func newGlabTokenFunc(run commandRunner, now func() time.Time) func(ctx context.Context, host string) (string, error) {
	return func(ctx context.Context, host string) (string, error) {
		if isOAuthExpiring(ctx, run, host, now()) {
			_, _ = run(ctx, "glab", "api", "--hostname", host, "user")
		}
		return run(ctx, "glab", "config", "get", "token", "--host", host)
	}
}

func isOAuthExpiring(ctx context.Context, run commandRunner, host string, now time.Time) bool {
	if oauth, err := run(ctx, "glab", "config", "get", "is_oauth2", "--host", host); err != nil || oauth != "true" {
		return false
	}
	raw, err := run(ctx, "glab", "config", "get", "oauth2_expiry_date", "--host", host)
	if err != nil {
		return true
	}
	expiry, err := time.Parse(time.RFC3339, raw)
	return err != nil || expiry.Sub(now) < oauthRefreshWindow
}
