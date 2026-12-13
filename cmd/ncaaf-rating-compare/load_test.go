package main

import (
	"strings"
	"testing"
	"time"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/robby-barton/stats-go/internal/database"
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

func TestLoadHistoryFiltersAndBounds(t *testing.T) {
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
		{GameID: 10, Season: 2023, StartTime: cutoff.Add(-48 * time.Hour),
			HomeID: 1, HomeScore: 28, AwayID: 2, AwayScore: 14, Sport: "ncaaf"},
		// Neutral-site donor.
		{GameID: 11, Season: 2023, StartTime: cutoff.Add(-24 * time.Hour), Neutral: true,
			HomeID: 2, HomeScore: 21, AwayID: 3, AwayScore: 20, Sport: "ncaaf"},
		// Excluded: FCS opponent (donor membership join).
		{GameID: 12, Season: 2023, StartTime: cutoff.Add(-24 * time.Hour),
			HomeID: 1, HomeScore: 42, AwayID: 4, AwayScore: 7, Sport: "ncaaf"},
		// Excluded: retry placeholder.
		{GameID: 13, Season: 2023, StartTime: cutoff.Add(-24 * time.Hour), Retry: 1,
			HomeID: 1, HomeScore: 21, AwayID: 3, AwayScore: 14, Sport: "ncaaf"},
		// Excluded: preseason phase.
		{GameID: 14, Season: 2023, StartTime: cutoff.Add(-24 * time.Hour), Postseason: -1,
			HomeID: 1, HomeScore: 21, AwayID: 3, AwayScore: 14, Sport: "ncaaf"},
		// Included: postseason phase 1 (bowl, before the cutoff).
		{GameID: 15, Season: 2022, StartTime: cutoff.Add(-300 * 24 * time.Hour), Postseason: 1,
			HomeID: 1, HomeScore: 35, AwayID: 2, AwayScore: 28, Sport: "ncaaf"},
		// Excluded: zero-zero row.
		{GameID: 16, Season: 2023, StartTime: cutoff.Add(-24 * time.Hour),
			HomeID: 1, HomeScore: 0, AwayID: 3, AwayScore: 0, Sport: "ncaaf"},
		// Excluded: negative score.
		{GameID: 17, Season: 2023, StartTime: cutoff.Add(-24 * time.Hour),
			HomeID: 1, HomeScore: 7, AwayID: 3, AwayScore: -3, Sport: "ncaaf"},
		// Excluded: kickoff exactly at the cutoff (strictly before).
		{GameID: 18, Season: 2023, StartTime: cutoff,
			HomeID: 1, HomeScore: 7, AwayID: 3, AwayScore: 3, Sport: "ncaaf"},
		// Excluded: other sport.
		{GameID: 19, Season: 2023, StartTime: cutoff.Add(-24 * time.Hour),
			HomeID: 1, HomeScore: 70, AwayID: 9, AwayScore: 0, Sport: "ncaam"},
		// Excluded: season beyond the window year.
		{GameID: 20, Season: 2024, StartTime: cutoff.Add(-24 * time.Hour),
			HomeID: 1, HomeScore: 7, AwayID: 2, AwayScore: 3, Sport: "ncaaf"},
		// Excluded: a nonzero tied score is invalid for modern FBS too.
		{GameID: 21, Season: 2023, StartTime: cutoff.Add(-24 * time.Hour),
			HomeID: 1, HomeScore: 14, AwayID: 2, AwayScore: 14, Sport: "ncaaf"},
	}
	if err := db.Create(&games).Error; err != nil {
		t.Fatalf("seed games: %v", err)
	}

	history, err := loadHistory(db, 2022, 2023, cutoff, 100)
	if err != nil {
		t.Fatalf("loadHistory: %v", err)
	}
	if len(history.Membership[2023]) != 3 || len(history.Membership[2022]) != 2 {
		t.Fatalf("membership = %d/%d, want 3/2", len(history.Membership[2023]), len(history.Membership[2022]))
	}
	if !history.Membership.FBS(2023, 1) || history.Membership.FBS(2023, 4) ||
		history.Membership.FBS(2023, 9) {
		t.Fatalf("membership flags wrong: %v", history.Membership)
	}
	if len(history.Games[2023]) != 2 || len(history.Games[2022]) != 1 {
		t.Fatalf("donor games = %d/2023, %d/2022, want 2/1",
			len(history.Games[2023]), len(history.Games[2022]))
	}
	// Every season in range has an explicit entry (package contract).
	for _, season := range []int64{2022, 2023} {
		if _, ok := history.Games[season]; !ok {
			t.Fatalf("season %d missing from history", season)
		}
	}
	if history.Games[2023][0].Neutral {
		t.Fatal("game 10 must not be neutral")
	}
	if history.Games[2022][0].Neutral {
		t.Fatal("game 15 must not be neutral")
	}
}

func TestLoadHistoryRejectsRowBound(t *testing.T) {
	db := setupHistoryDB(t)
	seasons := []database.TeamSeason{
		{TeamID: 1, Year: 2023, FBS: 1, Sport: "ncaaf"},
		{TeamID: 2, Year: 2023, FBS: 1, Sport: "ncaaf"},
	}
	if err := db.Create(&seasons).Error; err != nil {
		t.Fatalf("seed team_seasons: %v", err)
	}
	cutoff := time.Date(2023, time.October, 3, 4, 0, 0, 0, time.UTC)
	if err := db.Create(&database.Game{GameID: 10, Season: 2023,
		StartTime: cutoff.Add(-time.Hour), HomeID: 1, HomeScore: 7, AwayID: 2, AwayScore: 3,
		Sport: "ncaaf"}).Error; err != nil {
		t.Fatalf("seed game: %v", err)
	}
	if _, err := loadHistory(db, 2023, 2023, cutoff, 0); err == nil ||
		!strings.Contains(err.Error(), "bound") {
		t.Fatalf("zero bound must fail: %v", err)
	}
}

func TestLoadHistoryRejectsWarmUpAfterYear(t *testing.T) {
	db := setupHistoryDB(t)
	if _, err := loadHistory(db, 2024, 2023, time.Now(), 100); err == nil ||
		!strings.Contains(err.Error(), "warm-up season") {
		t.Fatalf("warm-up after window year must fail: %v", err)
	}
}
