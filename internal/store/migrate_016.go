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

func (s *Store) dropStaleRatingView(ctx context.Context) error {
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
	// A view from before the class-aware lookup (migration 017) has no price_key: it is recreated too.
	if m := ratingList.FindStringSubmatch(q); m != nil && strings.ReplaceAll(m[1], " ", "") == want && strings.Contains(q, "price_key") && strings.Contains(q, "piece_start") {
		return nil
	}
	if err := s.conn.Exec(ctx, fmt.Sprintf("DROP VIEW IF EXISTS %s.%s", s.db, view)); err != nil {
		return fmt.Errorf("016: dropping %s: %w", view, err)
	}
	s.log.Info("migration 016/017: rating view recreated (zero-price tenants or class-aware lookup)", "view", view, "tenants", s.zeroTenants)
	return nil
}
