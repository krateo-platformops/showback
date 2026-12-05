package store

import (
	"context"
	"fmt"
	"io/fs"
	"log/slog"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/krateo-platformops/showback/ddl"
)

var validIdent = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// Config holds the ClickHouse connection settings.
type Config struct {
	Addr     string
	Database string
	Username string
	Password string
}

// Store wraps the ClickHouse connection used by the engine.
type Store struct {
	conn driver.Conn
	db   string
	log  *slog.Logger
}

// Open connects to ClickHouse. The database is created by Migrate.
func Open(cfg Config, log *slog.Logger) (*Store, error) {
	if !validIdent.MatchString(cfg.Database) {
		return nil, fmt.Errorf("invalid database name %q", cfg.Database)
	}
	conn, err := clickhouse.Open(&clickhouse.Options{
		Addr: []string{cfg.Addr},
		Auth: clickhouse.Auth{
			Database: "default",
			Username: cfg.Username,
			Password: cfg.Password,
		},
		DialTimeout: 10 * time.Second,
	})
	if err != nil {
		return nil, fmt.Errorf("connecting to clickhouse: %w", err)
	}
	return &Store{conn: conn, db: cfg.Database, log: log}, nil
}

// Ping checks connectivity.
func (s *Store) Ping(ctx context.Context) error { return s.conn.Ping(ctx) }

// Close releases the connection.
func (s *Store) Close() error { return s.conn.Close() }

// Statements returns the embedded DDL rendered for the given database,
// in apply order.
func Statements(database string) ([]string, error) {
	entries, err := fs.ReadDir(ddl.FS, ".")
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".sql") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)

	out := make([]string, 0, len(names))
	for _, n := range names {
		raw, err := fs.ReadFile(ddl.FS, n)
		if err != nil {
			return nil, err
		}
		out = append(out, strings.ReplaceAll(string(raw), "{{database}}", database))
	}
	return out, nil
}

// Migrate creates the database and applies the embedded DDL (idempotent:
// every statement is CREATE ... IF NOT EXISTS).
func (s *Store) Migrate(ctx context.Context) error {
	if err := s.conn.Exec(ctx, fmt.Sprintf("CREATE DATABASE IF NOT EXISTS %s", s.db)); err != nil {
		return fmt.Errorf("creating database %s: %w", s.db, err)
	}
	// Rebuild a pre-rename estate first (a no-op on a new, empty or already migrated one), so
	// the idempotent DDL below creates the views on top of the new tables.
	if err := s.migrateServiceToBlueprint(ctx); err != nil {
		return err
	}
	stmts, err := Statements(s.db)
	if err != nil {
		return err
	}
	for _, stmt := range stmts {
		if err := s.conn.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("applying ddl: %w\n%s", err, stmt)
		}
	}
	s.log.Info("schema migrated", slog.String("database", s.db), slog.Int("statements", len(stmts)))
	return nil
}

// InsertUsage batch-inserts usage records; rating happens in ClickHouse via
// the materialized-view chain.
func (s *Store) InsertUsage(ctx context.Context, records []UsageRecord) error {
	batch, err := s.conn.PrepareBatch(ctx, fmt.Sprintf(
		"INSERT INTO %s.usage_records (record_id, org, tenant, blueprint, resource_id, metric, quantity, unit, window_start, window_end, tags, source)", s.db))
	if err != nil {
		return err
	}
	for _, r := range records {
		tags := r.Tags
		if tags == nil {
			tags = map[string]string{}
		}
		if err := batch.Append(
			r.RecordID, r.Org, r.Tenant, r.Blueprint, r.ResourceID, r.Metric,
			r.Quantity, r.Unit, r.WindowStart.UTC(), r.WindowEnd.UTC(), tags, r.Source,
		); err != nil {
			return err
		}
	}
	return batch.Send()
}

// maxValidTo mirrors the DateTime upper bound used as "open period" marker.
var maxValidTo = time.Date(2106, 2, 7, 6, 28, 15, 0, time.UTC)

// UpsertPrices inserts price periods. For each entry, any period of the same
// (blueprint, metric) still open at the new validFrom is closed at validFrom
// (history is never mutated, only superseded), then the new period is
// inserted and the range dictionary reloaded.
func (s *Store) UpsertPrices(ctx context.Context, entries []PriceEntry) error {
	for _, p := range entries {
		rows, err := s.conn.Query(ctx, fmt.Sprintf(
			`SELECT price_list_id, unit, toFloat64(unit_price), currency, valid_from
			   FROM %s.price_list FINAL
			  WHERE blueprint = ? AND metric = ? AND valid_from < ? AND valid_to > ?`, s.db),
			p.Blueprint, p.Metric, p.ValidFrom.UTC(), p.ValidFrom.UTC())
		if err != nil {
			return err
		}
		type open struct {
			id, unit, currency string
			price              float64
			from               time.Time
		}
		var toClose []open
		for rows.Next() {
			var o open
			if err := rows.Scan(&o.id, &o.unit, &o.price, &o.currency, &o.from); err != nil {
				rows.Close()
				return err
			}
			toClose = append(toClose, o)
		}
		rows.Close()

		batch, err := s.conn.PrepareBatch(ctx, fmt.Sprintf(
			"INSERT INTO %s.price_list (price_list_id, blueprint, metric, unit, unit_price, currency, valid_from, valid_to)", s.db))
		if err != nil {
			return err
		}
		for _, o := range toClose {
			// Re-insert the same (blueprint, metric, valid_from) key with a
			// closed valid_to; ReplacingMergeTree keeps the newest row.
			if err := batch.Append(o.id, p.Blueprint, p.Metric, o.unit, o.price, o.currency, o.from, p.ValidFrom.UTC()); err != nil {
				return err
			}
		}
		vt := maxValidTo
		if p.ValidTo != nil {
			vt = p.ValidTo.UTC()
		}
		if err := batch.Append(p.PriceListID, p.Blueprint, p.Metric, p.Unit, p.UnitPrice, p.Currency, p.ValidFrom.UTC(), vt); err != nil {
			return err
		}
		if err := batch.Send(); err != nil {
			return err
		}
	}
	return s.conn.Exec(ctx, fmt.Sprintf("SYSTEM RELOAD DICTIONARY %s.price_dict", s.db))
}

// ListPrices returns the (deduplicated) price periods.
func (s *Store) ListPrices(ctx context.Context) ([]PriceEntry, error) {
	rows, err := s.conn.Query(ctx, fmt.Sprintf(
		`SELECT price_list_id, blueprint, metric, unit, toFloat64(unit_price), currency, valid_from, valid_to
		   FROM %s.price_list FINAL
		  ORDER BY blueprint, metric, valid_from`, s.db))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []PriceEntry{}
	for rows.Next() {
		var p PriceEntry
		var vt time.Time
		if err := rows.Scan(&p.PriceListID, &p.Blueprint, &p.Metric, &p.Unit, &p.UnitPrice, &p.Currency, &p.ValidFrom, &vt); err != nil {
			return nil, err
		}
		if !vt.Equal(maxValidTo) {
			p.ValidTo = &vt
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// QueryParams filters a showback query.
type QueryParams struct {
	Org         string
	Tenant      string
	Blueprint   string
	Metric      string
	From        time.Time
	To          time.Time
	Granularity string // daily | monthly
	TagKey      string // if set (or "*"), query the per-tag rollups
	TagValue    string
}

// QueryShowback reads the rollups. With TagKey set it queries the per-tag
// tables ("" tag_key = untagged null bucket, "*" = all keys).
//
// Per-tag contract: every tag_key is a COMPLETE partitioning of total spend
// (a record with N tag keys appears once under each key). Rows returned for
// TagKey "*" therefore must never be summed across different tagKey values —
// that multiplies cost by the number of keys. Group by tagKey, or pin one.
func (s *Store) QueryShowback(ctx context.Context, q QueryParams) ([]ShowbackRow, error) {
	byTag := q.TagKey != ""
	table, period := "showback_daily", "day"
	if q.Granularity == "monthly" {
		table, period = "showback_monthly", "month"
	}
	if byTag {
		table += "_by_tag"
	}

	sel := fmt.Sprintf("SELECT %s AS period, org, tenant, blueprint, metric, currency", period)
	group := "period, org, tenant, blueprint, metric, currency"
	if byTag {
		sel += ", tag_key, tag_value"
		group += ", tag_key, tag_value"
	}
	sel += fmt.Sprintf(", sum(quantity) AS quantity, sum(cost) AS cost FROM %s.%s WHERE 1 = 1", s.db, table)

	var args []any
	where := func(cond string, v any) {
		sel += " AND " + cond
		args = append(args, v)
	}
	if q.Org != "" {
		where("org = ?", q.Org)
	}
	if q.Tenant != "" {
		where("tenant = ?", q.Tenant)
	}
	if q.Blueprint != "" {
		where("blueprint = ?", q.Blueprint)
	}
	if q.Metric != "" {
		where("metric = ?", q.Metric)
	}
	if !q.From.IsZero() {
		where(period+" >= ?", q.From.UTC())
	}
	if !q.To.IsZero() {
		where(period+" < ?", q.To.UTC())
	}
	if byTag && q.TagKey != "*" {
		key := q.TagKey
		if key == "untagged" {
			key = ""
		}
		where("tag_key = ?", key)
	}
	if byTag && q.TagValue != "" {
		where("tag_value = ?", q.TagValue)
	}
	sel += " GROUP BY " + group + " ORDER BY period, org, tenant, blueprint, metric"

	rows, err := s.conn.Query(ctx, sel, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []ShowbackRow{}
	for rows.Next() {
		var r ShowbackRow
		var d time.Time
		dest := []any{&d, &r.Org, &r.Tenant, &r.Blueprint, &r.Metric, &r.Currency}
		if byTag {
			r.TagKey, r.TagValue = new(string), new(string)
			dest = append(dest, r.TagKey, r.TagValue)
		}
		dest = append(dest, &r.Quantity, &r.Cost)
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		r.Period = d
		out = append(out, r)
	}
	return out, rows.Err()
}

// Rerate re-computes showback for a window (e.g. after a retroactive price
// correction). Deduplicated raw usage (FINAL) is re-fed through the rating
// MV: the re-rated rows carry a newer rated_at, so the ReplacingMergeTree
// keeps them and supersedes the old rating. No DELETE mutations are needed —
// the rollups are full recomputes over showback_records FINAL (ddl/009, 011),
// so they converge as soon as they are refreshed.
//
// OPTIMIZE ... FINAL then collapses superseded rows eagerly instead of
// waiting for background merges, so ad-hoc (non-FINAL) reads of the raw
// tables converge too. It is a heavyweight admin-path operation by design;
// the serving path (rollups) never depends on it for correctness.
func (s *Store) Rerate(ctx context.Context, from, to time.Time) error {
	stmt := fmt.Sprintf(`
		INSERT INTO %[1]s.usage_records
		SELECT record_id, org, tenant, blueprint, resource_id, metric, quantity, unit,
		       window_start, window_end, tags, source, now64(3) AS ingested_at
		  FROM %[1]s.usage_records FINAL
		 WHERE window_start >= ? AND window_start < ?`, s.db)
	if err := s.conn.Exec(ctx, stmt, from.UTC(), to.UTC()); err != nil {
		return fmt.Errorf("re-rating window: %w", err)
	}
	for _, tbl := range []string{"usage_records", "showback_records"} {
		if err := s.conn.Exec(ctx, fmt.Sprintf("OPTIMIZE TABLE %s.%s FINAL", s.db, tbl)); err != nil {
			return fmt.Errorf("collapsing superseded rows in %s: %w", tbl, err)
		}
	}
	return s.RefreshRollups(ctx)
}

// RefreshRollups forces an immediate out-of-schedule refresh of the daily
// rollup views and waits for completion, so callers observe consistent
// rollups when this returns.
func (s *Store) RefreshRollups(ctx context.Context) error {
	for _, v := range []string{"mv_showback_daily", "mv_showback_daily_by_tag"} {
		if err := s.conn.Exec(ctx, fmt.Sprintf("SYSTEM REFRESH VIEW %s.%s", s.db, v)); err != nil {
			return fmt.Errorf("refreshing %s: %w", v, err)
		}
		if err := s.conn.Exec(ctx, fmt.Sprintf("SYSTEM WAIT VIEW %s.%s", s.db, v)); err != nil {
			return fmt.Errorf("waiting for %s refresh: %w", v, err)
		}
	}
	return nil
}
