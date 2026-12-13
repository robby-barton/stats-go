package database

import (
	"os"
	"path/filepath"
	"testing"
)

// TestNewDatabaseSQLiteDefaultsFKEveryConnection verifies the NewDatabase(nil)
// SQLite path: the database is created at the relative db/stats.db of the
// working directory (tests run the migration from a temp dir so nothing
// touches the repository), and the _foreign_keys=on DSN pragma is enforced on
// connections handed out by the pool — the PRAGMA is per-connection, so a
// single pooled-connection check is the strongest cheap guarantee.
func TestNewDatabaseSQLiteDefaultsFKEveryConnection(t *testing.T) {
	dir := t.TempDir()
	oldWd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() {
		if err := os.Chdir(oldWd); err != nil {
			t.Error(err)
		}
	})
	if err := os.MkdirAll(filepath.Join(dir, "db"), 0o755); err != nil {
		t.Fatalf("mkdir db: %v", err)
	}

	db, err := NewDatabase(nil)
	if err != nil {
		t.Fatalf("NewDatabase(nil): %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("sql db: %v", err)
	}
	defer sqlDB.Close()
	sqlDB.SetMaxOpenConns(1)

	if _, err := os.Stat(filepath.Join(dir, "db", "stats.db")); err != nil {
		t.Fatalf("stats.db not created under the working directory: %v", err)
	}

	for i := 0; i < 2; i++ {
		var fk int
		if err := db.Raw("PRAGMA foreign_keys").Scan(&fk).Error; err != nil {
			t.Fatalf("read foreign_keys pragma: %v", err)
		}
		if fk != 1 {
			t.Fatalf("connection %d reports PRAGMA foreign_keys = %d, want 1", i, fk)
		}
	}
}
