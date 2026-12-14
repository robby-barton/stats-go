package main

import (
	"bytes"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/robby-barton/stats-go/internal/database"
	"github.com/robby-barton/stats-go/internal/ranking"
	"github.com/robby-barton/stats-go/internal/sport"
)

// ---------------------------------------------------------------------------
// Opt-in AP-aligned composite weight ramp tests (`--ap-weights`)
//
// The ramp reweights the --margin-rating preview's composite by the resolved
// ranking week: 30/60/10 through week 4, a linear +2.5 record / -4 margin /
// +1.5 SOS pp-per-week ramp across weeks 5-13, and 55/20/25 from week 14 and
// for finals. Every test here reuses the margin-preview SQLite fixtures and
// stays hermetic: no network, no Postgres, no writes.
// ---------------------------------------------------------------------------

// TestAPCompositeWeightsSchedule pins the resolved-week schedule: the early
// anchor (weeks 1-4 clamp to 30/60/10), the interior ramp steps (the
// spec's week 8/9/10 anchors among them), the late anchor (week 14 onward is
// 55/20/25), and finals — including a postseason window whose stored week is
// small, which must still be a final.
func TestAPCompositeWeightsSchedule(t *testing.T) {
	weights := func(record, strength, sos int64) ranking.CompositeWeights {
		return ranking.CompositeWeights{
			Record:   float64(record) / 1000,
			Strength: float64(strength) / 1000,
			SOS:      float64(sos) / 1000,
		}
	}
	for _, tt := range []struct {
		week       int64
		postseason bool
		want       ranking.CompositeWeights
		label      string
	}{
		{week: 1, want: weights(300, 600, 100), label: "week 1"},
		{week: 3, want: weights(300, 600, 100), label: "week 3"},
		{week: 4, want: weights(300, 600, 100), label: "week 4"},
		{week: 5, want: weights(325, 560, 115), label: "week 5"},
		{week: 8, want: weights(400, 440, 160), label: "week 8"},
		{week: 9, want: weights(425, 400, 175), label: "week 9"},
		{week: 10, want: weights(450, 360, 190), label: "week 10"},
		{week: 13, want: weights(525, 240, 235), label: "week 13"},
		{week: 14, want: weights(550, 200, 250), label: "week 14"},
		{week: 20, want: weights(550, 200, 250), label: "week 20"},
		{week: 2, postseason: true, want: weights(550, 200, 250), label: "final"},
	} {
		got, label := apCompositeWeights(ranking.Input{Week: tt.week, Postseason: tt.postseason})
		if got != tt.want {
			t.Errorf("week %d (postseason %v): weights = %+v, want %+v",
				tt.week, tt.postseason, got, tt.want)
		}
		if label != tt.label {
			t.Errorf("week %d (postseason %v): label = %q, want %q", tt.week, tt.postseason, label, tt.label)
		}
		if err := got.Validate(); err != nil {
			t.Errorf("week %d (postseason %v): weights invalid: %v", tt.week, tt.postseason, err)
		}
	}
}

// TestRankerCLIAPWeightsFootballOnly proves --ap-weights is registered on
// the football command only, beside the margin preview it reweights.
func TestRankerCLIAPWeightsFootballOnly(t *testing.T) {
	db := seedMarginStrengthDB(t)

	for _, sportName := range []string{"ncaam", "ncaaw"} {
		cmd := rootCommand(db)
		sub, _, err := cmd.Find([]string{sportName})
		if err != nil {
			t.Fatalf("find %s: %v", sportName, err)
		}
		if sub.Flags().Lookup("ap-weights") != nil {
			t.Errorf("%s registers --ap-weights, want football only", sportName)
		}
	}

	if sub, _, err := rootCommand(db).Find([]string{"ncaaf"}); err != nil {
		t.Fatalf("find ncaaf: %v", err)
	} else if sub.Flags().Lookup("ap-weights") == nil {
		t.Error("ncaaf does not register --ap-weights")
	}
}

// TestRankerCLIAPWeightsArgumentRejection proves the combination refusals
// fire on the arguments alone, before any database work: even a season with
// no data at all fails with the flag error, never a load error.
func TestRankerCLIAPWeightsArgumentRejection(t *testing.T) {
	db := seedMarginStrengthDB(t)

	t.Run("without margin-rating", func(t *testing.T) {
		// 1999 has no teams or games: any DB-backed path would fail on the
		// load, so reaching the flag error proves it precedes the database.
		_, err := runRanker(t, db, "ncaaf", "-y", "1999", "--ap-weights")
		if err == nil || !strings.Contains(err.Error(), "--ap-weights requires --margin-rating") {
			t.Errorf("bare --ap-weights: err = %v, want a requires-margin-rating refusal", err)
		}
	})

	t.Run("with fcs", func(t *testing.T) {
		_, err := runRanker(t, db, "ncaaf", "-y", "2024", "-f", "--margin-rating", "--ap-weights")
		if err == nil || !strings.Contains(err.Error(), "FBS only") {
			t.Errorf("--fcs --ap-weights: err = %v, want an FBS-only refusal", err)
		}
	})

	t.Run("with rating", func(t *testing.T) {
		_, err := runRanker(t, db, "ncaaf", "-y", "2024", "--rating", "--margin-rating", "--ap-weights")
		if err == nil || !strings.Contains(err.Error(), "no composite to weight") {
			t.Errorf("--rating --ap-weights: err = %v, want a no-composite refusal", err)
		}
	})

	t.Run("other sports reject the flag itself", func(t *testing.T) {
		for _, sportName := range []string{"ncaam", "ncaaw"} {
			_, err := runRanker(t, db, sportName, "-y", rankerYear, "--ap-weights")
			if err == nil || !strings.Contains(err.Error(), "unknown flag") {
				t.Errorf("%s --ap-weights: err = %v, want an unknown-flag failure", sportName, err)
			}
		}
	})
}

// runRankerStreams executes the real rootCommand and returns both output
// streams: the stdout tables and the stderr diagnostics (the effective
// AP-weight preview line and cobra's error text).
func runRankerStreams(t *testing.T, db *gorm.DB, args ...string) (string, string, error) {
	t.Helper()

	oldOut, oldErr := os.Stdout, os.Stderr
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		t.Fatalf("stderr pipe: %v", err)
	}
	os.Stdout, os.Stderr = outW, errW

	cmd := rootCommand(db)
	cmd.SetArgs(args)
	cmdErr := cmd.Execute()

	outW.Close()
	errW.Close()
	os.Stdout, os.Stderr = oldOut, oldErr

	var out, errOut bytes.Buffer
	if _, err := out.ReadFrom(outR); err != nil {
		t.Fatalf("reading stdout: %v", err)
	}
	if _, err := errOut.ReadFrom(errR); err != nil {
		t.Fatalf("reading stderr: %v", err)
	}
	return out.String(), errOut.String(), cmdErr
}

// compositeDiff runs the composite table and returns the top-team total minus
// the bottom-team total. In the neutral fixtures below the only nonzero slot
// is the strength slot, so the diff isolates that slot's effective weight.
func compositeDiff(t *testing.T, db *gorm.DB, args ...string) float64 {
	t.Helper()
	out, _, err := runRankerStreams(t, db, args...)
	if err != nil {
		t.Fatalf("ranker %v: %v\n%s", args, err, out)
	}
	alpha, err := parsePoints(marginRowValue(t, out, marginAlpha))
	if err != nil {
		t.Fatalf("parsing alpha total: %v", err)
	}
	beta, err := parsePoints(marginRowValue(t, out, marginBeta))
	if err != nil {
		t.Fatalf("parsing beta total: %v", err)
	}
	return alpha - beta
}

// seedRampWeek8DB extends the margin fixture with a 2024 slate whose
// pre-cutoff games give Alpha a 2-1 record to Beta's 1-2 (record diff 0.2)
// and whose SOS solutions are mathematically distinct (Alpha's SOS norm is
// exactly 1, Beta's 0), so both composites' top-bottom total differences are
// exact and noise-immune: fixed = 0.45*0.2 + 0.40 + 0.15 = 0.64, and the
// AP week-8 ramp = 0.40*0.2 + 0.44 + 0.16 = 0.68. The week-8 game anchors
// the explicit week-8 window but kicks off after its Tuesday cutoff, so it
// never enters the computation.
func seedRampWeek8DB(t *testing.T) *gorm.DB {
	t.Helper()
	db := seedMarginStrengthDB(t)
	if err := db.Create(&[]database.Game{
		{GameID: 7201, Season: 2024, Week: 3, Sport: sport.Football,
			HomeID: 2, HomeScore: 21, AwayID: 1, AwayScore: 14,
			StartTime: time.Date(2024, 9, 21, 17, 0, 0, 0, time.UTC)},
		{GameID: 7202, Season: 2024, Week: 5, Sport: sport.Football,
			HomeID: 1, HomeScore: 35, AwayID: 2, AwayScore: 28,
			StartTime: time.Date(2024, 10, 5, 17, 0, 0, 0, time.UTC)},
		// The week-8 anchor: after the week-8 Tuesday cutoff.
		{GameID: 7204, Season: 2024, Week: 8, Sport: sport.Football,
			HomeID: 1, HomeScore: 30, AwayID: 2, AwayScore: 14,
			StartTime: time.Date(2024, 10, 19, 17, 0, 0, 0, time.UTC)},
	}).Error; err != nil {
		t.Fatalf("seed ramp games: %v", err)
	}
	return db
}

// TestRankerCLIAPWeightsWeek8 anchors the ramp end-to-end: the explicit
// week-8 preview prints the effective 40/44/16 weights and the composite's
// strength slot moves from the fixed 0.40 to exactly 0.44, while the same
// run without --ap-weights keeps the fixed weights and prints no weight line.
func TestRankerCLIAPWeightsWeek8(t *testing.T) {
	db := seedRampWeek8DB(t)

	out, errOut, err := runRankerStreams(t, db, "ncaaf", "-y", "2024", "-w", "8",
		"--margin-rating", "--ap-weights")
	if err != nil {
		t.Fatalf("week 8 preview: %v\n%s%s", err, errOut, out)
	}
	const wantLine = "AP-aligned composite weights (week 8): record 40.0%, margin 44.0%, SOS 16.0%"
	if !strings.Contains(errOut, wantLine) {
		t.Errorf("week 8 stderr missing the effective-weights line %q:\n%s", wantLine, errOut)
	}
	apWeek8Args := []string{"ncaaf", "-y", "2024", "-w", "8", "--margin-rating", "--ap-weights"}
	if diff := compositeDiff(t, db, apWeek8Args...); math.Abs(diff-0.68) > 1e-9 {
		t.Errorf("week 8 composite diff = %f, want exactly 0.68 (0.40*0.2 record + 0.44 strength + 0.16 SOS)", diff)
	}

	// The fixed preview on the same data: no weight line, 0.40 strength slot.
	_, errOut, err = runRankerStreams(t, db, "ncaaf", "-y", "2024", "-w", "8", "--margin-rating")
	if err != nil {
		t.Fatalf("fixed week 8 preview: %v", err)
	}
	if strings.Contains(errOut, "AP-aligned") {
		t.Errorf("fixed preview printed an AP weight line:\n%s", errOut)
	}
	if diff := compositeDiff(t, db, "ncaaf", "-y", "2024", "-w", "8", "--margin-rating"); math.Abs(diff-0.64) > 1e-9 {
		t.Errorf("fixed week 8 composite diff = %f, want exactly 0.64 (0.45*0.2 record + 0.40 strength + 0.15 SOS)", diff)
	}
}

// TestRankerCLIAPWeightsEarlyClamp proves weeks before the ramp's start use
// the flat early schedule end-to-end: week 1 clamps to 30/60/10, so the
// strength (margin) slot weighs 0.60 instead of the fixed 0.40.
func TestRankerCLIAPWeightsEarlyClamp(t *testing.T) {
	db := seedMarginStrengthDB(t)

	_, errOut, err := runRankerStreams(t, db, "ncaaf", "-y", "2024", "-w", "1",
		"--margin-rating", "--ap-weights")
	if err != nil {
		t.Fatalf("week 1 preview: %v", err)
	}
	const wantLine = "AP-aligned composite weights (week 1): record 30.0%, margin 60.0%, SOS 10.0%"
	if !strings.Contains(errOut, wantLine) {
		t.Errorf("week 1 stderr missing the effective-weights line %q:\n%s", wantLine, errOut)
	}
	apWeek1Args := []string{"ncaaf", "-y", "2024", "-w", "1", "--margin-rating", "--ap-weights"}
	if diff := compositeDiff(t, db, apWeek1Args...); math.Abs(diff-0.60) > 1e-9 {
		t.Errorf("week 1 composite strength diff = %f, want exactly 0.60", diff)
	}
}

// TestRankerCLIAPWeightsFinalPhase proves a postseason latest window is a
// final regardless of its stored week: the effective weights are 55/20/25.
// The fixture's records (2-1 vs 1-2), SOS solutions, and strength norms are
// all mathematically distinct, so the expected composite difference is
// exact: 0.55*0.2 record + 0.20 strength + 0.25 SOS = 0.56.
func TestRankerCLIAPWeightsFinalPhase(t *testing.T) {
	db := seedMarginStrengthDB(t)
	if err := db.Create(&[]database.Game{
		{GameID: 7301, Season: 2024, Week: 8, Sport: sport.Football,
			HomeID: 1, HomeScore: 28, AwayID: 2, AwayScore: 21,
			StartTime: time.Date(2024, 10, 19, 17, 0, 0, 0, time.UTC)},
		{GameID: 7302, Season: 2024, Week: 15, Postseason: 1, Sport: sport.Football,
			HomeID: 2, HomeScore: 28, AwayID: 1, AwayScore: 21,
			StartTime: time.Date(2024, 12, 21, 17, 0, 0, 0, time.UTC)},
	}).Error; err != nil {
		t.Fatalf("seed bowl games: %v", err)
	}

	_, errOut, err := runRankerStreams(t, db, "ncaaf", "-y", "2024", "--margin-rating", "--ap-weights")
	if err != nil {
		t.Fatalf("final preview: %v", err)
	}
	const wantLine = "AP-aligned composite weights (final): record 55.0%, margin 20.0%, SOS 25.0%"
	if !strings.Contains(errOut, wantLine) {
		t.Errorf("final stderr missing the effective-weights line %q:\n%s", wantLine, errOut)
	}
	if diff := compositeDiff(t, db, "ncaaf", "-y", "2024", "--margin-rating", "--ap-weights"); math.Abs(diff-0.56) > 1e-9 {
		t.Errorf("final composite diff = %f, want exactly 0.56", diff)
	}
}

// TestRankerCLIAPWeightsResolvedLatest proves the ramp follows the actual
// loaded window, not the requested one: with no --week, the loader resolves
// the latest regular window to the week after the last stored game (week 7's
// games resolve to week 8), and the preview prints the week-8 weights.
func TestRankerCLIAPWeightsResolvedLatest(t *testing.T) {
	db := seedMarginStrengthDB(t)
	if err := db.Create(&[]database.Game{
		{GameID: 7401, Season: 2024, Week: 7, Sport: sport.Football,
			HomeID: 1, HomeScore: 27, AwayID: 2, AwayScore: 20,
			StartTime: time.Date(2024, 10, 19, 17, 0, 0, 0, time.UTC)},
	}).Error; err != nil {
		t.Fatalf("seed week-7 game: %v", err)
	}

	// No --week at all: the requested week is 0, the resolved week is 8.
	_, errOut, err := runRankerStreams(t, db, "ncaaf", "-y", "2024", "--margin-rating", "--ap-weights")
	if err != nil {
		t.Fatalf("resolved latest preview: %v", err)
	}
	const wantLine = "AP-aligned composite weights (week 8): record 40.0%, margin 44.0%, SOS 16.0%"
	if !strings.Contains(errOut, wantLine) {
		t.Errorf("resolved latest stderr missing the week-8 weights line %q:\n%s", wantLine, errOut)
	}
}

// TestRankerCLIAPWeightsWritesNothing proves the AP-weighted preview is as
// pure as the fixed preview: a successful or refused run persists no rows
// anywhere.
func TestRankerCLIAPWeightsWritesNothing(t *testing.T) {
	db := seedRampWeek8DB(t)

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

	if _, _, err := runRankerStreams(t, db, "ncaaf", "-y", "2024", "-w", "8",
		"--margin-rating", "--ap-weights"); err != nil {
		t.Fatalf("successful weighted preview: %v", err)
	}
	// A refused combination never writes either.
	if _, err := runRanker(t, db, "ncaaf", "-y", "2024", "-f", "--margin-rating", "--ap-weights"); err == nil {
		t.Fatal("refused combination: want an error")
	}

	for _, check := range []struct {
		name   string
		query  any
		before int64
	}{
		{"games", &database.Game{}, gamesBefore},
		{"fbs_margin_rating_snapshots", &database.FBSMarginRatingSnapshot{}, snapshotsBefore},
		{"team_week_results", &database.TeamWeekResult{}, resultsBefore},
	} {
		var after int64
		if err := db.Model(check.query).Count(&after).Error; err != nil {
			t.Fatalf("counting %s after: %v", check.name, err)
		}
		if after != check.before {
			t.Errorf("%s rows changed: before %d, after %d", check.name, check.before, after)
		}
	}
}

// TestRankerCLIAPWeightsWarmUpFloor proves the ramp does not bypass the
// margin preview's season gates: the warm-up refusal still fires first.
func TestRankerCLIAPWeightsWarmUpFloor(t *testing.T) {
	db := seedMarginStrengthDB(t)

	_, err := runRanker(t, db, "ncaaf", "-y", "1935", "--margin-rating", "--ap-weights")
	if err == nil || !strings.Contains(err.Error(), "warm-up season 1935") {
		t.Errorf("-y 1935 --ap-weights: err = %v, want a warm-up refusal", err)
	}
}
