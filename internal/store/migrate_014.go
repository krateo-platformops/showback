package store

import (
	"context"
	"fmt"
	"io/fs"
	"strings"

	"github.com/krateo-platformops/showback/ddl"
)

// Migration 014: the billing field `service` becomes `blueprint`.
//
// ClickHouse cannot rename a column that is in the sorting key, so every table that has it is
// rebuilt: a staging table is created from the very DDL file that creates the table on a new
// estate (so engine, partitioning, TTL and codecs cannot drift), the rows are copied, the row
// counts are compared, the two tables are swapped with EXCHANGE TABLES, and the old table is
// dropped only after a second count check.
//
// The views, the rating materialized view and the price dictionary reference the column; they
// are dropped first and recreated by the regular DDL pass that follows. Re-running is a no-op:
// a table without a `service` column is not touched, and a new or empty estate has none.
// record_id is not recomputed: it is copied as it is, so it stays stable and re-delivery of a
// record keeps deduplicating.

const stageSuffix = "__blueprint_mig"

// migrated lists the tables the migration rebuilds with the DDL file that creates each.
// replacing marks ReplacingMergeTree tables, whose logical row count needs FINAL.
var migrated = []struct {
	table, file string
	replacing   bool
}{
	{"usage_records", "001_usage_records.sql", true},
	{"price_list", "002_price_list.sql", true},
	{"showback_records", "005_showback_records.sql", true},
	{"showback_daily", "008_showback_daily.sql", false},
	{"showback_daily_by_tag", "010_showback_daily_by_tag.sql", false},
}

// dependents are dropped before the rebuild (the DDL pass recreates them), most dependent first.
var dependents = []string{
	"VIEW mv_usage_to_showback", "VIEW mv_showback_daily", "VIEW mv_showback_daily_by_tag",
	"VIEW showback_monthly_by_tag", "VIEW showback_monthly", "VIEW showback_unrated",
	"DICTIONARY price_dict", "VIEW price_periods",
}

func (s *Store) scalarUint(ctx context.Context, q string, args ...any) (uint64, error) {
	var n uint64
	if err := s.conn.QueryRow(ctx, q, args...).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// hasColumn reports whether db.table exists with that column.
func (s *Store) hasColumn(ctx context.Context, table, column string) (bool, error) {
	n, err := s.scalarUint(ctx, "SELECT count() FROM system.columns WHERE database = ? AND table = ? AND name = ?", s.db, table, column)
	return n > 0, err
}

func (s *Store) tableExists(ctx context.Context, table string) (bool, error) {
	n, err := s.scalarUint(ctx, "SELECT count() FROM system.tables WHERE database = ? AND name = ?", s.db, table)
	return n > 0, err
}

// rowCount is the number of logical rows: FINAL, so a background merge of a
// ReplacingMergeTree between two counts cannot make them differ.
func (s *Store) rowCount(ctx context.Context, table string, replacing bool) (uint64, error) {
	final := ""
	if replacing {
		final = " FINAL"
	}
	return s.scalarUint(ctx, fmt.Sprintf("SELECT count() FROM %s.%s%s", s.db, table, final))
}

// columns returns the column names of db.table in order.
func (s *Store) columns(ctx context.Context, table string) ([]string, error) {
	rows, err := s.conn.Query(ctx, "SELECT name FROM system.columns WHERE database = ? AND table = ? ORDER BY position", s.db, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// stageDDL is the table's own DDL with the staging name.
func (s *Store) stageDDL(file, table, stage string) (string, error) {
	raw, err := fs.ReadFile(ddl.FS, file)
	if err != nil {
		return "", err
	}
	sql := strings.ReplaceAll(string(raw), "{{database}}", s.db)
	from := "CREATE TABLE IF NOT EXISTS " + s.db + "." + table + "\n"
	if !strings.Contains(sql, from) {
		return "", fmt.Errorf("ddl/%s does not create %s: cannot derive the staging table", file, table)
	}
	return strings.Replace(sql, from, "CREATE TABLE "+s.db+"."+stage+"\n", 1), nil
}

// migrateServiceToBlueprint is migration 014 (see the file comment).
func (s *Store) migrateServiceToBlueprint(ctx context.Context) error {
	type job struct {
		table, file string
		replacing   bool
		legacy      bool // the table still has its `service` column
		leftover    bool // a staging table exists
	}
	var jobs []job
	anyLegacy := false
	for _, m := range migrated {
		ex, err := s.tableExists(ctx, m.table)
		if err != nil {
			return fmt.Errorf("014: %w", err)
		}
		j := job{table: m.table, file: m.file, replacing: m.replacing}
		if ex {
			if j.legacy, err = s.hasColumn(ctx, m.table, "service"); err != nil {
				return fmt.Errorf("014: %w", err)
			}
		}
		if j.leftover, err = s.tableExists(ctx, m.table+stageSuffix); err != nil {
			return fmt.Errorf("014: %w", err)
		}
		anyLegacy = anyLegacy || j.legacy
		jobs = append(jobs, j)
	}

	if anyLegacy {
		for _, d := range dependents {
			if err := s.conn.Exec(ctx, "DROP "+strings.Replace(d, " ", " IF EXISTS "+s.db+".", 1)); err != nil {
				return fmt.Errorf("014: dropping %s: %w", d, err)
			}
		}
	}

	for _, j := range jobs {
		stage := j.table + stageSuffix
		switch {
		case j.legacy:
			if err := s.rebuild(ctx, j.table, j.file, stage, j.replacing); err != nil {
				return fmt.Errorf("014: %s: %w", j.table, err)
			}
			fallthrough
		case j.leftover || j.legacy:
			// The old table now sits under the staging name (or a previous run stopped between
			// the swap and the drop): drop it only if the new table holds at least its rows.
			ex, err := s.tableExists(ctx, stage)
			if err != nil || !ex {
				if err != nil {
					return fmt.Errorf("014: %s: %w", j.table, err)
				}
				continue
			}
			if has, err := s.hasColumn(ctx, stage, "service"); err != nil {
				return fmt.Errorf("014: %s: %w", j.table, err)
			} else if !has {
				continue // not a legacy table: not ours to drop
			}
			oldN, err := s.rowCount(ctx, stage, j.replacing)
			if err != nil {
				return fmt.Errorf("014: %s: %w", j.table, err)
			}
			newN, err := s.rowCount(ctx, j.table, j.replacing)
			if err != nil {
				return fmt.Errorf("014: %s: %w", j.table, err)
			}
			if newN < oldN {
				return fmt.Errorf("014: %s holds %d rows but the old table %s holds %d: the old table is kept", j.table, newN, stage, oldN)
			}
			if err := s.conn.Exec(ctx, fmt.Sprintf("DROP TABLE %s.%s", s.db, stage)); err != nil {
				return fmt.Errorf("014: %s: dropping old table: %w", j.table, err)
			}
			s.log.Info("migration 014: service renamed blueprint", "table", j.table, "rows", newN)
		}
	}
	return nil
}

// rebuild copies a legacy table into a fresh one with the new column list and swaps them.
func (s *Store) rebuild(ctx context.Context, table, file, stage string, replacing bool) error {
	if err := s.conn.Exec(ctx, fmt.Sprintf("DROP TABLE IF EXISTS %s.%s", s.db, stage)); err != nil {
		return err // a partial copy of an interrupted run: this table is still legacy, so it is only that
	}
	create, err := s.stageDDL(file, table, stage)
	if err != nil {
		return err
	}
	if err := s.conn.Exec(ctx, create); err != nil {
		return err
	}
	old, err := s.columns(ctx, table)
	if err != nil {
		return err
	}
	neu := make([]string, len(old))
	for i, c := range old {
		neu[i] = c
		if c == "service" {
			neu[i] = "blueprint"
		}
	}
	insert := fmt.Sprintf("INSERT INTO %s.%s (%s) SELECT %s FROM %s.%s SETTINGS max_partitions_per_insert_block = 0",
		s.db, stage, strings.Join(neu, ", "), strings.Join(old, ", "), s.db, table)
	if err := s.conn.Exec(ctx, insert); err != nil {
		return fmt.Errorf("copying rows: %w", err)
	}
	want, err := s.rowCount(ctx, table, replacing)
	if err != nil {
		return err
	}
	got, err := s.rowCount(ctx, stage, replacing)
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("copy holds %d rows, the original %d: nothing was swapped (the copy %s is dropped on the next run)", got, want, stage)
	}
	if err := s.conn.Exec(ctx, fmt.Sprintf("EXCHANGE TABLES %s.%s AND %s.%s", s.db, table, s.db, stage)); err != nil {
		return fmt.Errorf("swapping tables: %w", err)
	}
	return nil
}
