// Command ncaaf-rating-compare is a developer research tool that compares a
// deterministic FBS margin-strength rating with the incumbent raw SRS over
// explicitly listed manifest windows. It resolves each window with the
// production loader (rejecting any fallback), computes the unblended default
// ranking for the incumbent side, and prepares the candidate's recursive
// previous-season prior chain from the documented warm-up season once per
// season, reusing that exact prepared prior for every window of the same
// season. Every read runs inside a verified read-only repeatable-read
// PostgreSQL transaction that always rolls back; it never contacts ESPN,
// never writes, never changes schema, and emits JSON to stdout with data
// errors on stderr. It makes no matchup predictions: the comparison is a
// ranking diagnostic, not a forecast validation.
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
	marginload "github.com/robby-barton/stats-go/internal/marginrating/load"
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
	// kickoffFloor is the pinned donor kickoff instant of the selected
	// series: version 1 rejects everything before 2000-01-01 (the exact
	// pre-2000 exclusion of the default), version 2 accepts real historical
	// kickoffs from the pinned 1900 floor on so dated games through the 1935
	// warm-up donate.
	kickoffFloor time.Time
	// modelVersion stamps the report with the series being compared.
	modelVersion string
}

// profileSpec is one comparison profile's pinned values.
type profileSpec struct {
	warmUp       int64
	maxGameRows  int
	kickoffFloor time.Time
	modelVersion string
}

// profile returns the pinned values of one comparison profile: the default
// stays exactly version 1; version 2 is only reachable through the explicit
// --profile flag. The second result is false for an unknown name.
func profile(name string) (profileSpec, bool) {
	switch name {
	case "v1":
		return profileSpec{
			warmUp:       marginrating.WarmUpSeason,
			maxGameRows:  32768,
			kickoffFloor: marginload.ModernKickoffFloor,
			modelVersion: "fbs-margin-week-rating/1",
		}, true
	case "v2":
		return profileSpec{
			warmUp:       marginrating.WarmUpSeasonV2,
			maxGameRows:  131072,
			kickoffFloor: marginload.HistoricKickoffFloor,
			modelVersion: "fbs-margin-week-rating/2",
		}, true
	default:
		return profileSpec{}, false
	}
}

func run(args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("ncaaf-rating-compare", flag.ContinueOnError)
	flags.SetOutput(stderr)
	manifestPath := flags.String("manifest", "", "path to the replay manifest JSON (required)")
	profileName := flags.String("profile", "v1",
		"rating series to compare: \"v1\" (default: 2004 warm-up, donor kickoffs after "+
			"2000-01-01) or \"v2\" (fbs-margin-week-rating/2: 1935 warm-up, donor kickoffs "+
			"after 1900-01-01, larger default donor bound)")
	warmUp := flags.Int64("warm-up-season", 0,
		"prior recursion warm-up season (end ratings before it are not rebuilt; "+
			"default: the selected profile's warm-up)")
	maxGameRows := flags.Int("max-game-rows", 0,
		"donor game row bound per window (default: the selected profile's bound)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected positional arguments")
	}
	if *manifestPath == "" {
		return errors.New("--manifest is required")
	}
	spec, ok := profile(*profileName)
	if !ok {
		return fmt.Errorf("--profile must be one of v1 or v2, got %q", *profileName)
	}
	opts := options(spec)
	// Explicit flags override the profile defaults; the unset defaults keep
	// each profile's pinned values, so the default v1 run is unchanged.
	explicit := map[string]bool{}
	flags.Visit(func(f *flag.Flag) { explicit[f.Name] = true })
	if explicit["warm-up-season"] {
		opts.warmUp = *warmUp
		if opts.warmUp != spec.warmUp {
			opts.modelVersion = "custom"
		}
	}
	if explicit["max-game-rows"] {
		opts.maxGameRows = *maxGameRows
	}
	if opts.warmUp < 1900 {
		return errors.New("--warm-up-season must be at least 1900")
	}
	if opts.maxGameRows <= 0 || opts.maxGameRows > maxGameRowBound {
		return fmt.Errorf("--max-game-rows must be positive and at most %d", maxGameRowBound)
	}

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
		ModelVersion: opts.modelVersion,
		WarmUpSeason: opts.warmUp,
		DonorFloor:   opts.kickoffFloor,
		Windows:      []WindowReport{},
		Limitations:  limitations(),
	}
	// One verified read-only repeatable-read transaction spans every window,
	// so all reads (including the cold prior preparation) see one snapshot.
	// The cold prior chain is prepared at most once per season, on the first
	// manifest window of that year, and the exact same prepared prior is
	// reused by every later window of the same season. The cache is a plain
	// per-run map inside the transaction: it is never persisted, never
	// carried across runs, and cannot go stale after a data correction — a
	// fresh run starts cold.
	err = ncaafreplay.WithReadOnlyProof(ctx, params, &report.Transaction, func(tx *gorm.DB) error {
		states := map[int64]*yearState{}
		for _, spec := range manifest.Windows {
			state, ok := states[spec.Year]
			if !ok {
				prepared, err := prepareYearState(tx, spec.Year, opts)
				if err != nil {
					return fmt.Errorf("window %d/%d: %w", spec.Year, spec.Week, err)
				}
				states[spec.Year] = prepared
				state = prepared
			}
			windowReport, err := compareWindow(tx, spec, state, opts)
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

// yearState is one season's shared cold state: the exact prepared prior
// every window of the season solves against, that season's FBS membership,
// and the donor row budget the prior input consumed from the shared
// per-window bound.
type yearState struct {
	prior      *marginrating.PreparedPrior
	membership map[int64]bool
	priorRows  int
}

// prepareYearState loads the cold donor input of one target year and builds
// its prepared prior. It runs at most once per season per run, inside the
// same verified transaction as the window solves, so every later window of
// the season reuses this exact prior instead of rebuilding it.
func prepareYearState(tx *gorm.DB, year int64, opts options) (*yearState, error) {
	input, err := marginload.PriorInputScoped(tx, opts.warmUp, year, opts.maxGameRows, opts.kickoffFloor)
	if err != nil {
		return nil, err
	}
	prior, err := marginrating.Prepare(year, opts.warmUp, input.History)
	if err != nil {
		return nil, fmt.Errorf("prepared prior: %w", err)
	}
	return &yearState{prior: prior, membership: input.History.Membership[year], priorRows: input.GameRows}, nil
}

// compareWindow resolves one manifest window against the production loader,
// computes both sides, and assembles the comparison. The candidate solve
// uses the year's shared prepared prior and only narrow same-season inputs:
// the season's FBS membership and the season's donor rows before the window
// cutoff. It never reads or writes the shared prior.
func compareWindow(tx *gorm.DB, spec ncaafreplay.WindowSpec, state *yearState, opts options) (WindowReport, error) {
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

	games, err := marginload.WindowGamesScoped(tx, year, window.StartTime,
		opts.maxGameRows-state.priorRows, opts.kickoffFloor)
	if err != nil {
		return WindowReport{}, fmt.Errorf("window %d/%d: %w", year, week, err)
	}
	// Narrow same-season history: only the window's own season enters the
	// solve; earlier seasons arrive exclusively through the prepared prior.
	history := marginrating.History{
		Membership: marginrating.Membership{year: state.membership},
		Games:      map[int64][]marginrating.Game{year: games},
	}
	candidate, err := marginrating.ComputeWithPrior(state.prior, field, window.StartTime, history)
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
