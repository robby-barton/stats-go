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

Donor SQL contract (loader in `cmd/ncaaf-rating-compare`):

- `games` rows for sport `ncaaf` with `retry = 0` and `postseason` phase 0
  (regular season) or 1 (postseason); preseason rows (`postseason = -1`) are
  never donors.
- Valid completed scored games: non-negative, unequal scores, distinct team
  IDs, and a "modern times" floor
  (`start_time > 2000-01-01`) that excludes zero/unusable kickoff instants.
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
recursively: the warm-up season (2004, pinned in code) has zero priors, and
each later season carries the previous season's end rating via the
`0.70*prior` anchor. This is the only way prior history reaches the current
window; previous-season games are not fit again as game terms. This differs
from the incumbent, whose SRS reaches back two loaded seasons
with an unbounded per-team backfill. The two models deliberately use prior
history differently, and any comparison must be read with that difference in
mind.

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

- `--warm-up-season` (default 2004): prior recursion warm-up; window years
  must be after it.
- `--max-game-rows` (default 32768): donor row bound per window; exceeding
  it fails closed.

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
- Recomputing priors is O(seasons) linear solves per window; a 2004 warm-up
  over a recent season performs ~20 small solves, which is cheap but not
  free.
