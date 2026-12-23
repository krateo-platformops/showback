package store

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// What an hour of a derived resource sums to, by hour ("10:00=1 11:00=1"): every stored row of the resource, replaced rows collapsed (FINAL).
func hourSums(t *testing.T, st *Store, res, metric string) string {
	t.Helper()
	return scalar(t, st, fmt.Sprintf(`SELECT arrayStringConcat(arraySort(groupArray(concat(formatDateTime(w, '%%H:%%i'), '=', toString(round(s, 4))))), ' ')
		FROM (SELECT window_start AS w, sum(quantity) AS s FROM %s.usage_records FINAL WHERE source = 'ledger' AND resource_id = '%s' AND metric = '%s' GROUP BY window_start)`, st.db, res, metric))
}

func lateStore(t *testing.T, name string) (*Store, DeriveParams) {
	t.Helper()
	st := deriveStore(t, name)
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := st.UpsertPrices(context.Background(), []PriceEntry{
		{PriceListID: "pl", Blueprint: "web-app", Metric: MetricCompositionAct, Unit: "composition-hour", UnitPrice: 2, Currency: "USD", ValidFrom: from},
		{PriceListID: "pl", Blueprint: "web-app", Metric: "storage.gib", Unit: "gib-hour", UnitPrice: 1, Currency: "USD", ValidFrom: from},
	}); err != nil {
		t.Fatal(err)
	}
	okHeartbeat(t, st, FeedExternal, "acme", d0.Add(5*time.Hour+10*time.Minute))
	return st, DeriveParams{From: d0.Add(-3 * time.Hour), To: d0.Add(5 * time.Hour), Grace: 5 * time.Minute}
}

func compRev(id string, start, rev time.Time, version string, tags map[string]string) ResourceRevision {
	return ResourceRevision{Tenant: "acme", ResourceID: id, CompositionID: id, Type: TypeComposition, Blueprint: "web-app", BlueprintVersion: version,
		Attributes: map[string]string{"name": id}, StartedAt: start, RevisionStart: rev, Tags: tags}
}

func mrRev(id string, start, rev time.Time, tags map[string]string) ResourceRevision {
	r := managed(id, "c1", "storage.gib", 1, "ssd", start, rev, nil)
	r.Tags = tags
	return r
}

// kinds of resource the two tests below run over: a managed resource and a composition (whose composition.active is a lifecycle metric,
// which Remeter never zeroes).
var lateKinds = []struct {
	name, res, metric string
	mk                func(rev time.Time, tags map[string]string) ResourceRevision
}{
	{"managed resource", "mr", "storage.gib", func(rev time.Time, tags map[string]string) ResourceRevision {
		return mrRev("mr", d0.Add(-2*time.Hour), rev, tags)
	}},
	{"composition", "c1", MetricCompositionAct, func(rev time.Time, tags map[string]string) ResourceRevision {
		return compRev("c1", d0.Add(-2*time.Hour), rev, "0.1.0", tags)
	}},
}

const hoursUntagged = "08:00=1 09:00=1 10:00=1 11:00=1 12:00=1 13:00=1 14:00=1"

// 1. A late change of tags in an hour that was derived already. The hour was derived untagged (1); the collector then reports a revision
// whose revision_start is inside that hour (10:24), or before it (09:50, the whole hour). The hour must stay 1, never 1.6 or 2, with Derive
// alone (the periodic pass) and after a Remeter.
func TestDerive_LateTagChangeInADerivedHour(t *testing.T) {
	for _, k := range lateKinds {
		for _, c := range []struct {
			name string
			at   time.Duration
		}{{"inside the hour (10:24)", 24 * time.Minute}, {"before the hour (09:50)", -10 * time.Minute}} {
			t.Run(k.name+" "+c.name, func(t *testing.T) {
				st, p := lateStore(t, "late")
				ctx := context.Background()
				insertRev(t, st, k.mk(d0.Add(-2*time.Hour), nil))
				if _, err := st.Derive(ctx, p); err != nil {
					t.Fatal(err)
				}
				if got := hourSums(t, st, k.res, k.metric); got != hoursUntagged {
					t.Fatalf("before the late revision: %s", got)
				}
				insertRev(t, st, k.mk(d0.Add(c.at), map[string]string{"team": "x"}))
				if _, err := st.Derive(ctx, p); err != nil {
					t.Fatal(err)
				}
				if got := hourSums(t, st, k.res, k.metric); got != hoursUntagged {
					t.Errorf("after a Derive pass the sums are %s, want %s: a late tag change was added to the hour, not replacing it", got, hoursUntagged)
				}
				if _, err := st.Remeter(ctx, p.From, p.To); err != nil {
					t.Fatal(err)
				}
				if got := hourSums(t, st, k.res, k.metric); got != hoursUntagged {
					t.Errorf("after Remeter the sums are %s, want %s", got, hoursUntagged)
				}
			})
		}
	}
}

// 2. The same revision (same revision_start) again with other tags: the ledger keeps the last one; the hours derived with the first
// tags must not stay beside the hours of the second.
func TestDerive_SameRevisionAgainWithOtherTags(t *testing.T) {
	for _, k := range lateKinds {
		t.Run(k.name, func(t *testing.T) {
			st, p := lateStore(t, "again")
			ctx := context.Background()
			insertRev(t, st, k.mk(d0.Add(-2*time.Hour), map[string]string{"team": "a"}))
			insertRev(t, st, k.mk(d0.Add(30*time.Minute), map[string]string{"team": "a", "env": "dev"}))
			if _, err := st.Derive(ctx, p); err != nil {
				t.Fatal(err)
			}
			insertRev(t, st, k.mk(d0.Add(-2*time.Hour), map[string]string{"team": "b"}))
			insertRev(t, st, k.mk(d0.Add(30*time.Minute), map[string]string{"team": "b"}))
			if _, err := st.Derive(ctx, p); err != nil {
				t.Fatal(err)
			}
			if got := hourSums(t, st, k.res, k.metric); got != hoursUntagged {
				t.Errorf("sums after the same revisions with other tags: %s, want %s", got, hoursUntagged)
			}
			// and what carries the cost is the second set of tags: nothing of the first is left in a non-zero row
			if got := scalar(t, st, fmt.Sprintf("SELECT toString(countIf(tags['team'] = 'a' AND quantity > 0)) FROM %s.usage_records FINAL WHERE source = 'ledger' AND resource_id = '%s'", st.db, k.res)); got != "0" {
				t.Errorf("%s non-zero rows still carry the superseded tags", got)
			}
		})
	}
}

// 3. The first start of a collector that sends tags: every resource gets a new revision in the same hour (10:30), some of them with the
// same revision_start as their old one (a collector that stamps the start of the object). The sum of every hour, per tenant and metric,
// is the same before and after, to the last digit.
func TestDerive_FirstStartOfACollectorThatSendsTags(t *testing.T) {
	st, p := lateStore(t, "firststart")
	ctx := context.Background()
	var before []ResourceRevision
	for i := 0; i < 6; i++ {
		c := fmt.Sprintf("c%d", i)
		before = append(before, compRev(c, d0.Add(-2*time.Hour+time.Duration(i)*7*time.Minute), d0.Add(-2*time.Hour+time.Duration(i)*7*time.Minute), "0.1.0", nil))
		m := managed(fmt.Sprintf("m%d", i), c, "storage.gib", float64(i+1), "ssd", d0.Add(-2*time.Hour), d0.Add(-2*time.Hour), nil)
		before = append(before, m)
	}
	insertRev(t, st, before...)
	if _, err := st.Derive(ctx, p); err != nil {
		t.Fatal(err)
	}
	total := func() string {
		return scalar(t, st, fmt.Sprintf(`SELECT arrayStringConcat(arraySort(groupArray(concat(metric, '@', formatDateTime(w, '%%H:%%i'), '=', toString(round(s, 4))))), ' ')
			FROM (SELECT metric, window_start AS w, sum(quantity) AS s FROM %s.usage_records FINAL WHERE source = 'ledger' AND tenant = 'acme' GROUP BY metric, window_start)`, st.db))
	}
	want := total()
	var after []ResourceRevision
	for i, r := range before {
		tags := map[string]string{"team": fmt.Sprintf("t%d", i%3), "env": "prod"}
		n := r
		n.Tags = tags
		if i%2 == 0 {
			n.RevisionStart = d0.Add(30 * time.Minute) // a new revision in the hour
		} // else: the same revision_start as before, now with tags
		after = append(after, n)
	}
	insertRev(t, st, after...)
	if _, err := st.Derive(ctx, p); err != nil {
		t.Fatal(err)
	}
	if got := total(); got != want {
		t.Errorf("sums per metric and hour changed when the collector started to send tags:\n before %s\n after  %s", want, got)
	}
	if _, err := st.Remeter(ctx, p.From, p.To); err != nil {
		t.Fatal(err)
	}
	if got := total(); got != want {
		t.Errorf("and after a Remeter:\n before %s\n after  %s", want, got)
	}
}

// 4. A change of blueprint_version in the middle of an hour (the id has never contained the version): the two intervals of the hour are
// both candidates with one id; the hour must still sum to 1.
func TestDerive_VersionChangeInTheMiddleOfAnHour(t *testing.T) {
	st, p := lateStore(t, "version")
	ctx := context.Background()
	insertRev(t, st, compRev("c1", d0.Add(-2*time.Hour), d0.Add(-2*time.Hour), "0.1.0", nil), compRev("c1", d0.Add(-2*time.Hour), d0.Add(30*time.Minute), "0.2.0", nil))
	if _, err := st.Derive(ctx, p); err != nil {
		t.Fatal(err)
	}
	if got := hourSums(t, st, "c1", MetricCompositionAct); got != hoursUntagged {
		t.Errorf("a version change at 10:30: %s, want %s", got, hoursUntagged)
	}
}

// An unchanged pass writes NOTHING: the physical row count (no FINAL) does not move, so the table does not grow every few minutes, also
// for tagged resources and for an hour made of two intervals with different tags (where the stored tags must equal the candidate's).
func TestDerive_UnchangedPassWritesNothing(t *testing.T) {
	st, p := lateStore(t, "nowrite")
	ctx := context.Background()
	insertRev(t, st,
		mrRev("mr", d0.Add(-2*time.Hour), d0.Add(-2*time.Hour), map[string]string{"team": "a"}),
		mrRev("mr", d0.Add(-2*time.Hour), d0.Add(30*time.Minute), map[string]string{"team": "b"}),
		compRev("c1", d0.Add(-2*time.Hour), d0.Add(-2*time.Hour), "0.1.0", map[string]string{"team": "a"}),
		compRev("c1", d0.Add(-2*time.Hour), d0.Add(30*time.Minute), "0.2.0", map[string]string{"team": "b"}))
	if _, err := st.Derive(ctx, p); err != nil {
		t.Fatal(err)
	}
	count := func() string {
		return scalar(t, st, fmt.Sprintf("SELECT count() FROM %s.usage_records WHERE source = 'ledger'", st.db))
	}
	n := count()
	for i := 0; i < 3; i++ {
		if _, err := st.Derive(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	if got := count(); got != n {
		t.Errorf("three unchanged passes grew the table: %s -> %s physical rows", n, got)
	}
}

// The same revision sent again with another class: the id contains the class, so the old class's rows must not stay beside the new one's.
// (Probed on main too: this test needs no tags.)
func TestDerive_SameRevisionAgainWithOtherClass(t *testing.T) {
	st, p := lateStore(t, "class")
	ctx := context.Background()
	insertRev(t, st, managed("mr", "c1", "storage.gib", 1, "ssd", d0.Add(-2*time.Hour), d0.Add(-2*time.Hour), nil))
	if _, err := st.Derive(ctx, p); err != nil {
		t.Fatal(err)
	}
	insertRev(t, st, managed("mr", "c1", "storage.gib", 1, "hdd", d0.Add(-2*time.Hour), d0.Add(-2*time.Hour), nil))
	if _, err := st.Derive(ctx, p); err != nil {
		t.Fatal(err)
	}
	if got := hourSums(t, st, "mr", "storage.gib"); got != hoursUntagged {
		t.Errorf("after the same revision re-sent with another class, a plain Derive: %s, want %s", got, hoursUntagged)
	}
}

// (b) a price period that ends: the lifecycle rows of the hours already derived stay as they were; (c) a stalled tenant: nothing of it changes.
func TestDerive_PriceEndedAndStalledTenantLeaveRowsAlone(t *testing.T) {
	st, p := lateStore(t, "stay")
	ctx := context.Background()
	insertRev(t, st, compRev("c1", d0.Add(-2*time.Hour), d0.Add(-2*time.Hour), "0.1.0", map[string]string{"team": "a"}))
	if _, err := st.Derive(ctx, p); err != nil {
		t.Fatal(err)
	}
	if got := hourSums(t, st, "c1", MetricCompositionAct); got != hoursUntagged {
		t.Fatalf("setup: %s", got)
	}
	// the price of composition.active ends at 11:00 (a new price list period closing the old one)
	if err := st.UpsertPrices(ctx, []PriceEntry{{PriceListID: "pl", Blueprint: "web-app", Metric: MetricCompositionAct, Unit: "composition-hour", UnitPrice: 2, Currency: "USD",
		ValidFrom: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), ValidTo: ptrTime(d0.Add(time.Hour))}}); err != nil {
		t.Fatal(err)
	}
	insertRev(t, st, compRev("c1", d0.Add(-2*time.Hour), d0.Add(30*time.Minute), "0.1.0", map[string]string{"team": "b"}))
	if _, err := st.Derive(ctx, p); err != nil {
		t.Fatal(err)
	}
	if got := hourSums(t, st, "c1", MetricCompositionAct); got != hoursUntagged {
		t.Errorf("a price period that ended removed or changed derived hours: %s", got)
	}
	// stalled tenant: another tenant's feed never reported; its rows (none derived) stay none even with a revision
	other := compRev("o1", d0.Add(-2*time.Hour), d0.Add(-2*time.Hour), "0.1.0", nil)
	other.Tenant = "globex"
	insertRev(t, st, other)
	if _, err := st.Derive(ctx, p); err != nil {
		t.Fatal(err)
	}
	if got := scalar(t, st, fmt.Sprintf("SELECT count() FROM %s.usage_records WHERE source = 'ledger' AND tenant = 'globex'", st.db)); got != "0" {
		t.Errorf("a stalled tenant got %s derived rows", got)
	}
}

func ptrTime(t time.Time) *time.Time { return &t }
