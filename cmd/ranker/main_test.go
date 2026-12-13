package main

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/robby-barton/stats-go/internal/database"
	"github.com/robby-barton/stats-go/internal/sport"
)

// ---------------------------------------------------------------------------
// Ranker CLI tests on SQLite
//
// The real command surface (rootCommand) runs against a seeded SQLite DB:
// per-sport isolation, the --top/--rating output modes, and the football-only
// --fcs division switch.
// ---------------------------------------------------------------------------

const rankerYear = "2024"

// seedRankerDB loads three disjoint sports' worth of teams and games:
//   - ncaaf:  FBS Alpha beats FBS Beta, plus a separate FCS-only game
//   - ncaam:  MBB Alpha beats MBB Beta
//   - ncaaw:  no rows at all
func seedRankerDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("opening sqlite: %v", err)
	}
	if err := db.AutoMigrate(
		&database.TeamName{}, &database.TeamSeason{}, &database.Game{}, &database.TeamWeekResult{},
	); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	names := []database.TeamName{
		{TeamID: 1, Name: "FBS Alpha", Sport: sport.Football, IsActive: true},
		{TeamID: 2, Name: "FBS Beta", Sport: sport.Football, IsActive: true},
		{TeamID: 11, Name: "FCS Xray", Sport: sport.Football, IsActive: true},
		{TeamID: 12, Name: "FCS Yankee", Sport: sport.Football, IsActive: true},
		{TeamID: 31, Name: "MBB Alpha", Sport: sport.Basketball, IsActive: true},
		{TeamID: 32, Name: "MBB Beta", Sport: sport.Basketball, IsActive: true},
	}
	if err := db.Create(&names).Error; err != nil {
		t.Fatalf("seed team names: %v", err)
	}

	seasons := []database.TeamSeason{
		{TeamID: 1, Year: 2024, FBS: 1, Conf: "SEC", Sport: sport.Football},
		{TeamID: 2, Year: 2024, FBS: 1, Conf: "SEC", Sport: sport.Football},
		{TeamID: 11, Year: 2024, FBS: 0, Conf: "MVFC", Sport: sport.Football},
		{TeamID: 12, Year: 2024, FBS: 0, Conf: "MVFC", Sport: sport.Football},
		{TeamID: 31, Year: 2024, FBS: 1, Conf: "Big East", Sport: sport.Basketball},
		{TeamID: 32, Year: 2024, FBS: 1, Conf: "Big East", Sport: sport.Basketball},
	}
	if err := db.Create(&seasons).Error; err != nil {
		t.Fatalf("seed team seasons: %v", err)
	}

	games := []database.Game{
		{GameID: 601001, Season: 2024, Week: 1, Sport: sport.Football,
			HomeID: 1, HomeScore: 30, AwayID: 2, AwayScore: 14},
		{GameID: 601002, Season: 2024, Week: 1, Sport: sport.Football,
			HomeID: 11, HomeScore: 24, AwayID: 12, AwayScore: 21},
		{GameID: 602001, Season: 2024, Week: 5, Sport: sport.Basketball,
			HomeID: 31, HomeScore: 71, AwayID: 32, AwayScore: 66},
	}
	if err := db.Create(&games).Error; err != nil {
		t.Fatalf("seed games: %v", err)
	}
	return db
}

// runRanker executes the real rootCommand with args and returns its stdout.
func runRanker(t *testing.T, db *gorm.DB, args ...string) (string, error) {
	t.Helper()

	// The ranking printers write to os.Stdout via the table mirror, so swap
	// the process stdout for a pipe while the command runs.
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	os.Stdout = w

	cmd := rootCommand(db)
	cmd.SetArgs(args)
	cmdErr := cmd.Execute()

	w.Close()
	os.Stdout = old

	var out bytes.Buffer
	if _, err := out.ReadFrom(r); err != nil {
		t.Fatalf("reading stdout: %v", err)
	}
	return out.String(), cmdErr
}

// TestRankerCLISportIsolation proves each sport command ranks only its own
// sport's persisted rows: men's output has no football teams, football
// output has no men's teams, and the women's command — with no ncaaw rows at
// all — fails closed instead of silently ranking another sport's data.
func TestRankerCLISportIsolation(t *testing.T) {
	db := seedRankerDB(t)

	out, err := runRanker(t, db, "ncaam", "-y", rankerYear)
	if err != nil {
		t.Fatalf("ncaam: %v", err)
	}
	if !strings.Contains(out, "MBB Alpha") || !strings.Contains(out, "MBB Beta") {
		t.Errorf("ncaam output missing its own teams:\n%s", out)
	}
	if strings.Contains(out, "FBS Alpha") || strings.Contains(out, "FCS Xray") {
		t.Errorf("ncaam output leaked football teams:\n%s", out)
	}

	out, err = runRanker(t, db, "ncaaf", "-y", rankerYear)
	if err != nil {
		t.Fatalf("ncaaf: %v", err)
	}
	if !strings.Contains(out, "FBS Alpha") || !strings.Contains(out, "FBS Beta") {
		t.Errorf("ncaaf output missing its own teams:\n%s", out)
	}
	if strings.Contains(out, "MBB Alpha") || strings.Contains(out, "FCS Xray") {
		t.Errorf("ncaaf output leaked other-division or other-sport teams:\n%s", out)
	}

	// ncaaw has no rows: the strict latest-window resolution must refuse to
	// rank anything, proving ncaam rows do not leak across sports.
	_, err = runRanker(t, db, "ncaaw", "-y", rankerYear)
	if err == nil || !strings.Contains(err.Error(), "no rankable games") {
		t.Errorf("ncaaw with no data: err = %v, want a no-rankable-games failure", err)
	}
}

// TestRankerCLITopAndRating proves the --top and --rating output modes:
// --top 1 prints exactly one ranked row (the winner), and --rating prints
// the SRS-only table (no SoS/Total columns).
func TestRankerCLITopAndRating(t *testing.T) {
	db := seedRankerDB(t)

	out, err := runRanker(t, db, "ncaaf", "-y", rankerYear, "-t", "1")
	if err != nil {
		t.Fatalf("ncaaf --top 1: %v", err)
	}
	if !strings.Contains(out, "FBS Alpha") {
		t.Errorf("--top 1 output missing the undefeated top team:\n%s", out)
	}
	if strings.Contains(out, "FBS Beta") {
		t.Errorf("--top 1 printed more than one row:\n%s", out)
	}

	out, err = runRanker(t, db, "ncaaf", "-y", rankerYear, "--rating")
	if err != nil {
		t.Fatalf("ncaaf --rating: %v", err)
	}
	if !strings.Contains(out, "SRS") {
		t.Errorf("--rating output missing the SRS column:\n%s", out)
	}
	if strings.Contains(out, "SoS") || strings.Contains(out, "Total") {
		t.Errorf("--rating output leaked the ranking-table columns:\n%s", out)
	}
}

// TestRankerCLIFCSFootballOnly proves --fcs is registered on the football
// command only, and ranks the lower division instead of the FBS teams.
func TestRankerCLIFCSFootballOnly(t *testing.T) {
	db := seedRankerDB(t)

	for _, sportName := range []string{"ncaam", "ncaaw"} {
		cmd := rootCommand(db)
		sub, _, err := cmd.Find([]string{sportName})
		if err != nil {
			t.Fatalf("find %s: %v", sportName, err)
		}
		if sub.Flags().Lookup("fcs") != nil {
			t.Errorf("%s registers --fcs, want football only", sportName)
		}
	}

	out, err := runRanker(t, db, "ncaaf", "-y", rankerYear, "--fcs")
	if err != nil {
		t.Fatalf("ncaaf --fcs: %v", err)
	}
	if !strings.Contains(out, "FCS Xray") || !strings.Contains(out, "FCS Yankee") {
		t.Errorf("--fcs output missing the FCS teams:\n%s", out)
	}
	if strings.Contains(out, "FBS Alpha") || strings.Contains(out, "FBS Beta") {
		t.Errorf("--fcs output leaked FBS teams:\n%s", out)
	}
}
