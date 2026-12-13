//go:build integration

// Production-schema contract on PostgreSQL 16, verified against the shared
// disposable-server harness (internal/integration). The test uses the
// production constructor (NewDatabase with explicit DBParams) and
// MigrateSchema — the same entry points docker-compose runs — on a fresh
// fixture database, then checks catalog and behavior:
//
//   - exactly the 16 expected tables, no more
//   - the core composite primary keys, including their `sport` scope
//     (team_names, team_seasons) and `postseason` scope (team_week_results)
//   - games.game_id is globally unique (ESPN reuses event IDs across sports;
//     a per-sport key would break the dependent stat tables)
//   - fbs_season_priors carries a plain (non-serial) `season` primary key
//   - team_week_results.final_raw is `double precision` (the stats-web
//     contract; postgres.js reads numeric columns as strings)
//
// The documented numeric→double precision repair is rehearsed on a
// populated fixture: a database whose final_raw was initialized as numeric
// (GORM's default mapping before the model pinned the storage type — the
// Compose smoke test finding in docs/ncaaw-launch-plan.md) is migrated with
// the current model, and representative keyed fractional values must
// survive the table rewrite — including a rerun of the migration itself.
package database_test

import (
	"errors"
	"strings"
	"testing"

	"gorm.io/gorm"

	"github.com/robby-barton/stats-go/internal/database"
	"github.com/robby-barton/stats-go/internal/integration"
	"github.com/robby-barton/stats-go/internal/sport"
)

// TestIntegration_SchemaContractOnPostgres verifies the full schema contract
// on a fresh disposable PostgreSQL 16 fixture and rehearses the documented
// numeric→double precision repair on a populated one. It fails rather than
// skips unless the STATS_TEST_PG_* contract in internal/integration is set;
// `make test-integration` bootstraps it.
func TestIntegration_SchemaContractOnPostgres(t *testing.T) {
	fixture := integration.NewFixture(t, "database_schema")

	// The production constructor — not the test helper's Open — so the
	// migration runs through the exact connection path docker-compose uses.
	db, err := database.NewDatabase(&fixture.Params)
	if err != nil {
		t.Fatalf("production constructor on the fixture database: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})

	if err := database.MigrateSchema(db); err != nil {
		t.Fatalf("MigrateSchema on fresh fixture: %v", err)
	}

	t.Run("fresh fixture catalog", func(t *testing.T) {
		assertTableSet(t, db)
		assertSeasonPriorKey(t, db)
		assertFinalRawType(t, db, "double precision", "fresh migrate")
		assertMarginRatingColumnTypes(t, db)
	})

	t.Run("key behavior", func(t *testing.T) {
		assertKeyBehavior(t, db)
	})

	// Repair rehearsal: a database whose final_raw column was initialized
	// as numeric. MigrateSchema — the migrate-schema one-shot Compose
	// service — is the documented repair path (docs/multi-repo-workflow.md).
	t.Run("numeric to double precision repair", func(t *testing.T) {
		degradeFinalRawToNumeric(t, db)
		assertFinalRawType(t, db, "numeric", "simulated pre-repair install")

		// Populate while the column is still numeric, with representative
		// keyed fractional values (distinct composite keys, regular and
		// Final rows): exactly representable binary fractions plus a
		// realistic five-decimal ranking score.
		populated := []keyedFinalRaw{
			{teamID: 2, year: 2027, week: 1, postseason: 0, sp: sport.WomensBasketball, finalRaw: 0.9375},
			{teamID: 2, year: 2027, week: 2, postseason: 0, sp: sport.WomensBasketball, finalRaw: 12.6875},
			{teamID: 2, year: 2027, week: 0, postseason: 1, sp: sport.WomensBasketball, finalRaw: 0.92857},
			{teamID: 3, year: 2026, week: 0, postseason: 1, sp: sport.Basketball, finalRaw: 0.8125},
		}
		for _, r := range populated {
			insertTeamWeekResult(t, db, r)
		}

		// The repair: rerun the migration over the populated table.
		if err := database.MigrateSchema(db); err != nil {
			t.Fatalf("repair MigrateSchema over populated fixture: %v", err)
		}
		assertFinalRawType(t, db, "double precision", "repaired")
		assertPopulatedRowsSurvive(t, db, populated)

		// The migration is additive and idempotent: a rerun must not touch
		// the repaired rows.
		if err := database.MigrateSchema(db); err != nil {
			t.Fatalf("rerun MigrateSchema after repair: %v", err)
		}
		assertFinalRawType(t, db, "double precision", "after rerun")
		assertPopulatedRowsSurvive(t, db, populated)
	})
}

// ---------------------------------------------------------------------------
// Catalog assertions
// ---------------------------------------------------------------------------

func contains(haystack []string, want string) bool {
	for _, v := range haystack {
		if v == want {
			return true
		}
	}
	return false
}

func assertTableSet(t *testing.T, db *gorm.DB) {
	t.Helper()

	// expectedTables mirrors MigrateSchema's model list: the migration must
	// produce exactly these tables and no others.
	expectedTables := []string{
		"team_names", "team_seasons", "team_week_results", "fbs_season_priors",
		"fbs_margin_week_ratings", "fbs_margin_rating_snapshots",
		"games", "team_game_stats", "passing_stats", "rushing_stats",
		"receiving_stats", "return_stats", "kick_stats", "punt_stats",
		"interception_stats", "fumble_stats", "defensive_stats",
	}

	var tables []string
	if err := db.Raw(`SELECT table_name FROM information_schema.tables
		WHERE table_schema = 'public' AND table_type = 'BASE TABLE' ORDER BY table_name`).
		Scan(&tables).Error; err != nil {
		t.Fatalf("list fixture tables: %v", err)
	}
	if len(tables) != len(expectedTables) {
		t.Errorf("public tables = %v (%d), want exactly the %d migrated tables",
			tables, len(tables), len(expectedTables))
	}
	for _, want := range expectedTables {
		if !contains(tables, want) {
			t.Errorf("missing table %q", want)
		}
	}
	if t.Failed() {
		return
	}

	// Primary keys of the shared tables: the composite keys must keep their
	// `sport` scope, and team_week_results must keep `postseason` in the key
	// so a regular snapshot and the Final coexist for one team/week.
	for table, want := range map[string][]string{
		"team_names":        {"team_id", "sport"},
		"team_seasons":      {"team_id", "year", "sport"},
		"team_week_results": {"team_id", "year", "week", "postseason", "sport"},
		"fbs_season_priors": {"season"},
		// The shadow snapshot shares the published ranking window key.
		"fbs_margin_week_ratings": {"sport", "team_id", "year", "week", "postseason"},
		// The versioned snapshot table adds model_version to the key so
		// separately versioned series never collide.
		"fbs_margin_rating_snapshots": {"sport", "team_id", "year", "week", "postseason", "model_version"},
		"games":                       {"game_id"},
	} {
		got := primaryKeyColumns(t, db, table)
		if len(got) != len(want) {
			t.Errorf("%s primary key = %v, want (%s)", table, got, strings.Join(want, ", "))
			continue
		}
		for i, col := range want {
			if got[i] != col {
				t.Errorf("%s primary key = %v, want (%s)", table, got, strings.Join(want, ", "))
				break
			}
		}
	}
}

func primaryKeyColumns(t *testing.T, db *gorm.DB, table string) []string {
	t.Helper()
	var columns []string
	if err := db.Raw(`SELECT kcu.column_name FROM information_schema.table_constraints tc
		JOIN information_schema.key_column_usage kcu
		  ON tc.constraint_name = kcu.constraint_name
		 AND tc.constraint_schema = kcu.constraint_schema
		WHERE tc.table_schema = 'public' AND tc.table_name = ?
		  AND tc.constraint_type = 'PRIMARY KEY'
		ORDER BY kcu.ordinal_position`, table).Scan(&columns).Error; err != nil {
		t.Fatalf("read %s primary key: %v", table, err)
	}
	return columns
}

func assertSeasonPriorKey(t *testing.T, db *gorm.DB) {
	t.Helper()
	// `season` is a plain primary key (autoIncrement:false): it must not be
	// sequence-backed, so explicit season years (2026, 2027) are stored
	// verbatim.
	var column struct {
		ColumnDefault *string `gorm:"column:column_default"`
		IsIdentity    *string `gorm:"column:is_identity"`
	}
	if err := db.Raw(`SELECT column_default, is_identity::text
		FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = 'fbs_season_priors' AND column_name = 'season'`).
		Scan(&column).Error; err != nil {
		t.Fatalf("read fbs_season_priors.season: %v", err)
	}
	if column.IsIdentity != nil && *column.IsIdentity == "YES" {
		t.Error("fbs_season_priors.season is an identity column; want a plain primary key")
	}
	if column.ColumnDefault != nil {
		t.Errorf("fbs_season_priors.season default = %q, want none (no sequence)",
			*column.ColumnDefault)
	}
}

// assertMarginRatingColumnTypes verifies the shadow tables' documented
// storage contract, including non-null values and double-precision points
// (never numeric, which stats-web would read as a string), for both the
// retired version-1 table and the versioned snapshot table.
func assertMarginRatingColumnTypes(t *testing.T, db *gorm.DB) {
	t.Helper()
	for _, table := range []string{"fbs_margin_week_ratings", "fbs_margin_rating_snapshots"} {
		for column, want := range map[string]string{
			"sport":           "text",
			"team_id":         "bigint",
			"year":            "bigint",
			"week":            "bigint",
			"postseason":      "bigint",
			"rating_rank":     "bigint",
			"rating_points":   "double precision",
			"through_kickoff": "timestamp with time zone",
			"model_version":   "text",
		} {
			if got := columnType(t, db, table, column); got != want {
				t.Errorf("%s.%s type = %q, want %q", table, column, got, want)
			}
			var nullable string
			if err := db.Raw(`SELECT is_nullable FROM information_schema.columns
				WHERE table_schema = 'public' AND table_name = ?
				AND column_name = ?`, table, column).Scan(&nullable).Error; err != nil {
				t.Fatalf("read %s nullability: %v", column, err)
			}
			if nullable != "NO" {
				t.Errorf("%s.%s is_nullable = %q, want NO", table, column, nullable)
			}
		}
	}
}

// columnType reads one column's information_schema data type.
func columnType(t *testing.T, db *gorm.DB, table, column string) string {
	t.Helper()
	var dataType string
	if err := db.Raw(`SELECT data_type FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = ? AND column_name = ?`, table, column).
		Scan(&dataType).Error; err != nil {
		t.Fatalf("read %s.%s type: %v", table, column, err)
	}
	return dataType
}

func assertFinalRawType(t *testing.T, db *gorm.DB, want, phase string) {
	t.Helper()
	if got := columnType(t, db, "team_week_results", "final_raw"); got != want {
		t.Errorf("%s: final_raw type = %q, want %q", phase, got, want)
	}
}

// ---------------------------------------------------------------------------
// Behavior assertions
// ---------------------------------------------------------------------------

// assertKeyBehavior exercises the composite keys the way concurrent writers
// do: an exact duplicate must conflict, and any key component (sport,
// postseason scope) must distinguish rows.
func assertKeyBehavior(t *testing.T, db *gorm.DB) {
	t.Helper()

	// team_names: ESPN reuses team IDs across sports, so (team_id, sport)
	// admits both and team_id alone does not.
	insertTeamName(t, db, 1, "Alpha Football", sport.Football)
	insertTeamName(t, db, 1, "Alpha Men Hoops", sport.Basketball)
	assertDuplicateRejected(t, db,
		"INSERT INTO team_names (team_id, name, sport) VALUES (1, 'Alpha Again', 'ncaaf')",
		"(team_id, sport) uniqueness")

	// team_week_results: the same team/week exists as a regular snapshot and
	// as the Final, and under each sport.
	insertTeamWeekResult(t, db, keyedFinalRaw{
		teamID: 1, year: 2027, week: 1, sp: sport.WomensBasketball, finalRaw: 0.9375})
	insertTeamWeekResult(t, db, keyedFinalRaw{
		teamID: 1, year: 2027, week: 1, postseason: 1, sp: sport.WomensBasketball, finalRaw: 0.9375})
	insertTeamWeekResult(t, db, keyedFinalRaw{
		teamID: 1, year: 2027, week: 1, sp: sport.Basketball, finalRaw: 0.9375})
	assertDuplicateRejected(t, db,
		`INSERT INTO team_week_results (team_id, name, year, week, postseason, sport)
		 VALUES (1, 'Alpha', 2027, 1, 0, 'ncaaw')`,
		"(team_id, year, week, postseason, sport) uniqueness")

	// games: game_id is globally unique — a cross-sport reuse of an ESPN
	// event ID must be refused, not stored twice.
	if err := db.Exec(`INSERT INTO games
		(game_id, sport, season, week, postseason, home_id, home_score, away_id, away_score)
		VALUES (401001, 'ncaaf', 2023, 1, 0, 1, 28, 2, 14)`).Error; err != nil {
		t.Fatalf("insert incumbent game: %v", err)
	}
	assertDuplicateRejected(t, db,
		`INSERT INTO games
		 (game_id, sport, season, week, postseason, home_id, home_score, away_id, away_score)
		 VALUES (401001, 'ncaam', 2024, 5, 0, 777, 100, 888, 98)`,
		"global games.game_id uniqueness")

	// fbs_season_priors: one row per season.
	if err := db.Exec(`INSERT INTO fbs_season_priors (season, artifact, checksum)
		VALUES (2023, 'artifact', 'checksum')`).Error; err != nil {
		t.Fatalf("insert prior: %v", err)
	}
	assertDuplicateRejected(t, db,
		"INSERT INTO fbs_season_priors (season, artifact, checksum) VALUES (2023, 'other', 'other')",
		"fbs_season_priors season key")

	// final_raw is a true float: a fractional score survives a full
	// round-trip exactly.
	insertTeamWeekResult(t, db, keyedFinalRaw{
		teamID: 9, year: 2027, week: 3, sp: sport.WomensBasketball, finalRaw: 0.9375})
	var finalRaw float64
	if err := db.Raw(`SELECT final_raw FROM team_week_results
		WHERE team_id = 9 AND year = 2027 AND week = 3 AND postseason = 0 AND sport = 'ncaaw'`).
		Scan(&finalRaw).Error; err != nil {
		t.Fatalf("read final_raw: %v", err)
	}
	if finalRaw != 0.9375 {
		t.Errorf("final_raw round-trip = %v, want 0.9375", finalRaw)
	}
}

func assertDuplicateRejected(t *testing.T, db *gorm.DB, sql, contract string) {
	t.Helper()
	err := db.Exec(sql).Error
	var pgErr interface{ SQLState() string }
	if !errors.As(err, &pgErr) || pgErr.SQLState() != "23505" { // unique_violation
		t.Errorf("%s: duplicate insert error = %v, want a PostgreSQL unique violation", contract, err)
	}
}

// ---------------------------------------------------------------------------
// Repair rehearsal helpers
// ---------------------------------------------------------------------------

func degradeFinalRawToNumeric(t *testing.T, db *gorm.DB) {
	t.Helper()
	if err := db.Exec(`ALTER TABLE team_week_results
		ALTER COLUMN final_raw TYPE numeric USING final_raw::numeric`).Error; err != nil {
		t.Fatalf("simulate pre-repair numeric install: %v", err)
	}
}

// keyedFinalRaw identifies one team_week_results row by its full composite
// key, with the fractional final_raw value the row carries.
type keyedFinalRaw struct {
	teamID     int64
	year       int64
	week       int64
	postseason int64
	sp         sport.Sport
	finalRaw   float64
}

func insertTeamName(t *testing.T, db *gorm.DB, teamID int64, name string, sp sport.Sport) {
	t.Helper()
	if err := db.Exec(`INSERT INTO team_names (team_id, name, sport) VALUES (?, ?, ?)`,
		teamID, name, string(sp)).Error; err != nil {
		t.Fatalf("insert team_names (%d, %s): %v", teamID, sp, err)
	}
}

func insertTeamWeekResult(t *testing.T, db *gorm.DB, r keyedFinalRaw) {
	t.Helper()
	if err := db.Exec(`INSERT INTO team_week_results
		(team_id, name, year, week, postseason, sport, final_raw, fbs)
		VALUES (?, 'Fixture', ?, ?, ?, ?, ?, true)`,
		r.teamID, r.year, r.week, r.postseason, string(r.sp), r.finalRaw).Error; err != nil {
		t.Fatalf("insert team_week_results (%d, %d, week %d, postseason %d, %s): %v",
			r.teamID, r.year, r.week, r.postseason, r.sp, err)
	}
}

// assertPopulatedRowsSurvive verifies every repaired row kept its exact
// fractional final_raw value under its own composite key.
func assertPopulatedRowsSurvive(t *testing.T, db *gorm.DB, rows []keyedFinalRaw) {
	t.Helper()
	for _, r := range rows {
		var stored float64
		if err := db.Raw(`SELECT final_raw FROM team_week_results
			WHERE team_id = ? AND year = ? AND week = ? AND postseason = ? AND sport = ?`,
			r.teamID, r.year, r.week, r.postseason, string(r.sp)).Scan(&stored).Error; err != nil {
			t.Fatalf("read repaired row (team %d, %d week %d postseason %d, %s): %v",
				r.teamID, r.year, r.week, r.postseason, r.sp, err)
		}
		if stored != r.finalRaw {
			t.Errorf("team %d %s %d week %d postseason %d: final_raw = %v, want %v",
				r.teamID, r.sp, r.year, r.week, r.postseason, stored, r.finalRaw)
		}
	}
}
