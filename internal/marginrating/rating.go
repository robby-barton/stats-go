// Package marginrating implements a deterministic least-squares
// margin-strength rating for the FBS football field, plus the recursive
// previous-season prior chain it consumes. It is a research-only comparison
// target for the incumbent SRS: the package performs no database I/O, produces
// no matchup predictions, and is not part of the production ranking pipeline.
//
// One computation rates a fixed field of teams. Every eligible donor game
// contributes a squared residual (r_home - r_away - y)^2 weighted by
// 2^(-ageDays/100), where y is the clipped observed margin minus a fixed
// home-field allowance on non-neutral sites. A regularization term
// 3*(r_i - 0.70*prior_i)^2 anchors each team to 70% of its previous-season end
// rating; teams without a prior shrink toward zero. The resulting normal
// equations are symmetric positive definite and are solved with a Cholesky
// factorization over ascending team IDs, so the output is bit-for-bit
// reproducible for identical inputs.
package marginrating

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"time"

	"gonum.org/v1/gonum/mat"
)

// Model constants. They pin the pilot math and must not change silently:
// the rating is only comparable across runs computed with the same values.
const (
	// WarmUpSeason is the documented warm-up start of the version-1 prior
	// recursion. The warm-up season's end rating is computed with zero
	// priors; every later season recursively carries the previous season's
	// end rating.
	WarmUpSeason int64 = 2004

	// WarmUpSeasonV2 is the warm-up start of the version-2 prior recursion
	// (the first SRS donor season): season 1935's end rating is computed
	// with zero priors, 1936 is the first published season the chain can
	// anchor, and every later season recursively carries the previous
	// season's end rating. The math is identical; only the historical scope
	// of the chain differs from WarmUpSeason.
	WarmUpSeasonV2 int64 = 1935

	// HomeFieldPoints is the fixed allowance subtracted from the clipped
	// observed margin of every non-neutral-site game. Neutral-site games
	// receive no adjustment.
	HomeFieldPoints = 2.5

	// MarginClip bounds the observed home-away margin used in a game term.
	MarginClip = 35.0

	// PriorWeight scales the per-team regularization toward the prior.
	PriorWeight = 3.0

	// PriorPull is the fraction of the previous-season end rating the
	// regularization anchors to. Teams without any previous division history
	// have no prior and shrink toward zero.
	PriorPull = 0.70

	// RecencyHalfLifeDays is the half-life (in days) of the per-game
	// recency weight 2^(-ageDays/RecencyHalfLifeDays), where ageDays is the
	// game's age at the computation cutoff.
	RecencyHalfLifeDays = 100.0

	// DisplaySlope is the sigmoid slope of the motivating display score.
	DisplaySlope = 0.1372
)

// boundaryLoc is the fixed timezone of the prior event time. It mirrors the
// ranking loader's Eastern pinning; a midnight-UTC prior instant would include
// or exclude late bowl games differently than the documented contract. Falls
// back to UTC if the zone database is unavailable.
//
//nolint:gochecknoglobals // immutable, computed once; loading per call adds no value
var boundaryLoc = func() *time.Location {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		return time.UTC
	}
	return loc
}()

// Game is one donor game row. The caller is responsible for selecting rows
// that satisfy the donor SQL contract (valid completed scored football games,
// no retries, no preseason, phases 0/1, own-season membership (of the
// caller's division scope) on both
// sides); Rate re-validates shape and fails closed on malformed rows.
type Game struct {
	Season    int64
	StartTime time.Time
	HomeID    int64
	HomeScore int64
	AwayID    int64
	AwayScore int64
	Neutral   bool
}

// FieldTeam is one ranked team. Names and conferences are presentation data
// and stay with the caller; the math only needs stable IDs.
type FieldTeam struct {
	ID int64
}

// Membership reports donor-division membership by season:
// Membership[season][teamID]. The caller's division scope decides what a
// member is (the FBS field for every existing series, the FCS field for the
// ranker's FCS preview); the math is division-agnostic. Donor eligibility
// always uses the donor game's own season membership, never the target
// field's membership.
type Membership map[int64]map[int64]bool

// Contains reports whether teamID was a member of the history's division in
// season.
func (m Membership) Contains(season, teamID int64) bool {
	seasons, ok := m[season]
	if !ok {
		return false
	}
	return seasons[teamID]
}

// History is the donor data a computation consumes: per-season division membership
// and per-season candidate game rows. Both maps must have an entry for every
// season from the warm-up through the anchor season; missing entries fail
// closed instead of silently dropping history.
type History struct {
	Membership Membership
	Games      map[int64][]Game
}

// Rating is the outcome of one computation over one field.
type Rating struct {
	// Field lists the rated team IDs in ascending order.
	Field []int64
	// Ratings maps each field team to its raw strength points.
	Ratings map[int64]float64
	// Ranks maps each field team to its competition rank by raw strength
	// (descending; exact ties share the smaller rank, 1, 1, 3, ...).
	Ranks map[int64]int64
	// Display maps each field team to the motivating display score: the mean
	// of sigmoid(DisplaySlope*(r_i - r_j)) over all other field teams. It is
	// order-equivalent to the raw strength and is not a win probability.
	Display map[int64]float64
	// GamesUsed is the number of donor game terms included in the solve.
	GamesUsed int
}

// PriorCutoff returns the fixed historical event time at which the end rating
// of season is recalculated: January 31, 08:00 Eastern of the next calendar
// year. Game rows starting at or after this instant are excluded from that
// season's end rating.
func PriorCutoff(season int64) time.Time {
	return time.Date(int(season)+1, time.January, 31, 8, 0, 0, 0, boundaryLoc)
}

// Compute rates field (the target-season division field) at cutoff in one shot:
// it prepares the recursive previous-season prior chain (Prepare) and then
// solves the window against it (ComputeWithPrior). It is the convenience API
// for a single computation; callers that rate several cutoffs of the same
// season should Prepare once and call ComputeWithPrior per window, which
// yields identical results because this path is exactly that composition.
// fieldSeason must be at least warmUp.
func Compute(field []FieldTeam, fieldSeason int64, cutoff time.Time, warmUp int64, history History) (*Rating, error) {
	prior, err := Prepare(fieldSeason, warmUp, history)
	if err != nil {
		return nil, err
	}
	return ComputeWithPrior(prior, field, cutoff, history)
}

// memberField returns the sorted member team IDs of one season.
func memberField(history History, season int64) ([]int64, error) {
	teams, ok := history.Membership[season]
	if !ok || len(teams) == 0 {
		return nil, fmt.Errorf("marginrating: missing or empty division membership for season %d", season)
	}
	ids := make([]int64, 0, len(teams))
	for id, member := range teams {
		if member {
			ids = append(ids, id)
		}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids, nil
}

// computeOne solves one rating over a sorted field at a cutoff. priors maps
// team IDs to previous-season end ratings; teams without an entry shrink to a
// zero prior.
// through makes the cutoff inclusive (the live latest-kickoff cohort path);
// every historical solve passes false and keeps the strict pilot convention.
func computeOne(field []int64, season int64, cutoff time.Time, history History, priors map[int64]float64,
	through bool,
) (*Rating, error) {
	if len(field) == 0 {
		return nil, errors.New("marginrating: empty rating field")
	}
	for i, id := range field {
		if id <= 0 {
			return nil, fmt.Errorf("marginrating: invalid field team ID %d", id)
		}
		if i > 0 && id == field[i-1] {
			return nil, fmt.Errorf("marginrating: duplicate field team ID %d", id)
		}
	}

	index := make(map[int64]int, len(field))
	for i, id := range field {
		index[id] = i
	}

	if len(history.Membership[season]) == 0 {
		return nil, fmt.Errorf("marginrating: missing or empty division membership for season %d", season)
	}
	games, ok := history.Games[season]
	if !ok {
		return nil, fmt.Errorf("marginrating: missing game history for season %d", season)
	}

	// Only same-season games enter this solve. Earlier games affect it only
	// through the previous-season end rating used as the prior.
	eligible := make([]Game, 0, len(games))
	for _, game := range games {
		if game.Season != season {
			return nil, fmt.Errorf("marginrating: game %d/%d from season %d stored under season %d",
				game.HomeID, game.AwayID, game.Season, season)
		}
		if (!game.StartTime.Before(cutoff) && (!through || !game.StartTime.Equal(cutoff))) ||
			!history.Membership.Contains(season, game.HomeID) || !history.Membership.Contains(season, game.AwayID) ||
			!indexHas(index, game.HomeID) || !indexHas(index, game.AwayID) {
			continue
		}
		if err := validateGame(game); err != nil {
			return nil, err
		}
		eligible = append(eligible, game)
	}

	// Canonical accumulation order: identical inputs produce identical float
	// sums regardless of the order rows arrived in.
	sort.Slice(eligible, func(i, j int) bool {
		a, b := eligible[i], eligible[j]
		if !a.StartTime.Equal(b.StartTime) {
			return a.StartTime.Before(b.StartTime)
		}
		if a.HomeID != b.HomeID {
			return a.HomeID < b.HomeID
		}
		if a.AwayID != b.AwayID {
			return a.AwayID < b.AwayID
		}
		return gameTarget(a) < gameTarget(b)
	})

	n := len(field)
	system := make([]float64, n*n) // row-major symmetric normal-equation matrix
	b := make([]float64, n)
	for _, game := range eligible {
		homeIdx, awayIdx := index[game.HomeID], index[game.AwayID]
		weight := gameWeight(game, cutoff)
		target := gameTarget(game)
		// Residual (r_home - r_away - y) contributes the rank-one term
		// w*(e_home - e_away)(e_home - e_away)^T plus w*y*(e_home - e_away)
		// to the normal equations.
		system[homeIdx*n+homeIdx] += weight
		system[awayIdx*n+awayIdx] += weight
		system[homeIdx*n+awayIdx] -= weight
		system[awayIdx*n+homeIdx] -= weight
		b[homeIdx] += weight * target
		b[awayIdx] -= weight * target
	}
	for i, id := range field {
		system[i*n+i] += PriorWeight
		b[i] += PriorWeight * PriorPull * priors[id]
	}

	sym := mat.NewSymDense(n, system)

	var factor mat.Cholesky
	if !factor.Factorize(sym) {
		return nil, errors.New("marginrating: normal equations are not positive definite")
	}
	solution := mat.NewVecDense(n, nil)
	if err := factor.SolveVecTo(solution, mat.NewVecDense(n, b)); err != nil {
		return nil, fmt.Errorf("marginrating: solve failed: %w", err)
	}

	ratings := make(map[int64]float64, n)
	for i, id := range field {
		value := solution.AtVec(i)
		if !finite(value) {
			return nil, fmt.Errorf("marginrating: non-finite rating for team %d", id)
		}
		ratings[id] = value
	}
	return &Rating{
		Field:     append([]int64(nil), field...),
		Ratings:   ratings,
		Ranks:     competitionRanks(field, ratings),
		Display:   displayScores(field, ratings),
		GamesUsed: len(eligible),
	}, nil
}

// validateGame fails closed on malformed donor rows and ties, which match
// neither the modern FBS rules nor the pilot's inputs.
func validateGame(game Game) error {
	switch {
	case game.HomeID <= 0 || game.AwayID <= 0:
		return fmt.Errorf("marginrating: game with invalid team IDs %d/%d", game.HomeID, game.AwayID)
	case game.HomeID == game.AwayID:
		return fmt.Errorf("marginrating: game with identical team ID %d", game.HomeID)
	case game.HomeScore < 0 || game.AwayScore < 0:
		return fmt.Errorf("marginrating: game %d/%d has a negative score", game.HomeID, game.AwayID)
	case game.HomeScore == game.AwayScore:
		return fmt.Errorf("marginrating: game %d/%d has a tied score", game.HomeID, game.AwayID)
	case game.StartTime.IsZero():
		return fmt.Errorf("marginrating: game %d/%d has no start time", game.HomeID, game.AwayID)
	default:
		return nil
	}
}

// gameWeight returns the recency weight 2^(-ageDays/100) for a game already
// known to start strictly before cutoff.
func gameWeight(game Game, cutoff time.Time) float64 {
	ageDays := cutoff.Sub(game.StartTime).Hours() / 24
	return math.Pow(2, -ageDays/RecencyHalfLifeDays)
}

// gameTarget returns the adjusted margin target y of a game term: the
// clipped observed margin, minus the home-field allowance on non-neutral
// sites and with no adjustment on neutral sites.
func gameTarget(game Game) float64 {
	margin := float64(game.HomeScore - game.AwayScore)
	switch {
	case margin > MarginClip:
		margin = MarginClip
	case margin < -MarginClip:
		margin = -MarginClip
	}
	if !game.Neutral {
		margin -= HomeFieldPoints
	}
	return margin
}

// competitionRanks ranks descending with exact-tie sharing (1, 1, 3, ...).
func competitionRanks(field []int64, ratings map[int64]float64) map[int64]int64 {
	order := append([]int64(nil), field...)
	sort.SliceStable(order, func(i, j int) bool { return ratings[order[i]] > ratings[order[j]] })
	ranks := make(map[int64]int64, len(field))
	prev := math.NaN()
	var prevRank int64
	for position, id := range order {
		rank := int64(position + 1)
		if ratings[id] == prev {
			rank = prevRank
		} else {
			prev = ratings[id]
			prevRank = rank
		}
		ranks[id] = rank
	}
	return ranks
}

// displayScores computes the motivating display score of each field team: the
// mean of sigmoid(DisplaySlope*(r_i - r_j)) over all other field teams. It is
// monotone in the raw strength and not a win probability.
func displayScores(field []int64, ratings map[int64]float64) map[int64]float64 {
	display := make(map[int64]float64, len(field))
	for _, id := range field {
		if len(field) == 1 {
			display[id] = 0
			continue
		}
		sum := 0.0
		for _, other := range field {
			if other == id {
				continue
			}
			sum += sigmoid(DisplaySlope * (ratings[id] - ratings[other]))
		}
		display[id] = sum / float64(len(field)-1)
	}
	return display
}

// indexHas reports whether id is a rated field team.
func indexHas(index map[int64]int, id int64) bool {
	_, ok := index[id]
	return ok
}

func sigmoid(v float64) float64 {
	return 1 / (1 + math.Exp(-v))
}

func finite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }

// Spearman returns Spearman's rank correlation between two equal-length
// value lists, using average ranks for ties. It fails closed when either list
// is empty, the lengths differ, or a list has no variance (undefined
// correlation).
func Spearman(xs, ys []float64) (float64, error) {
	if len(xs) != len(ys) {
		return 0, fmt.Errorf("marginrating: spearman inputs differ in length (%d vs %d)", len(xs), len(ys))
	}
	if len(xs) < 2 {
		return 0, errors.New("marginrating: spearman needs at least two values")
	}
	rx, err := averageRanks(xs)
	if err != nil {
		return 0, err
	}
	ry, err := averageRanks(ys)
	if err != nil {
		return 0, err
	}
	return pearson(rx, ry)
}

// averageRanks returns 1-based ranks, ascending, with ties sharing the average
// of their positions. Constant inputs fail closed.
func averageRanks(values []float64) ([]float64, error) {
	order := make([]int, len(values))
	for i := range order {
		order[i] = i
	}
	sort.Slice(order, func(i, j int) bool { return values[order[i]] < values[order[j]] })
	ranks := make([]float64, len(values))
	for start := 0; start < len(order); {
		end := start + 1
		for end < len(order) && values[order[end]] == values[order[start]] {
			end++
		}
		tieRank := float64(start+1+end) / 2 // mean of positions start+1 .. end
		for i := start; i < end; i++ {
			ranks[order[i]] = tieRank
		}
		start = end
	}
	first, last := values[order[0]], values[order[len(order)-1]]
	if first == last {
		return nil, errors.New("marginrating: spearman input has no variance")
	}
	return ranks, nil
}

func pearson(xs, ys []float64) (float64, error) {
	n := float64(len(xs))
	var sx, sy, sxx, syy, sxy float64
	for i := range xs {
		sx += xs[i]
		sy += ys[i]
		sxx += xs[i] * xs[i]
		syy += ys[i] * ys[i]
		sxy += xs[i] * ys[i]
	}
	cov := sxy - sx*sy/n
	dx := sxx - sx*sx/n
	dy := syy - sy*sy/n
	if dx <= 0 || dy <= 0 {
		return 0, errors.New("marginrating: pearson denominator is non-positive")
	}
	value := cov / math.Sqrt(dx*dy)
	if !finite(value) {
		return 0, errors.New("marginrating: non-finite correlation")
	}
	return value, nil
}
