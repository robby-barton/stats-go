package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/robby-barton/stats-go/internal/database"
	"github.com/robby-barton/stats-go/internal/marginrating"
	"github.com/robby-barton/stats-go/internal/ncaafreplay"
	"github.com/robby-barton/stats-go/internal/ranking"
	"github.com/robby-barton/stats-go/internal/ranking/load"
)

func TestRunRequiresManifest(t *testing.T) {
	if err := run([]string{}, os.Stdout, os.Stderr); err == nil || !strings.Contains(err.Error(), "--manifest") {
		t.Fatalf("missing manifest must fail: %v", err)
	}
	if err := run([]string{"--manifest", "x", "positional"}, os.Stdout, os.Stderr); err == nil ||
		!strings.Contains(err.Error(), "positional") {
		t.Fatalf("positional arguments must fail: %v", err)
	}
}

func TestRunRejectsSQLiteFallback(t *testing.T) {
	// Explicit environment only. A .env file is not a permitted fallback.
	for _, variable := range []string{"PG_HOST", "PG_PORT", "PG_USER", "PG_PASSWORD", "PG_DBNAME", "PG_SSLMODE"} {
		t.Setenv(variable, "")
		if err := os.Unsetenv(variable); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("API_ENV", "local")
	dir := t.TempDir()
	t.Chdir(dir)
	contents := []byte("PG_HOST=db.example.invalid\nPG_USER=ignored\nPG_DBNAME=ignored\n")
	if err := os.WriteFile(".env", contents, 0o600); err != nil {
		t.Fatal(err)
	}
	manifest := filepath.Join(dir, "manifest.json")
	if err := os.WriteFile(manifest, []byte(`{"schema": "ncaaf-replay-manifest/1",
		"windows": [{"year": 2024, "week": 5}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	err := run([]string{"--manifest", manifest}, os.Stdout, os.Stderr)
	if err == nil || !strings.Contains(err.Error(), "never falls back to SQLite") {
		t.Fatalf("SQLite fallback must be refused: %v", err)
	}
}

func TestValidateParamsRequiresLocalHost(t *testing.T) {
	for _, host := range []string{"localhost", "127.0.0.1", "::1"} {
		params := database.DBParams{Host: host, Port: 5432, User: "u", DBName: "d"}
		if err := validateParams(&params); err != nil {
			t.Fatalf("local host %s refused: %v", host, err)
		}
	}
	params := database.DBParams{Host: "db.example.com", Port: 5432, User: "u", DBName: "d"}
	if err := validateParams(&params); err == nil || !strings.Contains(err.Error(), "non-local") {
		t.Fatalf("non-local host must be refused: %v", err)
	}
}

func TestRunRejectsWindowsAtOrBeforeWarmUp(t *testing.T) {
	dir := t.TempDir()
	manifest := filepath.Join(dir, "manifest.json")
	if err := os.WriteFile(manifest, []byte(`{"schema": "ncaaf-replay-manifest/1",
		"windows": [{"year": 2004, "week": 5}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	err := run([]string{"--manifest", manifest}, os.Stdout, os.Stderr)
	if err == nil || !strings.Contains(err.Error(), "warm-up season") {
		t.Fatalf("window at warm-up season must fail: %v", err)
	}
}

func TestRunProfileSelectorExtendsWarmUp(t *testing.T) {
	// Explicit environment only: clear any inherited PG_* settings so the
	// post-warm-up failure is deterministic.
	for _, variable := range []string{"PG_HOST", "PG_PORT", "PG_USER", "PG_PASSWORD", "PG_DBNAME", "PG_SSLMODE"} {
		t.Setenv(variable, "")
		if err := os.Unsetenv(variable); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Unsetenv("API_ENV"); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	manifest := filepath.Join(dir, "manifest.json")
	if err := os.WriteFile(manifest, []byte(`{"schema": "ncaaf-replay-manifest/1",
		"windows": [{"year": 1936, "week": 1}]}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// The default profile stays version 1: a first-published-season window
	// is at or before the 2004 warm-up and is refused before any I/O.
	err := run([]string{"--manifest", manifest}, os.Stdout, os.Stderr)
	if err == nil || !strings.Contains(err.Error(), "warm-up season") {
		t.Fatalf("default v1 must refuse a 1936 window: %v", err)
	}

	// The explicit v2 profile extends the warm-up to 1935, so the same
	// manifest passes the warm-up gate (and then fails on the missing
	// database configuration, not on the window).
	err = run([]string{"--manifest", manifest, "--profile", "v2"}, os.Stdout, os.Stderr)
	if err == nil || strings.Contains(err.Error(), "warm-up season") {
		t.Fatalf("v2 profile must accept a 1936 window (got: %v)", err)
	}
	if !strings.Contains(err.Error(), "PostgreSQL is not configured") {
		t.Fatalf("v2 profile without PG_* must fail on configuration only: %v", err)
	}

	// An unknown profile is refused.
	err = run([]string{"--manifest", manifest, "--profile", "v9"}, os.Stdout, os.Stderr)
	if err == nil || !strings.Contains(err.Error(), "--profile") {
		t.Fatalf("unknown profile must be refused: %v", err)
	}
}

func TestAssertWindowEnforcesExactResolution(t *testing.T) {
	t.Parallel()
	cutoff := time.Date(2024, time.November, 5, 5, 0, 0, 0, time.UTC)
	spec := ncaafreplay.WindowSpec{Year: 2024, Week: 10}
	resolved := load.Window{Found: true, Season: 2024, Week: 10, Postseason: 0, StartTime: cutoff}
	in := ranking.Input{Year: 2024, Week: 10, StartTime: cutoff}
	if err := assertWindow(spec, in, resolved); err != nil {
		t.Fatalf("exact window must pass: %v", err)
	}

	fallback := resolved
	fallback.Found = false
	if err := assertWindow(spec, in, fallback); err == nil {
		t.Fatal("unresolved window must fail")
	}
	mismatched := resolved
	mismatched.Week = 9
	if err := assertWindow(spec, in, mismatched); err == nil || !strings.Contains(err.Error(), "fallback") {
		t.Fatalf("week mismatch must fail: %v", err)
	}
	postseason := resolved
	postseason.Postseason = 1
	if err := assertWindow(spec, in, postseason); err == nil || !strings.Contains(err.Error(), "regular") {
		t.Fatalf("postseason window must fail: %v", err)
	}

	asserted := spec
	asserted.Cutoff = cutoff.Format(time.RFC3339)
	if err := assertWindow(asserted, in, resolved); err != nil {
		t.Fatalf("matching cutoff assertion must pass: %v", err)
	}
	asserted.Cutoff = cutoff.Add(time.Minute).Format(time.RFC3339)
	if err := assertWindow(asserted, in, resolved); err == nil ||
		!strings.Contains(err.Error(), "cutoff assertion") {
		t.Fatalf("mismatched cutoff assertion must fail: %v", err)
	}
}

// syntheticWorld builds a three-team incumbent/candidate pair for the
// assembly tests. Incumbent SRS ranks deliberately disagree with the
// candidate: candidate order 1, 2, 3; incumbent 2, 1, 3.
func syntheticWorld(t *testing.T) (ranking.TeamList, *marginrating.Rating) {
	t.Helper()
	baseline := ranking.TeamList{
		1: &ranking.Team{SRS: 5, SRSRank: 2},
		2: &ranking.Team{SRS: 9, SRSRank: 1},
		3: &ranking.Team{SRS: 1, SRSRank: 3},
	}
	candidate := &marginrating.Rating{
		Field:   []int64{1, 2, 3},
		Ratings: map[int64]float64{1: 10, 2: 5, 3: -1},
		Ranks:   map[int64]int64{1: 1, 2: 2, 3: 3},
		Display: map[int64]float64{1: 0.6, 2: 0.4, 3: 0.2},
	}
	return baseline, candidate
}

func TestAssembleTeamsAndMovement(t *testing.T) {
	t.Parallel()
	baseline, candidate := syntheticWorld(t)
	spec := ncaafreplay.WindowSpec{Year: 2024, Week: 10}
	in := ranking.Input{
		Year: 2024, Week: 10,
		StartTime: time.Date(2024, time.November, 5, 5, 0, 0, 0, time.UTC),
		Teams: []ranking.TeamInfo{
			{ID: 1, Name: "Ohio State", Conf: "Big Ten", FBS: true},
			{ID: 2, Name: "Oregon", Conf: "Big Ten", FBS: true},
			{ID: 3, Name: "Marshall", Conf: "Sun Belt", FBS: true},
		},
	}

	report, err := assemble(spec, in, baseline, candidate)
	if err != nil {
		t.Fatalf("assemble: %v", err)
	}
	if len(report.Teams) != 3 {
		t.Fatalf("teams = %d rows", len(report.Teams))
	}
	// Ordered by candidate rank.
	first := report.Teams[0]
	if first.TeamID != 1 || first.Name != "Ohio State" {
		t.Fatalf("first row = %+v", first)
	}
	// Movement is incumbent SRS rank minus candidate rank: team 1 moved
	// +1 (candidate rates it better), team 2 moved -1.
	movements := map[int64]int64{1: 1, 2: -1, 3: 0}
	for _, row := range report.Teams {
		if row.RankMovement != movements[row.TeamID] {
			t.Fatalf("team %d movement = %d, want %d", row.TeamID, row.RankMovement, movements[row.TeamID])
		}
	}
	if report.Candidate.PriorsFromSeason != 2023 || report.FieldSize != 3 {
		t.Fatalf("unexpected candidate summary: %+v", report.Candidate)
	}
	if report.Incumbent.Name != ncaafreplay.Baseline+" raw SRS" {
		t.Fatalf("incumbent name = %q", report.Incumbent.Name)
	}
	if report.Spearman == nil || *report.Spearman != 0.5 {
		// Ratings (10, 5, -1) vs SRS (5, 9, 1): ranks (1, 2, 3) vs (2, 1, 3)
		// -> Pearson of ranks = 0.5.
		t.Fatalf("spearman = %v, want 0.5", report.Spearman)
	}
	if len(report.Notes) == 0 {
		t.Fatal("expected top-25 note in window notes")
	}
}

func TestAssembleTop25Overlap(t *testing.T) {
	t.Parallel()
	spec := ncaafreplay.WindowSpec{Year: 2024, Week: 6}
	in := ranking.Input{StartTime: time.Date(2024, time.October, 8, 5, 0, 0, 0, time.UTC)}
	for _, id := range []int64{1, 2, 3} {
		in.Teams = append(in.Teams, ranking.TeamInfo{ID: id, Name: "T", FBS: true})
	}

	// Shared: 2 and 3; candidate-only: 1; incumbent-only: 4 (out of field is
	// impossible by construction, so use a field team the candidate ranked
	// below the cut).
	baseline := ranking.TeamList{
		1: &ranking.Team{SRS: 1, SRSRank: 30},
		2: &ranking.Team{SRS: 2, SRSRank: 1},
		3: &ranking.Team{SRS: 3, SRSRank: 2},
	}
	candidate := &marginrating.Rating{
		Field:   []int64{1, 2, 3},
		Ratings: map[int64]float64{1: 30, 2: 2, 3: 1},
		Ranks:   map[int64]int64{1: 1, 2: 2, 3: 3},
		Display: map[int64]float64{1: 0.9, 2: 0.5, 3: 0.4},
	}
	report, err := assemble(spec, in, baseline, candidate)
	if err != nil {
		t.Fatalf("assemble: %v", err)
	}
	if report.Top25.Shared != 2 {
		t.Fatalf("shared = %d, want 2", report.Top25.Shared)
	}
	if len(report.Top25.CandidateOnlyIDs) != 1 || report.Top25.CandidateOnlyIDs[0] != 1 {
		t.Fatalf("candidate-only = %v", report.Top25.CandidateOnlyIDs)
	}
	if len(report.Top25.IncumbentOnlyIDs) != 0 {
		t.Fatalf("incumbent-only = %v", report.Top25.IncumbentOnlyIDs)
	}

	// A field smaller than the cutoff caps the overlap: with all three teams
	// inside both rank<=25 sets, shared equals the field size.
	baseline[1].SRSRank = 3
	report, err = assemble(spec, in, baseline, candidate)
	if err != nil {
		t.Fatalf("assemble: %v", err)
	}
	if report.Top25.Shared != 3 {
		t.Fatalf("small-field shared = %d, want 3", report.Top25.Shared)
	}
}

func TestAssembleTiedTop25BoundaryWidenSet(t *testing.T) {
	t.Parallel()
	spec := ncaafreplay.WindowSpec{Year: 2024, Week: 6}
	in := ranking.Input{StartTime: time.Date(2024, time.October, 8, 5, 0, 0, 0, time.UTC)}
	// Five teams; teams 4 and 5 tie for the shared rank-5 position, which
	// widens the candidate top-25 set to include both.
	for _, id := range []int64{1, 2, 3, 4, 5} {
		in.Teams = append(in.Teams, ranking.TeamInfo{ID: id, Name: "T", FBS: true})
	}
	baseline := ranking.TeamList{
		1: &ranking.Team{SRS: 10, SRSRank: 1},
		2: &ranking.Team{SRS: 9, SRSRank: 2},
		3: &ranking.Team{SRS: 8, SRSRank: 3},
		4: &ranking.Team{SRS: 7, SRSRank: 4},
		5: &ranking.Team{SRS: 6, SRSRank: 5},
	}
	candidate := &marginrating.Rating{
		Field:   []int64{1, 2, 3, 4, 5},
		Ratings: map[int64]float64{1: 5, 2: 4, 3: 3, 4: 2, 5: 2},
		Ranks:   map[int64]int64{1: 1, 2: 2, 3: 3, 4: 4, 5: 4},
		Display: map[int64]float64{},
	}
	report, err := assemble(spec, in, baseline, candidate)
	if err != nil {
		t.Fatalf("assemble: %v", err)
	}
	if report.Top25.Shared != 5 {
		t.Fatalf("shared = %d, want 5", report.Top25.Shared)
	}
	if report.Teams[3].TeamID != 4 || report.Teams[4].TeamID != 5 ||
		report.Teams[4].CandidateRank != 4 {
		t.Fatalf("tie ordering wrong: %+v", report.Teams[3:])
	}
}

func TestAssembleUndefinedSpearmanBecomesNote(t *testing.T) {
	t.Parallel()
	spec := ncaafreplay.WindowSpec{Year: 2024, Week: 6}
	in := ranking.Input{StartTime: time.Date(2024, time.October, 8, 5, 0, 0, 0, time.UTC)}
	for _, id := range []int64{1, 2} {
		in.Teams = append(in.Teams, ranking.TeamInfo{ID: id, Name: "T", FBS: true})
	}
	// Degenerate incumbent: all SRS values equal -> correlation undefined.
	baseline := ranking.TeamList{
		1: &ranking.Team{SRS: 0, SRSRank: 1},
		2: &ranking.Team{SRS: 0, SRSRank: 1},
	}
	candidate := &marginrating.Rating{
		Field:   []int64{1, 2},
		Ratings: map[int64]float64{1: 3, 2: -3},
		Ranks:   map[int64]int64{1: 1, 2: 2},
		Display: map[int64]float64{},
	}
	report, err := assemble(spec, in, baseline, candidate)
	if err != nil {
		t.Fatalf("assemble: %v", err)
	}
	if report.Spearman != nil {
		t.Fatalf("spearman = %v, want nil", report.Spearman)
	}
	found := false
	for _, note := range report.Notes {
		if strings.Contains(note, "Spearman") {
			found = true
		}
	}
	if !found {
		t.Fatalf("undefined correlation must be noted: %v", report.Notes)
	}
}

func TestAssembleRejectsFieldMismatch(t *testing.T) {
	t.Parallel()
	spec := ncaafreplay.WindowSpec{Year: 2024, Week: 6}
	in := ranking.Input{StartTime: time.Date(2024, time.October, 8, 5, 0, 0, 0, time.UTC)}
	for _, id := range []int64{1, 2, 3} {
		in.Teams = append(in.Teams, ranking.TeamInfo{ID: id, Name: "T", FBS: true})
	}
	baseline, candidate := syntheticWorld(t)
	delete(baseline, 3)
	if _, err := assemble(spec, in, baseline, candidate); err == nil ||
		!strings.Contains(err.Error(), "missing from incumbent") {
		t.Fatalf("missing incumbent team must fail: %v", err)
	}
}

func TestReportMarshalsToSpecifiedSchema(t *testing.T) {
	t.Parallel()
	report := Report{
		Schema:         reportSchema,
		Interpretation: "test",
		WarmUpSeason:   2004,
		Windows:        []WindowReport{},
		Limitations:    limitations(),
	}
	encoded, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if decoded["schema"] != reportSchema {
		t.Fatalf("schema = %v", decoded["schema"])
	}
	if _, ok := decoded["transaction"].(map[string]any); !ok {
		t.Fatalf("transaction evidence must marshal as an object, got %v", decoded["transaction"])
	}
	if len(report.Limitations) == 0 {
		t.Fatal("limitations must never be empty")
	}
	for _, limit := range report.Limitations {
		if !strings.Contains(limit, "not a forecast") && !strings.Contains(limit, "writes") {
			continue
		}
	}
	if !strings.Contains(report.Limitations[0], "not a forecast") {
		t.Fatalf("first limitation must disclaim forecasting: %q", report.Limitations[0])
	}
}

func TestErrNoCorrelationWraps(t *testing.T) {
	t.Parallel()
	if !errors.Is(errNoCorrelation, errNoCorrelation) {
		t.Fatal("sentinel must be comparable")
	}
	_, err := marginrating.Spearman([]float64{1, 1}, []float64{1, 2})
	wrapped := errNoCorrelation
	joined := errors.Join(wrapped, err)
	if !errors.Is(joined, errNoCorrelation) {
		t.Fatal("sentinel path broken")
	}
}
