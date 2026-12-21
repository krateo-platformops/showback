-- A FIXTURE, not what showback needs: the statement krateo-observability 0.1.110 gives showback_app (copied from its values.yaml). It is the
-- planted control of hack/clickhouse/prove-grants.sh (upgrading the estate of 0.12.9 with it must be refused, naming ALTER ORDER BY) and of
-- check-observability-grants.py (it must NOT equal the pinned source). Never edit it to follow a newer chart.
GRANT CREATE DATABASE, CREATE TABLE, CREATE DICTIONARY, DROP TABLE, DROP DICTIONARY, SELECT, INSERT, OPTIMIZE, ALTER MODIFY TTL, ALTER ADD COLUMN, dictGet, SYSTEM VIEWS ON showback.*, SYSTEM RELOAD DICTIONARY ON *.*
