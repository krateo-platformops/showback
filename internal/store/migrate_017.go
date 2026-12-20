package store

import (
	"context"
	"fmt"
	"strings"
)

// Migration 017: composition-level showback.
//
//   - usage_records and showback_records gain composition_id, blueprint_version and class (ALTER TABLE ... ADD COLUMN IF NOT EXISTS,
//     appended last; none is in a sorting key, so no rebuild). Rows from before read ''.
//   - price_list gains class IN its sorting key, so it is rebuilt exactly as migration 014 rebuilds a table: a staging table from the
//     very DDL file that creates it, the rows copied (class '' for every existing row, so every existing price keeps its meaning),
//     the logical row counts compared, EXCHANGE TABLES, and the old table dropped only after a second count check. The objects that
//     read price_list (the rating view, the price dictionary, price_periods) are dropped first; the regular DDL pass recreates them.
//   - the rating view embeds the class-aware lookup: a view still on the older definition has its query replaced in place (see refreshStaleRatingView), and
//     its target table, so every rated row, is kept. Rows rated before keep their rating until POST /v1/admin/rerate.
//
// Re-running is a no-op: a price_list with a class column is not touched, and a new estate has none of the old objects. It is not
// rollback-safe for the price list: until the new version is verified, an operator who needs the old price_list back has it
// under the staging name only while the migration is interrupted (it is dropped after the second count check).

const classStageSuffix = "__class_mig"

// compositionColumns are the columns migration 017 adds to the usage tables, with the type each is created with.
var compositionColumns = []struct{ name, typ string }{
	{"composition_id", "String DEFAULT ''"},
	{"blueprint_version", "LowCardinality(String) DEFAULT ''"},
	{"class", "LowCardinality(String) DEFAULT ''"},
}

func (s *Store) migrateComposition(ctx context.Context) error {
	if err := s.addCompositionColumns(ctx); err != nil {
		return err
	}
	return s.rebuildPriceListWithClass(ctx)
}

func (s *Store) addCompositionColumns(ctx context.Context) error {
	for _, t := range rawTables {
		ex, err := s.tableExists(ctx, t)
		if err != nil {
			return fmt.Errorf("017: %w", err)
		}
		if !ex {
			continue // a new estate: the DDL pass creates it with the columns
		}
		for _, c := range compositionColumns {
			has, err := s.hasColumn(ctx, t, c.name)
			if err != nil {
				return fmt.Errorf("017: %w", err)
			}
			if has {
				continue
			}
			if err := s.conn.Exec(ctx, fmt.Sprintf("ALTER TABLE %s.%s ADD COLUMN IF NOT EXISTS %s %s", s.db, t, c.name, c.typ)); err != nil {
				return fmt.Errorf("017: %s.%s: %w", t, c.name, err)
			}
			s.log.Info("migration 017: column added", "table", t, "column", c.name)
		}
	}
	return nil
}

func (s *Store) rebuildPriceListWithClass(ctx context.Context) error {
	const table, file = "price_list", "002_price_list.sql"
	stage := table + classStageSuffix
	ex, err := s.tableExists(ctx, table)
	if err != nil {
		return fmt.Errorf("017: %w", err)
	}
	leftover, err := s.tableExists(ctx, stage)
	if err != nil {
		return fmt.Errorf("017: %w", err)
	}
	legacy := false
	if ex {
		has, err := s.hasColumn(ctx, table, "class")
		if err != nil {
			return fmt.Errorf("017: %w", err)
		}
		legacy = !has
	}
	if legacy {
		for _, d := range []string{"VIEW mv_usage_to_showback", "DICTIONARY price_dict", "VIEW price_periods"} {
			if err := s.conn.Exec(ctx, "DROP "+strings.Replace(d, " ", " IF EXISTS "+s.db+".", 1)); err != nil {
				return fmt.Errorf("017: dropping %s: %w", d, err)
			}
		}
		if err := s.rebuild(ctx, table, file, stage, true); err != nil {
			return fmt.Errorf("017: %s: %w", table, err)
		}
		leftover = true
	}
	if !leftover || !ex {
		return nil
	}
	// The old table sits under the staging name now (or a previous run stopped between the swap and the drop): drop it only if
	// the new table holds at least its rows.
	if has, err := s.hasColumn(ctx, stage, "class"); err != nil {
		return fmt.Errorf("017: %w", err)
	} else if has {
		return nil // not an old price_list: not ours to drop
	}
	oldN, err := s.rowCount(ctx, stage, true)
	if err != nil {
		return fmt.Errorf("017: %w", err)
	}
	newN, err := s.rowCount(ctx, table, true)
	if err != nil {
		return fmt.Errorf("017: %w", err)
	}
	if newN < oldN {
		return fmt.Errorf("017: %s holds %d rows but the old table %s holds %d: the old table is kept", table, newN, stage, oldN)
	}
	if err := s.conn.Exec(ctx, fmt.Sprintf("DROP TABLE %s.%s", s.db, stage)); err != nil {
		return fmt.Errorf("017: dropping the old price list: %w", err)
	}
	s.log.Info("migration 017: price list rebuilt with class in its sorting key", "rows", newN)
	return nil
}
