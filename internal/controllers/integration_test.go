package controllers

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/krateo-platformops/showback/internal/store"
)

// The controllers over a real ClickHouse: PriceLists and Charges end to end through the rating chain.
func TestControllersAgainstClickHouse(t *testing.T) {
	addr := os.Getenv("SHOWBACK_TEST_CLICKHOUSE")
	if addr == "" {
		t.Skip("SHOWBACK_TEST_CLICKHOUSE not set")
	}
	ctx := context.Background()
	db := fmt.Sprintf("ctl_%d", time.Now().UnixNano())
	st, err := store.Open(store.Config{Addr: addr, Database: db, Username: "default", RawMonths: 13}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	conn, err := clickhouse.Open(&clickhouse.Options{Addr: []string{addr}, Auth: clickhouse.Auth{Database: "default", Username: "default"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = conn.Exec(context.Background(), "DROP DATABASE IF EXISTS "+db+" SYNC")
		_ = conn.Close()
		_ = st.Close()
	})
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	// A composition of the ledger, for a charge that names it.
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	rev := store.ResourceRevision{Tenant: "acme", CompositionID: "c-1", ResourceID: "c-1", Type: store.TypeComposition, Blueprint: "web-app", BlueprintVersion: "0.1.0",
		Attributes: map[string]string{"name": "shop"}, StartedAt: start, RevisionStart: start}
	_ = rev.Validate()
	if err := st.InsertRevisions(ctx, []store.ResourceRevision{rev}, store.SourceLedgerReader); err != nil {
		t.Fatal(err)
	}
	if c, ok, err := st.CompositionByName(ctx, "acme", "shop"); err != nil || !ok || c.ID != "c-1" || c.Blueprint != "web-app" || c.BlueprintVersion != "0.1.0" {
		t.Fatalf("composition by name: %v %v %+v", err, ok, c)
	}
	if _, ok, _ := st.CompositionByName(ctx, "globex", "shop"); ok {
		t.Error("another tenant's composition was found")
	}

	now := time.Date(2026, 12, 14, 10, 30, 0, 0, time.UTC)
	m, _ := newManager(t, st, now, tenantNS("tenant-acme", "acme"),
		priceList("jan", "2026-01-01T00:00:00Z", price("web-app", "compute.cpu", "", "2"), price("web-app", "compute.cpu", "big", "5")),
		priceList("dec", "2026-12-10T00:00:00Z", price("web-app", "compute.cpu", "", "3")),
		charge("tenant-acme", "support", 1, map[string]any{"composition": "shop", "amount": "744", "validFrom": "2026-12-14"}),
		charge("tenant-acme", "setup", 1, map[string]any{"type": "OneOff", "amount": "40", "validFrom": "2026-12-01"}))
	if err := m.syncPriceLists(ctx, ""); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"tenant-acme/support", "tenant-acme/setup"} {
		if err := m.reconcileCharge(ctx, k); err != nil {
			t.Fatal(err)
		}
	}
	prices, err := st.ListPrices(ctx)
	if err != nil || len(prices) != 3 {
		t.Fatalf("prices %v %+v", err, prices)
	}
	// Rate usage before and after the second list, and of a class only the first list prices.
	use := func(id, class string, ws time.Time) {
		r := store.UsageRecord{RecordID: id, Org: "default", Tenant: "acme", Blueprint: "web-app", ResourceID: id, Metric: "compute.cpu", Quantity: 10, Unit: "core-hour",
			Class: class, WindowStart: ws, WindowEnd: ws.Add(time.Hour), Source: "host-meter"}
		if err := r.Validate(); err != nil {
			t.Fatal(err)
		}
		if err := st.InsertUsage(ctx, []store.UsageRecord{r}); err != nil {
			t.Fatal(err)
		}
	}
	use("before", "", time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC))
	use("after", "", time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC))
	use("big-before", "big", time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC))
	use("big-after", "big", time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)) // the class row is not closed by a list that does not price the class: it still applies
	cost := func(id string) string {
		var s string
		row := conn.QueryRow(ctx, fmt.Sprintf("SELECT concat(price_list_id, '|', toString(cost)) FROM %s.showback_records FINAL WHERE record_id = ?", db), id)
		if err := row.Scan(&s); err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		return s
	}
	for id, want := range map[string]string{"before": "pricelist/jan|20", "after": "pricelist/dec|30", "big-before": "pricelist/jan|50", "big-after": "pricelist/jan|50"} {
		if got := cost(id); got != want {
			t.Errorf("%s: %s, want %s", id, got, want)
		}
	}
	// Charges: priced at 1 per currency unit, the recurring one on the composition's blueprint, the one-off on the tenant.
	rows := func(where string) (uint64, float64) {
		var n uint64
		var s float64
		if err := conn.QueryRow(ctx, fmt.Sprintf("SELECT count(), toFloat64(sum(assumeNotNull(cost))) FROM %s.showback_records FINAL WHERE %s", db, where)).Scan(&n, &s); err != nil {
			t.Fatal(err)
		}
		return n, s
	}
	if n, s := rows("metric = 'charge' AND resource_id = 'tenant-acme/setup' AND blueprint = '_tenant' AND rating_status = 'rated'"); n != 1 || s != 40 {
		t.Errorf("one-off: %d rows, cost %v", n, s)
	}
	if n, s := rows("metric = 'charge' AND resource_id = 'tenant-acme/support' AND blueprint = 'web-app' AND composition_id = 'c-1' AND rating_status = 'rated'"); n != 10 || s != 10 {
		t.Errorf("recurring: %d rows, cost %v (10 closed hours at 1 each)", n, s)
	}
}
