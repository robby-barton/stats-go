package marginrating

import (
	"math"
	"testing"
	"time"
)

// fieldOf builds a rating field from IDs.
func fieldOf(ids ...int64) []FieldTeam {
	field := make([]FieldTeam, 0, len(ids))
	for _, id := range ids {
		field = append(field, FieldTeam{ID: id})
	}
	return field
}

// fullHistory builds a History with explicit (possibly empty) entries for
// every season in [warmUp, anchor], per the package contract.
func fullHistory(warmUp, anchor int64, membership Membership, games map[int64][]Game) History {
	history := History{Membership: Membership{}, Games: map[int64][]Game{}}
	for season := warmUp; season <= anchor; season++ {
		teams, ok := membership[season]
		if !ok {
			teams = map[int64]bool{}
		}
		history.Membership[season] = teams
		history.Games[season] = games[season]
	}
	return history
}

// historyOf builds a synthetic world over seasons [2023, 2024]: every listed
// team is FBS in both seasons unless membershipOverride says otherwise. The
// warm-up for such a world is 2023.
func historyOf(ids []int64, games []Game, membershipOverride Membership) History {
	const season = int64(2024)
	membership := Membership{}
	for _, s := range []int64{season - 1, season} {
		teams := map[int64]bool{}
		for _, id := range ids {
			teams[id] = true
		}
		membership[s] = teams
	}
	for seasonKey, teams := range membershipOverride {
		membership[seasonKey] = teams
	}
	bySeason := map[int64][]Game{season - 1: {}, season: {}}
	for _, g := range games {
		bySeason[g.Season] = append(bySeason[g.Season], g)
	}
	return fullHistory(season-1, season, membership, bySeason)
}

// game builds a regular-season game; neutral is set by the caller.
func game(season int64, at time.Time, home, homeScore, away, awayScore int64) Game {
	return Game{Season: season, StartTime: at, HomeID: home, HomeScore: homeScore, AwayID: away, AwayScore: awayScore}
}

// expectedTwoTeamGap is the closed-form solution of the two-team, zero-prior,
// single-game system: r_home - r_away = 2*w*y/(3+2*w). It derives the gap
// analytically from the objective, independently of the solver.
func expectedTwoTeamGap(cutoff, kickoff time.Time, target float64) float64 {
	w := gameWeight(Game{StartTime: kickoff}, cutoff)
	return 2 * w * target / (PriorWeight + 2*w)
}

// gapOf computes the rating gap of a one-game world with the given target,
// warm-up 2023.
func gapOf(t *testing.T, neutral bool, g Game, field []int64, cutoff time.Time) float64 {
	t.Helper()
	g.Neutral = neutral
	history := historyOf(field, []Game{g}, nil)
	rating, err := Compute(fieldOf(field...), 2024, cutoff, 2023, history)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	return rating.Ratings[field[0]] - rating.Ratings[field[1]]
}

func TestRateTwoTeamSingleGame(t *testing.T) {
	t.Parallel()
	// One neutral-site game, zero priors, zero age. The closed-form solution
	// of the two-team system is r_home - r_away = 2*w*y/(3+2*w) with y the
	// 10-point margin.
	cutoff := time.Date(2024, time.October, 1, 0, 0, 0, 0, time.UTC)
	kickoff := cutoff.Add(-time.Hour)
	g := game(2024, kickoff, 1, 17, 2, 7)

	history := historyOf([]int64{1, 2}, []Game{g}, nil)
	history.Games[2024][0].Neutral = true
	rating, err := Compute(fieldOf(1, 2), 2024, cutoff, 2023, history)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if rating.GamesUsed != 1 {
		t.Fatalf("GamesUsed = %d, want 1", rating.GamesUsed)
	}
	want := expectedTwoTeamGap(cutoff, kickoff, 10)
	if got := rating.Ratings[1] - rating.Ratings[2]; math.Abs(got-want) > 1e-9 {
		t.Fatalf("rating gap = %v, want %v", got, want)
	}
	if got := rating.Ratings[1]; math.Abs(got-want/2) > 1e-9 {
		t.Fatalf("home rating = %v, want %v", got, want/2)
	}
	if got := rating.Ratings[2]; math.Abs(got+want/2) > 1e-9 {
		t.Fatalf("away rating = %v, want %v", got, -want/2)
	}
	if rating.Ranks[1] != 1 || rating.Ranks[2] != 2 {
		t.Fatalf("ranks = %d/%d, want 1/2", rating.Ranks[1], rating.Ranks[2])
	}
	// Display scores of a two-team field are complementary sigmoids.
	d := sigmoid(DisplaySlope * want)
	if math.Abs(rating.Display[1]-d) > 1e-9 || math.Abs(rating.Display[2]-(1-d)) > 1e-9 {
		t.Fatalf("display = %v/%v, want %v/%v", rating.Display[1], rating.Display[2], d, 1-d)
	}
}

func TestRateHomeFieldAllowanceOnlyNonNeutral(t *testing.T) {
	t.Parallel()
	cutoff := time.Date(2024, time.October, 1, 0, 0, 0, 0, time.UTC)
	kickoff := cutoff.Add(-time.Hour)
	g := game(2024, kickoff, 1, 10, 2, 0)

	neutralGap := gapOf(t, true, g, []int64{1, 2}, cutoff)
	homeGap := gapOf(t, false, g, []int64{1, 2}, cutoff)
	if math.Abs(neutralGap-expectedTwoTeamGap(cutoff, kickoff, 10)) > 1e-9 {
		t.Fatalf("neutral gap = %v, want the unadjusted closed form", neutralGap)
	}
	if math.Abs(homeGap-expectedTwoTeamGap(cutoff, kickoff, 10-HomeFieldPoints)) > 1e-9 {
		t.Fatalf("home gap = %v, want the margin minus %v closed form", homeGap, HomeFieldPoints)
	}
}

func TestRateClipsLargeMargins(t *testing.T) {
	t.Parallel()
	cutoff := time.Date(2024, time.October, 1, 0, 0, 0, 0, time.UTC)
	kickoff := cutoff.Add(-time.Hour)
	blowout := game(2024, kickoff, 1, 70, 2, 0)
	exact := game(2024, kickoff, 1, 35, 2, 0)

	blowoutGap := gapOf(t, true, blowout, []int64{1, 2}, cutoff)
	exactGap := gapOf(t, true, exact, []int64{1, 2}, cutoff)
	if blowoutGap != exactGap {
		t.Fatalf("70-point margin gap %v differs from the 35-point gap %v", blowoutGap, exactGap)
	}
	if math.Abs(blowoutGap-expectedTwoTeamGap(cutoff, kickoff, MarginClip)) > 1e-9 {
		t.Fatalf("clipped gap = %v, want the %v-point closed form", blowoutGap, MarginClip)
	}
}

func TestRateRecencyWeightHalvesAtHalfLife(t *testing.T) {
	t.Parallel()
	cutoff := time.Date(2024, time.October, 1, 0, 0, 0, 0, time.UTC)
	fresh := cutoff.Add(-time.Hour)
	old := cutoff.Add(-time.Duration(RecencyHalfLifeDays*24) * time.Hour)
	g := game(2024, fresh, 1, 10, 2, 0)

	freshGap := gapOf(t, true, g, []int64{1, 2}, cutoff)
	if math.Abs(freshGap-expectedTwoTeamGap(cutoff, fresh, 10)) > 1e-9 {
		t.Fatalf("fresh gap = %v, want the w~1 closed form", freshGap)
	}
	agedGame := game(2024, old, 1, 10, 2, 0)
	agedGap := gapOf(t, true, agedGame, []int64{1, 2}, cutoff)
	// A half-life-old game has w = 0.5 exactly: gap = 2*0.5*10/(3+1) = 2.5.
	if math.Abs(agedGap-2.5) > 1e-9 {
		t.Fatalf("aged gap = %v, want 2.5", agedGap)
	}
}

func TestRatePriorPullFromEndRating(t *testing.T) {
	t.Parallel()
	// The warm-up game affects 2024 only through the prior, even when both
	// teams return. No 2024 games means 2024 anchors exactly at 70% of 2023.
	priorKickoff := PriorCutoff(2023).Add(-time.Hour)
	history := historyOf([]int64{1, 2, 3}, []Game{
		game(2023, priorKickoff, 1, 17, 3, 7),
	}, nil)
	history.Games[2023][0].Neutral = true

	cutoff := time.Date(2024, time.October, 1, 0, 0, 0, 0, time.UTC)
	rating, err := Compute(fieldOf(1, 2, 3), 2024, cutoff, 2023, history)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if rating.GamesUsed != 0 {
		t.Fatalf("GamesUsed = %d, want 0 (prior-season data must not be fit again)", rating.GamesUsed)
	}
	w := gameWeight(Game{StartTime: priorKickoff}, PriorCutoff(2023))
	end := gameTarget(history.Games[2023][0]) * w / 2 / (1.5 + w) // r1 = -r3 = gap/2
	if math.Abs(rating.Ratings[1]-PriorPull*end) > 1e-9 {
		t.Fatalf("team 1 = %v, want %v", rating.Ratings[1], PriorPull*end)
	}
	if rating.Ratings[2] != 0 {
		t.Fatalf("team 2 = %v, want 0", rating.Ratings[2])
	}
}

func TestRatePromotedNewcomerShrinksToZero(t *testing.T) {
	t.Parallel()
	// Team 3 was not FBS in the prior season, so it has no prior: with no
	// current-season games it shrinks to zero while returning teams carry
	// 0.70 of their end ratings.
	priorKickoff := PriorCutoff(2023).Add(-time.Hour)
	history := historyOf([]int64{1, 2, 3}, []Game{
		game(2023, priorKickoff, 1, 17, 2, 7),
	}, Membership{2023: {1: true, 2: true}, 2024: {1: true, 2: true, 3: true}})
	history.Games[2023][0].Neutral = true

	cutoff := time.Date(2024, time.October, 1, 0, 0, 0, 0, time.UTC)
	rating, err := Compute(fieldOf(1, 2, 3), 2024, cutoff, 2023, history)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if rating.Ratings[3] != 0 {
		t.Fatalf("promoted newcomer rating = %v, want 0", rating.Ratings[3])
	}
	// Team 2 carries a negative prior from its 2023 loss, so the zero-prior
	// newcomer outranks it: 1 > 3 (=0) > 2.
	if rating.Ranks[1] != 1 || rating.Ranks[3] != 2 || rating.Ranks[2] != 3 {
		t.Fatalf("ranks = %d/%d/%d, want 1/2/3", rating.Ranks[1], rating.Ranks[3], rating.Ranks[2])
	}
	if !(rating.Ratings[1] > 0 && rating.Ratings[2] < 0) {
		t.Fatalf("prior signs wrong: %v/%v", rating.Ratings[1], rating.Ratings[2])
	}
}

func TestPriorCutoffExcludesLaterRows(t *testing.T) {
	t.Parallel()
	// A season-2023 row dated after the January 31, 2024 08:00 Eastern prior
	// instant must not feed the 2023 end rating. The late game involves
	// team 3, which is outside the 2024 field, so the late row cannot reach
	// the 2024 solve through the data terms either: with correct exclusion
	// the whole prior chain stays at zero.
	history := historyOf([]int64{1, 2, 3}, []Game{
		game(2023, PriorCutoff(2023).Add(time.Minute), 1, 100, 3, 0),
	}, Membership{2023: {1: true, 2: true, 3: true}, 2024: {1: true, 2: true}})

	cutoff := time.Date(2024, time.October, 1, 0, 0, 0, 0, time.UTC)
	rating, err := Compute(fieldOf(1, 2), 2024, cutoff, 2023, history)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if rating.Ratings[1] != 0 || rating.Ratings[2] != 0 {
		t.Fatalf("late rows leaked into the prior: %v/%v", rating.Ratings[1], rating.Ratings[2])
	}
}

func TestComputeIgnoresFutureGames(t *testing.T) {
	t.Parallel()
	cutoff := time.Date(2024, time.October, 1, 0, 0, 0, 0, time.UTC)
	base := historyOf([]int64{1, 2}, []Game{
		game(2024, cutoff.Add(-24*time.Hour), 1, 21, 2, 14),
	}, nil)
	base.Games[2024][0].Neutral = true
	withFuture := historyOf([]int64{1, 2}, []Game{
		game(2024, cutoff.Add(-24*time.Hour), 1, 21, 2, 14),
		game(2024, cutoff.Add(time.Hour), 1, 3, 2, 45),
	}, nil)
	for i := range withFuture.Games[2024] {
		withFuture.Games[2024][i].Neutral = true
	}

	before, err := Compute(fieldOf(1, 2), 2024, cutoff, 2023, base)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	after, err := Compute(fieldOf(1, 2), 2024, cutoff, 2023, withFuture)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if before.GamesUsed != 1 || after.GamesUsed != 1 {
		t.Fatalf("future leakage: GamesUsed %d -> %d", before.GamesUsed, after.GamesUsed)
	}
	if before.Ratings[1] != after.Ratings[1] || before.Ratings[2] != after.Ratings[2] {
		t.Fatalf("future games changed the rating: %v vs %v", before.Ratings, after.Ratings)
	}
}

func TestComputeCutoffIsStrictlyExclusive(t *testing.T) {
	t.Parallel()
	// A game kicking off exactly at the cutoff is excluded (strictly
	// kickoff < cutoff); this is transparent against the incumbent's
	// inclusive start_time <= cutoff window.
	cutoff := time.Date(2024, time.October, 1, 12, 0, 0, 0, time.UTC)
	history := historyOf([]int64{1, 2}, []Game{
		game(2024, cutoff, 1, 50, 2, 0),
	}, nil)
	rating, err := Compute(fieldOf(1, 2), 2024, cutoff, 2023, history)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if rating.GamesUsed != 0 || rating.Ratings[1] != 0 {
		t.Fatalf("cutoff-instant game donated: used=%d r=%v", rating.GamesUsed, rating.Ratings[1])
	}
}

func TestComputeDeterministicUnderShuffledInput(t *testing.T) {
	t.Parallel()
	cutoff := time.Date(2024, time.October, 1, 0, 0, 0, 0, time.UTC)
	games := []Game{
		game(2024, cutoff.Add(-240*time.Hour), 1, 31, 2, 10),
		game(2024, cutoff.Add(-120*time.Hour), 2, 24, 3, 17),
		game(2024, cutoff.Add(-48*time.Hour), 3, 21, 1, 20),
		game(2023, cutoff.Add(-365*24*time.Hour), 1, 28, 3, 21),
		game(2023, cutoff.Add(-400*24*time.Hour), 2, 15, 3, 14),
	}
	for i := range games {
		games[i].Neutral = true
	}
	shuffled := []Game{games[4], games[0], games[3], games[2], games[1]}

	run := func(rows []Game) *Rating {
		history := historyOf([]int64{1, 2, 3}, nil, nil)
		bySeason := map[int64][]Game{2023: {}, 2024: {}}
		for _, g := range rows {
			bySeason[g.Season] = append(bySeason[g.Season], g)
		}
		history.Games = bySeason
		rating, err := Compute(fieldOf(3, 1, 2), 2024, cutoff, 2023, history)
		if err != nil {
			t.Fatalf("Compute: %v", err)
		}
		return rating
	}
	first, second := run(games), run(shuffled)
	for _, id := range first.Field {
		if first.Ratings[id] != second.Ratings[id] {
			t.Fatalf("rating for %d not deterministic: %v vs %v", id, first.Ratings[id], second.Ratings[id])
		}
		if first.Ranks[id] != second.Ranks[id] || first.Display[id] != second.Display[id] {
			t.Fatalf("derived metrics for %d not deterministic", id)
		}
	}
}

func TestComputeDonorEligibilityUsesOwnSeasonMembership(t *testing.T) {
	t.Parallel()
	cutoff := time.Date(2024, time.October, 1, 0, 0, 0, 0, time.UTC)
	kickoff := cutoff.Add(-24 * time.Hour)
	// Team 3 was FCS in 2024, so the 2024 game vs team 3 must not donate even
	// though team 3 sits in the field; the 2023 game (team 3 FBS then) can
	// affect ratings through the prior only.
	history := historyOf([]int64{1, 2, 3}, []Game{
		game(2024, kickoff, 1, 50, 3, 0),
		game(2023, cutoff.Add(-365*24*time.Hour), 1, 21, 3, 14),
	}, Membership{2024: {1: true, 2: true, 3: false}, 2023: {1: true, 2: true, 3: true}})
	for season := range history.Games {
		for i := range history.Games[season] {
			history.Games[season][i].Neutral = true
		}
	}

	rating, err := Compute(fieldOf(1, 2, 3), 2024, cutoff, 2023, history)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if rating.GamesUsed != 0 || rating.Ratings[1] <= 0 || rating.Ratings[3] >= 0 {
		t.Fatalf("expected ratings driven only by the 2023 prior: %+v", rating)
	}
}

func TestComputeExcludesGamesOutsideRatedField(t *testing.T) {
	t.Parallel()
	cutoff := time.Date(2024, time.October, 1, 0, 0, 0, 0, time.UTC)
	kickoff := cutoff.Add(-24 * time.Hour)
	// Team 4 is FBS in both seasons but is not part of the rated field: its
	// games donate nothing, and the field teams' ratings are unaffected by it.
	history := historyOf([]int64{1, 2, 4}, []Game{
		game(2024, kickoff, 1, 21, 2, 14),
		game(2024, kickoff, 4, 42, 1, 0),
	}, nil)
	for i := range history.Games[2024] {
		history.Games[2024][i].Neutral = true
	}
	rating, err := Compute(fieldOf(1, 2), 2024, cutoff, 2023, history)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if rating.GamesUsed != 1 {
		t.Fatalf("GamesUsed = %d, want 1", rating.GamesUsed)
	}
	want := expectedTwoTeamGap(cutoff, kickoff, 7) // 21-14, neutral
	if math.Abs(rating.Ratings[1]-rating.Ratings[2]-want) > 1e-9 {
		t.Fatalf("gap = %v, want %v", rating.Ratings[1]-rating.Ratings[2], want)
	}
}

func TestComputeRankTiesShareCompetitionRank(t *testing.T) {
	t.Parallel()
	// Exact-tie competition ranking is 1, 1, 3. The solver's floating-point
	// rounding can split perfectly symmetric inputs, so the tie semantics are
	// exercised directly on the ranking function.
	ratings := map[int64]float64{1: 2, 2: 2, 3: 1}
	ranks := competitionRanks([]int64{1, 2, 3}, ratings)
	if ranks[1] != 1 || ranks[2] != 1 {
		t.Fatalf("tied leaders ranks = %d/%d, want 1/1", ranks[1], ranks[2])
	}
	if ranks[3] != 3 {
		t.Fatalf("trailer rank = %d, want 3 (1, 1, 3)", ranks[3])
	}
	single := competitionRanks([]int64{7}, map[int64]float64{7: -0.5})
	if single[7] != 1 {
		t.Fatalf("single-team rank = %d, want 1", single[7])
	}
	// Solver rounding on symmetric inputs stays within a tight band, so
	// bitwise-equal ratings remain the only exact-tie path.
	cutoff := time.Date(2024, time.October, 1, 0, 0, 0, 0, time.UTC)
	kickoff := cutoff.Add(-time.Hour)
	history := historyOf([]int64{1, 2, 3}, []Game{
		game(2024, kickoff, 1, 14, 3, 7),
		game(2024, kickoff, 2, 14, 3, 7),
	}, nil)
	for i := range history.Games[2024] {
		history.Games[2024][i].Neutral = true
	}
	rating, err := Compute(fieldOf(1, 2, 3), 2024, cutoff, 2023, history)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if math.Abs(rating.Ratings[1]-rating.Ratings[2]) > 1e-9 {
		t.Fatalf("symmetric inputs diverged: %v vs %v", rating.Ratings[1], rating.Ratings[2])
	}
}

func TestComputeValidationFailsClosed(t *testing.T) {
	t.Parallel()
	cutoff := time.Date(2024, time.October, 1, 0, 0, 0, 0, time.UTC)
	kickoff := cutoff.Add(-time.Hour)

	cases := []struct {
		name    string
		field   []FieldTeam
		history History
	}{
		{
			name:    "empty field",
			field:   nil,
			history: historyOf([]int64{1}, nil, nil),
		},
		{
			name:    "duplicate field ID",
			field:   fieldOf(1, 1),
			history: historyOf([]int64{1}, nil, nil),
		},
		{
			name:    "zero-zero row",
			field:   fieldOf(1, 2),
			history: historyOf([]int64{1, 2}, []Game{game(2024, kickoff, 1, 0, 2, 0)}, nil),
		},
		{
			name:    "negative score",
			field:   fieldOf(1, 2),
			history: historyOf([]int64{1, 2}, []Game{game(2024, kickoff, 1, 7, 2, -3)}, nil),
		},
		{
			name:    "identical teams",
			field:   fieldOf(1, 2),
			history: historyOf([]int64{1, 2}, []Game{game(2024, kickoff, 1, 7, 1, 3)}, nil),
		},
		{
			name:    "zero start time",
			field:   fieldOf(1, 2),
			history: historyOf([]int64{1, 2}, []Game{game(2024, time.Time{}, 1, 7, 2, 3)}, nil),
		},
		{
			name:  "missing season membership",
			field: fieldOf(1, 2),
			history: fullHistory(2023, 2024, Membership{2024: {1: true, 2: true}},
				map[int64][]Game{2023: {}, 2024: {}}),
		},
		{
			name:  "missing season games entry",
			field: fieldOf(1, 2),
			history: History{
				Membership: Membership{2023: {1: true, 2: true}, 2024: {1: true, 2: true}},
				Games:      map[int64][]Game{2024: {}},
			},
		},
		{
			name:  "game stored under wrong season key",
			field: fieldOf(1, 2),
			history: History{
				Membership: Membership{2023: {1: true, 2: true}, 2024: {1: true, 2: true}},
				Games:      map[int64][]Game{2023: {}, 2024: {game(2023, kickoff, 1, 7, 2, 3)}},
			},
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := Compute(tc.field, 2024, cutoff, 2023, tc.history); err == nil {
				t.Fatalf("expected fail-closed error")
			}
		})
	}
}

func TestSpearman(t *testing.T) {
	t.Parallel()
	perfect := []float64{1, 2, 3, 4, 5}
	if got, err := Spearman(perfect, []float64{10, 20, 30, 40, 50}); err != nil || got != 1 {
		t.Fatalf("Spearman monotone = %v, %v; want 1, nil", got, err)
	}
	if got, err := Spearman(perfect, []float64{50, 40, 30, 20, 10}); err != nil || got != -1 {
		t.Fatalf("Spearman reversed = %v, %v; want -1, nil", got, err)
	}
	// Ties use average ranks: ranks 1, 2.5, 2.5, 4 against 1, 2, 3, 4.
	got, err := Spearman([]float64{5, 3, 3, 1}, []float64{4, 3, 2, 1})
	if err != nil {
		t.Fatalf("Spearman: %v", err)
	}
	want := 0.9486832980505138 // Pearson of average ranks (1, 2.5, 2.5, 4) vs (1, 2, 3, 4)
	if math.Abs(got-want) > 1e-12 {
		t.Fatalf("Spearman ties = %v, want %v", got, want)
	}
	if _, err := Spearman([]float64{1, 1, 1}, []float64{1, 2, 3}); err == nil {
		t.Fatalf("expected error for zero-variance input")
	}
	if _, err := Spearman([]float64{1}, []float64{1}); err == nil {
		t.Fatalf("expected error for single value")
	}
	if _, err := Spearman([]float64{1, 2}, []float64{1}); err == nil {
		t.Fatalf("expected error for length mismatch")
	}
	if got, err := Spearman([]float64{2, 1}, []float64{1, 2}); err != nil || got != -1 {
		t.Fatalf("Spearman swap = %v, %v; want -1, nil", got, err)
	}
}

func TestPriorCutoffIsEasternMorning(t *testing.T) {
	t.Parallel()
	cutoff := PriorCutoff(2023)
	if got := cutoff.Year(); got != 2024 {
		t.Fatalf("year = %d, want 2024", got)
	}
	if cutoff.Month() != time.January || cutoff.Day() != 31 || cutoff.Hour() != 8 {
		t.Fatalf("cutoff = %s, want Jan 31 08:00 Eastern", cutoff)
	}
	_, offset := cutoff.Zone()
	if offset != -5*3600 {
		t.Fatalf("zone offset = %d, want EST (-5h)", offset)
	}
}

func TestComputeFieldSeasonBeforeWarmUpFails(t *testing.T) {
	t.Parallel()
	cutoff := time.Date(2003, time.October, 1, 0, 0, 0, 0, time.UTC)
	empty := History{Membership: Membership{}, Games: map[int64][]Game{}}
	if _, err := Compute(fieldOf(1), 2003, cutoff, 2004, empty); err == nil {
		t.Fatalf("expected error for field season before warm-up")
	}
}
