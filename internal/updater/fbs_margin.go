package updater

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"gorm.io/gorm"

	"github.com/robby-barton/stats-go/internal/database"
	"github.com/robby-barton/stats-go/internal/marginrating"
	marginload "github.com/robby-barton/stats-go/internal/marginrating/load"
	"github.com/robby-barton/stats-go/internal/ranking"
	"github.com/robby-barton/stats-go/internal/ranking/load"
	"github.com/robby-barton/stats-go/internal/sport"
)

// ---------------------------------------------------------------------------
// Live FBS margin rating (scheduled football worker only)
// ---------------------------------------------------------------------------

// marginModelVersionV1 pins the retired version-1 series
// (fbs-margin-week-rating/1) still stored in fbs_margin_week_ratings. That
// table is officially retained for rollback and analysis; nothing in this
// build reads or writes it.
const marginModelVersionV1 = "fbs-margin-week-rating/1"

// marginModelVersion pins the rating math that produced the stored points
// for the versioned series this build writes (table
// fbs_margin_rating_snapshots). The marginrating model constants are frozen
// by contract (see docs/ncaaf-margin-rating.md); version 2 changes only the
// historical scope (1935 warm-up, donor kickoffs back to the pinned 1900
// floor), never the math, and a future change to the math must bump this
// version again so old rows stay identifiable as old. Nothing reads this
// table to change any ranking, SRS, or composite number: it is a persisted
// research snapshot, written only by the scheduled football worker.
// stats-web keeps reading the published rankings unchanged.
const marginModelVersion = "fbs-margin-week-rating/2"

// marginKickoffFloor is the version-2 donor kickoff floor, shared with the
// historical backfill: real historical kickoffs from 1900 onward (very often
// exactly midnight) are usable donors, while zero/sentinel start times and
// any pre-1900 instant stay rejected. It must equal the loader's pinned
// HistoricKickoffFloor; duplicating one immutable instant keeps the updater
// independent of loader internals.
//
//nolint:gochecknoglobals // immutable, computed once; matches the loader's pinned-boundary convention
var marginKickoffFloor = time.Date(1900, time.January, 1, 0, 0, 0, 0, time.UTC)

// marginDonorRowBound caps the donor game rows one margin computation may
// read, mirroring the comparison CLI's ceiling: a scheduled task must never
// issue an unbounded scan. The version-2 prior chain spans the 1935 warm-up
// onward (~50-60K eligible donor rows at full history), so the bound is the
// same 131072 ceiling the backfill uses; the prior input consumes its rows
// from this bound first, the same-season window read gets the remainder, and
// the combined read fails closed if it would exceed the bound.
const marginDonorRowBound = 131072

// marginCapture carries the baseline's exact window key, cutoff, and FBS
// field into the optional work after publication. Capturing does no I/O, so
// a failed candidate query can never poison the baseline transaction.
type marginCapture struct {
	// skipReason records a normal, expected skip (no persisted window, an
	// unsupported phase, a season without same-season games, a warm-up-era
	// season): nothing is stored and the run stays a success.
	skipReason string
	err        error
	window     marginWindow
}

type marginWindow struct {
	year       int64
	week       int64
	postseason int64
	cutoff     time.Time
	teamIDs    []int64
}

// marginSnapshot is one computed shadow snapshot: the incumbent's actual
// published key (year/week/postseason of the staged FBS rows), the resolved
// window cutoff every included donor game kicked off at or before, and one
// row per field team.
type marginSnapshot struct {
	marginWindow
	rows []database.FBSMarginRatingSnapshot
}

// captureMarginWindow records the actual FBS publication slot before the
// baseline commits. The shadow never re-resolves the window and never does
// database work inside the baseline transaction.
func captureMarginWindow(
	capture *marginCapture,
	in ranking.Input,
	window load.Window,
	teams ranking.TeamList,
	clock time.Time,
	latest bool,
) {
	skip := func(reason string) {
		if capture.skipReason == "" {
			capture.skipReason = reason
		}
	}
	fail := func(err error) {
		if capture.err == nil {
			capture.err = err
		}
	}

	if !latest {
		// Defensive: the capture is only wired onto the scheduled latest
		// window; an explicit-week call must never stage a snapshot.
		skip("margin rating capture requested for a non-latest window")
		return
	}
	if !window.Found {
		skip("no persisted game resolved the latest window")
		return
	}
	if window.Season != in.Year {
		// A season whose games have not started resolves its latest window
		// from an earlier season: there is no same-season window yet.
		skip(fmt.Sprintf("the latest window resolves from season %d, not the loaded season %d",
			window.Season, in.Year))
		return
	}
	if window.Postseason != 0 && window.Postseason != 1 {
		// Preseason (-1) anchors and any future phase are unsupported.
		skip(fmt.Sprintf("unsupported stored phase %d", window.Postseason))
		return
	}
	if window.Kickoff.After(clock) {
		// No future kickoffs: a bad stored kickoff must not enter a
		// snapshot claimed to be computed "through" it.
		skip(fmt.Sprintf("latest kickoff %s is after the observed clock %s",
			window.Kickoff.UTC().Format(time.RFC3339), clock.UTC().Format(time.RFC3339)))
		return
	}
	if in.StartTime.IsZero() {
		skip("the resolved window has no cutoff")
		return
	}
	if in.Year <= marginrating.WarmUpSeasonV2 {
		skip(fmt.Sprintf("season %d is at or before the warm-up season %d",
			in.Year, marginrating.WarmUpSeasonV2))
		return
	}

	// The snapshot key is the key the incumbent actually published, taken
	// from the staged FBS rows themselves rather than the raw window fields;
	// a disagreement with the resolved input fails closed.
	keyYear, keyWeek, keyPost, ok := stagedKey(teams)
	if !ok {
		fail(errors.New("the staged FBS rows carry no common window key"))
		return
	}
	wantPost := int64(0)
	if in.Postseason {
		wantPost = 1
	}
	if keyYear != in.Year || keyWeek != in.Week || keyPost != wantPost {
		fail(fmt.Errorf("published key %d/%d/%d disagrees with the resolved window %d/%d/%d",
			keyYear, keyWeek, keyPost, in.Year, in.Week, wantPost))
		return
	}

	// The rated field is exactly the FBS field the incumbent ranked; a
	// divergence from the loader's FBS set fails closed.
	staged := make([]int64, 0, len(teams))
	for id := range teams {
		staged = append(staged, id)
	}
	slices.Sort(staged)
	fbsIDs := slices.Clone(load.FBSIDs(in.Teams))
	slices.Sort(fbsIDs)
	if !slices.Equal(staged, fbsIDs) {
		fail(fmt.Errorf("the ranked field (%d teams) diverges from the input's FBS set (%d teams)",
			len(staged), len(fbsIDs)))
		return
	}

	capture.window = marginWindow{year: keyYear, week: keyWeek, postseason: keyPost, cutoff: in.StartTime, teamIDs: staged}
}

// calculateMarginSnapshot reads the bounded historical and live inputs from
// one database snapshot, using only the window captured before publication.
func calculateMarginSnapshot(db *gorm.DB, w marginWindow) (*marginSnapshot, error) {
	var history marginrating.History
	var current marginrating.History
	var opts *sql.TxOptions
	if db.Name() == postgresDialect {
		opts = &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead}
	}
	err := db.Transaction(func(tx *gorm.DB) error {
		input, err := marginload.PriorInputScoped(
			tx, marginrating.WarmUpSeasonV2, w.year, marginDonorRowBound, marginKickoffFloor)
		if err != nil {
			return fmt.Errorf("donor input: %w", err)
		}
		history = input.History
		games, err := marginload.WindowGamesThroughScoped(
			tx, w.year, w.cutoff, marginDonorRowBound-input.GameRows, marginKickoffFloor)
		if err != nil {
			return fmt.Errorf("same-season donor rows: %w", err)
		}
		current = marginrating.History{
			Membership: marginrating.Membership{w.year: history.Membership[w.year]},
			Games:      map[int64][]marginrating.Game{w.year: games},
		}
		return nil
	}, opts)
	if err != nil {
		return nil, err
	}

	prior, err := marginrating.Prepare(w.year, marginrating.WarmUpSeasonV2, history)
	if err != nil {
		return nil, fmt.Errorf("prepared prior: %w", err)
	}
	field := make([]marginrating.FieldTeam, 0, len(w.teamIDs))
	for _, id := range w.teamIDs {
		if !current.Membership.FBS(w.year, id) {
			return nil, fmt.Errorf("published FBS team %d no longer has FBS membership for %d", id, w.year)
		}
		field = append(field, marginrating.FieldTeam{ID: id})
	}
	rating, err := marginrating.ComputeWithPriorThrough(prior, field, w.cutoff, current)
	if err != nil {
		return nil, fmt.Errorf("candidate solve: %w", err)
	}

	rows := make([]database.FBSMarginRatingSnapshot, 0, len(rating.Field))
	for _, id := range rating.Field {
		rows = append(rows, database.FBSMarginRatingSnapshot{
			Sport:          sport.Football,
			TeamID:         id,
			Year:           w.year,
			Week:           w.week,
			Postseason:     w.postseason,
			RatingPoints:   rating.Ratings[id],
			RatingRank:     rating.Ranks[id],
			ThroughKickoff: w.cutoff,
			ModelVersion:   marginModelVersion,
		})
	}
	return &marginSnapshot{marginWindow: w, rows: rows}, nil
}

// stagedKey returns the common (year, week, postseason) window key of the
// staged ranking rows. It reports false when the list is empty or the rows
// disagree.
func stagedKey(teams ranking.TeamList) (int64, int64, int64, bool) {
	var year, week, post int64
	first := true
	for _, team := range teams {
		if first {
			year, week, post = team.Year, team.Week, team.Postseason
			first = false
			continue
		}
		if team.Year != year || team.Week != week || team.Postseason != post {
			return 0, 0, 0, false
		}
	}
	return year, week, post, !first
}

// publishMarginSnapshot persists the captured candidate after the baseline
// publication committed. It never fails the run and never touches the
// published ranking rows: a candidate or write failure only leaves the
// previously stored snapshot in place (reported as old, never claimed
// current). The write runs in its own publication-serialized transaction —
// the shared advisory xact lock on PostgreSQL, the up-front write lock on
// SQLite — so shadow writes serialize with the opted-in prior publication
// and with each other, and a partial roster can never become visible.
func (u *Updater) publishMarginSnapshot(capture *marginCapture) {
	if capture == nil {
		return
	}
	if capture.err != nil {
		u.logger.Warnf("fbs margin rating: no new snapshot was computed (%v); "+
			"any previously stored snapshot is unchanged", capture.err)
		return
	}
	if capture.skipReason != "" {
		u.logger.Infof("fbs margin rating: skipped: %s", capture.skipReason)
		return
	}
	if len(capture.window.teamIDs) == 0 {
		return
	}
	snap, err := calculateMarginSnapshot(u.db, capture.window)
	if err != nil {
		u.logger.Warnf("fbs margin rating: no new snapshot was computed (%v); "+
			"any previously stored snapshot is unchanged", err)
		return
	}
	if err := publicationTransaction(u.db, func(tx *gorm.DB) error {
		return replaceMarginSnapshots(tx, snap)
	}); err != nil {
		u.logger.Warnf("fbs margin rating: storing the snapshot failed (%v); "+
			"any previously stored snapshot is unchanged", err)
		return
	}
	u.logger.Infof("fbs margin rating: stored %d rows for %d week %d (postseason %d) "+
		"through kickoff %s, model %s",
		len(snap.rows), snap.year, snap.week, snap.postseason,
		snap.cutoff.UTC().Format(time.RFC3339), marginModelVersion)
}

// replaceMarginSnapshots replaces one window's snapshot rows atomically,
// filtered to exactly the writer's model version: the select (stale guard)
// and the delete never see another version's rows, so separately versioned
// series coexist in one table without ever mutating each other. The delete
// is still bounded to the exact published window key (never a broad delete,
// never another phase or week), so stale team IDs from a shrunken field
// disappear with the replacement and every other window's, version's, and
// older snapshot's rows are untouched. A stored snapshot of the same version
// through a later cutoff is newer than the candidate, so it is refused
// rather than rolled back to a stale window.
func replaceMarginSnapshots(tx *gorm.DB, snap *marginSnapshot) error {
	// The stored cutoffs are read per row rather than through a MAX()
	// aggregate: SQLite returns aggregated timestamps as strings, and the
	// guard must behave identically on both dialects. The window is one
	// roster-sized set of rows, so reading them all is bounded.
	var stored []database.FBSMarginRatingSnapshot
	if err := tx.
		Select("through_kickoff").
		Where("sport = ? and year = ? and week = ? and postseason = ? and model_version = ?",
			sport.Football, snap.year, snap.week, snap.postseason, marginModelVersion).
		Find(&stored).Error; err != nil {
		return fmt.Errorf("fbs margin rating: checking the stored window: %w", err)
	}
	for _, row := range stored {
		if row.ThroughKickoff.After(snap.cutoff) {
			return fmt.Errorf("fbs margin rating: refusing stale overwrite of window %d/%d/%d: "+
				"a snapshot through the later cutoff %s is already stored (candidate cutoff %s)",
				snap.year, snap.week, snap.postseason,
				row.ThroughKickoff.UTC().Format(time.RFC3339), snap.cutoff.UTC().Format(time.RFC3339))
		}
	}
	if err := tx.
		Where("sport = ? and year = ? and week = ? and postseason = ? and model_version = ?",
			sport.Football, snap.year, snap.week, snap.postseason, marginModelVersion).
		Delete(&database.FBSMarginRatingSnapshot{}).Error; err != nil {
		return fmt.Errorf("fbs margin rating: clearing the window %d/%d/%d snapshot: %w",
			snap.year, snap.week, snap.postseason, err)
	}
	if len(snap.rows) == 0 {
		return errors.New("fbs margin rating: refusing to store an empty snapshot")
	}
	if err := tx.CreateInBatches(snap.rows, 1000).Error; err != nil {
		return fmt.Errorf("fbs margin rating: storing the window %d/%d/%d snapshot: %w",
			snap.year, snap.week, snap.postseason, err)
	}
	return nil
}
