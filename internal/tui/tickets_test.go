package tui_test

import (
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/tui"
)

// ticketsScreen is the TUI on the Tickets tab with the open tickets rows of
// the project billing, 160 columns wide and 30 lines high.
func ticketsScreen(t *testing.T, rows ...tui.TicketRow) tui.Model {
	t.Helper()
	st := billing()
	st.Tickets = rows
	return press(newModel(t, tui.Options{Profile: tui.ProfileNoColor, Projects: []tui.Status{st}, Height: 30}), "2")
}

// refRe matches a short ticket reference: service#210.
var refRe = regexp.MustCompile(`[a-z]+#[0-9]+`)

// tableRefs returns the first ticket reference of each table line of the
// view, from the line under the column titles on.
func tableRefs(m tui.Model) []string {
	var out []string
	table := false
	for _, l := range lines(m) {
		if strings.Contains(l, "TICKET") {
			table = true
			continue
		}
		if !table {
			continue
		}
		// The left panel ends before column 108.
		if left := []rune(l); len(left) > 108 {
			l = string(left[:108])
		}
		if ref := refRe.FindString(l); ref != "" {
			out = append(out, ref)
		}
	}
	return out
}

func TestTheTicketsTableIsSortedByPriorityThenOldestFirst(t *testing.T) {
	t.Parallel()
	m := ticketsScreen(t,
		tui.TicketRow{Ref: "gh:acme/service#1", Title: "Default priority, newer", State: "ready", Age: 2 * time.Hour},
		tui.TicketRow{Ref: "gh:acme/service#2", Title: "Urgent", Priority: "P0", State: "ready", Age: time.Hour},
		tui.TicketRow{Ref: "gh:acme/service#3", Title: "High, newer", Priority: "P1", State: "ready", Age: 5 * time.Hour},
		tui.TicketRow{Ref: "gh:acme/service#4", Title: "High, older", Priority: "P1", State: "ready", Age: 9 * time.Hour},
		tui.TicketRow{Ref: "gh:acme/service#5", Title: "Low", Priority: "P3", State: "ready", Age: 30 * time.Hour},
		tui.TicketRow{Ref: "gh:acme/service#6", Title: "Normal, older", Priority: "P2", State: "ready", Age: 3 * time.Hour},
	)
	want := []string{"service#2", "service#4", "service#3", "service#6", "service#1", "service#5"}
	if got := tableRefs(m); !slices.Equal(got, want) {
		t.Errorf("table order = %v, want %v", got, want)
	}
}

func TestTheTicketsTableHasTheColumnsOfTheMockup(t *testing.T) {
	t.Parallel()
	m := ticketsScreen(t, tui.TicketRow{
		Ref: "gh:acme/service#214", Size: "S", Title: "Export audit log", State: "ready", Age: 10 * time.Minute,
	})
	var header string
	for _, l := range lines(m) {
		if strings.Contains(l, "TICKET") {
			header = l
		}
	}
	re := regexp.MustCompile(`TICKET +SZ +TITLE +STAGE +HOLD +AGE +\$`)
	if !re.MatchString(header) {
		t.Errorf("column titles = %q, want TICKET SZ TITLE STAGE HOLD AGE $", header)
	}
	row := regexp.MustCompile(`service#214 +S +Export audit log +\S+ ready +— +10m +0\.00`)
	if view := strings.Join(lines(m), "\n"); !row.MatchString(view) {
		t.Errorf("the view has no row %q:\n%s", row, view)
	}
}
