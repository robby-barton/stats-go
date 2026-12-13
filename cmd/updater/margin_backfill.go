package main

import (
	"encoding/json"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/robby-barton/stats-go/internal/updater"
)

// marginRatingBackfillCommand is the one-shot historical FBS margin-rating
// backfill. It is football-only, dry run by default, never part of
// `ranking --all`, and writes only with the explicit --apply flag.
func marginRatingBackfillCommand(u *updater.Updater) *cobra.Command {
	var apply bool
	var from, to int64
	cmd := &cobra.Command{
		Use:   "margin-rating-backfill",
		Short: "Backfill historical FBS margin-rating shadow snapshots (dry run by default)",
		Long: `Computes the live FBS margin-strength model (identical constants, prior
chain, donor contract, and model version as the scheduled worker) for every
already-published historical FBS window in team_week_results and fills
fbs_margin_week_ratings where no snapshot is stored yet.

Strictly fill-only: stored shadow windows of any age are never overwritten or
deleted, the scheduler-owned latest window is never filled, and only
fbs_margin_week_ratings is written — team_week_results, the published
rankings, and every other table stay unchanged.

Dry run by default: identical planning and computation, zero writes. Pass
--apply to write. Cutoffs are reconstructed from the current games rows
(event time, not knowledge time): exact ESPN week anchors use the production
historical cutoff with strictly-before donor games; windows without an exact
anchor inherit the previous regular/postseason week's latest stored kickoff
with inclusive donor games; anything else is reported unresolved and skipped,
never guessed. Writes go through the shared publication lock in bounded
per-season transactions, so a rerun is safe and resumable at any time.

Examples:
  updater ncaaf margin-rating-backfill
      dry run over all published seasons since the 2004 warm-up
  updater ncaaf margin-rating-backfill --from 2022 --to 2024 --apply
      canary three seasons, then write them`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			report, err := u.MarginRatingBackfill(updater.MarginBackfillOptions{
				Apply:    apply,
				FromYear: from,
				ToYear:   to,
			})
			if err != nil {
				return err
			}
			encoder := json.NewEncoder(cmd.OutOrStdout())
			encoder.SetIndent("", "  ")
			if err := encoder.Encode(report); err != nil {
				return fmt.Errorf("writing the backfill report: %w", err)
			}
			if report.Failed > 0 {
				return fmt.Errorf("margin rating backfill: %d window(s) failed; see the report before retrying", report.Failed)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&apply, "apply", false,
		"write the computed snapshots (default: dry run, no writes)")
	cmd.Flags().Int64Var(&from, "from", 0,
		"optional earliest season to process (inclusive; default: all published seasons)")
	cmd.Flags().Int64Var(&to, "to", 0,
		"optional latest season to process (inclusive; default: all published seasons)")
	return cmd
}
