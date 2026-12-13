//go:build integration

package updater

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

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

	// A retired version-1 row the version-2 series must preserve
	// byte-for-byte through every later write and migration rerun.
	v1Row := database.FBSMarginWeekRating{Sport: sport.Football, TeamID: 1, Year: 2022,
		Week: 9, Postseason: 0, RatingPoints: -3.25, RatingRank: 1,
		ThroughKickoff: time.Date(2022, time.November, 5, 19, 0, 0, 0, time.UTC),
		ModelVersion:   marginModelVersionV1}
	if err := db.Create(&v1Row).Error; err != nil {
		t.Fatalf("seed version-1 row: %v", err)
	}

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
	var current []database.FBSMarginRatingSnapshot
	if err := db.Where("week = ?", 3).Order("team_id asc").Find(&current).Error; err != nil {
		t.Fatal(err)
	}
	assertSnapshot(t, current, 2023, 3, 0, esUniqueCutoff, []int64{1, 2, 3})

	// The retired version-1 table is byte-for-byte unchanged (timestamps
	// compared as instants: PostgreSQL may echo them in a local zone).
	var v1After []database.FBSMarginWeekRating
	if err := db.Order("team_id asc").Find(&v1After).Error; err != nil {
		t.Fatal(err)
	}
	if len(v1After) != 1 ||
		v1After[0].Sport != v1Row.Sport || v1After[0].TeamID != v1Row.TeamID ||
		v1After[0].Year != v1Row.Year || v1After[0].Week != v1Row.Week ||
		v1After[0].Postseason != v1Row.Postseason ||
		v1After[0].RatingPoints != v1Row.RatingPoints || v1After[0].RatingRank != v1Row.RatingRank ||
		!v1After[0].ThroughKickoff.Equal(v1Row.ThroughKickoff) ||
		v1After[0].ModelVersion != v1Row.ModelVersion {
		t.Fatalf("version-1 table changed:\n got %v\nwant %v", v1After, []database.FBSMarginWeekRating{v1Row})
	}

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

// assertMarginRatingColumns verifies the shadow tables' documented storage
// contract on the real server: double-precision points (never numeric), a
// timezone-aware kickoff instant, and a non-null model version — for both the
// retired version-1 table and the versioned snapshot table.
func assertMarginRatingColumns(t *testing.T, db *gorm.DB) {
	t.Helper()
	for table, wantPK := range map[string]string{
		"fbs_margin_week_ratings":     "",
		"fbs_margin_rating_snapshots": "model_version",
	} {
		for column, want := range map[string]string{
			"rating_points":   "double precision",
			"through_kickoff": "timestamp with time zone",
			"model_version":   "text",
		} {
			var got string
			if err := db.Raw(`SELECT data_type FROM information_schema.columns
				WHERE table_schema = 'public' AND table_name = ?
				AND column_name = ?`, table, column).Scan(&got).Error; err != nil {
				t.Fatalf("read %s type: %v", column, err)
			}
			if got != want {
				t.Errorf("%s.%s type = %q, want %q", table, column, got, want)
			}
		}
		if wantPK == "" {
			continue
		}
		// The versioned table's primary key must include model_version so
		// separately versioned series never collide.
		var pk []string
		if err := db.Raw(`SELECT kcu.column_name FROM information_schema.table_constraints tc
			JOIN information_schema.key_column_usage kcu
			  ON tc.constraint_name = kcu.constraint_name
			 AND tc.constraint_schema = kcu.constraint_schema
			WHERE tc.table_schema = 'public' AND tc.table_name = 'fbs_margin_rating_snapshots'
			  AND tc.constraint_type = 'PRIMARY KEY' AND kcu.column_name = ?
			ORDER BY kcu.ordinal_position`, wantPK).Scan(&pk).Error; err != nil {
			t.Fatalf("read snapshot primary key: %v", err)
		}
		if len(pk) != 1 || pk[0] != wantPK {
			t.Errorf("fbs_margin_rating_snapshots primary key omits %q: %v", wantPK, pk)
		}
	}
}
