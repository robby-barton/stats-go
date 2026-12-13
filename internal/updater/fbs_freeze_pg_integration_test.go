//go:build integration

package updater

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
	"gorm.io/gorm"

	"github.com/robby-barton/stats-go/internal/database"
	"github.com/robby-barton/stats-go/internal/espn"
	"github.com/robby-barton/stats-go/internal/integration"
	"github.com/robby-barton/stats-go/internal/updater/fbsprior"
)

// openUpdaterIntegrationDB provisions a unique fixture database per test via
// the shared integration helper (see internal/integration for the explicit
// test-only contract). Missing, unsafe, unreachable, or uninitialized
// configuration fails the test rather than skipping it.
func openUpdaterIntegrationDB(t *testing.T) *gorm.DB {
	t.Helper()
	return integration.NewFixture(t, "updater").Open(t)
}

// TestIntegration_FreezeOnPostgres exercises the freeze transaction's
// PostgreSQL lock path (bounded lock waits, table locks before the
// snapshot, conflict-do-nothing immutability, and the game guard) on an
// explicitly provisioned disposable local instance. It fails — rather than
// skipping — unless the STATS_TEST_PG_* contract in internal/integration is
// set; `make test-integration` bootstraps it via a disposable container:
//
//	make test-integration
func TestIntegration_FreezeOnPostgres(t *testing.T) {
	db := openUpdaterIntegrationDB(t)

	// Schema initialization must be idempotent (the migrate-schema
	// contract): apply twice, including on an already-populated schema
	// after the first freeze below.
	if err := database.MigrateSchema(db); err != nil {
		t.Fatalf("first MigrateSchema: %v", err)
	}

	// The freeze path performs no ESPN calls; point the client at a closed
	// local test server so any accidental fetch fails locally instead of
	// reaching a real endpoint.
	closed := httptest.NewServer(nil)
	closed.Close()
	client := &espn.FootballClient{Client: &espn.Client{
		MaxAttempts:    1,
		InitialBackoff: time.Millisecond,
		RequestTimeout: time.Second,
		RateLimit:      0,
		Sport:          espn.CollegeFootball,
	}}
	client.SetURLs(
		closed.URL+"/summary?event=%d",
		closed.URL+"/teams",
		closed.URL+"/scoreboard",
		closed.URL+"/scoreboard/conferences",
	)
	u, err := NewUpdater(db, zap.NewNop().Sugar(), client)
	if err != nil {
		t.Fatalf("NewUpdater: %v", err)
	}

	seedTeamsAndSeasons(t, u.db)
	seedDonorSeasons(t, u.db)
	seedDonorGames(t, u.db)
	stubNow(t, freezeClock())

	// Freeze: the transaction takes the table locks before any read.
	if err := u.RunFBSPriorFreezeTask(context.Background(), freezeClock()); err != nil {
		t.Fatalf("freeze on postgres: %v", err)
	}
	row := storedPriorRow(t, u.db, 2023)
	stored, err := fbsprior.Parse([]byte(row.Artifact))
	if err != nil {
		t.Fatalf("stored artifact: %v", err)
	}

	// Repeat: the stored row must be immutable.
	later := time.Date(2023, 8, 16, 15, 0, 0, 0, time.UTC)
	stubNow(t, later)
	if err := u.RunFBSPriorFreezeTask(context.Background(), later); err != nil {
		t.Fatalf("repeat freeze on postgres: %v", err)
	}
	if again := storedPriorRow(t, u.db, 2023); again.Artifact != row.Artifact {
		t.Error("repeat attempt replaced the stored row")
	}

	// Schema re-initialization after the table has rows.
	if err := database.MigrateSchema(db); err != nil {
		t.Fatalf("second MigrateSchema: %v", err)
	}

	// Hold a concurrent target-season game write open. The freezer must
	// take its snapshot only after the writer commits and refuse the prior.
	if err := u.db.Where("season = 2023").Delete(&database.FBSSeasonPrior{}).Error; err != nil {
		t.Fatalf("clear stored prior fixture: %v", err)
	}
	writer := u.db.WithContext(t.Context()).Begin()
	if writer.Error != nil {
		t.Fatal(writer.Error)
	}
	defer func() { _ = writer.Rollback().Error }()
	if err := writer.Create(&database.Game{
		GameID: 401501, Season: 2023, Week: 1, HomeID: 1, AwayID: 2,
		HomeScore: 28, AwayScore: 14, Sport: "ncaaf",
		StartTime: time.Date(2023, 9, 2, 23, 0, 0, 0, time.UTC),
	}).Error; err != nil {
		t.Fatalf("seed game: %v", err)
	}
	stubNow(t, freezeClock())
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	result := make(chan error, 1)
	finished := make(chan struct{})
	defer func() { cancel(); <-finished }()
	go func() {
		defer close(finished)
		result <- u.freezeFBSPrior(u.db.WithContext(ctx), 2023, freezeClock())
	}()

	for {
		var waiting bool
		if err := u.db.WithContext(ctx).Raw(`SELECT EXISTS (
			SELECT 1 FROM pg_locks WHERE relation = 'games'::regclass
			AND mode = 'ShareRowExclusiveLock' AND NOT granted
		)`).Scan(&waiting).Error; err != nil {
			t.Fatalf("waiting for freeze to request the games lock: %v", err)
		}
		if waiting {
			break
		}
		select {
		case err := <-result:
			t.Fatalf("freeze did not wait for the game writer: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	if err := writer.Commit().Error; err != nil {
		t.Fatalf("commit game writer: %v", err)
	}
	if err := <-result; err == nil || !strings.Contains(err.Error(), "already persisted") {
		t.Fatalf("freeze did not observe the committed target-season game: %v", err)
	}

	// The inline path works after the season starts and without prior
	// storage. Its input fingerprint must still match the preseason freeze.
	if err := db.Migrator().DropTable(&database.FBSSeasonPrior{}); err != nil {
		t.Fatalf("drop prior table in fixture: %v", err)
	}
	inMemory, err := u.reconstructPrior(2023)
	if err != nil {
		t.Fatalf("reconstruct on postgres: %v", err)
	}
	if inMemory.InputSHA256 != stored.InputSHA256 {
		t.Fatal("the target-season game changed the rebuild's donor inputs")
	}
	if !inMemory.CapturedAt.IsZero() || inMemory.SHA256 != "" {
		t.Fatal("reconstructed prior unexpectedly has frozen capture metadata")
	}
}

// TestIntegration_RebuildPublicationOnPostgres exercises the explicit
// rebuild's publication on PostgreSQL: the advisory-lock serialization
// against the opted-in scheduled read/calc/write, the authoritative
// replacement of the frozen row by the freshly computed rebuilt artifact,
// and the whole-publication rollback when the prior store is unavailable.
func TestIntegration_RebuildPublicationOnPostgres(t *testing.T) {
	db := openUpdaterIntegrationDB(t)
	if err := database.MigrateSchema(db); err != nil {
		t.Fatalf("MigrateSchema: %v", err)
	}

	closed := httptest.NewServer(nil)
	closed.Close()
	client := &espn.FootballClient{Client: &espn.Client{
		MaxAttempts:    1,
		InitialBackoff: time.Millisecond,
		RequestTimeout: time.Second,
		RateLimit:      0,
		Sport:          espn.CollegeFootball,
	}}
	client.SetURLs(
		closed.URL+"/summary?event=%d",
		closed.URL+"/teams",
		closed.URL+"/scoreboard",
		closed.URL+"/scoreboard/conferences",
	)
	u, err := NewUpdater(db, zap.NewNop().Sugar(), client)
	if err != nil {
		t.Fatalf("NewUpdater: %v", err)
	}

	seedTeamsAndSeasons(t, u.db)
	seedDonorSeasons(t, u.db)
	seedDonorGames(t, u.db)
	stubNow(t, freezeClock())
	if err := u.RunFBSPriorFreezeTask(context.Background(), freezeClock()); err != nil {
		t.Fatalf("freeze on postgres: %v", err)
	}
	frozen := storedPriorRow(t, u.db, 2023)

	seedGames(t, u.db)
	esUniqueStartTimes(t, u.db)
	stubNow(t, esObservedClock())
	if err := u.UpdateRecentRankings(); err != nil {
		t.Fatalf("UpdateRecentRankings: %v", err)
	}
	baseline := storedRows(t, u.db)

	// A concurrent transaction holding the publication advisory lock must
	// delay the rebuild's write phase; once it commits, the rebuild
	// publishes.
	holder := u.db.WithContext(t.Context()).Begin()
	if holder.Error != nil {
		t.Fatal(holder.Error)
	}
	defer func() { _ = holder.Rollback().Error }()
	if err := holder.Exec("SELECT pg_advisory_xact_lock(?)",
		fbsPriorPublicationLockKey).Error; err != nil {
		t.Fatalf("hold publication lock: %v", err)
	}
	rebuildCtx, cancelRebuild := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancelRebuild()
	worker, err := NewUpdater(db.WithContext(rebuildCtx), zap.NewNop().Sugar(), client)
	if err != nil {
		t.Fatalf("create rebuild updater: %v", err)
	}
	result := make(chan error, 1)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		result <- worker.UpdateAllRankingsWithPrior()
	}()
	defer func() {
		// On failure, stop the worker and release the holder before joining
		// it, so no work is left running when fixture cleanup drops the DB.
		cancelRebuild()
		_ = holder.Rollback().Error
		<-finished
	}()
	// Bounded observation of the blocked advisory waiter in pg_locks — not
	// a fixed delay: the rebuild must be observable waiting on the
	// publication lock before the holder releases it.
	waitCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for {
		var blocked bool
		if err := u.db.WithContext(waitCtx).Raw(`SELECT EXISTS (
			SELECT 1 FROM pg_locks
			WHERE locktype = 'advisory' AND classid = 0 AND objid = ? AND objsubid = 1
			AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
			AND NOT granted
		)`, fbsPriorPublicationLockKey).Scan(&blocked).Error; err != nil {
			t.Fatalf("observing the publication lock waiter: %v", err)
		}
		if blocked {
			break
		}
		select {
		case err := <-result:
			t.Fatalf("rebuild published while the publication lock was held: %v", err)
		case <-waitCtx.Done():
			t.Fatal("rebuild never requested the publication lock")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if err := holder.Commit().Error; err != nil {
		t.Fatalf("release publication lock: %v", err)
	}
	if err := <-result; err != nil {
		t.Fatalf("rebuild publication after the lock release: %v", err)
	}

	// The frozen row was replaced by the freshly computed rebuilt artifact.
	published := storedPriorRow(t, u.db, 2023)
	if published.Artifact == frozen.Artifact {
		t.Error("the rebuild did not replace the frozen row")
	}
	rebuilt, err := fbsprior.Parse([]byte(published.Artifact))
	if err != nil {
		t.Fatalf("published artifact: %v", err)
	}
	if rebuilt.RebuiltAt.IsZero() || !rebuilt.CapturedAt.Equal(rebuilt.RebuiltAt) {
		t.Errorf("rebuilt artifact timestamps = rebuilt %s captured %s",
			rebuilt.RebuiltAt, rebuilt.CapturedAt)
	}

	// The opted-in scheduled run reads the published prior and blends.
	if err := u.db.Where("1 = 1").Delete(&database.TeamWeekResult{}).Error; err != nil {
		t.Fatalf("clear rows: %v", err)
	}
	if err := u.UpdateRecentRankingsWithPrior(); err != nil {
		t.Fatalf("UpdateRecentRankingsWithPrior: %v", err)
	}
	if esBlendedCount(baseline, storedRows(t, u.db), 2023) == 0 {
		t.Error("the scheduled run did not blend the published rebuilt prior")
	}

	// Without the prior store the whole publication aborts and the rebuilt
	// rankings roll back.
	if err := db.Migrator().DropTable(&database.FBSSeasonPrior{}); err != nil {
		t.Fatalf("drop fbs_season_priors: %v", err)
	}
	before := storedRows(t, u.db)
	if err := u.UpdateAllRankingsWithPrior(); err == nil {
		t.Fatal("rebuild succeeded without the prior store")
	}
	esAssertSameRows(t, before, storedRows(t, u.db), "store-unavailable rollback")

	// A scheduled run must still publish baseline: a failed prior SELECT
	// must not abort its outer PostgreSQL publication transaction.
	if err := u.UpdateRecentRankingsWithPrior(); err != nil {
		t.Fatalf("scheduled baseline without the prior table: %v", err)
	}
	esAssertSameRows(t, baseline, storedRows(t, u.db), "scheduled baseline without prior store")
}
