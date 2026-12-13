package espn

import (
	"encoding/json"
	"testing"
)

// TestDrivesCaptureTolerant verifies the isolation contract for the optional
// summary "drives" object: any shape other than a JSON object is stored as
// absent without failing the whole summary decode, and a captured object
// round-trips through MarshalJSON so mock HTTP servers keep the chart.
func TestDrivesCaptureTolerant(t *testing.T) {
	tests := []struct {
		name     string
		drives   string // raw JSON value for the "drives" key
		captured bool
	}{
		{name: "absent key", drives: "", captured: false},
		{name: "null", drives: `null`, captured: false},
		{name: "string", drives: `"nope"`, captured: false},
		{name: "number", drives: `7`, captured: false},
		{name: "array", drives: `[{"id":"1"}]`, captured: false},
		{name: "object", drives: `{"previous":[]}`, captured: true},
		{name: "object with unknown fields", drives: `{"previous":[{"id":"1","bogus":true}],"cur":{}}`, captured: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			summary := `{"header":{"id":"1"}`
			if tc.drives != "" {
				summary += `,"drives":` + tc.drives
			}
			summary += `}`

			var gameInfo GameInfoESPN
			if err := json.Unmarshal([]byte(summary), &gameInfo); err != nil {
				t.Fatalf("summary decode failed on drives=%s: %v", tc.drives, err)
			}
			if got := gameInfo.GamePackage.Drives.Captured(); got != tc.captured {
				t.Errorf("Captured() = %v, want %v", got, tc.captured)
			}

			// Round-trip: marshaling a captured chart must re-emit the raw
			// object so the game parser sees the same bytes.
			encoded, err := json.Marshal(gameInfo)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			var back GameInfoESPN
			if err := json.Unmarshal(encoded, &back); err != nil {
				t.Fatalf("round-trip decode: %v", err)
			}
			if got := back.GamePackage.Drives.Captured(); got != tc.captured {
				t.Errorf("round-trip Captured() = %v, want %v", got, tc.captured)
			}
		})
	}
}

// TestDriveChartDecode pins the decoded shape of a real drive record: quoted
// string ids, integer period numbers, nullable play-type abbreviations, and
// the 2000s-era rows whose kickoff return counts as one offensive play.
func TestDriveChartDecode(t *testing.T) {
	raw := []byte(`{"previous":[
	 {"id":"4018644942","team":{"id":"30"},"start":{"period":{"number":1}},
	  "offensivePlays":13,"result":"TD","plays":[
	    {"type":{"id":"53","abbreviation":"K"}},
	    {"type":{"id":"5","abbreviation":"RUSH"}}]},
	 {"id":"23235230603","team":{"id":"25"},"start":{"period":{"number":1}},
	  "offensivePlays":1,"result":"KICKOFF","plays":[
	    {"type":{"id":"12","text":"Kickoff Return (Offense)"}}]},
	 {"id":"23235230602","team":{"id":"2306"},"start":{"period":{"number":1}},
	  "offensivePlays":4,"result":"RUSHING TD","plays":[
	    {"type":{"id":"5","abbreviation":"RUSH"}},
	    {"noTypeHere":true}]}
	]}`)

	var chart DriveChart
	if err := json.Unmarshal(raw, &chart); err != nil {
		t.Fatalf("decode drive chart: %v", err)
	}
	if len(chart.Previous) != 3 {
		t.Fatalf("len(Previous) = %d, want 3", len(chart.Previous))
	}

	first := chart.Previous[0]
	if first.ID != "4018644942" || first.Team.ID != 30 || first.Start.Period.Number != 1 {
		t.Errorf("first record = %+v", first)
	}
	if first.OffensivePlays == nil || *first.OffensivePlays != 13 {
		t.Errorf("first offensivePlays = %v, want 13", first.OffensivePlays)
	}
	if len(first.Plays) != 2 || first.Plays[0].Type.ID != 53 || first.Plays[0].Type.Abbreviation != "K" {
		t.Errorf("first plays = %+v", first.Plays)
	}

	// Old-chart kickoff-return row: play type id 12 decodes cleanly.
	kr := chart.Previous[1]
	if len(kr.Plays) != 1 || kr.Plays[0].Type.ID != 12 {
		t.Errorf("kickoff-return row plays = %+v", kr.Plays)
	}

	// A play without a type object decodes to zero values (never treated as
	// kickoff-family) instead of failing the record.
	last := chart.Previous[2]
	if len(last.Plays) != 2 || last.Plays[1].Type.ID != 0 || last.Plays[1].Type.Abbreviation != "" {
		t.Errorf("typeless play decode = %+v", last.Plays)
	}
}
