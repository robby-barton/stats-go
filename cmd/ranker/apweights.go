// The opt-in AP-aligned composite weight ramp for the margin-strength
// preview: `ncaaf --margin-rating --ap-weights` reweights the preview's
// composite across the season instead of holding the production 45/40/15
// fixed. The tested schedule starts with more weight on margin and shifts
// weight toward record and SOS as the season progresses:
//
//	week <= 4            30% record / 60% margin / 10% SOS
//	weeks 5..13          linear ramp: +2.5 record, -4 margin, +1.5 SOS pp/week
//	week >= 14 or final  55% record / 20% margin / 25% SOS
//
// The schedule resolves from the actual loaded ranking window (the input's
// resolved week and postseason phase), never the requested week, so a
// latest window uses its resolved week. The weights are an AP-alignment
// tuning, not a strength claim: they were fitted to agree with AP poll
// voters (see docs/ncaaf-margin-rating.md), and the flag is a pure preview —
// FBS only, nothing persisted, and the flags-off path is untouched.
package main

import (
	"fmt"

	"github.com/robby-barton/stats-go/internal/ranking"
)

// The ramp's integer anchors, in thousandths so every weekly weight set is
// exact (no floating-point drift): record 300+25n, margin 600-40n, SOS
// 100+15n thousandths for the n ramp steps after week 4 — the three shares
// always sum to exactly 1000.
const (
	// apFirstWeek is the last week of the flat early-season schedule.
	apFirstWeek = 4
	// apLastWeek is the first week of the flat late-season schedule.
	apLastWeek = 14
	// apRecordStep, apMarginStep, and apSOSStep are the per-week thousandth
	// steps of the linear ramp between the two flat schedules.
	apRecordStep = 25
	apMarginStep = -40
	apSOSStep    = 15

	apEarlyRecord = 300
	apEarlyMargin = 600
	apEarlySOS    = 100
)

// apCompositeWeights returns the AP-aligned composite weights for a resolved
// ranking window and a human label of how the window resolved (the week the
// ramp follows, or "final"). The window is the actual loaded input: an
// explicit week uses that week, a latest window uses its resolved week, and
// a postseason window is a final regardless of how small the stored
// postseason week is.
func apCompositeWeights(in ranking.Input) (ranking.CompositeWeights, string) {
	label := fmt.Sprintf("week %d", in.Week)
	week := min(max(in.Week, apFirstWeek), apLastWeek)
	if in.Postseason {
		label = "final"
		week = apLastWeek
	}
	steps := week - apFirstWeek
	return ranking.CompositeWeights{
		Record:   float64(apEarlyRecord+apRecordStep*steps) / 1000,
		Strength: float64(apEarlyMargin+apMarginStep*steps) / 1000,
		SOS:      float64(apEarlySOS+apSOSStep*steps) / 1000,
	}, label
}
