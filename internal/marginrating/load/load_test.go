package load

import (
	"strings"
	"testing"
	"time"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/robby-barton/stats-go/internal/database"
)

// setupHistoryDB opens an in-memory SQLite database with the donor tables
// migrated.
func setupHistoryDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("failed to open sqlite: %v", err)
	}
	if err := db.AutoMigrate(&database.Game{}, &database.TeamSeason{}); err != nil {
		t.Fatalf("failed to migrate: %v", err)
	}
	return db
}

// donorRow builds a valid modern FBS-vs-FBS donor row.
func donorRow(id int64, season int64, at time.Time, home, homeScore, away, awayScore int64) database.Game {
	return database.Game{GameID: id, Season: season, StartTime: at,
		HomeID: home, HomeScore: homeScore, AwayID: away, AwayScore: awayScore, Sport: "ncaaf"}
}

func TestLoadPriorInputFiltersAndBounds(t *testing.T) {
	db := setupHistoryDB(t)
	seasons := []database.TeamSeason{
		{TeamID: 1, Year: 2023, FBS: 1, Sport: "ncaaf"},
		{TeamID: 2, Year: 2023, FBS: 1, Sport: "ncaaf"},
		{TeamID: 3, Year: 2023, FBS: 1, Sport: "ncaaf"},
		{TeamID: 4, Year: 2023, FBS: 0, Sport: "ncaaf"}, // FCS donor
		{TeamID: 1, Year: 2022, FBS: 1, Sport: "ncaaf"},
		{TeamID: 2, Year: 2022, FBS: 1, Sport: "ncaaf"},
		{TeamID: 9, Year: 2023, FBS: 1, Sport: "ncaam"}, // other-sport membership
	}
	if err := db.Create(&seasons).Error; err != nil {
		t.Fatalf("seed team_seasons: %v", err)
	}

	cutoff := time.Date(2023, time.October, 3, 4, 0, 0, 0, time.UTC)
	games := []database.Game{
		// Regular FBS-vs-FBS donor.
		donorRow(10, 2023, cutoff.Add(-48*time.Hour), 1, 28, 2, 14),
		// Neutral-site donor.
		{GameID: 11, Season: 2023, StartTime: cutoff.Add(-24 * time.Hour), Neutral: true,
			HomeID: 2, HomeScore: 21, AwayID: 3, AwayScore: 20, Sport: "ncaaf"},
		// Excluded: FCS opponent (donor membership join).
		donorRow(12, 2023, cutoff.Add(-24*time.Hour), 1, 42, 4, 7),
		// Excluded: retry placeholder.
		{GameID: 13, Season: 2023, StartTime: cutoff.Add(-24 * time.Hour), Retry: 1,
			HomeID: 1, HomeScore: 21, AwayID: 3, AwayScore: 14, Sport: "ncaaf"},
		// Excluded: preseason phase.
		{GameID: 14, Season: 2023, StartTime: cutoff.Add(-24 * time.Hour), Postseason: -1,
			HomeID: 1, HomeScore: 21, AwayID: 3, AwayScore: 14, Sport: "ncaaf"},
		// Included in the prior input: postseason phase 1 (bowl, before the
		// prior cutoff).
		{GameID: 15, Season: 2022, StartTime: cutoff.Add(-300 * 24 * time.Hour), Postseason: 1,
			HomeID: 1, HomeScore: 35, AwayID: 2, AwayScore: 28, Sport: "ncaaf"},
		// Excluded: zero-zero row.
		donorRow(16, 2023, cutoff.Add(-24*time.Hour), 1, 0, 3, 0),
		// Excluded: negative score.
		donorRow(17, 2023, cutoff.Add(-24*time.Hour), 1, 7, 3, -3),
		// Excluded: kickoff exactly at the cutoff (strictly before).
		donorRow(18, 2023, cutoff, 1, 7, 3, 3),
		// Excluded: other sport.
		{GameID: 19, Season: 2023, StartTime: cutoff.Add(-24 * time.Hour),
			HomeID: 1, HomeScore: 70, AwayID: 9, AwayScore: 0, Sport: "ncaam"},
		// Excluded: season beyond the window year.
		donorRow(20, 2024, cutoff.Add(-24*time.Hour), 1, 7, 2, 3),
		// Excluded: a nonzero tied score is invalid for modern FBS too.
		donorRow(21, 2023, cutoff.Add(-24*time.Hour), 1, 14, 2, 14),
	}
	if err := db.Create(&games).Error; err != nil {
		t.Fatalf("seed games: %v", err)
	}

	input, err := PriorInput(db, 2022, 2023, 100)
	if err != nil {
		t.Fatalf("PriorInput: %v", err)
	}
	history := input.History
	if len(history.Membership[2023]) != 3 || len(history.Membership[2022]) != 2 {
		t.Fatalf("membership = %d/%d, want 3/2", len(history.Membership[2023]), len(history.Membership[2022]))
	}
	if !history.Membership.Contains(2023, 1) || history.Membership.Contains(2023, 4) ||
		history.Membership.Contains(2023, 9) {
		t.Fatalf("membership flags wrong: %v", history.Membership)
	}
	// The prior input carries prior-season rows only; the target season's
	// rows come from the per-window loader.
	if len(history.Games[2022]) != 1 || len(history.Games[2023]) != 0 {
		t.Fatalf("prior games = %d/2022, %d/2023, want 1/0",
			len(history.Games[2022]), len(history.Games[2023]))
	}
	// Every season in range has an explicit entry (package contract).
	for _, season := range []int64{2022, 2023} {
		if _, ok := history.Games[season]; !ok {
			t.Fatalf("season %d missing from history", season)
		}
	}
	if history.Games[2022][0].Neutral {
		t.Fatal("game 15 must not be neutral")
	}
	if input.GameRows != 1 {
		t.Fatalf("prior input consumed %d rows, want 1", input.GameRows)
	}
}

func TestLoadPriorInputRejectsInvertedRange(t *testing.T) {
	db := setupHistoryDB(t)
	if _, err := PriorInput(db, 2024, 2023, 100); err == nil ||
		!strings.Contains(err.Error(), "warm-up") {
		t.Fatalf("inverted warm-up range must fail closed, got %v", err)
	}
}

func TestLoadWindowGamesStrictCutoffAndBudget(t *testing.T) {
	db := setupHistoryDB(t)
	seasons := []database.TeamSeason{
		{TeamID: 1, Year: 2023, FBS: 1, Sport: "ncaaf"},
		{TeamID: 2, Year: 2023, FBS: 1, Sport: "ncaaf"},
		{TeamID: 3, Year: 2023, FBS: 1, Sport: "ncaaf"},
	}
	if err := db.Create(&seasons).Error; err != nil {
		t.Fatalf("seed team_seasons: %v", err)
	}
	early := time.Date(2023, time.September, 6, 0, 0, 0, 0, time.UTC)
	late := time.Date(2023, time.October, 4, 0, 0, 0, 0, time.UTC)
	games := []database.Game{
		donorRow(10, 2023, early, 1, 28, 2, 14),
		donorRow(11, 2023, late.Add(-time.Millisecond), 2, 21, 3, 20),
		// Kickoff exactly at the cutoff: excluded by the strict variant,
		// included by the through variant.
		donorRow(12, 2023, late, 1, 35, 3, 28),
		// After the cutoff: excluded from both variants.
		donorRow(13, 2023, late.Add(time.Millisecond), 1, 10, 2, 7),
	}
	if err := db.Create(&games).Error; err != nil {
		t.Fatalf("seed games: %v", err)
	}

	got, err := WindowGames(db, 2023, late, 100)
	if err != nil {
		t.Fatalf("WindowGames: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("strict window games = %d, want 2 (boundary row excluded)", len(got))
	}

	// The through variant includes the shared-timestamp cohort and nothing
	// after it.
	through, err := WindowGamesThrough(db, 2023, late, 100)
	if err != nil {
		t.Fatalf("WindowGamesThrough: %v", err)
	}
	if len(through) != 3 {
		t.Fatalf("through window games = %d, want 3 (boundary cohort included)", len(through))
	}

	earlyRows, err := WindowGames(db, 2023, early.Add(time.Millisecond), 100)
	if err != nil {
		t.Fatalf("WindowGames early: %v", err)
	}
	if len(earlyRows) != 1 {
		t.Fatalf("early window games = %d, want 1", len(earlyRows))
	}

	// Fail-closed row bound: three eligible rows against a budget of 2.
	if _, err := WindowGames(db, 2023, late, 1); err == nil || !strings.Contains(err.Error(), "bound") {
		t.Fatalf("budget overrun must fail closed, got %v", err)
	}
	if got, err := WindowGames(db, 2023, time.Date(2023, time.September, 1, 0, 0, 0, 0, time.UTC),
		0); err != nil || len(got) != 0 {
		t.Fatalf("empty window before any kickoff = %d rows, err %v, want 0/nil", len(got), err)
	}
}

func TestLoadPriorInputBudgetSharedWithWindow(t *testing.T) {
	db := setupHistoryDB(t)
	seasons := []database.TeamSeason{
		{TeamID: 1, Year: 2023, FBS: 1, Sport: "ncaaf"},
		{TeamID: 2, Year: 2023, FBS: 1, Sport: "ncaaf"},
		{TeamID: 1, Year: 2022, FBS: 1, Sport: "ncaaf"},
		{TeamID: 2, Year: 2022, FBS: 1, Sport: "ncaaf"},
	}
	if err := db.Create(&seasons).Error; err != nil {
		t.Fatalf("seed team_seasons: %v", err)
	}
	cutoff := time.Date(2023, time.October, 3, 4, 0, 0, 0, time.UTC)
	games := []database.Game{
		donorRow(30, 2022, cutoff.Add(-300*24*time.Hour), 1, 21, 2, 14),
		donorRow(31, 2022, cutoff.Add(-301*24*time.Hour), 2, 24, 1, 10),
		donorRow(32, 2023, cutoff.Add(-24*time.Hour), 1, 28, 2, 7),
	}
	if err := db.Create(&games).Error; err != nil {
		t.Fatalf("seed games: %v", err)
	}

	input, err := PriorInput(db, 2022, 2023, 2)
	if err != nil {
		t.Fatalf("PriorInput: %v", err)
	}
	if input.GameRows != 2 {
		t.Fatalf("prior input consumed %d rows, want 2", input.GameRows)
	}
	// The remaining budget (0) admits no window rows: the shared per-window
	// bound is preserved exactly.
	if _, err := WindowGames(db, 2023, cutoff, 2-input.GameRows); err == nil ||
		!strings.Contains(err.Error(), "bound") {
		t.Fatalf("window over the remaining budget must fail closed, got %v", err)
	}
	if got, err := WindowGames(db, 2023, time.Date(2023, time.September, 1, 0, 0, 0, 0, time.UTC),
		2-input.GameRows); err != nil || len(got) != 0 {
		t.Fatalf("empty window within the remaining budget = %d rows, err %v, want 0/nil", len(got), err)
	}
}

// TestLoadScopedDonorFloorVersionDifference pins the scoped loaders' floor
// behavior: the version-1 wrappers keep the exact pre-2000 exclusion, the
// scoped loaders accept real historical kickoffs from the pinned 1900 floor
// on, and a zero floor is refused (it would admit sentinel start times).
func TestLoadScopedDonorFloorVersionDifference(t *testing.T) {
	db := setupHistoryDB(t)
	seasons := []database.TeamSeason{
		{TeamID: 1, Year: 1935, FBS: 1, Sport: "ncaaf"},
		{TeamID: 2, Year: 1935, FBS: 1, Sport: "ncaaf"},
		{TeamID: 1, Year: 1936, FBS: 1, Sport: "ncaaf"},
		{TeamID: 2, Year: 1936, FBS: 1, Sport: "ncaaf"},
	}
	if err := db.Create(&seasons).Error; err != nil {
		t.Fatalf("seed team_seasons: %v", err)
	}
	midnight := time.Date(1935, time.October, 5, 0, 0, 0, 0, time.UTC)
	games := []database.Game{
		// A real pre-2000 kickoff (exactly midnight): usable under the
		// version-2 floor, excluded under the version-1 floor.
		donorRow(40, 1935, midnight, 1, 14, 2, 6),
		// A zero/sentinel start time: rejected under every floor.
		{GameID: 41, Season: 1936, HomeID: 2, HomeScore: 10, AwayID: 1, AwayScore: 3,
			Sport: "ncaaf"},
	}
	if err := db.Create(&games).Error; err != nil {
		t.Fatalf("seed games: %v", err)
	}

	// Version-1 wrappers: exact pre-2000 exclusion, both games invisible.
	priorV1, err := PriorInput(db, 1935, 1936, 100)
	if err != nil {
		t.Fatalf("PriorInput: %v", err)
	}
	if len(priorV1.History.Games[1935]) != 0 {
		t.Fatalf("version-1 prior input returned %d pre-2000 rows, want 0",
			len(priorV1.History.Games[1935]))
	}

	// Version-2 scope: the 1935 donor enters, the sentinel stays out.
	priorV2, err := PriorInputScoped(db, 1935, 1936, 100, HistoricKickoffFloor)
	if err != nil {
		t.Fatalf("PriorInputScoped: %v", err)
	}
	if len(priorV2.History.Games[1935]) != 1 ||
		priorV2.History.Games[1935][0].HomeID != 1 || priorV2.History.Games[1935][0].AwayID != 2 {
		t.Fatalf("version-2 prior input games = %v, want the 1935 midnight game",
			priorV2.History.Games[1935])
	}

	cutoff := time.Date(1936, time.October, 7, 5, 0, 0, 0, time.UTC)
	window, err := WindowGamesScoped(db, 1936, cutoff, 100, HistoricKickoffFloor)
	if err != nil || len(window) != 0 {
		t.Fatalf("window games = %d rows, err %v, want 0 (sentinel excluded)", len(window), err)
	}
	if _, err := WindowGamesThroughScoped(db, 1936, cutoff, 100, time.Time{}); err == nil ||
		!strings.Contains(err.Error(), "floor") {
		t.Fatalf("zero floor must be refused, got %v", err)
	}
	if _, err := PriorInputScoped(db, 1935, 1936, 100, time.Time{}); err == nil ||
		!strings.Contains(err.Error(), "floor") {
		t.Fatalf("zero floor must be refused, got %v", err)
	}
}

// TestLoadDivisionScopeFCS proves the typed FCS donor scope: membership and
// both donor endpoints switch to team_seasons.fbs = 0 in the donor game's
// own season, FBS rows and FBS-vs-FCS games are excluded, and the FBS
// default keeps its exact incumbent predicate.
func TestLoadDivisionScopeFCS(t *testing.T) {
	db := setupHistoryDB(t)
	seasons := []database.TeamSeason{
		// FCS members in both seasons.
		{TeamID: 1, Year: 2023, FBS: 0, Sport: "ncaaf"},
		{TeamID: 2, Year: 2023, FBS: 0, Sport: "ncaaf"},
		{TeamID: 1, Year: 2022, FBS: 0, Sport: "ncaaf"},
		{TeamID: 2, Year: 2022, FBS: 0, Sport: "ncaaf"},
		// FBS members: outside the FCS scope, inside the FBS scope.
		{TeamID: 3, Year: 2023, FBS: 1, Sport: "ncaaf"},
		{TeamID: 3, Year: 2022, FBS: 1, Sport: "ncaaf"},
		// A second FBS member, so FBS-vs-FBS games exist.
		{TeamID: 4, Year: 2023, FBS: 1, Sport: "ncaaf"},
		{TeamID: 4, Year: 2022, FBS: 1, Sport: "ncaaf"},
	}
	if err := db.Create(&seasons).Error; err != nil {
		t.Fatalf("seed team_seasons: %v", err)
	}

	cutoff := time.Date(2023, time.October, 3, 4, 0, 0, 0, time.UTC)
	games := []database.Game{
		// FCS-vs-FCS donors.
		donorRow(10, 2023, cutoff.Add(-48*time.Hour), 1, 28, 2, 14),
		donorRow(11, 2022, cutoff.Add(-300*24*time.Hour), 2, 21, 1, 17),
		donorRow(13, 2023, cutoff.Add(-24*time.Hour), 1, 42, 2, 7),
		// Excluded under the FCS scope: an FBS endpoint (cross-division).
		donorRow(12, 2023, cutoff.Add(-24*time.Hour), 3, 42, 1, 7),
		// Excluded under the FBS scope: an FCS endpoint.
		donorRow(14, 2023, cutoff.Add(-24*time.Hour), 3, 42, 4, 7),
	}
	if err := db.Create(&games).Error; err != nil {
		t.Fatalf("seed games: %v", err)
	}

	fcs, err := priorInputDivision(db, 2022, 2023, 100, ModernKickoffFloor, DivisionFCS)
	if err != nil {
		t.Fatalf("FCS prior input: %v", err)
	}
	if len(fcs.History.Membership[2023]) != 2 || fcs.History.Membership.Contains(2023, 3) {
		t.Fatalf("FCS membership = %v, want the two fbs=0 teams", fcs.History.Membership[2023])
	}
	// Only the FCS-vs-FCS donors survive the membership join.
	if len(fcs.History.Games[2022]) != 1 || len(fcs.History.Games[2023]) != 0 {
		t.Fatalf("FCS prior games = %d/2022, %d/2023, want 1/0",
			len(fcs.History.Games[2022]), len(fcs.History.Games[2023]))
	}
	// The cross-division row (game 12) is excluded under the FCS scope.
	for _, game := range fcs.History.Games[2022] {
		if !fcs.History.Membership.Contains(2022, game.HomeID) ||
			!fcs.History.Membership.Contains(2022, game.AwayID) {
			t.Fatalf("cross-division game leaked into the FCS prior: %v", game)
		}
	}

	fbs, err := priorInputDivision(db, 2022, 2023, 100, ModernKickoffFloor, DivisionFBS)
	if err != nil {
		t.Fatalf("FBS prior input: %v", err)
	}
	if len(fbs.History.Membership[2023]) != 2 || fbs.History.Membership.Contains(2023, 1) {
		t.Fatalf("FBS membership = %v, want the two fbs<>0 teams", fbs.History.Membership[2023])
	}
	// The FBS scope keeps the incumbent predicate: only the FBS-vs-FBS game.
	if len(fbs.History.Games[2022]) != 0 || len(fbs.History.Games[2023]) != 0 {
		t.Fatalf("FBS prior games = %d/2022, %d/2023, want 0/0 (all FBS rows are window-season or cross-division)",
			len(fbs.History.Games[2022]), len(fbs.History.Games[2023]))
	}

	// Same-season window reads honor the scope too.
	windowFCS, err := donorGames(db, 2023, 2023, cutoff, 100, false, ModernKickoffFloor, DivisionFCS)
	if err != nil {
		t.Fatalf("FCS window games: %v", err)
	}
	if len(windowFCS) != 2 {
		t.Fatalf("FCS window games = %v, want the two FCS-vs-FCS games", windowFCS)
	}
	windowFBS, err := donorGames(db, 2023, 2023, cutoff, 100, false, ModernKickoffFloor, DivisionFBS)
	if err != nil {
		t.Fatalf("FBS window games: %v", err)
	}
	if len(windowFBS) != 1 || windowFBS[0].HomeID != 3 || windowFBS[0].AwayID != 4 {
		t.Fatalf("FBS window games = %v, want only the FBS-vs-FBS game", windowFBS)
	}
}
