//go:build integration

package integration

import (
	"strings"
	"testing"
)

// documentedContract returns the fully explicit, safe contract values.
func documentedContract() map[string]string {
	return map[string]string{
		"STATS_TEST_PG_HOST":     "127.0.0.1",
		"STATS_TEST_PG_PORT":     "55432",
		"STATS_TEST_PG_USER":     "stats_test",
		"STATS_TEST_PG_PASSWORD": "0f1e2d3c4b5a69780f1e2d3c4b5a6978",
		"STATS_TEST_PG_DBNAME":   "stats_integration_control",
		"STATS_TEST_PG_SSLMODE":  "disable",
	}
}

// applyContract sets (or clears) every contract variable via t.Setenv. These
// tests never dial: LoadConfig is pure validation, so unsafe/missing
// configuration is rejected without any network I/O by construction.
func applyContract(t *testing.T, values map[string]string) {
	t.Helper()
	for _, name := range contractVars() {
		t.Setenv(name, values[name])
	}
	for _, name := range inheritedConnEnv() {
		t.Setenv(name, "")
	}
}

func TestLoadConfigAcceptsTheDocumentedContract(t *testing.T) {
	applyContract(t, documentedContract())
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("documented contract rejected: %v", err)
	}
	if cfg.Host != "127.0.0.1" || cfg.Port != 55432 || cfg.User != "stats_test" ||
		cfg.Password != "0f1e2d3c4b5a69780f1e2d3c4b5a6978" || cfg.DBName != "stats_integration_control" {
		t.Fatal("unexpected config")
	}
}

func TestLoadConfigRejectsMissingConfig(t *testing.T) {
	for _, name := range contractVars() {
		values := documentedContract()
		values[name] = ""
		applyContract(t, values)
		if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "missing "+name) {
			t.Fatalf("empty %s was not rejected: %v", name, err)
		}
	}
}

func TestLoadConfigRejectsUnsafeConfig(t *testing.T) {
	cases := map[string]map[string]string{
		"non-loopback host": func() map[string]string {
			v := documentedContract()
			v["STATS_TEST_PG_HOST"] = "db.example.internal"
			return v
		}(),
		"localhost hostname": func() map[string]string {
			v := documentedContract()
			v["STATS_TEST_PG_HOST"] = "localhost"
			return v
		}(),
		"wrong port": func() map[string]string {
			v := documentedContract()
			v["STATS_TEST_PG_PORT"] = "5432"
			return v
		}(),
		"non-numeric port": func() map[string]string {
			v := documentedContract()
			v["STATS_TEST_PG_PORT"] = "postgres"
			return v
		}(),
		"superuser role name": func() map[string]string {
			v := documentedContract()
			v["STATS_TEST_PG_USER"] = "postgres"
			return v
		}(),
		"non-disable sslmode": func() map[string]string {
			v := documentedContract()
			v["STATS_TEST_PG_SSLMODE"] = "require"
			return v
		}(),
		"postgres control database": func() map[string]string {
			v := documentedContract()
			v["STATS_TEST_PG_DBNAME"] = "postgres"
			return v
		}(),
		"unsafe password token": func() map[string]string {
			v := documentedContract()
			v["STATS_TEST_PG_PASSWORD"] = strings.Repeat("a", 31) + " "
			return v
		}(),
	}
	for name, values := range cases {
		applyContract(t, values)
		if _, err := LoadConfig(); err == nil {
			t.Fatalf("%s was not rejected", name)
		}
	}
}

func TestLoadConfigRejectsInheritedConnectionEnvironment(t *testing.T) {
	for _, name := range inheritedConnEnv() {
		values := documentedContract()
		applyContract(t, values)
		t.Setenv(name, "anything")
		if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), name) {
			t.Fatalf("inherited %s was not rejected: %v", name, err)
		}
	}
}

func TestLoadConfigReportsEveryProblemAtOnce(t *testing.T) {
	applyContract(t, map[string]string{})
	_, err := LoadConfig()
	if err == nil {
		t.Fatal("empty contract was not rejected")
	}
	for _, name := range contractVars() {
		if !strings.Contains(err.Error(), "missing "+name) {
			t.Errorf("error does not mention %s: %v", name, err)
		}
	}
}

func TestConnInfoIsFullyExplicit(t *testing.T) {
	cfg := &Config{
		Host: "127.0.0.1", Port: 55432, User: "stats_test",
		Password: "0f1e2d3c4b5a69780f1e2d3c4b5a6978", DBName: "stats_integration_control",
	}
	got := cfg.connInfo("stats_it_scenario_1")
	for _, want := range []string{
		"host=127.0.0.1", "port=55432", "user=stats_test",
		"password=0f1e2d3c4b5a69780f1e2d3c4b5a6978", "dbname=stats_it_scenario_1", "sslmode=disable",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("conninfo missing %q: %q", want, got)
		}
	}
}
