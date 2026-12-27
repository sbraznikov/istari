package runner

import "github.com/sbraznikov/istari/internal/pipeline"

// checkPlan selects commands without Git operations. Callers supply source
// identities and own persistence (spec sections 7.7 and 12).
func checkPlan(checks pipeline.Checks, moment string) []pipeline.Check {
	var out []pipeline.Check
	_, full := checks.Get("full")
	for _, check := range checks.List {
		if check.RunsAt(moment) || (moment == pipeline.AtPR && check.Name == "test" && !full) {
			out = append(out, check)
		}
	}
	return out
}
