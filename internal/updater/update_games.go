package updater

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/schema"

	"github.com/robby-barton/stats-go/internal/database"
	"github.com/robby-barton/stats-go/internal/espn"
	"github.com/robby-barton/stats-go/internal/game"
	"github.com/robby-barton/stats-go/internal/sport"
)

// checkGames filters out games whose scores already match, except protected
// duplicates, which must reach processGames to be explicitly reported.
func (u *Updater) checkGames(games []espn.Game) ([]espn.Game, error) {
	gameIDs := []int64{}
	for _, game := range games {
		if _, protected := u.duplicateRule(game.ID); !protected {
			gameIDs = append(gameIDs, game.ID)
		}
	}
	var existing []database.Game
	if len(gameIDs) > 0 {
		if err := u.db.Where("game_id in ? and sport = ?", gameIDs, u.sportDB()).Find(&existing).Error; err != nil {
			return nil, err
		}
	}

	existsMap := map[int64]database.Game{}
	for _, x := range existing {
		existsMap[x.GameID] = x
	}

	var newGames []espn.Game
	for _, game := range games {
		if _, protected := u.duplicateRule(game.ID); protected {
			newGames = append(newGames, game)
			continue
		}
		existingGame, ok := existsMap[game.ID]
		if !ok {
			newGames = append(newGames, game)
			continue
		}

		// Malformed schedule entries cannot be score-compared; send them
		// through the full single-game path (which validates strictly) rather
		// than indexing blindly.
		if len(game.Competitions) == 0 || len(game.Competitions[0].Competitors) < 2 {
			newGames = append(newGames, game)
			continue
		}

		teams := game.Competitions[0]
		home := teams.Competitors[0]
		away := teams.Competitors[1]
		if home.HomeAway == "away" {
			home, away = away, home
		}
		if existingGame.Retry == 1 {
			// A previous fetch failed; always retry regardless of score match.
			newGames = append(newGames, game)
		} else if existingGame.HomeScore != home.Score || existingGame.AwayScore != away.Score {
			newGames = append(newGames, game)
		}
	}

	return newGames, nil
}

// The functions below map the game package's domain structs onto the GORM
// persistence models. The mapping lives here (not in game/) so the parser
// stays free of database concerns.

func gameInfoToDB(in game.Info, sp sport.Sport) database.Game {
	return database.Game{
		GameID:     in.GameID,
		StartTime:  in.StartTime,
		Sport:      sp,
		Neutral:    in.Neutral,
		ConfGame:   in.ConfGame,
		Season:     in.Season,
		Week:       in.Week,
		Postseason: in.Postseason,
		HomeID:     in.HomeID,
		HomeScore:  in.HomeScore,
		AwayID:     in.AwayID,
		AwayScore:  in.AwayScore,
	}
}

func teamStatsToDB(in []game.TeamGameStats) []database.TeamGameStats {
	out := make([]database.TeamGameStats, 0, len(in))
	for _, s := range in {
		out = append(out, database.TeamGameStats{
			GameID:             s.GameID,
			TeamID:             s.TeamID,
			Score:              s.Score,
			Drives:             s.Drives,
			OffensiveDrivesV1:  s.OffensiveDrivesV1,
			PassYards:          s.PassYards,
			Completions:        s.Completions,
			CompletionAttempts: s.CompletionAttempts,
			RushYards:          s.RushYards,
			RushAttempts:       s.RushAttempts,
			FirstDowns:         s.FirstDowns,
			ThirdDowns:         s.ThirdDowns,
			ThirdDownsConv:     s.ThirdDownsConv,
			FourthDowns:        s.FourthDowns,
			FourthDownsConv:    s.FourthDownsConv,
			Fumbles:            s.Fumbles,
			Interceptions:      s.Interceptions,
			Possession:         s.Possession,
			Penalties:          s.Penalties,
			PenaltyYards:       s.PenaltyYards,
		})
	}
	return out
}

func passingStatsToDB(in []game.PassingStats) []database.PassingStats {
	out := make([]database.PassingStats, 0, len(in))
	for _, s := range in {
		out = append(out, database.PassingStats{
			PlayerID:      s.PlayerID,
			TeamID:        s.TeamID,
			GameID:        s.GameID,
			Completions:   s.Completions,
			Attempts:      s.Attempts,
			Yards:         s.Yards,
			Touchdowns:    s.Touchdowns,
			Interceptions: s.Interceptions,
		})
	}
	return out
}

func rushingStatsToDB(in []game.RushingStats) []database.RushingStats {
	out := make([]database.RushingStats, 0, len(in))
	for _, s := range in {
		out = append(out, database.RushingStats{
			PlayerID:   s.PlayerID,
			TeamID:     s.TeamID,
			GameID:     s.GameID,
			Carries:    s.Carries,
			RushYards:  s.RushYards,
			RushLong:   s.RushLong,
			Touchdowns: s.Touchdowns,
		})
	}
	return out
}

func receivingStatsToDB(in []game.ReceivingStats) []database.ReceivingStats {
	out := make([]database.ReceivingStats, 0, len(in))
	for _, s := range in {
		out = append(out, database.ReceivingStats{
			PlayerID:   s.PlayerID,
			TeamID:     s.TeamID,
			GameID:     s.GameID,
			Receptions: s.Receptions,
			RecYards:   s.RecYards,
			RecLong:    s.RecLong,
			Touchdowns: s.Touchdowns,
		})
	}
	return out
}

func fumbleStatsToDB(in []game.FumbleStats) []database.FumbleStats {
	out := make([]database.FumbleStats, 0, len(in))
	for _, s := range in {
		out = append(out, database.FumbleStats{
			PlayerID:    s.PlayerID,
			TeamID:      s.TeamID,
			GameID:      s.GameID,
			Fumbles:     s.Fumbles,
			FumblesLost: s.FumblesLost,
			FumblesRec:  s.FumblesRec,
		})
	}
	return out
}

func defensiveStatsToDB(in []game.DefensiveStats) []database.DefensiveStats {
	out := make([]database.DefensiveStats, 0, len(in))
	for _, s := range in {
		out = append(out, database.DefensiveStats{
			PlayerID:       s.PlayerID,
			TeamID:         s.TeamID,
			GameID:         s.GameID,
			PassesDef:      s.PassesDef,
			QBHurries:      s.QBHurries,
			Sacks:          s.Sacks,
			SoloTackles:    s.SoloTackles,
			Touchdowns:     s.Touchdowns,
			TacklesForLoss: s.TacklesForLoss,
			TotalTackles:   s.TotalTackles,
		})
	}
	return out
}

func interceptionStatsToDB(in []game.InterceptionStats) []database.InterceptionStats {
	out := make([]database.InterceptionStats, 0, len(in))
	for _, s := range in {
		out = append(out, database.InterceptionStats{
			PlayerID:      s.PlayerID,
			TeamID:        s.TeamID,
			GameID:        s.GameID,
			Interceptions: s.Interceptions,
			Touchdowns:    s.Touchdowns,
			IntYards:      s.IntYards,
		})
	}
	return out
}

func returnStatsToDB(in []game.ReturnStats) []database.ReturnStats {
	out := make([]database.ReturnStats, 0, len(in))
	for _, s := range in {
		out = append(out, database.ReturnStats{
			PlayerID:   s.PlayerID,
			TeamID:     s.TeamID,
			GameID:     s.GameID,
			PuntKick:   s.PuntKick,
			ReturnNo:   s.ReturnNo,
			Touchdowns: s.Touchdowns,
			RetYards:   s.RetYards,
			RetLong:    s.RetLong,
		})
	}
	return out
}

func kickStatsToDB(in []game.KickStats) []database.KickStats {
	out := make([]database.KickStats, 0, len(in))
	for _, s := range in {
		out = append(out, database.KickStats{
			PlayerID: s.PlayerID,
			TeamID:   s.TeamID,
			GameID:   s.GameID,
			FGA:      s.FGA,
			FGM:      s.FGM,
			FGLong:   s.FGLong,
			XPA:      s.XPA,
			XPM:      s.XPM,
			Points:   s.Points,
		})
	}
	return out
}

func puntStatsToDB(in []game.PuntStats) []database.PuntStats {
	out := make([]database.PuntStats, 0, len(in))
	for _, s := range in {
		out = append(out, database.PuntStats{
			PlayerID:   s.PlayerID,
			TeamID:     s.TeamID,
			GameID:     s.GameID,
			PuntLong:   s.PuntLong,
			PuntNo:     s.PuntNo,
			PuntYards:  s.PuntYards,
			Touchbacks: s.Touchbacks,
			Inside20:   s.Inside20,
		})
	}
	return out
}

const (
	gameIDColumn       = "game_id"
	legacyDrivesColumn = "drives"
)

// gameConflictGuard is the write-side predicate that keeps a game_id from
// crossing sports. games.game_id is globally unique and the dependent stat
// tables key on it, so a conflicting upsert must never rewrite an incumbent
// row that belongs to another sport. The WHERE clause is evaluated against
// the conflicting row inside the INSERT ... ON CONFLICT statement itself,
// making the check atomic with the write: a zero affected-row count proves
// the only conflicting row was another sport's and nothing was written, with
// no window for a concurrent insert to slip between a preflight read and the
// upsert.
func gameConflictGuard(sp sport.Sport) clause.Where {
	return clause.Where{Exprs: []clause.Expression{
		gorm.Expr("games.sport = ?", string(sp)),
	}}
}

// crossSportCollision builds the refusal error for a game_id already stored
// under a different sport, best-effort naming the incumbent sport. The guard
// clause (not this read) is what actually prevented the write.
func crossSportCollision(tx *gorm.DB, gameID int64, incoming sport.Sport) error {
	var incumbent database.Game
	if err := tx.Select("sport").Where("game_id = ?", gameID).First(&incumbent).Error; err == nil {
		return fmt.Errorf("game %d already stored as sport %q; refusing cross-sport game_id collision from %q",
			gameID, incumbent.Sport, incoming)
	}
	return fmt.Errorf("game %d already stored under a different sport; refusing cross-sport game_id collision from %q",
		gameID, incoming)
}

func (u *Updater) insertGameInfo(parsed *game.ParsedGameInfo) error {
	if parsed == nil {
		return errors.New("game nil")
	}

	sp := u.sportDB()
	dbGameInfo := gameInfoToDB(parsed.Info, sp)
	if rule, protected := u.duplicateRule(dbGameInfo.GameID); protected {
		sourceDetail := ""
		if !rule.matchesHeader(dbGameInfo) {
			sourceDetail = "source parsed identity mismatch"
		}
		return u.protectedDuplicate(rule, sourceDetail).refusal()
	}

	// Upsert specs in FK-satisfying order: the game row must be inserted
	// before the stats rows that reference it. Adding a stats table is one
	// entry here; conflictColumns overrides the inferred conflict target when
	// a table's unique key needs explicit columns.
	return u.db.Transaction(func(tx *gorm.DB) error {
		// The game row is written first with a sport-guarded conflict clause:
		// a same-sport conflict updates the incumbent (score correction, retry
		// reset), while a cross-sport collision affects zero rows and the
		// refusal aborts the transaction, so no dependent stat rows are written.
		res := tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: gameIDColumn}},
			UpdateAll: true,
			Where:     gameConflictGuard(sp),
		}).Create(&dbGameInfo)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return crossSportCollision(tx, dbGameInfo.GameID, sp)
		}

		teamSet, err := teamStatsConflictSet(tx)
		if err != nil {
			return fmt.Errorf("building team_game_stats conflict set: %w", err)
		}

		specs := []upsertSpec{
			{
				value: teamStatsToDB(parsed.TeamStats),
				conflictColumns: []clause.Column{
					{Name: gameIDColumn}, {Name: "team_id"},
				},
				conflictSet: &teamSet,
			},
			{value: passingStatsToDB(parsed.PassingStats)},
			{value: rushingStatsToDB(parsed.RushingStats)},
			{value: receivingStatsToDB(parsed.ReceivingStats)},
			{value: fumbleStatsToDB(parsed.FumbleStats)},
			{value: defensiveStatsToDB(parsed.DefensiveStats)},
			{value: interceptionStatsToDB(parsed.InterceptionStats)},
			{
				value: returnStatsToDB(parsed.ReturnStats),
				conflictColumns: []clause.Column{
					{Name: "player_id"},
					{Name: "team_id"},
					{Name: gameIDColumn},
					{Name: "punt_kick"},
				},
			},
			{value: kickStatsToDB(parsed.KickStats)},
			{value: puntStatsToDB(parsed.PuntStats)},
		}
		return upsertAll(tx, specs)
	})
}

// upsertSpec describes one upsert: the value to insert, optionally the
// explicit conflict-target columns (nil lets the database infer them), and
// optionally an explicit DO UPDATE assignment set that replaces the default
// update-everything behavior (used where some columns must survive a
// conflict unchanged).
type upsertSpec struct {
	value           any
	conflictColumns []clause.Column
	conflictSet     *clause.Set
}

// upsertAll runs each spec as an upsert (OnConflict UpdateAll) within the
// given transaction, skipping empty slices. Specs must be ordered so parent
// rows (e.g. the game) are inserted before rows that reference them.
func upsertAll(tx *gorm.DB, specs []upsertSpec) error {
	for _, spec := range specs {
		if isEmptyUpsert(spec.value) {
			continue // nothing to insert for this stats table
		}
		onConflict := clause.OnConflict{
			Columns: spec.conflictColumns,
		}
		if spec.conflictSet != nil {
			onConflict.DoUpdates = *spec.conflictSet
		} else {
			onConflict.UpdateAll = true // upsert
		}
		if err := tx.
			Clauses(onConflict).
			Create(spec.value).Error; err != nil {
			return err
		}
	}
	return nil
}

// teamStatsConflictSet builds the ON CONFLICT DO UPDATE assignments for
// team_game_stats upserts. Three column classes behave differently:
//
//   - ordinary stat columns take the incoming value, so score corrections
//     and reimports still update them;
//   - the legacy heuristic `drives` column is never rewritten by an upsert.
//     Its historical positives came from a retired importer that used a
//     different definition, and current parses leave it zero — an
//     unguarded update would silently erase history on any reimport;
//   - `offensive_drives_v1` falls back to the incumbent value when the
//     incoming count is unknown (NULL): an unavailable chart must not
//     clobber a previously verified count, while a known incoming value is a
//     valid correction and overwrites.
//
// The whole guard is part of the single INSERT ... ON CONFLICT statement, so
// the read-modify-write is atomic on both PostgreSQL and SQLite.
func teamStatsConflictSet(tx *gorm.DB) (clause.Set, error) {
	sch, err := schema.Parse(&database.TeamGameStats{}, &schemaCache, tx.NamingStrategy)
	if err != nil {
		return nil, err
	}
	set := make(clause.Set, 0, len(sch.Fields))
	for _, field := range sch.Fields {
		if field.PrimaryKey {
			continue
		}
		switch field.DBName {
		case legacyDrivesColumn:
			continue // legacy heuristic count survives every upsert
		case "offensive_drives_v1":
			set = append(set, clause.Assignment{
				Column: clause.Column{Name: field.DBName},
				Value: gorm.Expr(
					"COALESCE(EXCLUDED.offensive_drives_v1, team_game_stats.offensive_drives_v1)"),
			})
		default:
			set = append(set, clause.Assignment{
				Column: clause.Column{Name: field.DBName},
				Value:  gorm.Expr("EXCLUDED." + field.DBName),
			})
		}
	}
	return set, nil
}

// schemaCache backs schema.Parse for teamStatsConflictSet
// (parse is cached process-wide; the model never changes at runtime).
var schemaCache sync.Map //nolint:gochecknoglobals // immutable gorm schema cache, like espn clients

// isEmptyUpsert reports whether an upsert value carries no rows. Single-model
// values (structs, or pointers to structs) are always inserted; slices are
// skipped when empty.
func isEmptyUpsert(v any) bool {
	rv := reflect.ValueOf(v)
	if rv.Kind() == reflect.Pointer {
		rv = rv.Elem()
	}
	if rv.Kind() != reflect.Slice {
		return false
	}
	return rv.Len() == 0
}

const gamesBatchSize = 100

// FailedGame records a game whose ESPN fetch failed.
type FailedGame struct {
	GameID int64
	Err    error
}

// GameUpdateResult separates successfully persisted games from per-game
// failures so callers can report partial results instead of silently
// dropping them. Fetch failures are also persisted with retry=1 (see
// markGameRetry) so the next update cycle re-fetches them. Known-event
// protection skips are reported in Skipped; they are never fetched, retried,
// or written.
type GameUpdateResult struct {
	Processed []int64
	Failed    []FailedGame
	Skipped   []ProtectedGame
}

// FailedIDs returns the IDs of games that failed to fetch.
func (r *GameUpdateResult) FailedIDs() []int64 {
	ids := make([]int64, len(r.Failed))
	for i, f := range r.Failed {
		ids[i] = f.GameID
	}
	return ids
}

// SkippedIDs returns the IDs of games refused by known-event protection.
func (r *GameUpdateResult) SkippedIDs() []int64 {
	ids := make([]int64, len(r.Skipped))
	for i, p := range r.Skipped {
		ids[i] = p.GameID
	}
	return ids
}

// markGameRetry durably records a failed fetch using the games.retry column
// so the game is re-fetched on the next update cycle. If the game already has
// a row, only the retry flag is updated; otherwise a minimal row is seeded
// from the schedule entry. A successful later fetch clears the flag because
// insertGameInfo upserts the full row (retry defaults to 0). The conflict
// clause carries the same write-side sport guard as insertGameInfo so a
// game_id owned by another sport is never flagged; the zero affected-row
// count is reported as a cross-sport collision.
func (u *Updater) markGameRetry(g espn.Game) error {
	if rule, protected := u.duplicateRule(g.ID); protected {
		return u.protectedDuplicate(rule, rule.scheduleSourceDetail(g)).refusal()
	}

	retry := &database.Game{GameID: g.ID, Sport: u.sportDB(), Retry: 1}

	if len(g.Competitions) > 0 && len(g.Competitions[0].Competitors) >= 2 {
		comp := g.Competitions[0]
		home, away := comp.Competitors[0], comp.Competitors[1]
		if home.HomeAway == "away" {
			home, away = away, home
		}
		retry.HomeID = home.ID
		retry.AwayID = away.ID
		retry.HomeScore = home.Score
		retry.AwayScore = away.Score
	}

	res := u.db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: gameIDColumn}},
		DoUpdates: clause.Assignments(map[string]any{"retry": 1}),
		Where:     gameConflictGuard(u.sportDB()),
	}).Create(retry)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return crossSportCollision(u.db, g.ID, u.sportDB())
	}
	return nil
}

func (u *Updater) processGames(ctx context.Context, games []espn.Game) (*GameUpdateResult, error) {
	result := &GameUpdateResult{}

	for start := 0; start < len(games); start += gamesBatchSize {
		end := min(start+gamesBatchSize, len(games))
		batch := games[start:end]

		for _, g := range batch {
			// Known-event protection is enforced before any summary fetch so a
			// protected import can never create a retry row or touch canonical
			// stats. Unlike the retired abort-on-first behavior, the rest of
			// the batch still imports normally.
			if rule, protected := u.duplicateRule(g.ID); protected {
				result.Skipped = append(result.Skipped, u.protectedDuplicate(rule, rule.scheduleSourceDetail(g)))
				continue
			}

			stats, err := game.GetSingleGame(ctx, u.espn, u.logger, g.ID)
			if err != nil {
				u.logger.Warnf("skipping game %d: %v", g.ID, err)
				result.Failed = append(result.Failed, FailedGame{GameID: g.ID, Err: err})
				if markErr := u.markGameRetry(g); markErr != nil {
					u.logger.Errorf("failed to mark game %d for retry: %v", g.ID, markErr)
				}
				continue
			}
			if err := u.insertGameInfo(stats); err != nil {
				return result, fmt.Errorf("persisting game %d: %w", g.ID, err)
			}
			result.Processed = append(result.Processed, stats.Info.GameID)
			u.espn.Throttle(ctx)
		}

		u.logger.Infof("processed %d/%d games", end, len(games))
	}

	return result, nil
}

func (u *Updater) UpdateCurrentWeek(ctx context.Context) (*GameUpdateResult, error) {
	games, err := game.GetCurrentWeekGames(ctx, u.espn)
	if err != nil {
		return nil, err
	}

	games, err = u.checkGames(games)
	if err != nil {
		return nil, err
	}

	return u.processGames(ctx, games)
}

func (u *Updater) UpdateGamesForYear(ctx context.Context, year int64) (*GameUpdateResult, error) {
	games, err := game.GetGamesForSeason(ctx, u.espn, year)
	if err != nil {
		return nil, err
	}

	games, err = u.checkGames(games)
	if err != nil {
		return nil, err
	}

	return u.processGames(ctx, games)
}

func (u *Updater) UpdateSingleGame(ctx context.Context, gameID int64) error {
	if rule, protected := u.duplicateRule(gameID); protected {
		return u.protectedDuplicate(rule, "").refusal()
	}

	gameStats, err := game.GetSingleGame(ctx, u.espn, u.logger, gameID)
	if err != nil {
		return err
	}

	return u.insertGameInfo(gameStats)
}
