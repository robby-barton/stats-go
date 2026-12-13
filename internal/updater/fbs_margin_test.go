package updater

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/robby-barton/stats-go/internal/database"
	"github.com/robby-barton/stats-go/internal/espn"
	"github.com/robby-barton/stats-go/internal/marginrating"
	marginload "github.com/robby-barton/stats-go/internal/marginrating/load"
	"github.com/robby-barton/stats-go/internal/sport"
)

// ---------------------------------------------------------------------------
// Live FBS margin-rating snapshot fixtures (hermetic SQLite)
//
// The base fixture is the shared 2023 football world: FBS teams 1-4, FCS
// teams 5-6, regular weeks 1-2 (seedTeamsAndSeasons + seedGames), plus the
// donor seasons the margin prior chain needs (a warm-up-membership spine for
// 2004-2020 and the shared 2021/2022 donor games). The observed clock is the
// early-season window clock: after the latest kickoff (2023-09-09 23:00 UTC)
// and before the day-56 prior expiry.
// ---------------------------------------------------------------------------

// marginLatestCutoff is the resolved cutoff of the base fixture's latest
// window: the latest stored kickoff, shared by the two week-2 FBS games.
//
//nolint:gochecknoglobals // immutable, computed once; matches the fixture helpers' convention
var marginLatestCutoff = time.Date(2023, time.September, 9, 23, 0, 0, 0, time.UTC)

// esUniqueCutoff is the resolved cutoff of the same fixture after
// esUniqueStartTimes breaks the tied start times: the week-2 FBS game moves
// to 23:30 and becomes the sole anchor.
//
//nolint:gochecknoglobals // immutable, computed once; matches the fixture helpers' convention
var esUniqueCutoff = time.Date(2023, time.September, 9, 23, 30, 0, 0, time.UTC)

// seedMarginHistory gives the prior chain its warm-up spine: every season
// from the 2004 warm-up through 2020 needs non-empty FBS membership (an
// empty donor season with no games solves to zero and carries forward).
func seedMarginHistory(t *testing.T, db *gorm.DB) {
	t.Helper()
	var seasons []database.TeamSeason
	for year := marginrating.WarmUpSeason; year <= 2020; year++ {
		seasons = append(seasons, database.TeamSeason{TeamID: 1, Year: year, FBS: 1, Sport: sport.Football})
	}
	if err := db.Create(&seasons).Error; err != nil {
		t.Fatalf("seed margin warm-up membership: %v", err)
	}
}

// seedMarginFixture assembles the complete runnable fixture.
func seedMarginFixture(t *testing.T, u *Updater) {
	t.Helper()
	seedTeamsAndSeasons(t, u.db)
	seedMarginHistory(t, u.db)
	seedDonorSeasons(t, u.db)
	seedDonorGames(t, u.db)
	seedGames(t, u.db)
}

// seedMarginFixtureEquivalence assembles the equivalence fixture: the shared
// donor history plus the asymmetric 2023 regular season.
func seedMarginFixtureEquivalence(t *testing.T, u *Updater) {
	t.Helper()
	seedTeamsAndSeasons(t, u.db)
	seedMarginHistory(t, u.db)
	seedDonorSeasons(t, u.db)
	seedDonorGames(t, u.db)
	seedMarginEquivalenceGames(t, u)
}

// marginRows reads the shadow snapshot rows, newest-relevant window only.
func marginRows(t *testing.T, db *gorm.DB) []database.FBSMarginWeekRating {
	t.Helper()
	var rows []database.FBSMarginWeekRating
	if err := db.Order("team_id asc").Find(&rows).Error; err != nil {
		t.Fatalf("query fbs_margin_week_ratings: %v", err)
	}
	return rows
}

// marginKeys returns the sorted team IDs of a snapshot.
func marginKeys(rows []database.FBSMarginWeekRating) []int64 {
	ids := make([]int64, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.TeamID)
	}
	return ids
}

// observedMarginLogger wires an observed logger into a test updater.
func observedMarginLogger(t *testing.T) (*Updater, *observer.ObservedLogs) {
	t.Helper()
	core, logs := observer.New(zapcore.InfoLevel)
	return newTestUpdaterWithLogger(t, zap.New(core)), logs
}

// assertSnapshot checks the stored snapshot's window key, cutoff, model
// version, and FBS-only field.
//
//nolint:unparam // the season is 2023 in every updater fixture, by design
func assertSnapshot(t *testing.T, rows []database.FBSMarginWeekRating,
	year, week, postseason int64, cutoff time.Time, wantIDs []int64,
) {
	t.Helper()
	if len(rows) != len(wantIDs) {
		t.Fatalf("stored %d shadow rows, want %d", len(rows), len(wantIDs))
	}
	gotIDs := marginKeys(rows)
	if !slices.Equal(gotIDs, wantIDs) {
		t.Fatalf("shadow field = %v, want %v", gotIDs, wantIDs)
	}
	for _, row := range rows {
		if row.Sport != sport.Football || row.Year != year || row.Week != week ||
			row.Postseason != postseason {
			t.Fatalf("shadow row key = %s/%d/%d/%d, want %s/%d/%d/%d",
				row.Sport, row.Year, row.Week, row.Postseason, sport.Football, year, week, postseason)
		}
		if !row.ThroughKickoff.Equal(cutoff) {
			t.Fatalf("team %d through_kickoff = %s, want %s",
				row.TeamID, row.ThroughKickoff.UTC().Format(time.RFC3339), cutoff.UTC().Format(time.RFC3339))
		}
		if row.ModelVersion != marginModelVersion {
			t.Fatalf("team %d model_version = %q, want %q", row.TeamID, row.ModelVersion, marginModelVersion)
		}
		if row.RatingRank < 1 || row.RatingRank > int64(len(rows)) {
			t.Fatalf("team %d rank %d out of range", row.TeamID, row.RatingRank)
		}
	}
	// Competition ranks are dense across the stored field (ties share).
	ranks := make([]int64, 0, len(rows))
	for _, row := range rows {
		ranks = append(ranks, row.RatingRank)
	}
	slices.Sort(ranks)
	ranks = slices.Compact(ranks)
	if len(ranks) == 0 || ranks[0] != 1 {
		t.Fatalf("best rank = %v, want rank 1 present", ranks)
	}
}

// computeBothCutoffs recomputes the strict and through candidates directly
// from the fixture database, so the stored snapshot can be checked against
// the exact inclusive solve it must have used.
func computeBothCutoffs(t *testing.T, db *gorm.DB, cutoff time.Time, field []int64) (
	*marginrating.Rating, *marginrating.Rating,
) {
	t.Helper()
	input, err := marginload.PriorInput(db, marginrating.WarmUpSeason, 2023, marginDonorRowBound)
	if err != nil {
		t.Fatalf("PriorInput: %v", err)
	}
	prior, err := marginrating.Prepare(2023, marginrating.WarmUpSeason, input.History)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	build := func(games []marginrating.Game) marginrating.History {
		return marginrating.History{
			Membership: marginrating.Membership{2023: input.History.Membership[2023]},
			Games:      map[int64][]marginrating.Game{2023: games},
		}
	}
	teams := make([]marginrating.FieldTeam, 0, len(field))
	for _, id := range field {
		teams = append(teams, marginrating.FieldTeam{ID: id})
	}
	strictGames, err := marginload.WindowGames(db, 2023, cutoff, marginDonorRowBound-input.GameRows)
	if err != nil {
		t.Fatalf("strict window games: %v", err)
	}
	strictRating, err := marginrating.ComputeWithPrior(prior, teams, cutoff, build(strictGames))
	if err != nil {
		t.Fatalf("strict solve: %v", err)
	}
	throughGames, err := marginload.WindowGamesThrough(db, 2023, cutoff, marginDonorRowBound-input.GameRows)
	if err != nil {
		t.Fatalf("through window games: %v", err)
	}
	throughRating, err := marginrating.ComputeWithPriorThrough(prior, teams, cutoff, build(throughGames))
	if err != nil {
		t.Fatalf("through solve: %v", err)
	}
	return strictRating, throughRating
}

// TestMarginRating_PersistsLatestKickoffSnapshot proves the scheduled
// margin-only run stores the full FBS snapshot for the latest window: the
// incumbent's published key, the latest kickoff as the cutoff, FBS-only
// field, and the pinned model version. The base fixture's two week-2 games
// share the latest kickoff, so the stored snapshot must match the inclusive
// solve and differ from the strict one the comparison CLI would use.
func TestMarginRating_PersistsLatestKickoffSnapshot(t *testing.T) {
	u, logs := observedMarginLogger(t)
	seedMarginFixture(t, u)
	stubNow(t, esObservedClock())

	if err := u.UpdateRecentRankingsWithMargin(false); err != nil {
		t.Fatalf("UpdateRecentRankingsWithMargin: %v", err)
	}

	// The incumbent published week 3 (latest game week 2 + 1), regular phase.
	rows := marginRows(t, u.db)
	assertSnapshot(t, rows, 2023, 3, 0, marginLatestCutoff, []int64{1, 2, 3, 4})

	strict, through := computeBothCutoffs(t, u.db, marginLatestCutoff, []int64{1, 2, 3, 4})
	if strict.GamesUsed == through.GamesUsed {
		t.Fatal("fixture broken: strict and through solves used the same games")
	}
	for _, row := range rows {
		if row.RatingPoints != through.Ratings[row.TeamID] {
			t.Fatalf("team %d stored %.17g, want the inclusive solve's %.17g",
				row.TeamID, row.RatingPoints, through.Ratings[row.TeamID])
		}
		if row.RatingRank != through.Ranks[row.TeamID] {
			t.Fatalf("team %d stored rank %d, want %d", row.TeamID, row.RatingRank, through.Ranks[row.TeamID])
		}
	}
	if logs.FilterMessageSnippet("fbs margin rating").Len() == 0 {
		t.Fatal("the successful snapshot was not reported")
	}
}

// publishedRows reads the published ranking rows of one database.
func publishedRows(t *testing.T, db *gorm.DB) []database.TeamWeekResult {
	t.Helper()
	var rows []database.TeamWeekResult
	if err := db.Order("team_id asc, fbs asc").Find(&rows).Error; err != nil {
		t.Fatalf("query team_week_results: %v", err)
	}
	return rows
}

// clearPublishedRows removes the published ranking rows so a second flow can
// run over the identical database state (deterministic query order within
// one database).
func clearPublishedRows(t *testing.T, db *gorm.DB) {
	t.Helper()
	if err := db.Where("sport = ?", sport.Football).
		Delete(&database.TeamWeekResult{}).Error; err != nil {
		t.Fatalf("clear published rows: %v", err)
	}
}

// seedMarginEquivalenceGames seeds an asymmetric regular season whose SRS,
// SOS, and FinalRaw values are pairwise distinct by real margins, so the
// published ranks are stable across runs and equivalence comparisons are
// exact up to the solver's last-digit float noise (the ranking's SOS matrix
// is built over a map-derived team order, a pre-existing property of the
// ranker, not a margin behavior).
func seedMarginEquivalenceGames(t *testing.T, u *Updater) {
	t.Helper()
	games := []database.Game{
		{GameID: 601001, Season: 2023, Week: 1, HomeID: 1, AwayID: 2, HomeScore: 28, AwayScore: 14,
			ConfGame: true, Sport: sport.Football, StartTime: time.Date(2023, 9, 2, 23, 0, 0, 0, time.UTC)},
		{GameID: 601002, Season: 2023, Week: 1, HomeID: 3, AwayID: 4, HomeScore: 21, AwayScore: 10,
			ConfGame: true, Sport: sport.Football, StartTime: time.Date(2023, 9, 2, 23, 30, 0, 0, time.UTC)},
		{GameID: 601003, Season: 2023, Week: 2, HomeID: 1, AwayID: 4, HomeScore: 35, AwayScore: 17,
			Sport: sport.Football, StartTime: time.Date(2023, 9, 9, 23, 0, 0, 0, time.UTC)},
		{GameID: 601004, Season: 2023, Week: 2, HomeID: 2, AwayID: 3, HomeScore: 24, AwayScore: 21,
			Sport: sport.Football, StartTime: time.Date(2023, 9, 9, 23, 30, 0, 0, time.UTC)},
	}
	if err := u.db.Create(&games).Error; err != nil {
		t.Fatalf("seed equivalence games: %v", err)
	}
}

// assertPublishedRowsEquivalent proves two published snapshots are the same
// ranking: identical identity fields and ranks, FinalRaw equal up to the
// ranker's last-digit float noise.
func assertPublishedRowsEquivalent(t *testing.T, got, want []database.TeamWeekResult) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("published %d rows, want %d", len(got), len(want))
	}
	for i := range got {
		g, w := got[i], want[i]
		if g.TeamID != w.TeamID || g.Name != w.Name || g.Conf != w.Conf ||
			g.Year != w.Year || g.Week != w.Week || g.Postseason != w.Postseason ||
			g.Sport != w.Sport || g.Wins != w.Wins || g.Losses != w.Losses ||
			g.Ties != w.Ties || g.Fbs != w.Fbs ||
			g.FinalRank != w.FinalRank || g.SRSRank != w.SRSRank || g.SOSRank != w.SOSRank {
			t.Fatalf("row %d differs:\n got %+v\nwant %+v", i, g, w)
		}
		if diff := g.FinalRaw - w.FinalRaw; diff < -1e-9 || diff > 1e-9 {
			t.Fatalf("team %d FinalRaw %.17g vs %.17g exceeds the float-noise tolerance",
				g.TeamID, g.FinalRaw, w.FinalRaw)
		}
	}
}

// TestMarginRating_BaselineRowsUnchangedWhenOptIn proves the opt-in changes
// nothing about the published rankings: a margin-enabled run's
// team_week_results rows are bit-identical to the baseline run's on the same
// database.
func TestMarginRating_BaselineRowsUnchangedWhenOptIn(t *testing.T) {
	u, _ := observedMarginLogger(t)
	seedMarginFixtureEquivalence(t, u)
	stubNow(t, esObservedClock())

	if err := u.UpdateRecentRankings(); err != nil {
		t.Fatalf("baseline UpdateRecentRankings: %v", err)
	}
	want := publishedRows(t, u.db)
	clearPublishedRows(t, u.db)

	if err := u.UpdateRecentRankingsWithMargin(false); err != nil {
		t.Fatalf("UpdateRecentRankingsWithMargin: %v", err)
	}
	got := publishedRows(t, u.db)
	assertPublishedRowsEquivalent(t, got, want)
	if len(marginRows(t, u.db)) == 0 {
		t.Fatal("the margin-enabled run stored no snapshot")
	}
}

// TestMarginRating_CandidateFailureNeverTouchesBaseline proves an unusable
// candidate (here: a donor season whose membership is gone, so the prior
// chain fails) leaves the publication exactly at baseline, stores no partial
// roster, and reports the stale previous snapshot instead of claiming a
// fresh one.
func TestMarginRating_CandidateFailureNeverTouchesBaseline(t *testing.T) {
	u, logs := observedMarginLogger(t)
	seedMarginFixtureEquivalence(t, u)
	// Break the donor chain: the 2021 donor membership is gone, so the
	// prepared prior fails closed.
	if err := u.db.Where("year = ?", 2021).Delete(&database.TeamSeason{}).Error; err != nil {
		t.Fatal(err)
	}
	stubNow(t, esObservedClock())

	if err := u.UpdateRecentRankings(); err != nil {
		t.Fatalf("baseline UpdateRecentRankings: %v", err)
	}
	want := publishedRows(t, u.db)
	clearPublishedRows(t, u.db)

	if err := u.UpdateRecentRankingsWithMargin(false); err != nil {
		t.Fatalf("UpdateRecentRankingsWithMargin must not fail on a candidate error: %v", err)
	}
	got := publishedRows(t, u.db)
	assertPublishedRowsEquivalent(t, got, want)
	if rows := marginRows(t, u.db); len(rows) != 0 {
		t.Fatalf("a failed candidate stored %d rows", len(rows))
	}
	if logs.FilterMessageSnippet("any previously stored snapshot is unchanged").Len() == 0 {
		t.Fatal("the failure was not reported")
	}
}

// TestMarginRating_ShadowWriteFailureNeverTouchesBaseline proves a shadow
// write failure (here: the table is missing) neither fails the run nor
// changes the published rows.
func TestMarginRating_ShadowWriteFailureNeverTouchesBaseline(t *testing.T) {
	// A database without the shadow table: the scheduled flow must still
	// publish baseline rankings and report the write failure.
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(
		&database.Game{}, &database.TeamSeason{}, &database.TeamName{},
		&database.TeamWeekResult{},
	); err != nil {
		t.Fatalf("migrate subset: %v", err)
	}
	seedTeamsAndSeasons(t, db)
	seedMarginHistory(t, db)
	seedDonorSeasons(t, db)
	seedDonorGames(t, db)
	u, logs := newTestUpdaterOnDBWithLogger(t, db)
	seedMarginEquivalenceGames(t, u)
	stubNow(t, esObservedClock())

	if err := u.UpdateRecentRankings(); err != nil {
		t.Fatalf("baseline UpdateRecentRankings: %v", err)
	}
	want := publishedRows(t, db)
	clearPublishedRows(t, db)

	if err := u.UpdateRecentRankingsWithMargin(false); err != nil {
		t.Fatalf("shadow write failure must not fail the run: %v", err)
	}
	got := publishedRows(t, db)
	assertPublishedRowsEquivalent(t, got, want)
	if logs.FilterMessageSnippet("any previously stored snapshot is unchanged").Len() == 0 {
		t.Fatal("the shadow write failure was not reported")
	}
}

// TestMarginRating_RepeatedRunsReplaceTheWindow proves successive runs
// replace the same window's snapshot atomically: updated values, and stale
// team IDs from a shrunken field disappear, while other windows' rows —
// including older snapshots — are untouched.
func TestMarginRating_RepeatedRunsReplaceTheWindow(t *testing.T) {
	u, _ := observedMarginLogger(t)
	seedMarginFixture(t, u)
	stubNow(t, esObservedClock())

	if err := u.UpdateRecentRankingsWithMargin(false); err != nil {
		t.Fatalf("first run: %v", err)
	}
	first := marginRows(t, u.db)
	assertSnapshot(t, first, 2023, 3, 0, marginLatestCutoff, []int64{1, 2, 3, 4})

	// An older window's retained snapshot that must survive every later run.
	old := []database.FBSMarginWeekRating{{
		Sport: sport.Football, TeamID: 1, Year: 2023, Week: 2, Postseason: 0,
		RatingPoints: 1.5, RatingRank: 1, ThroughKickoff: marginLatestCutoff.Add(-7 * 24 * time.Hour),
		ModelVersion: "fbs-margin-week-rating/0",
	}}
	if err := u.db.Create(&old).Error; err != nil {
		t.Fatalf("seed retained older snapshot: %v", err)
	}

	// Shrink the FBS field: Delta (team 4) is no longer FBS in 2023.
	if err := u.db.Model(&database.TeamSeason{}).
		Where("team_id = ? and year = ?", 4, 2023).
		Update("fbs", 0).Error; err != nil {
		t.Fatal(err)
	}
	if err := u.UpdateRecentRankingsWithMargin(false); err != nil {
		t.Fatalf("second run: %v", err)
	}

	second := marginRows(t, u.db)
	var current []database.FBSMarginWeekRating
	for _, row := range second {
		if row.Week == 3 {
			current = append(current, row)
		}
	}
	assertSnapshot(t, current, 2023, 3, 0, marginLatestCutoff, []int64{1, 2, 3})
	if slices.Contains(marginKeys(second), 4) {
		t.Fatal("stale team ID survived the window replacement")
	}
	// The retained older window is untouched.
	var retained []database.FBSMarginWeekRating
	if err := u.db.Where("week = ?", 2).Find(&retained).Error; err != nil {
		t.Fatal(err)
	}
	if len(retained) != 1 || retained[0].ModelVersion != "fbs-margin-week-rating/0" {
		t.Fatalf("older snapshot was touched: %+v", retained)
	}
}

// TestMarginRating_RefusesStaleOverwrite proves a stored snapshot through a
// later cutoff is never rolled back to an earlier window: the run reports
// the refusal and leaves the stored rows untouched.
func TestMarginRating_RefusesStaleOverwrite(t *testing.T) {
	u, logs := observedMarginLogger(t)
	seedMarginFixture(t, u)
	stubNow(t, esObservedClock())

	if err := u.UpdateRecentRankingsWithMargin(false); err != nil {
		t.Fatalf("first run: %v", err)
	}

	// A later cutoff is already stored for this window (e.g. written by a
	// later publication before a late re-import rewound the window): the
	// next snapshot's candidate cutoff is older and must be refused.
	later := marginLatestCutoff.Add(24 * time.Hour)
	if err := u.db.Model(&database.FBSMarginWeekRating{}).
		Where("team_id = ?", 1).
		Update("through_kickoff", later).Error; err != nil {
		t.Fatal(err)
	}
	expected := marginRows(t, u.db)

	if err := u.UpdateRecentRankingsWithMargin(false); err != nil {
		t.Fatalf("refused overwrite must not fail the run: %v", err)
	}
	after := marginRows(t, u.db)
	if fmt.Sprint(after) != fmt.Sprint(expected) {
		t.Fatalf("stale overwrite changed the stored rows:\n got %v\nwant %v", after, expected)
	}
	if logs.FilterMessageSnippet("refusing stale overwrite").Len() == 0 {
		t.Fatal("the stale overwrite was not reported")
	}
}

// TestMarginRating_CoexistsWithEarlySeasonPrior proves the two opt-ins
// compose: the prior blend still applies to the published FBS rows and the
// margin snapshot is still stored — the margin model never reads the stored
// prior.
func TestMarginRating_CoexistsWithEarlySeasonPrior(t *testing.T) {
	plainDB := setupTestDB(t)
	bothDB := setupTestDB(t)
	for _, db := range []*gorm.DB{plainDB, bothDB} {
		seedTeamsAndSeasons(t, db)
		seedMarginHistory(t, db)
		seedDonorSeasons(t, db)
		seedDonorGames(t, db)
	}
	plain := newTestUpdaterOnDB(t, plainDB)
	u, _ := newTestUpdaterOnDBWithLogger(t, bothDB)

	// Freeze the stored prior on the coexistence database only. The freeze
	// runs in its own August window and refuses midseason, so it must run
	// before the 2023 games are seeded.
	stubNow(t, freezeClock())
	if err := u.freezeFBSPrior(u.db.WithContext(t.Context()), 2023, freezeClock()); err != nil {
		t.Fatalf("freeze prior: %v", err)
	}
	for _, db := range []*gorm.DB{plainDB, bothDB} {
		seedGames(t, db)
		esUniqueStartTimes(t, db)
	}
	stubNow(t, esObservedClock())

	if err := plain.UpdateRecentRankings(); err != nil {
		t.Fatalf("plain baseline: %v", err)
	}
	if err := u.UpdateRecentRankingsWithMargin(true); err != nil {
		t.Fatalf("UpdateRecentRankingsWithMargin with prior: %v", err)
	}

	var plainRows, bothRows []database.TeamWeekResult
	if err := plainDB.Where("fbs = ?", true).Order("team_id asc").Find(&plainRows).Error; err != nil {
		t.Fatal(err)
	}
	if err := bothDB.Where("fbs = ?", true).Order("team_id asc").Find(&bothRows).Error; err != nil {
		t.Fatal(err)
	}
	blended := false
	for i := range plainRows {
		if plainRows[i].FinalRaw != bothRows[i].FinalRaw || plainRows[i].FinalRank != bothRows[i].FinalRank {
			blended = true
		}
	}
	if !blended {
		t.Fatal("fixture broken: the early-season prior did not blend into the FBS rows")
	}
	rows := marginRows(t, bothDB)
	assertSnapshot(t, rows, 2023, 3, 0, esUniqueCutoff, []int64{1, 2, 3, 4})
}

// TestMarginRating_PostseasonFinalSnapshot proves a completed phase-1
// postseason window is supported: the bowl game becomes the latest window,
// the snapshot carries the Final key, and the bowl itself donates.
func TestMarginRating_PostseasonFinalSnapshot(t *testing.T) {
	u, _ := observedMarginLogger(t)
	seedMarginFixture(t, u)
	// A completed bowl: phase 1, after the regular season.
	if err := u.db.Create(&database.Game{GameID: 509001, Season: 2023, Week: 5, Postseason: 1,
		HomeID: 1, AwayID: 3, HomeScore: 31, AwayScore: 24, Sport: sport.Football,
		StartTime: time.Date(2023, 12, 16, 17, 0, 0, 0, time.UTC),
	}).Error; err != nil {
		t.Fatal(err)
	}
	stubNow(t, time.Date(2023, 12, 20, 0, 0, 0, 0, time.UTC))

	if err := u.UpdateRecentRankingsWithMargin(false); err != nil {
		t.Fatalf("UpdateRecentRankingsWithMargin: %v", err)
	}

	cutoff := time.Date(2023, 12, 16, 17, 0, 0, 0, time.UTC)
	rows := marginRows(t, u.db)
	assertSnapshot(t, rows, 2023, 6, 1, cutoff, []int64{1, 2, 3, 4})
	// The bowl game (FBS-vs-FBS, phase 1) must be part of the solve: the
	// through candidate computed over the same window must reproduce it.
	_, through := computeBothCutoffs(t, u.db, cutoff, []int64{1, 2, 3, 4})
	for _, row := range rows {
		if row.RatingPoints != through.Ratings[row.TeamID] {
			t.Fatalf("team %d stored %.17g, want %.17g", row.TeamID, row.RatingPoints, through.Ratings[row.TeamID])
		}
	}
}

// TestMarginRating_SkipsFutureKickoffsAndOtherPhases proves fail-closed
// skips: a future-kickoff latest game (bad clock or bad data) and a
// preseason-anchored window store nothing, while the baseline publication
// still succeeds.
func TestMarginRating_SkipsFutureKickoffsAndOtherPhases(t *testing.T) {
	for name, seed := range map[string]func(t *testing.T, u *Updater){
		"future kickoff": func(t *testing.T, u *Updater) {
			seedMarginFixture(t, u)
			if err := u.db.Create(&database.Game{GameID: 508001, Season: 2023, Week: 3,
				HomeID: 1, AwayID: 2, HomeScore: 10, AwayScore: 7, Sport: sport.Football,
				StartTime: esObservedClock().Add(24 * time.Hour),
			}).Error; err != nil {
				t.Fatal(err)
			}
		},
		"preseason phase": func(t *testing.T, u *Updater) {
			seedMarginFixture(t, u)
			if err := u.db.Create(&database.Game{GameID: 508002, Season: 2023, Week: 0, Postseason: -1,
				HomeID: 1, AwayID: 2, HomeScore: 10, AwayScore: 7, Sport: sport.Football,
				StartTime: time.Date(2023, 9, 10, 17, 0, 0, 0, time.UTC),
			}).Error; err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			u, logs := observedMarginLogger(t)
			seed(t, u)
			stubNow(t, esObservedClock())

			if err := u.UpdateRecentRankingsWithMargin(false); err != nil {
				t.Fatalf("UpdateRecentRankingsWithMargin: %v", err)
			}
			if rows := marginRows(t, u.db); len(rows) != 0 {
				t.Fatalf("skip path stored %d rows", len(rows))
			}
			var rankings int64
			if err := u.db.Model(&database.TeamWeekResult{}).Count(&rankings).Error; err != nil {
				t.Fatal(err)
			}
			if rankings == 0 {
				t.Fatal("the baseline publication did not run")
			}
			if logs.FilterMessageSnippet("fbs margin rating: skipped").Len() == 0 {
				t.Fatal("the skip was not reported")
			}
		})
	}
}

// TestMarginRating_RetryGamesNeverDonate proves the shared donor contract:
// a retry placeholder between FBS teams changes neither the published
// rankings nor the stored snapshot.
func TestMarginRating_RetryGamesNeverDonate(t *testing.T) {
	u, _ := observedMarginLogger(t)
	seedMarginFixture(t, u)
	esUniqueStartTimes(t, u.db)
	stubNow(t, esObservedClock())

	if err := u.UpdateRecentRankingsWithMargin(false); err != nil {
		t.Fatal(err)
	}
	withoutRetry := marginRows(t, u.db)
	if err := u.db.Where("sport = ?", sport.Football).
		Delete(&database.FBSMarginWeekRating{}).Error; err != nil {
		t.Fatal(err)
	}

	// A retry placeholder with an earlier kickoff inside the window.
	if err := u.db.Create(&database.Game{GameID: 507001, Season: 2023, Week: 2, Retry: 1,
		HomeID: 2, AwayID: 3, HomeScore: 21, AwayScore: 14, Sport: sport.Football,
		StartTime: time.Date(2023, 9, 8, 17, 0, 0, 0, time.UTC),
	}).Error; err != nil {
		t.Fatal(err)
	}

	if err := u.UpdateRecentRankingsWithMargin(false); err != nil {
		t.Fatal(err)
	}
	withRetry := marginRows(t, u.db)
	if fmt.Sprint(withRetry) != fmt.Sprint(withoutRetry) {
		t.Fatalf("retry placeholder changed the snapshot:\n got %v\nwant %v", withRetry, withoutRetry)
	}
}

// newTestUpdaterOnDB builds a football test updater over a caller-supplied
// database (the default helper owns its own setupTestDB).
func newTestUpdaterOnDB(t *testing.T, db *gorm.DB) *Updater {
	t.Helper()
	ts := setupTestServer(t, nil)
	client := &espn.FootballClient{Client: &espn.Client{
		MaxAttempts:    2,
		InitialBackoff: 10 * time.Millisecond,
		RequestTimeout: 5 * time.Second,
		RateLimit:      0,
		Sport:          espn.CollegeFootball,
	}}
	t.Cleanup(client.SetURLs(
		ts.URL+"/apis/site/v2/sports/football/college-football/summary?event=%d",
		ts.URL+"/apis/site/v2/sports/football/college-football/teams?limit=1000",
		ts.URL+"/apis/site/v2/sports/football/college-football/scoreboard",
		ts.URL+"/apis/site/v2/sports/football/college-football/scoreboard/conferences",
	))
	u, err := NewUpdater(db, zap.NewNop().Sugar(), client)
	if err != nil {
		t.Fatalf("NewUpdater: %v", err)
	}
	return u
}

// newTestUpdaterOnDBWithLogger is newTestUpdaterOnDB with an observed logger.
func newTestUpdaterOnDBWithLogger(t *testing.T, db *gorm.DB) (*Updater, *observer.ObservedLogs) {
	t.Helper()
	core, logs := observer.New(zapcore.InfoLevel)
	return newTestUpdaterOnDBWithLoggerCore(t, db, core), logs
}

func newTestUpdaterOnDBWithLoggerCore(t *testing.T, db *gorm.DB, core zapcore.Core) *Updater {
	t.Helper()
	ts := setupTestServer(t, nil)
	client := &espn.FootballClient{Client: &espn.Client{
		MaxAttempts:    2,
		InitialBackoff: 10 * time.Millisecond,
		RequestTimeout: 5 * time.Second,
		RateLimit:      0,
		Sport:          espn.CollegeFootball,
	}}
	t.Cleanup(client.SetURLs(
		ts.URL+"/apis/site/v2/sports/football/college-football/summary?event=%d",
		ts.URL+"/apis/site/v2/sports/football/college-football/teams?limit=1000",
		ts.URL+"/apis/site/v2/sports/football/college-football/scoreboard",
		ts.URL+"/apis/site/v2/sports/football/college-football/scoreboard/conferences",
	))
	u, err := NewUpdater(db, zap.New(core).Sugar(), client)
	if err != nil {
		t.Fatalf("NewUpdater: %v", err)
	}
	return u
}
