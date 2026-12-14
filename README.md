# College Sports Computer Ranking

A Go application that pulls game data from the ESPN API and computes SRS/SOS
composite rankings for college football and basketball teams
(men's and women's).

## Overview

The system consists of two CLI tools:

- **Ranker** — calculates and prints rankings for a given year/week
- **Updater** — scheduled service that fetches games, updates the database,
  and computes rankings

Rankings use a composite algorithm based on Simple Rating System (SRS) and
Strength of Schedule (SOS). Football supports both FBS and FCS divisions;
basketball (men's and women's) ranks D1 teams only.

## Getting Started

### Prerequisites

- Go 1.26+
- golangci-lint (for linting)
- PostgreSQL (optional — SQLite is used automatically when no PG env vars are set)

### Setup

```sh
cp .env-sample .env   # configure database credentials
make modules          # sync Go module dependencies
```

### Environment Variables

Set in `.env` (see `.env-sample` for the full list):

| Variable | Description |
|----------|-------------|
| `PG_HOST`, `PG_PORT`, `PG_USER`, `PG_PASSWORD`, `PG_DBNAME`, `PG_SSLMODE` | PostgreSQL connection (omit all to use SQLite) |
| `DEPLOY_SCRIPT` | Path to a script run after each ranking update (optional) |

## Usage

### Ranker

Generate and print a ranking. The ranker uses sport subcommands (`ncaaf`,
`ncaam`, `ncaaw`):

```sh
make ranker OPTS="ncaaf"                # current football season, all teams
make ranker OPTS="ncaaf -t 25"          # top 25 football
make ranker OPTS="ncaaf -y 2024 -w 12"  # specific year and week
make ranker OPTS="ncaaf -f"             # rank FCS instead of FBS
make ranker OPTS="ncaaf --margin-rating" # preview: substitute FBS margin strength for the 40% SRS slot
make ranker OPTS="ncaaf -f --margin-rating" # preview: the same formula for the FCS field
make ranker OPTS="ncaaf -y 2026 -w 8 --margin-rating --ap-weights" # preview: AP-aligned weekly composite weights
make ranker OPTS="ncaam"                # current basketball season, D1
make ranker OPTS="ncaam -t 25"          # top 25 basketball
make ranker OPTS="ncaaw"                # current women's basketball season, D1
```

| Subcommand | Flag | Type | Default | Description |
|------------|------|------|---------|-------------|
| `ncaaf` | `-y` | int | most recent | Year to rank |
| | `-w` | int | most recent | Week of the season |
| | `-f` | bool | false | Rank FCS instead of FBS |
| | `-t` | int | all | Print only the top N teams |
| | `-r` | bool | false | Print SRS ratings instead of full ranking |
| | `--margin-rating` | bool | false | Substitute margin-strength points for the composite's 40% strength slot — the deployed FBS rating by default, the FCS preview with `--fcs` (pure preview; see below) |
| | `--ap-weights` | bool | false | Reweight the `--margin-rating` composite to the AP-aligned weekly ramp — 30/60/10 record/margin/SOS through week 4, a linear ramp to 55/20/25 by week 14, held through finals (FBS only; pure preview; see below) |
| `ncaam` | `-y` | int | most recent | Year to rank |
| | `-w` | int | most recent | Week of the season |
| | `-t` | int | all | Print only the top N teams |
| | `-r` | bool | false | Print SRS ratings instead of full ranking |
| `ncaaw` | `-y` | int | most recent | Year to rank |
| | `-w` | int | most recent | Week of the season |
| | `-t` | int | all | Print only the top N teams |
| | `-r` | bool | false | Print SRS ratings instead of full ranking |

With `ncaaf --margin-rating` the ranker recomputes the deployed
version-2 FBS margin-strength rating on demand (`fbs-margin-week-rating/2`:
1935 warm-up, 1900 kickoff floor, 131072 donor-row bound) from stored game
data — never from the snapshot tables — inside one read-only database
snapshot, and substitutes it, min-max normalized over the exact FBS field,
for the composite's 40% strength slot. Record (45%) and SOS (15%) keep their
production weights and values, and competition ranks (ties sharing the
smaller rank) are unchanged. The flag is football-only; with `--fcs` it is
the FCS preview instead (below). FBS seasons at or before the 1935 warm-up
are refused. Explicit weeks use the derived Tuesday-midnight cutoff with the
strict comparison (the same convention as `cmd/ncaaf-rating-compare`);
latest/final windows use the latest stored kickoff inclusively (the live
convention). Unresolved, wrong-season, missing-explicit-week, preseason,
and future-kickoff windows are refused rather than previewed against
unrelated data — nothing is saved and the scheduled behavior is untouched.
`--rating` with the flag prints the standalone margin-strength points table
(raw points, not SRS); without it the composite table's strength column
shows the strength rank instead of an uncomputed SRS rank. See
[the margin-rating document](docs/ncaaf-margin-rating.md) for the model.

With `ncaaf -f --margin-rating` the same formula runs separately for FCS:
identical solver, constants (35-point margin clip, 2.5-point home-field
allowance, 70% prior pull, 100-day recency half-life), 40/45/15 weights,
and 131072 donor-row bound — but over an independent FCS-only donor pool:
both donor endpoints (and every rated team) must be FCS
(`team_seasons.fbs = 0`) in each donor game's own season, with no
cross-division games and no carryover of FBS strength across a division
switch. The FCS warm-up is 2004, so the first FCS preview season is 2005;
sparse FCS seasons are previewed, never failed. This is a pure preview
model (`fcs-margin-week-rating/1`): it is not a persisted series and is
never claimed to be the persisted FBS v2 model — the printed table says
`FCS` and labels it a non-persisted preview.

With `ncaaf --margin-rating --ap-weights` the preview's composite is
reweighted by the resolved ranking week instead of holding the production
45/40/15 fixed: 30% record / 60% margin / 10% SOS through week 4, a linear
ramp (+2.5 record, −4 margin, +1.5 SOS percentage points per week) through
week 14, and 55% record / 20% margin / 25% SOS from week 14 onward and for
finals. Week 8 uses 40/44/16. Latest previews use the resolved ranking week;
finals always use the late weights. The ranker prints the effective weights
to stderr. This is FBS-only and requires `--margin-rating`; it does not
combine with `--fcs` or standalone `--rating`. The weights were chosen for
AP poll agreement, not to improve the underlying strength rating — see
[the margin-rating document](docs/ncaaf-margin-rating.md) for the fit
numbers and limits.

The `ncaaw` command ranks the same single D-I division with the same
basketball parameters as `ncaam` (25-game SRS quota, one season of lookback,
25/60/15 record/SRS/SOS weights) on women's ESPN data. A women's regular
snapshot covers completed games through the named ESPN week, ending at the
next Monday midnight Eastern. A missing week is an error, not an alias for
the latest ranking. Postseason results update one Final per season.

### Offline NCAAF replay

To check that an explicit-cutoff replay matches the default FBS ranking
calculation on a local PostgreSQL fixture, use `cmd/ncaaf-replay`. It does
not publish rankings or fetch game or poll data. See the
[setup and parity guide](docs/ncaaf-readonly-replay.md).

### Updater

Run one-off operations or start the scheduled service. One-shot commands are
nested under sport subcommands (`ncaaf`, `ncaam`, `ncaaw`). The `schedule`
command runs football and men's basketball; women's basketball joins the
schedule only with the opt-in `--ncaaw-polling` flag (or `NCAAW_POLLING=true`
in the environment). Use ESPN's season-ending year for
basketball (`2027` means 2026–27):

```sh
make updater OPTS="schedule"                      # schedule football and men's basketball
make updater OPTS="schedule --ncaaw-polling"      # also schedule women's basketball (opt-in)
make updater OPTS="ncaaf games"                   # update current week's football games
make updater OPTS="ncaaf games --all"             # update all football games for current year
make updater OPTS="ncaaf games --single 12345"    # force-update a single game by ID
make updater OPTS="ncaaf ranking"                 # update current football rankings
make updater OPTS="ncaaf ranking --all"           # update all football rankings
make updater OPTS="ncaaf teams"                   # update football team info
make updater OPTS="ncaaf season"                  # update football season info
make updater OPTS="ncaaf margin-rating-backfill"  # dry-run the historical FBS margin-rating backfill
make updater OPTS="ncaaf margin-rating-backfill --apply"  # write it
make updater OPTS="ncaam games --all"             # update all basketball games
make updater OPTS="ncaam ranking"                 # update basketball rankings
make updater OPTS="ncaam backfill --from 2021 --to 2025"  # backfill a year range
make updater OPTS="ncaaw teams"                   # import women's team metadata
make updater OPTS="ncaaw season --year 2027"       # import 2026–27 D-I team seasons
make updater OPTS="ncaaw games --year 2027"       # import completed 2026–27 women's games
make updater OPTS="ncaaw ranking"                 # compute the latest women's ranking
```

| Subcommand | Command | Flags | Description |
|------------|---------|-------|-------------|
| `schedule` | | `--fbs-early-season-prior`, `--ncaaw-polling` | Run as scheduled service (football and men's basketball). Successful football ranking refreshes also store [FBS margin ratings](docs/fbs-margin-rating-live.md). `--fbs-early-season-prior` optionally blends a [preseason prior](docs/fbs-early-season-prior.md) into published football rankings. `--ncaaw-polling` optionally adds the women's basketball jobs (`NCAAW_POLLING` env) — see [the launch plan](docs/ncaaw-launch-plan.md) |
| `ncaaf` / `ncaam` / `ncaaw` | `games` | `--all`, `--single <id>`, `--year <y>` | Update games (current week by default) |
| | `ranking` | `--all`, `--fbs-early-season-prior` | Update rankings (current season by default; the prior flag requires `--all` and is football-only) |
| | `teams` | | Update team info from ESPN |
| | `season` | | Update season info |
| | `backfill` | `--from`, `--to` | Backfill seasons, games, and rankings for a year range |
| `ncaaf` | `margin-rating-backfill` | `--apply` (default off), `--from`, `--to` (optional) | Historical [FBS margin-rating](docs/fbs-margin-rating-backfill.md) shadow snapshot backfill: dry run by default, fill-only, never the live-owned latest window |
| `ncaaw` | `backfill` | `--publish-from` (optional) | Earliest verified year to publish (defaults to `--to`) |

### Verified women's basketball backfill

```sh
make updater OPTS="ncaaw backfill --from 2026 --to 2027"
```

This audits completed games and D-I team metadata for both seasons, then
publishes **only 2026–27**. The prior season is loaded for the model's lookback,
not published. To include an archive, set `--publish-from` and include the
preceding lookback season in `--from` (for example, `--from 2025 --to 2027
--publish-from 2026`). Years outside the publication range are not modified.

A failed audit leaves existing rankings in place; successfully imported games
and metadata can remain for the next attempt. Start on a disposable database,
allow time for the rate-limited game summaries, and don't run another women's
import or ranking update concurrently. Use the backfill, not the one-off
`ranking` command, for a verified publication. See the
[launch plan](docs/ncaaw-launch-plan.md) for release checks.

### FBS early-season prior (opt-in, default off)

By default the updater publishes exact baseline rankings. With the sole
`--fbs-early-season-prior` flag, the `schedule` command automatically
freezes one validated FBS preseason prior per season (stored immutably in
the `fbs_season_priors` table, checksum-verified on every read) during the
bounded August 10–16 Eastern window — including automatic retries after the
annual football season initialization — and blends it into early-season
scheduled football rankings only. The anchor is always midnight Eastern on
August 10 of the season year (the fixed policy anchor), with a full bypass
56 Eastern calendar days later.

```sh
updater schedule --fbs-early-season-prior
```

The same flag also opts the one-shot football ranking command into the same
policy: `updater ncaaf ranking --all --fbs-early-season-prior` rebuilds all
rankings while reconstructing one prior freshly in memory per season in scope
(including the current season) with exactly the scheduled freeze method —
stored prior values are never used as inputs. Because the rebuild is the
authoritative rerun, it then publishes the freshly computed priors over the
stored rows (replacing existing rows, current season included, midseason
allowed) atomically with the rebuilt ranking upserts, and invalidates the
stale prior of any season it cannot reconstruct; any write failure rolls the
whole publication back. Because it recomputes from current stored data, its
numbers can differ from any hypothetical historical snapshot when team
metadata or game data has been revised; and `ranking --all` (with or without
the flag) can overwrite rows the scheduler blended earlier. Plain
`ncaaf ranking` and backfill recomputation stay at the exact baseline.

See [docs/fbs-early-season-prior.md](docs/fbs-early-season-prior.md) for the
automatic freeze policy, the stored-artifact contract, baseline fallback,
and how to disable it. Without the flag no prior job is registered, the
stored table is never read or written, and nothing changes.

### Live FBS margin-rating snapshots

On each successful scheduled football ranking refresh, the updater also
calculates the [FBS margin-strength rating](docs/ncaaf-margin-rating.md)
and stores it in `fbs_margin_rating_snapshots` as the
`fbs-margin-week-rating/2` series. No flag or environment setting is
needed. The snapshot matches the published window, cutoff, and FBS
field. Its calculation and write happen after the normal rankings are
published, so a failure only logs a warning and keeps any previous
snapshot. Published SRS, composite rankings, and stats-web are unchanged.
The retired version-1 table `fbs_margin_week_ratings` is preserved
untouched.

This runs whether or not `--fbs-early-season-prior` is enabled. See
[the live snapshot documentation](docs/fbs-margin-rating-live.md) for the
schema, an SRS comparison query, and deployment notes.

Historical windows (back to the first published season, 1936, via the 1935
warm-up) can be filled with the separate one-shot
`updater ncaaf margin-rating-backfill` (dry run by default, `--apply` to
write, optional `--from`/`--to` season bounds for a canary). It is strictly
fill-only and version-filtered, never touches the scheduler-owned latest
window or any stored snapshot, and writes only
`fbs_margin_rating_snapshots` — see
[the backfill documentation](docs/fbs-margin-rating-backfill.md).

## Development

```sh
make ranker           # build and run ranker
make updater          # build and run updater
make test             # run the default (hermetic) test suite
make test-integration # run integration tests against a disposable PostgreSQL 16 container
make test-smoke       # verify container startup and migration gating
make test-all         # run all three test suites
make lint             # run golangci-lint
make format           # go fmt
```

`make test-integration` requires Docker and `jq`. It starts a disposable
`postgres:16-alpine` container on `127.0.0.1:55432` with temporary storage and
random test-only credentials. Each scenario gets its own database, which is
dropped after the test; the container is removed when the runner exits. The tests
**fail rather than skip** without that bootstrap: they require the explicit
`STATS_TEST_PG_*` contract documented in `internal/integration` (numeric
loopback host/port, a dedicated non-superuser `CREATEDB` role and control
database, and a test-only marker), refuse inherited libpq environment, and never
touch production or ESPN. CI (pull requests and deploys) runs the same
bootstrap; the run is checked so each required test must actually pass.

Use `make test-smoke` to verify container startup and migration gating in an
isolated Compose project. See [Testing](docs/testing.md) for requirements and
what each suite covers.

## Project Structure

```
cmd/
  ranker/             CLI: calculate and print rankings
  updater/            CLI: fetch games, update DB, compute rankings
  migrate/            CLI: one-time migration from PostgreSQL to SQLite
internal/
  config/             Environment-based configuration (godotenv)
  database/           GORM models and DB initialization (Postgres + SQLite)
  espn/               ESPN API client (game schedules, stats, team info)
  game/               Game data parsing and stat extraction
  logger/             Structured logging (zap)
  ranking/            Ranking algorithm (SRS, SOS, composite scoring)
  team/               Team info parsing from ESPN
  updater/            Orchestration of DB updates and ranking computation
```

## Deployment

The project uses a Docker multi-stage build to produce a minimal Alpine image
running the updater in scheduled mode.

```sh
make local-deploy     # build and run via docker compose
```

In production, the container runs `updater schedule`, which polls for completed
games during each sport's season (football: Aug–Jan, basketball: Nov–Apr).
Women's basketball polling is opt-in: set `NCAAW_POLLING=true` in Compose's
`.env` and recreate the updater. To turn it off, set it back to `false` and
recreate the updater; imported data and rankings stay in place. Before
turning it on, catch up any missed games with the verified backfill. Scheduled
polling only covers today and yesterday Eastern. New women's snapshots go
through the shared site build trigger, even before the frontend displays them.

## CI/CD

GitHub Actions runs two top-level workflows:

- **Pull Requests** — lint and test on PRs targeting master
- **Deploy** — lint, test, build Docker image, and push to DigitalOcean
  Container Registry on merge to master

Both also invoke the shared integration-test workflow, which runs the
disposable-PostgreSQL integration suite (see Development above).
