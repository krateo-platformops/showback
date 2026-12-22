package store

import (
	"context"
	"fmt"
	"regexp"
	"strings"
)

// Migration 016: zero-price tenants.
//
// The rating view (ddl/006) embeds the list of tenants whose usage is never priced
// (Config.ZeroPriceTenants). A view still on the older definition, or built for another list, is
// dropped before the DDL pass, which recreates it. Its target table (showback_records), and so every
// rated row, is kept: rows rated before the change keep their rating until POST /v1/admin/rerate
// re-rates the window.

var zeroTenantName = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// zeroTenantsLiteral renders the list as a ClickHouse array literal, e.g. ['sandbox-test'].
func zeroTenantsLiteral(tenants []string) (string, error) {
	q := make([]string, 0, len(tenants))
	for _, t := range tenants {
		if !zeroTenantName.MatchString(t) {
			return "", fmt.Errorf("invalid zero-price tenant %q: letters, digits, '.', '_' and '-' only", t)
		}
		q = append(q, "'"+t+"'")
	}
	return "[" + strings.Join(q, ",") + "]", nil
}

var ratingList = regexp.MustCompile(`has\(CAST\((\[[^\]]*\]), 'Array\(String\)'\), tenant\)`)

// refreshStaleRatingView brings the rating view to the current definition in place. The view is the only path a usage row takes to
// showback_records, and the previous instance keeps ingesting while a new one migrates (a rolling update), so it is never dropped: a
// row inserted between a DROP and the CREATE that follows would never be rated, and nothing re-rates it. ALTER TABLE ... MODIFY
// QUERY swaps the SELECT of a materialized view with a TO table atomically: a concurrent insert is rated by the old query or the new
// one, and both write a row to showback_records. Its target table, and so every rated row, is kept.
func (s *Store) refreshStaleRatingView(ctx context.Context) error {
	const view = "mv_usage_to_showback"
	q, ok, err := s.createQuery(ctx, view)
	if err != nil {
		return fmt.Errorf("016: reading %s: %w", view, err)
	}
	if !ok {
		return nil
	}
	want, _ := zeroTenantsLiteral(s.zeroTenants)
	// ClickHouse prints the stored query with spaces after commas; the names have none.
	// A view that still looks prices up in the dictionary (any release up to 0.14.0, migration 024) names price_dict; the current one reads
	// price_periods. One from before pieces (019) has no piece_start.
	if m := ratingList.FindStringSubmatch(q); m != nil && strings.ReplaceAll(m[1], " ", "") == want && strings.Contains(q, "price_periods") && !strings.Contains(q, "price_dict") && strings.Contains(q, "piece_start") && strings.Contains(q, "piece_epoch") && strings.Contains(q, "piece_lease_at") {
		return nil
	}
	sel, err := s.ratingSelect()
	if err != nil {
		return fmt.Errorf("016: %w", err)
	}
	// MODIFY QUERY on a materialized view needed allow_experimental_alter_materialized_view_structure up to ClickHouse 23.10; from 23.11
	// the setting is obsolete and the behaviour always on. showback needs 24.12 or later (refreshable views), so none is sent.
	if s.swapHooks.before != nil {
		s.swapHooks.before()
	}
	err = s.conn.Exec(ctx, fmt.Sprintf("ALTER TABLE %s.%s MODIFY QUERY %s", s.db, view, sel))
	if s.swapHooks.after != nil {
		s.swapHooks.after()
	}
	if err != nil {
		return fmt.Errorf("016: modifying the query of %s in place: %w", view, err)
	}
	s.log.Info("migration 016/017/019/024: rating view query replaced in place (zero-price tenants, class-aware lookup, pieces, prices read from price_periods)", "view", view, "tenants", s.zeroTenants)
	return nil
}

// ratingSelect is the SELECT of the rating view as ddl/006 defines it for this store's settings.
func (s *Store) ratingSelect() (string, error) {
	stmts, err := statementsFor(s.db, s.rawMonths, s.zeroTenants)
	if err != nil {
		return "", err
	}
	head := "CREATE MATERIALIZED VIEW IF NOT EXISTS " + s.db + ".mv_usage_to_showback"
	for _, st := range stmts {
		if i := strings.Index(st, head); i >= 0 {
			j := strings.Index(st[i:], "\nAS\n")
			if j < 0 {
				break
			}
			return st[i+j+4:], nil
		}
	}
	return "", fmt.Errorf("the rating view is not in the embedded DDL")
}
