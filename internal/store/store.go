package store

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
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
	// TLS encrypts the connection. The zero value is off. See TLSConfig.
	TLS TLSConfig
	// RawMonths is how many months the raw tables (usage_records, showback_records) keep a row,
	// counted from its window start. 0 keeps them forever. The daily rollups are never expired.
	RawMonths int
	// ZeroPriceTenants are tenants whose usage is never priced, whatever its source: rated as
	// showback only (cost 0, quantity kept, listed). Names are plain identifiers (letters, digits,
	// '.', '_', '-'). Empty means none; the daemon defaults it to DefaultZeroPriceTenants.
	ZeroPriceTenants []string
	// DeriveGrace is how far past a window's end a feed's watermark must be before the window is derived (POST /v1/admin/remeter uses
	// it; the derivation loop is given its own). 0 means DefaultDeriveGrace.
	DeriveGrace time.Duration
	// SamplesDays is how many days the raw one-minute utilization samples (usage_samples_1m) are kept. 0 turns the samples off: POST
	// /v1/samples is refused and a one-minute bucket is never served. The hourly rollup is kept whatever this is.
	SamplesDays int
}

// DefaultDeriveGrace is the derivation grace when none is configured.
const DefaultDeriveGrace = 2 * time.Minute

// DefaultZeroPriceTenants is the zero-price list when none is configured: the tenant blueprint
// sandbox test runs are metered under.
var DefaultZeroPriceTenants = []string{"sandbox-test"}

// Store wraps the ClickHouse connection used by the engine.
type Store struct {
	conn driver.Conn
	db   string
	log  *slog.Logger
	// unitWarned remembers the (hour, metric) unit changes already logged.
	unitWarned sync.Map
	// rawMonths is Config.RawMonths.
	rawMonths int
	// zeroTenants is Config.ZeroPriceTenants.
	zeroTenants []string
	// deriveGrace is Config.DeriveGrace.
	deriveGrace time.Duration
	// samplesDays is Config.SamplesDays.
	samplesDays int
	// swapHooks run immediately before and after the statement that replaces the rating view's query (tests interleave writers with it).
	swapHooks struct{ before, after func() }
}

// Open connects to ClickHouse. The database is created by Migrate.
func Open(cfg Config, log *slog.Logger) (*Store, error) {
	if !validIdent.MatchString(cfg.Database) {
		return nil, fmt.Errorf("invalid database name %q", cfg.Database)
	}
	if cfg.RawMonths < 0 {
		return nil, fmt.Errorf("invalid raw retention %d months: must be 0 (forever) or more", cfg.RawMonths)
	}
	if cfg.SamplesDays < 0 {
		return nil, fmt.Errorf("invalid samples retention %d days: must be 0 (off) or more", cfg.SamplesDays)
	}
	if _, err := zeroTenantsLiteral(cfg.ZeroPriceTenants); err != nil {
		return nil, err
	}
	grace := cfg.DeriveGrace
	if grace <= 0 {
		grace = DefaultDeriveGrace
	}
	tlsDial, err := cfg.TLS.dialer(10 * time.Second)
	if err != nil {
		return nil, err
	}
	opts := &clickhouse.Options{
		Addr: []string{cfg.Addr},
		Auth: clickhouse.Auth{
			Database: "default",
			Username: cfg.Username,
			Password: cfg.Password,
		},
		DialTimeout: 10 * time.Second,
	}
	if tlsDial != nil {
		opts.DialContext = tlsDial
	}
	conn, err := clickhouse.Open(opts)
	if err != nil {
		return nil, fmt.Errorf("connecting to clickhouse: %w", err)
	}
	return &Store{conn: conn, db: cfg.Database, log: log, rawMonths: cfg.RawMonths, zeroTenants: cfg.ZeroPriceTenants, deriveGrace: grace, samplesDays: cfg.SamplesDays}, nil
}

// Ping checks connectivity.
func (s *Store) Ping(ctx context.Context) error { return s.conn.Ping(ctx) }

// Close releases the connection.
func (s *Store) Close() error { return s.conn.Close() }

// Statements returns the embedded DDL rendered for the given database,
// in apply order.
func Statements(database string) ([]string, error) { return statementsFor(database, 0, nil) }

// RawMonths is the configured raw retention in months (0 = forever).
func (s *Store) RawMonths() int { return s.rawMonths }

// chQuote escapes s for a ClickHouse single-quoted string literal.
func chQuote(s string) string {
	return strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(s)
}

// statementsFor is Statements for a raw retention of rawMonths (the rollup views embed it) and
// a zero-price tenant list (the rating view embeds it). No statement carries a credential: nothing in the database
// connects anywhere, so the connection settings never reach the DDL.
func statementsFor(database string, rawMonths int, zeroTenants []string) ([]string, error) {
	zero, err := zeroTenantsLiteral(zeroTenants)
	if err != nil {
		return nil, err
	}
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
		sql := strings.ReplaceAll(string(raw), "{{database}}", database)
		sql = strings.ReplaceAll(sql, "{{raw_months}}", strconv.Itoa(rawMonths))
		out = append(out, strings.ReplaceAll(sql, "{{zero_price_tenants}}", zero))
	}
	return out, nil
}

// Migrate creates the database and applies the embedded DDL (idempotent: every statement is
// CREATE ... IF NOT EXISTS), after bringing an older estate forward and retiring the price dictionary
// of the releases up to 0.14.0 (see migrate_024.go).
func (s *Store) Migrate(ctx context.Context) error {
	if err := s.conn.Exec(ctx, fmt.Sprintf("CREATE DATABASE IF NOT EXISTS %s", s.db)); err != nil {
		return fmt.Errorf("creating database %s: %w", s.db, err)
	}
	// Rebuild a pre-rename estate first (a no-op on a new, empty or already migrated one), so
	// the idempotent DDL below creates the views on top of the new tables.
	if err := s.migrateServiceToBlueprint(ctx); err != nil {
		return err
	}
	// Composition-level showback (017): the new columns, and a price list keyed by class. Before the rating view check below, which
	// recreates a view that predates the class-aware lookup.
	if err := s.migrateComposition(ctx); err != nil {
		return err
	}
	// The tags of a ledger revision (025).
	if err := s.addRevisionTags(ctx); err != nil {
		return err
	}
	// Pieces of an observed window (019): usage_observed.piece_start, and the unattributed view that sums them.
	if err := s.migratePieces(ctx); err != nil {
		return err
	}
	// The lease epoch of a piece (023): usage_records.piece_epoch and showback_records.piece_epoch, before the rating view copies it.
	if err := s.migratePieceEpoch(ctx); err != nil {
		return err
	}
	// A rollup view still on an older definition (or another retention) is dropped here; the DDL
	// pass recreates it. Its target table, and so every rolled-up day, is kept.
	if err := s.dropStaleRollupViews(ctx); err != nil {
		return err
	}
	// The unit and the hours of the daily figures (026): only now, with no refresh of an older view running.
	if err := s.migrateUsageUnits(ctx); err != nil {
		return err
	}
	// The rating view embeds the zero-price list and the columns it copies: one on another definition has its query replaced in place.
	if err := s.refreshStaleRatingView(ctx); err != nil {
		return err
	}
	// Only now, with the view no longer reading it, is the price dictionary of an older release dropped, and with it the password its
	// source carried in its stored definition.
	if err := s.dropPriceDictionary(ctx); err != nil {
		return err
	}
	stmts, err := statementsFor(s.db, s.rawMonths, s.zeroTenants)
	if err != nil {
		return err
	}
	for _, stmt := range stmts {
		if err := s.conn.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("applying ddl: %w\n%s", err, stmt)
		}
	}
	// The fence reads usage_records only for the windows fence_candidates names; rows that never passed through its insert-time feed (restored by
	// ATTACH or from a backup, a partition copied in, rows written before the view existed) are put there now. Re-running changes nothing.
	if err := s.backfillFenceCandidates(ctx); err != nil {
		return err
	}
	if err := s.applyRawTTL(ctx); err != nil {
		return err
	}
	if err := s.applySamplesTTL(ctx); err != nil {
		return err
	}
	s.log.Info("schema migrated", slog.String("database", s.db), slog.Int("statements", len(stmts)), slog.Int("rawMonths", s.rawMonths))
	return nil
}

// InsertUsage batch-inserts usage records; rating happens in ClickHouse via
// the materialized-view chain.
func (s *Store) InsertUsage(ctx context.Context, records []UsageRecord) error {
	batch, err := s.conn.PrepareBatch(ctx, fmt.Sprintf(
		"INSERT INTO %s.usage_records (record_id, org, tenant, blueprint, resource_id, metric, quantity, unit, window_start, window_end, tags, source, composition_id, blueprint_version, class, piece_start, piece_end, piece_epoch, piece_lease, piece_lease_at)", s.db))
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
			r.CompositionID, r.BlueprintVersion, r.Class, pieceBound(r.PieceStart), pieceBound(r.PieceEnd), r.PieceEpoch, r.PieceLease, r.PieceLeaseAt,
		); err != nil {
			return err
		}
	}
	return batch.Send()
}

// pieceBound is the stored form of a piece bound: the epoch when the record names none ("starts with" or "ends with" its window).
func pieceBound(t *time.Time) time.Time {
	if t == nil {
		return time.Unix(0, 0).UTC()
	}
	return t.UTC()
}

// maxValidTo mirrors the DateTime upper bound used as "open period" marker.
var maxValidTo = time.Date(2106, 2, 7, 6, 28, 15, 0, time.UTC)

// UpsertPrices inserts price periods. For each entry, any period of the same
// (blueprint, metric, class) still open at the new validFrom is closed at validFrom
// (history is never mutated, only superseded), then the new period is
// inserted. The rating view reads the periods at every insert, so the price applies to the next usage row at once.
func (s *Store) UpsertPrices(ctx context.Context, entries []PriceEntry) error {
	for _, p := range entries {
		rows, err := s.conn.Query(ctx, fmt.Sprintf(
			`SELECT price_list_id, unit, toFloat64(unit_price), currency, valid_from
			   FROM %s.price_list FINAL
			  WHERE blueprint = ? AND metric = ? AND class = ? AND valid_from < ? AND valid_to > ?`, s.db),
			p.Blueprint, p.Metric, p.Class, p.ValidFrom.UTC(), p.ValidFrom.UTC())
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
			"INSERT INTO %s.price_list (price_list_id, blueprint, metric, class, unit, unit_price, currency, valid_from, valid_to)", s.db))
		if err != nil {
			return err
		}
		for _, o := range toClose {
			// Re-insert the same (blueprint, metric, valid_from) key with a
			// closed valid_to; ReplacingMergeTree keeps the newest row.
			if err := batch.Append(o.id, p.Blueprint, p.Metric, p.Class, o.unit, o.price, o.currency, o.from, p.ValidFrom.UTC()); err != nil {
				return err
			}
		}
		vt := maxValidTo
		if p.ValidTo != nil {
			vt = p.ValidTo.UTC()
		}
		if err := batch.Append(p.PriceListID, p.Blueprint, p.Metric, p.Class, p.Unit, p.UnitPrice, p.Currency, p.ValidFrom.UTC(), vt); err != nil {
			return err
		}
		if err := batch.Send(); err != nil {
			return err
		}
	}
	return nil
}

// ListPrices returns the (deduplicated) price periods.
func (s *Store) ListPrices(ctx context.Context) ([]PriceEntry, error) {
	rows, err := s.conn.Query(ctx, fmt.Sprintf(
		`SELECT price_list_id, blueprint, metric, class, unit, toFloat64(unit_price), currency, valid_from, valid_to
		   FROM %s.price_list FINAL
		  ORDER BY blueprint, metric, class, valid_from`, s.db))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []PriceEntry{}
	for rows.Next() {
		var p PriceEntry
		var vt time.Time
		if err := rows.Scan(&p.PriceListID, &p.Blueprint, &p.Metric, &p.Class, &p.Unit, &p.UnitPrice, &p.Currency, &p.ValidFrom, &vt); err != nil {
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
	// TagFilters (AND) and TagKeys (group by) select the query over several tags (QueryShowbackTags); they are not read by QueryShowback.
	TagFilters []TagFilter
	TagKeys    []string
}

// usageColumns are the units and the hours of a group of rollup rows. One row without hours leaves the group without: a partial sum would look
// like the whole.
const usageColumns = "groupUniqArrayArray(units) AS units, if(countIf(isNull(level_hours)) > 0, NULL, sum(level_hours)) AS level_hours"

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
	sel += fmt.Sprintf(", sum(quantity) AS quantity, sum(cost) AS cost, %s FROM %s.%s WHERE 1 = 1", usageColumns, s.db, table)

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

	// One key, no value: the rows are that key's values plus its remainder, so that the sum over the values and the remainder is the total.
	if byTag && q.TagKey != "*" && q.TagKey != "untagged" && q.TagValue == "" {
		return s.queryKeyWithRemainder(ctx, q, sel, args)
	}
	return s.runShowback(ctx, sel, args, byTag)
}

// runShowback runs a showback SELECT (period, org, tenant, blueprint, metric, currency[, tag_key, tag_value], quantity, cost, units, level_hours).
func (s *Store) runShowback(ctx context.Context, sel string, args []any, byTag bool) ([]ShowbackRow, error) {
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
		dest = append(dest, &r.Quantity, &r.Cost, &r.Units, &r.LevelHours)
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
		       (record_id, org, tenant, blueprint, resource_id, metric, quantity, unit, window_start, window_end, tags, source, ingested_at,
		        composition_id, blueprint_version, class, piece_start, piece_end, piece_epoch, piece_lease, piece_lease_at)
		SELECT record_id, org, tenant, blueprint, resource_id, metric, quantity, unit,
		       window_start, window_end, tags, source, now64(3) AS ingested_at,
		       composition_id, blueprint_version, class, piece_start, piece_end, piece_epoch, piece_lease, piece_lease_at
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
	for _, v := range []string{"mv_showback_daily", "mv_showback_daily_by_tag", "mv_showback_daily_by_tags"} {
		if err := s.conn.Exec(ctx, fmt.Sprintf("SYSTEM REFRESH VIEW %s.%s", s.db, v)); err != nil {
			return fmt.Errorf("refreshing %s: %w", v, err)
		}
		if err := s.conn.Exec(ctx, fmt.Sprintf("SYSTEM WAIT VIEW %s.%s", s.db, v)); err != nil {
			return fmt.Errorf("waiting for %s refresh: %w", v, err)
		}
	}
	return nil
}

// SumParams selects raw usage to add up. Source "" matches every source.
type SumParams struct {
	Tenant, Metric, Source string
	From, To               time.Time
}

// SumResult is the exact total of the deduplicated usage records of a range.
type SumResult struct {
	Tenant   string    `json:"tenant"`
	Metric   string    `json:"metric"`
	Source   string    `json:"source"`
	From     time.Time `json:"from"`
	To       time.Time `json:"to"`
	Quantity float64   `json:"quantity"`
	Unit     string    `json:"unit"`
	Records  uint64    `json:"records"`
}

// ErrMixedUnits means the records of the range do not share one unit, so no single total exists.
var ErrMixedUnits = errors.New("the records in the range have different units")

const sumTime = "2006-01-02 15:04:05.000"

// UsageSum adds up quantity over usage_records, independent of pricing: records without a price
// (and showback-only ones) count like any other. The table is read with FINAL, so a record
// delivered again (same record_id) counts once, its newest version. The range filters on the
// record's window start, [From, To). Every value is a bound argument.
func (s *Store) UsageSum(ctx context.Context, p SumParams) (SumResult, error) {
	q := fmt.Sprintf(`SELECT toFloat64(sum(quantity)), count(), uniqExact(unit), anyLast(unit)
	  FROM %s.usage_records FINAL
	 WHERE tenant = ? AND metric = ?
	   AND window_start >= toDateTime64(?, 3, 'UTC') AND window_start < toDateTime64(?, 3, 'UTC')`, s.db)
	args := []any{p.Tenant, p.Metric, p.From.UTC().Format(sumTime), p.To.UTC().Format(sumTime)}
	if p.Source != "" {
		q += " AND source = ?"
		args = append(args, p.Source)
	}
	res := SumResult{Tenant: p.Tenant, Metric: p.Metric, Source: p.Source, From: p.From.UTC(), To: p.To.UTC()}
	var units uint64
	if err := s.conn.QueryRow(ctx, q, args...).Scan(&res.Quantity, &res.Records, &units, &res.Unit); err != nil {
		return SumResult{}, err
	}
	if units > 1 {
		return SumResult{}, ErrMixedUnits
	}
	return res, nil
}

// ObservedSumParams selects observed rows to add up. Feed "" matches every feed.
type ObservedSumParams struct {
	Tenant, Metric, Feed string
	From, To             time.Time
}

// ObservedSumResult is the exact total of the observed rows of a range (what a feed saw, before classification).
type ObservedSumResult struct {
	Tenant   string    `json:"tenant"`
	Metric   string    `json:"metric"`
	Feed     string    `json:"feed"`
	From     time.Time `json:"from"`
	To       time.Time `json:"to"`
	Quantity float64   `json:"quantity"`
	Unit     string    `json:"unit"`
	Rows     uint64    `json:"rows"`
}

// ObservedSum adds up usage_observed for one tenant and metric over the rows whose window starts in [From, To). It reads with FINAL,
// so a row delivered again (same feed, tenant, metric, window and piece) counts once as its newest version, and the pieces of one window
// (a rollout handing the sampling over) are summed. Every value is a bound argument. A range with no row sums to 0 with 0 rows.
func (s *Store) ObservedSum(ctx context.Context, p ObservedSumParams) (ObservedSumResult, error) {
	q := fmt.Sprintf(`SELECT toFloat64(sum(quantity)), count(), uniqExact(unit), anyLast(unit)
	  FROM %s.usage_observed FINAL
	 WHERE tenant = ? AND metric = ?
	   AND window_start >= toDateTime64(?, 3, 'UTC') AND window_start < toDateTime64(?, 3, 'UTC')`, s.db)
	args := []any{p.Tenant, p.Metric, p.From.UTC().Format(sumTime), p.To.UTC().Format(sumTime)}
	if p.Feed != "" {
		q += " AND feed = ?"
		args = append(args, p.Feed)
	}
	res := ObservedSumResult{Tenant: p.Tenant, Metric: p.Metric, Feed: p.Feed, From: p.From.UTC(), To: p.To.UTC()}
	var units uint64
	if err := s.conn.QueryRow(ctx, q, args...).Scan(&res.Quantity, &res.Rows, &units, &res.Unit); err != nil {
		return ObservedSumResult{}, err
	}
	if units > 1 {
		return ObservedSumResult{}, ErrMixedUnits
	}
	return res, nil
}

// ClosePriceList closes, at the given instant, every period of the price list with this id that is valid at that instant. History is never
// deleted: a closed period keeps rating the windows it covered. The dictionary is reloaded when anything changed.
func (s *Store) ClosePriceList(ctx context.Context, id string, at time.Time) error {
	rows, err := s.conn.Query(ctx, fmt.Sprintf(
		`SELECT blueprint, metric, class, valid_from
		   FROM %s.price_list FINAL
		  WHERE price_list_id = ? AND valid_from < ? AND valid_to > ?`, s.db), id, at.UTC(), at.UTC())
	if err != nil {
		return err
	}
	var periods []PriceEntry
	for rows.Next() {
		p := PriceEntry{PriceListID: id}
		if err := rows.Scan(&p.Blueprint, &p.Metric, &p.Class, &p.ValidFrom); err != nil {
			rows.Close()
			return err
		}
		periods = append(periods, p)
	}
	rows.Close()
	return s.ClosePeriods(ctx, periods, at)
}

// ClosePeriods closes, at the given instant, the periods named by (blueprint, metric, class, validFrom) that are valid at that instant
// (a period that starts at or after it is not touched). The same key is re-inserted with a valid_to, the idiom of a price change.
func (s *Store) ClosePeriods(ctx context.Context, periods []PriceEntry, at time.Time) error {
	if len(periods) == 0 {
		return nil
	}
	batch, err := s.conn.PrepareBatch(ctx, fmt.Sprintf(
		"INSERT INTO %s.price_list (price_list_id, blueprint, metric, class, unit, unit_price, currency, valid_from, valid_to)", s.db))
	if err != nil {
		return err
	}
	n := 0
	for _, p := range periods {
		if !p.ValidFrom.Before(at) {
			continue
		}
		cur, err := s.conn.Query(ctx, fmt.Sprintf(
			`SELECT price_list_id, unit, toFloat64(unit_price), currency
			   FROM %s.price_list FINAL
			  WHERE blueprint = ? AND metric = ? AND class = ? AND valid_from = ? AND valid_to > ?`, s.db),
			p.Blueprint, p.Metric, p.Class, p.ValidFrom.UTC(), at.UTC())
		if err != nil {
			return err
		}
		for cur.Next() {
			var id, unit, currency string
			var price float64
			if err := cur.Scan(&id, &unit, &price, &currency); err != nil {
				cur.Close()
				return err
			}
			if err := batch.Append(id, p.Blueprint, p.Metric, p.Class, unit, price, currency, p.ValidFrom.UTC(), at.UTC()); err != nil {
				cur.Close()
				return err
			}
			n++
		}
		cur.Close()
	}
	if n == 0 {
		return batch.Abort()
	}
	if err := batch.Send(); err != nil {
		return err
	}
	return nil
}

// Composition is a composition of the ledger, found by its name.
type Composition struct {
	ID               string
	Blueprint        string
	BlueprintVersion string
}

// CompositionByName finds the composition of a tenant whose ledger attribute `name` is name (the newest by start when several share
// it, for example in different namespaces of the child).
func (s *Store) CompositionByName(ctx context.Context, tenant, name string) (Composition, bool, error) {
	rows, err := s.conn.Query(ctx, fmt.Sprintf(
		`SELECT resource_id, blueprint, blueprint_version
		   FROM %s.resource_revisions FINAL
		  WHERE tenant = ? AND type = 'composition' AND attributes['name'] = ?
		  ORDER BY started_at DESC, revision_start DESC LIMIT 1`, s.db), tenant, name)
	if err != nil {
		return Composition{}, false, err
	}
	defer rows.Close()
	if !rows.Next() {
		return Composition{}, false, rows.Err()
	}
	var c Composition
	if err := rows.Scan(&c.ID, &c.Blueprint, &c.BlueprintVersion); err != nil {
		return Composition{}, false, err
	}
	return c, true, nil
}
