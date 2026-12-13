// The opt-in margin-strength preview: `ncaaf --margin-rating` substitutes a
// margin-strength rating for the composite's 40% strength slot — the exact
// deployed version-2 FBS rating by default, and, with --fcs, the same
// formula run separately over the FCS field and its own division-only donor
// history (a pure preview, never a persisted series). It recomputes the
// rating on demand from stored game data through the shared window helper —
// exactly the solve the live FBS shadow snapshot runs, in one read-only
// database snapshot — and never reads or writes the snapshot tables, never
// persists anything, and never changes the incumbent (flags-off) path. Every
// refusal here is fail-closed: an unrelated window never silently produces a
// differently-scoped preview.
package main

import (
	"database/sql"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"

	"github.com/robby-barton/stats-go/internal/marginrating"
	marginload "github.com/robby-barton/stats-go/internal/marginrating/load"
	"github.com/robby-barton/stats-go/internal/ranking"
	"github.com/robby-barton/stats-go/internal/ranking/load"
)

// Margin preview model labels. The FBS label pins the preview to the
// deployed version-2 series and matches the shadow snapshot's model version
// (internal/updater). The FCS label names the preview-only FCS series — the
// same solver and constants over the FCS division pool with the 2004 warm-up
// — which is computed on demand and never persisted anywhere.
const (
	fbsMarginModelVersion = "fbs-margin-week-rating/2"
	fcsMarginModelVersion = "fcs-margin-week-rating/1"
)

// marginDivision returns the output label of the previewed division.
func marginDivision(fcs bool) string {
	if fcs {
		return "FCS"
	}
	return "FBS"
}

// marginModel returns the preview's model label and its pinned warm-up
// season for the division being ranked.
func marginModel(fcs bool) (string, int64) {
	if fcs {
		return fcsMarginModelVersion, marginrating.WarmUpSeason
	}
	return fbsMarginModelVersion, marginrating.WarmUpSeasonV2
}

// marginDonorRowBound caps the donor game rows one margin computation may
// read, mirroring the live shadow snapshot's ceiling: the version-2 prior
// chain spans the 1935 warm-up onward (the FCS preview's chain spans its
// 2004 warm-up onward), so the bound is the same 131072 ceiling; the prior
// input consumes its rows first and the same-season window read gets the
// remainder, and the combined read fails closed if it would exceed the
// bound.
const marginDonorRowBound = 131072

// loadMarginInput reads ranking inputs, the cutoff anchor, and margin donors
// from one consistent snapshot. The substitute path has no need for a
// database-backed SRS backfill after this transaction closes.
func loadMarginInput(opts load.Options) (ranking.Input, error) {
	if opts.Week < 0 {
		return ranking.Input{}, errors.New("margin strength: --week must not be negative")
	}
	var txOpts *sql.TxOptions
	if opts.DB.Name() == "postgres" {
		txOpts = &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead}
	}
	var input ranking.Input
	err := opts.DB.Transaction(func(tx *gorm.DB) error {
		opts.DB = tx
		in, window, err := load.InputWindow(opts)
		if err != nil {
			return err
		}
		points, err := loadMarginStrength(tx, in, window, opts.Week)
		if err != nil {
			return err
		}
		in.Strength = points
		in.StrengthSource, _ = marginModel(in.Fcs)
		in.Backfill = nil
		input = in
		return nil
	}, txOpts)
	if err != nil {
		return ranking.Input{}, err
	}
	return input, nil
}

// loadMarginStrength computes the margin-strength points for the exact
// division field the input ranks, at the input's resolved window cutoff. The
// FBS field uses the deployed version-2 series unchanged (1935 warm-up); the
// FCS field uses the same solver and constants over an independent FCS-only
// donor history with the 2004 warm-up, so the first FCS preview season is
// 2005.
// The cutoff convention follows each window kind: an explicit regular week
// uses the derived boundary cutoff with the strict `<` comparison (the
// comparison/backfill convention), while a latest or final window uses the
// latest stored kickoff with the inclusive `<=` comparison (the live
// convention, since plural games can share that kickoff). Unresolved,
// wrong-season, missing-explicit-week, preseason, and future-kickoff windows
// are rejected rather than previewed against unrelated data.
func loadMarginStrength(
	tx *gorm.DB, in ranking.Input, window load.Window, requestedWeek int64,
) (map[int64]float64, error) {
	_, warmUp := marginModel(in.Fcs)
	if in.Year <= warmUp {
		return nil, fmt.Errorf(
			"margin strength: season %d is at or before the %s preview warm-up season %d; the first previewed season is %d",
			in.Year, marginDivision(in.Fcs), warmUp, warmUp+1)
	}
	if !window.Found {
		return nil, errors.New("margin strength: no persisted game resolved the ranking window")
	}
	if window.Season != in.Year {
		return nil, fmt.Errorf("margin strength: the ranking window resolves from season %d, not the loaded season %d",
			window.Season, in.Year)
	}
	if requestedWeek > 0 {
		// An explicit week whose stored games are absent falls back to the
		// latest window in the loader; the preview refuses it instead.
		if window.Week != requestedWeek || window.ResolvedWeek != requestedWeek {
			return nil, fmt.Errorf(
				"margin strength: season %d has no stored regular-season games for explicit week %d; "+
					"refusing to preview an unrelated latest window",
				in.Year, requestedWeek)
		}
		if window.Postseason != 0 {
			return nil, fmt.Errorf(
				"margin strength: explicit week %d is anchored on stored phase %d, want a regular-season week",
				requestedWeek, window.Postseason)
		}
	} else {
		// Latest/final window: phase 0 (regular) or 1 (postseason) only.
		if window.Postseason != 0 && window.Postseason != 1 {
			return nil, fmt.Errorf("margin strength: unsupported stored phase %d for the latest window", window.Postseason)
		}
		// No future kickoffs: a bad stored kickoff must not enter a preview
		// claimed to be computed through it.
		if window.Kickoff.After(time.Now()) {
			return nil, fmt.Errorf("margin strength: latest kickoff %s is in the future",
				window.Kickoff.UTC().Format(time.RFC3339))
		}
	}
	if in.StartTime.IsZero() {
		return nil, errors.New("margin strength: the resolved window has no cutoff")
	}
	if in.StartTime.After(time.Now()) {
		return nil, fmt.Errorf("margin strength: ranking cutoff %s is in the future",
			in.StartTime.UTC().Format(time.RFC3339))
	}

	// The rated field is exactly the division field the input ranks: the
	// same production FBS-flag selection the ranking pipeline itself uses.
	divisionIDs := load.DivisionIDs(in.Teams, !in.Fcs)
	if len(divisionIDs) == 0 {
		return nil, fmt.Errorf("margin strength: the loaded field has no %s teams", marginDivision(in.Fcs))
	}

	spec := marginload.WindowSpec{
		Year:         in.Year,
		Cutoff:       in.StartTime,
		Through:      requestedWeek == 0,
		WarmUp:       warmUp,
		MaxGameRows:  marginDonorRowBound,
		KickoffFloor: marginload.HistoricKickoffFloor,
		Field:        divisionIDs,
	}
	if in.Fcs {
		spec.Division = marginload.DivisionFCS
	}
	rating, err := marginload.ComputeWindow(tx, spec)
	if err != nil {
		return nil, fmt.Errorf("margin strength: %w", err)
	}
	return rating.Ratings, nil
}
