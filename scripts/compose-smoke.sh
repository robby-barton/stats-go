#!/usr/bin/env bash
# Start only the disposable stack. The deployment file is rendered, never run.
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."
project="stats-smoke-$(date +%s)-$$"
export SMOKE_MIGRATION_DB=smoke

for tool in docker jq timeout; do
  command -v "$tool" >/dev/null || { echo "$tool is required" >&2; exit 1; }
done

docker compose version >/dev/null

log() { printf '[compose-smoke] %s\n' "$*"; }
fail() { log "FAIL: $*" >&2; exit 1; }
compose() {
  local limit="$1"
  shift
  timeout "$limit" docker compose --env-file /dev/null -f compose.test.yml -p "$project" "$@"
}

cleanup() {
  local status=$?
  if ((status != 0)); then
    compose 30 logs --no-color >&2 || true
  fi
  if ! compose 60 down -v --remove-orphans --rmi local; then
    log "teardown failed for $project" >&2
    if ((status == 0)); then status=1; fi
  fi
  exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

# Use a clean environment for interpolation: shell variables otherwise beat
# --env-file. The rendered config is piped directly to the drift assertions.
log 'checking deployment Compose wiring without starting it'
env -i PATH="$PATH" HOME="${HOME:-/tmp}" \
  PG_HOST=dummy PG_PORT=5432 PG_USER=dummy PG_PASSWORD=dummy PG_DBNAME=dummy PG_SSLMODE=disable \
  DB_USER=dummy DB_PASSWORD=dummy DB_NAME=dummy DB_DATA=./pgdata-dummy CF_PAGES_PROJECT=dummy \
  CLOUDFLARE_API_TOKEN= CLOUDFLARE_ACCOUNT_ID= \
  timeout 30 docker compose --env-file /dev/null -f docker-compose.yml config --format json |
  jq -e '.services |
    .db.healthcheck.test != null and
    .["migrate-schema"].depends_on.db.condition == "service_healthy" and
    .["migrate-schema"].entrypoint == ["/migrate-schema"] and
    .updater.depends_on.db.condition == "service_healthy" and
    .updater.depends_on["migrate-schema"].condition == "service_completed_successfully" and
    (.updater.entrypoint == null or .updater.entrypoint == ["/updater", "schedule"])' >/dev/null ||
  fail 'deployment Compose startup wiring differs from smoke expectations'

log 'building and starting the disposable stack'
compose 720 build
compose 120 up -d --wait --wait-timeout 90 db
compose 120 up -d --no-build migrate-schema
migrator=$(compose 30 ps -aq migrate-schema)
[ -n "$migrator" ] || fail 'migrator container is missing'
[ "$(timeout 90 docker wait "$migrator")" = 0 ] || fail 'migration did not exit zero'
compose 30 exec -T db psql -X -U smoke -d smoke -v ON_ERROR_STOP=1 -q -c '
  SELECT 1 FROM public.team_names LIMIT 0;
  SELECT 1 FROM public.games LIMIT 0;
  SELECT 1 FROM public.team_week_results LIMIT 0;
  SELECT 1 FROM public.fbs_season_priors LIMIT 0;
  SELECT 1 FROM public.fbs_margin_week_ratings LIMIT 0;
  SELECT 1 FROM public.fbs_margin_rating_snapshots LIMIT 0;' >/dev/null

compose 120 up -d --no-build updater
updater=$(compose 30 ps -q updater)
[ -n "$updater" ] || fail 'updater container is not running'
ready=0
for ((i=0; i<45; i++)); do
  logs=$(timeout 5 docker logs "$updater" 2>&1)
  if [[ "$logs" == *"ncaaw polling enabled: women's basketball scheduled jobs registered"* ]]; then
    ready=1
    break
  fi
  [ "$(timeout 5 docker inspect -f '{{.State.Running}}' "$updater")" = true ] ||
    fail 'updater exited before registering scheduled jobs'
  sleep 1
done
((ready)) || fail 'updater did not register scheduled NCAAW jobs'
log 'schema is queryable and updater registered NCAAW jobs; sending SIGTERM'
timeout 25 docker stop --time 15 "$updater" >/dev/null
[ "$(timeout 5 docker inspect -f '{{.State.ExitCode}}' "$updater")" = 0 ] ||
  fail 'updater did not exit zero after SIGTERM'

# Start from a fresh database but reuse the just-built images. Only the
# migrator receives the bad database name; all other settings are unchanged.
compose 60 down -v --remove-orphans
export SMOKE_MIGRATION_DB=missing_smoke_db
compose 120 up -d --wait --wait-timeout 90 db
log 'checking that a failed migration blocks updater startup'
if compose 120 up -d --no-build updater; then
  fail 'Compose reported success despite the missing migration database'
fi
migrator=$(compose 30 ps -aq migrate-schema)
[ -n "$migrator" ] || fail 'failed migration container is missing'
[ "$(timeout 90 docker wait "$migrator")" = 1 ] || fail 'migration did not exit 1'
logs=$(timeout 5 docker logs "$migrator" 2>&1)
[[ "$logs" == *'database "missing_smoke_db" does not exist'* ]] ||
  fail 'migration did not report the expected missing database'
updater=$(compose 30 ps -aq updater)
if [ -n "$updater" ]; then
  [ "$(timeout 5 docker inspect -f '{{.State.Status}}' "$updater")" = created ] ||
    fail 'updater started despite the failed migration'
fi
log 'passed both startup paths'
