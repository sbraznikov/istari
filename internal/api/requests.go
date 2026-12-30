package api

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/runner"
	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/journal"
)

func (s *Server) routeRequest(ctx context.Context, run runner.Run, r AskRequest) (journal.Entry, error) {
	invalid := func(msg string) (journal.Entry, error) {
		return journal.Entry{}, &core.Error{Code: core.CodeInvalidTicket, Message: msg}
	}
	ref, err := tickets.ParseRef(run.Ticket)
	if err != nil {
		return journal.Entry{}, err
	}
	p, err := s.engine.Load(ctx, ref.Repo)
	if err != nil {
		return journal.Entry{}, err
	}
	policy := p.Requests
	var cases *map[string]string
	if run.Role == "implementer" && (r.Kind == "owner" || r.Kind == "") {
		e, stop, err := s.collectCases(ctx, ref, run, &r)
		if stop {
			return e, err
		}
		cases = e.Cases
		if policy.Owner == "" && cases != nil {
			return s.questions.Route(ctx, run, journal.Entry{Text: r.Question + "\n" + r.Context, Cases: cases})
		}
	}
	if policy.Owner == "" {
		if r.Kind != "" {
			return invalid("configure [requests] before using --kind")
		}
		return s.questions.Ask(ctx, run, r.Question)
	}
	if r.Kind == "dependency" {
		tk, err := s.tickets.Get(ctx, run.Ticket)
		if err != nil {
			return journal.Entry{}, err
		}
		if tk.Hold == "waiting_dependency" && run.Yielded == "waiting_dependency "+r.Dependency {
			return journal.Entry{Kind: journal.Note, Text: run.Yielded}, nil
		}
		if !slices.Contains(tk.Needs, r.Dependency) || slices.Contains(tk.Soft, r.Dependency) || (tk.State != core.TicketInProgress && tk.State != core.TicketPlanning) || tk.Hold != "" {
			return invalid("use an existing hard dependency during implementation")
		}
		dep, err := s.tickets.Get(ctx, r.Dependency)
		if err != nil || dep.State.Finished() {
			return invalid("dependency must exist and be open")
		}
		if _, err = s.tickets.SetHold(ctx, run.Agent(), tk.Ref, "waiting_dependency"); err != nil {
			return journal.Entry{}, err
		}
		_, err = s.runs.Yield(ctx, run.ID, "waiting_dependency "+r.Dependency)
		return journal.Entry{Kind: journal.Note, Text: "waiting_dependency " + r.Dependency}, err
	}
	question := strings.TrimSpace(r.Question)
	if !strings.HasSuffix(question, "?") || strings.Count(question, "?") != 1 || strings.ContainsAny(question, "\r\n") || len([]rune(question)) > 200 || strings.TrimSpace(r.Context) == "" {
		return invalid("provide one short question ending in ? and --context")
	}
	ru := policy.Language == "ru"
	if strings.ContainsFunc(question, func(c rune) bool { return unicode.Is(unicode.Cyrillic, c) }) != ru {
		return invalid("use question language " + policy.Language)
	}
	e := journal.Entry{Cases: cases, Route: r.Kind, Text: question, Recipient: policy.Owner, Evidence: r.Context}
	switch r.Kind {
	case "owner":
		if len(r.Options) < 2 || r.Recommend < 1 || r.Recommend > len(r.Options) || strings.TrimSpace(r.Reason) == "" {
			return invalid("provide at least two --option values, a valid --recommend number and --reason")
		}
		e.Text += "\n" + r.Context
		for i, opt := range r.Options {
			a, b, _ := strings.Cut(opt, "|")
			if strings.TrimSpace(a) == "" || strings.TrimSpace(b) == "" {
				return invalid("use --option 'choice | consequence'")
			}
			e.Text += fmt.Sprintf("\n%d. %s", i+1, opt)
		}
		label := "Recommendation"
		if ru {
			label = "Рекомендация"
		}
		e.Text += fmt.Sprintf("\n%s %d — %s", label, r.Recommend, r.Reason)
	case "technical", "format":
		e.Text += "\n" + r.Context
		if r.Kind == "format" {
			tk, err := s.tickets.Get(ctx, run.Ticket)
			if err != nil {
				return journal.Entry{}, err
			}
			entries, err := s.journal.Stored(ctx, ref)
			if err != nil {
				return journal.Entry{}, err
			}
			for i := len(entries) - 1; i >= 0; i-- {
				if cp := entries[i].Checkpoint; cp != nil {
					e.Text += "\nformat · " + cp.Checks["format"] + " · " + cp.Snapshot
					break
				}
			}
			if ru {
				e.Text += "\n" + tk.Ref + " " + tk.Title + " · format. Проверьте изменённые файлы Go и результат gofmt перед возобновлением."
			} else {
				e.Text += "\n" + tk.Ref + " " + tk.Title + " · format. Inspect changed Go files and verify gofmt before resuming."
			}
		}
		if r.Kind == "format" && run.Role != "implementer" {
			return invalid("only an implementer may request format recovery")
		}
		if policy.Coordinator != "" && s.requireGateTrusted(ctx, ref, policy.Coordinator, "technical requests", "check coordinator access") == nil {
			e.Recipient = policy.Coordinator
		} else {
			if ru {
				e.Text += "\nКоординатор недоступен. Запрос сохранён для владельца."
			} else {
				e.Text += "\nCoordinator unavailable. Queued for the owner."
			}
		}
	default:
		return invalid("use --kind owner, technical, format or dependency")
	}
	e.Text = "@" + e.Recipient + " [" + r.Kind + "] " + e.Text
	return s.questions.Route(ctx, run, e)
}

// requestCheckRepair uses process status only. Check output cannot select a route.
func (s *Server) requestCheckRepair(ctx context.Context, run runner.Run, cp *journal.CheckpointEntry) error {
	ref, err := tickets.ParseRef(run.Ticket)
	if err != nil {
		return err
	}
	p, err := s.engine.Load(ctx, ref.Repo)
	if err != nil {
		return err
	}
	evidence := "Checkpoint " + cp.Snapshot + " · " + strings.Join(cp.Infrastructure, ", ")
	question := "Can you repair the check environment and confirm the retry?"
	if p.Requests.Language == "ru" {
		question = "Можете исправить окружение проверок и подтвердить повторный запуск?"
	}
	if p.Requests.Owner == "" {
		_, err = s.questions.Route(ctx, run, journal.Entry{Route: "technical", Text: "[technical] " + question + " " + evidence, Evidence: evidence})
		return err
	}
	_, err = s.routeRequest(ctx, run, AskRequest{Kind: "technical", Question: question, Context: evidence})
	return err
}

// collectCases saves partial results without yielding the current lease.
func (s *Server) collectCases(ctx context.Context, ref tickets.Ref, run runner.Run, r *AskRequest) (journal.Entry, bool, error) {
	entries, err := s.journal.Stored(ctx, ref)
	if err != nil {
		return journal.Entry{}, true, err
	}
	ids, results := journal.Diagnostics(entries)
	if len(ids) == 0 && len(r.Cases) == 0 {
		return journal.Entry{}, false, nil
	}
	updates := map[string]string{}
	for _, arg := range r.Cases {
		id, value, _ := strings.Cut(arg, "=")
		state, detail, _ := strings.Cut(value, ":")
		if !slices.Contains(ids, id) || updates[id] != "" || (state != "pass" && state != "blocked") || strings.TrimSpace(detail) == "" {
			return journal.Entry{}, true, &core.Error{Code: core.CodeInvalidTicket, Message: "use each planned ID once with pass:evidence or blocked:reason"}
		}
		updates[id] = value
		results[id] = value
	}
	decisions := map[string]string{}
	var missing, lines, blocked []string
	for _, id := range ids {
		value := results[id]
		if value == "" {
			missing = append(missing, id)
			continue
		}
		lines = append(lines, id+" = "+value)
		if strings.HasPrefix(value, "blocked:") {
			decisions[id] = value
			blocked = append(blocked, id+" — "+strings.TrimPrefix(value, "blocked:"))
		}
	}
	if len(missing) > 0 && len(updates) == 0 {
		return journal.Entry{}, true, &core.Error{Code: core.CodeInvalidTicket, Message: "check independent cases first: " + strings.Join(missing, ", ")}
	}
	note := journal.Entry{Kind: journal.Note, Actor: run.Agent(), Cases: &updates, Text: "Variant results\n" + strings.Join(lines, "\n")}
	if len(missing) > 0 {
		note.Text += "\nContinue with " + strings.Join(missing, ", ")
	}
	if len(updates) > 0 {
		if err := s.journal.Append(ctx, ref, note); err != nil {
			return journal.Entry{}, true, err
		}
	}
	if len(blocked) == 0 && len(updates) == 0 {
		return journal.Entry{}, false, nil
	}
	if len(missing) > 0 || len(blocked) == 0 {
		return note, true, nil
	}
	r.Context += "\nDecide each case separately. Write one ID=decision per line.\n" + strings.Join(blocked, "\n")
	return journal.Entry{Cases: &decisions}, false, nil
}
