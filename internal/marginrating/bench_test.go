package marginrating

import (
	"testing"
	"time"
)

// benchWorld generates a deterministic synthetic FBS world for benchmarks:
// teamCount teams, all FBS in every season of [benchWarmUp, anchor], with
// gamesPerSeason donor games per season on kickoffs spread across the
// season (never at or after the season's own prior cutoff, so the full
// recursion is exercised). The generator is a fixed-seed LCG, so results
// are reproducible across runs.
//
// Realistic scale: 136 FBS teams and ~700 usable FBS-vs-FBS donor games per
// season (a full season incl. conference championships and bowls).
func benchWorld(anchor int64) ([]FieldTeam, History) {
	warmUp := benchWarmUp
	teamCount := benchTeams
	gamesPerSeason := benchGamesPerSeason
	state := uint64(0x9e3779b97f4a7c15)
	next := func() uint64 {
		state = state*6364136223846793005 + 1442695040888963407
		return state >> 33
	}

	ids := make([]int64, teamCount)
	field := make([]FieldTeam, teamCount)
	for i := range ids {
		ids[i] = int64(i + 1)
		field[i] = FieldTeam{ID: ids[i]}
	}

	membership := Membership{}
	games := map[int64][]Game{}
	for season := warmUp; season <= anchor; season++ {
		teams := make(map[int64]bool, teamCount)
		for _, id := range ids {
			teams[id] = true
		}
		membership[season] = teams
		seasonGames := make([]Game, 0, gamesPerSeason)
		august := time.Date(int(season), time.August, 30, 0, 0, 0, 0, time.UTC)
		for i := 0; i < gamesPerSeason; i++ {
			home := ids[next()%uint64(teamCount)]
			away := ids[next()%uint64(teamCount)]
			if away == home {
				away = ids[(home-1+1)%int64(teamCount)]
			}
			// Margin in [-31, 31], never zero; scores stay non-negative.
			margin := int64(next()%63) - 31
			if margin == 0 {
				margin = 7
			}
			base := int64(3 + next()%35)
			homeScore, awayScore := base, base
			if margin > 0 {
				homeScore = base + margin
			} else {
				awayScore = base - margin
			}
			kickoff := august.Add(time.Duration(next()%140)*24*time.Hour +
				time.Duration(next()%12)*time.Hour)
			seasonGames = append(seasonGames, Game{
				Season:    season,
				StartTime: kickoff,
				HomeID:    home,
				HomeScore: homeScore,
				AwayID:    away,
				AwayScore: awayScore,
				Neutral:   next()%4 == 0,
			})
		}
		games[season] = seasonGames
	}
	return field, fullHistory(warmUp, anchor, membership, games)
}

// benchScale pins the realistic benchmark scale: the 2024 FBS field, ~700
// donor games per season, and the documented 2004 warm-up (a 20-season
// prior chain).
const (
	benchTeams          = 136
	benchGamesPerSeason = 700
	benchWarmUp         = int64(2004)
	benchTarget         = int64(2024)
)

// benchTargetCutoff returns a realistic mid-November window cutoff.
func benchTargetCutoff() time.Time {
	return time.Date(2024, time.November, 16, 0, 0, 0, 0, time.UTC)
}

// BenchmarkPrepareColdChain measures the full cold preparation of a 20+
// season prior chain (2024 field, 2004 warm-up): ~20 small solves over ~700
// games each. This is the one-time cost per target season per run.
func BenchmarkPrepareColdChain(b *testing.B) {
	field, history := benchWorld(benchTarget)
	_ = field
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		prior, err := Prepare(benchTarget, benchWarmUp, history)
		if err != nil {
			b.Fatalf("Prepare: %v", err)
		}
		if prior.Season() != benchTarget {
			b.Fatalf("stamped season = %d", prior.Season())
		}
	}
}

// BenchmarkComputeTargetSeasonOneShot measures the convenience one-shot
// path (cold preparation plus one window solve) for a realistic target
// season. It is the per-run cost of a manifest that visits one window of
// the season.
func BenchmarkComputeTargetSeasonOneShot(b *testing.B) {
	field, history := benchWorld(benchTarget)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := Compute(field, benchTarget, benchTargetCutoff(), benchWarmUp, history); err != nil {
			b.Fatalf("Compute: %v", err)
		}
	}
}

// BenchmarkComputeTargetSeasonWithPrior measures the marginal per-window
// cost after the cold chain is already prepared: one 136-team solve over
// the same-season games before the cutoff. This is what each additional
// window of the same season adds, in any order.
func BenchmarkComputeTargetSeasonWithPrior(b *testing.B) {
	field, history := benchWorld(benchTarget)
	prior, err := Prepare(benchTarget, benchWarmUp, history)
	if err != nil {
		b.Fatalf("Prepare: %v", err)
	}
	narrow := History{
		Membership: Membership{benchTarget: history.Membership[benchTarget]},
		Games:      map[int64][]Game{benchTarget: history.Games[benchTarget]},
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := ComputeWithPrior(prior, field, benchTargetCutoff(), narrow); err != nil {
			b.Fatalf("ComputeWithPrior: %v", err)
		}
	}
}

// BenchmarkFourWindowsWithOnePreparedPrior measures a realistic comparison
// run's candidate side for one season: the cold preparation once, then four
// window solves (weeks 4, 8, 12, 14) sharing the exact same prepared prior,
// in manifest order.
func BenchmarkFourWindowsWithOnePreparedPrior(b *testing.B) {
	field, history := benchWorld(benchTarget)
	cutoffs := []time.Time{
		time.Date(2024, time.September, 28, 0, 0, 0, 0, time.UTC),
		time.Date(2024, time.October, 26, 0, 0, 0, 0, time.UTC),
		time.Date(2024, time.November, 16, 0, 0, 0, 0, time.UTC),
		time.Date(2024, time.December, 7, 0, 0, 0, 0, time.UTC),
	}
	narrow := History{
		Membership: Membership{benchTarget: history.Membership[benchTarget]},
		Games:      map[int64][]Game{benchTarget: history.Games[benchTarget]},
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		prior, err := Prepare(benchTarget, benchWarmUp, history)
		if err != nil {
			b.Fatalf("Prepare: %v", err)
		}
		for _, cutoff := range cutoffs {
			if _, err := ComputeWithPrior(prior, field, cutoff, narrow); err != nil {
				b.Fatalf("ComputeWithPrior: %v", err)
			}
		}
	}
}
