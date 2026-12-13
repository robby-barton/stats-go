//go:build integration

package ncaafreplay

import (
	"context"
	"os"
	"testing"

	"github.com/robby-barton/stats-go/internal/database"
	"github.com/robby-barton/stats-go/internal/integration"
)

// Optional disposable-PostgreSQL coverage: exercises the verified read-only
// transaction and the full capture/verify cycle against a real server. It
// never runs in default CI — it fails rather than skips unless the
// STATS_TEST_PG_* contract (see internal/integration) is set, and the
// helper provisions a unique fixture database on the disposable loopback
// server (never production). `make test-integration` bootstraps it.
func TestReadOnlyReplayAgainstDisposablePostgreSQL(t *testing.T) {
	fixture := integration.NewFixture(t, "ncaafreplay_replay")
	db := fixture.Open(t)
	params := &fixture.Params
	models := []any{&database.Game{}, &database.TeamSeason{}, &database.TeamName{}}
	for _, model := range models {
		if db.Migrator().HasTable(model) {
			t.Fatal("integration test requires a fresh database; fixture tables already exist")
		}
	}
	if err := db.AutoMigrate(models...); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	seed, err := os.ReadFile("testdata/seed.sql")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(string(seed)).Error; err != nil {
		t.Fatalf("seed documented fixture: %v", err)
	}
	var gamesBefore, seasonsBefore, namesBefore int64
	counts := map[string]*int64{"games": &gamesBefore, "team_seasons": &seasonsBefore, "team_names": &namesBefore}
	for table, target := range counts {
		if err := db.Raw("SELECT count(*) FROM " + table).Scan(target).Error; err != nil {
			t.Fatal(err)
		}
	}

	manifest, err := LoadManifest("testdata/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	report, err := Run(context.Background(), params, manifest, testLimits())
	if err != nil {
		t.Fatalf("run failed: %v", err)
	}
	if report.Status != StatusPassed {
		t.Fatalf("parity %s: %+v", report.Status, report.Failures)
	}
	if !report.Transaction.ReadOnly || report.Transaction.Isolation != "repeatable read" ||
		!report.Transaction.Rollback {
		t.Fatalf("transaction proof incomplete: %+v", report.Transaction)
	}

	// Nothing may have been written by the read-only transaction.
	for table, before := range counts {
		var after int64
		if err := db.Raw("SELECT count(*) FROM " + table).Scan(&after).Error; err != nil {
			t.Fatal(err)
		}
		if after != *before {
			t.Fatalf("read-only transaction wrote rows in %s: %d -> %d", table, *before, after)
		}
	}
}
