package main

import (
	"testing"
	"time"

	"go.uber.org/zap"
	"gorm.io/gorm"

	"github.com/robby-barton/stats-go/internal/database"
	"github.com/robby-barton/stats-go/internal/espn"
	"github.com/robby-barton/stats-go/internal/marginrating"
	"github.com/robby-barton/stats-go/internal/sport"
)

func TestScheduleCommand_MarginDoesNotRequireAFlag(t *testing.T) {
	cmd, err := scheduleCommand(zap.NewNop().Sugar(), flowDB(t), "")
	if err != nil {
		t.Fatalf("scheduleCommand: %v", err)
	}
	if cmd.Flags().Lookup("fbs-margin-rating") != nil {
		t.Fatal("scheduled football margin ratings must not have an opt-in flag")
	}
}

// seedMarginRoutingWorld builds the minimal football world a margin snapshot
// needs: two FBS teams for 2025, the warm-up membership spine the recursive
// prior chain requires (every season from the 1935 version-2 warm-up needs
// non-empty FBS membership), and one 2024 donor game so the chain is
// non-degenerate.
func seedMarginRoutingWorld(t *testing.T, db *gorm.DB) {
	t.Helper()
	seedFlowSeason(t, db, 2025, sport.Football)
	var seasons []database.TeamSeason
	for year := marginrating.WarmUpSeasonV2; year <= 2024; year++ {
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

// TestDefaultRankingRunner_MarginRoutesFootballOnly verifies that the default
// football runner stores a shadow snapshot without changing normal publication
// or enabling the calculation for men's basketball.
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
		ss := scheduledSports(false)[0].schedule
		if deploy, err := ss.defaultRankingRunner(u, false)(); err != nil || !deploy {
			t.Fatalf("successful football ranking must trigger deploy; got deploy=%v, err=%v", deploy, err)
		}
		var rows []database.TeamWeekResult
		if err := db.Where("sport = ?", sport.Football).Find(&rows).Error; err != nil {
			t.Fatal(err)
		}
		if len(rows) != 2 {
			t.Fatalf("published %d ranking rows, want 2", len(rows))
		}
		var shadow []database.FBSMarginRatingSnapshot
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

	t.Run("men's basketball stores no snapshot", func(t *testing.T) {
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
		if deploy, err := ss.defaultRankingRunner(u, false)(); err != nil || !deploy {
			t.Fatalf("basketball runner must stay baseline; got deploy=%v, err=%v", deploy, err)
		}
		var shadow []database.FBSMarginRatingSnapshot
		if err := db.Find(&shadow).Error; err != nil {
			t.Fatal(err)
		}
		if len(shadow) != 0 {
			t.Fatalf("basketball stored %d shadow rows", len(shadow))
		}
	})
}
