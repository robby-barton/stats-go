#!/usr/bin/env bash
# Disposable-PostgreSQL integration test runner.
#
# CI (.github/workflows/integration-test.yml) and `make test-integration`
# both call this script, so local and CI runs share one bootstrap:
#
# - pinned major image (postgres:16-alpine), published on the loopback
#   interface only, tmpfs data directory, unique container name
# - bounded readiness wait, guaranteed container cleanup on exit
# - no secrets: the role/password/control-database are test-only and the
#   password is generated per run (never stored or printed)
# - the control database is initialized with the test-only marker
#   (integration-test-control.sql) that internal/integration verifies,
#   read-only, before any DDL; each scenario gets a unique fixture database
#   which the tests drop when they finish
#
# Extra arguments are appended to the go test invocation (e.g. -v). The
# result check is strict and never relaxed: the run passes only if each of
# the six required tests actually ran and passed (skipped or excluded
# tests cannot turn the run green) and the go test command itself succeeded.
# To debug a single test, provision a server yourself and export the
# STATS_TEST_PG_* contract from internal/integration.
set -euo pipefail

IMAGE="postgres:16-alpine"
PORT=55432
TEST_USER="stats_test"
BOOTSTRAP_USER="bootstrap_admin"
CONTROL_DB="stats_integration_control"
CONTAINER="stats-test-pg-$(date +%s)-$$"
TEST_PASSWORD="$(head -c 16 /dev/urandom | od -An -tx1 | tr -d ' \n')"
BOOTSTRAP_PASSWORD="$(head -c 16 /dev/urandom | od -An -tx1 | tr -d ' \n')"
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
INIT_SQL="${SCRIPT_DIR}/integration-test-control.sql"
INIT_ROLE="${SCRIPT_DIR}/integration-test-control-role.sh"

for tool in docker jq; do
  command -v "$tool" >/dev/null 2>&1 || { echo "$tool is required" >&2; exit 1; }
done
[ -f "$INIT_SQL" ] || { echo "missing $INIT_SQL" >&2; exit 1; }
[ -x "$INIT_ROLE" ] || { echo "$INIT_ROLE must be executable" >&2; exit 1; }

results="$(mktemp /tmp/stats-it-results.XXXXXX.json)"
cleanup() {
  docker rm -f "$CONTAINER" >/dev/null 2>&1 || true
  if [ "${status:-0}" -eq 0 ]; then rm -f "$results"; else echo "go test JSON: $results" >&2; fi
}
trap cleanup EXIT
trap 'status=130; exit "$status"' INT
trap 'status=143; exit "$status"' TERM

docker run --rm -d --name "$CONTAINER" \
  -e POSTGRES_USER="$BOOTSTRAP_USER" \
  -e POSTGRES_PASSWORD="$BOOTSTRAP_PASSWORD" \
  -e POSTGRES_DB="$CONTROL_DB" \
  -e TEST_USER="$TEST_USER" \
  -e TEST_PASSWORD="$TEST_PASSWORD" \
  -p "127.0.0.1:${PORT}:5432" \
  --tmpfs /var/lib/postgresql/data \
  -v "${INIT_ROLE}:/docker-entrypoint-initdb.d/01-test-role.sh:ro" \
  -v "${INIT_SQL}:/docker-entrypoint-initdb.d/02-control-marker.sql:ro" \
  "$IMAGE" >/dev/null

echo "disposable PostgreSQL (postgres:16-alpine) on 127.0.0.1:${PORT}, container ${CONTAINER}"

ready=0
for _ in $(seq 1 60); do
  # The entrypoint's init server uses only a Unix socket. Require TCP so
  # readiness cannot race with shutdown of that temporary server.
  if docker exec "$CONTAINER" pg_isready -h 127.0.0.1 -t 1 -U "$TEST_USER" -d "$CONTROL_DB" >/dev/null 2>&1; then
    ready=1
    break
  fi
  sleep 1
done
if [ "$ready" -ne 1 ]; then
  echo "disposable PostgreSQL did not become ready in time" >&2
  docker logs --tail 50 "$CONTAINER" >&2 || true
  status=1
  exit 1
fi

export STATS_TEST_PG_HOST=127.0.0.1
export STATS_TEST_PG_PORT="$PORT"
export STATS_TEST_PG_USER="$TEST_USER"
export STATS_TEST_PG_PASSWORD="$TEST_PASSWORD"
export STATS_TEST_PG_DBNAME="$CONTROL_DB"
export STATS_TEST_PG_SSLMODE=disable

status=0
go test -tags=integration -count=1 -timeout=3m -json ./... "$@" >"$results" || status=$?

# Human-readable summary of per-test outcomes.
jq -r 'select(.Test != null and (.Action == "pass" or .Action == "fail" or .Action == "skip"))
  | "\(.Action)\t\(.Test)"' "$results" | sort -u || true

# Each required test must have actually run and passed: a skipped or
# excluded test can never turn this run green.
check_results() {
  local required package test_name actions
  for required in \
    database:TestIntegration_SchemaContractOnPostgres \
    updater:TestIntegration_FreezeOnPostgres \
    updater:TestIntegration_RebuildPublicationOnPostgres \
    updater:TestIntegration_GameConflictGuardOnPostgres \
    updater:TestIntegration_MarginRatingSnapshotOnPostgres \
    updater:TestIntegration_NCAAWBackfillOnPostgres \
    ncaafreplay:TestReadOnlyReplayAgainstDisposablePostgreSQL; do
    package="github.com/robby-barton/stats-go/internal/${required%%:*}"
    test_name="${required#*:}"
    actions="$(jq -r --arg p "$package" --arg t "$test_name" \
      'select(.Package == $p and .Test == $t) | .Action' "$results" | sort -u | tr '\n' ' ')" || return 1
    case "$actions" in
      *run*) ;;
      *) echo "FAIL: ${test_name} never ran (excluded or filtered out)" >&2; return 1 ;;
    esac
    case "$actions" in
      *skip*) echo "FAIL: ${test_name} was skipped" >&2; return 1 ;;
    esac
    case "$actions" in
      *pass*) ;;
      *) echo "FAIL: ${test_name} did not pass" >&2; return 1 ;;
    esac
  done
}

if [ "$status" -ne 0 ]; then
  jq -jr 'select(.Output != null) | .Output' "$results" >&2 || true
  echo "go test failed (exit ${status})" >&2
  exit "$status"
fi
check_results || { status=1; exit 1; }

leftovers="$(docker exec "$CONTAINER" psql -X -v ON_ERROR_STOP=1 \
  --username "$BOOTSTRAP_USER" --dbname "$CONTROL_DB" -Atc \
  "SELECT datname FROM pg_database WHERE starts_with(datname, 'stats_it_')")" || { status=1; exit 1; }
if [ -n "$leftovers" ]; then
  printf 'FAIL: fixture databases were not cleaned up:\n%s\n' "$leftovers" >&2
  status=1
  exit 1
fi
echo "integration tests passed"
