package provider

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func checkRun(status, conclusion string, required bool) map[string]any {
	return map[string]any{"__typename": "CheckRun", "status": status, "conclusion": conclusion, "isRequired": required}
}

func statusContext(state string, required bool) map[string]any {
	return map[string]any{"__typename": "StatusContext", "state": state, "isRequired": required}
}

type rollupCase struct {
	pages       [][]map[string]any
	runs        []map[string]any
	head        string
	followUpErr bool
}

func checkRollup(t *testing.T, rollup string, tc rollupCase) (results map[string]CheckResult, budgets GitHubBudgets, followUps int) {
	t.Helper()
	if tc.head == "" {
		tc.head = "deadbeef"
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/graphql", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		if !strings.Contains(string(body), "isRequired") {
			_, _ = w.Write([]byte(strings.Replace(graphqlPendingRollupBody, `"state": "PENDING"`, `"state": "`+rollup+`"`, 1)))
			return
		}
		page := followUps
		followUps++
		if tc.followUpErr {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		var req struct {
			Variables struct {
				After *string `json:"after"`
			} `json:"variables"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			t.Errorf("follow-up request: %v", err)
		}
		if (page == 0) != (req.Variables.After == nil) {
			t.Errorf("page %d asked with cursor %v", page, req.Variables.After)
		}
		nodes := []map[string]any{}
		if page < len(tc.pages) {
			nodes = tc.pages[page]
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
			"repository": map[string]any{"pullRequest": map[string]any{"commits": map[string]any{"nodes": []any{map[string]any{"commit": map[string]any{
				"oid": tc.head,
				"statusCheckRollup": map[string]any{"contexts": map[string]any{
					"pageInfo": map[string]any{"hasNextPage": page+1 < len(tc.pages), "endCursor": "next"},
					"nodes":    nodes,
				}},
			}}}}}},
			"rateLimit": map[string]any{"limit": 5000, "remaining": 4000, "resetAt": "2026-09-20T23:00:00Z", "cost": 1},
		}})
	})
	mux.HandleFunc("/repos/o/r/actions/runs", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"workflow_runs": tc.runs})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := &GitHubChecker{HTTPClient: srv.Client(), Token: "test-token", BaseURL: srv.URL}
	results, budgets, err := c.CheckBatch(t.Context(), []string{"https://github.com/o/r/pull/1"})
	if err != nil {
		t.Fatalf("CheckBatch() error = %v", err)
	}
	return results, budgets, followUps
}

func TestGitHubCheckerJudgesAFailedRollupByItsChecks(t *testing.T) {
	cancelled := checkRun("COMPLETED", "CANCELLED", false)
	passed := checkRun("COMPLETED", "SUCCESS", true)
	for name, tc := range map[string]struct {
		in   rollupCase
		want string
	}{
		"still running beside a cancelled optional check": {rollupCase{pages: [][]map[string]any{{
			checkRun("IN_PROGRESS", "", true), cancelled, checkRun("COMPLETED", "NEUTRAL", false),
		}}}, "pending"},
		"only a cancelled optional check left": {rollupCase{pages: [][]map[string]any{{
			passed, cancelled, checkRun("COMPLETED", "SKIPPED", false), statusContext("SUCCESS", false),
		}}}, "success"},
		"a cancelled required check": {rollupCase{pages: [][]map[string]any{{passed, checkRun("COMPLETED", "CANCELLED", true)}}}, "failure"},
		"a cancelled required check while others run": {rollupCase{pages: [][]map[string]any{{
			checkRun("IN_PROGRESS", "", true), checkRun("COMPLETED", "CANCELLED", true),
		}}}, "failure"},
		"a cancelled required check on a later page":     {rollupCase{pages: [][]map[string]any{{passed}, {checkRun("COMPLETED", "CANCELLED", true)}}}, "failure"},
		"a cancelled required check beside a queued run": {rollupCase{pages: [][]map[string]any{{checkRun("COMPLETED", "CANCELLED", true)}}, runs: []map[string]any{{"name": "Tests", "status": "queued"}}}, "failure"},
		"an expected required status":                    {rollupCase{pages: [][]map[string]any{{cancelled, statusContext("EXPECTED", true)}}}, "pending"},
		"a pending optional status":                      {rollupCase{pages: [][]map[string]any{{cancelled, statusContext("PENDING", false)}}}, "pending"},
		"a failed check run":                             {rollupCase{pages: [][]map[string]any{{cancelled, checkRun("COMPLETED", "FAILURE", false)}}}, "failure"},
		"a timed out check run":                          {rollupCase{pages: [][]map[string]any{{cancelled, checkRun("COMPLETED", "TIMED_OUT", false)}}}, "failure"},
		"an unknown conclusion":                          {rollupCase{pages: [][]map[string]any{{cancelled, checkRun("COMPLETED", "STALE", false)}}}, "failure"},
		"a failed status":                                {rollupCase{pages: [][]map[string]any{{cancelled, statusContext("FAILURE", false)}}}, "failure"},
		"an errored status":                              {rollupCase{pages: [][]map[string]any{{cancelled, statusContext("ERROR", false)}}}, "failure"},
		"nothing cancelled explains it":                  {rollupCase{pages: [][]map[string]any{{passed}}}, "failure"},
		"a failure on a later page":                      {rollupCase{pages: [][]map[string]any{{cancelled}, {checkRun("COMPLETED", "FAILURE", false)}}}, "failure"},
		"all pages without a failure":                    {rollupCase{pages: [][]map[string]any{{cancelled}, {passed}}}, "success"},
		"checks of a newer head":                         {rollupCase{head: "cafe", pages: [][]map[string]any{{cancelled}}}, "failure"},
		"a failed workflow run":                          {rollupCase{pages: [][]map[string]any{{cancelled}}, runs: []map[string]any{{"name": "build", "status": "completed", "conclusion": "startup_failure"}}}, "failure"},
		"a workflow run without a check":                 {rollupCase{pages: [][]map[string]any{{cancelled}}, runs: []map[string]any{{"name": "Tests", "status": "queued"}}}, "pending"},
		"a cancelled workflow run":                       {rollupCase{pages: [][]map[string]any{{cancelled}}, runs: []map[string]any{{"name": "CodeQL", "status": "completed", "conclusion": "cancelled"}}}, "success"},
		"a workflow run awaiting approval":               {rollupCase{pages: [][]map[string]any{{cancelled}}, runs: []map[string]any{{"name": "Tests", "status": "completed", "conclusion": "action_required"}}}, "failure"},
	} {
		t.Run(name, func(t *testing.T) {
			results, _, _ := checkRollup(t, "FAILURE", tc.in)
			if got := results["https://github.com/o/r/pull/1"].CIBucket; got != tc.want {
				t.Errorf("CIBucket = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestGitHubCheckerAsksForChecksOnlyWhenTheRollupFailed(t *testing.T) {
	for _, rollup := range []string{"SUCCESS", "PENDING"} {
		if _, _, followUps := checkRollup(t, rollup, rollupCase{}); followUps != 0 {
			t.Errorf("rollup %s made %d follow-up requests", rollup, followUps)
		}
	}
	_, budgets, followUps := checkRollup(t, "FAILURE", rollupCase{pages: [][]map[string]any{{checkRun("COMPLETED", "CANCELLED", false)}}})
	if followUps != 1 || budgets.GraphQL.Remaining != 4000 {
		t.Errorf("followUps = %d, budget = %+v, want one request counted against the budget", followUps, budgets.GraphQL)
	}
}

func TestGitHubCheckerSkipsAPRWhoseChecksCannotBeRead(t *testing.T) {
	results, _, _ := checkRollup(t, "FAILURE", rollupCase{followUpErr: true})
	if len(results) != 0 {
		t.Errorf("results = %+v, want the PR left out rather than reported as failing", results)
	}
}
