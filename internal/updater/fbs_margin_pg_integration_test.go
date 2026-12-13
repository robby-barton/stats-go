//go:build integration

package updater

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"gorm.io/gorm"

	"github.com/robby-barton/stats-go/internal/database"
	"github.com/robby-barton/stats-go/internal/integration"
	"github.com/robby-barton/stats-go/internal/sport"
)

// TestIntegration_MarginRatingSnapshotOnPostgres exercises the scheduled live
// margin-rating shadow write against the disposable PostgreSQL harness: the
// scheduled flow publishes baseline rankings and stores the snapshot with the
// documented column types and window key, then replaces the same window
// atomically after the FBS field shrinks. It fails rather than skips unless
// the STATS_TEST_PG_* contract in internal/integration is set;
// `make test-integration` bootstraps it.
func TestIntegration_MarginRatingSnapshotOnPostgres(t *testing.T) {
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
	stubNow(t, esObservedClock())

	u := newTestUpdaterOnDB(t, db)
	if err := u.UpdateRecentRankingsWithMargin(false); err != nil {
		t.Fatalf("UpdateRecentRankingsWithMargin on postgres: %v", err)
	}

	// Storage contract on the real server.
	assertMarginRatingColumns(t, db)
	var pk []string
	if err := db.Raw(`SELECT kcu.column_name FROM information_schema.table_constraints tc
		JOIN information_schema.key_column_usage kcu
		  ON tc.constraint_name = kcu.constraint_name
		 AND tc.constraint_schema = kcu.constraint_schema
		WHERE tc.table_schema = 'public' AND tc.table_name = 'fbs_margin_week_ratings'
		  AND tc.constraint_type = 'PRIMARY KEY'
		ORDER BY kcu.ordinal_position`).Scan(&pk).Error; err != nil {
		t.Fatalf("read shadow primary key: %v", err)
	}
	wantPK := []string{"sport", "team_id", "year", "week", "postseason"}
	if len(pk) != len(wantPK) {
		t.Fatalf("shadow primary key = %v, want (%v)", pk, wantPK)
	}
	for i := range wantPK {
		if pk[i] != wantPK[i] {
			t.Fatalf("shadow primary key = %v, want (%v)", pk, wantPK)
		}
	}

	rows := marginRows(t, db)
	assertSnapshot(t, rows, 2023, 3, 0, esUniqueCutoff, []int64{1, 2, 3, 4})

	// Shrink the field and rerun: the same window is replaced atomically,
	// and the stale team ID disappears.
	if err := db.Model(&database.TeamSeason{}).
		Where("team_id = ? and year = ?", 4, 2023).
		Update("fbs", 0).Error; err != nil {
		t.Fatal(err)
	}
	if err := u.UpdateRecentRankingsWithMargin(false); err != nil {
		t.Fatalf("second run on postgres: %v", err)
	}
	var current []database.FBSMarginWeekRating
	if err := db.Where("week = ?", 3).Order("team_id asc").Find(&current).Error; err != nil {
		t.Fatal(err)
	}
	assertSnapshot(t, current, 2023, 3, 0, esUniqueCutoff, []int64{1, 2, 3})

	// The published ranking rows are untouched by the shadow path.
	var rankings int64
	if err := db.Model(&database.TeamWeekResult{}).
		Where("sport = ?", sport.Football).Count(&rankings).Error; err != nil {
		t.Fatal(err)
	}
	if rankings != 6 {
		t.Fatalf("published %d ranking rows, want 6 (4 FBS + 2 FCS)", rankings)
	}

	// The additive migration is idempotent over a populated shadow table:
	// a rerun must leave every stored snapshot row untouched.
	marginRowsBeforeRerun := marginRows(t, db)
	if err := database.MigrateSchema(db); err != nil {
		t.Fatalf("rerun MigrateSchema over populated shadow table: %v", err)
	}
	after := marginRows(t, db)
	if fmt.Sprint(after) != fmt.Sprint(marginRowsBeforeRerun) {
		t.Fatalf("migration rerun changed the stored snapshot rows:\n got %v\nwant %v",
			after, marginRowsBeforeRerun)
	}

	// Inject a real SQL error when the shadow donor loader selects neutral-site
	// flags. PostgreSQL would abort a baseline transaction sharing this read.
	var injected bool
	if err := db.Callback().Row().Before("gorm:row").Register("test:fail_margin_donor_query", func(tx *gorm.DB) {
		if tx.Statement.Table != "games" || !slices.ContainsFunc(tx.Statement.Selects, func(s string) bool {
			return strings.Contains(s, "games.neutral")
		}) {
			return
		}
		injected = true
		_, err := tx.Statement.ConnPool.ExecContext(tx.Statement.Context, "SELECT CAST('shadow donor failure' AS integer)")
		_ = tx.AddError(err)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Where("sport = ?", sport.Football).Delete(&database.TeamWeekResult{}).Error; err != nil {
		t.Fatalf("clear fixture baseline rows: %v", err)
	}
	if err := u.UpdateRecentRankingsWithMargin(true); err != nil {
		t.Fatalf("shadow donor query failure prevented baseline publication: %v", err)
	}
	if !injected {
		t.Fatal("did not inject a donor query failure")
	}
	if err := db.Model(&database.TeamWeekResult{}).
		Where("sport = ?", sport.Football).Count(&rankings).Error; err != nil || rankings != 6 {
		t.Fatalf("baseline publication after shadow failure: rows %d, err %v", rankings, err)
	}
	if got := marginRows(t, db); fmt.Sprint(got) != fmt.Sprint(after) {
		t.Fatalf("failed shadow read changed stored rows:\n got %v\nwant %v", got, after)
	}
}

// integrationMarginDB provisions a unique disposable fixture database via
// the shared integration helper.
func integrationMarginDB(t *testing.T) *gorm.DB {
	t.Helper()
	return integration.NewFixture(t, "updater_margin").Open(t)
}

// assertMarginRatingColumns verifies the shadow table's documented storage
// contract on the real server: double-precision points (never numeric), a
// timezone-aware kickoff instant, and a non-null model version.
func assertMarginRatingColumns(t *testing.T, db *gorm.DB) {
	t.Helper()
	for column, want := range map[string]string{
		"rating_points":   "double precision",
		"through_kickoff": "timestamp with time zone",
		"model_version":   "text",
	} {
		var got string
		if err := db.Raw(`SELECT data_type FROM information_schema.columns
			WHERE table_schema = 'public' AND table_name = 'fbs_margin_week_ratings'
			AND column_name = ?`, column).Scan(&got).Error; err != nil {
			t.Fatalf("read %s type: %v", column, err)
		}
		if got != want {
			t.Errorf("fbs_margin_week_ratings.%s type = %q, want %q", column, got, want)
		}
	}
}
