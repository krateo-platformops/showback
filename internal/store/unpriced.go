package store

import (
	"context"
	"fmt"
)

// Usage that was rated while no price covered its window ("unpriced": no price, no cost), and for which the price list has a period
// covering that window now. Only such a row is rated again: a row with a stated amount, zero included, is never selected.

// PriceMark is a value that changes when the price list does.
func (s *Store) PriceMark(ctx context.Context) (string, error) {
	var mark string
	if err := s.conn.QueryRow(ctx, fmt.Sprintf("SELECT concat(toString(count()), ' ', toString(max(updated_at))) FROM %s.price_list FINAL", s.db)).Scan(&mark); err != nil {
		return "", fmt.Errorf("reading the price list state: %w", err)
	}
	return mark, nil
}

// UnpricedNowPriced returns up to limit unpriced rows whose window a price period covers, oldest window first, and how many there are.
// A period covers a window only by its own validity (valid_from to valid_to), at the same four levels the rating view looks up.
func (s *Store) UnpricedNowPriced(ctx context.Context, limit int) ([]UnratedRow, uint64, error) {
	from := fmt.Sprintf(`
		FROM %[1]s.showback_records FINAL
		WHERE rating_status = 'unpriced' AND arrayExists(p -> p.2 = metric AND (p.1 = blueprint OR p.1 = '*') AND (p.3 = class OR p.3 = '')
		        AND p.4 <= toDateTime(window_start) AND toDateTime(window_start) <= p.5,
		      (SELECT groupArray((blueprint, metric, class, valid_from, valid_to_incl)) FROM %[1]s.price_periods WHERE price_list_id != ''))`, s.db)
	var total uint64
	if err := s.conn.QueryRow(ctx, "SELECT count() "+from).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("counting unpriced usage a price now covers: %w", err)
	}
	if total == 0 || limit <= 0 {
		return nil, total, nil
	}
	rows, err := s.conn.Query(ctx, fmt.Sprintf("SELECT record_id, window_start, %s %s ORDER BY window_start, record_id LIMIT %d", rowKey, from, limit))
	if err != nil {
		return nil, 0, fmt.Errorf("listing unpriced usage a price now covers: %w", err)
	}
	defer rows.Close()
	var out []UnratedRow
	for rows.Next() {
		var r UnratedRow
		if err := rows.Scan(&r.RecordID, &r.WindowStart, &r.Key); err != nil {
			return nil, 0, err
		}
		out = append(out, r)
	}
	return out, total, rows.Err()
}
