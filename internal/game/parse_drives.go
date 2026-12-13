package game

import (
	"encoding/json"
	"errors"
	"fmt"

	"go.uber.org/zap"

	"github.com/robby-barton/stats-go/internal/espn"
)

// v1 offensive-drive counting (team_game_stats.offensive_drives_v1)
//
// ESPN's site.api summary carries an optional drive chart (drives.previous)
// for college football. The chart's records are drive *attempts*, not
// offensive possessions: they include kickoff-return-only rows, standalone
// penalty rows, and (in shootout-format overtime rounds) two-point-only
// tries. The legacy Python-era `drives` count used a different rule and the
// Go updater never calculated it (see docs/espn-api.md and issue #120).
//
// The v1 rule below counts *genuine offensive series* only, decided from
// period and play counts — never from a drive's result label (ESPN labels
// shootout tries "TD" as often as "2PT", and some administrative rows carry
// no label at all):
//
//	A drive record counts for its attributed team iff it carries offensive
//	(snapped) plays and a typed play other than a kickoff/return, an
//	administrative marker, or a conversion try. Records with zero offensive plays are not offensive
//	series — regulation kickoff-only, return-only, and administrative
//	(penalty/no-snap) rows, and shootout-format overtime tries, are all
//	excluded by the same rule. ESPN marks shootout tries (OT round 3+, where
//	the rules force conversion attempts) as 0 offensive plays even though
//	the chart may list the conversion snaps, and ordinary OT possessions
//	(OT rounds 1-2) carry offensive plays like regulation drives.
//
//	Older charts (2000s-era summaries) count a kickoff RETURN as one
//	offensive play, so a return-only row there shows offensivePlays == 1.
//	Such rows are excluded by inspecting play types: a record every one of
//	whose listed plays is a kickoff-family play (ESPN type id 53, the plain
//	kickoff, or 12, the kickoff return) is a kickoff-only/return-only series
//	regardless of its play count. A record claiming offensive plays with
//	no identifiable play type cannot be classified and fails closed.
//
// Real end-of-half, clock-killing, and kneel-down series count: they contain
// offensive snaps (e.g. USC's 2-play end-of-half series against San José
// State at USC in event 401864494). The 2022 Georgia-Mississippi State end-of-half
// kickoff-return record (event 401403944, type 12, zero offensive plays) is
// correctly NOT counted.
//
// The count is only stored when the chart passes every verification below;
// otherwise BOTH teams' counts stay unknown (nil, never zero). Fail-closed
// triggers: game not final; chart absent; chart undecodable; a record with
// unknown team, unknown drive ID, duplicate ID, unknown start period, or
// missing offensive play count; a competitor with no records; a chart that
// does not span all four regulation quarters (a chart can list both teams
// while only covering Q1 — e.g. event 232352306, 2003 Cal-Kansas State);
// and a per-side offensive play total below the box-score floor
// (rushingAttempts + completionAttempts) when that floor is usable — a
// missing middle chunk of the chart would drop the total below what the box
// score proves was run. None of these checks *proves* completeness; they
// only reject charts that are demonstrably partial or inconsistent. Coverage
// limits are documented in docs/espn-api.md.

// parseDrives computes the v1 offensive-drive counts for a college football
// game and stores them on the parsed team stats. Every failure mode leaves
// the counts nil (unknown) and the rest of the parsed game untouched, so a
// malformed chart can never block scores/stats ingestion. Basketball sports
// never reach the counting path.
func (s *ParsedGameInfo) parseDrives(gameInfo *espn.GameInfoESPN, sp espn.Sport, log *zap.SugaredLogger) {
	if sp != espn.CollegeFootball {
		return
	}

	if !gameInfo.GamePackage.Drives.Captured() {
		log.Debugf("game %d: summary carries no drive chart; offensive_drives_v1 stays unknown",
			s.Info.GameID)
		return
	}

	var chart espn.DriveChart
	if err := json.Unmarshal(gameInfo.GamePackage.Drives.Raw(), &chart); err != nil {
		// Malformed chart: isolated here so the game still ingests.
		log.Warnf("game %d: undecodable drive chart (%v); offensive_drives_v1 stays unknown",
			s.Info.GameID, err)
		return
	}

	counts, err := offensiveDriveCounts(&gameInfo.GamePackage, chart, s.Info, s.TeamStats)
	if err != nil {
		log.Warnf("game %d: %v; offensive_drives_v1 stays unknown", s.Info.GameID, err)
		return
	}

	for i := range s.TeamStats {
		if count, ok := counts[s.TeamStats[i].TeamID]; ok {
			s.TeamStats[i].OffensiveDrivesV1 = &count
		}
	}
}

// offensiveDriveCounts validates the drive chart against the game identity
// and box score, then applies the v1 offensive-series rule. It returns one
// count per competitor or an error whose message explains why the pair of
// counts must stay unknown.
func offensiveDriveCounts(
	pkg *espn.GamePackage,
	chart espn.DriveChart,
	info Info,
	teamStats []TeamGameStats,
) (map[int64]int64, error) {
	if len(pkg.Header.Competitions) != 1 || pkg.Header.ID != info.GameID ||
		pkg.Header.Competitions[0].ID != info.GameID {
		return nil, errors.New("drive chart has inconsistent competition identity")
	}
	status := pkg.Header.Competitions[0].Status.StatusType
	if !status.Completed || status.Name != "STATUS_FINAL" {
		return nil, errors.New("game is not final/completed")
	}
	if len(chart.Previous) == 0 {
		return nil, errors.New("drive chart is empty")
	}
	if info.HomeID <= 0 || info.AwayID <= 0 || info.HomeID == info.AwayID {
		return nil, errors.New("game header lacks two distinct competitors")
	}

	teamIDs := map[int64]bool{info.HomeID: true, info.AwayID: true}
	seen := map[string]bool{}
	offPlays := map[int64]int64{} // offensive play totals per team (all records)
	counted := map[int64]int64{}  // offensive series per team (the result)
	periods := map[int64]bool{}   // periods the chart spans

	for i, rec := range chart.Previous {
		if rec.ID == "" {
			return nil, fmt.Errorf("drive record %d has no drive ID", i)
		}
		if seen[rec.ID] {
			return nil, fmt.Errorf("drive record %d: duplicate drive ID %q", i, rec.ID)
		}
		seen[rec.ID] = true

		team := int64(rec.Team.ID)
		if !teamIDs[team] {
			return nil, fmt.Errorf("drive record %d is attributed to unknown team %d", i, team)
		}
		period := int64(rec.Start.Period.Number)
		if period < 1 {
			return nil, fmt.Errorf("drive record %s has no start period", rec.ID)
		}
		if rec.OffensivePlays == nil || *rec.OffensivePlays < 0 {
			return nil, fmt.Errorf("drive record %s has no usable offensive play count", rec.ID)
		}

		if *rec.OffensivePlays == 0 {
			continue
		}

		series, ambiguous := classifySeries(rec.Plays)
		if ambiguous {
			return nil, fmt.Errorf("drive record %s claims offensive plays with no classifiable series", rec.ID)
		}
		if series {
			periods[period] = true
			counted[team]++
			offPlays[team] += int64(*rec.OffensivePlays)
		}
	}

	// Neither a missing side nor a side represented only by excluded rows
	// establishes a real zero for that team. Withhold the pair in both cases.
	for _, id := range []int64{info.HomeID, info.AwayID} {
		if counted[id] == 0 {
			return nil, fmt.Errorf("drive chart has no offensive series for team %d", id)
		}
	}

	// Period coverage: a complete chart always spans all four regulation
	// quarters. A chart confined to fewer quarters (e.g. only Q1) is partial
	// even when both teams appear in it.
	for p := int64(1); p <= 4; p++ {
		if !periods[p] {
			return nil, fmt.Errorf("drive chart does not span period %d (partial coverage)", p)
		}
	}

	// Play-count floor: when the box score shows offensive usage for a team,
	// the chart's offensive play total cannot be lower than
	// rushingAttempts + completionAttempts, because every box-score rush and
	// pass attempt is an offensive snap the chart must contain. A lower total
	// proves whole drives are missing from the middle of the chart. The
	// reverse is NOT required (charts commonly carry a small surplus for
	// penalty plays, and the check is a floor, not an equality). Teams whose
	// box rows carry neither statistic are not checked.
	for _, ts := range teamStats {
		if !teamIDs[ts.TeamID] || (ts.RushAttempts == 0 && ts.CompletionAttempts == 0) {
			continue
		}
		floor := ts.RushAttempts + ts.CompletionAttempts
		if offPlays[ts.TeamID] < floor {
			return nil, fmt.Errorf(
				"drive chart shows %d offensive plays for team %d, below the box-score floor of "+
					"%d (rush %d + pass attempts %d); chart is partial",
				offPlays[ts.TeamID], ts.TeamID, floor, ts.RushAttempts, ts.CompletionAttempts)
		}
	}

	return counted, nil
}

// classifySeries corroborates a positive offensive play count with a typed
// play in the series. It recognizes records containing only non-series plays
// (even when ESPN gives them a positive count) and treats unclassifiable
// positive records as ambiguous rather than silently dropping them.
func classifySeries(plays []espn.DrivePlay) (bool, bool) {
	ambiguous := len(plays) == 0
	for _, play := range plays {
		if play.Type.Abbreviation == "K" {
			continue
		}
		switch play.Type.ID {
		case 0:
			ambiguous = true // Missing type; another play can still prove a series.
		case 12, 32, 53: // Kickoff family, including return TDs.
		case 2, 8, 21, 65, 66, 79: // Administrative markers: period, penalty, timeout, end.
		case 15, 16: // Standalone two-point tries.
		default:
			return true, false
		}
	}
	return false, ambiguous
}
