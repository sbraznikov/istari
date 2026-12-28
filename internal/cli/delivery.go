package cli

import (
	"github.com/spf13/cobra"

	"github.com/sbraznikov/istari/internal/api"
	"github.com/sbraznikov/istari/internal/tickets/journal"
)

func newDeliveryCommand(opts *Options) *cobra.Command {
	command := &cobra.Command{Use: "delivery", Short: "Direct integration candidates", Args: Args(cobra.NoArgs)}
	submit := writeCommand(opts, &cobra.Command{
		Use: "submit", Short: "Save a checkpoint and check a direct integration candidate", Args: Args(cobra.NoArgs),
	}, func(cmd *cobra.Command, _ []string, key string) error {
		actor, err := opts.actor(cmd)
		if err != nil {
			return err
		}
		var candidate journal.CandidateEntry
		if err := opts.call(cmd, "delivery.submit", key, api.ActorRequest{Actor: actor}, &candidate); err != nil {
			return err
		}
		return render(cmd.OutOrStdout(), opts, candidate, []string{"MODE", "TARGET", "CANDIDATE"}, [][]string{{candidate.Mode, candidate.Target, candidate.Candidate}})
	})
	command.AddCommand(submit)
	return command
}
