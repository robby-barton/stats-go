# Live FBS margin-strength rating snapshots

The scheduled football updater automatically stores a *shadow* FBS
margin-strength rating snapshot after each successful latest ranking refresh.
It does not change the published rankings. No flag or environment setting
is required. Snapshots are written as the versioned series
`fbs-margin-week-rating/2` (see [the model document](ncaaf-margin-rating.md)
for the version-1 vs version-2 scope distinction).

The rating math itself is unchanged from the research tool: see
[the margin-rating document](ncaaf-margin-rating.md) for the model, the donor
SQL contract, and the prior chain. This slice adds no new math — only the
shared donor loader (now `internal/marginrating/load`), one inclusive-cutoff
solve path, and the persistence below.

## What is and is not wired

- **Wired:** the scheduled football ranking worker (`updater schedule`),
  whether or not `--fbs-early-season-prior` is enabled.
- **Not wired:** the ranking algorithm, the published SRS/composite numbers,
  one-shot commands (`ranking`, `backfill`), basketball, stats-web.
  **Nothing reads `fbs_margin_rating_snapshots` (or the retired version-1
  table) to compute anything.** stats-web
  keeps reading `team_week_results` exactly as before. The table is a
  research snapshot for later evaluation, not an input. The one opt-in
  exception to "not wired into any ranking" is the ranker CLI's pure
  preview (`ranker ncaaf --fbs-margin-rating`): it *recomputes* the rating
  from stored game data on demand (it never reads the snapshot tables),
  substitutes it for the composite's 40% strength slot, and prints the
  result without saving anything or touching the scheduled worker, the
  published default, or stats-web.
- **Historical windows:** the separate one-shot
  [`margin-rating-backfill`](fbs-margin-rating-backfill.md) command fills
  already-published windows fill-only; it is not part of `ranking --all` or
  the schedule, never touches the live-owned latest window, and never
  overwrites a stored snapshot.

## The tables

The current series writes `fbs_margin_rating_snapshots` (GORM model
`database.FBSMarginRatingSnapshot`, applied additively by
`MigrateSchema`/migrate-schema):

| column          | type                      | notes |
| --------------- | ------------------------- | ----- |
| `sport`         | text, PK, default `ncaaf` | same scope as `team_week_results` |
| `team_id`       | bigint, PK                | |
| `year`          | bigint, PK                | published window year |
| `week`          | bigint, PK                | published window week label |
| `postseason`    | bigint, PK                | 0 regular, 1 postseason |
| `model_version` | text, PK, NOT NULL        | `fbs-margin-week-rating/2` today |
| `rating_points` | double precision, NOT NULL | raw margin-strength points |
| `rating_rank`   | bigint, NOT NULL          | competition rank (ties share) |
| `through_kickoff` | timestamp with time zone, NOT NULL | every included game kicked off at or before this cutoff |

One row per team per published window per model version, keyed like the
incumbent's `team_week_results` rows plus `model_version`. `model_version`
identifies the calculation and `through_kickoff` records the game-time
cutoff, not the write time. The updater logs each successful write; a
correction at the same kickoff can change the numbers without changing the
cutoff.

The retired version-1 table `fbs_margin_week_ratings` (GORM model
`database.FBSMarginWeekRating`, identical columns with `model_version`
outside the primary key) is officially retained: nothing writes it anymore,
every stored version-1 row is preserved byte-for-byte, and it stays readable
for rollback and analysis.

For a side-by-side view of one stored week, join on the full snapshot key:

```sql
SELECT r.name, r.srs_rank, m.rating_rank, m.rating_points, m.through_kickoff
FROM fbs_margin_rating_snapshots AS m
JOIN team_week_results AS r USING (sport, team_id, year, week, postseason)
WHERE m.sport = 'ncaaf' AND m.model_version = 'fbs-margin-week-rating/2'
  AND m.year = 2026 AND m.week = 4
  AND m.postseason = 0 AND r.fbs
ORDER BY m.rating_rank, m.team_id;
```

## Write contract

The updater captures the **published window key, cutoff, and FBS field**
from the baseline ranking pass in memory, then reuses those identifiers
without resolving the latest window again. It checks the key against the
staged FBS rows' actual year, week, and postseason values.

- **After a successful publication.** The baseline ranking publication runs
  first with its exact historical transaction semantics (with the prior
  opt-in, its publication-serialized transaction; without it, the plain
  baseline path). Only after that transaction commits does the shadow read
  donor rows at the captured cutoff (one read-only, repeatable-read snapshot
  on PostgreSQL), solve the rating, and write in its own transaction. Source
  corrections committed in between can be reflected in the shadow result;
  the two publications do not share a database snapshot. A failed shadow
  read or write cannot roll back the normal rankings. The shadow write uses
  the same `FbsP` advisory lock as the prior publication on PostgreSQL (or
  the up-front write lock on SQLite); no donor reads or solves hold that
  publication lock.
- **Atomic, version-filtered same-window replacement.** The write deletes
  only the exact window key's rows *of its own model version* and inserts
  the full new roster in one transaction: stale team IDs from a shrunken
  field disappear with the replacement, all other windows, other model
  versions, and older snapshots are untouched, and no partial roster can
  ever become visible. Separately versioned series coexist in one table
  without ever mutating each other.
- **Stale-overwrite guard.** If the window already stores a snapshot *of the
  same model version* through a *later* cutoff, the write is refused
  (logged, run stays a success). The cutoff comparison reads stored rows
  individually rather than through a SQL `MAX()` aggregate, so it behaves
  identically on PostgreSQL and SQLite.
- **Fail closed, never stale-claimed.** An unavailable or invalid candidate,
  or a failed shadow write, is logged as a warning that no replacement
  was written. Any previously stored snapshot stays in place. The run
  itself still succeeds and still deploys, because the baseline publication
  succeeded. Monitoring hooks on the log phrases `fbs margin rating`.

## Scope and skipped windows

| Situation | Behavior |
| --- | --- |
| Manual/one-shot ranking runs | Never read or write the table. |
| Other sports | Never read or write the table. |
| Season with no stored games yet (latest window resolves from an earlier season) | Skip: no same-season window exists yet. |
| Stored phase other than 0/1 (preseason anchor) | Skip. |
| Latest kickoff after the observed clock (bad clock or bad data) | Skip: no future kickoffs. |
| Season at or before the 1935 warm-up (version-2 series) | Skip. |
| Donor bound exceeded, donor data unusable, solve failure, key disagreement | Log a warning and leave any stored snapshot unchanged. |

Supported windows: the scheduled **latest regular window** and the
**latest phase-1 postseason window** of the football scheduler. Explicit
historical weeks are never captured, and the inline `ranking --all` rebuild
never writes the table.

## The inclusive latest-kickoff cutoff

The production loader anchors the latest ranking window at the latest stored
kickoff, and plural games can share that timestamp. The research tool's
strict `kickoff < cutoff` would omit the very cohort that triggered the
refresh, so the live path uses an explicit inclusive solve
(`marginrating.ComputeWithPriorThrough`) over donor rows read with
`start_time <= cutoff`. The recency clock is the same cutoff either way (a
boundary game's age is zero), the previous-season prior chain is untouched,
and every historical path — the comparison CLI, the prior chain — keeps the
strict convention, so existing comparison results are unchanged. The live
cutoff is always the stored kickoff of the window's cutoff row (microsecond
PostgreSQL precision, never a sub-microsecond computed instant), so the
inclusive SQL comparison is exact rather than relying on nanosecond
precision.

## Deployment and rollback

The `migrate-schema` one-shot service creates the versioned snapshot table
before the updater starts; it is additive and never touches the retired
version-1 table. After deployment, the next successful scheduled football
ranking refresh calculates and writes the first eligible version-2 snapshot.
Startup alone does not trigger a refresh, and there is no write-on-start.

**Version migration (version 1 → version 2).** Version 2 extends the
persisted archive to SRS's 1936 start as a separately versioned series: the
version-2 warm-up season is 1935 (zero priors), 1936 is the first published
season it anchors, and the donor kickoff floor moves from the pinned
2000-01-01 to the pinned 1900-01-01 (real historical kickoffs — often exactly
midnight — are usable; zero/sentinel and pre-1900 instants stay rejected).
The version-1 table and all of its rows (the first stored full seasons from
the 2004 warm-up era onward) remain officially available and untouched;
version-2 rows are new writes, never a migration of version-1 data. Because
the extended prior chain spans ~90 seasons, the donor row bound for the
persisted series is 131072 rows per run (fail-closed). To monitor full
coverage after a deploy, let the scheduler fill the live-owned latest window
first; historical windows are filled separately by the one-shot backfill.

Rolling back the updater code does not require dropping either table: older
versions ignore the versioned table, and the stored snapshots of both series
remain available for analysis.

## Realistic timing and limitations

- Each eligible scheduled football ranking refresh reads the bounded donor
  input (cold version-2 prior chain once per season — from the 1935 warm-up,
  ~50-60k eligible donor rows at full history — plus one window solve).
  The donor row bound is 131072 rows per run, shared between the prior input
  and the window read, fail-closed: if seasons accumulate past that bound
  the snapshot skips with a warning rather than degrading.
- Event-time reconstruction, not knowledge-time: a game that started before
  the cutoff but finished after it is treated as known.
- The snapshot rates the same FBS field as the incumbent's SRS but is a
  different model (previous-season recursive prior vs. two-season backfill);
  it is not a prediction and not validated against the incumbent.
- The snapshot is written only when the scheduled ranking worker runs (i.e.,
  after the games poll processed something); it is not a per-kickoff feed,
  and a run that skips leaves the previous window's rows in place.
- Repeated runs of the same window replace in place; there is no persistent
  historical cache, and only the most recent snapshot per window survives.
