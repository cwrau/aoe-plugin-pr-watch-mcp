package provider

import (
	"strings"
	"testing"
	"time"
)

func TestGitHubReportsWhenThePRWasCreated(t *testing.T) {
	if !strings.Contains(githubPullRequestFieldsQuery, "\n      createdAt\n") {
		t.Error("the batch query does not ask for createdAt")
	}
	got := buildCheckResult(githubPullRequestFields{State: "OPEN", CreatedAt: "2026-05-29T08:00:00Z"})
	if want := time.Date(2026, 5, 29, 8, 0, 0, 0, time.UTC); !got.CreatedAt.Equal(want) {
		t.Errorf("CreatedAt = %v, want %v", got.CreatedAt, want)
	}
}
