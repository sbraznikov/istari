package core_test

import (
	"strings"
	"testing"

	"github.com/sbraznikov/istari/internal/core"
)

func TestEachTicketStateHasALegendText(t *testing.T) {
	t.Parallel()
	for _, s := range core.States() {
		if core.StateText(s) == "" {
			t.Errorf("state %q has no legend text", s)
		}
	}
}

func TestEachHoldHasALegendTextThatNamesWhoClearsIt(t *testing.T) {
	t.Parallel()
	for _, r := range core.HoldReasons() {
		text := core.HoldText(r)
		who := "system"
		if core.HumanHold(r) {
			who = "human"
		}
		if !strings.Contains(text, who) {
			t.Errorf("hold %q has the legend text %q, want a text that names the %s as who clears it", r, text, who)
		}
	}
}
