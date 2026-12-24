package store

import (
	"context"
	"fmt"
	"time"
)

// BudgetScopeQuery says which part of the spend a budget counts. Kind is org, tenant, blueprint or tag (see crd.BudgetScope).
type BudgetScopeQuery struct {
	Kind, Name, TagKey, TagValue string
}

// CurrencySpend is the rated cost of one currency.
type CurrencySpend struct {
	Currency string
	Cost     float64
}

// scopeWhere is the filter of a scope on a table that has the columns org, tenant and blueprint (the daily rollup and the unrated view).
// The values are bound, never written into the text.
func scopeWhere(q BudgetScopeQuery, tags bool) (string, []any, error) {
	switch q.Kind {
	case "org":
		return "org = ?", []any{q.Name}, nil
	case "tenant":
		return "tenant = ?", []any{q.Name}, nil
	case "blueprint":
		return "blueprint = ?", []any{q.Name}, nil
	case "tag":
		if tags {
			return "tag_key = ? AND tag_value = ?", []any{q.TagKey, q.TagValue}, nil
		}
		return "tags[?] = ?", []any{q.TagKey, q.TagValue}, nil
	}
	return "", nil, fmt.Errorf("unknown budget scope")
}

// BudgetSpend is the rated cost of a scope over the days [from, to) (UTC dates), per currency, read from the daily rollups. A tag scope
// reads the per-tag rollup with its key AND value pinned, so a record that carries several tag keys is counted once (the rollup's
// contract: never sum across tag keys).
func (s *Store) BudgetSpend(ctx context.Context, q BudgetScopeQuery, from, to time.Time) ([]CurrencySpend, error) {
	tbl := "showback_daily"
	if q.Kind == "tag" {
		tbl = "showback_daily_by_tag"
	}
	where, args, err := scopeWhere(q, q.Kind == "tag")
	if err != nil {
		return nil, err
	}
	rows, err := s.conn.Query(ctx, fmt.Sprintf(
		`SELECT currency, sum(cost) FROM %s.%s WHERE day >= toDate(?) AND day < toDate(?) AND %s GROUP BY currency ORDER BY currency`, s.db, tbl, where),
		append([]any{from.UTC(), to.UTC()}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CurrencySpend
	for rows.Next() {
		var c CurrencySpend
		if err := rows.Scan(&c.Currency, &c.Cost); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// BudgetUnrated counts the usage rows of the scope in [from, to) that no price covered (the tariff gaps: the rollups hold rated cost only,
// so a budget that ignored them would read "under" while cost is missing).
func (s *Store) BudgetUnrated(ctx context.Context, q BudgetScopeQuery, from, to time.Time) (int64, error) {
	where, args, err := scopeWhere(q, false)
	if err != nil {
		return 0, err
	}
	var n uint64
	row := s.conn.QueryRow(ctx, fmt.Sprintf(
		`SELECT count() FROM %s.showback_unrated WHERE window_start >= ? AND window_start < ? AND %s`, s.db, where),
		append([]any{from.UTC(), to.UTC()}, args...)...)
	if err := row.Scan(&n); err != nil {
		return 0, err
	}
	return int64(n), nil
}
