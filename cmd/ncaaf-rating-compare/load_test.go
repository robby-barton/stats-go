package main

import (
	"strings"
	"testing"
	"time"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/robby-barton/stats-go/internal/database"
	"github.com/robby-barton/stats-go/internal/marginrating"
)

// setupHistoryDB opens an in-memory SQLite database with the donor tables
// migrated.
func setupHistoryDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("failed to open sqlite: %v", err)
	}
	if err := db.AutoMigrate(&database.Game{}, &database.TeamSeason{}); err != nil {
		t.Fatalf("failed to migrate: %v", err)
	}
	return db
}

// donorRow builds a valid modern FBS-vs-FBS donor row.
func donorRow(id int64, season int64, at time.Time, home, homeScore, away, awayScore int64) database.Game {
	return database.Game{GameID: id, Season: season, StartTime: at,
		HomeID: home, HomeScore: homeScore, AwayID: away, AwayScore: awayScore, Sport: "ncaaf"}
}

func TestLoadPriorInputFiltersAndBounds(t *testing.T) {
	db := setupHistoryDB(t)
	seasons := []database.TeamSeason{
		{TeamID: 1, Year: 2023, FBS: 1, Sport: "ncaaf"},
		{TeamID: 2, Year: 2023, FBS: 1, Sport: "ncaaf"},
		{TeamID: 3, Year: 2023, FBS: 1, Sport: "ncaaf"},
		{TeamID: 4, Year: 2023, FBS: 0, Sport: "ncaaf"}, // FCS donor
		{TeamID: 1, Year: 2022, FBS: 1, Sport: "ncaaf"},
		{TeamID: 2, Year: 2022, FBS: 1, Sport: "ncaaf"},
		{TeamID: 9, Year: 2023, FBS: 1, Sport: "ncaam"}, // other-sport membership
	}
	if err := db.Create(&seasons).Error; err != nil {
		t.Fatalf("seed team_seasons: %v", err)
	}

	cutoff := time.Date(2023, time.October, 3, 4, 0, 0, 0, time.UTC)
	games := []database.Game{
		// Regular FBS-vs-FBS donor.
		donorRow(10, 2023, cutoff.Add(-48*time.Hour), 1, 28, 2, 14),
		// Neutral-site donor.
		{GameID: 11, Season: 2023, StartTime: cutoff.Add(-24 * time.Hour), Neutral: true,
			HomeID: 2, HomeScore: 21, AwayID: 3, AwayScore: 20, Sport: "ncaaf"},
		// Excluded: FCS opponent (donor membership join).
		donorRow(12, 2023, cutoff.Add(-24*time.Hour), 1, 42, 4, 7),
		// Excluded: retry placeholder.
		{GameID: 13, Season: 2023, StartTime: cutoff.Add(-24 * time.Hour), Retry: 1,
			HomeID: 1, HomeScore: 21, AwayID: 3, AwayScore: 14, Sport: "ncaaf"},
		// Excluded: preseason phase.
		{GameID: 14, Season: 2023, StartTime: cutoff.Add(-24 * time.Hour), Postseason: -1,
			HomeID: 1, HomeScore: 21, AwayID: 3, AwayScore: 14, Sport: "ncaaf"},
		// Included in the prior input: postseason phase 1 (bowl, before the
		// prior cutoff).
		{GameID: 15, Season: 2022, StartTime: cutoff.Add(-300 * 24 * time.Hour), Postseason: 1,
			HomeID: 1, HomeScore: 35, AwayID: 2, AwayScore: 28, Sport: "ncaaf"},
		// Excluded: zero-zero row.
		donorRow(16, 2023, cutoff.Add(-24*time.Hour), 1, 0, 3, 0),
		// Excluded: negative score.
		donorRow(17, 2023, cutoff.Add(-24*time.Hour), 1, 7, 3, -3),
		// Excluded: kickoff exactly at the cutoff (strictly before).
		donorRow(18, 2023, cutoff, 1, 7, 3, 3),
		// Excluded: other sport.
		{GameID: 19, Season: 2023, StartTime: cutoff.Add(-24 * time.Hour),
			HomeID: 1, HomeScore: 70, AwayID: 9, AwayScore: 0, Sport: "ncaam"},
		// Excluded: season beyond the window year.
		donorRow(20, 2024, cutoff.Add(-24*time.Hour), 1, 7, 2, 3),
		// Excluded: a nonzero tied score is invalid for modern FBS too.
		donorRow(21, 2023, cutoff.Add(-24*time.Hour), 1, 14, 2, 14),
	}
	if err := db.Create(&games).Error; err != nil {
		t.Fatalf("seed games: %v", err)
	}

	input, err := loadPriorInput(db, 2022, 2023, 100)
	if err != nil {
		t.Fatalf("loadPriorInput: %v", err)
	}
	history := input.history
	if len(history.Membership[2023]) != 3 || len(history.Membership[2022]) != 2 {
		t.Fatalf("membership = %d/%d, want 3/2", len(history.Membership[2023]), len(history.Membership[2022]))
	}
	if !history.Membership.FBS(2023, 1) || history.Membership.FBS(2023, 4) ||
		history.Membership.FBS(2023, 9) {
		t.Fatalf("membership flags wrong: %v", history.Membership)
	}
	// The prior input carries prior-season rows only; the target season's
	// rows come from the per-window loader.
	if len(history.Games[2022]) != 1 || len(history.Games[2023]) != 0 {
		t.Fatalf("prior games = %d/2022, %d/2023, want 1/0",
			len(history.Games[2022]), len(history.Games[2023]))
	}
	// Every season in range has an explicit entry (package contract).
	for _, season := range []int64{2022, 2023} {
		if _, ok := history.Games[season]; !ok {
			t.Fatalf("season %d missing from history", season)
		}
	}
	if history.Games[2022][0].Neutral {
		t.Fatal("game 15 must not be neutral")
	}
	if input.gameRows != 1 {
		t.Fatalf("prior input consumed %d rows, want 1", input.gameRows)
	}
}

func TestLoadPriorInputBoundedByPriorCutoffNotWindowCutoff(t *testing.T) {
	db := setupHistoryDB(t)
	seasons := []database.TeamSeason{
		{TeamID: 1, Year: 2023, FBS: 1, Sport: "ncaaf"},
		{TeamID: 2, Year: 2023, FBS: 1, Sport: "ncaaf"},
		{TeamID: 1, Year: 2022, FBS: 1, Sport: "ncaaf"},
		{TeamID: 2, Year: 2022, FBS: 1, Sport: "ncaaf"},
	}
	if err := db.Create(&seasons).Error; err != nil {
		t.Fatalf("seed team_seasons: %v", err)
	}
	priorCutoff := marginrating.PriorCutoff(2022) // Jan 31, 08:00 Eastern, 2023
	games := []database.Game{
		// Late 2022-season bowl just inside the prior cutoff: must load even
		// though every regular-season 2023 window cutoff is much later, and
		// the loader takes no window cutoff at all — the prior bound is the
		// fixed historical event time, so no manifest window (early or late)
		// can restrict the prior input.
		donorRow(10, 2022, priorCutoff.Add(-24*time.Hour), 1, 35, 2, 28),
		// At or after the prior cutoff: excluded from the prior input.
		donorRow(11, 2022, priorCutoff, 1, 21, 2, 17),
		// Target-season row: never prior input.
		donorRow(12, 2023, priorCutoff.Add(24*time.Hour), 1, 28, 2, 14),
	}
	if err := db.Create(&games).Error; err != nil {
		t.Fatalf("seed games: %v", err)
	}

	input, err := loadPriorInput(db, 2022, 2023, 100)
	if err != nil {
		t.Fatalf("loadPriorInput: %v", err)
	}
	if len(input.history.Games[2022]) != 1 {
		t.Fatalf("prior games = %d, want 1 (bowl inside the prior cutoff must load)", len(input.history.Games[2022]))
	}
	if len(input.history.Games[2023]) != 0 {
		t.Fatalf("target-season rows leaked into prior input: %d", len(input.history.Games[2023]))
	}
}

func TestLoadPriorInputRejectsRowBound(t *testing.T) {
	db := setupHistoryDB(t)
	seasons := []database.TeamSeason{
		{TeamID: 1, Year: 2023, FBS: 1, Sport: "ncaaf"},
		{TeamID: 2, Year: 2023, FBS: 1, Sport: "ncaaf"},
		{TeamID: 1, Year: 2022, FBS: 1, Sport: "ncaaf"},
		{TeamID: 2, Year: 2022, FBS: 1, Sport: "ncaaf"},
	}
	if err := db.Create(&seasons).Error; err != nil {
		t.Fatalf("seed team_seasons: %v", err)
	}
	kickoff := time.Date(2022, time.September, 3, 4, 0, 0, 0, time.UTC)
	if err := db.Create(&database.Game{GameID: 10, Season: 2022, StartTime: kickoff,
		HomeID: 1, HomeScore: 7, AwayID: 2, AwayScore: 3, Sport: "ncaaf"}).Error; err != nil {
		t.Fatalf("seed game: %v", err)
	}
	if _, err := loadPriorInput(db, 2022, 2023, 0); err == nil ||
		!strings.Contains(err.Error(), "bound") {
		t.Fatalf("zero bound must fail: %v", err)
	}
}

func TestLoadPriorInputRejectsWarmUpAfterYear(t *testing.T) {
	db := setupHistoryDB(t)
	if _, err := loadPriorInput(db, 2024, 2023, time.Now().Nanosecond()); err == nil ||
		!strings.Contains(err.Error(), "warm-up season") {
		t.Fatalf("warm-up after window year must fail: %v", err)
	}
}

func TestLoadWindowGamesNarrowSeasonAndCutoff(t *testing.T) {
	db := setupHistoryDB(t)
	seasons := []database.TeamSeason{
		{TeamID: 1, Year: 2023, FBS: 1, Sport: "ncaaf"},
		{TeamID: 2, Year: 2023, FBS: 1, Sport: "ncaaf"},
		{TeamID: 1, Year: 2022, FBS: 1, Sport: "ncaaf"},
		{TeamID: 2, Year: 2022, FBS: 1, Sport: "ncaaf"},
	}
	if err := db.Create(&seasons).Error; err != nil {
		t.Fatalf("seed team_seasons: %v", err)
	}
	cutoff := time.Date(2023, time.October, 3, 4, 0, 0, 0, time.UTC)
	games := []database.Game{
		donorRow(10, 2023, cutoff.Add(-48*time.Hour), 1, 28, 2, 14),
		// Eligible for a later window only: after this window's cutoff.
		donorRow(11, 2023, cutoff.Add(48*time.Hour), 1, 21, 2, 17),
		// Prior-season row: never a same-season window row.
		donorRow(12, 2022, cutoff.Add(-300*24*time.Hour), 1, 35, 2, 28),
		// Excluded: other sport.
		{GameID: 13, Season: 2023, StartTime: cutoff.Add(-24 * time.Hour),
			HomeID: 1, HomeScore: 70, AwayID: 9, AwayScore: 0, Sport: "ncaam"},
	}
	if err := db.Create(&games).Error; err != nil {
		t.Fatalf("seed games: %v", err)
	}

	got, err := loadWindowGames(db, 2023, cutoff, 100)
	if err != nil {
		t.Fatalf("loadWindowGames: %v", err)
	}
	if len(got) != 1 || got[0].HomeID != 1 || got[0].Season != 2023 {
		t.Fatalf("window games = %+v, want the single 2023 donor", got)
	}
}

func TestLoadWindowGamesLaterWindowSeesLaterRows(t *testing.T) {
	db := setupHistoryDB(t)
	seasons := []database.TeamSeason{
		{TeamID: 1, Year: 2023, FBS: 1, Sport: "ncaaf"},
		{TeamID: 2, Year: 2023, FBS: 1, Sport: "ncaaf"},
	}
	if err := db.Create(&seasons).Error; err != nil {
		t.Fatalf("seed team_seasons: %v", err)
	}
	early := time.Date(2023, time.September, 6, 4, 0, 0, 0, time.UTC)
	late := time.Date(2023, time.November, 8, 5, 0, 0, 0, time.UTC)
	games := []database.Game{
		donorRow(10, 2023, early.Add(-24*time.Hour), 1, 28, 2, 14),
		donorRow(11, 2023, late.Add(-24*time.Hour), 2, 21, 1, 17),
	}
	if err := db.Create(&games).Error; err != nil {
		t.Fatalf("seed games: %v", err)
	}

	// Manifest order is early window first; the later window must still see
	// the rows between the cutoffs.
	earlyRows, err := loadWindowGames(db, 2023, early, 100)
	if err != nil {
		t.Fatalf("early window: %v", err)
	}
	lateRows, err := loadWindowGames(db, 2023, late, 100)
	if err != nil {
		t.Fatalf("late window: %v", err)
	}
	if len(earlyRows) != 1 || len(lateRows) != 2 {
		t.Fatalf("rows = %d (early), %d (late), want 1 and 2", len(earlyRows), len(lateRows))
	}
}

func TestLoadWindowGamesBudgetFailsClosed(t *testing.T) {
	db := setupHistoryDB(t)
	seasons := []database.TeamSeason{
		{TeamID: 1, Year: 2023, FBS: 1, Sport: "ncaaf"},
		{TeamID: 2, Year: 2023, FBS: 1, Sport: "ncaaf"},
		{TeamID: 1, Year: 2022, FBS: 1, Sport: "ncaaf"},
		{TeamID: 2, Year: 2022, FBS: 1, Sport: "ncaaf"},
	}
	if err := db.Create(&seasons).Error; err != nil {
		t.Fatalf("seed team_seasons: %v", err)
	}
	// One prior-season row consumes budget 1 of a total budget 2; two
	// target-season rows then exceed the preserved total.
	games := []database.Game{
		donorRow(10, 2022, time.Date(2022, time.September, 3, 4, 0, 0, 0, time.UTC), 1, 35, 2, 28),
		donorRow(11, 2023, time.Date(2023, time.September, 2, 4, 0, 0, 0, time.UTC), 1, 28, 2, 14),
		donorRow(12, 2023, time.Date(2023, time.September, 9, 4, 0, 0, 0, time.UTC), 1, 21, 2, 17),
	}
	if err := db.Create(&games).Error; err != nil {
		t.Fatalf("seed games: %v", err)
	}
	input, err := loadPriorInput(db, 2022, 2023, 2)
	if err != nil {
		t.Fatalf("loadPriorInput: %v", err)
	}
	if input.gameRows != 1 {
		t.Fatalf("prior rows = %d, want 1", input.gameRows)
	}
	if _, err := loadWindowGames(db, 2023, time.Date(2023, time.October, 3, 4, 0, 0, 0, time.UTC),
		2-input.gameRows); err == nil || !strings.Contains(err.Error(), "bound") {
		t.Fatalf("window rows beyond the preserved total budget must fail: %v", err)
	}
	beforeSeason := time.Date(2023, time.August, 1, 4, 0, 0, 0, time.UTC)
	if got, err := loadWindowGames(db, 2023, beforeSeason, 0); err != nil || len(got) != 0 {
		t.Fatalf("no-row window should fit a fully used prior budget: got %d games, err %v", len(got), err)
	}
	inSeason := time.Date(2023, time.October, 3, 4, 0, 0, 0, time.UTC)
	if _, err := loadWindowGames(db, 2023, inSeason, 0); err == nil || !strings.Contains(err.Error(), "bound") {
		t.Fatalf("a window with games must fail when the prior fully used the budget: %v", err)
	}
}
