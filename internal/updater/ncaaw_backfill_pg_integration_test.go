//go:build integration

package updater

import (
	"testing"

	"gorm.io/gorm"

	"github.com/robby-barton/stats-go/internal/database"
	"github.com/robby-barton/stats-go/internal/sport"
)

func TestIntegration_NCAAWBackfillOnPostgres(t *testing.T) {
	db := openUpdaterIntegrationDB(t)
	if err := database.MigrateSchema(db); err != nil {
		t.Fatal(err)
	}
	u := ncaawBackfillFixtureUpdater(t, db, defaultNCAAWBFFixture())

	men := database.TeamWeekResult{TeamID: 11, Year: 2027, Week: 1, Sport: sport.Basketball, Name: "Men", Fbs: true}
	if err := db.Create(&men).Error; err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := u.BackfillNCAAW(t.Context(), 2026, 2027, 0); err != nil {
			t.Fatal(err)
		}
		if rows := ncaawBFRankings(t, db, "sport = ? and year = ?", sport.WomensBasketball, 2027); len(rows) != 6 {
			t.Fatalf("published %d rows for 2027, want 6", len(rows))
		}
		if rows := ncaawBFRankings(t, db, "sport = ? and year = ?", sport.WomensBasketball, 2026); len(rows) != 0 {
			t.Fatalf("lookback unexpectedly published %d rows for 2026", len(rows))
		}
		rows := ncaawStatsWebJoin(t, db, "r.sport = ? AND r.year = ?",
			string(sport.WomensBasketball), 2026)
		if len(rows) != 0 {
			t.Fatalf("lookback unexpectedly published %d joined rows for 2026", len(rows))
		}
		if rows := ncaawBFRankings(t, db, "sport = ?", sport.Basketball); len(rows) != 1 || rows[0] != men {
			t.Fatalf("men's ranking changed: %v", rows)
		}
	}
	if err := u.BackfillNCAAW(t.Context(), 2025, 2026, 2026); err != nil {
		t.Fatal(err)
	}
	final := ncaawBFRankings(t, db, "sport = ? and year = ? and postseason = ?", sport.WomensBasketball, 2026, 1)
	if len(final) != 3 {
		t.Fatalf("published %d Final rows for 2026, want 3", len(final))
	}
	for _, row := range final {
		if row.Week != 0 {
			t.Errorf("Final row week = %d, want 0", row.Week)
		}
	}

	assertNCAAWStatsWebJoin(t, db)
}

// ncaawStatsWebJoin replays the representative ranking join the stats-web
// frontend builds: team_week_results joined to team_names on both team_id
// and sport, with the double precision final_raw carried through as a
// number. School IDs are shared across sports, so the join must stay scoped
// by both columns.
func ncaawStatsWebJoin(t *testing.T, db *gorm.DB, query string, args ...any) []ncaawJoinedRanking {
	t.Helper()
	var rows []ncaawJoinedRanking
	if err := db.Raw(`SELECT r.year, r.week, r.postseason, r.team_id,
		r.final_rank, r.final_raw, r.fbs, n.display_name
		FROM team_week_results r
		JOIN team_names n ON n.team_id = r.team_id AND n.sport = r.sport
		WHERE `+query, args...).Scan(&rows).Error; err != nil {
		t.Fatalf("stats-web join: %v", err)
	}
	return rows
}

type ncaawJoinedRanking struct {
	Year        int64   `gorm:"column:year"`
	Week        int64   `gorm:"column:week"`
	Postseason  int64   `gorm:"column:postseason"`
	TeamID      int64   `gorm:"column:team_id"`
	FinalRank   int64   `gorm:"column:final_rank"`
	FinalRaw    float64 `gorm:"column:final_raw"`
	Fbs         bool    `gorm:"column:fbs"`
	DisplayName string  `gorm:"column:display_name"`
}

// assertNCAAWStatsWebJoin checks the joined view of the published data:
// positive regular weeks, the postseason=1/week=0 Final, D-I fbs=true on
// every published women's row, per-sport names for shared school IDs, and
// double precision final_raw values identical to the stored rows.
func assertNCAAWStatsWebJoin(t *testing.T, db *gorm.DB) {
	t.Helper()

	// Seed sport-scoped names for the shared school ID 11 under men's and
	// football so the join cannot accidentally match a cross-sport row.
	for _, name := range []database.TeamName{
		{TeamID: 11, Sport: sport.Basketball, Name: "Huskies", DisplayName: "Men Huskies 11", IsActive: true},
		{TeamID: 11, Sport: sport.Football, Name: "Huskies", DisplayName: "Football Huskies 11", IsActive: true},
	} {
		if err := db.Create(&name).Error; err != nil {
			t.Fatalf("seed shared school team_names: %v", err)
		}
	}

	// The current season's weekly rows: the (team_id, sport) join surfaces
	// every published row with the women's name, positive regular weeks, and
	// D-I membership (fbs=true).
	regular := ncaawStatsWebJoin(t, db,
		"r.sport = ? AND r.year = ? AND r.postseason = 0", string(sport.WomensBasketball), 2027)
	if len(regular) != 6 {
		t.Fatalf("joined %d regular 2027 women's rows, want 6", len(regular))
	}
	for _, row := range regular {
		if row.Week <= 0 {
			t.Errorf("team %d regular week = %d, want a positive ESPN week", row.TeamID, row.Week)
		}
		if !row.Fbs {
			t.Errorf("team %d joined ranking row fbs=false, want D-I true", row.TeamID)
		}
		if want := ncaawDisplayName(t, db, row.TeamID); row.DisplayName != want {
			t.Errorf("team %d joined name = %q, want the sport-scoped women's name %q",
				row.TeamID, row.DisplayName, want)
		}
		if row.FinalRaw != ncaawPublishedFinalRaw(t, db, row.TeamID, row.Week) {
			t.Errorf("team %d week %d: joined final_raw does not match the stored double precision row",
				row.TeamID, row.Week)
		}
	}

	// The explicitly published 2025-26 Final snapshot: postseason=1,
	// week=0, D-I only, joined through the women's names.
	finalRows := ncaawStatsWebJoin(t, db,
		"r.sport = ? AND r.year = ? AND r.postseason = 1", string(sport.WomensBasketball), 2026)
	if len(finalRows) != 3 {
		t.Fatalf("joined %d Final rows for 2026, want 3", len(finalRows))
	}
	for _, row := range finalRows {
		if row.Week != 0 {
			t.Errorf("Final joined row week = %d, want 0", row.Week)
		}
		if !row.Fbs {
			t.Errorf("Final joined row team %d fbs=false, want D-I true", row.TeamID)
		}
		if want := ncaawDisplayName(t, db, row.TeamID); row.DisplayName != want {
			t.Errorf("Final joined row team %d name = %q, want the sport-scoped women's name %q",
				row.TeamID, row.DisplayName, want)
		}
	}

	// Shared school IDs stay scoped: joining the same ID under men's
	// basketball returns exactly the seeded men's snapshot with its own
	// name, and football (which has no rankings) returns nothing.
	mens := ncaawStatsWebJoin(t, db, "r.sport = ? AND r.year = ?", string(sport.Basketball), 2027)
	if len(mens) != 1 || mens[0].TeamID != 11 {
		t.Fatalf("men's joined rows = %v, want exactly the shared-school men's snapshot", mens)
	}
	if mens[0].DisplayName != "Men Huskies 11" {
		t.Errorf("men's joined name = %q, want the men's-only name", mens[0].DisplayName)
	}
	if football := ncaawStatsWebJoin(t, db, "r.sport = ?", string(sport.Football)); len(football) != 0 {
		t.Errorf("football joined rows = %v, want none (untouched)", football)
	}
}

// ncaawDisplayName reads the women's team_names entry for one school.
func ncaawDisplayName(t *testing.T, db *gorm.DB, teamID int64) string {
	t.Helper()
	var name database.TeamName
	if err := db.Where("team_id = ? and sport = ?", teamID, string(sport.WomensBasketball)).
		First(&name).Error; err != nil {
		t.Fatalf("read team_names (%d, ncaaw): %v", teamID, err)
	}
	return name.DisplayName
}

// ncaawPublishedFinalRaw reads the stored final_raw of one published
// women's snapshot row through the GORM model, for the join comparison.
func ncaawPublishedFinalRaw(t *testing.T, db *gorm.DB, teamID, week int64) float64 {
	t.Helper()
	var row database.TeamWeekResult
	if err := db.Where("sport = ? and year = ? and team_id = ? and week = ? and postseason = ?",
		string(sport.WomensBasketball), 2027, teamID, week, 0).
		First(&row).Error; err != nil {
		t.Fatalf("read published women's row (%d, week %d): %v", teamID, week, err)
	}
	return row.FinalRaw
}
