package main

import (
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/robby-barton/stats-go/internal/marginrating"
	"github.com/robby-barton/stats-go/internal/ncaafreplay"
	"github.com/robby-barton/stats-go/internal/ranking"
	"github.com/robby-barton/stats-go/internal/ranking/load"
)

// reportSchema is the only emitted report format.
const reportSchema = "ncaaf-margin-rating-compare/1"

// top25Size is the overlap cutoff for the comparison report.
const top25Size = 25

// Report is the whole comparison output: one entry per manifest window, JSON
// on stdout, with the verified transaction guarantees attached.
type Report struct {
	Schema         string `json:"schema"`
	Interpretation string `json:"interpretation"`
	// ModelVersion stamps the rating series being compared: the default is
	// fbs-margin-week-rating/1; --profile v2 compares fbs-margin-week-rating/2.
	ModelVersion string `json:"model_version"`
	WarmUpSeason int64  `json:"warm_up_season"`
	// DonorFloor is the pinned kickoff instant below which donor rows are
	// rejected for the selected series (2000-01-01 for v1, 1900-01-01 for v2).
	DonorFloor  time.Time                       `json:"donor_floor"`
	Transaction ncaafreplay.TransactionEvidence `json:"transaction"`
	Windows     []WindowReport                  `json:"windows"`
	Limitations []string                        `json:"limitations"`
}

// WindowReport is one window's candidate-vs-incumbent ranking comparison.
type WindowReport struct {
	Year   int64     `json:"year"`
	Week   int64     `json:"week"`
	Cutoff time.Time `json:"cutoff"`
	// FieldSize is the common current-season FBS field.
	FieldSize int              `json:"field_size"`
	Candidate CandidateSummary `json:"candidate"`
	Incumbent IncumbentSummary `json:"incumbent"`
	// Teams are ordered by candidate rank (ties by team ID).
	Teams    []TeamRow    `json:"teams"`
	Top25    Top25Overlap `json:"top25_overlap"`
	Spearman *float64     `json:"spearman_rank_correlation"`
	// Notes carries window-specific caveats (undefined correlation, tie
	// handling at the top-25 boundary).
	Notes []string `json:"notes"`
}

// CandidateSummary describes the margin-strength side of one window.
type CandidateSummary struct {
	GamesUsed        int   `json:"games_used"`
	PriorsFromSeason int64 `json:"priors_from_season"`
}

// IncumbentSummary describes the comparison target: the exact unblended
// default ranking component, never the opt-in prior blend.
type IncumbentSummary struct {
	Name         string `json:"name"`
	BaseGameRows int    `json:"base_game_rows"`
}

// TeamRow is one common-field team's side-by-side ranking row. RankMovement
// is incumbent SRS rank minus candidate rank: positive means the candidate
// rates the team better (closer to 1).
type TeamRow struct {
	TeamID           int64   `json:"id"`
	Name             string  `json:"name"`
	Conf             string  `json:"conf"`
	Rating           float64 `json:"rating_points"`
	CandidateRank    int64   `json:"candidate_rank"`
	DisplayScore     float64 `json:"display_score"`
	IncumbentSRS     float64 `json:"incumbent_srs"`
	IncumbentSRSRank int64   `json:"incumbent_srs_rank"`
	RankMovement     int64   `json:"rank_movement"`
}

// Top25Overlap compares the two rank<=25 competition-rank sets.
type Top25Overlap struct {
	Shared           int     `json:"shared"`
	CandidateOnlyIDs []int64 `json:"candidate_only_ids"`
	IncumbentOnlyIDs []int64 `json:"incumbent_only_ids"`
	Note             string  `json:"note"`
}

const top25Note = "Sets are competition ranks <= 25 on exact rating values; " +
	"exact ties widen a set past 25 teams, fields smaller than 25 cap the " +
	"overlap, and near ties can sit on either side of the boundary."

// limitations states the fixed scope of the report.
func limitations() []string {
	return []string{
		"Research-only ranking comparison; it is not a forecast, game-prediction, " +
			"or win-probability validation, and it makes no matchup outputs.",
		"Candidate and incumbent share the same current-season FBS field and the " +
			"same resolved production cutoff. The candidate uses strictly kickoff < " +
			"cutoff (pilot convention); the incumbent window is start_time <= cutoff " +
			"(inclusive), so a game kicking off exactly at the cutoff counts for the " +
			"incumbent only.",
		"The candidate fits only same-season games directly. Earlier games inform " +
			"only the recursively rebuilt previous-season end ratings (January 31, 08:00 " +
			"Eastern of the next calendar year, later rows excluded). The incumbent " +
			"instead reaches back two seasons with an unbounded per-team backfill.",
		"Event-time reconstruction, not knowledge-time: games that started before " +
			"the cutoff but finished after it are treated as known.",
		"FBS only. A donor game requires both teams FBS in the game's own season " +
			"(donor membership, never target membership), and both teams inside the " +
			"rated field. Promoted newcomers without FBS history shrink to a zero " +
			"prior.",
		"Incumbent values are the raw SRS and SRS rank of the unblended default " +
			"ranking path; the opt-in early-season prior blend is not modeled.",
		"team_week_results is never an input; both sides come from games and " +
			"team_seasons/team_names rows only.",
		"No writes: every read runs inside a verified read-only repeatable-read " +
			"PostgreSQL transaction that always rolls back.",
		"Across manifest windows of the same season the candidate reuses one " +
			"prepared previous-season prior, built once on that season's first " +
			"window. The chain is cutoff-independent and rebuilt cold every run " +
			"inside the same transaction, so reuse persists nothing between runs " +
			"and cannot leak a later window's games into an earlier one.",
	}
}

// assertWindow enforces the exact-window contract on a resolved production
// window: found, regular season, matching year/week on both resolution paths,
// a nonzero cutoff, and an optional exact cutoff assertion. Any loader
// fallback is rejected.
func assertWindow(spec ncaafreplay.WindowSpec, in ranking.Input, window load.Window) error {
	if !window.Found || window.Season != spec.Year || window.Week != spec.Week ||
		in.Year != spec.Year || in.Week != spec.Week || window.StartTime.IsZero() {
		return fmt.Errorf("window %d/%d: production window did not resolve exactly; fallback rejected",
			spec.Year, spec.Week)
	}
	if in.Postseason || window.Postseason != 0 {
		return fmt.Errorf("window %d/%d: not a regular-season window", spec.Year, spec.Week)
	}
	if spec.Cutoff != "" {
		asserted, err := time.Parse(time.RFC3339, spec.Cutoff)
		if err != nil {
			return fmt.Errorf("window %d/%d: cutoff assertion: %w", spec.Year, spec.Week, err)
		}
		if !window.StartTime.Equal(asserted) {
			return fmt.Errorf("window %d/%d: cutoff assertion %s does not equal resolved window start %s",
				spec.Year, spec.Week, asserted.UTC().Format(time.RFC3339), window.StartTime.UTC().Format(time.RFC3339))
		}
	}
	return nil
}

// assemble builds one window's comparison from the resolved input, the
// incumbent ranking, and the candidate rating. The candidate field must equal
// the incumbent FBS field: both sides are computed over the exact same teams.
func assemble(spec ncaafreplay.WindowSpec, in ranking.Input, baseline ranking.TeamList,
	candidate *marginrating.Rating,
) (WindowReport, error) {
	info := make(map[int64]ranking.TeamInfo, len(in.Teams))
	for _, team := range in.Teams {
		info[team.ID] = team
	}
	for _, id := range candidate.Field {
		if _, ok := baseline[id]; !ok {
			return WindowReport{}, fmt.Errorf("window %d/%d: team %d missing from incumbent ranking",
				spec.Year, spec.Week, id)
		}
		if _, ok := info[id]; !ok {
			return WindowReport{}, fmt.Errorf("window %d/%d: team %d missing from input metadata",
				spec.Year, spec.Week, id)
		}
	}

	teams := make([]TeamRow, 0, len(candidate.Field))
	for _, id := range candidate.Field {
		incumbent := baseline[id]
		meta := info[id]
		teams = append(teams, TeamRow{
			TeamID:           id,
			Name:             meta.Name,
			Conf:             meta.Conf,
			Rating:           candidate.Ratings[id],
			CandidateRank:    candidate.Ranks[id],
			DisplayScore:     candidate.Display[id],
			IncumbentSRS:     incumbent.SRS,
			IncumbentSRSRank: incumbent.SRSRank,
			RankMovement:     incumbent.SRSRank - candidate.Ranks[id],
		})
	}
	sort.SliceStable(teams, func(i, j int) bool {
		if teams[i].CandidateRank != teams[j].CandidateRank {
			return teams[i].CandidateRank < teams[j].CandidateRank
		}
		return teams[i].TeamID < teams[j].TeamID
	})

	notes := []string{}
	top25 := top25Overlap(teams)
	notes = append(notes, top25.Note)

	spearman, err := candidateSpearman(candidate, baseline)
	if err != nil {
		if !errors.Is(err, errNoCorrelation) {
			return WindowReport{}, err
		}
		notes = append(notes, "Spearman rank correlation is undefined for this window: "+
			err.Error()+".")
	}

	return WindowReport{
		Year:      spec.Year,
		Week:      spec.Week,
		Cutoff:    in.StartTime,
		FieldSize: len(candidate.Field),
		Candidate: CandidateSummary{
			GamesUsed:        candidate.GamesUsed,
			PriorsFromSeason: spec.Year - 1,
		},
		Incumbent: IncumbentSummary{
			Name:         ncaafreplay.Baseline + " raw SRS",
			BaseGameRows: len(in.Games),
		},
		Teams:    teams,
		Top25:    top25,
		Spearman: spearman,
		Notes:    notes,
	}, nil
}

// errNoCorrelation marks a window whose correlation is undefined; the report
// carries a null value plus a note instead of failing.
var errNoCorrelation = errors.New("an input has no variance")

// candidateSpearman correlates candidate ratings with incumbent raw SRS over
// the common field, in candidate field order.
func candidateSpearman(candidate *marginrating.Rating, baseline ranking.TeamList) (*float64, error) {
	xs := make([]float64, 0, len(candidate.Field))
	ys := make([]float64, 0, len(candidate.Field))
	for _, id := range candidate.Field {
		xs = append(xs, candidate.Ratings[id])
		ys = append(ys, baseline[id].SRS)
	}
	value, err := marginrating.Spearman(xs, ys)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errNoCorrelation, err)
	}
	return &value, nil
}

// top25Overlap compares the rank<=25 competition-rank sets of the ordered rows.
func top25Overlap(teams []TeamRow) Top25Overlap {
	candidate := map[int64]bool{}
	incumbent := map[int64]bool{}
	for _, row := range teams {
		if row.CandidateRank <= top25Size {
			candidate[row.TeamID] = true
		}
		if row.IncumbentSRSRank <= top25Size {
			incumbent[row.TeamID] = true
		}
	}
	overlap := Top25Overlap{CandidateOnlyIDs: []int64{}, IncumbentOnlyIDs: []int64{},
		Note: top25Note}
	for _, row := range teams {
		switch {
		case candidate[row.TeamID] && incumbent[row.TeamID]:
			overlap.Shared++
		case candidate[row.TeamID]:
			overlap.CandidateOnlyIDs = append(overlap.CandidateOnlyIDs, row.TeamID)
		case incumbent[row.TeamID]:
			overlap.IncumbentOnlyIDs = append(overlap.IncumbentOnlyIDs, row.TeamID)
		}
	}
	return overlap
}
