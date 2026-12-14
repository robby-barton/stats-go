package ranking

import (
	"math"
	"strings"
	"testing"

	"github.com/robby-barton/stats-go/internal/sport"
)

// ---------------------------------------------------------------------------
// CompositeWeights: the explicit, validated optional weight override.
//
// The override is generic and opt-in: nil (the default) keeps the sport's
// tuned production weights and the incumbent arithmetic bit-for-bit, and a
// non-nil set must be non-negative and sum to exactly 1.
// ---------------------------------------------------------------------------

// TestCompositeWeightsValidate pins the validation contract: negative shares
// and sets that do not sum to 1 — including the all-zero set, which is never
// a valid implicit override — are rejected; exact shares are accepted.
func TestCompositeWeightsValidate(t *testing.T) {
	for _, tt := range []struct {
		name    string
		weights CompositeWeights
		wantErr string
	}{
		{"production football", CompositeWeights{Record: 0.45, Strength: 0.40, SOS: 0.15}, ""},
		{"ramp week 8", CompositeWeights{Record: 0.40, Strength: 0.44, SOS: 0.16}, ""},
		{"ramp final", CompositeWeights{Record: 0.55, Strength: 0.20, SOS: 0.25}, ""},
		{"all zero", CompositeWeights{}, "must sum to 1, got 0"},
		{"NaN", CompositeWeights{Record: math.NaN(), Strength: 0.40, SOS: 0.15}, "must sum to 1"},
		{"positive infinity", CompositeWeights{Record: math.Inf(1), Strength: 0.40, SOS: 0.15}, "must sum to 1"},
		{"does not sum to 1", CompositeWeights{Record: 0.50, Strength: 0.40, SOS: 0.15}, "must sum to 1, got 1.05"},
		{"negative record", CompositeWeights{Record: -0.05, Strength: 0.60, SOS: 0.45}, "must be non-negative"},
		{"negative strength", CompositeWeights{Record: 0.45, Strength: -0.40, SOS: 0.95}, "must be non-negative"},
		{"negative SOS", CompositeWeights{Record: 0.45, Strength: 0.40, SOS: -0.15}, "must be non-negative"},
	} {
		err := tt.weights.Validate()
		if tt.wantErr == "" {
			if err != nil {
				t.Errorf("%s: Validate = %v, want accepted", tt.name, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
			t.Errorf("%s: Validate = %v, want an error containing %q", tt.name, err, tt.wantErr)
		}
	}
}

// TestNewRankerRejectsInvalidWeights proves NewRanker validates an explicit
// weight override fail-closed instead of panicking mid-computation.
func TestNewRankerRejectsInvalidWeights(t *testing.T) {
	for _, tt := range []struct {
		name    string
		weights CompositeWeights
		wantErr string
	}{
		{"all zero", CompositeWeights{}, "must sum to 1"},
		{"negative", CompositeWeights{Record: 1.5, Strength: -0.5, SOS: 0}, "non-negative"},
	} {
		weights := tt.weights
		_, err := NewRanker(Input{
			Sport:   sport.Football,
			Weights: &weights,
		})
		if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
			t.Errorf("%s: NewRanker err = %v, want an error containing %q", tt.name, err, tt.wantErr)
		}
	}
}

// TestFinalRanking_CompositeWeightsOverride verifies an explicit weight
// override changes exactly the three composite weights: the operands
// (record, the substituted strength normalization, SOS) are untouched.
func TestFinalRanking_CompositeWeightsOverride(t *testing.T) {
	r := newTestRanker(t, Input{
		Sport: sport.Football,
		// Known raw points: Beta tops the field.
		Strength: map[int64]float64{1: 0.0, 2: 4.0, 3: 1.0},
		Weights:  &CompositeWeights{Record: 0.30, Strength: 0.60, SOS: 0.10},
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

	// Alpha: 1.0*0.30 + 0.0*0.60 + 0.2*0.10 = 0.32
	// Beta:  0.5*0.30 + 1.0*0.60 + 0.9*0.10 = 0.84
	// Gamma: 0.75*0.30 + 0.25*0.60 + 0.4*0.10 = 0.415
	expected := map[int64]float64{1: 0.32, 2: 0.84, 3: 0.415}
	for id, want := range expected {
		if diff := teamList[id].FinalRaw - want; diff > 1e-9 || diff < -1e-9 {
			t.Errorf("team %d FinalRaw = %f, want %f", id, teamList[id].FinalRaw, want)
		}
	}
}

// TestFinalRanking_DefaultWeightsUnchanged pins that a nil Weights override
// keeps the production weights and the incumbent arithmetic bit-for-bit:
// the same fixture without the override produces the exact production
// 45/40/15 composite.
func TestFinalRanking_DefaultWeightsUnchanged(t *testing.T) {
	r := newTestRanker(t, Input{
		Sport:    sport.Football,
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

	// The production composite: 0.45 record / 0.40 strength / 0.15 SOS.
	expected := map[int64]float64{1: 0.48, 2: 0.76, 3: 0.4975}
	for id, want := range expected {
		if teamList[id].FinalRaw != want {
			t.Errorf("team %d FinalRaw = %v, want the exact production value %v",
				id, teamList[id].FinalRaw, want)
		}
	}
}

// TestFinalRanking_WeightsOverrideWithoutStrength proves the override is
// generic: without a strength substitution it reweights the incumbent SRS
// composite the same way.
func TestFinalRanking_WeightsOverrideWithoutStrength(t *testing.T) {
	r := newTestRanker(t, Input{
		Sport:   sport.Football,
		Weights: &CompositeWeights{Record: 0.55, Strength: 0.20, SOS: 0.25},
	})
	teamList := TeamList{
		1: &Team{Name: "Alpha", Record: Record{Record: 1.0}, SRSNorm: 0.3, SOSNorm: 0.2},
		2: &Team{Name: "Beta", Record: Record{Record: 0.5}, SRSNorm: 1.0, SOSNorm: 0.9},
	}
	r.finalRanking(teamList)

	// Alpha: 1.0*0.55 + 0.3*0.20 + 0.2*0.25 = 0.66
	// Beta:  0.5*0.55 + 1.0*0.20 + 0.9*0.25 = 0.70
	if math.Abs(teamList[1].FinalRaw-0.66) > 1e-9 || math.Abs(teamList[2].FinalRaw-0.70) > 1e-9 {
		t.Errorf("FinalRaw = %v/%v, want 0.66/0.70", teamList[1].FinalRaw, teamList[2].FinalRaw)
	}
}
