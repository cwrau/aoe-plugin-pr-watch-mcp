package provider

import (
	"context"
	"encoding/json"
	"fmt"
)

const githubRollupContextsQuery = `query($owner: String!, $repo: String!, $number: Int!, $after: String) {
  repository(owner: $owner, name: $repo) {
    pullRequest(number: $number) {
      commits(last: 1) { nodes { commit { oid statusCheckRollup { contexts(first: 100, after: $after) {
        pageInfo { hasNextPage endCursor }
        nodes {
          __typename
          ... on CheckRun { status conclusion isRequired(pullRequestNumber: $number) }
          ... on StatusContext { state isRequired(pullRequestNumber: $number) }
        }
      } } } } }
    }
  }
  rateLimit { limit remaining resetAt cost }
}`

const githubRollupMaxPages = 10

type githubRollupRepository struct {
	PullRequest struct {
		Commits struct {
			Nodes []struct {
				Commit struct {
					Oid               string `json:"oid"`
					StatusCheckRollup *struct {
						Contexts struct {
							PageInfo struct {
								HasNextPage bool   `json:"hasNextPage"`
								EndCursor   string `json:"endCursor"`
							} `json:"pageInfo"`
							Nodes []githubRollupContext `json:"nodes"`
						} `json:"contexts"`
					} `json:"statusCheckRollup"`
				} `json:"commit"`
			} `json:"nodes"`
		} `json:"commits"`
	} `json:"pullRequest"`
}

type githubRollupContext struct {
	Typename   string `json:"__typename"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	State      string `json:"state"`
	IsRequired bool   `json:"isRequired"`
}

type githubRollupTally struct {
	failed, cancelled, pending, requiredCancelled bool
}

func (t *githubRollupTally) add(c githubRollupContext) {
	if c.Typename == "StatusContext" {
		switch c.State {
		case "SUCCESS":
		case "PENDING", "EXPECTED":
			t.pending = true
		default:
			t.failed = true
		}
		return
	}
	if c.Status != "COMPLETED" {
		t.pending = true
		return
	}
	switch c.Conclusion {
	case "SUCCESS", "NEUTRAL", "SKIPPED":
	case "CANCELLED":
		t.cancelled = true
		t.requiredCancelled = t.requiredCancelled || c.IsRequired
	default:
		t.failed = true
	}
}

func (t githubRollupTally) bucket() string {
	switch {
	case t.failed || t.requiredCancelled || !t.cancelled:
		return "failure"
	case t.pending:
		return "pending"
	default:
		return "success"
	}
}

func (c *GitHubChecker) judgeFailedRollup(ctx context.Context, owner, repo string, number int, headSHA string) (bucket string, budget RateBudget, cost int, err error) {
	var tally githubRollupTally
	variables := map[string]any{"owner": owner, "repo": repo, "number": number}
	for range githubRollupMaxPages {
		resp, err := c.queryBatchGraphQL(ctx, githubBatchQuery{query: githubRollupContextsQuery, variables: variables})
		if err != nil {
			return "", budget, cost, err
		}
		budget, cost = resp.rateLimit(), cost+resp.queryCost()
		var repository githubRollupRepository
		if raw := resp.Data["repository"]; len(raw) > 0 {
			if err := json.Unmarshal(raw, &repository); err != nil {
				return "", budget, cost, fmt.Errorf("decode github check contexts: %w", err)
			}
		}
		commits := repository.PullRequest.Commits.Nodes
		if len(commits) == 0 || commits[0].Commit.Oid != headSHA || commits[0].Commit.StatusCheckRollup == nil {
			return "failure", budget, cost, nil
		}
		page := commits[0].Commit.StatusCheckRollup.Contexts
		for _, node := range page.Nodes {
			tally.add(node)
		}
		if !page.PageInfo.HasNextPage {
			return tally.bucket(), budget, cost, nil
		}
		variables["after"] = page.PageInfo.EndCursor
	}
	return "failure", budget, cost, nil
}
