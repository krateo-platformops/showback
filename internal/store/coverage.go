package store

import (
	"context"
	"fmt"
	"time"
)

// The feed and the metric that coverage counts: the compute feed samples fixed windows (the price window), and every one of them carries
// compute.cpu, so a window is counted once by its start. (The external ledger is event based and the llm feed is per call: neither has
// windows that could be missed.)
const (
	CoverageFeed   = "compute"
	CoverageMetric = "compute.cpu"
)

// CoverageCount is how many distinct windows of one length a tenant has: Seconds is the length (window_end - window_start) and Windows the
// number of distinct window starts of that length in the range.
type CoverageCount struct {
	Tenant  string
	Seconds int64
	Windows int64
}

// CoverageWindows counts, per tenant and per window length, the distinct window starts of the compute feed's compute.cpu in [from, to).
// tenant "" reads every tenant (the gateway's tenant "*" is not one). The count is of distinct starts, so a window made of two pieces
// (a rollout) is one window and a re-posted row is not counted twice, without FINAL. A window's length is read from its rows, not assumed:
// a window whose rows disagree takes the longest, so it is still counted once.
func (s *Store) CoverageWindows(ctx context.Context, tenant string, from, to time.Time) ([]CoverageCount, error) {
	q := fmt.Sprintf(`SELECT tenant, wlen, count() AS windows FROM (
	    SELECT tenant, window_start, max(dateDiff('second', window_start, window_end)) AS wlen
	      FROM %s.usage_observed
	     WHERE feed = ? AND metric = ? AND tenant != '*'
	       AND window_start >= toDateTime64(?, 3, 'UTC') AND window_start < toDateTime64(?, 3, 'UTC')`, s.db)
	args := []any{CoverageFeed, CoverageMetric, from.UTC().Format(sumTime), to.UTC().Format(sumTime)}
	if tenant != "" {
		q += " AND tenant = ?"
		args = append(args, tenant)
	}
	q += `
	     GROUP BY tenant, window_start)
	 GROUP BY tenant, wlen ORDER BY tenant, wlen`
	rows, err := s.conn.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CoverageCount
	for rows.Next() {
		var c CoverageCount
		var secs int64
		var n uint64
		if err := rows.Scan(&c.Tenant, &secs, &n); err != nil {
			return nil, err
		}
		c.Seconds, c.Windows = secs, int64(n)
		out = append(out, c)
	}
	return out, rows.Err()
}
