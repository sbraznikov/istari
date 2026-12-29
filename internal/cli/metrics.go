package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"time"

	"github.com/sbraznikov/istari/internal/runner"
	"github.com/sbraznikov/istari/internal/store"
)

type ticketMetrics struct {
	Partial        bool               `json:"partial_history"`
	TimeoutRetries int                `json:"timeout_retries"`
	Runs           int                `json:"runs"`
	RepeatedTasks  int                `json:"repeated_tasks"`
	RunSeconds     float64            `json:"run_seconds"`
	Cost           float64            `json:"cost_usd"`
	Checks         int                `json:"checks"`
	Green          int                `json:"green"`
	Red            int                `json:"red"`
	Canceled       int                `json:"canceled"`
	Skipped        int                `json:"skipped"`
	Reused         int                `json:"reused"`
	CheckSeconds   float64            `json:"check_seconds"`
	Questions      int                `json:"questions"`
	HoldSeconds    map[string]float64 `json:"closed_hold_seconds"`
	OpenHold       string             `json:"open_hold,omitempty"`
}

func renderMetrics(out io.Writer, opts *Options, events []store.Event, runs []runner.Run, f store.Filter) error {
	m := ticketMetrics{HoldSeconds: map[string]float64{}}
	starts := map[string]bool{}
	ends := map[string]bool{}
	saved := map[string]bool{}
	for _, r := range runs {
		if r.Ticket == f.Ticket && (f.Project == "" || r.Project == f.Project) {
			saved[r.ID] = true
		}
	}
	seen := map[string]bool{}
	var held time.Time
	for _, e := range events {
		switch e.Type {
		case "run.started", "run.exited", "check.ended", "ticket.hold_set", "ticket.hold_cleared", "ticket.transitioned":
		default:
			continue
		}
		var p struct {
			Retry                          bool
			Run, Result, Reuse, Reason, To string
			Took                           float64
		}
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			return fmt.Errorf("metrics: event %s: %w", e.Cursor, err)
		}
		switch e.Type {
		case "run.started", "run.exited":
			if p.Run == "" {
				m.Partial = true
				continue
			}
			if e.Type == "run.started" {
				starts[p.Run] = true
			} else {
				ends[p.Run] = true
			}
			if _, ok := saved[p.Run]; !ok {
				m.Partial = true
			}
		case "check.ended":
			if p.Retry {
				m.TimeoutRetries++
			}
			m.Checks++
			m.CheckSeconds += p.Took
			if p.Reuse != "" {
				m.Reused++
			}
			switch p.Result {
			case "green":
				m.Green++
			case "red":
				m.Red++
			case "skipped":
				m.Skipped++
			case "canceled":
				m.Canceled++
			}
		case "ticket.hold_set", "ticket.hold_cleared", "ticket.transitioned":
			if e.Type == "ticket.transitioned" && p.To != "done" && p.To != "canceled" {
				continue
			}
			if m.OpenHold != "" {
				m.HoldSeconds[m.OpenHold] += e.At.Sub(held).Seconds()
				m.OpenHold = ""
			}
			if e.Type == "ticket.hold_set" {
				m.OpenHold = p.Reason
				held = e.At
				if p.Reason == "needs_input" {
					m.Questions++
				}
			}
		}
	}
	// Use the saved record once, even if both lifecycle events remain.
	for _, r := range runs {
		if _, ok := saved[r.ID]; !ok {
			continue
		}
		delete(saved, r.ID)
		m.Runs++
		if seen[r.Task] && r.Task != "" {
			m.RepeatedTasks++
		}
		seen[r.Task] = true
		if !starts[r.ID] || (!r.Ended.IsZero() && !ends[r.ID]) || (r.Ended.IsZero() && ends[r.ID]) {
			m.Partial = true
		}
		if !r.Ended.IsZero() {
			if r.Started.IsZero() || r.Ended.Before(r.Started) {
				m.Partial = true
			} else {
				m.RunSeconds += r.Ended.Sub(r.Started).Seconds()
			}
		}
		m.Cost += r.Usage.CostUSD
	}
	if opts.JSON {
		return json.NewEncoder(out).Encode(m)
	}
	if m.Partial {
		if _, err := fmt.Fprintln(out, "Incomplete event history. Check and hold totals can be incomplete."); err != nil {
			return err
		}
	}
	_, err := fmt.Fprintf(out, "Runs %d (repeated tasks %d), %.1f s, $%.2f\nChecks %d (green %d, red %d, canceled %d, skipped %d, reused %d, timeout retries %d), %.1f s\nQuestions %d, closed holds (s) %v, open hold %s\n", m.Runs, m.RepeatedTasks, m.RunSeconds, m.Cost, m.Checks, m.Green, m.Red, m.Canceled, m.Skipped, m.Reused, m.TimeoutRetries, m.CheckSeconds, m.Questions, m.HoldSeconds, orDash(m.OpenHold))
	return err
}
