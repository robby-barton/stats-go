package ranking

import (
	"math"
	"testing"

	"github.com/robby-barton/stats-go/internal/sport"
)

// TestFinalRanking_StrengthSubstitution verifies the opt-in strength
// substitution changes only the 40% strength slot's operand: the raw points
// are min-max normalized over the ranked field, and record (0.45) and SOS
// (0.15) keep their production weights and values.
func TestFinalRanking_StrengthSubstitution(t *testing.T) {
	r := newTestRanker(t, Input{
		Sport: sport.Football,
		// Known raw points: Beta tops the field.
		Strength: map[int64]float64{1: 0.0, 2: 4.0, 3: 1.0},
	})
	teamList := TeamList{
		1: &Team{Name: "Alpha", Record: Record{Record: 1.0}, SOSNorm: 0.2},
		2: &Team{Name: "Beta", Record: Record{Record: 0.5}, SOSNorm: 0.9},
		3: &Team{Name: "Gamma", Record: Record{Record: 0.75}, SOSNorm: 0.4},
	}
	if err := r.strength(teamList); err != nil {
		t.Fatalf("strength: %v", err)
	}
	r.finalRanking(teamList)

	// Alpha: 1.0*0.45 + 0.0*0.40 + 0.2*0.15 = 0.48
	// Beta:  0.5*0.45 + 1.0*0.40 + 0.9*0.15 = 0.76
	// Gamma: 0.75*0.45 + 0.25*0.40 + 0.4*0.15 = 0.4975
	expected := map[int64]float64{1: 0.48, 2: 0.76, 3: 0.4975}
	for id, want := range expected {
		if math.Abs(teamList[id].FinalRaw-want) > 1e-9 {
			t.Errorf("team %d FinalRaw = %f, want %f", id, teamList[id].FinalRaw, want)
		}
	}
	if teamList[2].FinalRank != 1 || teamList[3].FinalRank != 2 || teamList[1].FinalRank != 3 {
		t.Errorf("strength ranks = %d/%d/%d, want 2/3/1",
			teamList[1].FinalRank, teamList[2].FinalRank, teamList[3].FinalRank)
	}
}

// TestFinalRanking_StrengthReplacesNotAddsSRS pins that the substituted
// strength operand replaces the SRS operand wholesale: a preexisting
// SRSNorm is ignored on the strength path.
func TestFinalRanking_StrengthReplacesNotAddsSRS(t *testing.T) {
	r := newTestRanker(t, Input{
		Sport:    sport.Football,
		Strength: map[int64]float64{1: 1.0, 2: 3.0},
	})
	teamList := TeamList{
		1: &Team{Name: "Alpha", Record: Record{Record: 1.0}, SRSNorm: 1.0, SOSNorm: 0.0},
		2: &Team{Name: "Beta", Record: Record{Record: 0.5}, SRSNorm: 0.0, SOSNorm: 0.0},
	}
	if err := r.strength(teamList); err != nil {
		t.Fatalf("strength: %v", err)
	}
	r.finalRanking(teamList)

	// Beta wins the strength slot despite the worse incumbent SRS:
	// Alpha 1.0*0.45 + 0.0*0.40 = 0.45, Beta 0.5*0.45 + 1.0*0.40 = 0.625.
	if teamList[2].FinalRank != 1 {
		t.Errorf("Beta FinalRank = %d, want 1 (strength must replace, not add to, SRS)", teamList[2].FinalRank)
	}
	if math.Abs(teamList[1].FinalRaw-0.45) > 1e-9 || math.Abs(teamList[2].FinalRaw-0.625) > 1e-9 {
		t.Errorf("FinalRaw = %f/%f, want 0.45/0.625", teamList[1].FinalRaw, teamList[2].FinalRaw)
	}
}

// TestStrength_NormalizationRanksAndTies verifies the min-max normalization
// over the ranked field and the competition-rank tie convention.
func TestStrength_NormalizationRanksAndTies(t *testing.T) {
	r := newTestRanker(t, Input{
		Sport: sport.Football,
		// Delta and Gamma are exactly tied.
		Strength: map[int64]float64{1: -2.5, 2: 0.0, 3: 7.5, 4: 7.5},
	})
	teamList := fbsTeamList()
	teamList[4] = &Team{Name: "Delta"}

	if err := r.strength(teamList); err != nil {
		t.Fatalf("strength: %v", err)
	}

	// Range [-2.5, 7.5]: width 10.
	expectedNorm := map[int64]float64{1: 0.0, 2: 0.25, 3: 1.0, 4: 1.0}
	expectedRank := map[int64]int64{1: 4, 2: 3, 3: 1, 4: 1}
	for id, want := range expectedNorm {
		if teamList[id].StrengthNorm != want {
			t.Errorf("team %d StrengthNorm = %f, want %f", id, teamList[id].StrengthNorm, want)
		}
		if teamList[id].StrengthRank != expectedRank[id] {
			t.Errorf("team %d StrengthRank = %d, want %d", id, teamList[id].StrengthRank, expectedRank[id])
		}
	}
}

// TestStrength_DegenerateField verifies the degenerate guard: an all-equal
// field normalizes to zero (never NaN), consistent with the SRS/SOS guards.
func TestStrength_DegenerateField(t *testing.T) {
	r := newTestRanker(t, Input{
		Sport:    sport.Football,
		Strength: map[int64]float64{1: 3.25, 2: 3.25, 3: 3.25, 4: 3.25},
	})
	teamList := fbsTeamList()

	if err := r.strength(teamList); err != nil {
		t.Fatalf("strength: %v", err)
	}
	for id, team := range teamList {
		if math.IsNaN(team.StrengthNorm) || team.StrengthNorm != 0 {
			t.Errorf("team %d StrengthNorm = %f, want 0 (degenerate field)", id, team.StrengthNorm)
		}
		if team.StrengthRank != 1 {
			t.Errorf("team %d StrengthRank = %d, want 1 (all tied)", id, team.StrengthRank)
		}
	}
}

// TestStrength_MissingPointsFailClosed verifies a ranked team without points
// fails closed instead of silently falling back to the incumbent SRS.
func TestStrength_MissingPointsFailClosed(t *testing.T) {
	r := newTestRanker(t, Input{
		Sport:    sport.Football,
		Strength: map[int64]float64{1: 1.0, 2: 2.0}, // team 3 (and 4) missing
	})
	teamList := fbsTeamList()

	err := r.strength(teamList)
	if err == nil || err.Error() == "" {
		t.Fatal("strength with missing points: want an error, got nil")
	}
}

func TestStrength_ExtraTeamFailsClosed(t *testing.T) {
	r := newTestRanker(t, Input{
		Sport:    sport.Football,
		Strength: map[int64]float64{1: 1, 2: 2, 3: 3, 4: 4, 5: 999},
	})
	if err := r.strength(fbsTeamList()); err == nil {
		t.Error("strength accepted points for a team outside the ranking field")
	}
}

// TestStrength_NonFinitePointsFailClosed verifies non-finite points are
// rejected instead of poisoning the composite.
func TestStrength_NonFinitePointsFailClosed(t *testing.T) {
	for name, points := range map[string]map[int64]float64{
		"NaN":  {1: 1.0, 2: 2.0, 3: 3.0, 4: math.NaN()},
		"+Inf": {1: 1.0, 2: 2.0, 3: 3.0, 4: math.Inf(1)},
	} {
		t.Run(name, func(t *testing.T) {
			r := newTestRanker(t, Input{Sport: sport.Football, Strength: points})
			if err := r.strength(fbsTeamList()); err == nil {
				t.Errorf("strength with %s points: want an error, got nil", name)
			}
		})
	}
}

// TestCalculateRanking_StrengthSkipsSRS verifies the full pipeline on the
// opt-in path: the incumbent SRS is not computed at all (SRS fields stay
// zero), the strength slot is populated, and the composite still computes.
func TestCalculateRanking_StrengthSkipsSRS(t *testing.T) {
	r := newTestRanker(t, Input{
		Sport: sport.Football,
		Teams: []TeamInfo{
			{ID: 1, Name: "Alpha", Conf: "SEC", FBS: true},
			{ID: 2, Name: "Beta", Conf: "SEC", FBS: true},
		},
		// A degenerate one-game season's worth of games is unnecessary: with
		// no games, record is the neutral 0.5 and SOS norms to zero.
		Strength: map[int64]float64{1: 10.0, 2: 0.0},
	})

	teamList, err := r.CalculateRanking()
	if err != nil {
		t.Fatalf("CalculateRanking: %v", err)
	}

	alpha, beta := teamList[1], teamList[2]
	if alpha.SRS != 0 || beta.SRS != 0 || alpha.SRSNorm != 0 || beta.SRSRank != 0 {
		t.Errorf("incumbent SRS computed on the strength path: %+v %+v", alpha, beta)
	}
	if alpha.StrengthRank != 1 || beta.StrengthRank != 2 {
		t.Errorf("strength ranks = %d/%d, want 1/2", alpha.StrengthRank, beta.StrengthRank)
	}
	if alpha.StrengthNorm != 1.0 || beta.StrengthNorm != 0.0 {
		t.Errorf("strength norms = %f/%f, want 1/0", alpha.StrengthNorm, beta.StrengthNorm)
	}
	// Alpha: 0.5*0.45 + 1.0*0.40 + 0*0.15 = 0.625; Beta: 0.225.
	if math.Abs(alpha.FinalRaw-0.625) > 1e-9 || math.Abs(beta.FinalRaw-0.225) > 1e-9 {
		t.Errorf("FinalRaw = %f/%f, want 0.625/0.225", alpha.FinalRaw, beta.FinalRaw)
	}
	if alpha.FinalRank != 1 || beta.FinalRank != 2 {
		t.Errorf("FinalRank = %d/%d, want 1/2", alpha.FinalRank, beta.FinalRank)
	}
}

// TestCalculateRanking_StrengthMissingTeamFails verifies CalculateRanking
// surfaces the fail-closed strength error rather than a silent SRS fallback.
func TestCalculateRanking_StrengthMissingTeamFails(t *testing.T) {
	r := newTestRanker(t, Input{
		Sport: sport.Football,
		Teams: []TeamInfo{
			{ID: 1, Name: "Alpha", Conf: "SEC", FBS: true},
			{ID: 2, Name: "Beta", Conf: "SEC", FBS: true},
		},
		Strength: map[int64]float64{1: 10.0}, // Beta has no points
	})

	if _, err := r.CalculateRanking(); err == nil {
		t.Fatal("CalculateRanking with missing strength points: want an error, got nil")
	}
}
