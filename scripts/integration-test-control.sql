-- Bootstrap for the disposable integration-test control database, mounted
-- by scripts/test-integration.sh into docker-entrypoint-initdb.d. The
-- integration helper refuses any DDL until this test-only marker has been
-- verified (read-only) in the control database, so a misconfigured
-- STATS_TEST_PG_DBNAME pointing at a real database fails immediately.
CREATE TABLE integration_test_marker (
    id integer PRIMARY KEY,
    purpose text NOT NULL
);

INSERT INTO integration_test_marker (id, purpose)
VALUES (1, 'stats-go disposable integration tests: DDL is permitted only against this control database');

-- The test role may read the marker but never write it. (Env substitution
-- does not apply to .sql init files, so the role name matches TEST_USER in
-- scripts/test-integration.sh; 01-test-role.sh creates it first.)
GRANT SELECT ON integration_test_marker TO stats_test;
