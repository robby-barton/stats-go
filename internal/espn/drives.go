package espn

import (
	"bytes"
	"encoding/json"
)

// Drives captures the optional site.api summary "drives" object (a football
// drive chart). The object is captured raw instead of decoded in place so a
// malformed chart can never fail the whole summary decode: scores and box
// stats must still ingest for every game. The game parser decodes the
// captured bytes later and treats any decode failure as "drive chart
// unavailable", which leaves the v1 offensive-drive counts unknown (NULL)
// rather than zero.
type Drives struct {
	captured json.RawMessage
}

// UnmarshalJSON captures the raw "drives" bytes without ever failing: any
// shape other than a JSON object (wrong type, null) is stored as absent.
func (d *Drives) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || trimmed[0] != '{' {
		d.captured = nil
		return nil
	}
	d.captured = append(d.captured[:0], trimmed...)
	return nil
}

// MarshalJSON re-encodes the captured bytes so test fixtures and mock HTTP
// servers round-trip the chart; an absent chart marshals as null.
func (d Drives) MarshalJSON() ([]byte, error) {
	if len(d.captured) == 0 {
		return []byte("null"), nil
	}
	return d.captured, nil
}

// Captured reports whether the summary carried a drives object at all.
func (d Drives) Captured() bool {
	return len(d.captured) > 0
}

// Raw returns the captured bytes (nil when the chart was absent or the wrong
// JSON shape) for the game parser to decode tolerantly.
func (d Drives) Raw() json.RawMessage {
	return d.captured
}

// DriveChart is the decoded shape of the summary "drives" object. Only the
// fields the v1 offensive-drive count consumes are decoded.
type DriveChart struct {
	Previous []DriveRecord `json:"previous"`
}

// DriveRecord is one drive row from the chart. Only play types are decoded;
// nested fields such as play periods vary across seasons and are not needed.
type DriveRecord struct {
	// ID is the chart's drive identifier; duplicates fail the whole chart.
	ID string `json:"id"`
	// Team is the team the drive is attributed to.
	Team DriveTeam `json:"team"`
	// Start carries the period the drive began in.
	Start DriveStart `json:"start"`
	// OffensivePlays is ESPN's count of offensive (snapped) plays in the
	// drive. A pointer distinguishes a missing/null count from zero: a chart
	// without play counts cannot be classified and fails closed.
	OffensivePlays *FlexInt64 `json:"offensivePlays"`
	// Plays carries each play's type (id/abbreviation only). Older charts
	// count a kickoff return as one offensive play, so kickoff-only rows
	// there look like real drives by play count alone; the play types let
	// the parser exclude them. Play texts, clocks, and periods are not
	// decoded — nested shapes vary by season and the count never needs them.
	Plays []DrivePlay `json:"plays"`
}

// DrivePlay carries only a play's type identity.
type DrivePlay struct {
	Type DrivePlayType `json:"type"`
}

// DrivePlayType is the ESPN play-type identity. ESPN has used stable type ids
// across eras for the kickoff family: 53 is the plain kickoff (abbrev "K")
// and 12 the kickoff return ("Kickoff Return (Offense)"). A play with no type
// object decodes to zero values and provides no evidence of a series.
type DrivePlayType struct {
	ID           FlexInt64 `json:"id"`
	Abbreviation string    `json:"abbreviation"`
}

// DriveTeam identifies the team a drive record is attributed to. FlexInt64
// tolerates both ESPN's quoted-string and bare-number id encodings.
type DriveTeam struct {
	ID FlexInt64 `json:"id"`
}

// DriveStart is the drive's starting point; only the period number is used.
type DriveStart struct {
	Period DrivePeriod `json:"period"`
}

// DrivePeriod carries the period number (1-4 regulation, 5+ overtime).
type DrivePeriod struct {
	Number FlexInt64 `json:"number"`
}
