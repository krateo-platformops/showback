-- The privileges showback's ClickHouse user needs, and no others: one statement, scoped to
-- showback's database. Used as the user's only grants item (users.d reads the first one).
-- Proven minimal-sufficient by hack/clickhouse/prove-grants.sh: the full list passes the whole
-- lifecycle test against a ClickHouse without a `default` user, and removing any single privilege
-- makes it fail.
GRANT CREATE DATABASE, CREATE TABLE, CREATE VIEW, CREATE DICTIONARY, DROP TABLE, DROP VIEW, DROP DICTIONARY, SELECT, INSERT, OPTIMIZE, dictGet, SYSTEM RELOAD DICTIONARY, SYSTEM VIEWS ON showback.*
