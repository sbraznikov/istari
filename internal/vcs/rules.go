package vcs

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
)

// BranchRules are the rules of a repository's default branch that require a
// human review before a merge (spec section 11: in auto mode they must let
// the istari app merge without one).
type BranchRules struct {
	Branch  string
	Reviews []ReviewRule
}

// ReviewRule is one rule that requires approving reviews: the classic branch
// protection or a ruleset, and who may merge without the reviews.
type ReviewRule struct {
	Source     string  // "branch protection" or `ruleset "<name>"`
	Approvals  int     // approving reviews required
	CodeOwners bool    // a code owner's review required
	BypassApps []int64 // the GitHub Apps that may merge without the reviews
}

// BranchRules reads the review rules of the repository's default branch:
// its classic protection and the rulesets that apply to it. A rule that
// requires neither an approving review nor a code owner's is left out.
func (c *Client) BranchRules(ctx context.Context, repo string) (BranchRules, error) {
	var r struct {
		DefaultBranch string `json:"default_branch"`
	}
	if err := c.do(ctx, repo, http.MethodGet, "/repos/"+repo, nil, &r); err != nil {
		return BranchRules{}, err
	}
	return c.BranchRulesFor(ctx, repo, r.DefaultBranch)
}

// BranchRulesFor checks protection on the specified target.
func (c *Client) BranchRulesFor(ctx context.Context, repo, target string) (BranchRules, error) {
	out := BranchRules{Branch: target}
	branch := url.PathEscape(target)
	var p struct {
		Reviews *struct {
			Approvals  int  `json:"required_approving_review_count"`
			CodeOwners bool `json:"require_code_owner_reviews"`
			Bypass     struct {
				Apps []struct {
					ID int64 `json:"id"`
				} `json:"apps"`
			} `json:"bypass_pull_request_allowances"`
		} `json:"required_pull_request_reviews"`
	}
	err := c.do(ctx, repo, http.MethodGet, fmt.Sprintf("/repos/%s/branches/%s/protection", repo, branch), nil, &p)
	switch {
	case status(err) == http.StatusNotFound: // not protected
	case err != nil:
		return BranchRules{}, err
	case p.Reviews != nil && (p.Reviews.Approvals > 0 || p.Reviews.CodeOwners):
		rule := ReviewRule{Source: "branch protection", Approvals: p.Reviews.Approvals, CodeOwners: p.Reviews.CodeOwners}
		for _, a := range p.Reviews.Bypass.Apps {
			rule.BypassApps = append(rule.BypassApps, a.ID)
		}
		out.Reviews = append(out.Reviews, rule)
	}
	var rules []struct {
		Type       string `json:"type"`
		Ruleset    int64  `json:"ruleset_id"`
		Parameters struct {
			Approvals  int  `json:"required_approving_review_count"`
			CodeOwners bool `json:"require_code_owner_review"`
		} `json:"parameters"`
	}
	if err := c.do(ctx, repo, http.MethodGet, fmt.Sprintf("/repos/%s/rules/branches/%s?per_page=100", repo, branch), nil, &rules); err != nil {
		return BranchRules{}, err
	}
	for _, rl := range rules {
		if rl.Type != "pull_request" || rl.Parameters.Approvals == 0 && !rl.Parameters.CodeOwners {
			continue
		}
		var rs struct {
			Name   string `json:"name"`
			Bypass []struct {
				ID   int64  `json:"actor_id"`
				Type string `json:"actor_type"`
			} `json:"bypass_actors"`
		}
		if err := c.do(ctx, repo, http.MethodGet, fmt.Sprintf("/repos/%s/rulesets/%d", repo, rl.Ruleset), nil, &rs); err != nil {
			return BranchRules{}, err
		}
		rule := ReviewRule{Source: fmt.Sprintf("ruleset %q", rs.Name), Approvals: rl.Parameters.Approvals, CodeOwners: rl.Parameters.CodeOwners}
		for _, a := range rs.Bypass {
			if a.Type == "Integration" {
				rule.BypassApps = append(rule.BypassApps, a.ID)
			}
		}
		out.Reviews = append(out.Reviews, rule)
	}
	return out, nil
}
