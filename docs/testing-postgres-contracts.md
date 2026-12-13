# PostgreSQL contract tests

The disposable PostgreSQL 16 harness (`scripts/test-integration.sh`,
`internal/integration`, pinned image on the numeric loopback
`127.0.0.1:55432`) covers more than the freeze/rebuild publication and the
replay parity runs. Three further contract scenarios run under the same
bootstrap, and the runner's strict required-test check refuses a green run
that never executed any of them:

- `TestIntegration_SchemaContractOnPostgres` (internal/database)
- `TestIntegration_GameConflictGuardOnPostgres` (internal/updater)
- `TestIntegration_NCAAWBackfillOnPostgres` (internal/updater)

All of them fail — rather than skip — when the `STATS_TEST_PG_*` contract is
missing, and each scenario gets its own unique fixture database that is
dropped on completion.

## Schema contract on a fresh fixture (`internal/database`)

`TestIntegration_SchemaContractOnPostgres` runs the production constructor
(`database.NewDatabase` with explicit `DBParams`) and `MigrateSchema` — the
exact entry points docker-compose uses — on a fresh fixture database, then
verifies catalog and behavior:

- exactly the 17 migrated tables exist (no more, no fewer);
- the composite primary keys keep their `sport` scope
  (`team_names(team_id, sport)`, `team_seasons(team_id, year, sport)`) and
  their `postseason` scope
  (`team_week_results(team_id, year, week, postseason, sport)`);
- `games.game_id` is a globally unique primary key: PostgreSQL rejects reuse
  of the same ESPN event ID across sports, protecting the dependent stat tables;
- `fbs_season_priors.season` is a plain, non-serial primary key (no default,
  no identity), so explicit season-ending years are stored verbatim;
- `team_week_results.final_raw` is `double precision`, with a fractional
  value surviving a full round-trip;
- `fbs_margin_week_ratings` shares the published window key
  (`sport, team_id, year, week, postseason`), stores `rating_points` as
  `double precision`, `through_kickoff` as `timestamp with time zone`, and a
  non-null `model_version` (see docs/fbs-margin-rating-live.md);
- the versioned snapshot table `fbs_margin_rating_snapshots` carries the same
  columns and types with `model_version` added to the primary key, so
  separately versioned series never collide (see
  docs/fbs-margin-rating-live.md).

### numeric → double precision repair rehearsal

The same test also rehearses the documented repair path for the Compose
smoke-test finding (GORM's default `numeric` mapping for `final_raw`,
see docs/ncaaw-launch-plan.md): it degrades a populated fixture's
`final_raw` to `numeric`, inserts representative keyed fractional values
(regular weeks and the Final, two sports), reruns `MigrateSchema` — the
migrate-schema one-shot Compose service — and asserts the column is
`double precision` again with every keyed fractional value preserved, and
that a further migration rerun leaves the rows untouched. No production
schema change is involved: the migration is additive and the repair is the
existing documented behavior.

## Cross-sport game guard as a real upsert (`internal/updater`)

`TestIntegration_GameConflictGuardOnPostgres` runs the collision-check
bodies from the hermetic SQLite fixtures unchanged against real PostgreSQL:

- a cross-sport `insertGameInfo` upsert (`INSERT ... ON CONFLICT (game_id)
  DO UPDATE ... WHERE games.sport = '<sport>'`) must be refused atomically —
  the incumbent row's score, sport, and retry stay untouched and no
  dependent stat rows are written;
- the same refusal applies to the retry path (`markGameRetry`);
- a same-sport failed fetch flags `retry=1` without rewriting the incumbent
  row, and a successful later fetch upserts corrected scores and clears the
  flag.

On PostgreSQL the zero affected-row count of the guarded upsert is what
proves nothing was written — there is no read/write window for a concurrent
insert, and the assertion checks real rows rather than generated SQL.

## Women's backfill through the stats-web join (`internal/updater`)

`TestIntegration_NCAAWBackfillOnPostgres` additionally replays the ranking
join the stats-web frontend builds — `team_week_results` joined to
`team_names` on both `team_id` and `sport` — against the published fixture
data:

- regular snapshots surface positive ESPN weeks with `fbs=true` (D-I) and
  the women's display names;
- the explicit 2025-26 Final publication is `postseason=1`, `week=0`;
- the lookback season stays unpublished until its explicit publish run;
- shared school IDs (the men's and women's fixtures both use ID 11) join
  only their own sport's name — never a cross-sport mix;
- the joined `final_raw` values are identical to the stored `double
  precision` rows.
