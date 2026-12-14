# NCAAF Margin-Strength Rating (research comparison)

Status: research-only developer tooling. Nothing here is part of the
production ranking pipeline, the updater, or any persistence path. There are
no schema changes, no writes, and no matchup/prediction outputs.

## Scope

`internal/marginrating` implements a pure, deterministic FBS margin-strength
rating. `cmd/ncaaf-rating-compare` compares it, window by window, against the
incumbent's exact unblended raw SRS and SRS rank computed by the production
ranker over the same resolved production window. Both sides share the same
current-season FBS field and the same resolved cutoff. The comparison is a
ranking diagnostic: it says how two orderings agree, not which rating
predicts games better. Ranking comparison is not forecast validation.

FBS only. The incumbent's SRS already excludes FCS opponents; the candidate
likewise only consumes FBS-vs-FBS donor games and ranks the same FBS field
the incumbent ranks (`team_seasons`/`team_names` for the target year).
FCS games never donate to either side's comparison numbers.

## Model definition (pilot math)

One computation rates a fixed field of teams using only that season's
eligible games and the previous season's end rating. Minimize

```
sum_games  w_g * (r_home - r_away - y_g)^2
+ 3 * sum_i (r_i - 0.70 * prior_i)^2
```

- `y_g = clip(homeScore - awayScore, -35, 35) - 2.5` for non-neutral-site
  games; neutral-site games get no adjustment (`y_g` is the clipped margin).
- `w_g = 2^(-ageDays/100)`, age in days from kickoff to the computation
  cutoff.
- `prior_i` is the previous-season end rating; teams without any previous
  FBS history have no prior and shrink toward zero.

The normal equations are symmetric positive definite (the `3*I` prior term
anchors the otherwise translation-invariant game terms) and are solved with a
Cholesky factorization over ascending team IDs and a canonical game
accumulation order, so identical inputs give bit-identical outputs.

Ranking is by raw strength with competition ranks (exact ties share rank,
`1, 1, 3, ...`). The optional display score
`mean_j sigmoid(0.1372*(r_i - r_j))` over all other field teams is monotone
in the raw strength (same order mathematically) and is not a win probability.

## Input semantics

Donor SQL contract (shared loader in `internal/marginrating/load`):

- `games` rows for sport `ncaaf` with `retry = 0` and `postseason` phase 0
  (regular season) or 1 (postseason); preseason rows (`postseason = -1`) are
  never donors.
- Valid completed scored games: non-negative, unequal scores, distinct team
  IDs, and a kickoff floor that excludes zero/unusable kickoff instants
  (`start_time > 2000-01-01` for the default version-1 series; the pinned
  1900-01-01 floor for the version-2 historical scope — see "Versioned
  series" above).
- Membership joins on `team_seasons (team_id, year, sport)` with
  `fbs <> 0` for **both** sides **at the game's own season**. Donor
  eligibility uses each donor's own FBS membership, never the target field's
  membership. A game whose two teams are not both in the rated field does
  not donate.
- `team_week_results` is never an input.
- Rows are loaded with `kickoff < cutoff` (strict). The incumbent window is
  `start_time <= cutoff` (inclusive, the production predicate), so a game
  kicking off exactly at the cutoff counts for the incumbent only. This
  equality difference is deliberate and transparent: the pilot used a
  strictly-before cutoff.

## Prior history and the warm-up

The prior for a target-season rating is the previous season's *end rating*,
recalculated from scratch at a fixed historical event time: January 31,
08:00 Eastern of the next calendar year. Rows starting at or after that
instant are excluded from that season's end rating. End ratings are computed
recursively: the warm-up season has zero priors, and each later season
carries the previous season's end rating via the `0.70*prior` anchor. The
warm-up start is a per-series pinned value: the default (version 1) series
starts at 2004, the extended (version 2) series at 1935 — the first season
raw SRS history covers, so 1936 is the first published season the version-2
chain can anchor. This is the only way prior history reaches the current
window; previous-season games are not fit again as game terms. This differs
from the incumbent, whose SRS reaches back two loaded seasons
with an unbounded per-team backfill. The two models deliberately use prior
history differently, and any comparison must be read with that difference in
mind.

## Versioned series (version 1 vs version 2)

The math, constants, ranks, and donor SQL contract are identical across
series; only the historical scope and the storage differ:

| | version 1 (default) | version 2 (current persisted series) |
| --- | --- | --- |
| model version | `fbs-margin-week-rating/1` | `fbs-margin-week-rating/2` |
| warm-up season | 2004 | 1935 (first published season: 1936) |
| donor kickoff floor | kickoffs strictly after 2000-01-01 UTC | kickoffs strictly after 1900-01-01 UTC (real historical midnights are usable; zero/sentinel and pre-1900 instants stay rejected) |
| persisted table | `fbs_margin_week_ratings` (retired, preserved) | `fbs_margin_rating_snapshots` |

Version 2 exists to extend the persisted archive to SRS's 1936 start as one
separately versioned series: its rows live in the versioned table with
`model_version` in the primary key, every read, replace, delete, existence
check, and stale guard is filtered to exactly one model version, and the
retired version-1 table (with all of its stored rows) is preserved untouched
for rollback and analysis. The comparison CLI stays on version 1 by default;
`--profile v2` selects the extended scope explicitly. Tied games are excluded
as donors in both series (the donor SQL contract): real historical ties —
common before modern overtime rules — are therefore excluded too, a
documented limitation with no invented corrections.

## Prepared prior and per-window reuse

The cold part of a candidate computation — the recursive previous-season
end-rating chain from the warm-up — is separable from the per-window solve:

- `marginrating.Prepare(fieldSeason, warmUp, history)` rebuilds the chain
  once and returns an opaque, immutable `PreparedPrior` stamped by the
  target season. It depends on no window cutoff whatsoever: every prior
  solve runs at its own fixed historical event time (`PriorCutoff`).
- `marginrating.ComputeWithPrior(prior, field, cutoff, history)` solves one
  window against a prepared prior with narrow same-season inputs only (the
  season's FBS membership and that season's donor rows before the window
  cutoff). Any number of windows of the stamped season can share the exact
  same prepared prior, in any cutoff order; the prior is never mutated.
- `marginrating.Compute(...)` remains the one-shot convenience API and is
  exactly `Prepare` followed by `ComputeWithPrior`, so prepared and one-shot
  results are bit-identical (asserted by tests, not by convention).

In the comparison CLI the chain is prepared at most once per season, on the
first manifest window of that year, inside the same verified read-only,
always-rollback transaction as the window solves — one snapshot for every
read. The reuse cache is a plain per-run map: it is never persisted, never
shared across runs, and cannot go stale after a data correction (a fresh
run starts cold and re-reads everything). Because the prior input's row
bound is the fixed historical event time (`PriorCutoff(year-1)`) rather
than any window cutoff, an early first manifest window of a year cannot
restrict the prior or any later window's eligible games.

### Cost profile and timing

Synthetic benchmarks at realistic scale (136-team field, ~700 donor games
per season, 2004 warm-up → 2024 target, i.e. a 20-season chain; AMD Ryzen
7 7700, December 2026 draft):

| Work | Approx. cost |
| --- | ---: |
| Cold chain preparation (once per season per run) | ~18 ms, ~8 MB allocs |
| One window solve against a prepared prior | ~0.7 ms, ~0.4 MB allocs |
| One-shot convenience path (prepare + solve) | ~19 ms |
| Four windows of one season, one prepared prior | ~21 ms (vs ~75 ms one-shot ×4) |

For the rating math alone, the cold preparation dominates; each additional
window adds roughly a millisecond. This excludes database reads and the SRS
comparison. Reproduce with:

```sh
go test ./internal/marginrating -run '^$' \
  -bench 'BenchmarkPrepareColdChain|BenchmarkComputeTargetSeason|BenchmarkFourWindows' \
  -benchmem
```

(Benchmark names may evolve; run with `-bench .` to time everything.)

### What is and is not wired

Wired now: the comparison CLI (`cmd/ncaaf-rating-compare`) prepares the
chain once per season per run inside its verified transaction and reuses
it across that season's manifest windows; window results are unchanged by
construction (equivalence and out-of-order reuse are covered by tests in
`internal/marginrating`).

Also wired, strictly opt-in and default off: the scheduled football updater
persists a shadow snapshot of this rating per published latest window in
`fbs_margin_rating_snapshots` (the `fbs-margin-week-rating/2` series)
automatically on scheduled football ranking refreshes. The live path explicitly handles the latest ranking
window — the production loader anchors it at the latest stored kickoff, and
plural games can share that timestamp — via the inclusive
`ComputeWithPriorThrough` solve over `start_time <= cutoff` donor rows with
the same recency clock; every historical path keeps the strict `< cutoff`
convention, so this tool's results are unchanged. Nothing reads the shadow
table to compute any ranking. See [the live snapshot document](fbs-margin-rating-live.md)
for the write contract, activation, and limitations.

Also wired, strictly opt-in and default off: `ranker ncaaf
--margin-rating` recomputes this rating on demand from stored game data
(never from the snapshot tables) through the same shared window helper and
substitutes it, min-max normalized over the exact FBS field, for the
composite's 40% strength slot as a pure preview. The incumbent SRS is not
even computed on that path; record (45%) and SOS (15%) keep their
production weights, and nothing is persisted. With `--fcs` the same flag
becomes the FCS preview: the identical solver and constants run separately
over the FCS field and an FCS-only donor pool (both endpoints FCS in the
donor game's own season, no cross-division rows, no FBS prior carryover,
2004 warm-up so 2005 is the first previewed season) under a preview-only
model label (`fcs-margin-week-rating/1`) that is not a persisted series and
is never presented as the persisted FBS v2 model. Explicit weeks keep the
strict `< cutoff` convention; latest and
final windows use the inclusive live convention. See
[the live snapshot document](fbs-margin-rating-live.md) and the README's
ranker section for the exact window gates.

Also wired, strictly opt-in and default off: `ranker ncaaf --margin-rating
--ap-weights` reweights that preview's composite across the season instead
of holding the production 45/40/15 fixed — 30% record / 60% margin / 10%
SOS through week 4, a linear ramp (+2.5 record, −4 margin, +1.5 SOS points
per week) across weeks 5–13, and 55/20/25 from week 14 and for finals. The
schedule resolves from the ranking window the loader actually resolved
(explicit week, resolved latest week, or final), the effective weights are
printed with the preview, and the weights are an AP-alignment tuning
fitted to AP poll agreement — not a strength claim. FBS only: the flag is
refused with `--fcs`, with `--rating`, and without `--margin-rating`, and
nothing about the rating model, the persistence paths, or the flags-off
behavior changes. See the README's ranker section and
[the design decisions](design-decisions.md) for the fit numbers and
rationale.

## Historical event time vs known-data limit

Everything here is an event-time reconstruction: a game is usable when its
stored kickoff precedes the computation cutoff. A game that started before
the cutoff but finished after it is treated as known. This matches the
production loader and the replay tool, and it is not a knowledge-time (as-of
publish-date) reconstruction. Stored rows for future seasons or dated after
the cutoff are excluded by the loader, not silently trusted.

## Output interpretation

Per manifest window the JSON report carries per-team rows (name, id, rating
points, candidate rank, display score, incumbent SRS and SRS rank, signed
rank movement = incumbent SRS rank − candidate rank), a top-25 overlap, and
a Spearman rank correlation across the whole field (average ranks for ties;
null with a note if a side has no variance).

- Top-25 sets are competition ranks ≤ 25: exact ties widen a set past 25
  teams and fields smaller than 25 cap the overlap. The note field on the
  overlap states this.
- Positive rank movement means the candidate rates the team better.
- Agreement statistics describe ordering agreement only. They are not
  evidence of predictive skill, calibration, or head-to-head quality.

## Running

The tool requires explicit loopback `PG_*` settings and reuses the replay
manifest format (`ncaaf-replay-manifest/1`, optional per-window RFC3339
cutoff assertion). It refuses `.env` auto-loading, SQLite fallback,
non-loopback hosts, unresolved/fallback windows, and non-regular windows.

Example manifest (say `manifest.json`):

```json
{
  "schema": "ncaaf-replay-manifest/1",
  "windows": [
    {"year": 2024, "week": 10},
    {"year": 2024, "week": 12, "cutoff": "2024-11-19T05:00:00Z"}
  ]
}
```

Example run:

```sh
PG_HOST=127.0.0.1 PG_PORT=5432 PG_USER=stats PG_PASSWORD=... PG_DBNAME=stats \
  go run ./cmd/ncaaf-rating-compare --manifest manifest.json > rating-compare.json
```

Useful flags:

- `--profile` (default `v1`): the rating series to compare. `v2` switches
  the warm-up default to 1935, the donor kickoff floor to 1900-01-01, and
  the donor bound default to 131072 (the version-2 chain spans ~90 seasons).
- `--warm-up-season` (default: the selected profile's warm-up): prior
  recursion warm-up; window years must be after it. Overriding the profile's
  warm-up labels the report `custom` rather than claiming parity with stored ratings.
- `--max-game-rows` (default: the selected profile's bound): donor row bound
  per window, shared by the year's cold prior input and that window's
  same-season rows: the prior input consumes its rows once and every
  window's same-season query gets the remainder, so prior + window rows
  never exceed the bound. Exceeding it fails closed.

Data errors go to stderr with a non-zero exit; the JSON report goes to
stdout only when every window passed its assertions.

## Initial comparison on local football data

The [historical manifest](../cmd/ncaaf-rating-compare/testdata/historical-windows.json)
reproduces these nine windows against the stored results. Week labels are
production cutoff labels, not claims about the last game used. Historical
corrections to the data can change the numbers.

| Season | Week | Shared top 25 | Spearman |
| --- | ---: | ---: | ---: |
| 2023 | 4 | 21 | 0.898 |
| 2023 | 8 | 22 | 0.932 |
| 2023 | 14 | 23 | 0.950 |
| 2024 | 4 | 19 | 0.875 |
| 2024 | 8 | 18 | 0.896 |
| 2024 | 14 | 21 | 0.946 |
| 2025 | 4 | 17 | 0.899 |
| 2025 | 8 | 19 | 0.921 |
| 2025 | 14 | 19 | 0.949 |

Full-field agreement increased from week 4 to week 14 in all three seasons,
but top-25 membership still differed. For example, in 2025 week 14 both
rated Ohio State first, while James Madison went from 46th in SRS to 20th
in the candidate, and Arizona State went from 17th to 37th. These are
descriptive differences, not evidence that one ordering is better.

## Caveats

- Event-time, not knowledge-time (see above).
- Teams without a previous-season FBS rating shrink toward zero, including
  promoted newcomers; the incumbent handles sparse teams with its own
  backfill.
- The incumbent raw SRS here is the unblended default component; the opt-in
  early-season prior blend is applied only after ranking in the updater and
  is not modeled on either side.
- The prior chain is O(seasons) small solves, but it is prepared once per
  season per run and reused by every window of that season (see "Prepared
  prior and per-window reuse" above); the version-1 warm-up over a recent
  season is ~20 solves, and the version-2 warm-up ~90, each still small
  relative to the database reads.
