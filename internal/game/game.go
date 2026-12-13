package game

import (
	"context"

	"go.uber.org/zap"

	"github.com/robby-barton/stats-go/internal/espn"
)

// ParsedGameInfo contains the game header and per-team scores for all sports,
// with additional team and player box-score stats for football. Mapping these
// domain types to GORM models happens in internal/updater.
type ParsedGameInfo struct {
	Info              Info
	TeamStats         []TeamGameStats
	PassingStats      []PassingStats
	RushingStats      []RushingStats
	ReceivingStats    []ReceivingStats
	FumbleStats       []FumbleStats
	DefensiveStats    []DefensiveStats
	InterceptionStats []InterceptionStats
	ReturnStats       []ReturnStats
	KickStats         []KickStats
	PuntStats         []PuntStats
}

func combineGames(gamesLists [][]espn.Game) []espn.Game {
	found := make(map[int64]bool)
	var games []espn.Game

	for _, gamesList := range gamesLists {
		for _, game := range gamesList {
			if !found[game.ID] {
				found[game.ID] = true
				games = append(games, game)
			}
		}
	}

	return games
}

// GetCurrentWeekGames fetches completed games for the current week across all
// groups defined for the client's sport.
func GetCurrentWeekGames(ctx context.Context, client espn.SportClient) ([]espn.Game, error) {
	var allGames [][]espn.Game
	for _, group := range client.SportInfo().Groups() {
		games, err := client.GetCurrentWeekGames(ctx, group)
		if err != nil {
			return nil, err
		}
		allGames = append(allGames, games)
		client.Throttle(ctx)
	}

	return combineGames(allGames), nil
}

// GetGamesForSeason fetches all completed games for a season across all groups
// defined for the client's sport.
func GetGamesForSeason(ctx context.Context, client espn.SportClient, year int64) ([]espn.Game, error) {
	var allGames [][]espn.Game
	for _, group := range client.SportInfo().Groups() {
		games, err := client.GetGamesBySeason(ctx, year, group)
		if err != nil {
			return nil, err
		}
		allGames = append(allGames, games)
		client.Throttle(ctx)
	}

	return combineGames(allGames), nil
}

// GetSingleGame fetches one game's summary. It parses scores for all sports
// and box-score stats for football, logging any unknown football stat names.
func GetSingleGame(
	ctx context.Context,
	client espn.SportClient,
	log *zap.SugaredLogger,
	gameID int64,
) (*ParsedGameInfo, error) {
	res, err := client.GetGameStats(ctx, gameID)
	if err != nil {
		return nil, err
	}

	parsedGame := &ParsedGameInfo{}
	if err := parsedGame.parseGameInfo(res); err != nil {
		return nil, err
	}
	sp := client.SportInfo()
	parsedGame.parseTeamInfo(res, sp, log)
	if sp == espn.CollegeFootball {
		parsedGame.parsePlayerStats(res, log)
		if parsedGame.Info.GameID == gameID {
			parsedGame.parseDrives(res, sp, log)
		} else {
			log.Warnf("game %d: summary event ID %d does not match; offensive_drives_v1 stays unknown",
				gameID, parsedGame.Info.GameID)
		}
	}

	return parsedGame, nil
}
