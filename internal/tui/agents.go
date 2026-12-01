package tui

import (
	"fmt"
	"math"
	"strings"
	"time"
)

// AgentsData is the content of the Agents screen (spec section 10.1).
type AgentsData struct {
	// Slots are the agent slots, in the order of the config.
	Slots []Slot
}

// Slot is a profile and the run in it.
type Slot struct {
	Profile string
	// Run is the run in the slot; nil: the slot is free.
	Run *SlotRun
}

// SlotRun is a run in a slot.
type SlotRun struct {
	ID     string
	Ticket string
	Stage  string
	// Detail is the progress in the stage: "slice 3", "round 2 of 3".
	Detail  string
	Started time.Time
	// Lease is the length of the lease; LeaseUntil is when it runs out.
	Lease      time.Duration
	LeaseUntil time.Time
}

// spinner are the frames of the indicator of a working agent: the only
// motion on the screen (spec section 10.0).
var spinner = []rune("⣾⣽⣻⢿⡿⣟⣯⣷")

// leftWidth is the width of the left column at a terminal width: 56 of
// 160 columns, as in docs/tui/agents.png.
func leftWidth(width int) int { return (width - 6) * 37 / 100 }

// agentsBody is the body of the Agents screen in height lines.
func (m Model) agentsBody(height int) []string {
	lw := leftWidth(m.opts.Width)
	left := m.agentsPanel(lw)
	out := make([]string, height)
	for i := range out {
		line := m.st.space(lw)
		if i < len(left) {
			line = left[i]
		}
		out[i] = m.st.space(2) + line
	}
	return out
}

// agentsPanel is the Agents panel: a card per slot, the busy ones with two
// lines, the free ones dimmed.
func (m Model) agentsPanel(width int) []string {
	s := m.st
	inner := width - 4
	now := m.now()
	var content []string
	busy := 0
	for i, sl := range m.opts.Agents.Slots {
		if i > 0 {
			content = append(content, "")
		}
		r := sl.Run
		if r == nil {
			content = append(content, s.spread(s.fg(RoleTextDim).Render("○ "+sl.Profile), s.fg(RoleTextDim).Render("idle"), inner))
			continue
		}
		busy++
		color := RoleOK
		if r.Stage == "review" {
			color = RoleReview
		}
		frame := spinner[(m.frame+i)%len(spinner)]
		left := s.fg(color).Render(string(frame)) + s.space(1) + s.fg(RoleText).Bold(true).Render(sl.Profile)
		right := s.fg(RoleAccent).Render(r.Ticket) + s.space(2) + s.fg(RoleTextDim).Render(age(now.Sub(r.Started)))
		content = append(content, s.spread(left, right, inner))
		stage := r.Stage
		if r.Detail != "" {
			stage += " · " + r.Detail
		}
		content = append(content, s.spread(s.fg(RoleTextDim).Render("  "+stage), s.fg(RoleTextDim).Render("lease ")+m.leaseBar(r, now), inner))
	}
	counter := s.fg(RoleTextDim).Render(fmt.Sprintf("%d of %d busy", busy, len(m.opts.Agents.Slots)))
	return s.panel("Agents", counter, true, width, len(content)+2, content)
}

// leaseCells is the width of the lease bar.
const leaseCells = 8

// leaseBar is the remaining lease of r: filled cells "━" for the share
// left, so that it reads without color too (spec section 10.0). It is
// yellow under half the lease and red under a fifth.
func (m Model) leaseBar(r *SlotRun, now time.Time) string {
	share := 0.0
	if r.Lease > 0 {
		share = float64(r.LeaseUntil.Sub(now)) / float64(r.Lease)
	}
	filled := min(max(int(math.Round(share*leaseCells)), 0), leaseCells)
	color := RoleOK
	switch {
	case share < 0.2:
		color = RoleErr
	case share < 0.5:
		color = RoleWarn
	}
	return m.st.fg(color).Render(strings.Repeat("━", filled)) + m.st.fg(RoleBorder).Render(strings.Repeat("─", leaseCells-filled))
}

// age is a duration as the mockups show it: "40s", "12m", "3h".
func age(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
	return fmt.Sprintf("%dh", int(d.Hours()))
}
