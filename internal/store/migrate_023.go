package store

import (
	"context"
	"fmt"
)

// Migration 023: the lease epoch of a piece.
//
// usage_records and showback_records gain piece_epoch Nullable(UInt32), piece_lease String and piece_lease_at UInt32, appended last and in
// no key. NULL / ” / 0 (what every row from before reads) means the writer sent no epoch: such a row is rated as it always was. An epoch
// is comparable only within one Lease, and a Lease deleted and recreated restarts at 0, so a piece names its Lease and the Lease's creation
// time. The rating view copies the columns (its query is replaced in place by refreshStaleRatingView, which runs after this). Re-running is
// a no-op.
func (s *Store) migratePieceEpoch(ctx context.Context) error {
	for _, t := range rawTables {
		ex, err := s.tableExists(ctx, t)
		if err != nil {
			return fmt.Errorf("023: %w", err)
		}
		if !ex {
			continue // a new estate: the DDL pass creates it with the columns
		}
		for _, c := range []string{"piece_epoch Nullable(UInt32)", "piece_lease String DEFAULT ''", "piece_lease_at UInt32 DEFAULT 0"} {
			if err := s.conn.Exec(ctx, fmt.Sprintf("ALTER TABLE %s.%s ADD COLUMN IF NOT EXISTS %s", s.db, t, c)); err != nil {
				return fmt.Errorf("023: %s.%s: %w", t, c, err)
			}
		}
	}
	return nil
}

// backfillFenceCandidates puts the (source, Lease, window) keys of every usage row that carries a tenure into fence_candidates, with the lowest and
// highest order they have. fence_candidates is an AggregatingMergeTree of min/max, so this is idempotent and safe beside the insert-time feed. Without
// it, a usage_records restored from a backup would leave the fence silently off for the restored windows (showback_fence reads usage_records only for
// the keys fence_candidates lists). It reads three columns of the epoch rows, once per start.
func (s *Store) backfillFenceCandidates(ctx context.Context) error {
	err := s.conn.Exec(ctx, fmt.Sprintf(`
		INSERT INTO %[1]s.fence_candidates (source, piece_lease, window_start, lo, hi)
		SELECT source, piece_lease, window_start,
		       min(toUInt64(piece_lease_at) * 4294967296 + assumeNotNull(piece_epoch)),
		       max(toUInt64(piece_lease_at) * 4294967296 + assumeNotNull(piece_epoch))
		  FROM %[1]s.usage_records
		 WHERE piece_epoch IS NOT NULL AND piece_lease != ''
		 GROUP BY source, piece_lease, window_start`, s.db))
	if err != nil {
		return fmt.Errorf("023: backfilling fence_candidates: %w", err)
	}
	return nil
}
