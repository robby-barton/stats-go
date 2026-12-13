#!/bin/sh
# Creates the limited test role used by the integration tests (runs inside
# the postgres:16-alpine init entrypoint; busybox sh, no bash). The image's
# bootstrap superuser never reaches the tests: the role below is a dedicated
# login with only CREATEDB (no superuser, no replication), which
# internal/integration verifies server-side before any DDL. TEST_PASSWORD is
# generated per run by scripts/test-integration.sh and never printed.
set -eu

psql -v ON_ERROR_STOP=1 --username "$POSTGRES_USER" --dbname "$POSTGRES_DB" <<EOSQL
CREATE ROLE ${TEST_USER} LOGIN PASSWORD '${TEST_PASSWORD}' CREATEDB;
EOSQL
