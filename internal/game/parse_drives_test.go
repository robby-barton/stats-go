package game

import (
	"encoding/json"
	"fmt"
	"os"
	"testing"

	"go.uber.org/zap"

	"github.com/robby-barton/stats-go/internal/espn"
)

// The drive-chart fixtures in testdata/ are real site.api summary drive
// charts trimmed to the fields the v1 offensive-drive count consumes: drive
// id, attributed team, start period, offensive play count, result label
// (kept only to document why labels are NOT used), and per-play type ids.
// Source games (issue #120):
//
//	drivechart_401864494.json  2026 San José State @ USC — 10/10 counted,
//	                           including USC's actual 2-play end-of-half series.
//	drivechart_401628439.json  2024 Georgia Tech @ Georgia, 8 OT — 18/19 raw
//	                           records minus 6 shootout tries per side = 12/13.
//	drivechart_401403944.json  2022 Georgia @ Mississippi State — the raw
//	                           13/12 includes a type-12 kickoff-return-only
//	                           end-of-half record with no snap (excluded →
//	                           12/12); its 3-offensive-play punt-return-TD
//	                           series still counts.
//	drivechart_401856776.json  2026 Colorado @ Georgia Tech — 10/11 raw with
//	                           a standalone-penalty and a kickoff-return-TD
//	                           zero-play row (both excluded → 10/9). Proof
//	                           that routine exclusions must not invalidate
//	                           the whole chart.
//	drivechart_232352306.json  2003 Kansas State @ California — both teams
//	                           listed, but every record is in Q1: a partial
//	                           chart that must fail closed to nil.

// driveChartFixture wraps a testdata chart: the fixture file is a summary
// fragment shaped {"drives": {...}} so it round-trips through the same
// GameInfoESPN decode the updater uses.
func loadDriveChartJSON(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatalf("load fixture %s: %v", name, err)
	}
	return data
}

// chartFromFixture decodes the fixture file's drives object.
func chartFromFixture(t *testing.T, name string) espn.DriveChart {
	t.Helper()
	var wrapper map[string]json.RawMessage
	if err := json.Unmarshal(loadDriveChartJSON(t, name), &wrapper); err != nil {
		t.Fatalf("unmarshal fixture %s: %v", name, err)
	}
	var chart espn.DriveChart
	if err := json.Unmarshal(wrapper["drives"], &chart); err != nil {
		t.Fatalf("unmarshal drive chart %s: %v", name, err)
	}
	return chart
}

// finalPackage builds the header fragment offensiveDriveCounts needs: a
// final/completed competition.
func finalPackage(gameID int64) espn.GamePackage {
	return espn.GamePackage{
		Header: espn.Header{
			ID: gameID,
			Competitions: []espn.Competitions{{
				ID: gameID,
				Status: espn.Status{
					StatusType: espn.StatusType{Name: "STATUS_FINAL", Completed: true},
				},
			}},
		},
	}
}

// driveTestInfo builds the game identity the chart must reconcile against.
func driveTestInfo(gameID, homeID, awayID int64) Info {
	return Info{GameID: gameID, HomeID: homeID, AwayID: awayID}
}

// boxFloorTeamStats builds box-score rows with the given rush/pass-attempt
// floor inputs (0 means the statistic is absent and the floor is skipped).
func boxFloorTeamStats(homeID, awayID, homeFloor, awayFloor int64) []TeamGameStats {
	mk := func(id, floor int64) TeamGameStats {
		ts := TeamGameStats{GameID: 1, TeamID: id}
		if floor != 0 {
			ts.RushAttempts = floor / 2
			ts.CompletionAttempts = floor - floor/2
		}
		return ts
	}
	return []TeamGameStats{mk(homeID, homeFloor), mk(awayID, awayFloor)}
}

func countsOf(t *testing.T, got map[int64]int64, err error, info Info) (int64, int64) {
	t.Helper()
	if err != nil {
		t.Fatalf("offensiveDriveCounts: unexpected error: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("expected both competitors counted, got %v", got)
	}
	return got[info.HomeID], got[info.AwayID]
}

func assertUnknownPair(t *testing.T, got map[int64]int64, err error) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected fail-closed error, got counts %v", got)
	}
	if got != nil {
		t.Fatalf("expected nil counts on failure, got %v", got)
	}
}

// TestOffensiveDrives_RealCharts pins the v1 rule against the four real
// verified charts plus the partial 2003 chart.
func TestOffensiveDrives_RealCharts(t *testing.T) {
	tests := []struct {
		name         string
		fixture      string
		gameID       int64
		homeID       int64
		awayID       int64
		homeFloor    int64 // box rushingAttempts + completionAttempts
		awayFloor    int64
		wantHome     int64
		wantAway     int64
		wantFailOpen bool // false = expect nil pair with error
	}{
		{
			name:    "USC vs San Jose State 2026 regulation, 10/10 incl end-of-half",
			fixture: "drivechart_401864494.json",
			gameID:  401864494, homeID: 30, awayID: 23,
			homeFloor: 76, awayFloor: 56,
			wantHome: 10, wantAway: 10, wantFailOpen: true,
		},
		{
			name:    "Georgia Tech @ Georgia 2024 8OT shootout, 12/13",
			fixture: "drivechart_401628439.json",
			gameID:  401628439, homeID: 61, awayID: 59,
			homeFloor: 69, awayFloor: 84,
			wantHome: 13, wantAway: 12, wantFailOpen: true,
		},
		{
			name:    "Georgia @ Mississippi State 2022, type-12 return excluded",
			fixture: "drivechart_401403944.json",
			gameID:  401403944, homeID: 344, awayID: 61,
			homeFloor: 67, awayFloor: 70,
			wantHome: 12, wantAway: 12, wantFailOpen: true,
		},
		{
			name:    "Colorado @ Georgia Tech 2026, admin/return rows excluded only",
			fixture: "drivechart_401856776.json",
			gameID:  401856776, homeID: 59, awayID: 38,
			homeFloor: 54, awayFloor: 76,
			wantHome: 9, wantAway: 10, wantFailOpen: true,
		},
		{
			name:    "Kansas State @ California 2003 partial Q1-only chart fails closed",
			fixture: "drivechart_232352306.json",
			gameID:  232352306, homeID: 2306, awayID: 25,
			homeFloor: 0, awayFloor: 0, // box stats unusable for this era
			wantFailOpen: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pkg := finalPackage(tc.gameID)
			chart := chartFromFixture(t, tc.fixture)
			info := driveTestInfo(tc.gameID, tc.homeID, tc.awayID)
			teamStats := boxFloorTeamStats(tc.homeID, tc.awayID, tc.homeFloor, tc.awayFloor)

			got, err := offensiveDriveCounts(&pkg, chart, info, teamStats)
			if !tc.wantFailOpen {
				assertUnknownPair(t, got, err)
				return
			}
			home, away := countsOf(t, got, err, info)
			if home != tc.wantHome || away != tc.wantAway {
				t.Errorf("counts = %d/%d, want %d/%d", home, away, tc.wantHome, tc.wantAway)
			}
		})
	}
}

// TestOffensiveDrives_FailClosed walks every documented fail-closed trigger.
func TestOffensiveDrives_FailClosed(t *testing.T) {
	// baseRecords is a minimal valid regulation chart the cases below copy
	// and mutate (fresh deep copies via JSON round-trip so cases never share
	// state).
	baseRecords := []map[string]any{}
	for period := 1; period <= 4; period++ {
		baseRecords = append(baseRecords,
			map[string]any{
				"id": fmt.Sprintf("d%dh", period), "team": map[string]any{"id": "30"},
				"start":          map[string]any{"period": map[string]any{"number": period}},
				"offensivePlays": 3, "plays": []any{
					map[string]any{"type": map[string]any{"id": "5"}},
				},
			},
			map[string]any{
				"id": fmt.Sprintf("d%da", period), "team": map[string]any{"id": "23"},
				"start":          map[string]any{"period": map[string]any{"number": period}},
				"offensivePlays": 2, "plays": []any{
					map[string]any{"type": map[string]any{"id": "24"}},
				},
			},
		)
	}
	copyRecords := func() []map[string]any {
		out := make([]map[string]any, len(baseRecords))
		for i, r := range baseRecords {
			b, err := json.Marshal(r)
			if err != nil {
				t.Fatalf("marshal record: %v", err)
			}
			var m map[string]any
			if err := json.Unmarshal(b, &m); err != nil {
				t.Fatalf("unmarshal record: %v", err)
			}
			out[i] = m
		}
		return out
	}
	build := func(records []map[string]any) espn.DriveChart {
		raw, err := json.Marshal(map[string]any{"previous": records})
		if err != nil {
			t.Fatalf("marshal chart: %v", err)
		}
		var chart espn.DriveChart
		if err := json.Unmarshal(raw, &chart); err != nil {
			t.Fatalf("unmarshal chart: %v", err)
		}
		return chart
	}

	pkg := finalPackage(1)
	info := driveTestInfo(1, 30, 23)
	teamStats := boxFloorTeamStats(30, 23, 12, 8)
	got, err := offensiveDriveCounts(&pkg, build(copyRecords()), info, teamStats)
	home, away := countsOf(t, got, err, info)
	if home != 4 || away != 4 {
		t.Fatalf("baseline counts = %d/%d, want 4/4 before mutating the chart", home, away)
	}

	unchanged := func() []map[string]any { return copyRecords() }

	tests := []struct {
		name  string
		pkg   espn.GamePackage
		chart espn.DriveChart
		info  Info
		stats []TeamGameStats
	}{
		{
			name: "game not final",
			pkg: espn.GamePackage{Header: espn.Header{
				ID: 1,
				Competitions: []espn.Competitions{{
					ID: 1,
					Status: espn.Status{StatusType: espn.StatusType{
						Name: "STATUS_FINAL", Completed: false,
					}},
				}},
			}},
			chart: build(unchanged()),
			info:  info, stats: teamStats,
		},
		{
			name: "empty chart", pkg: pkg,
			chart: espn.DriveChart{Previous: nil},
			info:  info, stats: teamStats,
		},
		{
			name: "record attributed to unknown team", pkg: pkg,
			chart: build(mutated(t, copyRecords(), func(r map[string]any) {
				r["team"] = map[string]any{"id": "999"}
			}, 0)),
			info: info, stats: teamStats,
		},
		{
			name: "duplicate drive ID", pkg: pkg,
			chart: build(mutated(t, copyRecords(), func(r map[string]any) {
				r["id"] = "d1h"
			}, 1)),
			info: info, stats: teamStats,
		},
		{
			name: "missing drive ID", pkg: pkg,
			chart: build(mutated(t, copyRecords(), func(r map[string]any) {
				r["id"] = ""
			}, 0)),
			info: info, stats: teamStats,
		},
		{
			name: "missing start period", pkg: pkg,
			chart: build(mutated(t, copyRecords(), func(r map[string]any) {
				r["start"] = map[string]any{"period": nil}
			}, 0)),
			info: info, stats: teamStats,
		},
		{
			name: "missing offensive play count", pkg: pkg,
			chart: build(mutated(t, copyRecords(), func(r map[string]any) {
				r["offensivePlays"] = nil
			}, 0)),
			info: info, stats: teamStats,
		},
		{
			name: "competition does not match event",
			pkg:  pkg, chart: build(unchanged()),
			info: driveTestInfo(2, 30, 23), stats: teamStats,
		},
		{
			name: "same competitor twice", pkg: pkg,
			chart: build(unchanged()),
			info:  driveTestInfo(1, 30, 30), stats: teamStats,
		},
		{
			name: "chart lists only one competitor", pkg: pkg,
			chart: build(onlyTeam(copyRecords(), "30")),
			info:  info, stats: teamStats,
		},
		{
			name: "chart missing a middle quarter", pkg: pkg,
			chart: build(dropPeriod(copyRecords(), 3)),
			info:  info, stats: teamStats,
		},
		{
			name: "offensive plays claimed but no plays listed", pkg: pkg,
			chart: build(mutated(t, copyRecords(), func(r map[string]any) {
				r["plays"] = []any{}
			}, 0)),
			info: info, stats: teamStats,
		},
		{
			name: "offensive plays claimed without typed play evidence", pkg: pkg,
			chart: build(mutated(t, copyRecords(), func(r map[string]any) {
				r["plays"] = []any{map[string]any{}}
			}, 0)),
			info: info, stats: teamStats,
		},
		{
			name: "chart play total below box-score floor (missing middle drives)", pkg: pkg,
			chart: build(mutated(t, copyRecords(), func(r map[string]any) {
				r["offensivePlays"] = 1
			}, 0)),
			info: info,
			stats: []TeamGameStats{
				{GameID: 1, TeamID: 30, RushAttempts: 20, CompletionAttempts: 30},
				{GameID: 1, TeamID: 23, RushAttempts: 5, CompletionAttempts: 5},
			},
		},
		{
			name: "game header missing a competitor", pkg: pkg,
			chart: build(unchanged()),
			info:  driveTestInfo(1, 30, 0), stats: teamStats,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := offensiveDriveCounts(&tc.pkg, tc.chart, tc.info, tc.stats)
			assertUnknownPair(t, got, err)
		})
	}
}

// TestOffensiveDrives_KickoffOnlyRows documents the kickoff-family exclusion
// in both chart eras: the 2003-style return-only row (offensivePlays == 1,
// single play type 12) and the modern zero-play administrative rows are both
// excluded, while a one-play drive whose only snap is a rush still counts.
func TestOffensiveDrives_KickoffOnlyRows(t *testing.T) {
	pkg := finalPackage(1)
	info := driveTestInfo(1, 30, 23)
	teamStats := boxFloorTeamStats(30, 23, 0, 0)

	records := []any{
		// old-chart kickoff-return-only row (type 12 counted as 1 play)
		map[string]any{
			"id": "r1", "team": map[string]any{"id": "30"},
			"start":          map[string]any{"period": map[string]any{"number": 1}},
			"offensivePlays": 1, "result": "KICKOFF", "plays": []any{
				map[string]any{"type": map[string]any{"id": "12"}},
				map[string]any{"type": map[string]any{"id": "2"}}, // end-of-period marker is not a snap
			},
		},
		// modern kickoff-only row (type 53)
		map[string]any{
			"id": "r2", "team": map[string]any{"id": "23"},
			"start":          map[string]any{"period": map[string]any{"number": 1}},
			"offensivePlays": 1, "result": "KICKOFF", "plays": []any{
				map[string]any{"type": map[string]any{"id": "53", "abbreviation": "K"}},
			},
		},
		// a genuine one-snap drive counts
		map[string]any{
			"id": "r3", "team": map[string]any{"id": "30"},
			"start":          map[string]any{"period": map[string]any{"number": 2}},
			"offensivePlays": 1, "result": "FUMBLE", "plays": []any{
				map[string]any{"type": map[string]any{"id": "5", "abbreviation": "RUSH"}},
			},
		},
		// a modern kickoff-return-TD row (0 offensive plays, type 32) excluded
		map[string]any{
			"id": "r4", "team": map[string]any{"id": "23"},
			"start":          map[string]any{"period": map[string]any{"number": 2}},
			"offensivePlays": 0, "result": "TD", "plays": []any{
				map[string]any{"type": map[string]any{"id": "32"}},
			},
		},
		// a standalone shootout try is still excluded if mislabeled as a TD with a play
		map[string]any{
			"id": "ot", "team": map[string]any{"id": "23"},
			"start":          map[string]any{"period": map[string]any{"number": 7}},
			"offensivePlays": 1, "result": "TD", "plays": []any{
				map[string]any{"type": map[string]any{"id": "16"}},
			},
		},
		// rounds out Q3/Q4 coverage for both teams
		map[string]any{
			"id": "r5", "team": map[string]any{"id": "23"},
			"start":          map[string]any{"period": map[string]any{"number": 3}},
			"offensivePlays": 4, "plays": []any{
				map[string]any{"type": map[string]any{"id": "5"}},
			},
		},
		map[string]any{
			"id": "r6", "team": map[string]any{"id": "30"},
			"start":          map[string]any{"period": map[string]any{"number": 4}},
			"offensivePlays": 2, "plays": []any{
				map[string]any{"type": map[string]any{"id": "24"}},
			},
		},
		map[string]any{
			"id": "r7", "team": map[string]any{"id": "23"},
			"start":          map[string]any{"period": map[string]any{"number": 1}},
			"offensivePlays": 1, "plays": []any{
				map[string]any{"type": map[string]any{"id": "5"}},
			},
		},
	}
	raw, err := json.Marshal(map[string]any{"previous": records})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var chart espn.DriveChart
	if err := json.Unmarshal(raw, &chart); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	got, err := offensiveDriveCounts(&pkg, chart, info, teamStats)
	home, away := countsOf(t, got, err, info)
	if home != 2 || away != 2 {
		t.Errorf("counts = %d/%d, want 2/2 (kickoff-only rows excluded, kneel/one-snap drives kept)", home, away)
	}
}

// TestParseDrives_FullSummaryPath runs a full trimmed summary (header +
// boxscore + real USC/SJSU drive chart) through the exact updater parse path
// and asserts the counts land on the right teams while the legacy Drives
// column stays untouched at its parsed zero.
func TestParseDrives_FullSummaryPath(t *testing.T) {
	const headerAndBox = `{
  "header": {
    "id": "401864494",
    "season": {"year": 2026, "type": 2},
    "week": 1,
    "competitions": [{
      "id": "401864494",
      "date": "2026-08-29T19:00Z",
      "status": {"type": {"id": "3", "name": "STATUS_FINAL", "state": "post", "completed": true}},
      "competitors": [
        {"id": "30", "homeAway": "home", "score": "42", "team": {"id": "30"}},
        {"id": "23", "homeAway": "away", "score": "26", "team": {"id": "23"}}
      ]
    }]
  },
  "boxscore": {
    "teams": [
      {"homeAway": "away", "team": {"id": "23"}, "statistics": [
        {"name": "rushingAttempts", "displayValue": "24"},
        {"name": "completionAttempts", "displayValue": "21/32"}
      ]},
      {"homeAway": "home", "team": {"id": "30"}, "statistics": [
        {"name": "rushingAttempts", "displayValue": "40"},
        {"name": "completionAttempts", "displayValue": "30/36"}
      ]}
    ]
  }`

	var wrapper map[string]json.RawMessage
	if err := json.Unmarshal(loadDriveChartJSON(t, "drivechart_401864494.json"), &wrapper); err != nil {
		t.Fatalf("unmarshal fixture: %v", err)
	}
	full := fmt.Sprintf("%s,\"drives\":%s}", headerAndBox, wrapper["drives"])

	var gameInfo espn.GameInfoESPN
	if err := json.Unmarshal([]byte(full), &gameInfo); err != nil {
		t.Fatalf("unmarshal summary: %v", err)
	}

	var s ParsedGameInfo
	if err := s.parseGameInfo(&gameInfo); err != nil {
		t.Fatalf("parseGameInfo: %v", err)
	}
	log := zap.NewNop().Sugar()
	s.parseTeamInfo(&gameInfo, espn.CollegeFootball, log)
	s.parseDrives(&gameInfo, espn.CollegeFootball, log)

	if len(s.TeamStats) != 2 {
		t.Fatalf("len(TeamStats) = %d, want 2", len(s.TeamStats))
	}
	usc, sjsu := s.TeamStats[0], s.TeamStats[1]
	if usc.TeamID != 30 || sjsu.TeamID != 23 {
		t.Fatalf("team order = %d/%d, want 30/23", usc.TeamID, sjsu.TeamID)
	}
	if usc.OffensiveDrivesV1 == nil || *usc.OffensiveDrivesV1 != 10 {
		t.Errorf("USC offensive drives = %v, want 10", usc.OffensiveDrivesV1)
	}
	if sjsu.OffensiveDrivesV1 == nil || *sjsu.OffensiveDrivesV1 != 10 {
		t.Errorf("SJSU offensive drives = %v, want 10", sjsu.OffensiveDrivesV1)
	}
	if usc.Drives != 0 || sjsu.Drives != 0 {
		t.Errorf("legacy Drives = %d/%d, want 0/0 (retired heuristic)", usc.Drives, sjsu.Drives)
	}
}

// TestParseDrives_MalformedChartStillIngests verifies the isolation contract:
// an undecodable or missing chart leaves the drive counts nil while scores
// and box stats still parse.
func TestParseDrives_MalformedChartStillIngests(t *testing.T) {
	tests := []struct {
		name   string
		drives string // raw JSON value for the summary "drives" key
	}{
		{name: "missing key", drives: ""},
		{name: "null", drives: "null"},
		{name: "wrong shape (string)", drives: `"drives-are-neat"`},
		{name: "wrong shape (array)", drives: `[{"id":"1"}]`},
		{name: "malformed records array", drives: `{"previous":[{"id":1}]}`},
		{name: "wrong field types", drives: `{"previous":"nope"}`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			summary := `{
  "header": {
    "id": "401864494",
    "season": {"year": 2026, "type": 2},
    "week": 1,
    "competitions": [{
      "id": "401864494",
      "date": "2026-08-29T19:00Z",
      "status": {"type": {"name": "STATUS_FINAL", "completed": true}},
      "competitors": [
        {"id": "30", "homeAway": "home", "score": "42", "team": {"id": "30"}},
        {"id": "23", "homeAway": "away", "score": "26", "team": {"id": "23"}}
      ]
    }]
  },
  "boxscore": {
    "teams": [
      {"homeAway": "away", "team": {"id": "23"}, "statistics": [
        {"name": "firstDowns", "displayValue": "19"}
      ]},
      {"homeAway": "home", "team": {"id": "30"}, "statistics": [
        {"name": "firstDowns", "displayValue": "29"}
      ]}
    ]
  }`
			if tc.drives != "" {
				summary += `,"drives":` + tc.drives
			}
			summary += `}`

			var gameInfo espn.GameInfoESPN
			if err := json.Unmarshal([]byte(summary), &gameInfo); err != nil {
				t.Fatalf("summary decode must not fail on malformed drives: %v", err)
			}

			var s ParsedGameInfo
			if err := s.parseGameInfo(&gameInfo); err != nil {
				t.Fatalf("parseGameInfo: %v", err)
			}
			log := zap.NewNop().Sugar()
			s.parseTeamInfo(&gameInfo, espn.CollegeFootball, log)
			s.parseDrives(&gameInfo, espn.CollegeFootball, log)

			if len(s.TeamStats) != 2 {
				t.Fatalf("len(TeamStats) = %d, want 2", len(s.TeamStats))
			}
			for _, ts := range s.TeamStats {
				if ts.OffensiveDrivesV1 != nil {
					t.Errorf("team %d offensive drives = %v, want nil", ts.TeamID, ts.OffensiveDrivesV1)
				}
				if ts.FirstDowns == 0 {
					t.Errorf("team %d box stats must still parse", ts.TeamID)
				}
			}
			if s.Info.HomeScore != 42 || s.Info.AwayScore != 26 {
				t.Errorf("scores = %d/%d, want 42/26", s.Info.HomeScore, s.Info.AwayScore)
			}
		})
	}
}

// TestParseDrives_BasketballIgnoresChart pins the sport gate: a basketball
// summary that somehow carries a drives object must never produce counts.
func TestParseDrives_BasketballIgnoresChart(t *testing.T) {
	var wrapper map[string]json.RawMessage
	if err := json.Unmarshal(loadDriveChartJSON(t, "drivechart_401864494.json"), &wrapper); err != nil {
		t.Fatalf("unmarshal fixture: %v", err)
	}
	summary := fmt.Sprintf(`{
  "header": {
    "id": "401864494",
    "season": {"year": 2026, "type": 2},
    "week": 1,
    "competitions": [{
      "id": "401864494",
      "date": "2026-11-20T19:00Z",
      "status": {"type": {"name": "STATUS_FINAL", "completed": true}},
      "competitors": [
        {"id": "30", "homeAway": "home", "score": "42", "team": {"id": "30"}},
        {"id": "23", "homeAway": "away", "score": "26", "team": {"id": "23"}}
      ]
    }]
  },
  "drives": %s}`, wrapper["drives"])

	var gameInfo espn.GameInfoESPN
	if err := json.Unmarshal([]byte(summary), &gameInfo); err != nil {
		t.Fatalf("unmarshal summary: %v", err)
	}

	var s ParsedGameInfo
	if err := s.parseGameInfo(&gameInfo); err != nil {
		t.Fatalf("parseGameInfo: %v", err)
	}
	log := zap.NewNop().Sugar()
	s.parseTeamInfo(&gameInfo, espn.CollegeBasketball, log)
	s.parseDrives(&gameInfo, espn.CollegeBasketball, log)

	for _, ts := range s.TeamStats {
		if ts.OffensiveDrivesV1 != nil {
			t.Errorf("basketball team %d got offensive drives %v, want nil", ts.TeamID, ts.OffensiveDrivesV1)
		}
	}
}

// mutated returns the records with the mutation applied to record index i.
func mutated(t *testing.T, records []map[string]any, mutate func(map[string]any), i int) []map[string]any {
	t.Helper()
	if i >= len(records) {
		t.Fatalf("mutation index %d out of range", i)
	}
	mutate(records[i])
	return records
}

// onlyTeam keeps the records attributed to the given team id (string form).
func onlyTeam(records []map[string]any, teamID string) []map[string]any {
	out := []map[string]any{}
	for _, r := range records {
		if r["team"].(map[string]any)["id"] == teamID {
			out = append(out, r)
		}
	}
	return out
}

// dropPeriod removes every record starting in the given period.
func dropPeriod(records []map[string]any, period float64) []map[string]any {
	out := []map[string]any{}
	for _, r := range records {
		if r["start"].(map[string]any)["period"].(map[string]any)["number"] != period {
			out = append(out, r)
		}
	}
	return out
}
