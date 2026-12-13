//go:build integration

package updater

import (
	"slices"
	"testing"

	"gorm.io/gorm"

	"github.com/robby-barton/stats-go/internal/database"
	"github.com/robby-barton/stats-go/internal/sport"
)

// TestIntegration_MarginRatingBackfillOnPostgres exercises the historical FBS
// margin-rating backfill against the disposable PostgreSQL harness: the dry
// run writes nothing, --apply fills the eligible windows through the shared
// publication lock (per-season transactions, live-owned key and existence
// rechecked under the lock), a rerun is exactly idempotent, and every
// baseline table is untouched. It fails rather than skips unless the
// STATS_TEST_PG_* contract in internal/integration is set; `make
// test-integration` bootstraps it.
func TestIntegration_MarginRatingBackfillOnPostgres(t *testing.T) {
	db := integrationMarginDB(t)

	// The migrate-schema contract: the additive migration applies to a fresh
	// fixture database exactly as the Compose one-shot service runs it.
	if err := database.MigrateSchema(db); err != nil {
		t.Fatalf("MigrateSchema on fresh fixture: %v", err)
	}

	seedTeamsAndSeasons(t, db)
	seedMarginHistory(t, db)
	seedDonorSeasons(t, db)
	seedDonorGames(t, db)
	seedGames(t, db)
	esUniqueStartTimes(t, db)
	seedBackfillBowlGames(t, db)
	seedBackfillResults(t, db)
	u := newTestUpdaterOnDB(t, db)
	before := integrationBackfillBaseline(t, db)

	// Dry run: nothing is written.
	dry, err := u.MarginRatingBackfill(MarginBackfillOptions{})
	if err != nil {
		t.Fatalf("dry run on postgres: %v", err)
	}
	if dry.WindowsFilled != 4 || dry.RowsWritten != 0 || dry.SkippedLiveOwned != 1 ||
		dry.SkippedUnresolved != 1 {
		t.Fatalf("dry run counts: filled %d rows %d live %d unresolved %d",
			dry.WindowsFilled, dry.RowsWritten, dry.SkippedLiveOwned, dry.SkippedUnresolved)
	}
	if rows := backfillRows(t, db); len(rows) != 0 {
		t.Fatalf("the dry run wrote %d shadow rows on postgres", len(rows))
	}
	assertBaselineUnchanged(t, db, before)

	// Apply: the four eligible windows are stored through the publication
	// lock with the documented cutoffs and conventions.
	apply, err := u.MarginRatingBackfill(MarginBackfillOptions{Apply: true})
	if err != nil {
		t.Fatalf("apply on postgres: %v", err)
	}
	if apply.WindowsFilled != 4 || apply.RowsWritten != 16 {
		t.Fatalf("apply counts: filled %d rows %d, want 4/16",
			apply.WindowsFilled, apply.RowsWritten)
	}
	ids := []int64{1, 2, 3, 4}
	assertWindowRatings(t, db, 2023, 1, 0, backfillWeek1Cutoff, ids,
		expectedBackfillField(t, db, backfillWeek1Cutoff, false))
	assertWindowRatings(t, db, 2023, 2, 0, backfillWeek2Cutoff, ids,
		expectedBackfillField(t, db, backfillWeek2Cutoff, false))
	assertWindowRatings(t, db, 2023, 3, 0, backfillFallback, ids,
		expectedBackfillField(t, db, backfillFallback, true))
	assertWindowRatings(t, db, 2022, 2, 1, backfillFinal2022, ids, nil)
	if rows := backfillRowsForWindow(t, db, 2023, 3, 1); len(rows) != 0 {
		t.Fatalf("the live-owned final was filled with %d rows", len(rows))
	}
	assertBaselineUnchanged(t, db, before)

	// Rerun: exactly idempotent, every window reports existing.
	afterFirst := backfillRows(t, db)
	rerun, err := u.MarginRatingBackfill(MarginBackfillOptions{Apply: true})
	if err != nil {
		t.Fatalf("rerun on postgres: %v", err)
	}
	if rerun.WindowsFilled != 0 || rerun.RowsWritten != 0 || rerun.SkippedExisting != 4 {
		t.Fatalf("rerun counts: filled %d rows %d existing %d, want 0/0/4",
			rerun.WindowsFilled, rerun.RowsWritten, rerun.SkippedExisting)
	}
	afterSecond := backfillRows(t, db)
	if !slices.EqualFunc(afterFirst, afterSecond, func(a, b database.FBSMarginWeekRating) bool {
		return a == b
	}) {
		t.Fatal("the rerun changed stored shadow rows on postgres")
	}
	assertBaselineUnchanged(t, db, before)
}

// integrationBackfillBaseline counts every table the backfill must never
// touch on the real server.
func integrationBackfillBaseline(t *testing.T, db *gorm.DB) baselineCounts {
	t.Helper()
	before := readBaselineCounts(t, db)
	var marginRows int64
	if err := db.Table("fbs_margin_week_ratings").Count(&marginRows).Error; err != nil {
		t.Fatalf("count fbs_margin_week_ratings: %v", err)
	}
	if marginRows != 0 {
		t.Fatalf("fixture preexisting shadow rows: %d", marginRows)
	}
	// The sport column contract holds on the real server too.
	var ncaamWindows int64
	if err := db.Table("team_week_results").
		Where("sport = ?", sport.Basketball).Count(&ncaamWindows).Error; err != nil {
		t.Fatalf("count ncaam windows: %v", err)
	}
	return before
}
