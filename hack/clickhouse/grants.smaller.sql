-- The statement krateo-observability can give showback_app once it follows this release: grants.sql without the three privileges only the price
-- dictionary needed (CREATE DICTIONARY, dictGet, SYSTEM RELOAD DICTIONARY ON *.*; the global grant goes with them, so the statement is scoped to showback.* alone).
-- DROP DICTIONARY stays for this release: the start drops the dictionary an older release left (and does nothing when there is none). It can go in the
-- release after every estate has been through this one.
-- hack/clickhouse/prove-grants.sh proves it minimal-sufficient (the lifecycle passes with it and fails with any single privilege removed) and that
-- grants.sql, the list production has until observability moves its pin, still works; check-observability-grants.py check --smaller keeps the two in step.
-- Not generated from the chart: when observability's pin carries this statement, grants.sql is regenerated equal to it and this file is deleted.
GRANT CREATE DATABASE, CREATE TABLE, DROP TABLE, DROP DICTIONARY, SELECT, INSERT, OPTIMIZE, ALTER MODIFY TTL, ALTER ADD COLUMN, ALTER MODIFY ORDER BY, ALTER VIEW MODIFY QUERY, SYSTEM VIEWS ON showback.*
