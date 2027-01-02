package store

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"
)

// TagFilter is one tag a query requires (key = value); several filters are ANDed.
type TagFilter struct{ Key, Value string }

// MaxTagRows bounds the rows one multi-tag query returns. The rollup holds one row per distinct tag set of a (tenant, blueprint, metric,
// currency, day), so a range over many tenants and tag sets can be large: past the bound the query is REFUSED (ErrTooManyRows), never cut
// short, because a silently truncated list would not add up to the total. A var so that a test can lower it.
var MaxTagRows = 50000

// ErrTooManyRows is returned by QueryShowbackTags when the answer would exceed MaxTagRows rows: narrow the range, name a tenant, or group by fewer keys.
var ErrTooManyRows = fmt.Errorf("too many rows: more than %d; narrow the range, name a tenant or group by fewer keys", 50000)

// remainderEpsilon is below what a float sum can leave behind when the total and the per-key sums are the same numbers added in another
// order: a remainder smaller than this is no remainder.
const remainderEpsilon = 1e-9

// commonFilters is the WHERE of a showback read over a table with the columns org, tenant, blueprint, metric and the period column.
func commonFilters(q QueryParams, period string) (string, []any) {
	var sb strings.Builder
	var args []any
	add := func(cond string, v any) {
		sb.WriteString(" AND " + cond)
		args = append(args, v)
	}
	if q.Org != "" {
		add("org = ?", q.Org)
	}
	if q.Tenant != "" {
		add("tenant = ?", q.Tenant)
	}
	if q.Blueprint != "" {
		add("blueprint = ?", q.Blueprint)
	}
	if q.Metric != "" {
		add("metric = ?", q.Metric)
	}
	if !q.From.IsZero() {
		add(period+" >= ?", q.From.UTC())
	}
	if !q.To.IsZero() {
		add(period+" < ?", q.To.UTC())
	}
	return sb.String(), args
}

func periodOf(q QueryParams) (total, byTag, period string) {
	if q.Granularity == "monthly" {
		return "showback_monthly", "showback_monthly_by_tag", "month"
	}
	return "showback_daily", "showback_daily_by_tag", "day"
}

// queryKeyWithRemainder returns the rows of one tag key (valuesSel, already built) and, for every (period, tenant, blueprint, metric,
// currency) group, the remainder: the total of the group minus the sum over the key's values, as a row of that key with TagValue "" and
// Untagged set. A record that has no value for the key (it has other tags, or none) is in the remainder, so the sum over the values and
// the remainder is always the total. The remainder is computed in ClickHouse from the same filters, as total minus the key's rows.
func (s *Store) queryKeyWithRemainder(ctx context.Context, q QueryParams, valuesSel string, valuesArgs []any) ([]ShowbackRow, error) {
	vals, err := s.runShowback(ctx, valuesSel, valuesArgs, true)
	if err != nil {
		return nil, err
	}
	total, byTag, period := periodOf(q)
	cond, fargs := commonFilters(q, period)
	cols := fmt.Sprintf("%s AS period, org, tenant, blueprint, metric, currency", period)
	sel := fmt.Sprintf(`SELECT period, org, tenant, blueprint, metric, currency, sum(quantity) AS quantity, sum(cost) AS cost, %[7]s FROM (
  SELECT %[1]s, quantity, cost, units, level_hours FROM %[2]s.%[3]s WHERE 1 = 1%[5]s
  UNION ALL
  SELECT %[1]s, -quantity AS quantity, -cost AS cost, units, -level_hours AS level_hours FROM %[2]s.%[4]s WHERE tag_key = ?%[5]s
) GROUP BY period, org, tenant, blueprint, metric, currency
HAVING abs(quantity) > %[6]g OR abs(cost) > %[6]g
ORDER BY period, org, tenant, blueprint, metric`, cols, s.db, total, byTag, cond, remainderEpsilon, usageColumns)
	// the placeholders appear in this order: the total's filters, the key, the by-tag filters
	args := append(append([]any{}, fargs...), append([]any{q.TagKey}, fargs...)...)
	rem, err := s.runShowback(ctx, sel, args, false)
	if err != nil {
		return nil, err
	}
	for _, r := range rem {
		key, empty := q.TagKey, ""
		r.TagKey, r.TagValue, r.Untagged = &key, &empty, true
		vals = append(vals, r)
	}
	sortRows(vals)
	return vals, nil
}

func sortRows(rows []ShowbackRow) {
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		switch {
		case !a.Period.Equal(b.Period):
			return a.Period.Before(b.Period)
		case a.Org != b.Org:
			return a.Org < b.Org
		case a.Tenant != b.Tenant:
			return a.Tenant < b.Tenant
		case a.Blueprint != b.Blueprint:
			return a.Blueprint < b.Blueprint
		case a.Metric != b.Metric:
			return a.Metric < b.Metric
		case a.Untagged != b.Untagged:
			return !a.Untagged // the remainder after the key's values
		}
		return false
	})
}

// QueryShowbackTags reads the per-tag-set rollup (ddl/025): the rows whose tags include every filter (AND), grouped by TagKeys. A row's
// Tags holds the value of each requested key, "" when the row has none (listed in UntaggedKeys), so the rows of a query add up to the
// total of the filtered spend, whatever keys it groups by: no record is counted twice. With no TagKeys the rows are the filtered spend per
// period, tenant, blueprint, metric and currency.
func (s *Store) QueryShowbackTags(ctx context.Context, q QueryParams) ([]ShowbackRow, error) {
	seen := map[string]bool{}
	for _, k := range q.TagKeys {
		if err := checkTagKey(k); err != nil {
			return nil, err
		}
		if seen[k] {
			return nil, fmt.Errorf("tagKey %q given twice", k)
		}
		seen[k] = true
	}
	filtered := map[string]bool{}
	for _, f := range q.TagFilters {
		if err := checkTagKey(f.Key); err != nil {
			return nil, err
		}
		if f.Value == "" {
			return nil, fmt.Errorf("tag %q: a value is required (an untagged selection is the remainder of tagKey=%s)", f.Key, f.Key)
		}
		if filtered[f.Key] {
			return nil, fmt.Errorf("tag %q given twice", f.Key)
		}
		filtered[f.Key] = true
	}
	table, period := "showback_daily_by_tags", "day"
	if q.Granularity == "monthly" {
		table, period = "showback_monthly_by_tags", "month"
	}
	sel := fmt.Sprintf("SELECT %s AS period, org, tenant, blueprint, metric, currency", period)
	var args []any
	group := "period, org, tenant, blueprint, metric, currency"
	for i, k := range q.TagKeys {
		sel += fmt.Sprintf(", tags[?] AS t%d", i)
		args = append(args, k)
		group += fmt.Sprintf(", t%d", i)
	}
	cond, fargs := commonFilters(q, period)
	sel += fmt.Sprintf(", sum(quantity) AS quantity, sum(cost) AS cost, %s FROM %s.%s WHERE 1 = 1", usageColumns, s.db, table) + cond
	args = append(args, fargs...)
	for _, f := range q.TagFilters {
		sel += " AND tags[?] = ?"
		args = append(args, f.Key, f.Value)
	}
	sel += " GROUP BY " + group + " ORDER BY period, org, tenant, blueprint, metric"
	for i := range q.TagKeys {
		sel += fmt.Sprintf(", t%d", i)
	}
	sel += fmt.Sprintf(" LIMIT %d", MaxTagRows+1)
	rows, err := s.conn.Query(ctx, sel, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ShowbackRow{}
	for rows.Next() {
		var r ShowbackRow
		var d time.Time
		vals := make([]string, len(q.TagKeys))
		dest := []any{&d, &r.Org, &r.Tenant, &r.Blueprint, &r.Metric, &r.Currency}
		for i := range vals {
			dest = append(dest, &vals[i])
		}
		dest = append(dest, &r.Quantity, &r.Cost, &r.Units, &r.LevelHours)
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		r.Period = d
		if len(vals) > 0 {
			r.Tags = map[string]string{}
			for i, k := range q.TagKeys {
				r.Tags[k] = vals[i]
				if vals[i] == "" {
					r.UntaggedKeys = append(r.UntaggedKeys, k)
					r.Untagged = true
				}
			}
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) > MaxTagRows {
		return nil, ErrTooManyRows
	}
	return out, nil
}

func checkTagKey(k string) error {
	if k == "" || len(k) > MaxTagKeyLen || !tagKeyRe.MatchString(k) {
		return fmt.Errorf("tag key %q must be 1..%d bytes of letters, digits, '.', '_', '/' and '-'", clip(k), MaxTagKeyLen)
	}
	if ReservedTagNames[k] || CollectorTagKeys[k] {
		return fmt.Errorf("%q is a reserved name, not a tag", k)
	}
	return nil
}

// TagValue is one value a tag key takes in a range, with the spend it carries.
type TagValue struct {
	Value    string  `json:"value"`
	Quantity float64 `json:"quantity"`
	Cost     float64 `json:"cost"`
}

// TagCatalogEntry is a tag key found in a range and its values.
type TagCatalogEntry struct {
	Key    string     `json:"key"`
	Values []TagValue `json:"values"`
}

// maxCatalogValues bounds what a catalogue returns per key: the page offers a choice, it is not an export.
const maxCatalogValues = 200

// TagCatalog lists the tag keys and values found in [From, To) for a tenant (or all), each with the spend it carries: what a page offers
// as the choice of tags. It reads the per-tag-set rollup, so the platform's own keys are not in it.
func (s *Store) TagCatalog(ctx context.Context, q QueryParams) ([]TagCatalogEntry, error) {
	cond, args := commonFilters(q, "day")
	sel := fmt.Sprintf(`SELECT k, v, sum(quantity) AS quantity, sum(cost) AS cost
FROM %s.showback_daily_by_tags ARRAY JOIN mapKeys(tags) AS k, mapValues(tags) AS v
WHERE 1 = 1%s GROUP BY k, v ORDER BY k, cost DESC, v LIMIT %d BY k`, s.db, cond, maxCatalogValues)
	rows, err := s.conn.Query(ctx, sel, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TagCatalogEntry{}
	for rows.Next() {
		var k string
		var v TagValue
		if err := rows.Scan(&k, &v.Value, &v.Quantity, &v.Cost); err != nil {
			return nil, err
		}
		if len(out) == 0 || out[len(out)-1].Key != k {
			out = append(out, TagCatalogEntry{Key: k})
		}
		out[len(out)-1].Values = append(out[len(out)-1].Values, v)
	}
	return out, rows.Err()
}
