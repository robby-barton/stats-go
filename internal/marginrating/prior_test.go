package marginrating

import (
	"strings"
	"testing"
	"time"
)

// multiSeasonWorld builds a synthetic world over seasons [anchor-3,
// anchor]: every listed team is FBS in every season, and each season gets a
// few games. Used by the prepared-prior equivalence and leakage tests.
func multiSeasonWorld(anchor int64, ids []int64) History {
	warmUp := anchor - 3
	membership := Membership{}
	for season := warmUp; season <= anchor; season++ {
		teams := map[int64]bool{}
		for _, id := range ids {
			teams[id] = true
		}
		membership[season] = teams
	}
	bySeason := map[int64][]Game{}
	for season := warmUp; season <= anchor; season++ {
		august := time.Date(int(season), time.August, 30, 0, 0, 0, 0, time.UTC)
		bySeason[season] = []Game{
			game(season, august.Add(7*24*time.Hour), ids[0], 28, ids[1], 14),
			game(season, august.Add(21*24*time.Hour), ids[1], 21, ids[2], 17),
			game(season, august.Add(35*24*time.Hour), ids[2], 31, ids[3], 24),
			game(season, august.Add(49*24*time.Hour), ids[3], 35, ids[0], 28),
			// A late-season game: eligible only for late windows.
			game(season, august.Add(98*24*time.Hour), ids[0], 24, ids[2], 20),
		}
	}
	return fullHistory(warmUp, anchor, membership, bySeason)
}

// assertRatingsEqual requires bit-identical outcomes from two computations.
func assertRatingsEqual(t *testing.T, label string, got, want *Rating) {
	t.Helper()
	if got.GamesUsed != want.GamesUsed {
		t.Fatalf("%s: games used = %d, want %d", label, got.GamesUsed, want.GamesUsed)
	}
	if len(got.Ratings) != len(want.Ratings) {
		t.Fatalf("%s: rating count = %d, want %d", label, len(got.Ratings), len(want.Ratings))
	}
	for id, value := range want.Ratings {
		if got.Ratings[id] != value {
			t.Fatalf("%s: team %d rating = %.17g, want %.17g (bit-identical solve required)",
				label, id, got.Ratings[id], value)
		}
		if got.Ranks[id] != want.Ranks[id] {
			t.Fatalf("%s: team %d rank = %d, want %d", label, id, got.Ranks[id], want.Ranks[id])
		}
		if got.Display[id] != want.Display[id] {
			t.Fatalf("%s: team %d display = %.17g, want %.17g", label, id, got.Display[id], want.Display[id])
		}
	}
}

// narrowHistory builds the same-season-only inputs a window solve consumes:
// the stamped season's membership and game rows.
func narrowHistory(season int64, world History) History {
	return History{
		Membership: Membership{season: world.Membership[season]},
		Games:      map[int64][]Game{season: world.Games[season]},
	}
}

func TestPreparedPriorMatchesOneShot(t *testing.T) {
	t.Parallel()
	ids := []int64{1, 2, 3, 4}
	const warmUp, target = int64(2021), int64(2024)
	world := multiSeasonWorld(target, ids)
	field := fieldOf(ids...)
	cutoffs := []time.Time{
		time.Date(2024, time.October, 1, 0, 0, 0, 0, time.UTC),
		time.Date(2024, time.November, 15, 5, 0, 0, 0, time.UTC),
		time.Date(2024, time.December, 10, 5, 0, 0, 0, time.UTC),
	}

	prepared, err := Prepare(target, warmUp, world)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if prepared.Season() != target {
		t.Fatalf("stamped season = %d, want %d", prepared.Season(), target)
	}
	// Narrow same-season inputs must suffice for the per-window solve.
	narrow := narrowHistory(target, world)
	for _, cutoff := range cutoffs {
		oneShot, err := Compute(field, target, cutoff, warmUp, world)
		if err != nil {
			t.Fatalf("one-shot Compute at %s: %v", cutoff, err)
		}
		reused, err := ComputeWithPrior(prepared, field, cutoff, narrow)
		if err != nil {
			t.Fatalf("ComputeWithPrior at %s: %v", cutoff, err)
		}
		assertRatingsEqual(t, "prepared vs one-shot at "+cutoff.Format(time.RFC3339), reused, oneShot)
	}
}

func TestPreparedPriorReuseUnaffectedByWindowOrder(t *testing.T) {
	t.Parallel()
	ids := []int64{1, 2, 3, 4}
	const warmUp, target = int64(2021), int64(2024)
	world := multiSeasonWorld(target, ids)
	field := fieldOf(ids...)
	narrow := narrowHistory(target, world)
	early := time.Date(2024, time.September, 10, 0, 0, 0, 0, time.UTC)
	late := time.Date(2024, time.November, 30, 5, 0, 0, 0, time.UTC)

	oneShotEarly, err := Compute(field, target, early, warmUp, world)
	if err != nil {
		t.Fatalf("one-shot early: %v", err)
	}
	oneShotLate, err := Compute(field, target, late, warmUp, world)
	if err != nil {
		t.Fatalf("one-shot late: %v", err)
	}
	if oneShotLate.GamesUsed <= oneShotEarly.GamesUsed {
		t.Fatalf("fixture broken: late window must use more games (%d vs %d)",
			oneShotLate.GamesUsed, oneShotEarly.GamesUsed)
	}

	prepared, err := Prepare(target, warmUp, world)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	// Out of order: late window first, then the early window, then late
	// again. Every solve must match its one-shot result, and the early
	// solve must not restrict the later one.
	lateFirst, err := ComputeWithPrior(prepared, field, late, narrow)
	if err != nil {
		t.Fatalf("late first: %v", err)
	}
	assertRatingsEqual(t, "late window solved first", lateFirst, oneShotLate)

	earlySecond, err := ComputeWithPrior(prepared, field, early, narrow)
	if err != nil {
		t.Fatalf("early second: %v", err)
	}
	assertRatingsEqual(t, "early window after late window", earlySecond, oneShotEarly)

	lateAgain, err := ComputeWithPrior(prepared, field, late, narrow)
	if err != nil {
		t.Fatalf("late again: %v", err)
	}
	assertRatingsEqual(t, "late window re-solved", lateAgain, oneShotLate)
}

func TestPreparedPriorStaysImmutableAcrossWindows(t *testing.T) {
	t.Parallel()
	ids := []int64{1, 2, 3, 4}
	const warmUp, target = int64(2021), int64(2024)
	world := multiSeasonWorld(target, ids)
	field := fieldOf(ids...)
	narrow := narrowHistory(target, world)
	cutoff := time.Date(2024, time.October, 20, 0, 0, 0, 0, time.UTC)

	prepared, err := Prepare(target, warmUp, world)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	// Freeze the chain: every field, every value.
	snapshot := make(map[int64]float64, len(prepared.priors))
	for id, value := range prepared.priors {
		snapshot[id] = value
	}

	first, err := ComputeWithPrior(prepared, field, cutoff, narrow)
	if err != nil {
		t.Fatalf("first solve: %v", err)
	}
	if len(prepared.priors) != len(snapshot) {
		t.Fatalf("chain size changed: %d, want %d", len(prepared.priors), len(snapshot))
	}
	for id, value := range snapshot {
		if prepared.priors[id] != value {
			t.Fatalf("prior %d mutated by a window solve", id)
		}
	}
	// A caller mutating one solve's output must not leak into the chain or
	// the next solve.
	for id, value := range first.Ratings {
		first.Ratings[id] = -1000
		_ = value
	}
	second, err := ComputeWithPrior(prepared, field, cutoff, narrow)
	if err != nil {
		t.Fatalf("second solve: %v", err)
	}
	for id, value := range snapshot {
		if prepared.priors[id] != value {
			t.Fatalf("prior %d mutated between solves", id)
		}
	}
	if second.Ratings[ids[0]] == first.Ratings[ids[0]] {
		t.Fatal("second solve must not inherit the mutated output")
	}
}

func TestComputeWithPriorFailsClosed(t *testing.T) {
	t.Parallel()
	ids := []int64{1, 2, 3, 4}
	const warmUp, target = int64(2017), int64(2020)
	world := multiSeasonWorld(target, ids)
	field := fieldOf(ids...)
	prepared, err := Prepare(target, warmUp, world)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}

	// Nil prior.
	if _, err := ComputeWithPrior(nil, field, time.Now(), world); err == nil {
		t.Fatal("nil prior must fail")
	}
	// Zero cutoff.
	zero := time.Time{}
	narrow := narrowHistory(target, world)
	if _, err := ComputeWithPrior(prepared, field, zero, narrow); err == nil ||
		err.Error() != "marginrating: cutoff must be a nonzero instant" {
		t.Fatalf("zero cutoff must fail with the pinned message, got %v", err)
	}
	// Cutoff before the previous-season prior event time.
	if _, err := ComputeWithPrior(prepared, field, PriorCutoff(target-1).Add(-time.Minute), narrow); err == nil ||
		err.Error() != "marginrating: cutoff precedes the previous-season prior" {
		t.Fatalf("early cutoff must fail with the pinned message, got %v", err)
	}
	// Leakage guard: rows of another season stored under the stamped
	// season's key fail closed instead of silently donating.
	wrongSeason := History{
		Membership: Membership{target: world.Membership[target]},
		Games:      map[int64][]Game{target: world.Games[target-1]},
	}
	cutoff := time.Date(2020, time.October, 1, 0, 0, 0, 0, time.UTC)
	if _, err := ComputeWithPrior(prepared, field, cutoff, wrongSeason); err == nil ||
		!strings.Contains(err.Error(), "stored under season") {
		t.Fatalf("foreign-season rows must fail closed, got %v", err)
	}
	// Missing same-season membership.
	if _, err := ComputeWithPrior(prepared, field, cutoff,
		History{Membership: Membership{}, Games: map[int64][]Game{target: {}}}); err == nil {
		t.Fatal("missing membership must fail closed")
	}
	// A warm-up-season prior has no chain, but its solve still works and
	// matches the one-shot path.
	warmUpPrior, err := Prepare(warmUp, warmUp, world)
	if err != nil {
		t.Fatalf("Prepare warm-up: %v", err)
	}
	warmUpField := fieldOf(ids...)
	oneShot, err := Compute(warmUpField, warmUp, cutoff, warmUp, world)
	if err != nil {
		t.Fatalf("one-shot warm-up: %v", err)
	}
	reused, err := ComputeWithPrior(warmUpPrior, warmUpField, cutoff, narrowHistory(warmUp, world))
	if err != nil {
		t.Fatalf("warm-up reuse: %v", err)
	}
	assertRatingsEqual(t, "warm-up prepared vs one-shot", reused, oneShot)
}

func TestPrepareFailsClosedOnMissingPriorHistory(t *testing.T) {
	t.Parallel()
	const target = int64(2024)
	world := History{
		Membership: Membership{target: {1: true, 2: true}},
		Games:      map[int64][]Game{target: {}},
	}
	if _, err := Prepare(target, 2021, world); err == nil ||
		!strings.Contains(err.Error(), "missing or empty division membership") {
		t.Fatalf("missing prior-season membership must fail closed, got %v", err)
	}
	// An entry with an empty membership map also fails closed.
	empty := History{
		Membership: Membership{2021: {}, 2022: {1: true, 2: true}, 2023: {1: true, 2: true}, 2024: {1: true, 2: true}},
		Games:      map[int64][]Game{2021: {}, 2022: {}, 2023: {}, 2024: {}},
	}
	if _, err := Prepare(target, 2021, empty); err == nil ||
		!strings.Contains(err.Error(), "missing or empty division membership") {
		t.Fatalf("empty prior-season membership must fail closed, got %v", err)
	}
	// The warm-up chain needs game history entries too.
	noGames := History{
		Membership: Membership{2021: {1: true, 2: true}, 2022: {1: true, 2: true},
			2023: {1: true, 2: true}, 2024: {1: true, 2: true}},
		Games: map[int64][]Game{2022: {}, 2023: {}, 2024: {}},
	}
	if _, err := Prepare(target, 2021, noGames); err == nil ||
		!strings.Contains(err.Error(), "missing game history") {
		t.Fatalf("missing prior-season games must fail closed, got %v", err)
	}
}

// TestPreparedPriorMatchesOneShotAcrossLongChain asserts prepared-vs-one-shot
// equivalence over realistic-scale chains, including the full 2004 warm-up
// through the 2024 field (a 20-season recursion), at realistic team and game
// counts.
func TestPreparedPriorMatchesOneShotAcrossLongChain(t *testing.T) {
	t.Parallel()
	for _, target := range []int64{2010, 2024} {
		field, history := benchWorld(target)
		prepared, err := Prepare(target, benchWarmUp, history)
		if err != nil {
			t.Fatalf("Prepare(%d): %v", target, err)
		}
		narrow := History{
			Membership: Membership{target: history.Membership[target]},
			Games:      map[int64][]Game{target: history.Games[target]},
		}
		cutoff := time.Date(int(target), time.November, 16, 0, 0, 0, 0, time.UTC)
		oneShot, err := Compute(field, target, cutoff, benchWarmUp, history)
		if err != nil {
			t.Fatalf("one-shot Compute(%d): %v", target, err)
		}
		reused, err := ComputeWithPrior(prepared, field, cutoff, narrow)
		if err != nil {
			t.Fatalf("ComputeWithPrior(%d): %v", target, err)
		}
		assertRatingsEqual(t, "long chain prepared vs one-shot", reused, oneShot)
	}
}

func TestComputeWithPriorThroughIncludesCutoffCohort(t *testing.T) {
	t.Parallel()
	ids := []int64{1, 2, 3, 4}
	const warmUp, target = int64(2021), int64(2024)
	world := multiSeasonWorld(target, ids)
	field := fieldOf(ids...)

	// The latest window's cutoff is a stored kickoff shared by plural games:
	// append two games at exactly that instant.
	cutoff := time.Date(2024, time.November, 30, 5, 0, 0, 0, time.UTC)
	withCohort := world
	withCohort.Games = map[int64][]Game{}
	for season, games := range world.Games {
		withCohort.Games[season] = append([]Game(nil), games...)
	}
	withCohort.Games[target] = append(withCohort.Games[target],
		game(target, cutoff, ids[0], 35, ids[2], 21),
		game(target, cutoff, ids[1], 28, ids[3], 24),
	)
	narrowCohort := narrowHistory(target, withCohort)
	narrowCohort.Games[target] = withCohort.Games[target]

	prepared, err := Prepare(target, warmUp, withCohort)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}

	strict, err := ComputeWithPrior(prepared, field, cutoff, narrowCohort)
	if err != nil {
		t.Fatalf("strict solve: %v", err)
	}
	through, err := ComputeWithPriorThrough(prepared, field, cutoff, narrowCohort)
	if err != nil {
		t.Fatalf("through solve: %v", err)
	}
	if through.GamesUsed != strict.GamesUsed+2 {
		t.Fatalf("through solve used %d games, want %d (strict %d + the tied cohort)",
			through.GamesUsed, strict.GamesUsed+2, strict.GamesUsed)
	}
	// The boundary games carry full weight, so they must move the ratings
	// relative to the strict solve.
	if strict.Ratings[ids[0]] == through.Ratings[ids[0]] {
		t.Fatal("cutoff-cohort games did not change the ratings")
	}
}
