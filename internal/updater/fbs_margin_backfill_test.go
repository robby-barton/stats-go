package updater

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/robby-barton/stats-go/internal/database"
	"github.com/robby-barton/stats-go/internal/marginrating"
	marginload "github.com/robby-barton/stats-go/internal/marginrating/load"
	"github.com/robby-barton/stats-go/internal/ranking/load"
	"github.com/robby-barton/stats-go/internal/sport"
)

// ---------------------------------------------------------------------------
// Historical FBS margin-rating backfill fixtures (hermetic SQLite)
//
// The base fixture is the shared 2023 football world (FBS teams 1-4, FCS
// teams 5-6, regular weeks 1-2, donor seasons 2004-2022) plus two bowl games:
// a 2023 final (week 2, phase 1) that makes the live latest window resolve to
// (2023, 3, 1), and a 2022 final (week 1, phase 1) that a (2022, 2, 1)
// published key resolves from. Published keys are seeded directly into
// team_week_results, exactly as the incumbent ranking pipeline stores them.
//
// Expected cutoffs (esUniqueStartTimes applied for determinism):
//
//	(2023, 1, 0)  exact week-1 anchor   -> 2023-08-29 04:00 UTC, strict
//	(2023, 2, 0)  exact week-2 anchor   -> 2023-09-05 04:00 UTC, strict
//	(2023, 3, 0)  no week-3 anchor      -> 2023-09-09 23:30 UTC, inclusive
//	              (inherits the latest week-2 regular kickoff, the live
//	              latest-window slot convention)
//	(2023, 3, 1)  live-owned final      -> never filled
//	(2022, 2, 1)  final                 -> 2022-12-31 18:00 UTC, inclusive
//	(2004, 1, 0)  warm-up season        -> unresolved
// ---------------------------------------------------------------------------

var (
	//nolint:gochecknoglobals // immutable fixture constants; matches the fixture helpers' convention
	backfillWeek1Cutoff = time.Date(2023, time.August, 29, 4, 0, 0, 0, time.UTC)
	//nolint:gochecknoglobals // immutable fixture constants; matches the fixture helpers' convention
	backfillWeek2Cutoff = time.Date(2023, time.September, 5, 4, 0, 0, 0, time.UTC)
	//nolint:gochecknoglobals // immutable fixture constants; matches the fixture helpers' convention
	backfillFallback = time.Date(2023, time.September, 9, 23, 30, 0, 0, time.UTC)
	//nolint:gochecknoglobals // immutable fixture constants; matches the fixture helpers' convention
	backfillFinal2022 = time.Date(2022, time.December, 31, 18, 0, 0, 0, time.UTC)
	//nolint:gochecknoglobals // immutable fixture constants; matches the fixture helpers' convention
	backfillWarmUpSeason = int64(2004)
)

// seedBackfillBowlGames adds the two postseason games: the 2023 final that
// owns the live latest window and the 2022 final a (2022, 2, 1) key anchors
// on. Postseason games are valid donor rows (phases 0/1) and also feed the
// 2022 end prior, exactly as in production.
func seedBackfillBowlGames(t *testing.T, db *gorm.DB) {
	t.Helper()
	games := []database.Game{
		{GameID: 403901, Season: 2023, Week: 2, Postseason: 1,
			HomeID: 1, AwayID: 3, HomeScore: 30, AwayScore: 21, Sport: "ncaaf",
			StartTime: time.Date(2023, 12, 16, 17, 0, 0, 0, time.UTC)},
		{GameID: 402291, Season: 2022, Week: 1, Postseason: 1,
			HomeID: 1, AwayID: 2, HomeScore: 27, AwayScore: 13, Sport: "ncaaf",
			StartTime: time.Date(2022, 12, 31, 18, 0, 0, 0, time.UTC)},
	}
	if err := db.Create(&games).Error; err != nil {
		t.Fatalf("seed bowl games: %v", err)
	}
}

// seedPublishedWindow stores one published window's team_week_results rows
// (the authoritative key source) for the given team IDs.
func seedPublishedWindow(
	t *testing.T, db *gorm.DB, year, week, postseason int64, sp sport.Sport, fbs bool, teams ...int64,
) {
	t.Helper()
	rows := make([]database.TeamWeekResult, 0, len(teams))
	for i, id := range teams {
		rows = append(rows, database.TeamWeekResult{
			TeamID: id, Name: fmt.Sprintf("Team %d", id), Conf: "SEC",
			Year: year, Week: week, Postseason: postseason, Sport: sp,
			FinalRank: int64(i + 1), Fbs: fbs, SRSRank: int64(i + 1),
		})
	}
	if err := db.Create(&rows).Error; err != nil {
		t.Fatalf("seed published window %d/%d/%d: %v", year, week, postseason, err)
	}
}

// seedBackfillResults publishes the fixture's window keys: the three 2023
// regular windows, the 2023 live final, the 2022 final, a warm-up-season
// window, plus rows the backfill must ignore (an ncaam window and an
// fbs=false-only ncaaf window).
func seedBackfillResults(t *testing.T, db *gorm.DB) {
	t.Helper()
	seedPublishedWindow(t, db, 2023, 1, 0, sport.Football, true, 1, 2, 3, 4)
	seedPublishedWindow(t, db, 2023, 2, 0, sport.Football, true, 1, 2, 3, 4)
	seedPublishedWindow(t, db, 2023, 3, 0, sport.Football, true, 1, 2, 3, 4)
	seedPublishedWindow(t, db, 2023, 3, 1, sport.Football, true, 1, 2, 3, 4)
	seedPublishedWindow(t, db, 2022, 2, 1, sport.Football, true, 1, 2, 3, 4)
	seedPublishedWindow(t, db, backfillWarmUpSeason, 1, 0, sport.Football, true, 1)
	seedPublishedWindow(t, db, 2023, 2, 0, sport.Basketball, true, 1, 2, 3, 4)
	seedPublishedWindow(t, db, 2023, 7, 0, sport.Football, false, 1, 2, 3, 4)
}

// seedBackfillFixture assembles the complete runnable backfill fixture.
func seedBackfillFixture(t *testing.T, u *Updater) {
	t.Helper()
	seedTeamsAndSeasons(t, u.db)
	seedMarginHistory(t, u.db)
	seedDonorSeasons(t, u.db)
	seedDonorGames(t, u.db)
	seedGames(t, u.db)
	esUniqueStartTimes(t, u.db)
	seedBackfillBowlGames(t, u.db)
	seedBackfillResults(t, u.db)
}

// backfillRows reads every stored shadow row ordered deterministically.
func backfillRows(t *testing.T, db *gorm.DB) []database.FBSMarginWeekRating {
	t.Helper()
	var rows []database.FBSMarginWeekRating
	if err := db.Order("year asc, postseason asc, week asc, team_id asc").
		Find(&rows).Error; err != nil {
		t.Fatalf("query fbs_margin_week_ratings: %v", err)
	}
	return rows
}

// backfillRowsForWindow reads one window's stored shadow rows.
func backfillRowsForWindow(
	t *testing.T, db *gorm.DB, year, week, postseason int64,
) []database.FBSMarginWeekRating {
	t.Helper()
	var rows []database.FBSMarginWeekRating
	if err := db.Where("sport = ? and year = ? and week = ? and postseason = ?",
		sport.Football, year, week, postseason).
		Order("team_id asc").Find(&rows).Error; err != nil {
		t.Fatalf("query shadow window %d/%d/%d: %v", year, week, postseason, err)
	}
	return rows
}

// backfillWindowReport finds one window's report entry.
func backfillWindowReport(t *testing.T, report *MarginBackfillReport, year, week, postseason int64,
) MarginBackfillWindowReport {
	t.Helper()
	for _, entry := range report.Windows {
		if entry.Year == year && entry.Week == week && entry.Postseason == postseason {
			return entry
		}
	}
	t.Fatalf("report has no entry for window %d/%d/%d", year, week, postseason)
	return MarginBackfillWindowReport{}
}

// assertCutoff checks a report entry's resolved cutoff and inclusive flag.
func assertCutoff(
	t *testing.T, entry MarginBackfillWindowReport, cutoff time.Time, inclusive bool,
) {
	t.Helper()
	if entry.Cutoff == nil {
		t.Fatalf("window %d/%d/%d has no resolved cutoff", entry.Year, entry.Week, entry.Postseason)
	}
	if !entry.Cutoff.Equal(cutoff) {
		t.Fatalf("window %d/%d/%d cutoff = %s, want %s",
			entry.Year, entry.Week, entry.Postseason,
			entry.Cutoff.UTC().Format(time.RFC3339), cutoff.UTC().Format(time.RFC3339))
	}
	if entry.Inclusive != inclusive {
		t.Fatalf("window %d/%d/%d inclusive = %v, want %v",
			entry.Year, entry.Week, entry.Postseason, entry.Inclusive, inclusive)
	}
}

// baselineCounts captures the tables the backfill must never touch.
type baselineCounts struct {
	games         int64
	teamSeasons   int64
	teamNames     int64
	weekResults   int64
	weekResultSRS int64
	priors        int64
}

func readBaselineCounts(t *testing.T, db *gorm.DB) baselineCounts {
	t.Helper()
	var b baselineCounts
	for _, check := range []struct {
		table string
		into  *int64
	}{
		{"games", &b.games},
		{"team_seasons", &b.teamSeasons},
		{"team_names", &b.teamNames},
		{"team_week_results", &b.weekResults},
		{"fbs_season_priors", &b.priors},
	} {
		if err := db.Table(check.table).Count(check.into).Error; err != nil {
			t.Fatalf("count %s: %v", check.table, err)
		}
	}
	if err := db.Table("team_week_results").
		Select("coalesce(sum(srs_rank), 0) as srs").Scan(&b.weekResultSRS).Error; err != nil {
		t.Fatalf("sum srs_rank: %v", err)
	}
	return b
}

func assertBaselineUnchanged(t *testing.T, db *gorm.DB, before baselineCounts) {
	t.Helper()
	after := readBaselineCounts(t, db)
	if before != after {
		t.Fatalf("baseline tables changed: %+v -> %+v", before, after)
	}
}

// expectedBackfillField recomputes the 2023 rating of one window in the test
// with the shared production model, strict or inclusive, so the stored
// snapshots can be pinned to the exact convention.
func expectedBackfillField(
	t *testing.T, db *gorm.DB, cutoff time.Time, inclusive bool,
) map[int64]float64 {
	t.Helper()
	input, err := marginload.PriorInput(db, marginrating.WarmUpSeason, 2023, marginBackfillRowBound)
	if err != nil {
		t.Fatalf("test prior input: %v", err)
	}
	prior, err := marginrating.Prepare(2023, marginrating.WarmUpSeason, input.History)
	if err != nil {
		t.Fatalf("test prepared prior: %v", err)
	}
	var games []marginrating.Game
	if inclusive {
		games, err = marginload.WindowGamesThrough(db, 2023, cutoff, marginBackfillRowBound-input.GameRows)
	} else {
		games, err = marginload.WindowGames(db, 2023, cutoff, marginBackfillRowBound-input.GameRows)
	}
	if err != nil {
		t.Fatalf("test window games: %v", err)
	}
	history := marginrating.History{
		Membership: marginrating.Membership{2023: input.History.Membership[2023]},
		Games:      map[int64][]marginrating.Game{2023: games},
	}
	field := []marginrating.FieldTeam{{ID: 1}, {ID: 2}, {ID: 3}, {ID: 4}}
	var rating *marginrating.Rating
	if inclusive {
		rating, err = marginrating.ComputeWithPriorThrough(prior, field, cutoff, history)
	} else {
		rating, err = marginrating.ComputeWithPrior(prior, field, cutoff, history)
	}
	if err != nil {
		t.Fatalf("test solve: %v", err)
	}
	return rating.Ratings
}

// assertWindowRatings pins one stored window to team IDs, ranks, cutoff,
// model version, and — when want is non-nil — exact rating points.
func assertWindowRatings(
	t *testing.T, db *gorm.DB, year, week, postseason int64, cutoff time.Time,
	wantIDs []int64, want map[int64]float64,
) {
	t.Helper()
	rows := backfillRowsForWindow(t, db, year, week, postseason)
	if len(rows) != len(wantIDs) {
		t.Fatalf("window %d/%d/%d stored %d rows, want %d", year, week, postseason, len(rows), len(wantIDs))
	}
	for i, row := range rows {
		if row.TeamID != wantIDs[i] {
			t.Fatalf("window %d/%d/%d row %d team = %d, want %d",
				year, week, postseason, i, row.TeamID, wantIDs[i])
		}
		if row.Sport != sport.Football || row.ModelVersion != marginModelVersion {
			t.Fatalf("window %d/%d/%d row %d has sport %s model %s",
				year, week, postseason, i, row.Sport, row.ModelVersion)
		}
		if !row.ThroughKickoff.Equal(cutoff) {
			t.Fatalf("window %d/%d/%d team %d through_kickoff = %s, want %s",
				year, week, postseason, row.TeamID,
				row.ThroughKickoff.UTC().Format(time.RFC3339), cutoff.UTC().Format(time.RFC3339))
		}
		if want != nil && row.RatingPoints != want[row.TeamID] {
			t.Fatalf("window %d/%d/%d team %d rating = %v, want %v",
				year, week, postseason, row.TeamID, row.RatingPoints, want[row.TeamID])
		}
	}
	if len(rows) > 0 && rows[0].RatingRank != 1 {
		t.Fatalf("window %d/%d/%d top row rank = %d, want 1", year, week, postseason, rows[0].RatingRank)
	}
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

// TestMarginRatingBackfill_DryRunWritesNothing runs the default dry run: the
// full plan and computation happen, the report is deterministic, and not a
// single row is written anywhere.
func TestMarginRatingBackfill_DryRunWritesNothing(t *testing.T) {
	u := newTestUpdater(t)
	seedBackfillFixture(t, u)
	before := readBaselineCounts(t, u.db)

	report, err := u.MarginRatingBackfill(MarginBackfillOptions{})
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if report.Apply {
		t.Fatal("default run must be a dry run")
	}
	// Published ncaaf FBS windows: the six seeded ncaaf fbs=true keys (the
	// ncaam and fbs=false-only windows are invisible to the enumeration).
	if report.WindowsPublished != 6 {
		t.Fatalf("windows published = %d, want 6", report.WindowsPublished)
	}
	if report.WindowsFilled != 4 || report.RowsWritten != 0 {
		t.Fatalf("dry run counts: filled %d rows %d, want 4/0", report.WindowsFilled, report.RowsWritten)
	}
	if report.SkippedExisting != 0 || report.SkippedLiveOwned != 1 ||
		report.SkippedUnresolved != 1 || report.Failed != 0 {
		t.Fatalf("dry run skips: existing %d live %d unresolved %d failed %d",
			report.SkippedExisting, report.SkippedLiveOwned, report.SkippedUnresolved, report.Failed)
	}
	if report.RosterMismatches != 0 {
		t.Fatalf("roster mismatches = %d, want 0", report.RosterMismatches)
	}
	if report.LatestProtected == nil || *report.LatestProtected !=
		(MarginBackfillKey{Year: 2023, Week: 3, Postseason: 1}) {
		t.Fatalf("latest protected = %+v, want 2023/3/1", report.LatestProtected)
	}
	if report.SeasonFrom != 2004 || report.SeasonTo != 2023 {
		t.Fatalf("processed seasons %d-%d, want 2004-2023", report.SeasonFrom, report.SeasonTo)
	}

	// The resolved cutoffs and conventions.
	assertCutoff(t, backfillWindowReport(t, report, 2023, 1, 0), backfillWeek1Cutoff, false)
	assertCutoff(t, backfillWindowReport(t, report, 2023, 2, 0), backfillWeek2Cutoff, false)
	assertCutoff(t, backfillWindowReport(t, report, 2023, 3, 0), backfillFallback, true)
	assertCutoff(t, backfillWindowReport(t, report, 2022, 2, 1), backfillFinal2022, true)
	live := backfillWindowReport(t, report, 2023, 3, 1)
	if live.Status != MarginBackfillLiveOwned {
		t.Fatalf("live window status = %s, want %s", live.Status, MarginBackfillLiveOwned)
	}
	warmUp := backfillWindowReport(t, report, backfillWarmUpSeason, 1, 0)
	if warmUp.Status != MarginBackfillUnresolved ||
		warmUp.Reason != fmt.Sprintf(
			"season %d is at or before the warm-up season %d; the prior chain cannot anchor it",
			backfillWarmUpSeason, marginrating.WarmUpSeason) {
		t.Fatalf("warm-up window = %+v", warmUp)
	}

	// Nothing written, baseline untouched.
	if rows := backfillRows(t, u.db); len(rows) != 0 {
		t.Fatalf("dry run wrote %d shadow rows", len(rows))
	}
	assertBaselineUnchanged(t, u.db, before)
}

// TestMarginRatingBackfill_ApplyFillsHistoricalWindows writes the four
// eligible windows and pins every stored snapshot: exact-key windows to the
// strict production cutoff, the missing-anchor window to the inclusive
// inherited kickoff (pinned against an independently computed inclusive
// solve, and differing from the strict one), and the 2022 final to its
// inclusive phase-1 anchor. The live window and warm-up season stay empty.
func TestMarginRatingBackfill_ApplyFillsHistoricalWindows(t *testing.T) {
	u := newTestUpdater(t)
	seedBackfillFixture(t, u)
	before := readBaselineCounts(t, u.db)

	report, err := u.MarginRatingBackfill(MarginBackfillOptions{Apply: true})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if report.WindowsFilled != 4 || report.RowsWritten != 16 {
		t.Fatalf("apply counts: filled %d rows %d, want 4/16", report.WindowsFilled, report.RowsWritten)
	}

	ids := []int64{1, 2, 3, 4}
	assertWindowRatings(t, u.db, 2023, 1, 0, backfillWeek1Cutoff, ids,
		expectedBackfillField(t, u.db, backfillWeek1Cutoff, false))
	assertWindowRatings(t, u.db, 2023, 2, 0, backfillWeek2Cutoff, ids,
		expectedBackfillField(t, u.db, backfillWeek2Cutoff, false))

	// The missing-exact-anchor window: inclusive through the inherited
	// kickoff, equal to the inclusive solve and different from the strict
	// one (the boundary kickoff game is in).
	fallback := expectedBackfillField(t, u.db, backfillFallback, true)
	strict := expectedBackfillField(t, u.db, backfillFallback, false)
	assertWindowRatings(t, u.db, 2023, 3, 0, backfillFallback, ids, fallback)
	differed := false
	for _, id := range ids {
		if fallback[id] != strict[id] {
			differed = true
			break
		}
	}
	if !differed {
		t.Fatal("the inclusive and strict solves agree; the boundary game is not exercised")
	}

	// The 2022 final: inclusive through the phase-1 anchor of week 1.
	assertWindowRatings(t, u.db, 2022, 2, 1, backfillFinal2022, ids, nil)

	// The live-owned final and the warm-up window stay empty.
	if rows := backfillRowsForWindow(t, u.db, 2023, 3, 1); len(rows) != 0 {
		t.Fatalf("live-owned window was filled with %d rows", len(rows))
	}
	if rows := backfillRowsForWindow(t, u.db, backfillWarmUpSeason, 1, 0); len(rows) != 0 {
		t.Fatalf("warm-up window was filled with %d rows", len(rows))
	}
	assertBaselineUnchanged(t, u.db, before)
}

// TestMarginRatingBackfill_ExistingProtectedAndRerunIdempotent verifies the
// fill-only limit: pre-existing shadow rows of any age are never overwritten,
// and a second apply run changes nothing.
func TestMarginRatingBackfill_ExistingProtectedAndRerunIdempotent(t *testing.T) {
	u := newTestUpdater(t)
	seedBackfillFixture(t, u)

	// A stale sentinel snapshot for (2023, 2, 0) stored long ago.
	sentinel := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	stale := make([]database.FBSMarginWeekRating, 0, 4)
	for _, id := range []int64{1, 2, 3, 4} {
		stale = append(stale, database.FBSMarginWeekRating{
			Sport: sport.Football, TeamID: id, Year: 2023, Week: 2, Postseason: 0,
			RatingPoints: -42, RatingRank: id, ThroughKickoff: sentinel,
			ModelVersion: "fbs-margin-week-rating/0-ancient",
		})
	}
	if err := u.db.Create(&stale).Error; err != nil {
		t.Fatalf("seed stale snapshot: %v", err)
	}

	report, err := u.MarginRatingBackfill(MarginBackfillOptions{Apply: true})
	if err != nil {
		t.Fatalf("first apply: %v", err)
	}
	if report.SkippedExisting != 1 || report.WindowsFilled != 3 || report.RowsWritten != 12 {
		t.Fatalf("first apply counts: existing %d filled %d rows %d, want 1/3/12",
			report.SkippedExisting, report.WindowsFilled, report.RowsWritten)
	}
	entry := backfillWindowReport(t, report, 2023, 2, 0)
	if entry.Status != MarginBackfillExisting {
		t.Fatalf("stale window status = %s, want %s", entry.Status, MarginBackfillExisting)
	}
	afterFirst := backfillRows(t, u.db)
	for i, row := range afterFirst {
		if row.Week == 2 && row.Year == 2023 && row.Postseason == 0 {
			if row.RatingPoints != -42 || !row.ThroughKickoff.Equal(sentinel) {
				t.Fatalf("stale snapshot row %d was mutated: %+v", i, row)
			}
		}
	}
	if len(afterFirst) != 16 {
		t.Fatalf("stored %d rows after first apply, want 16", len(afterFirst))
	}

	// Rerun: everything already stored is skipped, nothing changes.
	report2, err := u.MarginRatingBackfill(MarginBackfillOptions{Apply: true})
	if err != nil {
		t.Fatalf("second apply: %v", err)
	}
	if report2.WindowsFilled != 0 || report2.RowsWritten != 0 || report2.SkippedExisting != 4 {
		t.Fatalf("rerun counts: filled %d rows %d existing %d, want 0/0/4",
			report2.WindowsFilled, report2.RowsWritten, report2.SkippedExisting)
	}
	afterSecond := backfillRows(t, u.db)
	if !slices.EqualFunc(afterFirst, afterSecond, func(a, b database.FBSMarginWeekRating) bool {
		return a == b
	}) {
		t.Fatal("the rerun changed stored shadow rows")
	}
}

// TestMarginRatingBackfill_RosterMismatchCounts runs the informational
// roster-mismatch count: a window whose stored roster carries a team the
// canonical field no longer has is still filled from the canonical field and
// only flagged.
func TestMarginRatingBackfill_RosterMismatchCounts(t *testing.T) {
	u := newTestUpdater(t)
	seedBackfillFixture(t, u)
	// Team 5 (FCS today) is a mismatch only where it was published as FBS.
	seedPublishedWindow(t, u.db, 2023, 2, 0, sport.Football, true, 5)
	seedPublishedWindow(t, u.db, 2023, 1, 0, sport.Football, false, 5)

	report, err := u.MarginRatingBackfill(MarginBackfillOptions{Apply: true})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if report.RosterMismatches != 1 {
		t.Fatalf("roster mismatches = %d, want 1", report.RosterMismatches)
	}
	entry := backfillWindowReport(t, report, 2023, 2, 0)
	if !entry.RosterMismatch {
		t.Fatal("the mismatched window is not flagged")
	}
	// The stored snapshot still covers exactly the canonical field.
	assertWindowRatings(t, u.db, 2023, 2, 0, backfillWeek2Cutoff, []int64{1, 2, 3, 4}, nil)
}

// TestMarginRatingBackfill_SportAndFBSIsolation verifies ncaam rows and
// fbs=false-only windows are invisible to the enumeration and untouched, and
// that FCS teams never enter a stored field.
func TestMarginRatingBackfill_SportAndFBSIsolation(t *testing.T) {
	u := newTestUpdater(t)
	seedBackfillFixture(t, u)
	// A men's basketball game row: never a donor.
	bball := database.Game{GameID: 900001, Season: 2023, Week: 1,
		HomeID: 1, AwayID: 2, HomeScore: 70, AwayScore: 60, Sport: "ncaam",
		StartTime: time.Date(2023, 11, 6, 23, 0, 0, 0, time.UTC)}
	if err := u.db.Create(&bball).Error; err != nil {
		t.Fatalf("seed basketball game: %v", err)
	}
	before := readBaselineCounts(t, u.db)

	report, err := u.MarginRatingBackfill(MarginBackfillOptions{Apply: true})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	for _, entry := range report.Windows {
		if entry.Year == 2023 && entry.Week == 7 {
			t.Fatalf("the fbs=false-only window was enumerated: %+v", entry)
		}
	}
	if rows := backfillRowsForWindow(t, u.db, 2023, 7, 0); len(rows) != 0 {
		t.Fatalf("the fbs=false-only window was filled")
	}
	for _, row := range backfillRows(t, u.db) {
		if row.TeamID == 5 || row.TeamID == 6 {
			t.Fatalf("FCS team %d entered a stored field", row.TeamID)
		}
	}
	assertBaselineUnchanged(t, u.db, before)
}

// TestMarginRatingBackfill_FailureLeavesBaselineUntouched verifies a broken
// prior chain fails every window of the affected seasons with nothing
// written, the run stays resumable, and the baseline is unchanged.
func TestMarginRatingBackfill_FailureLeavesBaselineUntouched(t *testing.T) {
	u := newTestUpdater(t)
	seedBackfillFixture(t, u)

	// Break the 2015 membership season the prior chain needs, then capture
	// the baseline the backfill must leave untouched.
	if err := u.db.Where("team_id = 1 and year = 2015 and sport = ?",
		sport.Football).Delete(&database.TeamSeason{}).Error; err != nil {
		t.Fatalf("break membership: %v", err)
	}
	before := readBaselineCounts(t, u.db)

	report, err := u.MarginRatingBackfill(MarginBackfillOptions{Apply: true})
	if err != nil {
		t.Fatalf("apply with broken chain: %v", err)
	}
	if report.Failed != 4 || report.WindowsFilled != 0 || report.RowsWritten != 0 {
		t.Fatalf("failure counts: failed %d filled %d rows %d, want 4/0/0",
			report.Failed, report.WindowsFilled, report.RowsWritten)
	}
	for _, key := range []struct {
		y, w, p int64
	}{{2023, 1, 0}, {2023, 2, 0}, {2023, 3, 0}, {2022, 2, 1}} {
		entry := backfillWindowReport(t, report, key.y, key.w, key.p)
		if entry.Status != MarginBackfillError || entry.Reason == "" {
			t.Fatalf("window %d/%d/%d = %+v, want an error with a reason", key.y, key.w, key.p, entry)
		}
	}
	if rows := backfillRows(t, u.db); len(rows) != 0 {
		t.Fatalf("the failed run wrote %d rows", len(rows))
	}
	assertBaselineUnchanged(t, u.db, before)

	// Rerunning after the data is repaired resumes cleanly.
	if err := u.db.Create(&database.TeamSeason{
		TeamID: 1, Year: 2015, FBS: 1, Conf: "SEC", Sport: sport.Football,
	}).Error; err != nil {
		t.Fatalf("repair membership: %v", err)
	}
	repaired, err := u.MarginRatingBackfill(MarginBackfillOptions{Apply: true})
	if err != nil {
		t.Fatalf("repaired apply: %v", err)
	}
	if repaired.WindowsFilled != 4 || repaired.RowsWritten != 16 {
		t.Fatalf("repaired counts: filled %d rows %d, want 4/16",
			repaired.WindowsFilled, repaired.RowsWritten)
	}
}

// TestMarginRatingBackfill_FutureCutoffIsSkipped verifies the no-future-data
// guard: cutoffs after the observed clock are reported unresolved, never
// computed or written.
func TestMarginRatingBackfill_FutureCutoffIsSkipped(t *testing.T) {
	u := newTestUpdater(t)
	seedBackfillFixture(t, u)
	stubNow(t, time.Date(2023, time.September, 1, 0, 0, 0, 0, time.UTC))

	report, err := u.MarginRatingBackfill(MarginBackfillOptions{Apply: true})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	// Week-1's cutoff (Aug 29) and the 2022 final (Dec 31, 2022) are past;
	// week-2's Sep 5 and the fallback's Sep 9 are future from the stub clock.
	if report.WindowsFilled != 2 || report.SkippedUnresolved != 3 {
		t.Fatalf("future-guard counts: filled %d unresolved %d, want 2/3",
			report.WindowsFilled, report.SkippedUnresolved)
	}
	future := backfillWindowReport(t, report, 2023, 3, 0)
	if future.Status != MarginBackfillUnresolved ||
		!containsSubstring(future.Reason, "no future data") {
		t.Fatalf("fallback window = %+v, want a no-future-data unresolved skip", future)
	}
	if rows := backfillRowsForWindow(t, u.db, 2023, 2, 0); len(rows) != 0 {
		t.Fatal("the future-cutoff window was written")
	}
	if rows := backfillRowsForWindow(t, u.db, 2023, 1, 0); len(rows) != 4 {
		t.Fatal("the past-cutoff window was not written")
	}
}

// TestMarginRatingBackfill_YearBoundsCanary verifies the optional bounded
// range: out-of-bound seasons are not processed, and inverted bounds are
// refused before any read.
func TestMarginRatingBackfill_YearBoundsCanary(t *testing.T) {
	u := newTestUpdater(t)
	seedBackfillFixture(t, u)

	report, err := u.MarginRatingBackfill(MarginBackfillOptions{FromYear: 2023, ToYear: 2023})
	if err != nil {
		t.Fatalf("bounded dry run: %v", err)
	}
	if report.SeasonFrom != 2023 || report.SeasonTo != 2023 {
		t.Fatalf("bounded seasons %d-%d, want 2023-2023", report.SeasonFrom, report.SeasonTo)
	}
	if report.WindowsFilled != 3 || report.SkippedLiveOwned != 1 {
		t.Fatalf("bounded counts: filled %d live %d, want 3/1",
			report.WindowsFilled, report.SkippedLiveOwned)
	}
	for _, entry := range report.Windows {
		if entry.Year == 2022 {
			t.Fatalf("the bounded run processed season 2022: %+v", entry)
		}
	}

	if _, err := u.MarginRatingBackfill(MarginBackfillOptions{FromYear: 2024, ToYear: 2023}); err == nil {
		t.Fatal("inverted bounds must be refused")
	}
}

// TestMarginRatingBackfill_RegularWeekAnchorMatchesProduction pins the
// backfill's exact-anchor resolution to the production loader: for every
// explicit week, RegularWeekAnchor agrees with InputWindow's explicit-week
// resolution, and a week without stored regular games reports no anchor
// (where InputWindow would fall back to the latest window).
func TestMarginRatingBackfill_RegularWeekAnchorMatchesProduction(t *testing.T) {
	u := newTestUpdater(t)
	seedBackfillFixture(t, u)

	for week := int64(1); week <= 3; week++ {
		cutoff, ok, err := load.RegularWeekAnchor(u.db, sport.Football, 2023, week)
		if err != nil {
			t.Fatalf("week %d anchor: %v", week, err)
		}
		in, window, err := load.InputWindow(load.Options{
			DB: u.db, Sport: sport.Football, Year: 2023, Week: week,
		})
		if err != nil {
			t.Fatalf("week %d input: %v", week, err)
		}
		exact := window.Found && window.Season == 2023 && window.Week == week &&
			window.Postseason == 0 && !in.Postseason && !window.StartTime.IsZero()
		if ok != exact {
			t.Fatalf("week %d: anchor ok=%v but exact-window contract=%v", week, ok, exact)
		}
		if ok {
			if !cutoff.Equal(window.StartTime) || !in.StartTime.Equal(window.StartTime) {
				t.Fatalf("week %d: anchor cutoff %s != production window start %s",
					week, cutoff.UTC().Format(time.RFC3339), window.StartTime.UTC().Format(time.RFC3339))
			}
		}
	}

	// Guard rails: women's basketball and non-positive weeks are refused.
	if _, _, err := load.RegularWeekAnchor(u.db, sport.WomensBasketball, 2023, 1); err == nil {
		t.Fatal("women's basketball anchor must be refused")
	}
	if _, _, err := load.RegularWeekAnchor(u.db, sport.Football, 2023, 0); err == nil {
		t.Fatal("week 0 anchor must be refused")
	}
}

// TestMarginRatingBackfill_FBSFieldIsCanonical pins the field helper to the
// loader's canonical FBS field: the four FBS teams, sorted, and no FCS team.
func TestMarginRatingBackfill_FBSFieldIsCanonical(t *testing.T) {
	u := newTestUpdater(t)
	seedBackfillFixture(t, u)

	field, err := load.FBSField(u.db, sport.Football, 2023)
	if err != nil {
		t.Fatalf("FBSField: %v", err)
	}
	if !slices.Equal(field, []int64{1, 2, 3, 4}) {
		t.Fatalf("FBSField = %v, want [1 2 3 4]", field)
	}
	if _, err := load.FBSField(u.db, "bogus", 2023); err == nil {
		t.Fatal("FBSField must validate the sport")
	}
	empty, err := load.FBSField(u.db, sport.WomensBasketball, 2023)
	if err != nil || len(empty) != 0 {
		t.Fatalf("FBSField(ncaaw) = %v, %v; want an empty field", empty, err)
	}
}

func containsSubstring(s, sub string) bool {
	return len(s) >= len(sub) && (func() bool {
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
		return false
	})()
}
