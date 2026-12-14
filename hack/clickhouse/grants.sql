-- The privileges showback's ClickHouse user needs, and no others: ONE statement (users.d reads only
-- the first grants item). Scoped to showback's database, except SYSTEM RELOAD DICTIONARY, which
-- ClickHouse only grants globally (it cannot be given on a database).
-- Proven minimal-sufficient by hack/clickhouse/prove-grants.sh: the full list passes the whole
-- lifecycle test against a ClickHouse without a `default` user, and removing any single privilege
-- makes it fail.
GRANT CREATE DATABASE, CREATE TABLE, CREATE DICTIONARY, DROP TABLE, DROP DICTIONARY, SELECT, INSERT, OPTIMIZE, ALTER MODIFY TTL, ALTER ADD COLUMN, dictGet, SYSTEM VIEWS ON showback.*, SYSTEM RELOAD DICTIONARY ON *.*
