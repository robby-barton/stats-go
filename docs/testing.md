# Testing

The project has three test suites: fast default tests, PostgreSQL integration
tests, and a Compose startup smoke test.

## Unit and lint

```sh
go test ./...         # unit tests (SQLite-based, no external services)
make lint             # golangci-lint
```

## Integration tests (opt-in PostgreSQL on port 55432)

```sh
make test-integration # Docker and jq; disposable PostgreSQL 16
make test-all         # default, PostgreSQL, and Compose suites
```

The runner starts disposable PostgreSQL at `127.0.0.1:55432` and gives each
scenario its own database. It fails if a required test is skipped. See the
[PostgreSQL contract tests](testing-postgres-contracts.md) for details.

## Compose smoke test (`make test-smoke`)

The smoke test builds the real `Dockerfile` image and runs the full
deployment-style dependency graph — `db → migrate-schema → updater` — against
a disposable PostgreSQL 16, entirely inside an isolated Compose project and
private network. It never starts the production `docker-compose.yml` (that
file's dependency graph is only *rendered* for drift detection) and never
publishes a port, so it cannot collide with a running deployment or with the
integration-test instance on 55432.

Requirements: a running Docker daemon with the `docker compose` plugin,
`jq`, and `timeout`. Cached base images (`golang:1.26-alpine`,
`node:24-alpine`, `postgres:16-alpine`) speed up the first build; otherwise
they are pulled from Docker Hub.

```sh
make test-smoke       # scripts/compose-smoke.sh
```

What it verifies:

- **Drift check** — renders `docker-compose.yml` with an explicit dummy
  environment (`config --format json`, never started) and asserts the
  dependency graph the deployment relies on still matches the smoke
  environment: `migrate-schema` waits for a healthy `db` and runs
  `/migrate-schema`; `updater` waits for a healthy `db` and a successful
  migration.
- **Valid path** — the database becomes healthy, the one-shot
  `/migrate-schema` container exits zero, representative schema tables
  (`team_names`, `games`, `team_week_results`, `fbs_season_priors`,
  `fbs_margin_week_ratings`, `fbs_margin_rating_snapshots`) are
  queryable, `updater schedule` starts with `NCAAW_POLLING=true` and logs the
  women's basketball job registration, and a real `SIGTERM` shuts the updater
  down gracefully with exit code zero.
- **Failure path** — a second isolated project points *only* the migrator at
  a deliberately missing database; `/migrate-schema` exits non-zero and the
  `service_completed_successfully` gate keeps the updater from ever starting.

Each run uses a unique project and an internal network with no published
ports or external routes. Database state lives on a tmpfs, and Compose uses
fixed test-only credentials, an empty env file, and no deploy script.
Startup, migration, scheduler readiness, and shutdown are time-bounded.
The runner prints service logs on failure and tears down its project.

## CI rollout

The `Compose Smoke` workflow (`.github/workflows/compose-smoke.yml`) runs
`make test-smoke` on GitHub-hosted runners (Docker is preinstalled). During
the stabilization period it is wired as **nonblocking**:

- **Pull requests** — the job runs on every PR and reports its true result,
  but it is not a required branch-protection check.
- **Deploy** — the job runs for signal on pushes to `master` but is not in
  the deploy job's `needs`, so it cannot gate deployment.

Once the smoke test is stable, add `Compose Smoke / compose-smoke` to the
required checks on `master` and add `compose-smoke` to the deploy job's
`needs` in `deploy.yml`.
