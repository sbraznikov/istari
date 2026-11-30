package harness_test

import (
	"maps"
	"testing"

	"github.com/sbraznikov/istari/internal/harness"
)

func TestTwoAdaptersRegisteredInEitherOrderGiveTheSameProfiles(t *testing.T) {
	t.Parallel()
	alpha := map[string]harness.Profile{
		"planner":  {Harness: "alpha", Model: "alpha-large"},
		"reviewer": {Harness: "alpha", Model: "alpha-small"},
	}
	beta := map[string]harness.Profile{
		"planner":     {Harness: "beta", Model: "beta-large"},
		"implementer": {Harness: "beta", Model: "beta-code"},
	}
	// For a role that both give, the harness first by name wins (spec 7.2).
	want := map[string]harness.Profile{
		"planner":     {Harness: "alpha", Model: "alpha-large"},
		"reviewer":    {Harness: "alpha", Model: "alpha-small"},
		"implementer": {Harness: "beta", Model: "beta-code"},
	}
	orders := map[string][]string{"alpha first": {"alpha", "beta"}, "beta first": {"beta", "alpha"}}
	for name, order := range orders {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := harness.NewRegistry()
			for _, h := range order {
				r.RegisterDefaults(h, map[string]map[string]harness.Profile{"alpha": alpha, "beta": beta}[h])
			}
			if got := r.Defaults(); !maps.EqualFunc(got, want, profileEqual) {
				t.Errorf("Defaults() = %v, want %v", got, want)
			}
		})
	}
}

func profileEqual(a, b harness.Profile) bool {
	return a.Harness == b.Harness && a.Model == b.Model
}
