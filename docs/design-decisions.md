# Design Decisions

## Ranking Algorithm: Sport-Specific Composite

The final ranking uses a weighted composite score:

```
FinalRaw = (Record * RecordWeight) + (SRS_normalized * SRSWeight) + (SOS_normalized * SOSWeight)
```

- **Win-Loss Record** — Winning more games is the primary signal for football;
  less dominant for basketball where margin matters more. The record uses
  add-one smoothing: `Record = (1 + W + 0.5*T) / (2 + W + L + T)`, and teams
  with no current-season games yet (e.g. an opening bye) keep the neutral
  baseline `(1+0)/(2+0) = 0.5` with zero W/L/T, so they still contribute
  `RecordWeight * 0.5` to the composite instead of being zeroed out. This
  baseline is shared by both sports via the common `record` step.
- **SRS (Simple Rating System)** — An iterative margin-of-victory rating
  adjusted for opponent strength. Run with two margin-of-victory caps and
  averaged. The dual-MOV approach balances "did you win?" with "did you
  dominate?" while preventing blowouts from distorting ratings. Iterates up to
  10,000 times or until convergence.
- **SOS (Strength of Schedule)** — Solved via Cholesky decomposition of a
  system of linear equations. Measures quality of opponents independent of the
  team's own performance.

All component scores are min-max normalized to [0,1] before weighting. Weights
were tuned independently per sport via exhaustive grid search.

## Opt-In Margin-Strength Preview (`ncaaf --margin-rating`)

The ranker has a strictly opt-in, football-only flag that substitutes a
margin-strength rating for the composite's 40% strength slot as a pure
preview: the deployed version-2 FBS rating by default, and — with `--fcs` —
the same formula run separately over the FCS field and its own division-only
donor history.

```
FinalRaw = (Record * 0.45) + (MarginStrength_normalized * 0.40) + (SOS_normalized * 0.15)
```

- **Substitution, not blending.** The margin points replace the SRS
  *operand* of the 0.40 slot; the weights themselves are untouched, so a
  flags-off run is byte-for-byte the incumbent and the record (45%) and SOS
  (15%) contributions are identical under the flag. The rating is computed
  on demand from stored game data (never from the
  `fbs_margin_rating_snapshots` tables) inside one read-only database
  snapshot, shared verbatim with the live shadow snapshot's solve so the
  two paths cannot drift, and nothing is ever persisted.
- **Same normalization conventions.** The raw points are min-max normalized
  over the exact ranked field (the FBS field by default, the exact FCS field
  under `--fcs`) like every other component, with the same degenerate guard
  (an all-equal field normalizes to zero, never NaN) and the same
  competition-rank tie convention (ties share the smaller rank). Missing or
  non-finite points for any ranked team fail closed instead of silently
  falling back to the incumbent SRS.
- **Cutoff conventions per window kind.** Explicit regular weeks use the
  derived Tuesday-midnight cutoff with the strict comparison (the
  comparison/backfill convention, matching `cmd/ncaaf-rating-compare`);
  latest and final windows use the latest stored kickoff inclusively (the
  live convention). Unresolved, wrong-season, missing-explicit-week,
  preseason, and future-kickoff windows are refused rather than previewed
  against unrelated data.
- **Why the incumbent SRS is not computed on this path.** With the strength
  slot substituted wholesale, the incumbent SRS operand is unused; the
  composite table shows the strength rank in a column honestly labeled
  `STR`, and `--rating` prints the standalone margin-strength points table
  (raw points with units, never mislabeled SRS). Flags-off output is
  unchanged.
- **FCS scope, not a second formula.** The FCS preview runs the exact same
  solver and constants over an independent FCS-only donor pool: both donor
  endpoints (and every rated team) must be FCS (`team_seasons.fbs = 0`) in
  each donor game's own season, there are no cross-division donor rows, and
  an FBS history never carries into an FCS prior (a team that moves across
  divisions starts with no prior). The FCS warm-up is 2004 (the first FCS
  preview season is 2005) and sparse FCS seasons are previewed, never
  failed. This is a preview-only model (`fcs-margin-week-rating/1`), not a
  persisted series: the printed output says `FCS` and labels it a
  non-persisted preview, never the persisted FBS v2 model.
- **AP-aligned weekly weight ramp (`--ap-weights`).** A second opt-in
  flag, stackable only with `--margin-rating`, reweights the preview's
  composite by the resolved ranking week instead of holding 45/40/15
  fixed: 30% record / 60% margin / 10% SOS through week 4, a linear ramp
  (+2.5 record, −4 margin, +1.5 SOS points per week) across weeks 5–13,
  and 55/20/25 from week 14 and for finals. The schedule resolves from the
  ranking window the loader actually resolved — an explicit week uses that
  week, a latest window uses its resolved week, and a postseason window is
  a final regardless of how small its stored postseason week is — and the
  effective weights are printed with the preview so the numbers are never
  implicit. The weights are an **AP-alignment tuning, not a strength
  claim**: they were fitted to agree with AP poll voters — development
  over 56 AP polls from the 2023–26 seasons, validated against 76 held-out
  polls from six distinct seasons (2016–19, 2021–22) — where the ramp's
  mean absolute AP-rank gap is 4.14 versus 4.76 for the incumbent SRS
  composite, 4.60 for the fixed margin-weight composite, and 4.28 for an
  abrupt week-9 weight switch. Linear interpolation was chosen for
  simplicity; a curved ramp had essentially the same fit. The linear
  ramp matched 1660 of 1900 AP top-25 slots versus 1627 for SRS. Those are
  ordering-agreement statistics against a human poll, not evidence of
  predictive skill. FBS only: the AP poll ranks the FBS field, so the flag
  is refused with `--fcs`; it is also refused with `--rating` (the
  standalone margin-points table has no composite to weight) and without
  `--margin-rating`; these combinations are refused before loading
  ranking data. The override is an explicit, validated weight triple on
  the generic ranking input (`ranking.Input.Weights` — non-negative and
  summing to 1 within floating-point tolerance). The default arithmetic
  and snapshot publication are unaffected.

### Sport-Specific Constants

The same algorithm is used for both football and basketball, but with different
tuning parameters:

| Parameter | Football | Basketball | Rationale |
|-----------|----------|------------|-----------|
| `RecordWeight` | 0.45 | 0.25 | Football results are more outcome-driven; basketball rewards margin |
| `SRSWeight` | 0.40 | 0.60 | SRS is more predictive in basketball's higher-volume schedule |
| `SOSWeight` | 0.15 | 0.15 | Equal schedule-strength influence across sports |
| `requiredGames` | 12 | 25 | Basketball plays ~30 games/season vs ~12 for football |
| `yearsBack` | 2 | 1 | Basketball has more games, less need for historical backfill |
| MOV caps | [1, 30] | [1, 20] | Basketball has narrower score variance |

## SRS Backfill: The James Madison Problem

When a team transitions divisions (e.g., JMU moving to FBS in 2022), they may
have very few intra-division games early in the season. The SRS algorithm
requires a minimum of `requiredGames` per team. If a team has fewer,
games from previous seasons (`yearsBack`) are included. If still short,
a targeted backfill query fetches additional historical games. This prevents
small sample sizes from distorting the entire rating scale.

See `internal/ranking/rating.go`.

## Multi-Sport via Sport Column (Not Separate Tables)

Football and basketball data share the same tables (`games`, `team_names`,
`team_seasons`, `team_week_results`) differentiated by a `sport` column
(`"ncaaf"` or `"ncaam"`). This avoids duplicating schema definitions and keeps
queries simple — just add `WHERE sport = ?`. The alternative (separate tables
per sport) was rejected because the data models are identical and separate
tables would mean duplicating every query and migration.

The `sport` column defaults to `"ncaaf"` for backward compatibility with existing
football-only data. ESPN uses the same team IDs for a school across sports
(e.g., Alabama's team_id is identical in football and basketball), so
`team_names` requires `(team_id, sport)` as its primary key to store per-sport
metadata without overwriting.

## Per-Client ESPN URLs (No Package-Level Vars)

When supporting multiple sports in a single process (the `schedule` command),
each sport needs its own ESPN API URLs. Each `espn.Client` therefore carries
its own URL set, configured by `NewClientForSport(sport)`. There are no
package-level URL vars; tests point a single client at a mock HTTP server via
`Client.SetURLs`, so parallel clients (one per sport) never interfere.

## Basketball: D1 Only, No Division Split

Unlike football (which has FBS and FCS divisions requiring separate rankings),
basketball only ranks D1 teams as a single group. The `FBS` column in
`team_seasons` is reused to mean "top division" — all D1 basketball teams get
`FBS=1`. The ranking code skips the FCS path for basketball.

## Dual Database Support (PostgreSQL + SQLite)

- **PostgreSQL** is used in production (DigitalOcean managed database).
- **SQLite** is used for local development and the ranker CLI, avoiding the need
  for a running Postgres instance. SQLite connections enable foreign-key
  enforcement via the `_foreign_keys=on` DSN parameter (the PRAGMA is
  per-connection, so a DSN is the only reliable way to set it).
- The choice is implicit: if no `PG_*` environment variable is set at all,
  `DBParams` is nil and SQLite is used. A *partial* Postgres configuration
  (some `PG_*` vars set but required ones missing, or a malformed `PG_PORT`)
  is a configuration error — it never falls back to SQLite silently.
- Both use `SkipDefaultTransaction: true` because all transactions are managed
  explicitly where needed.

## Versioned, Validated Offensive-Drive Counts (`offensive_drives_v1`)

The legacy `team_game_stats.drives` column holds counts from a retired
Python-era heuristic that counted kickoff returns and shootout tries as
drives; the Go updater never calculated it, and its older counts do not
represent the same metric (see issue #120 and docs/espn-api.md). Instead of reusing it,
ingestion writes a new, additive, nullable column
`team_game_stats.offensive_drives_v1` alongside it:

- **Nullable integer, no default, NULL = unknown.** A plain integer on both
  engines (PostgreSQL `integer`, SQLite `integer`), mapped to Go `*int64`.
  The v1 parser writes a positive pair or no new count; it does not infer a
  real zero. GORM `AutoMigrate` adds the column additively.
- **Fail-closed ingestion.** The count is computed from the same site/v2
  summary the game is already fetched with (no extra network calls), only for
  final/completed college-football games, and only when the ESPN drive chart
  passes identity, uniqueness, period-coverage, and box-score-floor checks
  (full rule and verified fixtures in docs/espn-api.md). Any ambiguity yields
  a NULL pair, never a guess.
- **Preserve-on-unknown upsert, atomically.** `team_game_stats` conflicts use
  an explicit DO UPDATE set (`updater.teamStatsConflictSet`) inside the single
  INSERT ... ON CONFLICT statement on both engines: ordinary stat columns
  still update; the legacy `drives` column is never rewritten (an unguarded
  update would erase historical positives on any reimport);
  `offensive_drives_v1` takes the incoming value when known and keeps the
  incumbent when the incoming value is NULL, so a
  later fetch without a usable chart cannot clobber an earlier verified one.
- **Deliberately not consumed yet.** No ranking or model reads the new column
  — numerator conventions must be agreed on before any points-per-drive
  feature turns on, and a separate backfill (guarded, NULL-filling only) is
  the documented follow-up for history.

## ESPN API as Data Source

ESPN provides unofficial JSON endpoints that return game schedules, box scores,
and team metadata. These are undocumented public APIs used by ESPN's own
frontend. See [espn-api.md](espn-api.md) for endpoint details.

Key design choices:
- **Filter on `STATUS_FINAL` only** — Only completed games are ingested to
  avoid partial data.
- **Centralized rate limiting** — 500ms pause (`espn.Client.RateLimit`) between
  sequential API calls, applied via `espn.SportClient.Throttle()`. Every
  multi-request path (football week loops, basketball date loops, per-game
  fetches) calls it, so no request loop can bypass the shared policy.
- **Up to 5 total attempts (4 retries) with 1s initial exponential backoff**
  on HTTP failures (in `espn/request.go`); no backoff sleep after the final
  attempt.
- **Per-client URLs** — each `espn.Client` carries its own endpoint URL set
  (`NewClientForSport`); tests override them per client via `SetURLs`.

## Failed Game Fetches: Durable Retry via `games.retry`

When a single-game ESPN fetch fails during `processGames`, the failure is not
silently dropped: the game is recorded in `games` with `retry = 1` (upserting
only the flag if the row already exists, otherwise seeding a minimal row from
the schedule entry). `checkGames` always re-queues `retry = 1` games on the
next cycle, and a successful fetch clears the flag via the normal full-row
upsert.

`processGames` returns a structured `GameUpdateResult` (processed game IDs +
per-game failures) so callers — the scheduler, one-shot CLI commands, and
backfills — can report partial results explicitly. Whether partial failure is
tolerable is decided at the caller boundary, not inside the core operation.

## Schema Initialization: One-Shot Compose Service

`docker-compose.yml` runs a `migrate-schema` service (built from the same
image, entrypoint overridden to `cmd/migrate-schema`) that applies the GORM
schema via `database.MigrateSchema` before the updater starts. It is additive
and idempotent — it creates missing tables/columns/indexes and never drops —
so it is safe on every `docker compose up`. A fresh deployment therefore
cannot reach a state where the updater starts against an empty or partial
schema. The updater only starts after this service exits successfully
(`depends_on: service_completed_successfully`).

## Post-Rankings Deploy Hook

After each ranking update, the updater optionally triggers a deploy script
configured via the `DEPLOY_SCRIPT` environment variable. The deployer runs in a
background goroutine with a buffered channel of size 1. Multiple ranking updates
in quick succession coalesce into a single deploy — if one is already queued,
extra triggers are dropped. This prevents deploy storms during rapid back-to-back
ranking runs. If `DEPLOY_SCRIPT` is empty, the hook is a no-op.

Each deploy is bounded by a timeout: cancellation begins at 30 minutes —
killing the script's whole process group so orphaned yarn/node children
cannot block the deployer — with pipe cleanup after the kill bounded by a
further 30-second `WaitDelay`. Failures and timeouts feed the same alerter
pipeline as the cron jobs under the job name `site deploy` (threshold 3
consecutive failures, 24-hour rate limit). There is no independent retry
schedule for deploys: alerting fires only after three consecutive *triggered*
deploy failures, so alert latency is bounded by how often deploys are
triggered, with no wall-clock guarantee. Successful deploys reset the failure
counter.

The default script (`scripts/deploy-web.sh`) does a shallow, single-branch
clone of `DEPLOY_BRANCH` (branch or tag, default `master`) with 3 retry
attempts, logs the built commit, and deploys via the lockfile-pinned `wrangler`
devDependency (`yarn wrangler ... --branch "$REF"`): `master` maps to the
Cloudflare Pages production branch, any other branch or tag to a preview
deployment. A persistent named
volume (`yarn-cache`) backs `YARN_CACHE_FOLDER` so installs between deploys
reuse the package cache instead of re-downloading everything.

On shutdown, the ranking workers are cancelled and joined (via a process-level
context and WaitGroup) *before* the deployer's trigger channel is closed, so a
worker can never send on a closed channel.

## Scheduled Updates During Season

The updater runs on cron schedules scoped to each sport's season months:

**Football (Aug–Jan):**
- **Every 5 minutes:** Check for newly completed games
- **Sundays at 5am:** Refresh team metadata
- **August 10th at 6am:** Initialize the new season

**Basketball (Nov–Apr):**
- **Every 5 minutes:** Check for newly completed games
- **Sundays at 5am:** Refresh team metadata
- **November 1st at 6am:** Initialize the new season

Both sports run in a single process via the `schedule` command, each with its
own update channel and goroutine.

## Panic Recovery in Scheduler

Each scheduled task is wrapped in `defer recover()`. A panic in one update cycle
(e.g., ESPN returning unexpected data) should not crash the long-running
scheduler process. Errors are logged via zap and the next cycle runs normally.
