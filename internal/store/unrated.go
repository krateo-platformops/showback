package store

import (
	"context"
	"fmt"
	"time"
)

// Stored usage without a rating.
//
// The rating view runs inside the insert into usage_records and writes showback_records. A usage row without its rated row is found by
// comparing the two tables, and storing exactly that row again rates it.
//
// A usage row is MISSING its rating when it has no rated row, or its rated row is older than the stored row AND states something else
// (another quantity, unit, tags or piece). A row whose rated row states the same is not missing: its amount is stated, and rating it
// anew would price it with the list as it stands now. A row that is meant to have no price (showback only, a zero-price tenant, no
// price period) has a rated row and is never missing.

// UnratedRow names one stored usage row. Key is the hash of the whole key the two tables replace by (rowKey): the record_id alone does
// not name a row, the same id under another blueprint or resource is another row.
type UnratedRow struct {
	RecordID    string
	WindowStart time.Time
	Key         uint64
}

// rowKey is the sorting key of usage_records and showback_records; rowSaid is what a rated row repeats of its usage row.
const (
	rowKey  = "cityHash64(org, tenant, blueprint, metric, resource_id, window_start, record_id)"
	rowSaid = "cityHash64(toString((quantity, unit, window_end, tags, composition_id, blueprint_version, class, piece_start, piece_end, piece_epoch, piece_lease, piece_lease_at)))"
)

// ratedSlack is how much older than its usage row a rated row may be and still belong to it (both times are the server's, at insert).
const ratedSlack = time.Second

// windowSlack bounds the windows an ordinary look reads: usage stored since T is for windows that start no earlier than T minus this.
// It prunes the monthly partitions; a row stored later still for an older window is found by a look from the beginning.
const windowSlack = 31 * 24 * time.Hour

// MissingRatings returns up to limit usage rows stored in [since, until) without their rating, oldest window first, and how many there
// are in all. A zero since means: from the beginning.
func (s *Store) MissingRatings(ctx context.Context, since, until time.Time, limit int) ([]UnratedRow, uint64, error) {
	windows := ""
	if since.IsZero() {
		since = time.Unix(0, 0)
	} else {
		windows = fmt.Sprintf(" AND window_start >= toDateTime64(%d, 3, 'UTC')", since.Add(-windowSlack).Unix())
	}
	from := fmt.Sprintf(`
		FROM
		(
			SELECT record_id, window_start, ingested_at, %[6]s AS k, %[7]s AS said FROM %[1]s.usage_records FINAL
			 WHERE ingested_at >= toDateTime64(%[2]d, 3, 'UTC') AND ingested_at < toDateTime64(%[3]d, 3, 'UTC')%[5]s
		) AS u
		LEFT JOIN
		(
			SELECT %[6]s AS k, max(rated_at) AS last, argMax(%[7]s, rated_at) AS said FROM %[1]s.showback_records
			 WHERE cityHash64(record_id) IN
			       (SELECT cityHash64(record_id) FROM %[1]s.usage_records
			         WHERE ingested_at >= toDateTime64(%[2]d, 3, 'UTC') AND ingested_at < toDateTime64(%[3]d, 3, 'UTC')%[5]s)
			 GROUP BY k
		) AS r ON u.k = r.k
		WHERE r.last < u.ingested_at - INTERVAL %[4]d SECOND AND r.said != u.said
		SETTINGS join_use_nulls = 0`, s.db, since.Unix(), until.Unix()+1, int(ratedSlack.Seconds()), windows, rowKey, rowSaid)
	var total uint64
	if err := s.conn.QueryRow(ctx, "SELECT count() "+from).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("counting usage without a rating: %w", err)
	}
	if total == 0 || limit <= 0 {
		return nil, total, nil
	}
	ordered := fmt.Sprintf("SELECT u.record_id AS record_id, u.window_start AS window_start, u.k AS k %s", from)
	rows, err := s.conn.Query(ctx, fmt.Sprintf("SELECT record_id, window_start, k FROM (%s) ORDER BY window_start, record_id, k LIMIT %d", ordered, limit))
	if err != nil {
		return nil, 0, fmt.Errorf("listing usage without a rating: %w", err)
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

// RateAgain stores exactly the named usage rows again, which rates them; no other row is read into the rating. The store time moves by
// one millisecond only, so a newer record a writer sends meanwhile still wins, and reports by store time keep the row where it was.
// The price is the one the price list holds now for the row's window.
func (s *Store) RateAgain(ctx context.Context, rows []UnratedRow) error {
	if len(rows) == 0 {
		return nil
	}
	ids, keys := make([]string, len(rows)), make([]uint64, len(rows))
	lo, hi := rows[0].WindowStart, rows[0].WindowStart
	for i, r := range rows {
		ids[i], keys[i] = r.RecordID, r.Key
		if r.WindowStart.Before(lo) {
			lo = r.WindowStart
		}
		if r.WindowStart.After(hi) {
			hi = r.WindowStart
		}
	}
	stmt := fmt.Sprintf(`
		INSERT INTO %[1]s.usage_records
		       (record_id, org, tenant, blueprint, resource_id, metric, quantity, unit, window_start, window_end, tags, source, ingested_at,
		        composition_id, blueprint_version, class, piece_start, piece_end, piece_epoch, piece_lease, piece_lease_at)
		SELECT record_id, org, tenant, blueprint, resource_id, metric, quantity, unit,
		       window_start, window_end, tags, source, ingested_at + INTERVAL 1 MILLISECOND,
		       composition_id, blueprint_version, class, piece_start, piece_end, piece_epoch, piece_lease, piece_lease_at
		  FROM %[1]s.usage_records FINAL
		 WHERE window_start >= ? AND window_start < ? AND record_id IN (?) AND %[2]s IN (?)`, s.db, rowKey)
	if err := s.conn.Exec(ctx, stmt, lo.UTC().Add(-time.Second), hi.UTC().Add(2*time.Second), ids, keys); err != nil {
		return fmt.Errorf("rating %d stored usage rows again: %w", len(rows), err)
	}
	return nil
}
