//go:build integration

package updater

import (
	"net/http/httptest"
	"testing"
	"time"

	"go.uber.org/zap"
	"gorm.io/gorm"

	"github.com/robby-barton/stats-go/internal/database"
	"github.com/robby-barton/stats-go/internal/espn"
	"github.com/robby-barton/stats-go/internal/integration"
)

// newPGConflictUpdater builds an updater for the given sport on the shared
// integration fixture database, with its client pointed at a closed local
// server so no test path can reach a live ESPN endpoint. The conflict guard
// paths under test (insertGameInfo, markGameRetry) never fetch; the guard is
// exercised as an actual INSERT ... ON CONFLICT ... WHERE upsert on
// PostgreSQL, not just via DryRun SQL review.
func newPGConflictUpdater(t *testing.T, db *gorm.DB, espnSport espn.Sport) *Updater {
	t.Helper()

	closed := httptest.NewServer(nil)
	closed.Close()
	client := &espn.Client{
		MaxAttempts:    1,
		InitialBackoff: time.Millisecond,
		RequestTimeout: time.Second,
		RateLimit:      0,
		Sport:          espnSport,
	}
	client.SetURLs(
		closed.URL+"/summary?event=%d",
		closed.URL+"/teams",
		closed.URL+"/scoreboard",
		closed.URL+"/scoreboard/conferences",
	)
	var sportClient espn.SportClient
	switch espnSport {
	case espn.CollegeFootball:
		sportClient = &espn.FootballClient{Client: client}
	case espn.CollegeBasketball:
		sportClient = &espn.BasketballClient{Client: client}
	case espn.CollegeWomensBasketball:
		sportClient = &espn.BasketballClient{Client: client}
	default:
		t.Fatalf("unsupported conflict-guard sport %q", espnSport)
	}
	u, err := NewUpdater(db, zap.NewNop().Sugar(), sportClient)
	if err != nil {
		t.Fatalf("NewUpdater: %v", err)
	}
	return u
}

// TestIntegration_GameConflictGuardOnPostgres runs the cross-sport collision
// bodies from the SQLite fixtures unchanged against a real PostgreSQL
// upsert. The games.game_id guard is a clause-level WHERE on the ON CONFLICT
// statement; on PostgreSQL the zero affected-row count is what proves the
// incumbent row (score, sport, retry) and its dependent stats stayed
// untouched, and the same-sport correction path must still upsert normally.
func TestIntegration_GameConflictGuardOnPostgres(t *testing.T) {
	// Each shared SQLite body seeds its own incumbent; like the in-memory
	// fixtures, each scenario gets a fresh database so assertions on row
	// counts and row contents stay exact.
	guardDB := func(scenario string) *gorm.DB {
		db := integration.NewFixture(t, scenario).Open(t)
		if err := database.MigrateSchema(db); err != nil {
			t.Fatalf("MigrateSchema: %v", err)
		}
		return db
	}

	// Cross-sport collisions: the same game_id from men's basketball must be
	// refused atomically against a stored football incumbent.
	assertCrossSportNormalRefusal(t,
		newPGConflictUpdater(t, guardDB("updater_guard_normal"), espn.CollegeBasketball))
	assertCrossSportRetryRefusal(t,
		newPGConflictUpdater(t, guardDB("updater_guard_retry"), espn.CollegeBasketball))

	// Same-sport correction: the football upsert updates the incumbent,
	// flags and clears retry, and lands corrected stats.
	runSameSportRetryCorrectionLifecycle(t,
		newPGConflictUpdater(t, guardDB("updater_guard_correction"), espn.CollegeFootball))
}
