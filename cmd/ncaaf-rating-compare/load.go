package main

import (
	"fmt"
	"time"

	"gorm.io/gorm"

	"github.com/robby-barton/stats-go/internal/database"
	"github.com/robby-barton/stats-go/internal/marginrating"
	"github.com/robby-barton/stats-go/internal/sport"
)

// modernFloor excludes rows with zero or pre-2000 start times ("modern
// times" guard): such rows carry unusable kickoff instants even when their
// season label looks plausible.
//
//nolint:gochecknoglobals // immutable, computed once; matches the loader's pinned-boundary convention
var modernFloor = time.Date(2000, time.January, 1, 0, 0, 0, 0, time.UTC)

// priorInput is the cold donor data of one target year, loaded once per run
// and reused by every window of that year. Membership covers every season in
// [warmUp, year] (the target season's own membership is included here so a
// window needs no further membership query); game rows cover the prior
// seasons [warmUp, year-1] only.
type priorInput struct {
	history marginrating.History
	// gameRows is the number of donor rows the prior input consumed from
	// the shared per-window row budget.
	gameRows int
}

// Donor SQL contract (shared by both loaders below): sport-filtered football
// games with no retries, no preseason (phase 0 regular or 1 postseason),
// non-negative, unequal scores, joined through team_seasons on
// (team_id, year, sport) so both sides were FBS members in the game's own
// season. Membership is read from the same table; team_week_results is never
// an input. Every computation inside marginrating further filters rows to
// its own historical event time and re-validates shape.

// loadPriorInput loads the cold prior input for one target year: per-season
// FBS membership for [warmUp, year] and per-season donor game rows for
// [warmUp, year-1]. Rows are bounded to kickoffs strictly before the prior
// chain's latest event time, PriorCutoff(year-1) — never to a window cutoff.
// That bound is cutoff-independent by construction, so an early first
// manifest window of a year cannot restrict the prior (or any later window).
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
func loadPriorInput(tx *gorm.DB, warmUp, year int64, maxGameRows int) (priorInput, error) {
	if warmUp > year {
		return priorInput{}, fmt.Errorf("donor history: warm-up season %d is after window year %d",
			warmUp, year)
	}

	input := priorInput{history: marginrating.History{
		Membership: marginrating.Membership{},
		Games:      map[int64][]marginrating.Game{},
	}}
	for season := warmUp; season <= year; season++ {
		input.history.Membership[season] = map[int64]bool{}
		input.history.Games[season] = []marginrating.Game{}
	}

	var membershipRows []struct {
		TeamID int64
		Year   int64
	}
	if err := tx.Table("team_seasons").
		Select("team_id, year").
		Where("sport = ? and fbs <> 0 and year between ? and ?", sport.Football, warmUp, year).
		Scan(&membershipRows).Error; err != nil {
		return priorInput{}, fmt.Errorf("donor history: membership: %w", err)
	}
	for _, row := range membershipRows {
		if row.TeamID <= 0 || row.Year < warmUp || row.Year > year {
			return priorInput{}, fmt.Errorf("donor history: malformed membership row %d/%d",
				row.TeamID, row.Year)
		}
		input.history.Membership[row.Year][row.TeamID] = true
	}

	games, err := loadDonorGames(tx, warmUp, year-1, marginrating.PriorCutoff(year-1), maxGameRows)
	if err != nil {
		return priorInput{}, err
	}
	for _, game := range games {
		input.history.Games[game.Season] = append(input.history.Games[game.Season], game)
	}
	input.gameRows = len(games)
	return input, nil
}

// loadWindowGames loads the narrow same-season donor rows for one window:
// season year only, kickoffs strictly before the window cutoff. budget is
// the per-window donor row bound left after the year's prior input
// (maxGameRows minus its consumed rows); exceeding it fails closed, so the
// combined prior-plus-window read of any single window stays within the
// original total per-window bound.
func loadWindowGames(tx *gorm.DB, year int64, cutoff time.Time, budget int) ([]marginrating.Game, error) {
	return loadDonorGames(tx, year, year, cutoff, budget)
}

func loadDonorGames(tx *gorm.DB, firstYear, lastYear int64, cutoff time.Time, budget int) ([]marginrating.Game, error) {
	if budget < 0 {
		return nil, fmt.Errorf("donor history: negative donor row budget")
	}
	var gameRows []database.Game
	if err := tx.Model(&database.Game{}).
		Select("games.game_id, games.season, games.start_time, games.home_id, "+
			"games.home_score, games.away_id, games.away_score, games.neutral").
		Joins("join team_seasons th on th.team_id = games.home_id and th.year = games.season "+
			"and th.sport = games.sport and th.fbs <> 0").
		Joins("join team_seasons ta on ta.team_id = games.away_id and ta.year = games.season "+
			"and ta.sport = games.sport and ta.fbs <> 0").
		Where("games.sport = ?", sport.Football).
		Where("games.retry = 0").
		Where("games.postseason in (?)", []int64{0, 1}).
		Where("games.season between ? and ?", firstYear, lastYear).
		Where("games.start_time < ?", cutoff).
		Where("games.start_time > ?", modernFloor).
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
