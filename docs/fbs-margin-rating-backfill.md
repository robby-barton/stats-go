# Historical FBS margin-rating backfill

`updater ncaaf margin-rating-backfill` computes the live FBS margin-strength
model (identical constants, recursive prior chain, donor SQL contract, and
`fbs-margin-week-rating/1` model version as the scheduled worker) for every
**already-published historical FBS window** in `team_week_results` and fills
`fbs_margin_week_ratings` where no snapshot is stored yet. It is a one-shot,
fill-only operations command. See [the live snapshot document](fbs-margin-rating-live.md)
for the table contract and [the model document](ncaaf-margin-rating.md) for
the math.

## What it is and is not

- **Wired:** only this explicit one-shot command. It is not part of
  `ranking --all`, the scheduled service, or any other path.
- **Writes:** only `fbs_margin_week_ratings`, and only inserts into windows
  that have no stored rows. `team_week_results`, the published rankings,
  `games`, `team_seasons`, and every other table are never modified.
- **Fill-only:** a stored shadow window of any age is never overwritten,
  mutated, or deleted — even a stale or wrong-looking one. Fixing a stored
  window is a manual decision, not a side effect of the backfill.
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
| season ≤ 2004 (warm-up) | never resolvable; the prior chain cannot anchor it | — |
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
updater ncaaf margin-rating-backfill --from 2005 --to 2013 --apply    # bounded write
```

| flag | default | meaning |
| --- | --- | --- |
| `--apply` | off | write; without it the run is a dry run (identical planning and computation, no writes) |
| `--from <year>` | unbounded | optional earliest processed season (inclusive) |
| `--to <year>` | unbounded | optional latest processed season (inclusive) |

The command emits one JSON report (schema
`fbs-margin-rating-backfill/1`) with per-window status, resolved cutoff,
inclusive flag, row counts, and skip reasons, plus summary counts
(`windows_published`, `windows_filled`, `rows_written`, `skipped_existing`,
`skipped_live_owned`, `skipped_unresolved`, `skipped_unsupported_phase`,
`failed`, `roster_mismatches`).

## Safe execution and recovery

- **One read snapshot for planning and computation:** PostgreSQL uses a
  read-only repeatable-read transaction (no write locks held while
  computing); SQLite uses an ordinary read transaction. The cold prior chain
  is prepared once per season and the season's same-season donor rows are
  read once (bounded, fail-closed at 131072 rows/season), so the per-window
  work is a pure cutoff filter plus one solve.
- **Writes are separated from computation** and happen in bounded
  per-season transactions under the shared publication lock
  (`publicationTransaction`: the advisory xact lock on PostgreSQL, the
  up-front write lock on SQLite). Inside each transaction the live-owned key
  is re-resolved with the exact production resolution and every window's
  stored-row existence is rechecked, so concurrent live writes always win
  and no shadow window is ever partially filled: a failing insert rolls the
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

- Requires the donor history (seasons from the 2004 warm-up) to be present;
  a broken prior chain fails the affected seasons' windows without writing
  anything in those windows. The CLI reports individual failures and exits
  nonzero; other seasons may already have committed.
- The command is football-only and refuses to run for other sports.
- It never contacts ESPN and never fetches anything; it only reads the
  configured database (plus writing `fbs_margin_week_ratings` with
  `--apply`).
