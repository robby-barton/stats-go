# Live FBS margin-strength rating snapshots (opt-in, default off)

The scheduled football updater can persist a *shadow* FBS margin-strength
rating snapshot alongside each successfully published latest ranking. The
feature is **off by default** and controlled by a single flag:
without `updater schedule --fbs-margin-rating` (or `FBS_MARGIN_RATING=true`
in Compose) nothing on this path runs, no shadow row is ever written, and the
scheduler behaves exactly as before. This document covers the stored table,
the write contract, activation/rollback, and the realistic limitations.

The rating math itself is unchanged from the research tool: see
[the margin-rating document](ncaaf-margin-rating.md) for the model, the donor
SQL contract, and the prior chain. This slice adds no new math — only the
shared donor loader (now `internal/marginrating/load`), one inclusive-cutoff
solve path, and the persistence below.

## What is and is not wired

- **Wired:** the scheduled football ranking worker only
  (`updater schedule --fbs-margin-rating`, default from `FBS_MARGIN_RATING`).
  It works in both states of `--fbs-early-season-prior`; the two opt-ins are
  independent and compose.
- **Not wired:** the ranking algorithm, the published SRS/composite numbers,
  one-shot commands (`ranking`, `backfill`), basketball, stats-web, and any
  historical backfill. **Nothing reads `fbs_margin_week_ratings` to compute
  anything.** stats-web keeps reading `team_week_results` exactly as before.
  The table is a research snapshot for later evaluation, not an input.

## The table

`fbs_margin_week_ratings` (GORM model `database.FBSMarginWeekRating`, applied
additively by `MigrateSchema`/migrate-schema):

| column          | type                      | notes |
| --------------- | ------------------------- | ----- |
| `sport`         | text, PK, default `ncaaf` | same scope as `team_week_results` |
| `team_id`       | bigint, PK                | |
| `year`          | bigint, PK                | published window year |
| `week`          | bigint, PK                | published window week label |
| `postseason`    | bigint, PK                | 0 regular, 1 postseason |
| `rating_points` | double precision, NOT NULL | raw margin-strength points |
| `rating_rank`   | bigint, NOT NULL          | competition rank (ties share) |
| `through_kickoff` | timestamp with time zone, NOT NULL | every included game kicked off at or before this cutoff |
| `model_version` | text, NOT NULL            | `fbs-margin-week-rating/1` today |

One row per team per published window, keyed exactly like the incumbent's
`team_week_results` rows. `model_version` identifies the calculation and
`through_kickoff` records the game-time cutoff, not the write time. The
updater logs each successful write; a correction at the same kickoff can
change the numbers without changing the cutoff.

For a side-by-side view of one stored week, join on the full snapshot key:

```sql
SELECT r.name, r.srs_rank, m.rating_rank, m.rating_points, m.through_kickoff
FROM fbs_margin_week_ratings AS m
JOIN team_week_results AS r USING (sport, team_id, year, week, postseason)
WHERE m.sport = 'ncaaf' AND m.year = 2026 AND m.week = 4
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
- **Atomic same-window replacement.** The write deletes only the exact
  window key's rows and inserts the full new roster in one transaction:
  stale team IDs from a shrunken field disappear with the replacement, all
  other windows (and all older snapshots) are untouched, and no partial
  roster can ever become visible.
- **Stale-overwrite guard.** If the window already stores a snapshot through
  a *later* cutoff, the write is refused (logged, run stays a success). The
  cutoff comparison reads stored rows individually rather than through a
  SQL `MAX()` aggregate, so it behaves identically on PostgreSQL and SQLite.
- **Fail closed, never stale-claimed.** An unavailable or invalid candidate,
  or a failed shadow write, is logged as a warning that no replacement
  was written. Any previously stored snapshot stays in place. The run
  itself still succeeds and still deploys, because the baseline publication
  succeeded. Monitoring hooks on the log phrases `fbs margin rating`.

## What off and unsupported windows do

| Situation | Behavior |
| --- | --- |
| Flag off (default) | Nothing runs; the table is never read or written; baseline behavior is bit-for-bit unchanged. |
| Manual/one-shot ranking runs | Never read or write the table. |
| Other sports | Never routed to the feature (the runner gates on football as well as the command wiring). |
| Season with no stored games yet (latest window resolves from an earlier season) | Skip: no same-season window exists yet. |
| Stored phase other than 0/1 (preseason anchor) | Skip. |
| Latest kickoff after the observed clock (bad clock or bad data) | Skip: no future kickoffs. |
| Season at or before the 2004 warm-up | Skip. |
| Donor bound exceeded, donor data unusable, solve failure, key disagreement | Fail closed: no snapshot, warning that any stored snapshot is old. |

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

## Activation and rollback

Enable (one-time, per environment):

```sh
# Set this in the Compose .env file, then redeploy the migrated stack:
FBS_MARGIN_RATING=true
# Or run the migrated updater directly:
updater schedule --fbs-margin-rating
```

The `migrate-schema` one-shot service creates the empty table on the next
deployment; no data migration is involved and existing rows elsewhere are
untouched.

Disable / rollback: set `FBS_MARGIN_RATING=false` (or drop the flag) and
restart. Existing rows stay available for analysis; the published rankings
never depended on them. Rolling back the code does not require dropping the
table: older deployments ignore it.

## Realistic timing and limitations

- Each scheduled ranking wake with the flag on reads the bounded donor input
  (cold prior chain once per season, ~18 ms of math at 2020s scale per the
  comparison document's benchmark table, plus ~17k donor rows in the
  mid-2020s) and one window solve (~1 ms). The donor row bound is 32768 rows
  per run, shared between the prior input and the window read, fail-closed:
  as seasons accumulate past that bound the snapshot skips with a warning
  rather than degrading.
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
