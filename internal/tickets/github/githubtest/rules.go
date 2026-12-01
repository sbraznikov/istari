package githubtest

import (
	"net/http"
	"slices"
	"strconv"
)

// Protection is the classic protection of a branch: the approving reviews a
// pull request needs and who may merge without them.
type Protection struct {
	Approvals   int
	CodeOwners  bool
	BypassApps  []int64 // GitHub App ids
	BypassUsers []string
}

// Ruleset is a repository ruleset with a pull request rule on one branch.
type Ruleset struct {
	ID         int64
	Name       string
	Branch     string
	Approvals  int
	CodeOwners bool
	BypassApps []int64 // GitHub App ids, as bypass actors of type Integration
}

// ProtectBranch sets the classic protection of a branch.
func (s *Server) ProtectBranch(branch string, p Protection) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.protection[branch] = p
}

// AddRuleset adds a ruleset of the repository.
func (s *Server) AddRuleset(r Ruleset) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rulesets = append(s.rulesets, r)
}

func (s *Server) getRepo(w http.ResponseWriter, _ *http.Request) {
	s.write(w, http.StatusOK, map[string]any{"full_name": Repo, "default_branch": "main"})
}

func (s *Server) branchProtection(w http.ResponseWriter, r *http.Request) {
	p, ok := s.protection[r.PathValue("branch")]
	if !ok {
		s.write(w, http.StatusNotFound, map[string]string{"message": "Branch not protected"})
		return
	}
	apps := []map[string]any{}
	for _, id := range p.BypassApps {
		apps = append(apps, map[string]any{"id": id, "slug": "app-" + strconv.FormatInt(id, 10)})
	}
	users := []map[string]any{}
	for _, login := range p.BypassUsers {
		users = append(users, map[string]any{"login": login})
	}
	s.write(w, http.StatusOK, map[string]any{"required_pull_request_reviews": map[string]any{
		"required_approving_review_count": p.Approvals, "require_code_owner_reviews": p.CodeOwners,
		"bypass_pull_request_allowances": map[string]any{"apps": apps, "users": users, "teams": []any{}},
	}})
}

// branchRules lists the rules of the rulesets on a branch, as GitHub's
// /rules/branches/{branch} does.
func (s *Server) branchRules(w http.ResponseWriter, r *http.Request) {
	rules := []map[string]any{}
	for _, rs := range s.rulesets {
		if rs.Branch != r.PathValue("branch") {
			continue
		}
		rules = append(rules, map[string]any{"type": "pull_request", "ruleset_id": rs.ID, "ruleset_source_type": "Repository", "ruleset_source": Repo,
			"parameters": map[string]any{"required_approving_review_count": rs.Approvals, "require_code_owner_review": rs.CodeOwners}})
	}
	s.write(w, http.StatusOK, rules)
}

func (s *Server) getRuleset(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	i := slices.IndexFunc(s.rulesets, func(rs Ruleset) bool { return rs.ID == id })
	if i < 0 {
		s.write(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	actors := []map[string]any{}
	for _, app := range s.rulesets[i].BypassApps {
		actors = append(actors, map[string]any{"actor_id": app, "actor_type": "Integration", "bypass_mode": "always"})
	}
	s.write(w, http.StatusOK, map[string]any{"id": id, "name": s.rulesets[i].Name, "enforcement": "active", "bypass_actors": actors})
}
