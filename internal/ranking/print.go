//nolint:forbidigo // ranker doesn't have a logger
package ranking

import (
	"fmt"
	"os"
	"sort"

	"github.com/jedib0t/go-pretty/v6/table"
)

// strengthSubtitle prints the shared strength-substitution title line. The
// opt-in margin preview labels every table it affects so the strength model
// (and that the numbers are margin-strength points, not SRS) is explicit.
// The FCS preview is its own preview-only series over the FCS division pool
// (not a persisted snapshot series like the FBS v2 model), so its line says
// so explicitly.
func (r *Ranker) strengthSubtitle() {
	if r.in.Strength == nil {
		return
	}
	if r.in.Fcs {
		fmt.Printf("Strength: FCS margin-strength points (preview model %s; not persisted)\n",
			r.in.StrengthSource)
		return
	}
	fmt.Printf("Strength: FBS margin-strength points (model %s)\n", r.in.StrengthSource)
}

func (r *Ranker) PrintRankings(teamList TeamList, top int) {
	// With the strength substitution the incumbent SRS is not computed, so
	// the component column shows the strength rank instead of an SRS rank;
	// the label is changed accordingly.
	component := "SRS"
	rank := func(team *Team) int64 { return team.SRSRank }
	if r.in.Strength != nil {
		component = "Str"
		rank = func(team *Team) int64 { return team.StrengthRank }
	}

	var ids []int64
	for id := range teamList {
		ids = append(ids, id)
	}
	sort.SliceStable(ids, func(i, j int) bool {
		a, b := teamList[ids[i]].FinalRank, teamList[ids[j]].FinalRank
		if a == b && r.in.Strength != nil {
			return ids[i] < ids[j]
		}
		return a < b
	})

	if r.postseason {
		fmt.Printf("%d Final\n", r.in.Year)
	} else {
		fmt.Printf("%d Week %d\n", r.in.Year, r.in.Week)
	}
	fmt.Printf("Games up to %v\n", r.startTime)
	r.strengthSubtitle()

	t := table.NewWriter()
	t.SetOutputMirror(os.Stdout)
	t.SetStyle(table.StyleRounded)
	t.AppendHeader(table.Row{
		"Rank", "Team", "Conf", "Record", component, "SoS", "Total",
	})
	for i := 0; i < top; i++ {
		team := teamList[ids[i]]
		t.AppendRow(table.Row{
			team.FinalRank, team.Name, team.Conf, team.Record, rank(team),
			team.SOSRank, fmt.Sprintf("%.5f", team.FinalRaw),
		})
	}
	t.Render()
}

func (r *Ranker) PrintSRS(teamList TeamList, top int) {
	// With the strength substitution this prints the standalone
	// margin-strength points table (rank-ordered points, labeled with
	// units) instead of the incumbent SRS ratings.
	component := "SRS"
	rank := func(team *Team) int64 { return team.SRSRank }
	value := func(team *Team) any { return team.SRS }
	if r.in.Strength != nil {
		component = "Margin Pts"
		rank = func(team *Team) int64 { return team.StrengthRank }
		value = func(team *Team) any { return fmt.Sprintf("%.2f", team.Strength) }
	}

	var ids []int64
	for id := range teamList {
		ids = append(ids, id)
	}
	sort.SliceStable(ids, func(i, j int) bool {
		a, b := rank(teamList[ids[i]]), rank(teamList[ids[j]])
		if a == b && r.in.Strength != nil {
			return ids[i] < ids[j]
		}
		return a < b
	})

	if r.postseason {
		fmt.Printf("%d Final\n", r.in.Year)
	} else {
		fmt.Printf("%d Week %d\n", r.in.Year, r.in.Week)
	}
	fmt.Printf("Games up to %v\n", r.startTime)
	r.strengthSubtitle()

	t := table.NewWriter()
	t.SetOutputMirror(os.Stdout)
	t.SetStyle(table.StyleRounded)
	t.AppendHeader(table.Row{"Rank", "Team", "Conf", component})
	for i := 0; i < top; i++ {
		team := teamList[ids[i]]
		t.AppendRow(table.Row{
			rank(team), team.Name, team.Conf, value(team),
		})
	}
	t.Render()
}
