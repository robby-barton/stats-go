package game

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/robby-barton/stats-go/internal/espn"
)

func parseTeamStats(stats []espn.TeamStatistics, tgs *TeamGameStats, log *zap.SugaredLogger) {
	// ESPN occasionally throws in extra dashes into stats
	var re = regexp.MustCompile(`\-+`)

	for _, stat := range stats {
		statValue := stat.DisplayValue
		switch statName := stat.Name; statName {
		case "firstDowns":
			tgs.FirstDowns, _ = strconv.ParseInt(statValue, 10, 64)
		case "thirdDownEff":
			cleaned := re.ReplaceAllString(statValue, "-")
			tgs.ThirdDownsConv, tgs.ThirdDowns = splitPair(cleaned, "-")
		case "fourthDownEff":
			cleaned := re.ReplaceAllString(statValue, "-")
			tgs.FourthDownsConv, tgs.FourthDowns = splitPair(cleaned, "-")
		case "netPassingYards":
			tgs.PassYards, _ = strconv.ParseInt(statValue, 10, 64)
		case "completionAttempts":
			cleaned := re.ReplaceAllString(statValue, "/")
			tgs.Completions, tgs.CompletionAttempts = splitPair(cleaned, "/")
		case "rushingYards":
			tgs.RushYards, _ = strconv.ParseInt(statValue, 10, 64)
		case "rushingAttempts":
			tgs.RushAttempts, _ = strconv.ParseInt(statValue, 10, 64)
		case "totalPenaltiesYards":
			cleaned := re.ReplaceAllString(statValue, "-")
			tgs.Penalties, tgs.PenaltyYards = splitPair(cleaned, "-")
		case "fumblesLost":
			tgs.Fumbles, _ = strconv.ParseInt(statValue, 10, 64)
		case "interceptions":
			tgs.Interceptions, _ = strconv.ParseInt(statValue, 10, 64)
		case "possessionTime":
			splitTime := strings.Split(statValue, ":")
			if len(splitTime) != 2 {
				break // malformed clock value: leave possession at zero
			}
			seconds, err := time.ParseDuration(fmt.Sprintf("%sm%ss", splitTime[0], splitTime[1]))
			if err != nil {
				break // malformed duration: leave possession at zero
			}
			tgs.Possession = int64(seconds.Seconds())

		// These are stats from the API that can be derived
		case "totalYards":
		case "yardsPerPass":
		case "yardsPerRushAttempt":
		case "turnovers":

		default:
			log.Warnf("game %d: unrecognized team stat %q", tgs.GameID, statName)
		}
	}
}

func (s *ParsedGameInfo) parseTeamInfo(gameInfo *espn.GameInfoESPN, sp espn.Sport, log *zap.SugaredLogger) {
	// All sports keep the two score rows from the validated game header. The
	// additional fields on TeamGameStats describe a football box score only.
	homeTeam := TeamGameStats{GameID: s.Info.GameID, TeamID: s.Info.HomeID, Score: s.Info.HomeScore}
	awayTeam := TeamGameStats{GameID: s.Info.GameID, TeamID: s.Info.AwayID, Score: s.Info.AwayScore}

	if sp == espn.CollegeFootball {
		for _, teamStats := range gameInfo.GamePackage.Boxscore.Teams {
			if len(teamStats.Statistics) == 0 {
				continue
			}

			switch teamStats.Team.ID {
			case homeTeam.TeamID:
				parseTeamStats(teamStats.Statistics, &homeTeam, log)
			case awayTeam.TeamID:
				parseTeamStats(teamStats.Statistics, &awayTeam, log)
			}
		}
	}

	s.TeamStats = append(s.TeamStats, homeTeam, awayTeam)
}
