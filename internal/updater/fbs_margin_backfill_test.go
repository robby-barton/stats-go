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
//	(1936, 1, 0)  exact week-1 anchor   -> 1936 Tuesday-midnight Eastern cutoff, strict
//	              (no same-season donors: every week-1 kickoff is after it)
//	(1936, 2, 0)  exact week-2 anchor   -> 1936 Tuesday-midnight Eastern cutoff, strict
//	              (the 1936 week-1 game donates, and the 1935 warm-up donor
//	              game enters through the prior chain — a real pre-2000
//	              kickoff the version-1 floor would exclude)
//	(1935, 1, 0)  warm-up season        -> unresolved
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
	backfillWarmUpSeason = int64(1935)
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
	seedPublishedWindow(t, db, backfillWarmUpSeason, 1, 0, sport.Football, true, 1, 2)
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
	seedMarginV2EarlyHistory(t, u.db)
	seedBackfillResults(t, u.db)
}

// seedMarginV2EarlyHistory extends the fixture to the version-2 history
// start: the 1935 warm-up season and the first published season 1936, each
// with a second FBS team, one dated pre-2000 1935 donor game (a real kickoff
// the version-1 modern-times floor would exclude), two dated 1936 games, and
// the two published 1936 window keys the backfill must fill. The shared
// seedMarginHistory spine already carries team 1's membership from 1935.
func seedMarginV2EarlyHistory(t *testing.T, db *gorm.DB) {
	t.Helper()
	seasons := []database.TeamSeason{
		{TeamID: 2, Year: 1935, FBS: 1, Conf: "SEC", Sport: sport.Football},
		{TeamID: 2, Year: 1936, FBS: 1, Conf: "SEC", Sport: sport.Football},
	}
	if err := db.Create(&seasons).Error; err != nil {
		t.Fatalf("seed 1935/1936 membership: %v", err)
	}
	games := []database.Game{
		{GameID: 419351, Season: 1935, Week: 1, HomeID: 1, AwayID: 2, HomeScore: 14, AwayScore: 6,
			Sport: sport.Football, StartTime: time.Date(1935, time.October, 5, 19, 0, 0, 0, time.UTC)},
		// 1936 week 1: its kickoff defines the week-2 anchor and is the
		// only same-season donor of the (1936, 2, 0) solve; the (1936, 1, 0)
		// solve has no same-season donors at all (the production
		// Tuesday-midnight cutoff precedes every week-1 kickoff).
		{GameID: 419361, Season: 1936, Week: 1, HomeID: 2, AwayID: 1, HomeScore: 3, AwayScore: 10,
			Sport: sport.Football, StartTime: time.Date(1936, time.October, 3, 19, 0, 0, 0, time.UTC)},
		{GameID: 419362, Season: 1936, Week: 2, HomeID: 1, AwayID: 2, HomeScore: 21, AwayScore: 7,
			Sport: sport.Football, StartTime: time.Date(1936, time.October, 10, 19, 0, 0, 0, time.UTC)},
	}
	if err := db.Create(&games).Error; err != nil {
		t.Fatalf("seed 1935/1936 games: %v", err)
	}
	seedPublishedWindow(t, db, 1936, 1, 0, sport.Football, true, 1, 2)
	seedPublishedWindow(t, db, 1936, 2, 0, sport.Football, true, 1, 2)
}

// backfillRows reads every stored snapshot row ordered deterministically.
func backfillRows(t *testing.T, db *gorm.DB) []database.FBSMarginRatingSnapshot {
	t.Helper()
	var rows []database.FBSMarginRatingSnapshot
	if err := db.Order("year asc, postseason asc, week asc, team_id asc").
		Find(&rows).Error; err != nil {
		t.Fatalf("query fbs_margin_rating_snapshots: %v", err)
	}
	return rows
}

// backfillRowsForWindow reads one window's stored shadow rows.
func backfillRowsForWindow(
	t *testing.T, db *gorm.DB, year, week, postseason int64,
) []database.FBSMarginRatingSnapshot {
	t.Helper()
	var rows []database.FBSMarginRatingSnapshot
	if err := db.Where("sport = ? and year = ? and week = ? and postseason = ?",
		sport.Football, year, week, postseason).
		Order("team_id asc").Find(&rows).Error; err != nil {
		t.Fatalf("query snapshot window %d/%d/%d: %v", year, week, postseason, err)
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
	// marginV1 rows/points pin the retired version-1 shadow table: the
	// version-2 backfill must leave it byte-for-byte unchanged.
	marginV1Rows   int64
	marginV1Points float64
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
	if err := db.Table("fbs_margin_week_ratings").Count(&b.marginV1Rows).Error; err != nil {
		t.Fatalf("count fbs_margin_week_ratings: %v", err)
	}
	if err := db.Table("fbs_margin_week_ratings").
		Select("coalesce(sum(rating_points), 0) as p").Scan(&b.marginV1Points).Error; err != nil {
		t.Fatalf("sum fbs_margin_week_ratings points: %v", err)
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

// expectedBackfillField recomputes the rating of one window in the test with
// the shared production model under the version-2 profile (1935 warm-up,
// pinned 1900 donor floor), strict or inclusive, so the stored snapshots can
// be pinned to the exact convention. The target season is inferred from the
// cutoff's year when the window year is passed as 0.
func expectedBackfillField(
	t *testing.T, db *gorm.DB, year int64, cutoff time.Time, inclusive bool,
) map[int64]float64 {
	t.Helper()
	return expectedBackfillFieldWithFloor(t, db, year, cutoff, inclusive, marginBackfillKickoffFloor)
}

// expectedBackfillFieldWithFloor is expectedBackfillField with an explicit
// donor kickoff floor, so tests can pin the pre-2000 scope difference between
// the version-1 and version-2 donor scopes.
func expectedBackfillFieldWithFloor(
	t *testing.T, db *gorm.DB, year int64, cutoff time.Time, inclusive bool, floor time.Time,
) map[int64]float64 {
	t.Helper()
	input, err := marginload.PriorInputScoped(db, marginrating.WarmUpSeasonV2, year,
		marginBackfillRowBound, floor)
	if err != nil {
		t.Fatalf("test prior input: %v", err)
	}
	prior, err := marginrating.Prepare(year, marginrating.WarmUpSeasonV2, input.History)
	if err != nil {
		t.Fatalf("test prepared prior: %v", err)
	}
	var games []marginrating.Game
	if inclusive {
		games, err = marginload.WindowGamesThroughScoped(db, year, cutoff,
			marginBackfillRowBound-input.GameRows, floor)
	} else {
		games, err = marginload.WindowGamesScoped(db, year, cutoff,
			marginBackfillRowBound-input.GameRows, floor)
	}
	if err != nil {
		t.Fatalf("test window games: %v", err)
	}
	history := marginrating.History{
		Membership: marginrating.Membership{year: input.History.Membership[year]},
		Games:      map[int64][]marginrating.Game{year: games},
	}
	field := make([]marginrating.FieldTeam, 0, len(input.History.Membership[year]))
	for id := range input.History.Membership[year] {
		field = append(field, marginrating.FieldTeam{ID: id})
	}
	slices.SortFunc(field, func(a, b marginrating.FieldTeam) int {
		return int(a.ID - b.ID)
	})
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
	// Published ncaaf FBS windows: the eight seeded ncaaf fbs=true keys (the
	// ncaam and fbs=false-only windows are invisible to the enumeration).
	if report.WindowsPublished != 8 {
		t.Fatalf("windows published = %d, want 8", report.WindowsPublished)
	}
	if report.WindowsFilled != 6 || report.RowsWritten != 0 {
		t.Fatalf("dry run counts: filled %d rows %d, want 6/0", report.WindowsFilled, report.RowsWritten)
	}
	if report.ModelVersion != marginModelVersion {
		t.Fatalf("report model version = %q, want %q", report.ModelVersion, marginModelVersion)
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
	if report.SeasonFrom != 1935 || report.SeasonTo != 2023 {
		t.Fatalf("processed seasons %d-%d, want 1935-2023", report.SeasonFrom, report.SeasonTo)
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
	// The first published season of the version-2 series is included.
	for _, week := range []int64{1, 2} {
		first1936 := backfillWindowReport(t, report, 1936, week, 0)
		anchor, ok, err := load.RegularWeekAnchor(u.db, sport.Football, 1936, week)
		if err != nil || !ok {
			t.Fatalf("1936 week %d anchor: ok=%v err=%v", week, ok, err)
		}
		assertCutoff(t, first1936, anchor, false)
		if first1936.Status != MarginBackfillFilled || first1936.Rows != 2 {
			t.Fatalf("1936 week %d window = %+v, want filled with 2 rows", week, first1936)
		}
	}
	warmUp := backfillWindowReport(t, report, backfillWarmUpSeason, 1, 0)
	if warmUp.Status != MarginBackfillUnresolved ||
		warmUp.Reason != fmt.Sprintf(
			"season %d is at or before the warm-up season %d; the prior chain cannot anchor it",
			backfillWarmUpSeason, marginrating.WarmUpSeasonV2) {
		t.Fatalf("warm-up window = %+v", warmUp)
	}

	// Nothing written, baseline untouched.
	if rows := backfillRows(t, u.db); len(rows) != 0 {
		t.Fatalf("dry run wrote %d snapshot rows", len(rows))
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

	// Retired version-1 rows the version-2 series must leave byte-for-byte
	// unchanged while still filling the same window with version-2 rows.
	v1 := []database.FBSMarginWeekRating{
		{Sport: sport.Football, TeamID: 1, Year: 2023, Week: 1, Postseason: 0,
			RatingPoints: -7.5, RatingRank: 1, ThroughKickoff: backfillWeek1Cutoff,
			ModelVersion: marginModelVersionV1},
		{Sport: sport.Football, TeamID: 2, Year: 2023, Week: 1, Postseason: 0,
			RatingPoints: -9.5, RatingRank: 2, ThroughKickoff: backfillWeek1Cutoff,
			ModelVersion: marginModelVersionV1},
	}
	if err := u.db.Create(&v1).Error; err != nil {
		t.Fatalf("seed version-1 rows: %v", err)
	}
	before := readBaselineCounts(t, u.db)

	report, err := u.MarginRatingBackfill(MarginBackfillOptions{Apply: true})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if report.WindowsFilled != 6 || report.RowsWritten != 20 {
		t.Fatalf("apply counts: filled %d rows %d, want 6/20", report.WindowsFilled, report.RowsWritten)
	}

	ids := []int64{1, 2, 3, 4}
	assertWindowRatings(t, u.db, 2023, 1, 0, backfillWeek1Cutoff, ids,
		expectedBackfillField(t, u.db, 2023, backfillWeek1Cutoff, false))
	assertWindowRatings(t, u.db, 2023, 2, 0, backfillWeek2Cutoff, ids,
		expectedBackfillField(t, u.db, 2023, backfillWeek2Cutoff, false))

	// The missing-exact-anchor window: inclusive through the inherited
	// kickoff, equal to the inclusive solve and different from the strict
	// one (the boundary kickoff game is in).
	fallback := expectedBackfillField(t, u.db, 2023, backfillFallback, true)
	strict := expectedBackfillField(t, u.db, 2023, backfillFallback, false)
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

	// The first published season of the version-2 series: both 1936 windows
	// are filled from the 1935 warm-up prior, and the week-2 window pins to
	// an independent version-2 solve.
	anchor1, ok, err := load.RegularWeekAnchor(u.db, sport.Football, 1936, 1)
	if err != nil || !ok {
		t.Fatalf("1936 week 1 anchor: ok=%v err=%v", ok, err)
	}
	anchor2, ok, err := load.RegularWeekAnchor(u.db, sport.Football, 1936, 2)
	if err != nil || !ok {
		t.Fatalf("1936 week 2 anchor: ok=%v err=%v", ok, err)
	}
	assertWindowRatings(t, u.db, 1936, 1, 0, anchor1, []int64{1, 2}, nil)
	assertWindowRatings(t, u.db, 1936, 2, 0, anchor2, []int64{1, 2},
		expectedBackfillField(t, u.db, 1936, anchor2, false))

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

	// A stale sentinel snapshot for (2023, 2, 0) stored long ago (this run's
	// model version: fill-only protects stored windows of any age).
	sentinel := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	stale := make([]database.FBSMarginRatingSnapshot, 0, 4)
	for _, id := range []int64{1, 2, 3, 4} {
		stale = append(stale, database.FBSMarginRatingSnapshot{
			Sport: sport.Football, TeamID: id, Year: 2023, Week: 2, Postseason: 0,
			RatingPoints: -42, RatingRank: id, ThroughKickoff: sentinel,
			ModelVersion: marginModelVersion,
		})
	}
	if err := u.db.Create(&stale).Error; err != nil {
		t.Fatalf("seed stale snapshot: %v", err)
	}

	report, err := u.MarginRatingBackfill(MarginBackfillOptions{Apply: true})
	if err != nil {
		t.Fatalf("first apply: %v", err)
	}
	if report.SkippedExisting != 1 || report.WindowsFilled != 5 || report.RowsWritten != 16 {
		t.Fatalf("first apply counts: existing %d filled %d rows %d, want 1/5/16",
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
	if len(afterFirst) != 20 {
		t.Fatalf("stored %d rows after first apply, want 20", len(afterFirst))
	}

	// Rerun: everything already stored is skipped, nothing changes.
	report2, err := u.MarginRatingBackfill(MarginBackfillOptions{Apply: true})
	if err != nil {
		t.Fatalf("second apply: %v", err)
	}
	if report2.WindowsFilled != 0 || report2.RowsWritten != 0 || report2.SkippedExisting != 6 {
		t.Fatalf("rerun counts: filled %d rows %d existing %d, want 0/0/6",
			report2.WindowsFilled, report2.RowsWritten, report2.SkippedExisting)
	}
	afterSecond := backfillRows(t, u.db)
	if !slices.EqualFunc(afterFirst, afterSecond, func(a, b database.FBSMarginRatingSnapshot) bool {
		return a == b
	}) {
		t.Fatal("the rerun changed stored snapshot rows")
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
	// The 2023/2022 chain needs the deleted 2015 membership and fails; the
	// 1936 windows only need the intact 1935/1936 chain and still fill.
	if report.Failed != 4 || report.WindowsFilled != 2 || report.RowsWritten != 4 {
		t.Fatalf("failure counts: failed %d filled %d rows %d, want 4/2/4",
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
	if rows := backfillRowsForWindow(t, u.db, 2023, 1, 0); len(rows) != 0 {
		t.Fatalf("the failed run wrote %d rows for the broken seasons", len(rows))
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
	// Week-1's cutoff (Aug 29), the 2022 final (Dec 31, 2022), and both 1936
	// windows are past; week-2's Sep 5 and the fallback's Sep 9 are future
	// from the stub clock.
	if report.WindowsFilled != 4 || report.SkippedUnresolved != 3 {
		t.Fatalf("future-guard counts: filled %d unresolved %d, want 4/3",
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

// TestMarginRatingBackfill_DryRunBeforeMigrationAndApplyRequiresTable pins the
// migration gating: without the snapshot table a dry run still plans and
// computes (reporting every window as unfilled), while --apply is refused
// before any write.
func TestMarginRatingBackfill_DryRunBeforeMigrationAndApplyRequiresTable(t *testing.T) {
	u := newTestUpdater(t)
	seedBackfillFixture(t, u)
	if err := u.db.Migrator().DropTable(&database.FBSMarginRatingSnapshot{}); err != nil {
		t.Fatalf("drop snapshot table: %v", err)
	}

	dry, err := u.MarginRatingBackfill(MarginBackfillOptions{})
	if err != nil {
		t.Fatalf("dry run before migration: %v", err)
	}
	if dry.WindowsFilled != 6 || dry.RowsWritten != 0 {
		t.Fatalf("pre-migration dry run counts: filled %d rows %d, want 6/0",
			dry.WindowsFilled, dry.RowsWritten)
	}
	found := false
	for _, note := range dry.Limitations {
		if containsSubstring(note, "table does not exist yet") {
			found = true
		}
	}
	if !found {
		t.Fatalf("the pre-migration dry run did not record a limitation: %v", dry.Limitations)
	}

	if _, err := u.MarginRatingBackfill(MarginBackfillOptions{Apply: true}); err == nil ||
		!containsSubstring(err.Error(), "migrate-schema") {
		t.Fatalf("--apply before migration must be refused with a migrate-schema hint, got %v", err)
	}
}

// TestMarginRatingBackfill_VersionIsolationInSnapshotTable proves the
// version-filtered existence check: a window that only stores rows of another
// model version is still filled with this run's version, and the other
// version's rows are byte-for-byte preserved.
func TestMarginRatingBackfill_VersionIsolationInSnapshotTable(t *testing.T) {
	u := newTestUpdater(t)
	seedBackfillFixture(t, u)

	// A foreign-version snapshot for (2023, 1, 0): invisible to this run's
	// existence check, and never mutated by its writes.
	sentinel := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	foreign := []database.FBSMarginRatingSnapshot{
		{Sport: sport.Football, TeamID: 1, Year: 2023, Week: 1, Postseason: 0,
			RatingPoints: -1.25, RatingRank: 1, ThroughKickoff: sentinel,
			ModelVersion: marginModelVersionV1},
		{Sport: sport.Football, TeamID: 2, Year: 2023, Week: 1, Postseason: 0,
			RatingPoints: -2.25, RatingRank: 2, ThroughKickoff: sentinel,
			ModelVersion: marginModelVersionV1},
	}
	if err := u.db.Create(&foreign).Error; err != nil {
		t.Fatalf("seed foreign-version rows: %v", err)
	}

	report, err := u.MarginRatingBackfill(MarginBackfillOptions{Apply: true})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if report.SkippedExisting != 0 || report.WindowsFilled != 6 || report.RowsWritten != 20 {
		t.Fatalf("apply counts: existing %d filled %d rows %d, want 0/6/20",
			report.SkippedExisting, report.WindowsFilled, report.RowsWritten)
	}
	// The foreign-version rows survive untouched beside this run's rows.
	var kept []database.FBSMarginRatingSnapshot
	if err := u.db.Where("model_version = ?", marginModelVersionV1).
		Order("team_id asc").Find(&kept).Error; err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(kept) != fmt.Sprint(foreign) {
		t.Fatalf("foreign-version rows were mutated:\n got %v\nwant %v", kept, foreign)
	}
	// And this run's version coexists for the same window.
	var own []database.FBSMarginRatingSnapshot
	if err := u.db.Where("model_version = ?", marginModelVersion).
		Where("year = ? and week = ? and postseason = ?", 2023, 1, 0).
		Find(&own).Error; err != nil {
		t.Fatal(err)
	}
	if len(own) != 4 {
		t.Fatalf("version-2 rows for (2023,1,0) = %d, want 4", len(own))
	}
}

// TestMarginRatingBackfill_Pre2000DonorScopeDifference pins the version-2
// donor scope: the stored (1936, 2, 0) snapshot is computed with the pinned
// 1900 floor — the 1935 donor game donates through the prior chain — and
// differs from the same window solved under the version-1 modern-times floor,
// under which the 1935 game is excluded and the warm-up prior collapses to
// zero.
func TestMarginRatingBackfill_Pre2000DonorScopeDifference(t *testing.T) {
	u := newTestUpdater(t)
	seedBackfillFixture(t, u)

	if _, err := u.MarginRatingBackfill(MarginBackfillOptions{Apply: true}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	anchor, ok, err := load.RegularWeekAnchor(u.db, sport.Football, 1936, 2)
	if err != nil || !ok {
		t.Fatalf("1936 week 2 anchor: ok=%v err=%v", ok, err)
	}

	v2 := expectedBackfillField(t, u.db, 1936, anchor, false)
	assertWindowRatings(t, u.db, 1936, 2, 0, anchor, []int64{1, 2}, v2)

	v1Scope := expectedBackfillFieldWithFloor(t, u.db, 1936, anchor, false, marginload.ModernKickoffFloor)
	differed := false
	for id := range v2 {
		if v2[id] != v1Scope[id] {
			differed = true
		}
	}
	if !differed {
		t.Fatal("fixture broken: the 1935 donor game does not move the 1936 rating " +
			"between the version-1 and version-2 donor scopes")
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
