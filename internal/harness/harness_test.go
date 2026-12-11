package harness_test

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/sbraznikov/istari/internal/harness"
	"github.com/sbraznikov/istari/internal/harness/harnesstest"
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

// The permissions of the reviewer in the default profiles of twoAdapters.
var (
	alphaReview = harness.Permissions{Commands: []harness.Command{{Words: "git log"}}}
	betaReview  = harness.Permissions{Files: []string{"/tmp/review.yaml"}, Commands: []harness.Command{{Words: "git diff"}}}
)

// twoAdapters returns a registry with the harnesses alpha and beta and their
// default profiles.
func twoAdapters(t *testing.T) *harness.Registry {
	t.Helper()
	r := harness.NewRegistry()
	r.Register(harnesstest.NewHookless("alpha"))
	r.Register(harnesstest.NewHookless("beta"))
	r.RegisterDefaults("alpha", map[string]harness.Profile{
		"planner":  {Harness: "alpha", Model: "alpha-large"},
		"reviewer": {Harness: "alpha", Model: "alpha-small", Permissions: alphaReview},
	})
	r.RegisterDefaults("beta", map[string]harness.Profile{
		"reviewer": {Harness: "beta", Model: "beta-large", Permissions: betaReview},
	})
	return r
}

func TestWithNoRoleSettingsTheProfilesAreTheDefaults(t *testing.T) {
	t.Parallel()
	r := twoAdapters(t)
	got, err := r.Profiles(nil)
	if err != nil {
		t.Fatalf("Profiles(nil): %v", err)
	}
	want := map[string]harness.Profile{
		"planner":  {Harness: "alpha", Model: "alpha-large"},
		"reviewer": {Harness: "alpha", Model: "alpha-small", Permissions: alphaReview},
	}
	if !maps.EqualFunc(got, want, profileEqual) {
		t.Errorf("Profiles(nil) = %v, want %v", got, want)
	}
}

func TestAConfiguredModelChangesTheModelOfItsRoleOnly(t *testing.T) {
	t.Parallel()
	r := twoAdapters(t)
	got, err := r.Profiles(map[string]harness.RoleSetting{"reviewer": {Model: "alpha-huge"}})
	if err != nil {
		t.Fatalf("Profiles: %v", err)
	}
	want := map[string]harness.Profile{
		"planner":  {Harness: "alpha", Model: "alpha-large"},
		"reviewer": {Harness: "alpha", Model: "alpha-huge", Permissions: alphaReview},
	}
	if !maps.EqualFunc(got, want, profileEqual) {
		t.Errorf("Profiles = %v, want %v", got, want)
	}
}

func TestAConfiguredHarnessGivesItsDefaultProfileOfTheRole(t *testing.T) {
	t.Parallel()
	r := twoAdapters(t)
	got, err := r.Profiles(map[string]harness.RoleSetting{"reviewer": {Harness: "beta"}})
	if err != nil {
		t.Fatalf("Profiles: %v", err)
	}
	if want := (harness.Profile{Harness: "beta", Model: "beta-large", Permissions: betaReview}); !profileEqual(got["reviewer"], want) {
		t.Errorf("reviewer profile = %v, want %v", got["reviewer"], want)
	}
}

func TestAConfiguredHarnessThatNoAdapterRegisteredIsRefusedWithTheRegisteredNames(t *testing.T) {
	t.Parallel()
	r := twoAdapters(t)
	_, err := r.Profiles(map[string]harness.RoleSetting{"planner": {Harness: "gamma"}})
	if err == nil {
		t.Fatal("Profiles with harness gamma succeeded, want an error")
	}
	for _, want := range []string{"roles.planner", `"gamma"`, "alpha, beta"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %s", err, want)
		}
	}
}

func TestARoleWithoutADefaultProfileOfItsHarnessIsRefused(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		settings map[string]harness.RoleSetting
		want     []string
	}{
		"a role no adapter knows":    {map[string]harness.RoleSetting{"tester": {Model: "m"}}, []string{"roles.tester", "planner, reviewer"}},
		"a harness without the role": {map[string]harness.RoleSetting{"planner": {Harness: "beta"}}, []string{"roles.planner", `"beta"`}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := twoAdapters(t).Profiles(tc.settings)
			if err == nil {
				t.Fatalf("Profiles(%v) succeeded, want an error", tc.settings)
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not name %s", err, want)
				}
			}
		})
	}
}

func profileEqual(a, b harness.Profile) bool {
	return a.Harness == b.Harness && a.Model == b.Model && a.ReasoningEffort == b.ReasoningEffort &&
		a.Permissions.WriteWorktree == b.Permissions.WriteWorktree &&
		slices.Equal(a.Permissions.Files, b.Permissions.Files) &&
		slices.Equal(a.Permissions.Commands, b.Permissions.Commands)
}

func TestAConfiguredReasoningEffortReachesTheRun(t *testing.T) {
	t.Parallel()
	r := harness.NewRegistry()
	r.RegisterDefaults("alpha", map[string]harness.Profile{"planner": {Harness: "alpha", Model: "model"}})
	profiles, err := r.Profiles(map[string]harness.RoleSetting{"planner": {ReasoningEffort: "medium"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := profiles["planner"].Apply(harness.RunSpec{}).ReasoningEffort; got != "medium" {
		t.Errorf("reasoning effort = %q, want medium", got)
	}
}
