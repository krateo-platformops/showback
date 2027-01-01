package store

import (
	"context"
	"fmt"
	"time"

	"github.com/krateo-platformops/showback/internal/units"
)

// Reads for the portal pages (the composition-level Costs page and the admin Showback page). They are read paths like QueryShowback:
// a tenant is always named by the caller and, for a tenant page, pinned by the RESTAction guard (see the README).

// scanRevisions reads revision rows ordered by (type, resource_id, metric, revision_start) and keeps, per resource and metric, the newest
// revision, ended or not: what a page shows as the resource's current state.
func scanRevisions(rows interface {
	Next() bool
	Scan(...any) error
	Err() error
}) ([]ResourceRevision, error) {
	type key struct{ resource, metric string }
	latest := map[key]ResourceRevision{}
	var order []key
	for rows.Next() {
		var r ResourceRevision
		var est uint8
		if err := rows.Scan(&r.Tenant, &r.Org, &r.CompositionID, &r.ResourceID, &r.Type, &r.Blueprint, &r.BlueprintVersion, &r.Metric,
			&r.Attributes, &r.Quantity, &r.Unit, &r.StartedAt, &r.EndedAt, &est, &r.RevisionStart); err != nil {
			return nil, err
		}
		r.EndedEstimated = est == 1
		k := key{r.ResourceID, r.Metric}
		if _, seen := latest[k]; !seen {
			order = append(order, k)
		}
		latest[k] = r
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]ResourceRevision, 0, len(order))
	for _, k := range order {
		out = append(out, latest[k])
	}
	return out, nil
}

const revisionColumns = `tenant, org, composition_id, resource_id, type, blueprint, blueprint_version, metric, attributes, quantity, unit,
		        started_at, ended_at, ended_estimated, revision_start`

// CompositionResources returns, for one composition of a tenant, the composition's own resource and every managed resource it owns, the
// newest revision of each (current and ended).
func (s *Store) CompositionResources(ctx context.Context, tenant, compositionID string) ([]ResourceRevision, error) {
	rows, err := s.conn.Query(ctx, fmt.Sprintf(
		`SELECT `+revisionColumns+`
		   FROM %s.resource_revisions FINAL
		  WHERE tenant = ? AND ((type = 'managed-resource' AND composition_id = ?) OR (type = 'composition' AND resource_id = ?))
		  ORDER BY type, resource_id, metric, revision_start`, s.db), tenant, compositionID, compositionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanRevisions(rows)
}

// Compositions returns the newest revision of every composition of a tenant (current and ended): the names and blueprints the Costs
// table shows next to a composition id.
func (s *Store) Compositions(ctx context.Context, tenant string) ([]ResourceRevision, error) {
	rows, err := s.conn.Query(ctx, fmt.Sprintf(
		`SELECT `+revisionColumns+`
		   FROM %s.resource_revisions FINAL
		  WHERE tenant = ? AND type = 'composition'
		  ORDER BY type, resource_id, metric, revision_start`, s.db), tenant)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanRevisions(rows)
}

// Rating status of a composition item.
const (
	ItemPriced       = "priced"
	ItemUnpriced     = "unpriced"      // no price period covered it: a tariff gap, the cost is unknown (never a silent zero)
	ItemShowbackOnly = "showback_only" // measured, never billed
)

// CompositionItem is one line of a composition's month: a (metric, class) and what it amounted to.
type CompositionItem struct {
	Blueprint string   `json:"blueprint"`
	Metric    string   `json:"metric"`
	Class     string   `json:"class"`
	Unit      string   `json:"unit"`
	Currency  string   `json:"currency"`
	Status    string   `json:"status"`
	Quantity  float64  `json:"quantity"`
	UnitPrice *float64 `json:"unitPrice"` // cost / quantity when priced and the quantity is not zero
	Cost      *float64 `json:"cost"`      // null when unpriced
	// Usage is what a person reads (internal/units), UsagePrice the average price of one of it over the range: cost / usage, null when there is
	// no price or no usage.
	units.Figure
	UsagePrice *float64 `json:"usagePrice"`
	LevelHours float64  `json:"-"` // the sum of quantity x window length in hours
}

// CompositionItems returns the items of one composition over the usage windows starting in [from, to), read from the deduplicated
// rated records, so a re-rated window counts once.
func (s *Store) CompositionItems(ctx context.Context, tenant, compositionID string, from, to time.Time) ([]CompositionItem, error) {
	rows, err := s.conn.Query(ctx, fmt.Sprintf(
		`SELECT blueprint, metric, class, unit, currency,
		        multiIf(rated = 1, 'priced', rating_status = 'showback_only', 'showback_only', 'unpriced') AS status,
		        sum(quantity) AS quantity, sum(ifNull(cost, 0)) AS cost, sum(lh) AS level_hours
		   FROM
		   (
		       -- The rated rows with the lease-epoch fence applied (the same as showback_rated, ddl/005c), the factors read for this tenant and
		       -- these windows only so the filter reaches usage_records.
		       SELECT r.blueprint AS blueprint, r.metric AS metric, r.class AS class, r.unit AS unit, r.currency AS currency, r.rated AS rated,
		              r.rating_status AS rating_status,
		              r.quantity * ff * (toUnixTimestamp64Milli(r.window_end) - toUnixTimestamp64Milli(r.window_start)) / 3600000 AS lh,
		              r.quantity * ff AS quantity, if(r.rated = 1, r.quantity * ff * r.unit_price, r.cost) AS cost
		         FROM (SELECT *, if(ifNull(f_id, '') = '', toFloat64(1), ifNull(f_factor, toFloat64(1))) AS ff
		                 FROM %[1]s.showback_records AS r FINAL
		                 LEFT JOIN (SELECT record_id AS f_id, factor AS f_factor FROM %[1]s.showback_fence
		                             WHERE tenant = ? AND window_start >= toDateTime64(?, 3, 'UTC') AND window_start < toDateTime64(?, 3, 'UTC')) AS f
		                        ON r.record_id = f.f_id
		                WHERE r.tenant = ? AND r.composition_id = ? AND r.window_start >= toDateTime64(?, 3, 'UTC') AND r.window_start < toDateTime64(?, 3, 'UTC')) AS r
		   )
		  GROUP BY blueprint, metric, class, unit, currency, status
		  ORDER BY metric, class, status`, s.db),
		tenant, from.UTC().Format(sumTime), to.UTC().Format(sumTime), tenant, compositionID, from.UTC().Format(sumTime), to.UTC().Format(sumTime))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []CompositionItem{}
	for rows.Next() {
		var it CompositionItem
		var cost float64
		if err := rows.Scan(&it.Blueprint, &it.Metric, &it.Class, &it.Unit, &it.Currency, &it.Status, &it.Quantity, &cost, &it.LevelHours); err != nil {
			return nil, err
		}
		if it.Status == ItemPriced {
			c := cost
			it.Cost = &c
			if it.Quantity != 0 {
				p := cost / it.Quantity
				it.UnitPrice = &p
			}
		}
		out = append(out, it)
	}
	return out, rows.Err()
}
