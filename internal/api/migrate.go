package api

import (
	"context"
	"errors"
	"strings"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/pipeline"
	"github.com/sbraznikov/istari/internal/runner"
	"github.com/sbraznikov/istari/internal/store"
	"github.com/sbraznikov/istari/internal/tickets"
)

// TicketMigrateRequest selects direct delivery for a stopped ticket.
type TicketMigrateRequest struct {
	Actor    string `json:"actor"`
	Ref      string `json:"ref"`
	Delivery string `json:"delivery"`
}

func (r *TicketMigrateRequest) validate() error { return needActor(r.Actor) }

func (s *Server) migrate(ctx context.Context, r TicketMigrateRequest) (any, error) {
	if err := requireHuman(r.Actor, "delivery migration"); err != nil {
		return nil, err
	}
	ref, err := tickets.ParseRef(r.Ref)
	if err != nil {
		return nil, err
	}
	if err = s.requireGateTrusted(ctx, ref, strings.TrimPrefix(r.Actor, "human:"), "ticket migrate", "configure the tracker"); err != nil {
		return nil, err
	}
	tk, err := s.tickets.Get(ctx, r.Ref)
	if err != nil {
		return nil, err
	}
	if r.Delivery != "direct" || s.engine == nil || s.spaces == nil || s.watch == nil || s.journal == nil {
		return nil, &core.Error{Code: core.CodeInvalidState, Message: "configure direct delivery, workspaces and the tracker"}
	}
	if tk.Delivery.Mode == "direct" {
		return tk, s.engine.RecordDelivery(ctx, tk)
	}
	if err = s.migrationReady(ctx, tk); err != nil {
		return nil, err
	}
	settings, err := s.engine.SettingsOf(ctx, ref.Repo)
	if err != nil {
		return nil, err
	}
	if settings.Delivery.Mode != "direct" {
		return nil, &core.Error{Code: core.CodeInvalidState, Message: "enable direct delivery in the repository first"}
	}
	if err = s.spaces.ValidateDelivery(ctx, ref.Repo, settings.Delivery); err != nil {
		return nil, &core.Error{Code: core.CodeInvalidState, Message: err.Error()}
	}
	tk, err = s.tickets.MigrateDelivery(ctx, r.Actor, tk, settings.Delivery)
	if err != nil {
		return nil, err
	}
	return tk, s.engine.RecordDelivery(ctx, tk)
}

func (s *Server) migrationReady(ctx context.Context, tk core.Ticket) error {
	all, err := s.tasks.List(ctx)
	if err != nil {
		return err
	}
	runs, err := s.runs.List(ctx)
	if err != nil {
		return err
	}
	for _, run := range runs {
		if run.Ticket == tk.Ref && run.State == runner.RunRunning {
			return &core.Error{Code: core.CodeInvalidState, Message: "wait for the active run to stop before migration"}
		}
	}
	var latest core.Task
	for _, task := range pipeline.OfCurrentWork(tk, all) {
		if task.Ticket != tk.Ref {
			continue
		}
		if task.State == core.TaskClaimed {
			return &core.Error{Code: core.CodeInvalidState, Message: "stop the run and release its lease before migration"}
		}
		if pipeline.StageOf(task) == "implement" && (latest.ID == "" || pipeline.RoundOf(task) > pipeline.RoundOf(latest)) {
			latest = task
		}
	}
	if latest.State == core.TaskCompleted || latest.State == core.TaskCanceled {
		return &core.Error{Code: core.CodeInvalidState, Message: "return the ticket to implementation before migration"}
	}
	pr, err := s.watch.PullRequestOf(ctx, tk.Ref)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	status, err := s.vcs.Status(ctx, pr.Repo, pr.Number)
	if err != nil {
		return err
	}
	if status.Merged || !status.Closed {
		return &core.Error{Code: core.CodeInvalidState, Message: "migration requires a closed, unmerged pull request"}
	}
	return s.watch.Observe(ctx, pr, status)
}
