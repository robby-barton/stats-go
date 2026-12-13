package marginrating

import (
	"errors"
	"fmt"
	"sort"
	"time"
)

// PreparedPrior is an opaque, immutable previous-season prior chain for one
// field season, stamped by that season. It is the cold part of a rating
// computation: the recursive end ratings of every season in [warmUp,
// season-1], each solved at its own fixed historical event time
// (PriorCutoff). It depends on no window cutoff whatsoever, so one prepared
// chain can serve any number of windows of the same season, in any order.
// It holds no database or process state: it is a plain value that lives only
// as long as the caller keeps it (within one verified transaction in the
// comparison CLI; nothing is persisted between runs).
type PreparedPrior struct {
	season int64
	// anchored records whether a chain was rebuilt (field season after the
	// warm-up). A warm-up-season prior has no chain, so no cutoff can
	// precede one.
	anchored bool
	priors   map[int64]float64
}

// Season returns the field season the chain was prepared for. A prepared
// prior must only be solved for its stamped season.
func (p *PreparedPrior) Season() int64 {
	if p == nil {
		return 0
	}
	return p.season
}

// Prepare rebuilds the recursive previous-season prior chain for fieldSeason
// from warmUp over history: the end rating of each season s in [warmUp,
// fieldSeason-1] is recomputed at PriorCutoff(s) over that season's own
// division field, carrying the chain from warmUp (computed with zero
// priors). The
// result is stamped with fieldSeason. This is the cold, cutoff-independent
// work; the per-window solve is ComputeWithPrior.
func Prepare(fieldSeason, warmUp int64, history History) (*PreparedPrior, error) {
	if fieldSeason < warmUp {
		return nil, fmt.Errorf("marginrating: field season %d precedes warm-up season %d", fieldSeason, warmUp)
	}
	prior := &PreparedPrior{season: fieldSeason, anchored: fieldSeason > warmUp}
	priors := map[int64]float64{}
	for season := warmUp; season < fieldSeason; season++ {
		priorField, err := memberField(history, season)
		if err != nil {
			return nil, err
		}
		rating, err := computeOne(priorField, season, PriorCutoff(season), history, priors, false)
		if err != nil {
			return nil, fmt.Errorf("marginrating: season %d end prior: %w", season, err)
		}
		priors = rating.Ratings
	}
	// This map belongs to the last internal solve and never escapes the prior.
	prior.priors = priors
	return prior, nil
}

// ComputeWithPrior rates field (the target-season division field) at cutoff
// with an already prepared prior. prior must be stamped for the season being
// solved; history only needs that season's division membership and that season's
// donor rows (same-season inputs only — the chain inside prior already
// carries every earlier season). Any number of windows of the stamped season
// can share one prepared prior, in any cutoff order: each solve reads only
// its own cutoff's same-season games, and prior is never mutated.
func ComputeWithPrior(prior *PreparedPrior, field []FieldTeam, cutoff time.Time, history History) (*Rating, error) {
	return computeWithPrior(prior, field, cutoff, history, false)
}

// ComputeWithPriorThrough behaves exactly like ComputeWithPrior except the
// cutoff is inclusive: donor games kicking off exactly at cutoff enter the
// solve. The recency clock is the same cutoff either way — a boundary game's
// age is zero, so it carries full weight — and the previous-season prior
// chain is untouched (it never depends on the window cutoff).
//
// This is the live latest-window path: the production loader anchors the
// latest ranking window at the latest stored kickoff, and plural games can
// share that timestamp, so a strictly-before solve would omit the very
// cohort that triggered the refresh. Every historical path keeps the strict
// ComputeWithPrior convention, so the comparison CLI's results are
// unchanged.
func ComputeWithPriorThrough(
	prior *PreparedPrior, field []FieldTeam, cutoff time.Time, history History,
) (*Rating, error) {
	return computeWithPrior(prior, field, cutoff, history, true)
}

func computeWithPrior(
	prior *PreparedPrior, field []FieldTeam, cutoff time.Time, history History, through bool,
) (*Rating, error) {
	if prior == nil {
		return nil, errors.New("marginrating: prepared prior must not be nil")
	}
	if cutoff.IsZero() {
		return nil, errors.New("marginrating: cutoff must be a nonzero instant")
	}
	if prior.anchored && cutoff.Before(PriorCutoff(prior.season-1)) {
		return nil, errors.New("marginrating: cutoff precedes the previous-season prior")
	}

	ids := make([]int64, 0, len(field))
	for _, team := range field {
		ids = append(ids, team.ID)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	rating, err := computeOne(ids, prior.season, cutoff, history, prior.priors, through)
	if err != nil {
		return nil, fmt.Errorf("marginrating: season %d rating at %s: %w",
			prior.season, cutoff.UTC().Format(time.RFC3339), err)
	}
	return rating, nil
}
