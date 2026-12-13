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

// loadHistory loads the donor data for one window: per-season FBS membership
// and per-season donor game rows for every season in [warmUp, year]. Rows are
// bounded to kickoffs strictly before the cutoff; each computation inside
// marginrating further filters rows to its own historical event time.
//
// Donor SQL contract: sport-filtered football games with no retries, no
// preseason (phase 0 regular or 1 postseason), non-negative, unequal scores,
// joined through team_seasons on
// (team_id, year, sport) so both sides were FBS members in the game's own
// season. Membership is read from the same table; team_week_results is never
// an input.
func loadHistory(tx *gorm.DB, warmUp, year int64, cutoff time.Time, maxGameRows int) (marginrating.History, error) {
	if warmUp > year {
		return marginrating.History{}, fmt.Errorf("donor history: warm-up season %d is after window year %d",
			warmUp, year)
	}

	history := marginrating.History{
		Membership: marginrating.Membership{},
		Games:      map[int64][]marginrating.Game{},
	}
	for season := warmUp; season <= year; season++ {
		history.Membership[season] = map[int64]bool{}
		history.Games[season] = []marginrating.Game{}
	}

	var membershipRows []struct {
		TeamID int64
		Year   int64
	}
	if err := tx.Table("team_seasons").
		Select("team_id, year").
		Where("sport = ? and fbs <> 0 and year between ? and ?", sport.Football, warmUp, year).
		Scan(&membershipRows).Error; err != nil {
		return marginrating.History{}, fmt.Errorf("donor history: membership: %w", err)
	}
	for _, row := range membershipRows {
		if row.TeamID <= 0 || row.Year < warmUp || row.Year > year {
			return marginrating.History{}, fmt.Errorf("donor history: malformed membership row %d/%d",
				row.TeamID, row.Year)
		}
		history.Membership[row.Year][row.TeamID] = true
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
		Where("games.season between ? and ?", warmUp, year).
		Where("games.start_time < ?", cutoff).
		Where("games.start_time > ?", modernFloor).
		Where("games.home_id <> games.away_id").
		Where("games.home_score >= 0 and games.away_score >= 0").
		Where("games.home_score <> games.away_score").
		Order("games.season asc, games.start_time asc, games.game_id asc").
		Limit(maxGameRows + 1).
		Scan(&gameRows).Error; err != nil {
		return marginrating.History{}, fmt.Errorf("donor history: games: %w", err)
	}
	if len(gameRows) > maxGameRows {
		return marginrating.History{}, fmt.Errorf("donor history: game row bound exceeded: %d > %d",
			len(gameRows), maxGameRows)
	}
	for _, row := range gameRows {
		if row.Season < warmUp || row.Season > year || row.GameID <= 0 {
			return marginrating.History{}, fmt.Errorf("donor history: malformed game row %d", row.GameID)
		}
		history.Games[row.Season] = append(history.Games[row.Season], marginrating.Game{
			Season:    row.Season,
			StartTime: row.StartTime,
			HomeID:    row.HomeID,
			HomeScore: row.HomeScore,
			AwayID:    row.AwayID,
			AwayScore: row.AwayScore,
			Neutral:   row.Neutral,
		})
	}
	return history, nil
}
