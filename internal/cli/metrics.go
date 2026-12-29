package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"time"

	"github.com/sbraznikov/istari/internal/store"
)

type ticketMetrics struct {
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

func renderMetrics(out io.Writer, opts *Options, events []store.Event) error {
	m := ticketMetrics{HoldSeconds: map[string]float64{}}
	starts := map[string]time.Time{}
	seen := map[string]bool{}
	var held time.Time
	for _, e := range events {
		switch e.Type {
		case "run.started", "run.exited", "check.ended", "ticket.hold_set", "ticket.hold_cleared", "ticket.transitioned":
		default:
			continue
		}
		var p struct {
			Retry                                bool
			Run, Task, Result, Reuse, Reason, To string
			Took                                 float64
			Usage                                struct {
				Cost float64 `json:"cost_usd"`
			}
		}
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			return fmt.Errorf("metrics: event %s: %w", e.Cursor, err)
		}
		switch e.Type {
		case "run.started":
			m.Runs++
			if seen[p.Task] && p.Task != "" {
				m.RepeatedTasks++
			}
			seen[p.Task] = true
			starts[p.Run] = e.At
		case "run.exited":
			if start, ok := starts[p.Run]; ok {
				m.RunSeconds += e.At.Sub(start).Seconds()
				delete(starts, p.Run)
			}
			m.Cost += p.Usage.Cost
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
	if opts.JSON {
		return json.NewEncoder(out).Encode(m)
	}
	_, err := fmt.Fprintf(out, "Runs %d (repeated tasks %d), %.1f s, $%.2f\nChecks %d (green %d, red %d, canceled %d, skipped %d, reused %d, timeout retries %d), %.1f s\nQuestions %d, closed holds (s) %v, open hold %s\n", m.Runs, m.RepeatedTasks, m.RunSeconds, m.Cost, m.Checks, m.Green, m.Red, m.Canceled, m.Skipped, m.Reused, m.TimeoutRetries, m.CheckSeconds, m.Questions, m.HoldSeconds, orDash(m.OpenHold))
	return err
}
