package store

import (
	"strings"
	"testing"
	"time"
)

func TestStatements(t *testing.T) {
	stmts, err := Statements("showback")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stmts) < 10 {
		t.Fatalf("expected at least 10 ddl statements, got %d", len(stmts))
	}
	for i, s := range stmts {
		if strings.Contains(s, "{{database}}") {
			t.Errorf("statement %d: unresolved database token", i)
		}
		if !strings.Contains(s, "showback.") && !strings.Contains(s, "IF NOT EXISTS showback") {
			t.Errorf("statement %d: not scoped to database", i)
		}
	}
	// Order matters: tables before the MVs that target them.
	joined := strings.Join(stmts, "\n---\n")
	if strings.Index(joined, "showback_records") > strings.Index(joined, "mv_usage_to_showback") {
		t.Error("showback_records must be created before mv_usage_to_showback")
	}

	find := func(name string) string {
		for _, s := range stmts {
			if strings.Contains(s, name) {
				return s
			}
		}
		t.Fatalf("no statement creates %s", name)
		return ""
	}

	// Dedup-aware rollups: both daily rollup MVs must be refreshable full
	// recomputes over the deduplicated (FINAL) rated table, excluding
	// unrated (dead-letter) rows. An insert-time incremental MV would
	// permanently double-count re-delivered record_ids.
	for _, mv := range []string{"mv_showback_daily\n", "mv_showback_daily_by_tag"} {
		s := find(mv)
		if !strings.Contains(s, "REFRESH EVERY") {
			t.Errorf("%s must be a refreshable materialized view", strings.TrimSpace(mv))
		}
		if !strings.Contains(s, "showback_records FINAL") {
			t.Errorf("%s must read the deduplicated source (FINAL)", strings.TrimSpace(mv))
		}
		if !strings.Contains(s, "rated = 1") {
			t.Errorf("%s must exclude unrated rows", strings.TrimSpace(mv))
		}
	}

	// Half-open price periods: the dictionary must range on the shifted
	// inclusive upper bound, and its source view must both dedup (FINAL)
	// and shift valid_to.
	dict := find("price_dict")
	if !strings.Contains(dict, "RANGE(MIN valid_from MAX valid_to_incl)") {
		t.Error("price_dict must range over the half-open [valid_from, valid_to) convention")
	}
	periods := find("price_periods")
	if !strings.Contains(periods, "price_list FINAL") || !strings.Contains(periods, "valid_to - INTERVAL 1 SECOND") {
		t.Error("price_periods must dedup the price list and shift valid_to for half-open ranges")
	}

	// Coverage sentinel: rating must mark uncovered usage instead of
	// zero-rating it via the dictionary attribute default.
	rating := find("mv_usage_to_showback")
	if !strings.Contains(rating, "AS rated") || !strings.Contains(rating, "NULL") {
		t.Error("rating MV must emit the rated sentinel with NULL cost for uncovered usage")
	}
	find("showback_unrated")
}

func TestUsageRecordValidate(t *testing.T) {
	base := func() UsageRecord {
		return UsageRecord{
			Org:         "org-a",
			Tenant:      "tenant-1",
			Service:     "compute",
			ResourceID:  "vm-1",
			Metric:      "cpu_core_hours",
			Quantity:    4,
			Unit:        "core-hour",
			WindowStart: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
			WindowEnd:   time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC),
		}
	}

	r := base()
	if err := r.Validate(); err != nil {
		t.Fatalf("valid record rejected: %v", err)
	}
	if r.RecordID == "" {
		t.Fatal("expected defaulted record id")
	}
	if r.Source != "adapter" {
		t.Fatalf("expected defaulted source, got %q", r.Source)
	}

	// Deterministic id: same usage window => same id (idempotent re-delivery).
	r2 := base()
	_ = r2.Validate()
	if r2.RecordID != r.RecordID {
		t.Error("record id must be deterministic")
	}

	bad := base()
	bad.WindowEnd = bad.WindowStart
	if err := bad.Validate(); err == nil {
		t.Error("expected error for empty window")
	}

	bad = base()
	bad.Org = ""
	if err := bad.Validate(); err == nil {
		t.Error("expected error for missing org")
	}
}

func TestPriceEntryValidate(t *testing.T) {
	p := PriceEntry{
		PriceListID: "placeholder-v1",
		Service:     "compute",
		Metric:      "cpu_core_hours",
		Unit:        "core-hour",
		UnitPrice:   0.05,
		ValidFrom:   time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	}
	if err := p.Validate(); err != nil {
		t.Fatalf("valid entry rejected: %v", err)
	}
	if p.Currency != "EUR" {
		t.Fatalf("expected defaulted currency, got %q", p.Currency)
	}

	bad := p
	bad.UnitPrice = -1
	if err := bad.Validate(); err == nil {
		t.Error("expected error for negative price")
	}

	bad = p
	vt := p.ValidFrom
	bad.ValidTo = &vt
	if err := bad.Validate(); err == nil {
		t.Error("expected error for validTo <= validFrom")
	}
}
