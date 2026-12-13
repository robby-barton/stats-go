package updater

import (
	"database/sql"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
	"gorm.io/gorm/schema"

	"github.com/robby-barton/stats-go/internal/database"
	"github.com/robby-barton/stats-go/internal/espn"
	"github.com/robby-barton/stats-go/internal/game"
)

// ---------------------------------------------------------------------------
// team_game_stats drive-column upsert semantics (issue #120)
//
// team_game_stats carries two drive columns with different contracts:
//
//   - drives, the retired Python-era heuristic count. Current parses always
//     leave it zero, so an unguarded upsert would silently erase the stored
//     pre-2022 positives on any reimport; it is therefore never rewritten.
//   - offensive_drives_v1, the nullable v1 validated offensive-drive count.
//     NULL means unknown: an unknown incoming count must preserve the
//     incumbent known value (a later fetch without a usable chart must not
//     clobber an earlier verified one), while a known incoming value is a
//     valid correction and overwrites.
//
// Ordinary stat columns keep updating on every upsert. The whole read-
// modify-write is one INSERT ... ON CONFLICT statement, so it is atomic on
// both PostgreSQL and SQLite; these SQLite fixtures pin the semantics and
// TestIntegration_DriveUpsertGuardOnPostgres repeats them on real PostgreSQL.
// ---------------------------------------------------------------------------

// driveUpsertGameID is the game used by every drive-upsert scenario.
const driveUpsertGameID int64 = 401500

func newDriveUpsertUpdater(t *testing.T) *Updater {
	t.Helper()
	db := setupTestDB(t)
	u, err := NewUpdater(db, zap.NewNop().Sugar(), espn.NewClientForSport(espn.CollegeFootball))
	if err != nil {
		t.Fatalf("NewUpdater: %v", err)
	}
	return u
}

// driveUpsertInfo builds the parsed header for the fixture game.
func driveUpsertInfo(homeScore, awayScore int64) game.Info {
	return game.Info{
		GameID:    driveUpsertGameID,
		StartTime: time.Date(2023, 9, 2, 23, 0, 0, 0, time.UTC),
		Season:    2023,
		Week:      1,
		HomeID:    1,
		HomeScore: homeScore,
		AwayID:    2,
		AwayScore: awayScore,
	}
}

// driveParsedTeamStats builds the two parsed team rows.
func driveParsedTeamStats(homeOffensive *int64, awayOffensive *int64, firstDowns int64) []game.TeamGameStats {
	return []game.TeamGameStats{
		{GameID: driveUpsertGameID, TeamID: 1, Score: 28, FirstDowns: firstDowns, OffensiveDrivesV1: homeOffensive},
		{GameID: driveUpsertGameID, TeamID: 2, Score: 14, FirstDowns: firstDowns + 1, OffensiveDrivesV1: awayOffensive},
	}
}

// seedIncumbentDriveStats stores the game and a team_game_stats row with a
// legacy heuristic count and a known v1 offensive count.
func seedIncumbentDriveStats(t *testing.T, u *Updater, incumbentLegacyDrives, incumbentOffensive int64) {
	t.Helper()
	incumbent := gameInfoToDB(driveUpsertInfo(28, 14), u.sportDB())
	if err := u.db.Create(&incumbent).Error; err != nil {
		t.Fatalf("seed incumbent game: %v", err)
	}
	row := database.TeamGameStats{
		GameID: driveUpsertGameID, TeamID: 1, Score: 28,
		Drives: incumbentLegacyDrives, FirstDowns: 9, PassYards: 250,
		OffensiveDrivesV1: &incumbentOffensive,
	}
	if err := u.db.Create(&row).Error; err != nil {
		t.Fatalf("seed incumbent team stats: %v", err)
	}
}

// readDriveColumns returns (legacy drives, offensive_drives_v1 or NULL).
func readDriveColumns(t *testing.T, u *Updater, teamID int64) (int64, sql.NullInt64) {
	t.Helper()
	var legacy int64
	var offensive sql.NullInt64
	if err := u.db.Raw(
		"SELECT drives, offensive_drives_v1 FROM team_game_stats WHERE game_id = ? AND team_id = ?",
		driveUpsertGameID, teamID,
	).Row().Scan(&legacy, &offensive); err != nil {
		t.Fatalf("read drive columns: %v", err)
	}
	return legacy, offensive
}

func int64Ptr(v int64) *int64 { return &v }

// setupLegacySchemaDB opens an in-memory SQLite database carrying only the
// pre-v1 games/team_game_stats tables (no offensive_drives_v1 column), as a
// production database would look before the additive migration.
func setupLegacySchemaDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("failed to open sqlite: %v", err)
	}
	legacy := []string{
		`CREATE TABLE games (
			game_id integer PRIMARY KEY,
			neutral boolean DEFAULT false,
			conf_game boolean DEFAULT false,
			sport text DEFAULT 'ncaaf',
			season integer DEFAULT 0,
			week integer DEFAULT 0,
			postseason integer DEFAULT 0,
			home_id integer NOT NULL,
			away_id integer NOT NULL,
			retry integer DEFAULT 0,
			start_time timestamp with time zone,
			home_score integer DEFAULT 0,
			away_score integer DEFAULT 0
		)`,
		`CREATE TABLE team_game_stats (
			game_id integer NOT NULL,
			team_id integer NOT NULL,
			score integer DEFAULT 0,
			drives integer DEFAULT 0,
			pass_yards integer DEFAULT 0,
			completions integer DEFAULT 0,
			completion_attempts integer DEFAULT 0,
			rush_yards integer DEFAULT 0,
			rush_attempts integer DEFAULT 0,
			first_downs integer DEFAULT 0,
			third_downs integer DEFAULT 0,
			third_downs_conv integer DEFAULT 0,
			fourth_downs integer DEFAULT 0,
			fourth_downs_conv integer DEFAULT 0,
			fumbles integer DEFAULT 0,
			interceptions integer DEFAULT 0,
			possession integer DEFAULT 0,
			penalties integer DEFAULT 0,
			penalty_yards integer DEFAULT 0,
			PRIMARY KEY (game_id, team_id)
		)`,
	}
	for _, ddl := range legacy {
		if err := db.Exec(ddl).Error; err != nil {
			t.Fatalf("create legacy schema: %v", err)
		}
	}
	return db
}

// TestDriveUpsert_FreshInsertWithoutChartStoresNULL verifies that a game
// ingested with no usable drive chart stores NULL (unknown), never zero, and
// that ordinary stats still land.
func TestDriveUpsert_FreshInsertWithoutChartStoresNULL(t *testing.T) {
	u := newDriveUpsertUpdater(t)

	parsed := &game.ParsedGameInfo{
		Info:      driveUpsertInfo(28, 14),
		TeamStats: driveParsedTeamStats(nil, int64Ptr(7), 15),
	}
	if err := u.insertGameInfo(parsed); err != nil {
		t.Fatalf("insertGameInfo: %v", err)
	}

	legacy, offensive := readDriveColumns(t, u, 1)
	if legacy != 0 {
		t.Errorf("legacy drives = %d, want 0 (parse leaves the retired column empty)", legacy)
	}
	if offensive.Valid {
		t.Errorf("offensive_drives_v1 = %d, want NULL (missing chart)", offensive.Int64)
	}
	_, awayOffensive := readDriveColumns(t, u, 2)
	if !awayOffensive.Valid || awayOffensive.Int64 != 7 {
		t.Errorf("away offensive_drives_v1 = %v, want 7", awayOffensive)
	}

	var firstDowns int64
	if err := u.db.Raw(
		"SELECT first_downs FROM team_game_stats WHERE game_id = ? AND team_id = ?",
		driveUpsertGameID, 1,
	).Row().Scan(&firstDowns); err != nil {
		t.Fatalf("read first_downs: %v", err)
	}
	if firstDowns != 15 {
		t.Errorf("first_downs = %d, want 15 (ordinary stats still upsert)", firstDowns)
	}
}

// TestDriveUpsert_KnownToUnknownPreservesIncumbent verifies the atomic
// preserve: an incoming parse with an unknown (nil) v1 count must leave the
// incumbent known value in place — it must not become NULL or zero.
func TestDriveUpsert_KnownToUnknownPreservesIncumbent(t *testing.T) {
	u := newDriveUpsertUpdater(t)
	seedIncumbentDriveStats(t, u, 11, 9)

	parsed := &game.ParsedGameInfo{
		Info:      driveUpsertInfo(28, 14),
		TeamStats: driveParsedTeamStats(nil, int64Ptr(7), 18),
	}
	if err := u.insertGameInfo(parsed); err != nil {
		t.Fatalf("insertGameInfo: %v", err)
	}

	legacy, offensive := readDriveColumns(t, u, 1)
	if legacy != 11 {
		t.Errorf("legacy drives = %d, want 11 (never rewritten by upsert)", legacy)
	}
	if !offensive.Valid || offensive.Int64 != 9 {
		t.Errorf("offensive_drives_v1 = %v, want 9 (unknown incoming preserves incumbent)", offensive)
	}

	var firstDowns, passYards int64
	if err := u.db.Raw(
		"SELECT first_downs, pass_yards FROM team_game_stats WHERE game_id = ? AND team_id = ?",
		driveUpsertGameID, 1,
	).Row().Scan(&firstDowns, &passYards); err != nil {
		t.Fatalf("read ordinary stats: %v", err)
	}
	if firstDowns != 18 || passYards != 0 {
		t.Errorf("ordinary stats = firstDowns %d passYards %d, want 18/0 (columns still update)",
			firstDowns, passYards)
	}
}

// TestDriveUpsert_KnownValidCorrectionUpdates verifies that a known incoming
// v1 count is a valid correction and overwrites the incumbent.
func TestDriveUpsert_KnownValidCorrectionUpdates(t *testing.T) {
	u := newDriveUpsertUpdater(t)
	seedIncumbentDriveStats(t, u, 11, 9)

	parsed := &game.ParsedGameInfo{
		Info:      driveUpsertInfo(28, 14),
		TeamStats: driveParsedTeamStats(int64Ptr(10), nil, 15),
	}
	if err := u.insertGameInfo(parsed); err != nil {
		t.Fatalf("insertGameInfo: %v", err)
	}

	legacy, offensive := readDriveColumns(t, u, 1)
	if legacy != 11 {
		t.Errorf("legacy drives = %d, want 11 (still never rewritten)", legacy)
	}
	if !offensive.Valid || offensive.Int64 != 10 {
		t.Errorf("offensive_drives_v1 = %v, want 10 (verified correction overwrites)", offensive)
	}
}

// TestDriveUpsert_LegacyDrivesSurviveScoreCorrection runs the full game path
// a reimport follows (score change triggers reingest) and verifies the
// legacy heuristic count survives while everything else updates.
func TestDriveUpsert_LegacyDrivesSurviveScoreCorrection(t *testing.T) {
	u := newDriveUpsertUpdater(t)
	seedIncumbentDriveStats(t, u, 11, 9)

	corrected := &game.ParsedGameInfo{
		Info:      driveUpsertInfo(30, 17), // score correction reimports the game
		TeamStats: driveParsedTeamStats(nil, nil, 15),
	}
	if err := u.insertGameInfo(corrected); err != nil {
		t.Fatalf("insertGameInfo: %v", err)
	}

	var homeScore, awayScore int64
	if err := u.db.Raw("SELECT home_score, away_score FROM games WHERE game_id = ?",
		driveUpsertGameID).Row().Scan(&homeScore, &awayScore); err != nil {
		t.Fatalf("read game: %v", err)
	}
	if homeScore != 30 || awayScore != 17 {
		t.Errorf("score = %d/%d, want 30/17 (score correction applied)", homeScore, awayScore)
	}

	legacy, offensive := readDriveColumns(t, u, 1)
	if legacy != 11 {
		t.Errorf("legacy drives = %d, want 11 (survives reimport)", legacy)
	}
	if !offensive.Valid || offensive.Int64 != 9 {
		t.Errorf("offensive_drives_v1 = %v, want 9 (unknown incoming preserves incumbent)", offensive)
	}
}

// TestDriveUpsert_ConflictSetCoversAllModelColumns pins the conflict-set
// builder against the model: every non-primary-key column must appear exactly
// once, the legacy drives column must be absent (never rewritten), and
// offensive_drives_v1 must use the COALESCE preserve expression.
func TestDriveUpsert_ConflictSetCoversAllModelColumns(t *testing.T) {
	u := newDriveUpsertUpdater(t)

	set, err := teamStatsConflictSet(u.db)
	if err != nil {
		t.Fatalf("teamStatsConflictSet: %v", err)
	}

	sch, err := schema.Parse(&database.TeamGameStats{}, &sync.Map{}, u.db.NamingStrategy)
	if err != nil {
		t.Fatalf("parse model schema: %v", err)
	}

	seen := map[string]bool{}
	for _, assignment := range set {
		name := assignment.Column.Name
		if seen[name] {
			t.Errorf("column %s assigned twice in conflict set", name)
		}
		seen[name] = true
		switch name {
		case legacyDrivesColumn:
			t.Error("legacy drives column must never be in the conflict set")
		case "offensive_drives_v1":
			expr, ok := assignment.Value.(clause.Expr)
			const preserveCount = "COALESCE(EXCLUDED.offensive_drives_v1, team_game_stats.offensive_drives_v1)"
			if !ok || !strings.Contains(expr.SQL, preserveCount) {
				t.Errorf("offensive_drives_v1 assignment = %T %q, want COALESCE of incoming and existing count",
					assignment.Value, expr.SQL)
			}
		}
	}
	for _, field := range sch.Fields {
		if field.PrimaryKey || field.DBName == legacyDrivesColumn {
			continue // drives is deliberately never in the conflict set
		}
		if !seen[field.DBName] {
			t.Errorf("model column %s missing from conflict set (would not update on conflict)", field.DBName)
		}
	}
}

// TestAdditiveSchema_DriveColumnOnPopulatedLegacyData rehearses the migration
// on a database populated with the pre-v1 schema: the table exists without
// offensive_drives_v1, carries rows, and the additive AutoMigrate adds the
// column as NULL without touching the incumbent values — after which the
// guarded upsert semantics still apply.
func TestAdditiveSchema_DriveColumnOnPopulatedLegacyData(t *testing.T) {
	db := setupLegacySchemaDB(t)

	seeded := map[string]any{
		"game_id": driveUpsertGameID, "team_id": int64(1), "score": int64(28),
		legacyDrivesColumn: int64(11), "first_downs": int64(9),
	}
	if err := db.Table("team_game_stats").Create(&seeded).Error; err != nil {
		t.Fatalf("seed legacy row: %v", err)
	}

	// The production additive migration path.
	if err := database.MigrateSchema(db); err != nil {
		t.Fatalf("MigrateSchema on populated legacy data: %v", err)
	}

	var legacy int64
	var offensive sql.NullInt64
	if err := db.Raw(
		"SELECT drives, offensive_drives_v1 FROM team_game_stats WHERE game_id = ? AND team_id = ?",
		driveUpsertGameID, 1,
	).Row().Scan(&legacy, &offensive); err != nil {
		t.Fatalf("read migrated row: %v", err)
	}
	if legacy != 11 {
		t.Errorf("legacy drives = %d, want 11 (migration must not touch data)", legacy)
	}
	if offensive.Valid {
		t.Errorf("offensive_drives_v1 = %d, want NULL after additive migration", offensive.Int64)
	}

	u, err := NewUpdater(db, zap.NewNop().Sugar(), espn.NewClientForSport(espn.CollegeFootball))
	if err != nil {
		t.Fatalf("NewUpdater: %v", err)
	}
	parsed := &game.ParsedGameInfo{
		Info:      driveUpsertInfo(28, 14),
		TeamStats: driveParsedTeamStats(nil, nil, 15),
	}
	if err := u.insertGameInfo(parsed); err != nil {
		t.Fatalf("insertGameInfo on migrated legacy data: %v", err)
	}
	legacy, offensive = readDriveColumns(t, u, 1)
	if legacy != 11 {
		t.Errorf("legacy drives = %d, want 11 after upsert", legacy)
	}
	if offensive.Valid {
		t.Errorf("offensive_drives_v1 = %d, want NULL (unknown incoming must not invent a value)", offensive.Int64)
	}
}
