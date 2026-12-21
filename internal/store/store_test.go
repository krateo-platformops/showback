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

	if r := find("showback_rated\n"); !strings.Contains(r, "showback_records AS r FINAL") || !strings.Contains(r, "showback_fence") {
		t.Errorf("showback_rated must read the deduplicated rated table joined to the fence factors: %s", r)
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
		// showback_rated is the deduplicated (FINAL) rated table with the lease-epoch fence applied; the rollups must not bypass it.
		if !strings.Contains(s, "showback_rated") || strings.Contains(s, "showback_records FINAL") {
			t.Errorf("%s must read the deduplicated, fenced source (showback_rated)", strings.TrimSpace(mv))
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
			Blueprint:   "compute",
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
		Blueprint:   "compute",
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

// record_id is a sha256 over the NUL-terminated parts (source first); its input value and byte
// layout must not change, or every stored record would be re-ingested as a new one. These values
// are pinned at 0.4.0, when the source became part of the id.
func TestRecordIDIsStable(t *testing.T) {
	cases := []struct {
		r    UsageRecord
		want string
	}{
		{UsageRecord{Org: "default", Tenant: "alice", Blueprint: "openstack", ResourceID: "server-1", Metric: "vcpu_hours",
			WindowStart: time.Date(2026, 11, 1, 11, 5, 0, 0, time.UTC), WindowEnd: time.Date(2026, 11, 1, 11, 10, 0, 0, time.UTC)},
			"7bc33873e55e124551cac17d80365f2c"},
		{UsageRecord{Org: "acme", Tenant: "t-9", Blueprint: "compute", ResourceID: "vm/\u00fc", Metric: "cpu",
			WindowStart: time.Date(2026, 1, 2, 3, 4, 5, 123000000, time.UTC), WindowEnd: time.Date(2026, 1, 2, 4, 4, 5, 0, time.UTC)},
			"694611e73f615acb75f947f25161dbb3"},
	}
	for _, c := range cases {
		r := c.r
		if err := r.Validate(); err != nil {
			t.Fatal(err)
		}
		if r.RecordID != c.want {
			t.Errorf("record_id changed: got %s, want %s", r.RecordID, c.want)
		}
	}
}

// The schema no longer mentions the old field name outside comments.
func TestDDLHasNoServiceColumn(t *testing.T) {
	stmts, _ := Statements("showback")
	for i, s := range stmts {
		for _, line := range strings.Split(s, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "--") {
				continue
			}
			if strings.Contains(line, "service") {
				t.Errorf("statement %d still mentions service: %q", i, line)
			}
		}
	}
}

// The price dictionary reads price_periods through its own connection, so its source must carry
// the credentials the app is configured with, escaped as a ClickHouse string literal.
func TestStatementsWithDictionaryCredentials(t *testing.T) {
	find := func(user, pass string) string {
		stmts, err := StatementsWith("showback", user, pass)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range stmts {
			if strings.Contains(s, "DICTIONARY") {
				if strings.Contains(s, "{{source_auth}}") {
					t.Errorf("unresolved token: %s", s)
				}
				return s
			}
		}
		t.Fatal("no dictionary statement")
		return ""
	}
	d := find("showback_app", "p'w\\x")
	if !strings.Contains(d, `USER 'showback_app' PASSWORD 'p\'w\\x'`) {
		t.Errorf("credentials not rendered and escaped: %s", d)
	}
	if !strings.HasPrefix(strings.TrimSpace(strings.SplitN(d, "\n", 2)[0]), "--") && !strings.Contains(d, "CREATE OR REPLACE DICTIONARY") {
		t.Error("the dictionary must be CREATE OR REPLACE so credentials reach an existing one")
	}
	// A password that looks like a token is not expanded.
	if d := find("u", "{{database}}"); !strings.Contains(d, "PASSWORD '{{database}}'") {
		t.Errorf("password was expanded: %s", d)
	}
	// Without credentials the source is unchanged.
	if d := find("", ""); strings.Contains(d, "USER '") || strings.Contains(d, "PASSWORD '") {
		t.Errorf("credentials rendered for an empty user: %s", d)
	}
}

func TestRedactNeverLeaksThePassword(t *testing.T) {
	s := &Store{pass: "s3cr'et"}
	for _, in := range []string{"boom s3cr'et boom", `PASSWORD 's3cr\'et'`} {
		if out := s.redact(in); strings.Contains(out, "s3cr") {
			t.Errorf("%q -> %q", in, out)
		}
	}
	if (&Store{}).redact("x") != "x" {
		t.Error("no password: text unchanged")
	}
}

// The source is part of the id: the same window from two sources never collides, and a re-send
// from one source is the same record.
func TestRecordIDIncludesSource(t *testing.T) {
	mk := func(source string) UsageRecord {
		r := UsageRecord{Org: "o", Tenant: "t", Blueprint: "b", ResourceID: "r", Metric: "m", Source: source,
			WindowStart: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), WindowEnd: time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC)}
		if err := r.Validate(); err != nil {
			t.Fatal(err)
		}
		return r
	}
	a, b, a2 := mk("gateway"), mk("cmp-usage-collector"), mk("gateway")
	if a.RecordID == b.RecordID {
		t.Error("two sources share an id for the same window")
	}
	if a.RecordID != a2.RecordID {
		t.Error("a re-send from one source must keep its id")
	}
	// An empty source is the default source, and gets the same id as naming it.
	if d, n := mk(""), mk(DefaultSource); d.RecordID != n.RecordID {
		t.Error("the default source must hash as its name")
	}
}

// Golden vectors shared with cmp-usage-collector's internal/showback/showback_test.go
// (TestRecordIDMatchesShowback), copied verbatim: the collector computes the id client side, so
// both implementations must produce these exact values. An empty source is the default source.
func TestRecordIDMatchesCollector(t *testing.T) {
	cases := []struct {
		source, org, tenant, blueprint, resource, metric, window, want string
	}{
		{"cmp-usage-collector", "org-a", "tenant-1", "compute", "vm-42", "cpu_core_hours", "2026-01-10T10:00:00Z", "c446378250b4c64b169a6ce21a7be719"},
		{"host-meter", "org-a", "tenant-1", "compute", "vm-42", "cpu_core_hours", "2026-01-10T10:00:00Z", "11fbf2cc76396f6f14bb9b0b027e5016"},
		{"cmp-usage-collector", "default", "alice", "openstack", "p-1", "vcpu.used", "2026-11-01T10:05:00.123456789Z", "26d7c9e9834fb71f73e25d09da1d8a9e"},
		{"adapter", "default", "alice", "openstack", "p-1", "vcpu.used", "2026-11-01T10:05:00.123456789Z", "43e8ac13927a768904a6670c2e649809"},
		// An empty source hashes as showback's default source.
		{"", "default", "alice", "openstack", "p-1", "vcpu.used", "2026-11-01T10:05:00.123456789Z", "43e8ac13927a768904a6670c2e649809"},
	}
	for _, c := range cases {
		ws, err := time.Parse(time.RFC3339Nano, c.window)
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range []time.Time{ws, ws.In(time.FixedZone("x", 3600))} { // the same instant in another zone
			r := UsageRecord{Source: c.source, Org: c.org, Tenant: c.tenant, Blueprint: c.blueprint, ResourceID: c.resource,
				Metric: c.metric, WindowStart: w, WindowEnd: w.Add(time.Hour)}
			if err := r.Validate(); err != nil {
				t.Fatal(err)
			}
			if r.RecordID != c.want {
				t.Errorf("record id (%q, %s, ...) = %s, want %s", c.source, c.org, r.RecordID, c.want)
			}
		}
	}
}
