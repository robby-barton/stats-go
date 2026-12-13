//go:build integration

// Package integration is the shared helper behind the integration-tagged
// PostgreSQL tests. Each test scenario gets a unique database on a disposable
// local PostgreSQL server, provisioned through an intentionally narrow,
// fully explicit contract:
//
//	STATS_TEST_PG_HOST=127.0.0.1      (numeric loopback, fixed convention)
//	STATS_TEST_PG_PORT=55432          (fixed convention)
//	STATS_TEST_PG_USER=stats_test    (non-superuser, CREATEDB)
//	STATS_TEST_PG_PASSWORD=<32 hex digits> (test-only, never printed)
//	STATS_TEST_PG_DBNAME=stats_integration_control (carries the marker)
//	STATS_TEST_PG_SSLMODE=disable
//
// Missing, unsafe, unreachable, or uninitialized configuration fails the
// test — it is never skipped. The helper never loads .env, never inherits
// libpq connection environment (PG*), and refuses to run DDL until it has
// verified, read-only, that the control database carries the test-only
// marker table. Only databases the helper itself created are dropped.
package integration

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlog "gorm.io/gorm/logger"

	"github.com/robby-barton/stats-go/internal/database"
)

// The documented loopback convention. 127.0.0.1:55432 keeps the tests off any
// real local PostgreSQL (5432) and off any routable interface.
const (
	testHost     = "127.0.0.1"
	testPort     = int64(55432)
	testSSLMode  = "disable"
	testUser     = "stats_test"
	controlDB    = "stats_integration_control"
	markerText   = "stats-go disposable integration tests: DDL is permitted only against this control database"
	serverMajor  = 16
	fixtureLimit = 30 * time.Second
)

// contractVars lists the fixed test-only environment contract; all of it is
// required.
func contractVars() []string {
	return []string{
		"STATS_TEST_PG_HOST",
		"STATS_TEST_PG_PORT",
		"STATS_TEST_PG_USER",
		"STATS_TEST_PG_PASSWORD",
		"STATS_TEST_PG_DBNAME",
		"STATS_TEST_PG_SSLMODE",
	}
}

// inheritedConnEnv lists libpq/pgx connection environment that must be unset
// so no conninfo, service file, or options leak into the test connections.
// The helper builds every DSN field explicitly; these are refused outright.
func inheritedConnEnv() []string {
	return []string{
		"PGHOST", "PGPORT", "PGDATABASE", "PGUSER", "PGPASSWORD", "PGPASSFILE",
		"PGSERVICE", "PGSERVICEFILE", "PGOPTIONS", "PGSSLMODE", "PGSSLKEY",
		"PGSSLCERT", "PGSSLROOTCERT", "PGSSLPASSWORD", "PGSSLSNI", "PGAPPNAME",
		"PGCONNECT_TIMEOUT", "PGTARGETSESSIONATTRS",
	}
}

// Config is the validated test-only PostgreSQL contract.
type Config struct {
	Host     string
	Port     int64
	User     string
	Password string
	DBName   string // control database carrying the test-only marker
}

// LoadConfig validates the test-only environment contract. It performs no
// network I/O: connection-level problems (unreachable server, wrong role)
// surface later, when the fixture dials. The password is never included in
// any error message.
func LoadConfig() (*Config, error) {
	var problems []string
	values := make(map[string]string)
	for _, name := range contractVars() {
		value := os.Getenv(name)
		if value == "" {
			problems = append(problems, "missing "+name+
				" (integration tests fail rather than skip; use scripts/test-integration.sh "+
				"or see internal/integration for the contract)")
		}
		values[name] = value
	}

	for _, name := range inheritedConnEnv() {
		if os.Getenv(name) != "" {
			problems = append(problems, name+" is set; the integration contract forbids "+
				"inherited libpq connection environment — unset it")
		}
	}
	if len(problems) > 0 {
		return nil, errors.New(strings.Join(problems, "; "))
	}

	if values["STATS_TEST_PG_HOST"] != testHost {
		problems = append(problems, "STATS_TEST_PG_HOST must be "+testHost+
			" (documented numeric-loopback convention; a real database is never acceptable)")
	}
	port, err := strconv.ParseInt(values["STATS_TEST_PG_PORT"], 10, 64)
	switch {
	case err != nil:
		problems = append(problems, "STATS_TEST_PG_PORT must be a number")
	case port != testPort:
		problems = append(problems, "STATS_TEST_PG_PORT must be "+
			strconv.FormatInt(testPort, 10)+" (documented convention)")
	}
	if values["STATS_TEST_PG_USER"] != testUser {
		problems = append(problems, "STATS_TEST_PG_USER must be "+testUser)
	}
	if values["STATS_TEST_PG_SSLMODE"] != testSSLMode {
		problems = append(problems, "STATS_TEST_PG_SSLMODE must be "+testSSLMode+
			" (disposable loopback server)")
	}
	if values["STATS_TEST_PG_DBNAME"] != controlDB {
		problems = append(problems, "STATS_TEST_PG_DBNAME must be "+controlDB)
	}
	// Replay also builds conninfo from these params. Restrict the password to
	// one keyword token so it cannot override the validated host or options.
	password := values["STATS_TEST_PG_PASSWORD"]
	if len(password) != 32 {
		problems = append(problems, "STATS_TEST_PG_PASSWORD must be 32 hex digits")
	} else if _, err := hex.DecodeString(password); err != nil {
		problems = append(problems, "STATS_TEST_PG_PASSWORD must be 32 hex digits")
	}
	if len(problems) > 0 {
		return nil, errors.New(strings.Join(problems, "; "))
	}

	return &Config{
		Host:     values["STATS_TEST_PG_HOST"],
		Port:     port,
		User:     values["STATS_TEST_PG_USER"],
		Password: values["STATS_TEST_PG_PASSWORD"],
		DBName:   values["STATS_TEST_PG_DBNAME"],
	}, nil
}

// connInfo renders the fully explicit credential-complete conninfo for a
// database name. Credentials must be plain DSN-keyword tokens (the bundled
// runner generates hexadecimal values), and nothing is ever inherited from
// the environment.
func (c *Config) connInfo(dbName string) string {
	return fmt.Sprintf("host=%s port=%d user=%s password=%s dbname=%s sslmode=%s connect_timeout=5",
		c.Host, c.Port, c.User, c.Password, dbName, testSSLMode)
}

// Fixture owns one fresh, uniquely named database on the disposable server.
type Fixture struct {
	// Params points at the fixture database (not the control database) so
	// independent connection paths — e.g. the read-only replay — can dial
	// the same disposable database themselves.
	Params database.DBParams

	cfg     *Config
	control *gorm.DB
}

// NewFixture validates the contract, dials the control database, verifies the
// server (version, non-superuser CREATEDB role, test-only marker — the
// marker check is read-only and precedes every DDL), creates a unique
// fixture database, and registers cleanup that drops it. Any problem fails
// the test instead of skipping it.
func NewFixture(t *testing.T, scenario string) *Fixture {
	t.Helper()
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("integration PostgreSQL contract: %v", err)
	}
	control, err := gorm.Open(postgres.Open(cfg.connInfo(cfg.DBName)), &gorm.Config{
		Logger: gormlog.Default.LogMode(gormlog.Silent),
	})
	if err != nil {
		t.Fatal("cannot connect to the disposable control database: server unreachable or misconfigured")
	}
	f := &Fixture{cfg: cfg, control: control}
	t.Cleanup(func() {
		if err := f.close(); err != nil {
			t.Errorf("fixture cleanup: %v", err)
		}
	})

	ctx, cancel := context.WithTimeout(t.Context(), fixtureLimit)
	defer cancel()
	f.verifyServer(ctx, t)
	f.verifyRole(ctx, t)
	f.verifyMarker(ctx, t)
	f.createDatabase(ctx, t, scenario)
	return f
}

// verifyServer checks the server major version matches the pinned runner
// image so the tests can never silently run against something else.
func (f *Fixture) verifyServer(ctx context.Context, t *testing.T) {
	t.Helper()
	var major int64
	if err := f.control.WithContext(ctx).Raw("SELECT current_setting('server_version_num')::int / 10000").
		Scan(&major).Error; err != nil {
		t.Fatalf("read server version: %v", err)
	}
	if major != serverMajor {
		t.Fatalf("disposable server is PostgreSQL %d, want %d (pinned runner image)",
			major, serverMajor)
	}
}

// verifyRole requires the configured test role to be a limited
// (non-superuser) CREATEDB role.
func (f *Fixture) verifyRole(ctx context.Context, t *testing.T) {
	t.Helper()
	var role struct {
		Super    bool `gorm:"column:rolsuper"`
		CreateDB bool `gorm:"column:rolcreatedb"`
	}
	if err := f.control.WithContext(ctx).Raw("SELECT rolsuper, rolcreatedb FROM pg_roles WHERE rolname = current_user").
		Scan(&role).Error; err != nil {
		t.Fatalf("read test role attributes: %v", err)
	}
	if role.Super {
		t.Fatal("the test role must not be a superuser")
	}
	if !role.CreateDB {
		t.Fatal("the test role must have the CREATEDB attribute")
	}
}

// verifyMarker confirms, read-only and before any DDL, that the control
// database carries the test-only marker table — proving the contract points
// at the disposable bootstrap and not at a real database.
func (f *Fixture) verifyMarker(ctx context.Context, t *testing.T) {
	t.Helper()
	tx := f.control.WithContext(ctx).Begin(&sql.TxOptions{ReadOnly: true})
	defer func() { _ = tx.Rollback().Error }()
	var purpose string
	err := tx.Raw("SELECT purpose FROM public.integration_test_marker WHERE id = 1").Scan(&purpose).Error
	if err != nil || purpose != markerText {
		t.Fatalf("control database %q does not carry the test-only marker; refusing DDL", f.cfg.DBName)
	}
}

// createDatabase creates the uniquely named fixture database.
func (f *Fixture) createDatabase(ctx context.Context, t *testing.T, scenario string) {
	t.Helper()
	var sanitized strings.Builder
	for _, r := range scenario {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_':
			sanitized.WriteRune(r)
		case r >= 'A' && r <= 'Z':
			sanitized.WriteRune(r + 32)
		default:
			sanitized.WriteByte('_')
		}
	}
	name := fmt.Sprintf("stats_it_%s_%d_%d", sanitized.String(), os.Getpid(), time.Now().UnixNano())
	if err := f.control.WithContext(ctx).Exec("CREATE DATABASE " + quoteIdent(name)).Error; err != nil {
		t.Fatalf("create fixture database: %v", err)
	}
	f.Params = database.DBParams{
		Host:     f.cfg.Host,
		Port:     f.cfg.Port,
		User:     f.cfg.User,
		Password: f.cfg.Password,
		DBName:   name,
		SSLMode:  testSSLMode,
	}
}

// Open returns a GORM handle on the fixture database. The pool is closed via
// t.Cleanup before the fixture's drop cleanup runs (cleanups unwind in LIFO
// order).
func (f *Fixture) Open(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(postgres.Open(f.cfg.connInfo(f.Params.DBName)), &gorm.Config{
		Logger:                 gormlog.Default.LogMode(gormlog.Silent),
		SkipDefaultTransaction: true, // handle my own transactions, per repo convention
	})
	if err != nil {
		t.Fatal("cannot open the disposable fixture database (connection details withheld)")
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("unwrap fixture pool: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	return db
}

// close drops only the fixture database this fixture created, with a bounded
// wait, then closes the control pool. WITH (FORCE) terminates any straggler
// connection so consecutive runs never inherit fixture databases.
func (f *Fixture) close() error {
	var dropErr error
	if f.Params.DBName != "" {
		ctx, cancel := context.WithTimeout(context.Background(), fixtureLimit)
		defer cancel()
		dropErr = f.control.WithContext(ctx).
			Exec("DROP DATABASE " + quoteIdent(f.Params.DBName) + " WITH (FORCE)").Error
	}
	if sqlDB, dbErr := f.control.DB(); dbErr == nil {
		_ = sqlDB.Close()
	}
	return dropErr
}

// quoteIdent quotes a PostgreSQL identifier the fixture generated itself.
func quoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}
