// Package load is the persistence edge of the marginrating package: it loads
// the bounded donor inputs (per-season division membership and donor game rows)
// that a margin-strength computation consumes. It is shared by the research
// comparison CLI and the opt-in live scheduled snapshot so the membership,
// score, sport, phase, and bound predicates exist exactly once.
//
// The package mirrors internal/ranking/load's role for the incumbent ranking:
// the pure math in internal/marginrating stays free of GORM, and every
// caller-specific resolution (window cutoffs, field selection) stays with the
// caller.
package load

import (
	"fmt"
	"time"

	"gorm.io/gorm"

	"github.com/robby-barton/stats-go/internal/database"
	"github.com/robby-barton/stats-go/internal/marginrating"
	"github.com/robby-barton/stats-go/internal/sport"
)

// Division selects the donor division scope of a margin-rating input: the
// donor SQL contract's membership join runs against the selected division's
// team_seasons flag in each donor game's own season, and nothing else
// changes. The zero value is the incumbent FBS scope, so every existing
// caller (and every persisted series) keeps its exact behavior without
// stating a scope.
type Division uint8

const (
	// DivisionFBS is the zero value and the incumbent donor scope: both
	// donor endpoints were FBS members (team_seasons.fbs <> 0) in the
	// donor game's own season. The version-1 and version-2 series use it,
	// as does every existing caller.
	DivisionFBS Division = iota

	// DivisionFCS scopes both donor endpoints to the FCS field
	// (team_seasons.fbs = 0) in the donor game's own season. There are no
	// cross-division donor rows: an FBS-vs-FCS game has one endpoint
	// outside the division and is excluded. The scope is per season, so a
	// team's FBS seasons never donate into an FCS chain and vice versa;
	// there is no cross-division prior carryover.
	DivisionFCS
)

// predicate returns the SQL membership condition of the scope, applied to
// team_seasons rows already narrowed to the donor game's own season.
func (d Division) predicate() string {
	if d == DivisionFCS {
		return "fbs = 0"
	}
	return "fbs <> 0"
}

// Donor kickoff floors. They are pinned instants, immutable by convention
// (matched by the loader's pinned-boundary convention elsewhere), so results
// of a given version never drift.
var (
	// ModernKickoffFloor excludes rows with zero or pre-2000 start times (the
	// "modern times" guard): such rows carry unusable kickoff instants even
	// when their season label looks plausible. It is the version-1 donor
	// scope and stays pinned so version-1 results never change.
	//
	//nolint:gochecknoglobals // immutable, pinned boundary; matches the loader's pinned-boundary convention
	ModernKickoffFloor = time.Date(2000, time.January, 1, 0, 0, 0, 0, time.UTC)

	// HistoricKickoffFloor is the version-2 donor scope: real historical
	// kickoffs from 1900 onward (very often exactly midnight) are usable
	// donor rows, while a zero/sentinel start time and any pre-1900 instant
	// are still rejected. The version-2 warm-up season is 1935, so this
	// floor accepts every dated game the extended chain can consume.
	//
	//nolint:gochecknoglobals // immutable, pinned boundary; matches the loader's pinned-boundary convention
	HistoricKickoffFloor = time.Date(1900, time.January, 1, 0, 0, 0, 0, time.UTC)
)

// PriorInput is the cold donor data of one target year, loaded once per run
// and reused by every window of that year. Membership covers every season in
// [warmUp, year] (the target season's own membership is included here so a
// window needs no further membership query); game rows cover the prior
// seasons [warmUp, year-1] only.
type Input struct {
	History marginrating.History
	// GameRows is the number of donor rows the prior input consumed from
	// the shared per-window row budget.
	GameRows int
}

// Donor SQL contract (shared by every loader below): sport-filtered football
// games with no retries, no preseason (phase 0 regular or 1 postseason),
// non-negative, unequal scores, joined through team_seasons on
// (team_id, year, sport) so both sides were members of the loader's division
// scope (FBS for every existing series; see Division) in the game's own
// season. Membership is read from the same table; team_week_results is never
// an input. Every computation inside marginrating further filters rows to
// its own historical event time and re-validates shape.

// PriorInput loads the cold prior input for one target year: per-season
// division membership (the incumbent FBS scope) for [warmUp, year] and
// per-season donor game rows for
// [warmUp, year-1]. Rows are bounded to kickoffs strictly before the prior
// chain's latest event time, marginrating.PriorCutoff(year-1) — never to a
// window cutoff. That bound is cutoff-independent by construction, so an
// early first manifest window of a year cannot restrict the prior (or any
// later window).
//
// The bound is also essentially exact: a season's games end well before its
// own PriorCutoff (January 31, 08:00 Eastern of the next calendar year), so
// rows of seasons earlier than year-1 that fall between their own prior
// cutoff and this bound are atypical mislabeled rows; each solve inside
// marginrating filters them out at its own event time anyway.
//
// The prior query consumes up to maxGameRows donor rows, fail-closed; the
// remaining budget (maxGameRows minus the consumed rows) is what each
// window's same-season query may use, preserving the original total
// per-window bound exactly.
// PriorInput is the version-1 wrapper around PriorInputScoped: the donor
// scope keeps the exact pinned modern-times floor (kickoffs strictly after
// 2000-01-01 UTC), so version-1 results are unchanged bit for bit.
func PriorInput(tx *gorm.DB, warmUp, year int64, maxGameRows int) (Input, error) {
	return PriorInputScoped(tx, warmUp, year, maxGameRows, ModernKickoffFloor)
}

// PriorInputScoped behaves exactly like PriorInput except the donor rows are
// bounded by the caller's kickoff floor instead of the version-1
// modern-times floor. The version-2 series passes the pinned 1900 floor so
// dated games from the 1935 warm-up onward donate; a zero floor is refused
// (it would admit zero/sentinel start times). Everything else — membership
// (the incumbent FBS scope), sport/phase/score predicates, ordering,
// fail-closed bound — is identical.
func PriorInputScoped(tx *gorm.DB, warmUp, year int64, maxGameRows int, kickoffFloor time.Time) (Input, error) {
	return priorInputDivision(tx, warmUp, year, maxGameRows, kickoffFloor, DivisionFBS)
}

// priorInputDivision is the shared cold-prior loader; division selects the
// membership scope of both donor endpoints (see Division). Every public
// wrapper pins its own scope explicitly, so the FCS scope exists only on
// callers that state it.
func priorInputDivision(
	tx *gorm.DB, warmUp, year int64, maxGameRows int, kickoffFloor time.Time, division Division,
) (Input, error) {
	if kickoffFloor.IsZero() {
		return Input{}, fmt.Errorf("donor history: kickoff floor must not be zero")
	}
	if warmUp > year {
		return Input{}, fmt.Errorf("donor history: warm-up season %d is after window year %d",
			warmUp, year)
	}

	input := Input{History: marginrating.History{
		Membership: marginrating.Membership{},
		Games:      map[int64][]marginrating.Game{},
	}}
	for season := warmUp; season <= year; season++ {
		input.History.Membership[season] = map[int64]bool{}
		input.History.Games[season] = []marginrating.Game{}
	}

	var membershipRows []struct {
		TeamID int64
		Year   int64
	}
	if err := tx.Table("team_seasons").
		Select("team_id, year").
		Where("sport = ? and "+division.predicate()+" and year between ? and ?", sport.Football, warmUp, year).
		Scan(&membershipRows).Error; err != nil {
		return Input{}, fmt.Errorf("donor history: membership: %w", err)
	}
	for _, row := range membershipRows {
		if row.TeamID <= 0 || row.Year < warmUp || row.Year > year {
			return Input{}, fmt.Errorf("donor history: malformed membership row %d/%d",
				row.TeamID, row.Year)
		}
		input.History.Membership[row.Year][row.TeamID] = true
	}

	games, err := donorGames(tx, warmUp, year-1, marginrating.PriorCutoff(year-1), maxGameRows, false,
		kickoffFloor, division)
	if err != nil {
		return Input{}, err
	}
	for _, game := range games {
		input.History.Games[game.Season] = append(input.History.Games[game.Season], game)
	}
	input.GameRows = len(games)
	return input, nil
}

// WindowGames loads the narrow same-season donor rows for one window:
// season year only, kickoffs strictly before the window cutoff (the pilot
// convention of the comparison CLI), under the incumbent FBS division scope.
// budget is the per-window donor row bound left after the year's prior input
// (maxGameRows minus its consumed rows); exceeding it fails closed, so the
// combined prior-plus-window read of any single window stays within the
// original total per-window bound.
func WindowGames(tx *gorm.DB, year int64, cutoff time.Time, budget int) ([]marginrating.Game, error) {
	return donorGames(tx, year, year, cutoff, budget, false, ModernKickoffFloor, DivisionFBS)
}

// WindowGamesScoped behaves exactly like WindowGames except the donor rows
// are bounded by the caller's kickoff floor (see PriorInputScoped).
func WindowGamesScoped(tx *gorm.DB, year int64, cutoff time.Time, budget int,
	kickoffFloor time.Time,
) ([]marginrating.Game, error) {
	return donorGames(tx, year, year, cutoff, budget, false, kickoffFloor, DivisionFBS)
}

// WindowGamesThrough behaves exactly like WindowGames except the cutoff is
// inclusive: donor games kicking off exactly at the cutoff are loaded too.
//
// The live latest-window path needs this variant: the production loader
// anchors the latest ranking window at the latest stored kickoff, and plural
// games can share that timestamp, so a strictly-before read would omit the
// very cohort that triggered the refresh. The cutoff of a live window is the
// stored kickoff of the cutoff row itself (microsecond PostgreSQL precision,
// never a sub-microsecond computed instant), so the inclusive SQL comparison
// is exact and does not rely on nanosecond precision. The strict variant is
// unchanged for every historical cutoff, and the solve's recency clock is
// the same cutoff either way (a boundary game's age is zero).
func WindowGamesThrough(tx *gorm.DB, year int64, cutoff time.Time, budget int) ([]marginrating.Game, error) {
	return donorGames(tx, year, year, cutoff, budget, true, ModernKickoffFloor, DivisionFBS)
}

// WindowGamesThroughScoped behaves exactly like WindowGamesThrough except the
// donor rows are bounded by the caller's kickoff floor (see PriorInputScoped).
func WindowGamesThroughScoped(tx *gorm.DB, year int64, cutoff time.Time, budget int,
	kickoffFloor time.Time,
) ([]marginrating.Game, error) {
	return donorGames(tx, year, year, cutoff, budget, true, kickoffFloor, DivisionFBS)
}

// donorGames loads donor rows for seasons [firstYear, lastYear] through the
// cutoff. through selects the inclusive comparison for the live
// latest-kickoff cohort; every historical path passes false and keeps the
// strict pilot convention. division selects the membership scope of both
// donor endpoints (see Division).
func donorGames(tx *gorm.DB, firstYear, lastYear int64, cutoff time.Time, budget int, through bool,
	kickoffFloor time.Time, division Division,
) ([]marginrating.Game, error) {
	if kickoffFloor.IsZero() {
		return nil, fmt.Errorf("donor history: kickoff floor must not be zero")
	}
	if budget < 0 {
		return nil, fmt.Errorf("donor history: negative donor row budget")
	}
	comparison := "<"
	if through {
		comparison = "<="
	}
	var gameRows []database.Game
	if err := tx.Model(&database.Game{}).
		Select("games.game_id, games.season, games.start_time, games.home_id, "+
			"games.home_score, games.away_id, games.away_score, games.neutral").
		Joins("join team_seasons th on th.team_id = games.home_id and th.year = games.season "+
			"and th.sport = games.sport and th."+division.predicate()).
		Joins("join team_seasons ta on ta.team_id = games.away_id and ta.year = games.season "+
			"and ta.sport = games.sport and ta."+division.predicate()).
		Where("games.sport = ?", sport.Football).
		Where("games.retry = 0").
		Where("games.postseason in (?)", []int64{0, 1}).
		Where("games.season between ? and ?", firstYear, lastYear).
		Where("games.start_time "+comparison+" ?", cutoff).
		Where("games.start_time > ?", kickoffFloor).
		Where("games.home_id <> games.away_id").
		Where("games.home_score >= 0 and games.away_score >= 0").
		Where("games.home_score <> games.away_score").
		Order("games.season asc, games.start_time asc, games.game_id asc").
		Limit(budget + 1).
		Scan(&gameRows).Error; err != nil {
		return nil, fmt.Errorf("donor history: games: %w", err)
	}
	if len(gameRows) > budget {
		return nil, fmt.Errorf("donor history: game row bound exceeded: %d > %d", len(gameRows), budget)
	}
	games := make([]marginrating.Game, 0, len(gameRows))
	for _, row := range gameRows {
		if row.Season < firstYear || row.Season > lastYear || row.GameID <= 0 {
			return nil, fmt.Errorf("donor history: malformed game row %d", row.GameID)
		}
		games = append(games, marginrating.Game{
			Season:    row.Season,
			StartTime: row.StartTime,
			HomeID:    row.HomeID,
			HomeScore: row.HomeScore,
			AwayID:    row.AwayID,
			AwayScore: row.AwayScore,
			Neutral:   row.Neutral,
		})
	}
	return games, nil
}
