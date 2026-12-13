// Command ncaaf-rating-compare is a developer research tool that compares a
// deterministic FBS margin-strength rating with the incumbent raw SRS over
// explicitly listed manifest windows. It resolves each window with the
// production loader (rejecting any fallback), computes the unblended default
// ranking for the incumbent side, and rebuilds the candidate's recursive
// previous-season prior chain from the documented warm-up season. Every read
// runs inside a verified read-only repeatable-read PostgreSQL transaction
// that always rolls back; it never contacts ESPN, never writes, never changes
// schema, and emits JSON to stdout with data errors on stderr. It makes no
// matchup predictions: the comparison is a ranking diagnostic, not a forecast
// validation.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"gorm.io/gorm"

	"github.com/robby-barton/stats-go/internal/config"
	"github.com/robby-barton/stats-go/internal/database"
	"github.com/robby-barton/stats-go/internal/marginrating"
	"github.com/robby-barton/stats-go/internal/ncaafreplay"
	"github.com/robby-barton/stats-go/internal/ranking"
	"github.com/robby-barton/stats-go/internal/ranking/load"
	"github.com/robby-barton/stats-go/internal/sport"
)

const commandTimeout = 5 * time.Minute

// maxGameRowBound caps the donor row bound; a dev tool must never issue an
// unbounded scan.
const maxGameRowBound = 131072

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "ncaaf-rating-compare:", err)
		os.Exit(1)
	}
}

type options struct {
	warmUp      int64
	maxGameRows int
}

func run(args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("ncaaf-rating-compare", flag.ContinueOnError)
	flags.SetOutput(stderr)
	manifestPath := flags.String("manifest", "", "path to the replay manifest JSON (required)")
	warmUp := flags.Int64("warm-up-season", marginrating.WarmUpSeason,
		"prior recursion warm-up season (end ratings before it are not rebuilt)")
	maxGameRows := flags.Int("max-game-rows", 32768, "donor game row bound per window")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected positional arguments")
	}
	if *manifestPath == "" {
		return errors.New("--manifest is required")
	}
	if *warmUp < 1900 {
		return errors.New("--warm-up-season must be at least 1900")
	}
	if *maxGameRows <= 0 || *maxGameRows > maxGameRowBound {
		return fmt.Errorf("--max-game-rows must be positive and at most %d", maxGameRowBound)
	}
	opts := options{warmUp: *warmUp, maxGameRows: *maxGameRows}

	manifest, err := ncaafreplay.LoadManifest(*manifestPath)
	if err != nil {
		return err
	}
	for _, spec := range manifest.Windows {
		if spec.Year <= opts.warmUp {
			return fmt.Errorf("window %d/%d: year must be after the warm-up season %d",
				spec.Year, spec.Week, opts.warmUp)
		}
	}

	// Explicit PG_* environment only: DBParamsFromEnv never loads .env, and a
	// missing configuration is refused instead of falling back to SQLite.
	params, err := config.DBParamsFromEnv()
	if err != nil {
		return fmt.Errorf("configuration error: %w", err)
	}
	if params == nil {
		return errors.New("PostgreSQL is not configured; the rating comparison requires explicit " +
			"PG_* settings and never falls back to SQLite")
	}
	if err := validateParams(params); err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()

	report := Report{
		Schema: reportSchema,
		Interpretation: "Development ranking comparison between a margin-strength " +
			"rating candidate and the incumbent raw SRS. Rank movement and overlap " +
			"describe agreement of published-style orderings; they are not evidence " +
			"of predictive skill.",
		WarmUpSeason: opts.warmUp,
		Windows:      []WindowReport{},
		Limitations:  limitations(),
	}
	err = ncaafreplay.WithReadOnlyProof(ctx, params, &report.Transaction, func(tx *gorm.DB) error {
		for _, spec := range manifest.Windows {
			windowReport, err := compareWindow(tx, spec, opts)
			if err != nil {
				return err
			}
			report.Windows = append(report.Windows, windowReport)
		}
		return nil
	})
	if err != nil {
		return err
	}

	encoded, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, string(encoded))
	return err
}

// compareWindow resolves one manifest window against the production loader,
// computes both sides, and assembles the comparison.
func compareWindow(tx *gorm.DB, spec ncaafreplay.WindowSpec, opts options) (WindowReport, error) {
	year, week := spec.Year, spec.Week
	in, window, err := load.InputWindow(load.Options{DB: tx, Sport: sport.Football, Year: year, Week: week})
	if err != nil {
		return WindowReport{}, fmt.Errorf("window %d/%d: %w", year, week, err)
	}
	if err := assertWindow(spec, in, window); err != nil {
		return WindowReport{}, err
	}

	// Incumbent: the exact unblended default ranking path (production loader,
	// production ranker, DB-backed backfill inside the read-only transaction).
	ranker, err := ranking.NewRanker(in)
	if err != nil {
		return WindowReport{}, fmt.Errorf("window %d/%d: incumbent: %w", year, week, err)
	}
	baseline, err := ranker.CalculateRanking()
	if err != nil {
		return WindowReport{}, fmt.Errorf("window %d/%d: incumbent ranking: %w", year, week, err)
	}

	// Candidate field: the same current-season FBS field the incumbent ranked.
	fbsIDs := load.FBSIDs(in.Teams)
	field := make([]marginrating.FieldTeam, 0, len(fbsIDs))
	for _, id := range fbsIDs {
		field = append(field, marginrating.FieldTeam{ID: id})
	}

	history, err := loadHistory(tx, opts.warmUp, year, window.StartTime, opts.maxGameRows)
	if err != nil {
		return WindowReport{}, fmt.Errorf("window %d/%d: %w", year, week, err)
	}
	candidate, err := marginrating.Compute(field, year, window.StartTime, opts.warmUp, history)
	if err != nil {
		return WindowReport{}, fmt.Errorf("window %d/%d: candidate: %w", year, week, err)
	}

	windowReport, err := assemble(spec, in, baseline, candidate)
	if err != nil {
		return WindowReport{}, err
	}
	return windowReport, nil
}

// validateParams rejects unsafe PostgreSQL targets before any connection:
// a comparison must be pointed at an explicitly configured, disposable
// database, never a default deployment.
func validateParams(params *database.DBParams) error {
	if params.Host == "localhost" || params.Host == "127.0.0.1" || params.Host == "::1" {
		return nil
	}
	return fmt.Errorf("refusing non-local PostgreSQL host %q; point PG_* at a local disposable database", params.Host)
}
