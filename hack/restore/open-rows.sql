-- Open rows of the resource ledger, per tenant. "Open" is the newest revision of a resource that has no ended_at.
-- Run it before and after close-open-rows.sql (see docs/restore.md): after, it must return no row.
-- One statement, no semicolon at the end: a recipe sends it as one argument and adds the semicolon itself.
SELECT tenant, count() AS open_rows FROM (SELECT * FROM showback.resource_revisions FINAL ORDER BY revision_start DESC LIMIT 1 BY tenant, composition_id, resource_id, metric) WHERE ended_at IS NULL GROUP BY tenant ORDER BY tenant
