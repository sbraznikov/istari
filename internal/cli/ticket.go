package cli

import (
	"context"
	"fmt"
	"slices"

	"github.com/spf13/cobra"

	"github.com/sbraznikov/istari/internal/api"
	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/pipeline"
)

var ticketHeader = []string{"TICKET", "STATE", "HOLD", "PROJECT", "UPDATED"}

func ticketRows(tickets ...core.Ticket) [][]string {
	rows := make([][]string, len(tickets))
	for i, t := range tickets {
		rows[i] = []string{t.Ref, string(t.State), orDash(t.Hold), orDash(t.Project), timeOrDash(t.Updated)}
	}
	return rows
}

// viewHeader is the header of istari ticket list: the ticket's columns and
// what it waits for (spec section 9), last, as its value has spaces.
var viewHeader = append(slices.Clone(ticketHeader), "WAITING")

func viewRows(views ...api.TicketView) [][]string {
	rows := make([][]string, len(views))
	for i, v := range views {
		if v.Delivery.Mode == "direct" {
			v.Waiting = "direct " + v.Delivery.TargetBranch + " · " + v.Waiting
		}
		rows[i] = append(ticketRows(v.Ticket)[0], v.Waiting)
	}
	return rows
}

func newTicketCommand(opts *Options) *cobra.Command {
	cmd := &cobra.Command{Use: "ticket", Short: "Tickets: list, show, check, pause, resume, cancel, reopen, retry, unhold, answer", Args: Args(cobra.NoArgs)}
	cmd.AddCommand(newTicketCheckCommand(opts), newTicketCreateCommand(opts), newTicketDepsCommand(opts))
	cmd.AddCommand(writeCommand(opts, &cobra.Command{
		Use:   "ready <ref>",
		Short: "Admit a ticket to work (trusted members; the ticket must meet the standard)",
		Args:  Args(cobra.ExactArgs(1)),
	}, func(cmd *cobra.Command, args []string, key string) error {
		actor, err := opts.actor(cmd)
		if err != nil {
			return err
		}
		var ticket core.Ticket
		if err := opts.call(cmd, "ticket.ready", key, api.TicketReadyRequest{Actor: actor, Ref: args[0]}, &ticket); err != nil {
			return err
		}
		if ticket.State == core.TicketNew {
			fmt.Fprintf(cmd.ErrOrStderr(), "istari: %s does not meet the standard yet: it is refined first and admitted as soon as it does\n", ticket.Ref)
		}
		return render(cmd.OutOrStdout(), opts, ticket, ticketHeader, ticketRows(ticket))
	}))
	cmd.AddCommand(&cobra.Command{
		Use: "list", Short: "List tickets", Args: Args(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			var views []api.TicketView
			if err := opts.call(cmd, "ticket.list", "", api.Empty{}, &views); err != nil {
				return err
			}
			return render(cmd.OutOrStdout(), opts, views, viewHeader, viewRows(views...))
		},
	})
	cmd.AddCommand(&cobra.Command{
		Use: "show <ref>", Short: "Show a ticket and what it waits for", Args: Args(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			var view api.TicketView
			if err := opts.call(cmd, "ticket.show", "", api.TicketShowRequest{Ref: args[0]}, &view); err != nil {
				return err
			}
			if err := render(cmd.OutOrStdout(), opts, view, ticketHeader, ticketRows(view.Ticket)); err != nil || opts.JSON {
				return err
			}
			if view.Delivery.Mode == "direct" {
				fmt.Fprintf(cmd.OutOrStdout(), "Delivery direct\nTarget %s\n", view.Delivery.TargetBranch)
				for _, status := range view.DeliveryStatus {
					fmt.Fprintln(cmd.OutOrStdout(), status)
				}
			}
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "Waiting for: %s\n", view.Waiting)
			return err
		},
	})
	var delivery string
	migrate := writeCommand(opts, &cobra.Command{Use: "migrate <ref> --delivery direct", Short: "Move a held ticket to direct delivery (trusted humans only)", Args: Args(cobra.ExactArgs(1))}, func(cmd *cobra.Command, args []string, key string) error {
		actor, err := opts.actor(cmd)
		if err != nil {
			return err
		}
		var ticket core.Ticket
		if err := opts.call(cmd, "ticket.migrate", key, api.TicketMigrateRequest{Actor: actor, Ref: args[0], Delivery: delivery}, &ticket); err != nil {
			return err
		}
		return render(cmd.OutOrStdout(), opts, ticket, ticketHeader, ticketRows(ticket))
	})
	migrate.Flags().StringVar(&delivery, "delivery", "", "new mode (direct)")
	cmd.AddCommand(migrate)
	cmd.AddCommand(writeCommand(opts, &cobra.Command{
		Use:   "priority <ref> <P0|P1|P2|P3>",
		Short: "Set the ticket's priority (humans only)",
		Args:  Args(cobra.ExactArgs(2)),
	}, func(cmd *cobra.Command, args []string, key string) error {
		actor, err := opts.actor(cmd)
		if err != nil {
			return err
		}
		var ticket core.Ticket
		if err := opts.call(cmd, "ticket.priority", key, api.TicketPriorityRequest{Actor: actor, Ref: args[0], Priority: args[1]}, &ticket); err != nil {
			return err
		}
		return render(cmd.OutOrStdout(), opts, ticket, ticketHeader, ticketRows(ticket))
	}))
	cmd.AddCommand(writeCommand(opts, &cobra.Command{
		Use:   "size <ref> <XS|S|M|L|XL>",
		Short: "Raise the ticket's size label and so its budget (trusted members only)",
		Args:  Args(cobra.ExactArgs(2)),
	}, func(cmd *cobra.Command, args []string, key string) error {
		actor, err := opts.actor(cmd)
		if err != nil {
			return err
		}
		var ticket core.Ticket
		if err := opts.call(cmd, "ticket.size", key, api.TicketSizeRequest{Actor: actor, Ref: args[0], Size: args[1]}, &ticket); err != nil {
			return err
		}
		return render(cmd.OutOrStdout(), opts, ticket, ticketHeader, ticketRows(ticket))
	}))
	// The human actions on a ticket (spec sections 4.1 and 10.4).
	for _, a := range []struct {
		name, short, op string
		req             func(actor, ref string) any
	}{
		{"pause", "Put the ticket on hold (paused)", "ticket.hold", func(actor, ref string) any {
			return api.TicketHoldRequest{Actor: actor, Ref: ref, Reason: "paused"}
		}},
		{"resume", "Continue an unfinished ticket: lift a paused hold, take back tasks whose run is gone", "ticket.resume", func(actor, ref string) any {
			return api.TicketResumeRequest{Actor: actor, Ref: ref}
		}},
		{"cancel", "Cancel the ticket (T13)", "ticket.fire", func(actor, ref string) any {
			return api.TicketFireRequest{Actor: actor, Ref: ref, Trigger: "cancel"}
		}},
		{"reopen", "Reopen a canceled ticket (T14)", "ticket.fire", func(actor, ref string) any {
			return api.TicketFireRequest{Actor: actor, Ref: ref, Trigger: "reopen"}
		}},
	} {
		cmd.AddCommand(writeCommand(opts, &cobra.Command{
			Use: a.name + " <ref>", Short: a.short, Args: Args(cobra.ExactArgs(1)),
		}, func(cmd *cobra.Command, args []string, key string) error {
			actor, err := opts.actor(cmd)
			if err != nil {
				return err
			}
			var ticket core.Ticket
			if err := opts.call(cmd, a.op, key, a.req(actor, args[0]), &ticket); err != nil {
				return err
			}
			return render(cmd.OutOrStdout(), opts, ticket, ticketHeader, ticketRows(ticket))
		}))
	}
	retry := &cobra.Command{
		Use:   "retry <ref>",
		Short: "Restart the ticket's failed tasks, grant one more review round when its rounds ran out, and lift its attempts_exhausted hold",
		Args:  Args(cobra.ExactArgs(1)),
	}
	reason := retry.Flags().String("reason", retryReason, "why a review round is granted, for the journal")
	cmd.AddCommand(writeCommand(opts, retry, func(cmd *cobra.Command, args []string, key string) error {
		actor, err := opts.actor(cmd)
		if err != nil {
			return err
		}
		c, err := newClient(opts)
		if err != nil {
			return err
		}
		ticket, grant, err := retryTicket(cmd.Context(), c, actor, args[0], *reason, key)
		if err != nil {
			return err
		}
		if grant.Granted && !opts.JSON {
			fmt.Fprintf(cmd.OutOrStdout(), "granted review round %d: it is the next round\n", grant.Round)
		}
		return render(cmd.OutOrStdout(), opts, ticket, ticketHeader, ticketRows(ticket))
	}))
	unhold := &cobra.Command{
		Use:   "unhold <ref>",
		Short: "Lift the ticket's budget_exceeded hold after raising its size (--anyway: without raising it), or its needs_input hold without an open question",
		Args:  Args(cobra.ExactArgs(1)),
	}
	anyway := unhold.Flags().Bool("anyway", false, "lift the hold with the budget still spent")
	cmd.AddCommand(writeCommand(opts, unhold, func(cmd *cobra.Command, args []string, key string) error {
		actor, err := opts.actor(cmd)
		if err != nil {
			return err
		}
		var ticket core.Ticket
		req := api.TicketUnholdBudgetRequest{Actor: actor, Ref: args[0], Anyway: *anyway}
		if err := opts.call(cmd, "ticket.unhold_budget", key, req, &ticket); err != nil {
			return err
		}
		return render(cmd.OutOrStdout(), opts, ticket, ticketHeader, ticketRows(ticket))
	}))
	answer := &cobra.Command{
		Use:   "answer <ref> (\"<text>\" | --reject \"<reason>\")",
		Short: "Answer an open question of the ticket (a human only); the last answer lifts needs_input; --reject rejects a spec change",
	}
	status := answer.Flags().String("status", "", "interim or proposal keeps the question open, decision resolves it")
	question := answer.Flags().String("question", "", "the id of the question (default: the one the text names, else the oldest open one)")
	reject := answer.Flags().String("reject", "", "reject the spec change of the plan, with this reason; no text then (spec 4.3)")
	// With --reject the reason is the text, so the text argument is not given.
	answer.Args = Args(func(cmd *cobra.Command, args []string) error {
		if cmd.Flags().Changed("reject") {
			return cobra.ExactArgs(1)(cmd, args)
		}
		return cobra.ExactArgs(2)(cmd, args)
	})
	cmd.AddCommand(writeCommand(opts, answer, func(cmd *cobra.Command, args []string, key string) error {
		actor, err := opts.actor(cmd)
		if err != nil {
			return err
		}
		var ticket core.Ticket
		req := api.TicketAnswerRequest{Status: *status, Actor: actor, Ref: args[0], Question: *question, Reject: *reject}
		if len(args) > 1 {
			req.Text = args[1]
		}
		if err := opts.call(cmd, "ticket.answer", key, req, &ticket); err != nil {
			return err
		}
		return render(cmd.OutOrStdout(), opts, ticket, ticketHeader, ticketRows(ticket))
	}))
	return cmd
}

// retryReason is the reason of a review round that a retry grants when the
// human gives none (spec section 4.3).
const retryReason = "retry by a human"

// retryTicket is istari ticket retry (spec section 4.3): it grants a review
// round when the ticket's rounds ran out, restarts its failed tasks and
// lifts its attempts_exhausted hold, as actor. key ("": none) is the key of
// the retry; each step has its own key derived from it.
func retryTicket(ctx context.Context, c *client, actor, ref, reason, key string) (core.Ticket, api.TicketGrantRoundResponse, error) {
	var ticket core.Ticket
	var grant api.TicketGrantRoundResponse
	if err := c.call(ctx, "ticket.show", "", api.TicketShowRequest{Ref: ref}, &ticket); err != nil {
		return ticket, grant, err
	}
	if ticket.Hold != "attempts_exhausted" {
		return ticket, grant, refusal{api.ErrorBody{Code: core.CodeInvalidState, Message: fmt.Sprintf("ticket %s is not on hold for attempts_exhausted", ref)}}
	}
	var tasks []core.Task
	if err := c.call(ctx, "task.list", "", api.Empty{}, &tasks); err != nil {
		return ticket, grant, err
	}
	// Grant a review round first, while the failed tasks still tell a hold
	// for attempts from one for rounds; restart the tasks next and lift the
	// hold last, so an interrupted retry leaves the ticket held; a repeat
	// finishes it.
	if err := c.call(ctx, "ticket.grant_round", subKey(key, "round"), api.TicketGrantRoundRequest{Actor: actor, Ref: ref, Reason: reason}, &grant); err != nil {
		return ticket, grant, err
	}
	// The tasks from before the last reopen do not count for the ticket:
	// they stay failed (spec 4.1, T14).
	for _, task := range pipeline.OfCurrentWork(ticket, tasks) {
		if task.Ticket != ref || task.State != core.TaskFailed {
			continue
		}
		if err := c.call(ctx, "task.retry", subKey(key, task.ID), api.TaskActRequest{Actor: actor, ID: task.ID}, &api.OK{}); err != nil {
			return ticket, grant, err
		}
	}
	req := api.TicketHoldRequest{Actor: actor, Ref: ref, Reason: "attempts_exhausted"}
	err := c.call(ctx, "ticket.unhold", subKey(key, "hold"), req, &ticket)
	return ticket, grant, err
}

// subKey derives the key of one step of a command from the command's key.
func subKey(key, step string) string {
	if key == "" {
		return ""
	}
	return key + ":" + step
}
