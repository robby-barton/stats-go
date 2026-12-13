package updater

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"gorm.io/gorm"

	"github.com/robby-barton/stats-go/internal/database"
	"github.com/robby-barton/stats-go/internal/espn"
	"github.com/robby-barton/stats-go/internal/marginrating"
	marginload "github.com/robby-barton/stats-go/internal/marginrating/load"
	"github.com/robby-barton/stats-go/internal/ranking/load"
	"github.com/robby-barton/stats-go/internal/sport"
)

// ---------------------------------------------------------------------------
// Historical FBS margin-rating backfill (one-shot, fill-only)
//
// The scheduled football worker stores one FBS margin-rating snapshot per
// live window in the versioned table fbs_margin_rating_snapshots (model
// version fbs-margin-week-rating/2, warm-up season 1935, donor kickoffs back
// to the pinned 1900 floor). This backfill computes the same model (identical
// constants, identical prior chain, identical donor SQL contract, identical
// model version) for every already-published historical FBS window and fills
// the snapshot table where no snapshot of its model version exists yet — the
// 1936 first published season onward; 1935 (the warm-up) is reported
// unresolved. It is strictly fill-only: a stored snapshot window of any age
// is never overwritten, mutated, or deleted, the current live-owned latest
// window is never filled, and only fbs_margin_rating_snapshots is ever
// written (version-filtered, so other versions' rows are never touched).
// The retired version-1 table fbs_margin_week_ratings and team_week_results,
// the published rankings, and every other table stay byte-for-byte unchanged.
//
// What is reconstructed is event time, not knowledge time: every cutoff is
// resolved from the current games rows (the production historical cutoff for
// exact ESPN week anchors, or the previous regular/postseason week's latest
// stored kickoff for windows the live scheduler published from its
// latest-window slot), not from anything recorded at the original publish
// time. Games that started before the cutoff but finished after it count as
// known, exactly as in the comparison CLI.
// ---------------------------------------------------------------------------

// marginBackfillSchema pins the emitted report format. Version 2 of the
// report format describes the versioned fbs_margin_rating_snapshots table
// and carries the run's model version.
const marginBackfillSchema = "fbs-margin-rating-backfill/2"

// marginBackfillRowBound caps the donor game rows one backfill season may
// read: the prior input consumes from this bound first and the season's
// same-season donor read gets the remainder, fail-closed. It matches the
// comparison CLI's ceiling; the version-2 prior chain spans the 1935 warm-up
// onward (~50-60K eligible donor rows at full history), which this bound
// still covers: a backfill season loads one prior input shared by every
// window of the season.
const marginBackfillRowBound = 131072

// marginBackfillKickoffFloor is the version-2 donor kickoff floor, shared
// with the live worker: an anchor kickoff at or before it is unusable exactly
// as donorGames would reject the row (zero/sentinel start times and pre-1900
// instants stay rejected; real historical kickoffs from 1900 onward — often
// exactly midnight — are usable). It must equal the loader's pinned
// HistoricKickoffFloor; duplicating one immutable instant keeps the backfill
// independent of loader internals.
//
//nolint:gochecknoglobals // immutable, computed once; matches the loader's pinned-boundary convention
var marginBackfillKickoffFloor = time.Date(1900, time.January, 1, 0, 0, 0, 0, time.UTC)

// Backfill window statuses. Every window of the report carries exactly one;
// the counts are derived from them and are deterministic for identical data.
const (
	// MarginBackfillFilled means the window was computed; with --apply it was
	// written, on a dry run it would have been.
	MarginBackfillFilled = "filled"
	// MarginBackfillExisting means shadow rows are already stored for the
	// window: fill-only, never overwritten (checked again under the
	// publication lock on --apply).
	MarginBackfillExisting = "existing"
	// MarginBackfillLiveOwned means the window is the scheduler-owned latest
	// window; the live worker owns it exclusively.
	MarginBackfillLiveOwned = "live-owned"
	// MarginBackfillUnresolved means no safe cutoff could be resolved
	// (including seasons at or before the warm-up): skipped without guessing.
	MarginBackfillUnresolved = "unresolved"
	// MarginBackfillUnsupportedPhase means the stored phase is not 0 or 1.
	MarginBackfillUnsupportedPhase = "unsupported-phase"
	// MarginBackfillError means a data or computation failure; nothing was
	// written for the window and a rerun retries it.
	MarginBackfillError = "error"
)

// MarginBackfillOptions configures one backfill run.
type MarginBackfillOptions struct {
	// Apply writes the computed snapshots. The default (false) is a dry run:
	// identical planning and computation, zero writes.
	Apply bool
	// FromYear/ToYear optionally bound the processed seasons (inclusive).
	// Zero means unbounded on that side. Pre-warm-up windows (1935 and
	// earlier for the version-2 series) are reported but never filled.
	FromYear int64
	ToYear   int64
}

// MarginBackfillKey is one published window key (sport is always ncaaf).
type MarginBackfillKey struct {
	Year       int64 `json:"year"`
	Week       int64 `json:"week"`
	Postseason int64 `json:"postseason"`
}

// MarginBackfillWindowReport is one enumerated window's outcome.
type MarginBackfillWindowReport struct {
	MarginBackfillKey
	Status string `json:"status"`
	// Cutoff is the resolved window cutoff (nil when unresolved). It is the
	// production historical cutoff for exact ESPN week anchors (donor games
	// strictly before it) and an anchor kickoff for inherited windows (donor
	// games through it, inclusive).
	Cutoff *time.Time `json:"cutoff,omitempty"`
	// Inclusive reports whether donor games kicking off exactly at the
	// cutoff enter the solve.
	Inclusive bool `json:"inclusive"`
	// Rows is the computed field size; RowsWritten counts actual inserts.
	Rows        int `json:"rows"`
	RowsWritten int `json:"rows_written"`
	// RosterMismatch reports that the stored team_week_results roster of the
	// key differs from the canonical same-season FBS field (informational:
	// the calculation always uses the canonical field).
	RosterMismatch bool   `json:"roster_mismatch"`
	Reason         string `json:"reason,omitempty"`
}

// MarginBackfillReport is the whole run's deterministic summary.
type MarginBackfillReport struct {
	Schema       string `json:"schema"`
	Apply        bool   `json:"apply"`
	WarmUpSeason int64  `json:"warm_up_season"`
	// SeasonFrom/SeasonTo are the processed season bounds after the optional
	// flags and the published keys (0 when nothing was processed).
	SeasonFrom int64 `json:"season_from"`
	SeasonTo   int64 `json:"season_to"`
	// LatestProtected is the live-owned latest window key resolved at plan
	// time (nil when none could be derived; see the limitations then).
	LatestProtected *MarginBackfillKey `json:"latest_protected,omitempty"`
	// ModelVersion is the model version stamped on every written row.
	ModelVersion string `json:"model_version"`
	// Counts.
	WindowsPublished   int `json:"windows_published"`
	WindowsFilled      int `json:"windows_filled"`
	RowsWritten        int `json:"rows_written"`
	SkippedExisting    int `json:"skipped_existing"`
	SkippedLiveOwned   int `json:"skipped_live_owned"`
	SkippedUnresolved  int `json:"skipped_unresolved"`
	SkippedUnsupported int `json:"skipped_unsupported_phase"`
	Failed             int `json:"failed"`
	// RosterMismatches counts windows whose stored roster differs from the
	// canonical FBS field.
	RosterMismatches int                          `json:"roster_mismatches"`
	Limitations      []string                     `json:"limitations"`
	Windows          []MarginBackfillWindowReport `json:"windows"`
}

// backfillLimitations states the fixed scope of the backfill.
func backfillLimitations() []string {
	return []string{
		"Event-time reconstruction, not knowledge-time: cutoffs are resolved " +
			"from the current games rows, never from anything recorded at the " +
			"original publish time; games that started before the cutoff but " +
			"finished after it are treated as known.",
		"Fill-only: a stored snapshot window of any age is never overwritten, " +
			"mutated, or deleted, and the scheduler-owned latest window is " +
			"never filled. Only fbs_margin_rating_snapshots is written, " +
			"version-filtered to this run's model version; the retired " +
			"version-1 table fbs_margin_week_ratings is never read or written.",
		"Tied games are excluded as donors (the donor SQL contract, unchanged " +
			"from version 1). Real historical ties — common before modern " +
			"overtime rules — are therefore excluded too; this is a documented " +
			"limitation of the model's historical scope, and no invented " +
			"corrections are applied.",
		"Exact regular-week anchors use the production historical cutoff with " +
			"strictly-before donor games (the comparison CLI convention); " +
			"windows without an exact anchor inherit the previous " +
			"regular/postseason week's latest stored kickoff with inclusive " +
			"donor games (the live latest-window convention).",
		"The rated field is the canonical same-season FBS field " +
			"(team_seasons joined to team_names), identical to production and " +
			"the comparison CLI; stored team_week_results rosters are used " +
			"only as authoritative window keys and for the informational " +
			"roster-mismatch count.",
		"No cutoff is ever guessed: a window without a safe anchor is reported " +
			"as unresolved and skipped, deterministically, on every rerun.",
	}
}

// marginBackfillPlan is one window's resolved plan and computed snapshot.
type marginBackfillPlan struct {
	key       MarginBackfillKey
	status    string
	cutoff    time.Time
	inclusive bool
	reason    string
	rows      []database.FBSMarginRatingSnapshot
	mismatch  bool
	// rowsWritten is the actual insert count of the write phase (0 on a dry
	// run and whenever the write was skipped or rolled back).
	rowsWritten int
}

// marginBackfillSeason is one season's plans in deterministic key order.
type marginBackfillSeason struct {
	year  int64
	plans []*marginBackfillPlan
}

// MarginRatingBackfill runs the historical FBS margin-rating backfill and
// returns its deterministic report. Dry run by default; --apply writes. The
// whole plan and computation read from one database snapshot (read-only
// repeatable read on PostgreSQL, a read transaction on SQLite), every write
// goes through publicationTransaction (the shared advisory-lock transaction
// on PostgreSQL), and the live-owned key and stored-row existence are
// rechecked under that lock so concurrent live writes always win and no
// shadow window is ever partially filled or mutated.
func (u *Updater) MarginRatingBackfill(opts MarginBackfillOptions) (*MarginBackfillReport, error) {
	if u.espn.SportInfo() != espn.CollegeFootball {
		return nil, errors.New("margin rating backfill: football updater required")
	}
	if opts.FromYear < 0 || opts.ToYear < 0 {
		return nil, fmt.Errorf("margin rating backfill: --from/--to must not be negative")
	}
	if opts.FromYear > 0 && opts.ToYear > 0 && opts.FromYear > opts.ToYear {
		return nil, fmt.Errorf("margin rating backfill: --from %d is after --to %d",
			opts.FromYear, opts.ToYear)
	}

	report := &MarginBackfillReport{
		Schema:       marginBackfillSchema,
		Apply:        opts.Apply,
		WarmUpSeason: marginrating.WarmUpSeasonV2,
		ModelVersion: marginModelVersion,
		Limitations:  backfillLimitations(),
		Windows:      []MarginBackfillWindowReport{},
	}
	now := nowFunc()

	var seasons []*marginBackfillSeason
	var liveKey MarginBackfillKey
	var liveOwned bool
	readOpts := u.backfillReadTxOptions()
	if err := u.db.Transaction(func(tx *gorm.DB) error {
		var err error
		liveKey, liveOwned, err = u.backfillLiveKey(tx, report)
		if err != nil {
			return err
		}
		seasons, err = u.planMarginBackfill(tx, opts, liveKey, liveOwned, now, report)
		return err
	}, readOpts); err != nil {
		return nil, err
	}

	if liveOwned {
		key := liveKey
		report.LatestProtected = &key
	}
	if opts.Apply {
		u.publishMarginBackfill(seasons)
	}
	for _, season := range seasons {
		for _, plan := range season.plans {
			u.tallyMarginBackfill(report, plan)
		}
	}
	if report.SeasonFrom == 0 && len(report.Windows) > 0 {
		report.SeasonFrom = report.Windows[0].Year
	}
	if report.SeasonTo == 0 && len(report.Windows) > 0 {
		report.SeasonTo = report.Windows[len(report.Windows)-1].Year
	}
	return report, nil
}

// backfillReadTxOptions returns read-only repeatable read on PostgreSQL (one
// consistent snapshot for the whole planning and computation) and nil on
// SQLite (an in-memory or file database is hermetic to the process already).
func (u *Updater) backfillReadTxOptions() *sql.TxOptions {
	if u.db.Name() == postgresDialect {
		return &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead}
	}
	return nil
}

// backfillLiveKey resolves the scheduler-owned latest window key with the
// exact production latest-window resolution. It reports false when no key
// can be derived (no stored games, a latest window resolving from an earlier
// season, or an unsupported stored phase) and records the reason as a
// limitation instead of guessing.
// report may be nil (the write-phase recheck must not duplicate plan-time
// limitations); nil only suppresses the notes, never the derivation.
func (u *Updater) backfillLiveKey(tx *gorm.DB, report *MarginBackfillReport) (MarginBackfillKey, bool, error) {
	note := func(format string, args ...any) {
		if report != nil {
			report.Limitations = append(report.Limitations, fmt.Sprintf(format, args...))
		}
	}
	in, window, err := load.InputWindow(load.Options{DB: tx, Sport: sport.Football})
	if err != nil {
		if errors.Is(err, load.ErrNoRankableGames) {
			return MarginBackfillKey{}, false, nil
		}
		return MarginBackfillKey{}, false,
			fmt.Errorf("margin rating backfill: resolving the live latest window: %w", err)
	}
	if !window.Found {
		note("No persisted game resolved the latest window, so no live-owned key was protected by resolution.")
		return MarginBackfillKey{}, false, nil
	}
	if window.Season != in.Year {
		note("The latest window resolves from season %d, not the current season %d; no current-season "+
			"live-owned key exists yet and the previous season's live snapshots are protected as stored rows.",
			window.Season, in.Year)
		return MarginBackfillKey{}, false, nil
	}
	if window.Postseason != 0 && window.Postseason != 1 {
		note("The latest window carries unsupported stored phase %d; the live-owned key could not be "+
			"derived by resolution, so only the stored-row guard protects it.", window.Postseason)
		return MarginBackfillKey{}, false, nil
	}
	post := int64(0)
	if in.Postseason {
		post = 1
	}
	return MarginBackfillKey{Year: in.Year, Week: in.Week, Postseason: post}, true, nil
}

// planMarginBackfill enumerates the published FBS window keys and resolves
// and computes every eligible one inside the caller's read snapshot.
func (u *Updater) planMarginBackfill(
	tx *gorm.DB,
	opts MarginBackfillOptions,
	liveKey MarginBackfillKey,
	liveOwned bool,
	now time.Time,
	report *MarginBackfillReport,
) ([]*marginBackfillSeason, error) {
	// The snapshot table must exist for a write; a dry run may plan before
	// the migration and simply reports every window as unfilled.
	present := marginSnapshotsTablePresent(tx)
	if !present && opts.Apply {
		return nil, errors.New("margin rating backfill: the fbs_margin_rating_snapshots table does not " +
			"exist yet; run migrate-schema before --apply")
	}

	keys, err := u.backfillPublishedKeys(tx)
	if err != nil {
		return nil, err
	}
	existing, err := u.backfillStoredKeys(tx, present)
	if err != nil {
		return nil, err
	}
	if !present {
		report.Limitations = append(report.Limitations,
			"Dry run before migration: the fbs_margin_rating_snapshots table does not exist yet, "+
				"so every window is planned as unfilled and nothing can be written.")
	}

	bySeason := map[int64][]MarginBackfillKey{}
	for _, key := range keys {
		if opts.FromYear > 0 && key.Year < opts.FromYear {
			continue
		}
		if opts.ToYear > 0 && key.Year > opts.ToYear {
			continue
		}
		bySeason[key.Year] = append(bySeason[key.Year], key)
		report.WindowsPublished++
	}

	seasons := make([]*marginBackfillSeason, 0, len(bySeason))
	seasonYears := make([]int64, 0, len(bySeason))
	for year := range bySeason {
		seasonYears = append(seasonYears, year)
	}
	slices.Sort(seasonYears)

	for _, year := range seasonYears {
		season := &marginBackfillSeason{year: year}
		for _, key := range bySeason[year] {
			season.plans = append(season.plans, u.planMarginBackfillWindow(
				tx, key, liveKey, liveOwned, existing, now))
		}
		if err := u.computeMarginBackfillSeason(tx, season); err != nil {
			return nil, fmt.Errorf("margin rating backfill: season %d: %w", year, err)
		}
		seasons = append(seasons, season)
	}
	return seasons, nil
}

// backfillPublishedKeys enumerates the distinct published FBS window keys
// from team_week_results: authoritative keys only, never a calculation
// input. Rows are read-only; the table is never written.
func (u *Updater) backfillPublishedKeys(tx *gorm.DB) ([]MarginBackfillKey, error) {
	var rows []MarginBackfillKey
	err := tx.Table("team_week_results").
		Select("distinct year, week, postseason").
		Where("sport = ? and fbs = ?", sport.Football, true).
		Order("year asc, postseason asc, week asc").
		Scan(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("margin rating backfill: enumerating published windows: %w", err)
	}
	return rows, nil
}

// marginSnapshotsTablePresent reports whether the versioned snapshot table
// exists. It is a read-only catalog probe, so a dry run can plan before the
// migration; --apply is refused instead.
func marginSnapshotsTablePresent(tx *gorm.DB) bool {
	return tx.Migrator().HasTable(&database.FBSMarginRatingSnapshot{})
}

// backfillStoredKeys enumerates the distinct snapshot windows that already
// have stored rows of this run's model version: fill-only means those are
// never touched, and other versions' rows are invisible (versions never
// mutate each other). present=false (dry run before the migration) skips the
// query entirely.
func (u *Updater) backfillStoredKeys(tx *gorm.DB, present bool) (map[MarginBackfillKey]bool, error) {
	if !present {
		return map[MarginBackfillKey]bool{}, nil
	}
	var rows []MarginBackfillKey
	err := tx.Table("fbs_margin_rating_snapshots").
		Select("distinct year, week, postseason").
		Where("sport = ? and model_version = ?", sport.Football, marginModelVersion).
		Scan(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("margin rating backfill: enumerating stored windows: %w", err)
	}
	stored := make(map[MarginBackfillKey]bool, len(rows))
	for _, key := range rows {
		stored[key] = true
	}
	return stored, nil
}

// planMarginBackfillWindow resolves one window's cutoff per the documented
// rules, or records a deterministic skip. Resolution never guesses: an
// unresolved window stays unresolved on every rerun.
func (u *Updater) planMarginBackfillWindow(
	tx *gorm.DB,
	key MarginBackfillKey,
	liveKey MarginBackfillKey,
	liveOwned bool,
	existing map[MarginBackfillKey]bool,
	now time.Time,
) *marginBackfillPlan {
	plan := &marginBackfillPlan{key: key}
	skip := func(status, reason string) {
		plan.status = status
		plan.reason = reason
	}

	switch {
	case key.Year <= marginrating.WarmUpSeasonV2:
		skip(MarginBackfillUnresolved, fmt.Sprintf(
			"season %d is at or before the warm-up season %d; the prior chain cannot anchor it",
			key.Year, marginrating.WarmUpSeasonV2))
		return plan
	case liveOwned && key == liveKey:
		skip(MarginBackfillLiveOwned,
			"the scheduler-owned latest window is never filled by the backfill")
		return plan
	case existing[key]:
		skip(MarginBackfillExisting,
			"shadow rows are already stored for this window (fill-only; never overwritten)")
		return plan
	}

	switch key.Postseason {
	case 0:
		cutoff, ok, err := load.RegularWeekAnchor(tx, sport.Football, key.Year, key.Week)
		if err != nil {
			skip(MarginBackfillError, fmt.Sprintf("exact week anchor: %v", err))
			return plan
		}
		if ok {
			if err := backfillCutoffGuard(cutoff, now); err != nil {
				skip(MarginBackfillUnresolved, err.Error())
				return plan
			}
			plan.cutoff, plan.inclusive = cutoff, false
			return plan
		}
		// No exact same ESPN week anchor: the only safe inherit is the known
		// live-origin slot — the latest valid regular game of the previous
		// raw week, whose kickoff the live latest-window resolution used as
		// the cutoff when it published this week label.
		kickoff, ok, err := backfillInheritedAnchor(tx, sport.Football, key.Year, key.Week-1, 0)
		if err != nil {
			skip(MarginBackfillError, err.Error())
			return plan
		}
		if !ok {
			skip(MarginBackfillUnresolved, fmt.Sprintf(
				"no exact ESPN week %d anchor and no valid regular game of week %d to inherit a cutoff from",
				key.Week, key.Week-1))
			return plan
		}
		if err := backfillCutoffGuard(kickoff, now); err != nil {
			skip(MarginBackfillUnresolved, err.Error())
			return plan
		}
		plan.cutoff, plan.inclusive = kickoff, true
		return plan
	case 1:
		// A final window resolves from the latest valid postseason game of
		// the previous raw week of the same season, inclusive. No exact-week
		// resolution is attempted for finals: the production explicit-week
		// loader only anchors regular weeks.
		kickoff, ok, err := backfillInheritedAnchor(tx, sport.Football, key.Year, key.Week-1, 1)
		if err != nil {
			skip(MarginBackfillError, err.Error())
			return plan
		}
		if !ok {
			skip(MarginBackfillUnresolved, fmt.Sprintf(
				"no valid postseason game of week %d to resolve the final window from",
				key.Week-1))
			return plan
		}
		if err := backfillCutoffGuard(kickoff, now); err != nil {
			skip(MarginBackfillUnresolved, err.Error())
			return plan
		}
		plan.cutoff, plan.inclusive = kickoff, true
		return plan
	default:
		skip(MarginBackfillUnsupportedPhase, fmt.Sprintf(
			"stored phase %d is neither regular (0) nor final (1)", key.Postseason))
		return plan
	}
}

// backfillInheritedAnchor resolves the kickoff of the latest valid game of
// one raw week and phase in the season: retry 0, a usable kickoff, same
// sport and season. It reports false when no such game exists.
func backfillInheritedAnchor(
	tx *gorm.DB, sp sport.Sport, year, week, postseason int64,
) (time.Time, bool, error) {
	if week < 1 {
		return time.Time{}, false, nil
	}
	var games []database.Game
	err := tx.Where("sport = ? and season = ? and week = ? and postseason = ? and retry = 0", sp, year, week, postseason).
		Where("start_time > ?", marginBackfillKickoffFloor).
		Order("start_time desc").
		Limit(1).
		Find(&games).Error
	if err != nil {
		return time.Time{}, false, fmt.Errorf("inherited %s anchor for %d week %d: %w",
			backfillPhaseName(postseason), year, week, err)
	}
	if len(games) == 0 {
		return time.Time{}, false, nil
	}
	return games[0].StartTime, true, nil
}

func backfillPhaseName(postseason int64) string {
	if postseason == 1 {
		return "final"
	}
	return "regular"
}

// backfillCutoffGuard refuses future cutoffs: a snapshot must never claim to
// be computed through a kickoff that has not happened yet.
func backfillCutoffGuard(cutoff, now time.Time) error {
	if cutoff.After(now) {
		return fmt.Errorf("resolved cutoff %s is after the observed clock %s (no future data)",
			cutoff.UTC().Format(time.RFC3339), now.UTC().Format(time.RFC3339))
	}
	return nil
}

// computeMarginBackfillSeason computes every resolvable plan of one season.
// The cold prior chain is prepared once per season and shared by every
// window of the season (it is cutoff-independent), and the season's
// same-season donor rows are read once through the season's latest cutoff —
// each solve applies its own cutoff filter, so no window can leak a later
// window's games.
func (u *Updater) computeMarginBackfillSeason(tx *gorm.DB, season *marginBackfillSeason) error {
	resolvable := make([]*marginBackfillPlan, 0, len(season.plans))
	var horizon time.Time
	for _, plan := range season.plans {
		if plan.status != "" {
			continue
		}
		resolvable = append(resolvable, plan)
		if plan.cutoff.After(horizon) {
			horizon = plan.cutoff
		}
	}
	if len(resolvable) == 0 {
		return nil
	}
	if season.year < marginrating.WarmUpSeasonV2+1 {
		return fmt.Errorf("season %d precedes the first post-warm-up season %d",
			season.year, marginrating.WarmUpSeasonV2+1)
	}

	input, err := marginload.PriorInputScoped(
		tx, marginrating.WarmUpSeasonV2, season.year, marginBackfillRowBound, marginBackfillKickoffFloor)
	if err != nil {
		for _, plan := range resolvable {
			plan.status, plan.reason = MarginBackfillError, fmt.Sprintf("prior input: %v", err)
		}
		return nil
	}
	prior, err := marginrating.Prepare(season.year, marginrating.WarmUpSeasonV2, input.History)
	if err != nil {
		for _, plan := range resolvable {
			plan.status, plan.reason = MarginBackfillError, fmt.Sprintf("prepared prior: %v", err)
		}
		return nil
	}
	membership := input.History.Membership[season.year]

	// The canonical field: the exact same-season FBS field production and
	// the comparison CLI rank (team_seasons joined to team_names), not the
	// stored roster — current team_seasons metadata reclassifies a few
	// published teams (e.g. the 2006 FCS moves), and rating a reclassified
	// team toward zero would corrupt the solve.
	field, err := load.FBSField(tx, sport.Football, season.year)
	if err != nil {
		for _, plan := range resolvable {
			plan.status, plan.reason = MarginBackfillError, fmt.Sprintf("canonical FBS field: %v", err)
		}
		return nil
	}
	if len(field) == 0 {
		for _, plan := range resolvable {
			plan.status, plan.reason = MarginBackfillError,
				fmt.Sprintf("no canonical FBS field for season %d", season.year)
		}
		return nil
	}
	fieldTeams := make([]marginrating.FieldTeam, 0, len(field))
	for _, id := range field {
		fieldTeams = append(fieldTeams, marginrating.FieldTeam{ID: id})
	}

	// One bounded same-season donor read through the season's latest
	// resolved cutoff; each solve filters to its own cutoff internally, so
	// the strict and inclusive conventions are applied per window by the
	// math, not by extra queries.
	games, err := marginload.WindowGamesThroughScoped(
		tx, season.year, horizon, marginBackfillRowBound-input.GameRows, marginBackfillKickoffFloor)
	if err != nil {
		for _, plan := range resolvable {
			plan.status, plan.reason = MarginBackfillError, fmt.Sprintf("same-season donor rows: %v", err)
		}
		return nil
	}

	rosters, err := u.backfillStoredRosters(tx, season.year)
	if err != nil {
		return err
	}

	history := marginrating.History{
		Membership: marginrating.Membership{season.year: membership},
		Games:      map[int64][]marginrating.Game{season.year: games},
	}
	for _, plan := range resolvable {
		var rating *marginrating.Rating
		var err error
		if plan.inclusive {
			rating, err = marginrating.ComputeWithPriorThrough(prior, fieldTeams, plan.cutoff, history)
		} else {
			rating, err = marginrating.ComputeWithPrior(prior, fieldTeams, plan.cutoff, history)
		}
		if err != nil {
			plan.status, plan.reason = MarginBackfillError, fmt.Sprintf("solve: %v", err)
			continue
		}
		plan.rows = make([]database.FBSMarginRatingSnapshot, 0, len(rating.Field))
		for _, id := range rating.Field {
			plan.rows = append(plan.rows, database.FBSMarginRatingSnapshot{
				Sport:          sport.Football,
				TeamID:         id,
				Year:           plan.key.Year,
				Week:           plan.key.Week,
				Postseason:     plan.key.Postseason,
				RatingPoints:   rating.Ratings[id],
				RatingRank:     rating.Ranks[id],
				ThroughKickoff: plan.cutoff,
				ModelVersion:   marginModelVersion,
			})
		}
		plan.status = MarginBackfillFilled
		plan.mismatch = backfillRosterMismatch(rosters[plan.key], field)
	}
	return nil
}

// backfillStoredRosters loads the published FBS rosters (informational only).
func (u *Updater) backfillStoredRosters(
	tx *gorm.DB, year int64,
) (map[MarginBackfillKey][]int64, error) {
	var rows []struct {
		Week       int64
		Postseason int64
		TeamID     int64
	}
	err := tx.Table("team_week_results").
		Select("week, postseason, team_id").
		Where("sport = ? and year = ? and fbs = ?", sport.Football, year, true).
		Scan(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("margin rating backfill: season %d rosters: %w", year, err)
	}
	rosters := make(map[MarginBackfillKey][]int64, len(rows))
	for _, row := range rows {
		key := MarginBackfillKey{Year: year, Week: row.Week, Postseason: row.Postseason}
		rosters[key] = append(rosters[key], row.TeamID)
	}
	return rosters, nil
}

// backfillRosterMismatch reports whether a stored published roster differs
// from the canonical field (informational; the calculation always uses the
// canonical field).
func backfillRosterMismatch(stored []int64, field []int64) bool {
	if len(stored) == 0 {
		return false
	}
	other := slices.Clone(stored)
	slices.Sort(other)
	return !slices.Equal(other, field)
}

// publishMarginBackfill writes the computed snapshots in bounded per-season
// publication-serialized transactions. Inside each transaction the live-owned
// key is re-resolved with the exact production resolution and every window's
// stored-row existence is rechecked, so a concurrent live write always wins,
// a window filled by anyone else in the meantime is skipped, and a failing
// insert rolls the whole season back instead of leaving a half-filled window.
// A failed season is logged, reported per window, and retried on a rerun; the
// run itself never aborts on it.
func (u *Updater) publishMarginBackfill(seasons []*marginBackfillSeason) {
	for _, season := range seasons {
		pending := make([]*marginBackfillPlan, 0, len(season.plans))
		for _, plan := range season.plans {
			if plan.status == MarginBackfillFilled {
				pending = append(pending, plan)
			}
		}
		if len(pending) == 0 {
			continue
		}
		err := publicationTransaction(u.db, func(tx *gorm.DB) error {
			liveKey, liveOwned, err := u.backfillLiveKey(tx, nil)
			if err != nil {
				return err
			}
			for _, plan := range pending {
				if liveOwned && plan.key == liveKey {
					plan.status, plan.reason = MarginBackfillLiveOwned,
						"the scheduler-owned latest window is never filled by the backfill"
					plan.rows = nil
					continue
				}
				exists, err := backfillWindowExists(tx, plan.key)
				if err != nil {
					return err
				}
				if exists {
					plan.status, plan.reason = MarginBackfillExisting,
						"snapshot rows of this model version are already stored for this window "+
							"(fill-only; never overwritten)"
					plan.rows = nil
					continue
				}
				if len(plan.rows) == 0 {
					return errors.New("margin rating backfill: refusing to store an empty snapshot")
				}
				if err := tx.CreateInBatches(plan.rows, 1000).Error; err != nil {
					return fmt.Errorf("margin rating backfill: storing window %d/%d/%d: %w",
						plan.key.Year, plan.key.Week, plan.key.Postseason, err)
				}
				plan.rowsWritten = len(plan.rows)
			}
			return nil
		})
		if err != nil {
			// The whole season rolled back: nothing of it is stored. Mark the
			// still-pending windows failed; a rerun retries them.
			for _, plan := range pending {
				if plan.status == MarginBackfillFilled {
					plan.status, plan.reason = MarginBackfillError,
						fmt.Sprintf("season %d publication failed (rolled back, rerun retries): %v", season.year, err)
					plan.rowsWritten = 0
				}
			}
			u.logger.Warnf("margin rating backfill: season %d publication failed, rolled back, "+
				"nothing stored for it (%v)", season.year, err)
		}
	}
}

// backfillWindowExists reports whether any snapshot rows of this run's model
// version are stored for one window key; other versions' rows are invisible
// (versions never mutate each other). The window is roster-sized, so reading
// it all is bounded.
func backfillWindowExists(tx *gorm.DB, key MarginBackfillKey) (bool, error) {
	var stored []database.FBSMarginRatingSnapshot
	err := tx.
		Select("team_id").
		Where("sport = ? and year = ? and week = ? and postseason = ? and model_version = ?",
			sport.Football, key.Year, key.Week, key.Postseason, marginModelVersion).
		Find(&stored).Error
	if err != nil {
		return false, fmt.Errorf("margin rating backfill: checking the stored window %d/%d/%d: %w",
			key.Year, key.Week, key.Postseason, err)
	}
	return len(stored) > 0, nil
}

// tallyMarginBackfill folds one window's final status into the report.
func (u *Updater) tallyMarginBackfill(report *MarginBackfillReport, plan *marginBackfillPlan) {
	entry := MarginBackfillWindowReport{
		MarginBackfillKey: plan.key,
		Status:            plan.status,
		Inclusive:         plan.inclusive,
		Rows:              len(plan.rows),
		RowsWritten:       plan.rowsWritten,
		RosterMismatch:    plan.mismatch,
		Reason:            plan.reason,
	}
	if !plan.cutoff.IsZero() {
		cutoff := plan.cutoff
		entry.Cutoff = &cutoff
	}
	report.Windows = append(report.Windows, entry)
	switch plan.status {
	case MarginBackfillFilled:
		report.WindowsFilled++
		report.RowsWritten += plan.rowsWritten
	case MarginBackfillExisting:
		report.SkippedExisting++
	case MarginBackfillLiveOwned:
		report.SkippedLiveOwned++
	case MarginBackfillUnresolved:
		report.SkippedUnresolved++
	case MarginBackfillUnsupportedPhase:
		report.SkippedUnsupported++
	case MarginBackfillError:
		report.Failed++
	}
	if plan.mismatch {
		report.RosterMismatches++
	}
}
