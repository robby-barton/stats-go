// Window-level solve helper shared by the deployed v2 shadow-snapshot path
// (internal/updater) and the ranker's opt-in margin-strength preview
// (cmd/ranker, FBS by default and the FCS field under --fcs): one
// read-consistent transaction supplies the cold prior chain and the
// same-season donor rows, and one solve rates the field.
package load

import (
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"

	"github.com/robby-barton/stats-go/internal/marginrating"
)

// WindowSpec is one margin-rating window solve request over an open,
// read-consistent transaction: the cold prior chain for the season plus that
// season's same-season donor rows are read from one database snapshot and
// the field is solved against them.
type WindowSpec struct {
	// Year is the field season being rated.
	Year int64
	// Cutoff is the window's ranking cutoff.
	Cutoff time.Time
	// Through makes the cutoff comparison inclusive (the live latest-window
	// convention: the cutoff is the latest stored kickoff itself and plural
	// games can share that timestamp). The default strict `<` keeps the
	// historical pilot convention every explicit-window path uses.
	Through bool
	// WarmUp is the prior recursion's warm-up season.
	WarmUp int64
	// MaxGameRows is the total shared per-window donor row bound; the prior
	// input consumes its rows first and the same-season read gets the
	// remainder (fail closed).
	MaxGameRows int
	// KickoffFloor is the caller's pinned donor kickoff floor.
	KickoffFloor time.Time
	// Division selects the donor division scope: both donor endpoints and
	// every field team must be members of this division in each row's own
	// season (see load.Division). The zero value is the incumbent FBS
	// scope, so the FBS series keeps its exact behavior; only the FCS
	// preview states DivisionFCS.
	Division Division
	// Field lists the division team IDs to rate (the exact same-season
	// division field). Every team must have same-season membership in the
	// spec's division; anything else fails closed.
	Field []int64
}

// ComputeWindow reads the bounded prior chain and the same-season donor rows
// for one window from the given read snapshot and solves the field against
// them. Callers wrap it in their own transaction (read-only repeatable-read
// on PostgreSQL, SQLite's implicit read snapshot otherwise), so the prior
// and window rows come from one consistent snapshot; the solve itself is
// pure math. It is shared verbatim by the live shadow snapshot and the
// ranker's opt-in preview, and every error is fail-closed.
func ComputeWindow(tx *gorm.DB, spec WindowSpec) (*marginrating.Rating, error) {
	if tx == nil {
		return nil, errors.New("marginrating/load: nil tx")
	}

	input, err := priorInputDivision(tx, spec.WarmUp, spec.Year, spec.MaxGameRows,
		spec.KickoffFloor, spec.Division)
	if err != nil {
		return nil, fmt.Errorf("donor input: %w", err)
	}
	games, err := donorGames(tx, spec.Year, spec.Year, spec.Cutoff,
		spec.MaxGameRows-input.GameRows, spec.Through, spec.KickoffFloor, spec.Division)
	if err != nil {
		return nil, fmt.Errorf("same-season donor rows: %w", err)
	}

	// Narrow same-season history: only the window's own season enters the
	// solve; earlier seasons arrive exclusively through the prepared prior.
	current := marginrating.History{
		Membership: marginrating.Membership{spec.Year: input.History.Membership[spec.Year]},
		Games:      map[int64][]marginrating.Game{spec.Year: games},
	}
	prior, err := marginrating.Prepare(spec.Year, spec.WarmUp, input.History)
	if err != nil {
		return nil, fmt.Errorf("prepared prior: %w", err)
	}

	field := make([]marginrating.FieldTeam, 0, len(spec.Field))
	for _, id := range spec.Field {
		if !current.Membership.Contains(spec.Year, id) {
			return nil, fmt.Errorf("field team %d has no division membership for season %d", id, spec.Year)
		}
		field = append(field, marginrating.FieldTeam{ID: id})
	}

	var rating *marginrating.Rating
	if spec.Through {
		rating, err = marginrating.ComputeWithPriorThrough(prior, field, spec.Cutoff, current)
	} else {
		rating, err = marginrating.ComputeWithPrior(prior, field, spec.Cutoff, current)
	}
	if err != nil {
		return nil, fmt.Errorf("candidate solve: %w", err)
	}
	return rating, nil
}
