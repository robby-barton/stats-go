//go:build integration

package updater

import (
	"database/sql"
	"testing"

	"gorm.io/gorm"

	"github.com/robby-barton/stats-go/internal/database"
	"github.com/robby-barton/stats-go/internal/espn"
	"github.com/robby-barton/stats-go/internal/game"
	"github.com/robby-barton/stats-go/internal/integration"
)

// scenarioDB opens a fresh disposable PostgreSQL fixture database with the
// production schema and a football updater whose ESPN client points at a
// closed local server (the scenarios never fetch; insertGameInfo works on the
// parsed structs directly).
func driveScenarioDB(t *testing.T, scenario string) (*gorm.DB, *Updater) {
	t.Helper()
	db := integration.NewFixture(t, scenario).Open(t)
	if err := database.MigrateSchema(db); err != nil {
		t.Fatalf("MigrateSchema: %v", err)
	}
	return db, newPGConflictUpdater(t, db, espn.CollegeFootball)
}

// TestIntegration_DriveUpsertGuardOnPostgres repeats the drive-column upsert
// semantics from the SQLite fixtures against a real PostgreSQL INSERT ...
// ON CONFLICT statement — the atomicity the preserve-on-unknown guard relies
// on is a property of the single statement, not of test doubles. It also pins
// the migrated column type: offensive_drives_v1 must be a plain nullable
// integer (no default) on PostgreSQL, matching db/schema.sql and the SQLite
// `integer` column, both mapped to Go *int64.
func TestIntegration_DriveUpsertGuardOnPostgres(t *testing.T) {
	// Column contract: nullable integer, no default, on a fresh schema.
	db, u := driveScenarioDB(t, "updater_drive_schema")
	var dataType, isNullable, columnDefault sql.NullString
	if err := db.Raw(
		`SELECT data_type, is_nullable, column_default FROM information_schema.columns
		 WHERE table_name = 'team_game_stats' AND column_name = 'offensive_drives_v1'`,
	).Row().Scan(&dataType, &isNullable, &columnDefault); err != nil {
		t.Fatalf("read information_schema: %v", err)
	}
	if dataType.String != "integer" {
		t.Errorf("offensive_drives_v1 PostgreSQL type = %q, want integer (Go *int64)", dataType.String)
	}
	if isNullable.String != "YES" {
		t.Errorf("offensive_drives_v1 is_nullable = %q, want YES", isNullable.String)
	}
	if columnDefault.Valid {
		t.Errorf("offensive_drives_v1 column_default = %q, want none (NULL = unknown, never zero)", columnDefault.String)
	}

	// Rehearse the additive migration on the populated predecessor schema.
	seedIncumbentDriveStats(t, u, 11, 9)
	if err := db.Exec("ALTER TABLE team_game_stats DROP COLUMN offensive_drives_v1").Error; err != nil {
		t.Fatalf("simulate predecessor schema: %v", err)
	}
	if err := database.MigrateSchema(db); err != nil {
		t.Fatalf("migrate populated predecessor schema: %v", err)
	}
	if legacy, offensive := readDriveColumns(t, u, 1); legacy != 11 || offensive.Valid {
		t.Errorf("migrated row = legacy %d offensive %v, want 11/NULL", legacy, offensive)
	}

	// Scenario: fresh insert without a chart stores NULL, never zero.
	_, u = driveScenarioDB(t, "updater_drive_fresh")
	if err := u.insertGameInfo(&game.ParsedGameInfo{
		Info:      driveUpsertInfo(28, 14),
		TeamStats: driveParsedTeamStats(nil, int64Ptr(7), 15),
	}); err != nil {
		t.Fatalf("fresh insert: %v", err)
	}
	if legacy, offensive := readDriveColumns(t, u, 1); legacy != 0 || offensive.Valid {
		t.Errorf("fresh row = legacy %d offensive %v, want 0/NULL", legacy, offensive)
	}

	// Scenario: unknown incoming preserves the incumbent known count, and the
	// legacy heuristic count survives, atomically with the ordinary updates.
	_, u = driveScenarioDB(t, "updater_drive_preserve")
	seedIncumbentDriveStats(t, u, 11, 9)
	if err := u.insertGameInfo(&game.ParsedGameInfo{
		Info:      driveUpsertInfo(28, 14),
		TeamStats: driveParsedTeamStats(nil, int64Ptr(7), 18),
	}); err != nil {
		t.Fatalf("preserve upsert: %v", err)
	}
	legacy, offensive := readDriveColumns(t, u, 1)
	if legacy != 11 {
		t.Errorf("legacy drives = %d, want 11 (never rewritten by upsert)", legacy)
	}
	if !offensive.Valid || offensive.Int64 != 9 {
		t.Errorf("offensive_drives_v1 = %v, want 9 (unknown incoming preserves incumbent)", offensive)
	}

	// Scenario: a known incoming value is a valid correction and overwrites.
	_, u = driveScenarioDB(t, "updater_drive_correction")
	seedIncumbentDriveStats(t, u, 11, 9)
	if err := u.insertGameInfo(&game.ParsedGameInfo{
		Info:      driveUpsertInfo(28, 14),
		TeamStats: driveParsedTeamStats(int64Ptr(10), nil, 15),
	}); err != nil {
		t.Fatalf("correction upsert: %v", err)
	}
	if _, offensive := readDriveColumns(t, u, 1); !offensive.Valid || offensive.Int64 != 10 {
		t.Errorf("offensive_drives_v1 = %v, want 10 (verified correction overwrites)", offensive)
	}
}
