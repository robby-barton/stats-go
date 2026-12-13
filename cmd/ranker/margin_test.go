package main

import (
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/robby-barton/stats-go/internal/database"
	"github.com/robby-barton/stats-go/internal/marginrating"
	"github.com/robby-barton/stats-go/internal/sport"
)

// ---------------------------------------------------------------------------
// Opt-in FBS margin-strength preview tests on SQLite
//
// The --fbs-margin-rating flag computes the deployed version-2 margin rating
// through the shared window helper and substitutes it for the composite's
// 40% strength slot. Every test here seeds the version-2 warm-up spine the
// recursive prior chain requires (non-empty FBS membership for every season
// from 1935 on), mirroring cmd/updater's margin routing test.
// ---------------------------------------------------------------------------

const (
	marginAlpha = "FBS Alpha"
	marginBeta  = "FBS Beta"
)

// seedMarginStrengthDB builds the minimal version-2 world: FBS teams 1 and 2
// for every season of the warm-up spine (the prior chain fails closed
// without membership for each of them), one 2023 donor game so the chain is
// non-degenerate (Alpha beat Beta), and one 2024 week-1 game with a real
// kickoff so explicit-week and latest-window cutoffs differ. It mirrors
// seedRankerDB's shape but with real kickoff instants, which the donor
// predicates require (zero/sentinel start times are rejected).
func seedMarginStrengthDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("opening sqlite: %v", err)
	}
	if err := db.AutoMigrate(
		&database.TeamName{}, &database.TeamSeason{}, &database.Game{},
		&database.TeamWeekResult{}, &database.FBSMarginRatingSnapshot{},
	); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	if err := db.Create(&[]database.TeamName{
		{TeamID: 1, Name: marginAlpha, Sport: sport.Football, IsActive: true},
		{TeamID: 2, Name: marginBeta, Sport: sport.Football, IsActive: true},
	}).Error; err != nil {
		t.Fatalf("seed team names: %v", err)
	}

	var seasons []database.TeamSeason
	for year := marginrating.WarmUpSeasonV2; year <= 2024; year++ {
		seasons = append(seasons,
			database.TeamSeason{TeamID: 1, Year: year, FBS: 1, Conf: "SEC", Sport: sport.Football},
			database.TeamSeason{TeamID: 2, Year: year, FBS: 1, Conf: "SEC", Sport: sport.Football},
		)
	}
	if err := db.Create(&seasons).Error; err != nil {
		t.Fatalf("seed warm-up membership: %v", err)
	}

	if err := db.Create(&[]database.Game{
		// The prior-chain donor: Alpha beat Beta in 2023.
		{GameID: 7001, Season: 2023, Week: 11, Sport: sport.Football,
			HomeID: 1, HomeScore: 31, AwayID: 2, AwayScore: 24,
			StartTime: time.Date(2023, 11, 18, 17, 0, 0, 0, time.UTC)},
		// Week 1 of 2024: the explicit-week anchor and (via the inclusive
		// latest-window convention) the latest-kickoff cutoff row.
		{GameID: 7002, Season: 2024, Week: 1, Sport: sport.Football,
			HomeID: 1, HomeScore: 30, AwayID: 2, AwayScore: 14,
			StartTime: time.Date(2024, 9, 7, 17, 0, 0, 0, time.UTC)},
	}).Error; err != nil {
		t.Fatalf("seed games: %v", err)
	}
	return db
}

// addMarginGame inserts one more 2024 game into a seeded world.
func addMarginGame(t *testing.T, db *gorm.DB, game database.Game) {
	t.Helper()
	if err := db.Create(&game).Error; err != nil {
		t.Fatalf("seed extra game: %v", err)
	}
}

// week1Cutoff is the derived explicit-week-1 cutoff of the seeded world:
// midnight Eastern on the Tuesday of the week-1 anchor's calendar week
// (2024-09-03 00:00 ET = 04:00 UTC).
func week1Cutoff() time.Time { return time.Date(2024, 9, 3, 4, 0, 0, 0, time.UTC) }

// marginRowValue returns the last column of the team's printed table row.
func marginRowValue(t *testing.T, out, team string) string {
	t.Helper()
	for _, line := range strings.Split(out, "\n") {
		if !strings.Contains(line, team) {
			continue
		}
		cells := strings.Split(line, "│")
		if len(cells) < 2 {
			t.Fatalf("unparseable table row %q", line)
		}
		value := strings.TrimSpace(cells[len(cells)-2])
		if value == "" {
			t.Fatalf("table row for %q has an empty value column: %q", team, line)
		}
		return value
	}
	t.Fatalf("no table row for %q in output:\n%s", team, out)
	return ""
}

// marginPoints runs the standalone margin-strength rating and parses both
// teams' raw points.
func marginPoints(t *testing.T, db *gorm.DB, args ...string) map[string]float64 {
	t.Helper()
	out, err := runRanker(t, db, args...)
	if err != nil {
		t.Fatalf("ranker %v: %v\n%s", args, err, out)
	}
	points := map[string]float64{}
	for _, team := range []string{marginAlpha, marginBeta} {
		value, err := parsePoints(marginRowValue(t, out, team))
		if err != nil {
			t.Fatalf("parsing %s points from %v: %v", team, value, err)
		}
		points[team] = value
	}
	return points
}

func parsePoints(value string) (float64, error) {
	var points float64
	if _, err := fmt.Sscanf(strings.TrimSpace(value), "%f", &points); err != nil {
		return 0, err
	}
	return points, nil
}

// TestRankerCLIMarginStrengthFootballOnly proves the flag is registered on
// the football command only and cannot combine with the FCS switch (the
// margin field is the exact FBS set).
func TestRankerCLIMarginStrengthFootballOnly(t *testing.T) {
	db := seedMarginStrengthDB(t)

	for _, sportName := range []string{"ncaam", "ncaaw"} {
		cmd := rootCommand(db)
		sub, _, err := cmd.Find([]string{sportName})
		if err != nil {
			t.Fatalf("find %s: %v", sportName, err)
		}
		if sub.Flags().Lookup("fbs-margin-rating") != nil {
			t.Errorf("%s registers --fbs-margin-rating, want football only", sportName)
		}
	}

	if _, err := runRanker(t, db, "ncaaf", "-y", rankerYear, "--fcs", "--fbs-margin-rating"); err == nil ||
		!strings.Contains(err.Error(), "cannot be combined with --fcs") {
		t.Errorf("--fbs-margin-rating with --fcs: err = %v, want an FCS refusal", err)
	}
}

// TestRankerCLIMarginStrengthWarmUpFloor proves seasons at or before the
// version-2 warm-up are refused (the first published model output is 1936).
func TestRankerCLIMarginStrengthWarmUpFloor(t *testing.T) {
	db := seedMarginStrengthDB(t)

	_, err := runRanker(t, db, "ncaaf", "-y", "1935", "--fbs-margin-rating")
	if err == nil || !strings.Contains(err.Error(), "warm-up season 1935") {
		t.Errorf("-y 1935: err = %v, want a warm-up refusal", err)
	}
}

// TestRankerCLIMarginStrengthWindowGates proves the preview refuses
// unresolved, wrong-season, missing-explicit-week, preseason, and
// future-kickoff windows instead of silently previewing unrelated data.
func TestRankerCLIMarginStrengthWindowGates(t *testing.T) {
	t.Run("missing explicit week", func(t *testing.T) {
		db := seedMarginStrengthDB(t)
		// Week 2 is particularly important: it is both absent in the games
		// table and the label of the latest window the loader falls back to.
		_, err := runRanker(t, db, "ncaaf", "-y", "2024", "-w", "2", "--fbs-margin-rating")
		if err == nil || !strings.Contains(err.Error(), "explicit week 2") {
			t.Errorf("explicit week with no games: err = %v, want a refusal", err)
		}
	})

	t.Run("negative week", func(t *testing.T) {
		db := seedMarginStrengthDB(t)
		_, err := runRanker(t, db, "ncaaf", "-y", "2024", "-w", "-1", "--fbs-margin-rating")
		if err == nil || !strings.Contains(err.Error(), "--week must not be negative") {
			t.Errorf("negative week: err = %v, want a refusal", err)
		}
	})

	t.Run("wrong-season latest window", func(t *testing.T) {
		db := seedMarginStrengthDB(t)
		_, err := runRanker(t, db, "ncaaf", "-y", "2025", "--fbs-margin-rating")
		if err == nil || !strings.Contains(err.Error(), "resolves from season 2024") {
			t.Errorf("season without games: err = %v, want a wrong-season refusal", err)
		}
	})

	t.Run("preseason phase", func(t *testing.T) {
		db := seedMarginStrengthDB(t)
		// A preseason placeholder stored after every regular game becomes the
		// latest window's anchor; phase -1 is not a rankable window.
		addMarginGame(t, db, database.Game{
			GameID: 7003, Season: 2024, Week: 0, Postseason: -1, Sport: sport.Football,
			HomeID: 1, HomeScore: 0, AwayID: 2, AwayScore: 0,
			StartTime: time.Date(2024, 9, 14, 17, 0, 0, 0, time.UTC),
		})
		_, err := runRanker(t, db, "ncaaf", "-y", "2024", "--fbs-margin-rating")
		if err == nil || !strings.Contains(err.Error(), "unsupported stored phase -1") {
			t.Errorf("preseason anchor: err = %v, want a phase refusal", err)
		}
	})

	t.Run("future kickoff", func(t *testing.T) {
		db := seedMarginStrengthDB(t)
		// A scheduled-but-unplayed latest game must not enter a preview
		// claimed to be computed through its kickoff.
		addMarginGame(t, db, database.Game{
			GameID: 7004, Season: 2024, Week: 2, Sport: sport.Football,
			HomeID: 2, HomeScore: 0, AwayID: 1, AwayScore: 0,
			StartTime: time.Now().AddDate(0, 0, 14).UTC(),
		})
		_, err := runRanker(t, db, "ncaaf", "-y", "2024", "--fbs-margin-rating")
		if err == nil || !strings.Contains(err.Error(), "in the future") {
			t.Errorf("future latest kickoff: err = %v, want a future-kickoff refusal", err)
		}
		_, err = runRanker(t, db, "ncaaf", "-y", "2024", "-w", "2", "--fbs-margin-rating")
		if err == nil || !strings.Contains(err.Error(), "ranking cutoff") {
			t.Errorf("future explicit cutoff: err = %v, want a future-cutoff refusal", err)
		}
	})
}

// TestRankerCLIMarginStrengthExplicitStrict proves the explicit-week
// convention: the derived Tuesday cutoff is compared strictly, so a donor
// game kicking off exactly at the cutoff is excluded (matching the
// comparison CLI), while the same game one second earlier is included.
func TestRankerCLIMarginStrengthExplicitStrict(t *testing.T) {
	args := []string{"ncaaf", "-y", "2024", "-w", "1", "--rating", "--fbs-margin-rating"}

	baseline := marginPoints(t, seedMarginStrengthDB(t), args...)

	atCutoff := seedMarginStrengthDB(t)
	addMarginGame(t, atCutoff, database.Game{
		GameID: 7005, Season: 2024, Week: 2, Sport: sport.Football,
		HomeID: 1, HomeScore: 10, AwayID: 2, AwayScore: 7,
		StartTime: week1Cutoff(),
	})
	atCutoffPoints := marginPoints(t, atCutoff, args...)

	beforeCutoff := seedMarginStrengthDB(t)
	addMarginGame(t, beforeCutoff, database.Game{
		GameID: 7005, Season: 2024, Week: 2, Sport: sport.Football,
		HomeID: 1, HomeScore: 10, AwayID: 2, AwayScore: 7,
		StartTime: week1Cutoff().Add(-time.Second),
	})
	beforeCutoffPoints := marginPoints(t, beforeCutoff, args...)

	if atCutoffPoints[marginAlpha] != baseline[marginAlpha] ||
		atCutoffPoints[marginBeta] != baseline[marginBeta] {
		t.Errorf("a game at the explicit cutoff leaked into the strict solve: "+
			"baseline %v, at-cutoff %v", baseline, atCutoffPoints)
	}
	if beforeCutoffPoints[marginAlpha] == baseline[marginAlpha] {
		t.Errorf("a game one second before the explicit cutoff did not enter the solve: "+
			"baseline %v, before-cutoff %v", baseline, beforeCutoffPoints)
	}
}

// TestRankerCLIMarginStrengthLatestInclusive proves the latest-window
// convention: the cutoff is the latest stored kickoff itself and the
// comparison is inclusive, so the boundary cohort that triggered the run
// enters the solve (unlike the strict explicit-week path over the same
// data).
func TestRankerCLIMarginStrengthLatestInclusive(t *testing.T) {
	db := seedMarginStrengthDB(t)
	explicit := marginPoints(t, db, "ncaaf", "-y", "2024", "-w", "1", "--rating", "--fbs-margin-rating")
	latest := marginPoints(t, db, "ncaaf", "-y", "2024", "--rating", "--fbs-margin-rating")

	if explicit[marginAlpha] == latest[marginAlpha] {
		t.Errorf("the latest window's inclusive cutoff cohort did not enter the solve: "+
			"explicit %v, latest %v", explicit, latest)
	}
}

// TestRankerCLIMarginStrengthFinalPhase proves a postseason latest window is
// accepted with the inclusive convention and titled as a final.
func TestRankerCLIMarginStrengthFinalPhase(t *testing.T) {
	db := seedMarginStrengthDB(t)
	addMarginGame(t, db, database.Game{
		GameID: 7006, Season: 2024, Week: 15, Postseason: 1, Sport: sport.Football,
		HomeID: 2, HomeScore: 28, AwayID: 1, AwayScore: 21,
		StartTime: time.Date(2024, 12, 21, 17, 0, 0, 0, time.UTC),
	})

	out, err := runRanker(t, db, "ncaaf", "-y", "2024", "--rating", "--fbs-margin-rating")
	if err != nil {
		t.Fatalf("final latest window: %v\n%s", err, out)
	}
	if !strings.Contains(out, "Final") {
		t.Errorf("postseason window output missing the Final title:\n%s", out)
	}
	if !strings.Contains(out, "MARGIN PTS") {
		t.Errorf("postseason window output missing the margin-points table:\n%s", out)
	}
}

// TestRankerCLIMarginStrengthOutputModes proves the printed surfaces:
// the composite keeps its existing format (with the strength rank column
// honestly labeled), the standalone --rating table prints margin-strength
// points with units (never mislabeled SRS), --top is honored, and the
// flags-off output is byte-for-byte the incumbent's.
func TestRankerCLIMarginStrengthOutputModes(t *testing.T) {
	db := seedMarginStrengthDB(t)

	t.Run("composite table", func(t *testing.T) {
		out, err := runRanker(t, db, "ncaaf", "-y", "2024", "-w", "1", "--fbs-margin-rating")
		if err != nil {
			t.Fatalf("composite: %v\n%s", err, out)
		}
		if !strings.Contains(out, "│ STR") || strings.Contains(out, "│ SRS") {
			t.Errorf("composite table must label the strength-rank column STR, not SRS:\n%s", out)
		}
		if !strings.Contains(out, "Strength: FBS margin-strength points (model fbs-margin-week-rating/2)") {
			t.Errorf("composite output missing the strength model line:\n%s", out)
		}

		// Deterministic composite math: explicit week 1 has no current-season
		// games before the cutoff, so both records are the neutral 0.5 and
		// SOS norms to zero; Alpha's 2023 win gives it the top strength
		// norm of 1.0, Beta's 0.0.
		alpha, err := parsePoints(marginRowValue(t, out, marginAlpha))
		if err != nil {
			t.Fatalf("parsing alpha total: %v", err)
		}
		beta, err := parsePoints(marginRowValue(t, out, marginBeta))
		if err != nil {
			t.Fatalf("parsing beta total: %v", err)
		}
		if diff := alpha - beta; math.Abs(diff-0.40) > 1e-9 {
			t.Errorf("composite totals %f/%f: the strength slot must contribute exactly the 0.40 weight (diff %f)",
				alpha, beta, diff)
		}
	})

	t.Run("standalone rating table", func(t *testing.T) {
		out, err := runRanker(t, db, "ncaaf", "-y", "2024", "-w", "1", "--rating", "--fbs-margin-rating")
		if err != nil {
			t.Fatalf("rating: %v\n%s", err, out)
		}
		if !strings.Contains(out, "MARGIN PTS") {
			t.Errorf("standalone output missing the Margin Pts column:\n%s", out)
		}
		if strings.Contains(out, "SRS") {
			t.Errorf("standalone margin output must not be labeled SRS:\n%s", out)
		}
	})

	t.Run("top honored", func(t *testing.T) {
		out, err := runRanker(t, db, "ncaaf", "-y", "2024", "-w", "1", "-t", "1", "--rating", "--fbs-margin-rating")
		if err != nil {
			t.Fatalf("rating --top 1: %v\n%s", err, out)
		}
		if !strings.Contains(out, marginAlpha) {
			t.Errorf("--top 1 output missing the top team:\n%s", out)
		}
		if strings.Contains(out, marginBeta) {
			t.Errorf("--top 1 printed more than one row:\n%s", out)
		}
	})

	t.Run("flags off unchanged", func(t *testing.T) {
		out, err := runRanker(t, db, "ncaaf", "-y", "2024", "-w", "1")
		if err != nil {
			t.Fatalf("baseline: %v\n%s", err, out)
		}
		if !strings.Contains(out, "SRS") {
			t.Errorf("baseline output missing the SRS column:\n%s", out)
		}
		if strings.Contains(out, "MARGIN PTS") || strings.Contains(out, "Strength:") || strings.Contains(out, "│ STR") {
			t.Errorf("baseline output leaked strength-mode surface:\n%s", out)
		}
	})
}

// TestRankerCLIMarginStrengthDegenerateField proves the degenerate guard: a
// world whose margin points are all equal (no donor games anywhere, so the
// prior chain and the window solve both collapse to zero) normalizes to
// zero for every team and ties the composite — never NaN.
func TestRankerCLIMarginStrengthDegenerateField(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("opening sqlite: %v", err)
	}
	if err := db.AutoMigrate(
		&database.TeamName{}, &database.TeamSeason{}, &database.Game{},
		&database.TeamWeekResult{}, &database.FBSMarginRatingSnapshot{},
	); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if err := db.Create(&[]database.TeamName{
		{TeamID: 1, Name: marginAlpha, Sport: sport.Football, IsActive: true},
		{TeamID: 2, Name: marginBeta, Sport: sport.Football, IsActive: true},
	}).Error; err != nil {
		t.Fatalf("seed team names: %v", err)
	}
	var seasons []database.TeamSeason
	for year := marginrating.WarmUpSeasonV2; year <= 2024; year++ {
		seasons = append(seasons,
			database.TeamSeason{TeamID: 1, Year: year, FBS: 1, Conf: "SEC", Sport: sport.Football},
			database.TeamSeason{TeamID: 2, Year: year, FBS: 1, Conf: "SEC", Sport: sport.Football},
		)
	}
	if err := db.Create(&seasons).Error; err != nil {
		t.Fatalf("seed warm-up membership: %v", err)
	}
	// Only the week-1 anchor game (after the explicit cutoff, so no margin
	// points exist anywhere): the whole field is degenerate.
	addMarginGame(t, db, database.Game{
		GameID: 7002, Season: 2024, Week: 1, Sport: sport.Football,
		HomeID: 1, HomeScore: 30, AwayID: 2, AwayScore: 14,
		StartTime: time.Date(2024, 9, 7, 17, 0, 0, 0, time.UTC),
	})

	out, err := runRanker(t, db, "ncaaf", "-y", "2024", "-w", "1", "--fbs-margin-rating")
	if err != nil {
		t.Fatalf("degenerate field: %v\n%s", err, out)
	}
	alpha, err := parsePoints(marginRowValue(t, out, marginAlpha))
	if err != nil {
		t.Fatalf("parsing alpha total: %v", err)
	}
	if alpha != 0.225 || strings.Contains(out, "NaN") {
		t.Errorf("degenerate composite total = %f, want 0.225 (0.5*0.45) with no NaN:\n%s", alpha, out)
	}
}

// TestRankerCLIMarginStrengthWritesNothing proves the preview is pure: a
// successful opt-in run persists no rows anywhere — no shadow snapshots, no
// published ranking rows, no game mutations — and a failing run falls back
// to nothing (it errors instead of printing a differently-scoped composite).
func TestRankerCLIMarginStrengthWritesNothing(t *testing.T) {
	db := seedMarginStrengthDB(t)

	var gamesBefore, snapshotsBefore, resultsBefore int64
	for _, check := range []struct {
		query any
		count *int64
	}{
		{&database.Game{}, &gamesBefore},
		{&database.FBSMarginRatingSnapshot{}, &snapshotsBefore},
		{&database.TeamWeekResult{}, &resultsBefore},
	} {
		if err := db.Model(check.query).Count(check.count).Error; err != nil {
			t.Fatalf("counting before: %v", err)
		}
	}

	if _, err := runRanker(t, db, "ncaaf", "-y", "2024", "-w", "1", "--fbs-margin-rating"); err != nil {
		t.Fatalf("successful preview: %v", err)
	}

	for _, check := range []struct {
		name   string
		query  any
		count  int64
		before int64
	}{
		{"games", &database.Game{}, gamesBefore, gamesBefore},
		{"fbs_margin_rating_snapshots", &database.FBSMarginRatingSnapshot{}, snapshotsBefore, snapshotsBefore},
		{"team_week_results", &database.TeamWeekResult{}, resultsBefore, resultsBefore},
	} {
		var after int64
		if err := db.Model(check.query).Count(&after).Error; err != nil {
			t.Fatalf("counting %s after: %v", check.name, err)
		}
		if after != check.before {
			t.Errorf("%s rows changed: before %d, after %d", check.name, check.before, after)
		}
	}

	// And a refused window never falls back to the incumbent composite.
	if _, err := runRanker(t, db, "ncaaf", "-y", "2024", "-w", "9", "--fbs-margin-rating"); err == nil {
		t.Error("refused window: want an error, got a silent fallback composite")
	}
}
