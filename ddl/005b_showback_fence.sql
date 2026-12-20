-- Lease-epoch fencing of billing, the factors (migration 023; the rule is in README "Lease epoch").
--
-- Two processes sample a tenant's child one after the other (a rollout hands the sampling over); each posts the span of the window it covered
-- and carries the epoch of its tenure (usage_records.piece_epoch, the Lease's leaseTransitions). The Lease keeps the tenures disjoint under its
-- own timing, but a holder frozen past the lease duration can finish one more poll after its successor took over: then two pieces of one
-- window overlap, and both would be summed. A piece is rated for the part of its span that no piece of a HIGHER epoch of the same
-- (tenant, source, window) covers; the newest epoch is rated whole; a piece fully covered is rated 0. Rows without an epoch (a writer that
-- sends none) neither trim nor are trimmed.
--
-- This view is the factor, per record, for the windows that have pieces of more than one epoch (the only windows that can need one):
--   factor = (the length of the span not covered by a higher epoch's span) / (the length of the span)     in [0, 1]
-- The trim assumes the level was uniform over the piece (a piece is one integral, with no finer detail). It is a function of usage_records
-- alone, computed when it is read: never at insert, so the order in which two pieces arrive, a re-post and a re-rate all end in the same
-- value, and nothing is stored that could lag behind. The same-epoch overlap of one series (which must not happen) is not trimmed.
-- usage_records is the evidence and is never changed. Read the fenced rated rows through showback_rated (ddl/005c).
CREATE VIEW IF NOT EXISTS {{database}}.showback_fence
AS
WITH
    r.2 AS ep,
    r.3 AS rs,
    r.4 AS re,
    arrayFilter(x -> x.2 > ep, spans) AS higher,
    arraySort(arrayDistinct(arrayConcat([rs, re], arrayMap(x -> greatest(least(x.3, re), rs), higher), arrayMap(x -> least(greatest(x.4, rs), re), higher)))) AS pts,
    arraySum(arrayMap(i -> if(arrayExists(h -> h.3 <= pts[i] AND h.4 >= pts[i + 1], higher), pts[i + 1] - pts[i], 0), range(1, length(pts)))) AS covered
SELECT tenant, source, window_start, r.1 AS record_id, ep AS epoch, if(covered >= re - rs, toFloat64(0), toFloat64(re - rs - covered) / toFloat64(re - rs)) AS factor
FROM
(
    SELECT tenant, source, window_start, groupArray((record_id, epoch, s_ms, e_ms)) AS spans
    FROM
    (
        SELECT tenant, source, window_start, record_id, assumeNotNull(piece_epoch) AS epoch,
               if(toUnixTimestamp64Milli(piece_start) > 0, toUnixTimestamp64Milli(piece_start), toUnixTimestamp64Milli(window_start)) AS s_ms,
               if(toUnixTimestamp64Milli(piece_end) > 0, toUnixTimestamp64Milli(piece_end), toUnixTimestamp64Milli(window_end)) AS e_ms
        FROM {{database}}.usage_records FINAL
        WHERE piece_epoch IS NOT NULL
    )
    GROUP BY tenant, source, window_start
    HAVING uniqExact(epoch) > 1
)
ARRAY JOIN spans AS r
