package main

import (
	"testing"
	"time"

	"go.uber.org/zap"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/robby-barton/stats-go/internal/database"
	"github.com/robby-barton/stats-go/internal/espn"
	"github.com/robby-barton/stats-go/internal/marginrating"
	"github.com/robby-barton/stats-go/internal/sport"
)

// TestScheduleCommand_MarginFlagDefaultOffAndEnv verifies the opt-in live
// FBS margin rating flag: it is registered on the schedule command, defaults
// off, and its default follows the Compose FBS_MARGIN_RATING variable with
// the same unambiguous truthy spellings as NCAAW_POLLING.
func TestScheduleCommand_MarginFlagDefaultOffAndEnv(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	cmd, err := scheduleCommand(zap.NewNop().Sugar(), db, "")
	if err != nil {
		t.Fatalf("scheduleCommand: %v", err)
	}
	flag := cmd.Flags().Lookup("fbs-margin-rating")
	if flag == nil {
		t.Fatal("flag fbs-margin-rating is not registered")
	}
	if flag.DefValue != "false" {
		t.Errorf("fbs-margin-rating default = %q, want false", flag.DefValue)
	}

	for env, want := range map[string]bool{
		"":      false,
		"0":     false,
		"false": false,
		"off":   false,
		"yes":   true,
		"True":  true,
		"1":     true,
		"on":    true,
	} {
		if got := fbsMarginRatingDefault(env); got != want {
			t.Errorf("fbsMarginRatingDefault(%q) = %v, want %v", env, got, want)
		}
	}
}

// seedMarginRoutingWorld builds the minimal football world a margin snapshot
// needs: two FBS teams for 2025, the warm-up membership spine the recursive
// prior chain requires (every season from 2004 needs non-empty FBS
// membership), and one 2024 donor game so the chain is non-degenerate.
func seedMarginRoutingWorld(t *testing.T, db *gorm.DB) {
	t.Helper()
	seedFlowSeason(t, db, 2025, sport.Football)
	var seasons []database.TeamSeason
	for year := marginrating.WarmUpSeason; year <= 2024; year++ {
		seasons = append(seasons, database.TeamSeason{TeamID: 21, Year: year, FBS: 1, Sport: sport.Football})
	}
	seasons = append(seasons, database.TeamSeason{TeamID: 22, Year: 2024, FBS: 1, Sport: sport.Football})
	if err := db.Create(&seasons).Error; err != nil {
		t.Fatalf("seed warm-up membership: %v", err)
	}
	if err := db.Create(&database.Game{GameID: 5002, Season: 2024, Week: 6,
		HomeID: 21, AwayID: 22, HomeScore: 31, AwayScore: 24, Sport: sport.Football,
		StartTime: time.Date(2024, time.October, 5, 17, 0, 0, 0, time.UTC),
	}).Error; err != nil {
		t.Fatal(err)
	}
}

// TestDefaultRankingRunner_MarginRoutesFootballOnly proves the margin opt-in
// changes only the football runner: football stores a shadow snapshot for
// the latest window alongside the unchanged baseline publication, while
// men's basketball keeps the exact baseline runner even if the flag were
// miswired onto it.
func TestDefaultRankingRunner_MarginRoutesFootballOnly(t *testing.T) {
	t.Run("football stores a snapshot and still deploys", func(t *testing.T) {
		db := flowDB(t)
		seedMarginRoutingWorld(t, db)
		if err := db.Create(&database.Game{GameID: 5001, Season: 2025, Week: 2,
			StartTime: time.Date(2025, time.November, 20, 12, 0, 0, 0, time.UTC),
			HomeID:    21, AwayID: 22, HomeScore: 28, AwayScore: 14, Sport: sport.Football,
		}).Error; err != nil {
			t.Fatal(err)
		}
		u, err := newUpdater(zap.NewNop().Sugar(), db, espn.CollegeFootball)
		if err != nil {
			t.Fatal(err)
		}
		ss := sportSchedule{Name: footballScheduleName}
		if deploy, err := ss.defaultRankingRunner(u, false, true)(); err != nil || !deploy {
			t.Fatalf("successful margin-enabled ranking must trigger deploy; got deploy=%v, err=%v", deploy, err)
		}
		var rows []database.TeamWeekResult
		if err := db.Where("sport = ?", sport.Football).Find(&rows).Error; err != nil {
			t.Fatal(err)
		}
		if len(rows) != 2 {
			t.Fatalf("published %d ranking rows, want 2", len(rows))
		}
		var shadow []database.FBSMarginWeekRating
		if err := db.Find(&shadow).Error; err != nil {
			t.Fatal(err)
		}
		if len(shadow) != 2 {
			t.Fatalf("stored %d shadow rows, want 2", len(shadow))
		}
		// The snapshot key is the incumbent's published key: week 3 (the
		// latest game's week 2 + 1), regular phase.
		for _, row := range shadow {
			if row.Year != 2025 || row.Week != 3 || row.Postseason != 0 || row.Sport != sport.Football {
				t.Errorf("unexpected shadow row key: %+v", row)
			}
			if !row.ThroughKickoff.Equal(time.Date(2025, time.November, 20, 12, 0, 0, 0, time.UTC)) {
				t.Errorf("shadow cutoff = %s, want the latest kickoff", row.ThroughKickoff)
			}
			if row.ModelVersion == "" {
				t.Errorf("shadow row without model version: %+v", row)
			}
		}
	})

	t.Run("men's basketball ignores the flag", func(t *testing.T) {
		db := flowDB(t)
		seedFlowSeason(t, db, 2025, sport.Basketball)
		if err := db.Create(&database.Game{GameID: 5001, Season: 2025, Week: 2,
			StartTime: time.Date(2025, time.November, 20, 12, 0, 0, 0, time.UTC),
			HomeID:    21, AwayID: 22, HomeScore: 28, AwayScore: 14, Sport: sport.Basketball,
		}).Error; err != nil {
			t.Fatal(err)
		}
		u, err := newUpdater(zap.NewNop().Sugar(), db, espn.CollegeBasketball)
		if err != nil {
			t.Fatal(err)
		}
		ss := sportSchedule{Name: string(sport.Basketball)}
		if deploy, err := ss.defaultRankingRunner(u, false, true)(); err != nil || !deploy {
			t.Fatalf("basketball runner must stay baseline; got deploy=%v, err=%v", deploy, err)
		}
		var shadow []database.FBSMarginWeekRating
		if err := db.Find(&shadow).Error; err != nil {
			t.Fatal(err)
		}
		if len(shadow) != 0 {
			t.Fatalf("basketball stored %d shadow rows", len(shadow))
		}
	})
}
