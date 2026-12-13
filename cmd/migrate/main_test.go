package main

import (
	"testing"

	"go.uber.org/zap"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/robby-barton/stats-go/internal/database"
	"github.com/robby-barton/stats-go/internal/sport"
)

// ---------------------------------------------------------------------------
// Copy-helper tests on SQLite
//
// The migration copies every model row from PostgreSQL to SQLite with an
// OnConflict{UpdateAll: true} upsert. These tests exercise the helper against
// two SQLite databases (the same GORM surface), covering the initial copy,
// same-key overwrite, cross-sport preservation, the empty case, and read and
// write failures.
// ---------------------------------------------------------------------------

func migrateTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("opening sqlite: %v", err)
	}
	if err := db.AutoMigrate(&database.TeamName{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

func sourceRows() []database.TeamName {
	return []database.TeamName{
		{TeamID: 1, Name: "Alpha", Sport: sport.Football, IsActive: true, DisplayName: "Alpha"},
		{TeamID: 2, Name: "Beta", Sport: sport.Football, IsActive: true, DisplayName: "Beta"},
		{TeamID: 3, Name: "Gamma MBB", Sport: sport.Basketball, IsActive: true, DisplayName: "Gamma"},
	}
}

func countTeams(t *testing.T, db *gorm.DB, query string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := db.Model(&database.TeamName{}).Where(query, args...).Count(&n).Error; err != nil {
		t.Fatalf("count: %v", err)
	}
	return n
}

func TestMigrate_InitialCopy(t *testing.T) {
	source, dest := migrateTestDB(t), migrateTestDB(t)
	rows := sourceRows()
	if err := source.Create(&rows).Error; err != nil {
		t.Fatalf("seed source: %v", err)
	}

	if err := migrate(source, dest, []database.TeamName{}, zap.NewNop().Sugar()); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	if got := countTeams(t, dest, "sport = ?", sport.Football); got != 2 {
		t.Errorf("copied %d football rows, want 2", got)
	}
	if got := countTeams(t, dest, "sport = ?", sport.Basketball); got != 1 {
		t.Errorf("copied %d basketball rows, want 1", got)
	}
}

func TestMigrate_SameKeyOverwrite(t *testing.T) {
	source, dest := migrateTestDB(t), migrateTestDB(t)
	rows := sourceRows()
	if err := source.Create(&rows).Error; err != nil {
		t.Fatalf("seed source: %v", err)
	}
	// A stale incumbent shares the composite key (team_id, sport) with the
	// source row: UpdateAll must overwrite every column, not duplicate it.
	stale := database.TeamName{TeamID: 1, Name: "Stale", Sport: sport.Football, DisplayName: "Old"}
	if err := dest.Create(&stale).Error; err != nil {
		t.Fatalf("seed dest: %v", err)
	}

	if err := migrate(source, dest, []database.TeamName{}, zap.NewNop().Sugar()); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	if got := countTeams(t, dest, "team_id = ? and sport = ?", 1, sport.Football); got != 1 {
		t.Errorf("team 1 rows = %d, want exactly 1 (upsert, not duplicate)", got)
	}
	var got database.TeamName
	if err := dest.Where("team_id = ? and sport = ?", 1, sport.Football).First(&got).Error; err != nil {
		t.Fatalf("load team 1: %v", err)
	}
	if got.Name != "Alpha" || got.DisplayName != "Alpha" {
		t.Errorf("team 1 = %+v, want the source row overwriting the stale incumbent", got)
	}
}

func TestMigrate_PreservesOtherSports(t *testing.T) {
	source, dest := migrateTestDB(t), migrateTestDB(t)
	rows := sourceRows()
	if err := source.Create(&rows).Error; err != nil {
		t.Fatalf("seed source: %v", err)
	}
	// The destination holds a women's row the (football/men's-only) source
	// payload does not contain; a copy must never delete it.
	womens := database.TeamName{TeamID: 9, Name: "Womens", Sport: sport.WomensBasketball}
	if err := dest.Create(&womens).Error; err != nil {
		t.Fatalf("seed dest: %v", err)
	}

	if err := migrate(source, dest, []database.TeamName{}, zap.NewNop().Sugar()); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	if got := countTeams(t, dest, "sport = ?", sport.WomensBasketball); got != 1 {
		t.Errorf("women's rows = %d, want 1 preserved", got)
	}
	if got := countTeams(t, dest, ""); got != 4 {
		t.Errorf("total rows = %d, want 3 copied + 1 preserved", got)
	}
}

func TestMigrate_EmptySource(t *testing.T) {
	source, dest := migrateTestDB(t), migrateTestDB(t)

	if err := migrate(source, dest, []database.TeamName{}, zap.NewNop().Sugar()); err != nil {
		t.Fatalf("migrate of an empty source: %v", err)
	}
	if got := countTeams(t, dest, ""); got != 0 {
		t.Errorf("rows copied from an empty source = %d, want 0", got)
	}
}

func TestMigrate_ReadError(t *testing.T) {
	source, dest := migrateTestDB(t), migrateTestDB(t)
	// Drop the source table so the Find fails.
	if err := source.Migrator().DropTable("team_names"); err != nil {
		t.Fatalf("drop source table: %v", err)
	}

	if err := migrate(source, dest, []database.TeamName{}, zap.NewNop().Sugar()); err == nil {
		t.Error("migrate from a missing source table: err = nil, want a read error")
	}
}

func TestMigrate_WriteError(t *testing.T) {
	source, dest := migrateTestDB(t), migrateTestDB(t)
	rows := sourceRows()
	if err := source.Create(&rows).Error; err != nil {
		t.Fatalf("seed source: %v", err)
	}
	// Drop the destination table so the batched create fails.
	if err := dest.Migrator().DropTable("team_names"); err != nil {
		t.Fatalf("drop dest table: %v", err)
	}

	if err := migrate(source, dest, []database.TeamName{}, zap.NewNop().Sugar()); err == nil {
		t.Error("migrate into a missing destination table: err = nil, want a write error")
	}
}
