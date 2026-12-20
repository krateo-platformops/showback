package store

import (
	"context"
	"fmt"
)

// Migration 023: the lease epoch of a piece.
//
// usage_records and showback_records gain piece_epoch Nullable(UInt32), appended last and in no key. NULL (what every row from before
// reads) means the writer sent no epoch: such a row is rated as it always was. The rating view copies the column (its query is
// replaced in place by refreshStaleRatingView, which runs after this). Re-running is a no-op.
func (s *Store) migratePieceEpoch(ctx context.Context) error {
	for _, t := range rawTables {
		ex, err := s.tableExists(ctx, t)
		if err != nil {
			return fmt.Errorf("023: %w", err)
		}
		if !ex {
			continue // a new estate: the DDL pass creates it with the column
		}
		if err := s.conn.Exec(ctx, fmt.Sprintf("ALTER TABLE %s.%s ADD COLUMN IF NOT EXISTS piece_epoch Nullable(UInt32)", s.db, t)); err != nil {
			return fmt.Errorf("023: %s.piece_epoch: %w", t, err)
		}
	}
	return nil
}
