package store

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

// After a restore into a new cluster the ledger comes back with rows that are still open. hack/restore/close-open-rows.sql ends them at the
// time their feed last saw them, before showback starts (docs/restore.md). These tests run the statements FROM those files.

var ror0 = time.Date(2026, 12, 1, 10, 30, 0, 0, time.UTC) // the end of the backup

// the first window that starts after the end of the backup
var rorAfter = time.Date(2026, 12, 1, 11, 0, 0, 0, time.UTC)

func rorSQL(t *testing.T, st *Store, name string) string {
	t.Helper()
	raw, err := os.ReadFile("../../hack/restore/" + name)
	if err != nil {
		t.Fatal(err)
	}
	var keep []string
	for _, l := range strings.Split(string(raw), "\n") {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "--") {
			keep = append(keep, l)
		}
	}
	q := strings.Join(keep, " ")
	if strings.ContainsAny(q, "\"$;") {
		t.Fatalf("%s: the statement has a double quote, a dollar sign or a semicolon", name)
	}
	return strings.ReplaceAll(q, "showback.", st.db+".")
}

func rorOpen(t *testing.T, st *Store) string {
	t.Helper()
	rows, err := st.conn.Query(context.Background(), rorSQL(t, st, "open-rows.sql"))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var tenant string
		var n uint64
		if err := rows.Scan(&tenant, &n); err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("%s=%d", tenant, n))
	}
	return strings.Join(out, " ")
}

func rorClose(t *testing.T, st *Store, ctx context.Context) {
	t.Helper()
	if err := st.conn.Exec(ctx, rorSQL(t, st, "close-open-rows.sql")); err != nil {
		t.Fatal(err)
	}
}

// rorFixture: tenant acme with three managed resources (2, 4 and 1 cores at 0.05 EUR a core-hour) and one composition (0.02 EUR an hour),
// all open for five days; the loop has derived up to the backup, and the feed's last complete snapshot is the backup's end.
func rorFixture(t *testing.T, name string) *Store {
	t.Helper()
	st := deriveStore(t, name)
	if err := st.UpsertPrices(context.Background(), []PriceEntry{
		{PriceListID: "web-cpu-1", Blueprint: "web", Metric: "cpu", Unit: "core-hour", UnitPrice: 0.05, Currency: "EUR", ValidFrom: day(1, 1)},
		{PriceListID: "web-active-1", Blueprint: "web", Metric: "composition.active", Unit: "composition", UnitPrice: 0.02, Currency: "EUR", ValidFrom: day(1, 1)},
	}); err != nil {
		t.Fatal(err)
	}
	start := ror0.Add(-5 * 24 * time.Hour)
	mr := func(id string, q float64) ResourceRevision {
		return ResourceRevision{Tenant: "acme", CompositionID: "comp1", ResourceID: id, Type: TypeManagedResource, Blueprint: "web", BlueprintVersion: "0.1.0",
			Metric: "cpu", Quantity: q, Unit: "core-hour", StartedAt: start, RevisionStart: start}
	}
	comp := ResourceRevision{Tenant: "acme", ResourceID: "comp1", Type: TypeComposition, Blueprint: "web", BlueprintVersion: "0.1.0", Quantity: 1, Unit: "composition", StartedAt: start, RevisionStart: start}
	insertRev(t, st, mr("r1", 2), mr("r2", 4), mr("r3", 1), comp)
	okHeartbeat(t, st, FeedExternal, "acme", ror0)
	rorPass(t, st, ror0)
	return st
}

// rorPass is the derivation loop's pass (internal/derive.Pass): [now-72h, now) on whole hours, grace 2 minutes.
func rorPass(t *testing.T, st *Store, now time.Time) uint64 {
	t.Helper()
	res, err := st.Derive(context.Background(), DeriveParams{From: now.Add(-72 * time.Hour).Truncate(time.Hour), To: now.Truncate(time.Hour), Grace: 2 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	return res.Written
}

// rorFirstPoll is the reader's first poll in the new cluster, which lists none of the old objects (new UIDs): every open row is ended at
// the poll, estimated (diffLedger in cmp-usage-collector), then the feed's heartbeat reaches showback.
func rorFirstPoll(t *testing.T, st *Store, poll time.Time) {
	t.Helper()
	open, err := st.OpenRevisions(context.Background(), "acme")
	if err != nil {
		t.Fatal(err)
	}
	var out []ResourceRevision
	for _, o := range open {
		e := poll
		o.EndedAt, o.EndedEstimated = &e, true
		out = append(out, o)
	}
	insertRev(t, st, out...)
	okHeartbeat(t, st, FeedExternal, "acme", poll)
}

// rorBilled is "rows hours EUR" of acme's derived windows that start after the backup (0 0 0 when there are none).
func rorBilled(t *testing.T, st *Store) string {
	t.Helper()
	return scalar(t, st, fmt.Sprintf(`SELECT concat(toString(count()), ' ', toString(round(ifNull(sum(cost), 0), 2))) FROM %s.showback_records FINAL
		WHERE tenant = 'acme' AND window_start >= toDateTime('%s', 'UTC')`, st.db, rorAfter.Format(chTime)))
}

func rorLedgerRows(t *testing.T, st *Store) string {
	return scalar(t, st, fmt.Sprintf("SELECT toString(count()) FROM %s.resource_revisions", st.db))
}

// Without the step, a tenant of the same name that returns is billed for the outage; this is the control the other tests are measured against.
func TestRestoreOpenRows_WithoutTheStep(t *testing.T) {
	for _, c := range []struct {
		name         string
		gap          time.Duration
		pass, remete string
	}{
		{"30h", 30 * time.Hour, "116 10.73", "116 10.73"},
		// a gap longer than the 72 h lookback: only the last 72 h are derived, the rest only by a remeter
		{"3w", 21 * 24 * time.Hour, "288 26.64", "2012 186.11"},
	} {
		t.Run(c.name, func(t *testing.T) {
			st := rorFixture(t, "ror0"+c.name)
			poll := ror0.Add(c.gap)
			rorFirstPoll(t, st, poll)
			rorPass(t, st, poll.Add(5*time.Minute))
			if got := rorBilled(t, st); got != c.pass {
				t.Errorf("after the first pass: %s, want %s", got, c.pass)
			}
			if _, err := st.Remeter(context.Background(), rorAfter, poll.Truncate(time.Hour)); err != nil {
				t.Fatal(err)
			}
			if got := rorBilled(t, st); got != c.remete {
				t.Errorf("after a remeter of the gap: %s, want %s", got, c.remete)
			}
		})
	}
}

// A tenant that does not come back keeps its rows open, and derives nothing.
func TestRestoreOpenRows_TenantDoesNotReturn(t *testing.T) {
	st := rorFixture(t, "rorgone")
	for _, h := range []time.Duration{30 * time.Hour, 21 * 24 * time.Hour} {
		rorPass(t, st, ror0.Add(h))
		if got, open := rorBilled(t, st), rorOpen(t, st); got != "0 0" || open != "acme=4" {
			t.Errorf("at +%s: billed %q, open %q", h, got, open)
		}
	}
}

// The statement: three tenants (a feed that stopped two hours before the backup, and one never observed), a resource with two revisions.
func TestRestoreOpenRows_TheStatement(t *testing.T) {
	st := rorFixture(t, "rorstmt")
	ctx := context.Background()
	start := ror0.Add(-3 * 24 * time.Hour)
	rv := func(ten, id string, q float64) ResourceRevision {
		return ResourceRevision{Tenant: ten, CompositionID: "c-" + ten, ResourceID: id, Type: TypeManagedResource, Blueprint: "web", BlueprintVersion: "0.1.0", Metric: "cpu", Quantity: q, Unit: "core-hour", StartedAt: start, RevisionStart: start}
	}
	insertRev(t, st, rv("globex", "g1", 3), rv("ghost", "x1", 1),
		// acme's r1 was resized a day before the backup: two revisions, only the newest is open
		ResourceRevision{Tenant: "acme", CompositionID: "comp1", ResourceID: "r1", Type: TypeManagedResource, Blueprint: "web", BlueprintVersion: "0.1.0", Metric: "cpu", Quantity: 3, Unit: "core-hour", StartedAt: ror0.Add(-5 * 24 * time.Hour), RevisionStart: ror0.Add(-24 * time.Hour)})
	okHeartbeat(t, st, FeedExternal, "globex", ror0.Add(-2*time.Hour))

	if got := rorOpen(t, st); got != "acme=4 ghost=1 globex=1" {
		t.Fatalf("before: %q", got)
	}
	rorClose(t, st, ctx)
	if got := rorOpen(t, st); got != "" {
		t.Errorf("after: open rows %q, want none", got)
	}
	ends := scalar(t, st, fmt.Sprintf(`SELECT arrayStringConcat(arraySort(groupArray(concat(tenant, ' ', toString(a), ' ', toString(est), ' ', src))), ' | ') FROM
		(SELECT tenant, min(ended_at) a, min(ended_estimated) est, any(source) src FROM (SELECT * FROM %s.resource_revisions FINAL ORDER BY revision_start DESC LIMIT 1 BY tenant, composition_id, resource_id, metric) GROUP BY tenant)`, st.db))
	want := "acme 2026-12-01 10:30:00.000 1 restore-close | ghost 2026-11-28 10:30:00.000 1 restore-close | globex 2026-12-01 08:30:00.000 1 restore-close"
	if ends != want {
		t.Errorf("ended rows:\n got %s\nwant %s", ends, want)
	}
	if got := scalar(t, st, fmt.Sprintf("SELECT toString(count()) FROM %s.resource_revisions FINAL WHERE resource_id = 'r1' AND ended_at IS NULL", st.db)); got != "1" {
		t.Errorf("the older revision of r1 must stay as it was (one row without ended_at), got %s", got)
	}
	before := rorLedgerRows(t, st)
	rorClose(t, st, ctx) // a second run does nothing
	if after := rorLedgerRows(t, st); after != before {
		t.Errorf("a second run wrote rows: %s -> %s", before, after)
	}
}

// With the step, nothing of the outage is billed: not by the first pass, not by a remeter.
func TestRestoreOpenRows_NothingOfTheOutageIsBilled(t *testing.T) {
	for _, gap := range []time.Duration{30 * time.Hour, 21 * 24 * time.Hour} {
		t.Run(gap.String(), func(t *testing.T) {
			st := rorFixture(t, fmt.Sprintf("rorok%d", int(gap.Hours())))
			rorClose(t, st, context.Background())
			poll := ror0.Add(gap)
			okHeartbeat(t, st, FeedExternal, "acme", poll)
			rorPass(t, st, poll.Add(5*time.Minute))
			if got := rorBilled(t, st); got != "0 0" {
				t.Errorf("after the first pass: %s", got)
			}
			if _, err := st.Remeter(context.Background(), rorAfter.Add(-time.Hour), poll.Truncate(time.Hour)); err != nil {
				t.Fatal(err)
			}
			if got := rorBilled(t, st); got != "0 0" {
				t.Errorf("after a remeter: %s", got)
			}
		})
	}
}

// A resource that kept running outside the cluster and is found again by the new cluster under a new UID: it is billed from the first poll,
// the hours between the end and the poll are a gap (the known price), and nothing is billed twice.
func TestRestoreOpenRows_ResourceFoundAgainUnderANewUID(t *testing.T) {
	st := rorFixture(t, "rorext")
	rorClose(t, st, context.Background())
	poll := ror0.Add(30 * time.Hour)
	floor := poll.Truncate(5 * time.Minute)
	insertRev(t, st, ResourceRevision{Tenant: "acme", CompositionID: "comp2", ResourceID: "r3-new-uid", Type: TypeManagedResource, Blueprint: "web", BlueprintVersion: "0.1.0", Metric: "cpu", Quantity: 1, Unit: "core-hour", StartedAt: floor, RevisionStart: floor})
	okHeartbeat(t, st, FeedExternal, "acme", poll.Add(3*time.Hour))
	rorPass(t, st, poll.Add(3*time.Hour+5*time.Minute))
	got := scalar(t, st, fmt.Sprintf(`SELECT arrayStringConcat(arraySort(groupArray(concat(resource_id, ' ', toString(h), ' ', toString(c)))), ' | ') FROM
		(SELECT resource_id, count() h, round(sum(cost), 2) c FROM %s.showback_records FINAL WHERE tenant = 'acme' AND window_start >= toDateTime('%s', 'UTC') GROUP BY resource_id)`, st.db, rorAfter.Format(chTime)))
	if got != "r3-new-uid 3 0.12" {
		t.Errorf("after the step only the new row is billed, from the first poll on (3 hours, 0.12 EUR): %q", got)
	}
}

// A feed that was behind the end of the backup: the usage between its last complete snapshot and the end is not billed.
func TestRestoreOpenRows_FeedBehindTheBackup(t *testing.T) {
	for _, c := range []struct {
		lag  time.Duration
		want string
	}{{0, "2 0.1"}, {60 * time.Second, "1.9333 0.0967"}, {5 * time.Minute, "1.6667 0.0833"}} {
		st := deriveStore(t, fmt.Sprintf("rorlag%d", int(c.lag.Seconds())))
		start := ror0.Add(-5 * 24 * time.Hour)
		insertRev(t, st, ResourceRevision{Tenant: "acme", CompositionID: "c", ResourceID: "r2", Type: TypeManagedResource, Blueprint: "web", BlueprintVersion: "0.1.0", Metric: "cpu", Quantity: 4, Unit: "core-hour", StartedAt: start, RevisionStart: start})
		if err := st.UpsertPrices(context.Background(), []PriceEntry{{PriceListID: "web-cpu-1", Blueprint: "web", Metric: "cpu", Unit: "core-hour", UnitPrice: 0.05, Currency: "EUR", ValidFrom: day(1, 1)}}); err != nil {
			t.Fatal(err)
		}
		okHeartbeat(t, st, FeedExternal, "acme", ror0.Add(-c.lag))
		rorClose(t, st, context.Background())
		okHeartbeat(t, st, FeedExternal, "acme", ror0.Add(30*time.Hour))
		rorPass(t, st, ror0.Add(30*time.Hour+5*time.Minute))
		got := scalar(t, st, fmt.Sprintf(`SELECT concat(toString(round(sum(quantity), 4)), ' ', toString(round(sum(cost), 4))) FROM %s.showback_records FINAL WHERE tenant = 'acme' AND window_start = toDateTime('2026-12-01 10:00:00', 'UTC')`, st.db))
		if got != c.want {
			t.Errorf("feed %s behind: the 10:00 window of a 4-core row is %q, want %q", c.lag, got, c.want)
		}
	}
}

// A session with join_use_nulls = 1 (a setting someone can put in a user's or the server's profile) closes a tenant that was never observed as
// well. The statement ends in SETTINGS join_use_nulls = 0 so that its result does not depend on the session; the control (the same statement
// without the clause, same session) shows what the clause changes today: nothing, because greatest() ignores the NULL the join then yields.
// The clause stays as a guard against a ClickHouse that treats the NULL differently.
func TestRestoreOpenRows_JoinUseNulls(t *testing.T) {
	ctx := nullJoins(context.Background())
	mk := func(name string) *Store {
		st := deriveStore(t, name)
		start := ror0.Add(-3 * 24 * time.Hour)
		insertRev(t, st, ResourceRevision{Tenant: "ghost", CompositionID: "c-ghost", ResourceID: "x1", Type: TypeManagedResource, Blueprint: "web", BlueprintVersion: "0.1.0", Metric: "cpu", Quantity: 1, Unit: "core-hour", StartedAt: start, RevisionStart: start})
		return st
	}
	st := mk("rorjun")
	full := rorSQL(t, st, "close-open-rows.sql")
	if !strings.HasSuffix(full, " SETTINGS join_use_nulls = 0") {
		t.Fatal("the statement does not end in SETTINGS join_use_nulls = 0")
	}
	if err := st.conn.Exec(ctx, full); err != nil {
		t.Fatal(err)
	}
	if got := rorOpen(t, st); got != "" {
		t.Errorf("the statement as it is, in a session with join_use_nulls = 1: open rows %q, want none", got)
	}
	ctl := mk("rorjunctl")
	if err := ctl.conn.Exec(ctx, strings.TrimSuffix(rorSQL(t, ctl, "close-open-rows.sql"), " SETTINGS join_use_nulls = 0")); err != nil {
		t.Fatal(err)
	}
	if got := rorOpen(t, ctl); got != "" {
		t.Errorf("the control (no SETTINGS clause, join_use_nulls = 1): open rows %q; if a ClickHouse leaves it open the clause is what closes it", got)
	}
}

// The statement ends a row at the watermark of ITS feed; derive.go gates every row on feed 'external'. If the two ever differ, the statement
// would end rows at a time the derivation does not use. The statement's source is the built-in name, too.
func TestRestoreOpenRows_SameFeedAsDerive(t *testing.T) {
	re := regexp.MustCompile(`feed_state FINAL\s+WHERE feed = '([^']*)'`)
	feedOf := func(q, what string) string {
		m := re.FindAllStringSubmatch(q, -1)
		if len(m) != 1 {
			t.Fatalf("%s: want exactly one feed_state filter, found %d", what, len(m))
		}
		return m[0][1]
	}
	st := &Store{db: "d"}
	if got := feedOf(st.deriveCandidates(time.Now(), time.Now(), 0), "derive.go"); got != FeedExternal {
		t.Errorf("derive.go gates on feed %q, not %q", got, FeedExternal)
	}
	if got := feedOf(rorSQL(t, st, "close-open-rows.sql"), "close-open-rows.sql"); got != FeedExternal {
		t.Errorf("close-open-rows.sql reads feed %q, not %q", got, FeedExternal)
	}
	if !strings.Contains(rorSQL(t, st, "close-open-rows.sql"), "'"+SourceRestoreClose+"'") {
		t.Errorf("close-open-rows.sql does not write source %q", SourceRestoreClose)
	}
	found := false
	for _, s := range BuiltinSources() {
		found = found || s == SourceRestoreClose
	}
	if !found {
		t.Errorf("%q is not in BuiltinSources", SourceRestoreClose)
	}
}
