# Historical FBS margin-rating backfill

`updater ncaaf margin-rating-backfill` computes the live FBS margin-strength
model (identical constants, recursive prior chain, donor SQL contract, and
`fbs-margin-week-rating/2` model version as the scheduled worker) for every
**already-published historical FBS window** in `team_week_results` and fills
`fbs_margin_rating_snapshots` where no snapshot of that model version is
stored yet. The version-2 series starts at the 1935 warm-up season (zero
priors), so the first published season it can anchor is **1936**; seasons at
or before the warm-up are reported unresolved. It is a one-shot, fill-only
operations command. See [the live snapshot document](fbs-margin-rating-live.md)
for the table contract and version-migration notes and
[the model document](ncaaf-margin-rating.md) for the math and the version-1
vs version-2 scope distinction.

## What it is and is not

- **Wired:** only this explicit one-shot command. It is not part of
  `ranking --all`, the scheduled service, or any other path.
- **Writes:** only `fbs_margin_rating_snapshots`, and only inserts windows
  that have no stored rows of this run's model version. `team_week_results`,
  the published rankings, `games`, `team_seasons`, the retired version-1
  table `fbs_margin_week_ratings` (and all of its rows), and every other
  table are never modified.
- **Fill-only:** a stored snapshot window of any age is never overwritten,
  mutated, or deleted — even a stale or wrong-looking one. Fixing a stored
  window is a manual decision, not a side effect of the backfill.
- **Version-filtered:** every read, existence check, and write is filtered
  to exactly one model version, so separately versioned series coexist in
  the table without ever mutating each other.
- **Never the live window:** the current scheduler-owned latest window
  (resolved with the exact production latest-window resolution) is never
  filled. The live worker owns it exclusively.

## Eligibility rules per published key `(year, week, postseason)`

Source of keys: `DISTINCT (year, week, postseason)` from `team_week_results`
where `sport = 'ncaaf'` and `fbs` — the stored published windows are the
authoritative key list. They are used for keys and the informational roster
comparison only, never as a calculation input.

| key | cutoff resolution | donor convention |
| --- | --- | --- |
| regular (0), stored regular games exist for the exact ESPN week | the exact shared production resolved historical cutoff (earliest stored week game, Tuesday-midnight Eastern derivation — `load.RegularWeekAnchor`, pinned by test to `load.InputWindow`) | strictly before the cutoff (the comparison CLI convention) |
| regular (0), no exact ESPN week anchor | the latest valid (`retry = 0`, usable kickoff) phase-0 game of the same season with raw `games.week = week - 1`; its kickoff, inclusive — the known live-origin latest-window slot | through the cutoff, inclusive (the live convention) |
| final (1) | the latest valid phase-1 game of the same season with raw `games.week = week - 1`; its kickoff, inclusive | through the cutoff, inclusive |
| season ≤ 1935 (version-2 warm-up) | never resolvable; the prior chain cannot anchor it | — |
| any other phase | unsupported, skipped | — |

Nothing is ever guessed: a window with no safe anchor is reported
`unresolved` with its reason and skipped, deterministically, on every rerun.
Cutoffs after the observed clock are refused (no future data).

The rated field is always the **canonical same-season FBS field**
(`team_seasons` joined to `team_names`, `fbs <> 0`) — the exact field
production and the comparison CLI rank. Stored rosters are not used for the
calculation because current metadata reclassifies a few published teams
(e.g. the 2006 FCS moves); rating a reclassified team toward zero would
corrupt the solve. Windows whose stored roster differs from the canonical
field are counted in `roster_mismatches` (informational).

## Event time, not knowledge time

Every cutoff is reconstructed from the **current** `games` rows. This is not
a replay of the original publish-time snapshot: games that started before the
cutoff but finished after it are treated as known, late data corrections are
reflected, and windows whose anchor rows changed resolve differently than
they originally did. The stored `through_kickoff` records the resolved
event-time cutoff, exactly as the live snapshots do.

## Flags and invocation

```sh
updater ncaaf margin-rating-backfill                 # dry run (default): full plan + compute, zero writes
updater ncaaf margin-rating-backfill --apply         # write the computed snapshots
updater ncaaf margin-rating-backfill --from 2022 --to 2024            # bounded dry-run canary
updater ncaaf margin-rating-backfill --from 1936 --to 1950 --apply    # bounded write over the oldest history
```

| flag | default | meaning |
| --- | --- | --- |
| `--apply` | off | write; without it the run is a dry run (identical planning and computation, no writes) |
| `--from <year>` | unbounded | optional earliest processed season (inclusive) |
| `--to <year>` | unbounded | optional latest processed season (inclusive) |

The command emits one JSON report (schema
`fbs-margin-rating-backfill/2`) with per-window status, resolved cutoff,
inclusive flag, row counts, and skip reasons, plus summary counts
(`windows_published`, `windows_filled`, `rows_written`, `skipped_existing`,
`skipped_live_owned`, `skipped_unresolved`, `skipped_unsupported_phase`,
`failed`, `roster_mismatches`) and the run's `warm_up_season` and
`model_version`.

## Safe execution and recovery

- **Migration gating:** a dry run may run before the migration (it probes
  the snapshot table read-only and plans every window as unfilled); `--apply`
  requires the `fbs_margin_rating_snapshots` table to exist and is refused
  otherwise — run the `migrate-schema` one-shot service first.
- **One read snapshot for planning and computation:** PostgreSQL uses a
  read-only repeatable-read transaction (no write locks held while
  computing); SQLite uses an ordinary read transaction. The cold version-2
  prior chain is prepared once per season and the season's same-season donor
  rows are read once (bounded, fail-closed at 131072 rows/season — the
  extended chain from the 1935 warm-up is ~50-60k eligible donor rows at
  full history, well within the bound), so the per-window work is a pure
  cutoff filter plus one solve.
- **Writes are separated from computation** and happen in bounded
  per-season transactions under the shared publication lock
  (`publicationTransaction`: the advisory xact lock on PostgreSQL, the
  up-front write lock on SQLite). Inside each transaction the live-owned key
  is re-resolved with the exact production resolution and every window's
  stored-row existence is rechecked, so concurrent live writes always win
  and no snapshot window is ever partially filled: a failing insert rolls the
  whole season back.
- **Reruns are safe and resumable at any time**, during or after a live
  season: stored windows are skipped, unresolved windows stay unresolved,
  and failed seasons are retried. There is no ordering constraint and no
  partial state to clean up.
- **Rollback:** keep the apply report so you know exactly which windows
  were filled. Uninstalling the command does not require removing those
  rows. If removing any snapshot, verify it has not since been replaced by
  the scheduler. Do not bulk-delete a season; it may include live snapshots.

## Limits

- Requires the donor history (seasons from the 1935 warm-up) to be present;
  a broken prior chain fails the affected seasons' windows without writing
  anything in those windows. The CLI reports individual failures and exits
  nonzero; other seasons may already have committed.
- Tied games are excluded as donors (the donor SQL contract, unchanged from
  version 1): real historical ties — common before modern overtime rules —
  are therefore excluded too. This is a documented limitation of the
  model's historical scope; no invented corrections are applied.
- The command is football-only and refuses to run for other sports.
- It never contacts ESPN and never fetches anything; it only reads the
  configured database (plus writing `fbs_margin_rating_snapshots` with
  `--apply`).

## Rollout notes from the local audit

A read-only audit of the configured database before this version's rollout
enumerated **1,438 published FBS windows for seasons 1936 onward** (1,074 of
them through 2004), with **no unresolved anchors even before 2000**; older
timestamps are frequently stored as exact midnight, and no anomalous pre-1900
timestamps exist for these seasons. The 1935 warm-up season has **127
canonical FBS members and 422 eligible non-tied donor games**, and every
season since 1936 is adequately covered (the minimum, 251 eligible games,
falls in a WWII season). These are audit-time figures of the local data, not
guarantees for other deployments: the dry run reports each deployment's
actual counts.
