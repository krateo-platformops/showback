package store

import (
	"context"
	"fmt"
	"strings"
)

// Migration 024: the price dictionary is retired.
//
// Up to release 0.14 the rating view looked prices up in a ClickHouse dictionary (price_dict) that read price_periods through its own
// connection, so its stored definition carried showback's ClickHouse user and password: in the server's metadata on disk and in every
// BACKUP of the database. The rating view now reads price_periods itself (ddl/006), and nothing else uses the dictionary.
//
// Order matters, and each step is safe to repeat after a stop between them:
//
//  1. refreshStaleRatingView swaps the view's query in place (ALTER TABLE ... MODIFY QUERY, atomic, the view is never dropped), so no
//     insert is ever without a rating view;
//  2. only then is the dictionary dropped. A start that stopped between the two finds the view current and drops the dictionary; a start
//     after the drop finds nothing to do.
//
// The drop is refused while the view still names the dictionary: dropping it would make every later usage insert fail. Two releases must
// never run side by side on one database (the chart's strategy is Recreate). The previous release, started on a migrated database, does
// not recreate anything: its own swap of the view's query is refused by ClickHouse (the dictionary it names does not exist), so its start
// fails and the database stays as this release left it.
//
// A dropped dictionary's definition files are removed at once (measured: not kept in metadata_dropped like a dropped table's, which waits
// database_atomic_delay_before_drop_table_sec, 8 minutes by default); SYNC makes the removal explicit and is harmless.
func (s *Store) dropPriceDictionary(ctx context.Context) error {
	q, ok, err := s.createQuery(ctx, "mv_usage_to_showback")
	if err != nil {
		return fmt.Errorf("024: reading the rating view: %w", err)
	}
	if ok && strings.Contains(q, "price_dict") {
		return fmt.Errorf("024: the rating view still reads price_dict: not dropping it")
	}
	if err := s.conn.Exec(ctx, fmt.Sprintf("DROP DICTIONARY IF EXISTS %s.price_dict SYNC", s.db)); err != nil {
		return fmt.Errorf("024: dropping the price dictionary: %w", err)
	}
	return nil
}
