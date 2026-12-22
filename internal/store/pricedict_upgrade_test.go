package store

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// Release 0.14 and before kept the prices in a dictionary whose stored definition carried showback's ClickHouse password. These tests
// cover the release that retires it: what an upgrade of each earlier estate leaves behind, what a stop half way through does, the way
// back to the previous release, and an estate restored from a backup that does not hold the dictionary.

// planted is an invented password. The old schema is rendered with it in the dictionary's source, with a user the test creates with that
// password, so the old definition carries a credential to look for.
const planted = "Zq9-planted-pw-7f31"

// passwordUser creates a user of the test server with the planted password and every right the server's default user has, and removes it
// at the end. The test server's default user must be allowed to create users (access management); a server that refuses is a failure of
// the environment, not a pass.
func passwordUser(t *testing.T, admin *Store) string {
	t.Helper()
	ctx := context.Background()
	name := fmt.Sprintf("sbtest_%d", time.Now().UnixNano())
	for _, q := range []string{
		fmt.Sprintf("CREATE USER %s IDENTIFIED WITH sha256_password BY '%s'", name, planted),
		fmt.Sprintf("GRANT CURRENT GRANTS ON *.* TO %s", name),
	} {
		if err := admin.conn.Exec(ctx, q); err != nil {
			t.Fatalf("the test ClickHouse does not let its default user create a user with a password (needs access_management): %v", err)
		}
	}
	t.Cleanup(func() { _ = admin.conn.Exec(context.Background(), "DROP USER IF EXISTS "+name) })
	return name
}

// recorder wraps a connection and keeps the text of every statement sent through it.
type recorder struct {
	driver.Conn
	mu   sync.Mutex
	sent []string
}

func (r *recorder) note(q string) { r.mu.Lock(); r.sent = append(r.sent, q); r.mu.Unlock() }
func (r *recorder) Exec(ctx context.Context, q string, args ...any) error {
	r.note(q)
	return r.Conn.Exec(ctx, q, args...)
}
func (r *recorder) Query(ctx context.Context, q string, args ...any) (driver.Rows, error) {
	r.note(q)
	return r.Conn.Query(ctx, q, args...)
}
func (r *recorder) QueryRow(ctx context.Context, q string, args ...any) driver.Row {
	r.note(q)
	return r.Conn.QueryRow(ctx, q, args...)
}
func (r *recorder) Select(ctx context.Context, dest any, q string, args ...any) error {
	r.note(q)
	return r.Conn.Select(ctx, dest, q, args...)
}
func (r *recorder) PrepareBatch(ctx context.Context, q string, opts ...driver.PrepareBatchOption) (driver.Batch, error) {
	r.note(q)
	return r.Conn.PrepareBatch(ctx, q, opts...)
}

// killed is the panic that stands for the process dying between two steps of the migration.
type killed struct{}

// snapshots are the releases an estate can be upgraded from, as tagged.
var snapshots = []string{"release-0.12.9", "release-0.13.3", "release-0.14.0"}

// oldEstate creates the schema of a release with the planted password in its dictionary, a price list and rated rows, and returns the
// store (as the new code would open it) and the number of rows rated so far.
func oldEstate(t *testing.T, name, snapshot string) (*Store, int, string) {
	t.Helper()
	st := testStore(t, name)
	st.rawMonths = 13
	user := passwordUser(t, st)
	applyReleaseSnapshotAs(t, st, snapshot, user, planted, 13)
	exec(t, st, fmt.Sprintf(`INSERT INTO %s.price_list (price_list_id, blueprint, metric, unit, unit_price, currency, valid_from, valid_to) VALUES
		('p1','web','cpu','core-hour',0.5,'EUR','2026-01-01 00:00:00','2026-02-01 00:00:00'),
		('p2','web','cpu','core-hour',0.75,'EUR','2026-02-01 00:00:00', toDateTime('2106-02-07 06:28:15','UTC'))`, st.db))
	exec(t, st, "SYSTEM RELOAD DICTIONARY "+st.db+".price_dict")
	// The rows of the old release, by the columns every release has (the newer columns are added by the migration).
	var vals []string
	for i := 0; i < 20; i++ {
		ws := day(1, 10).Add(time.Duration(i*48) * time.Hour)
		vals = append(vals, fmt.Sprintf("('old-%03d','default','acme','web','r','cpu',2,'core-hour','%s','%s',{},'adapter')", i, ws.Format("2006-01-02 15:04:05"), ws.Add(time.Hour).Format("2006-01-02 15:04:05")))
	}
	exec(t, st, fmt.Sprintf("INSERT INTO %s.usage_records (record_id, org, tenant, blueprint, resource_id, metric, quantity, unit, window_start, window_end, tags, source) VALUES %s", st.db, strings.Join(vals, ",")))
	n := 20
	if got := scalar(t, st, "SELECT count() FROM "+st.db+".showback_records"); got != fmt.Sprint(n) {
		t.Fatalf("the old estate rated %s of %d rows", got, n)
	}
	return st, n, user
}

// insertUsageRows inserts n rows in the January and February windows of the price list, one record each, and returns n.
func insertUsageRows(t *testing.T, st *Store, prefix string, n int) int {
	t.Helper()
	recs := make([]UsageRecord, n)
	for i := range recs {
		ws := day(1, 10).Add(time.Duration(i*48) * time.Hour) // January and February
		recs[i] = UsageRecord{RecordID: fmt.Sprintf("%s-%03d", prefix, i), Org: "default", Tenant: "acme", Blueprint: "web", ResourceID: "r", Metric: "cpu",
			Quantity: 2, Unit: "core-hour", WindowStart: ws, WindowEnd: ws.Add(time.Hour), Source: "adapter"}
	}
	if err := st.InsertUsage(context.Background(), recs); err != nil {
		t.Fatalf("insert %s rows: %v", prefix, err)
	}
	return n
}

// everyDefinition is the text ClickHouse stores for each object of the database.
func everyDefinition(t *testing.T, st *Store) string {
	t.Helper()
	return scalar(t, st, fmt.Sprintf("SELECT arrayStringConcat(groupArray(concat(name, ': ', create_table_query)), '\\n') FROM system.tables WHERE database = '%s'", st.db))
}

func dictionaryCount(t *testing.T, st *Store) string {
	t.Helper()
	return scalar(t, st, fmt.Sprintf("SELECT (SELECT count() FROM system.dictionaries WHERE database = '%[1]s') + (SELECT count() FROM system.tables WHERE database = '%[1]s' AND engine = 'Dictionary')", st.db))
}

// exactlyOnce checks that every record inserted so far is in showback_records exactly once (not after a merge: physically), at the price
// of its own window, and that none was lost.
func exactlyOnce(t *testing.T, st *Store, total int) {
	t.Helper()
	if got := scalar(t, st, "SELECT count() FROM "+st.db+".usage_records"); got != fmt.Sprint(total) {
		t.Errorf("%s usage rows, want %d", got, total)
	}
	if got := scalar(t, st, "SELECT count() FROM "+st.db+".showback_records"); got != fmt.Sprint(total) {
		t.Errorf("%s rated rows physically stored for %d usage rows: lost or doubled", got, total)
	}
	if got := scalar(t, st, "SELECT uniqExact(record_id) FROM "+st.db+".showback_records"); got != fmt.Sprint(total) {
		t.Errorf("%s distinct record ids rated, want %d", got, total)
	}
	if got := scalar(t, st, "SELECT count() FROM "+st.db+".showback_records WHERE rated = 0"); got != "0" {
		t.Errorf("%s rows are unpriced", got)
	}
	// 2 core-hours at 0.5 until 31 January, at 0.75 from 1 February.
	if got := scalar(t, st, "SELECT count() FROM "+st.db+".showback_records WHERE NOT ((window_start < '2026-02-01 00:00:00' AND price_list_id = 'p1' AND cost = 1) OR (window_start >= '2026-02-01 00:00:00' AND price_list_id = 'p2' AND cost = 1.5))"); got != "0" {
		t.Errorf("%s rows carry the wrong price", got)
	}
}

// The upgrade of each earlier estate, as the new process starts it: the rating view is swapped, the dictionary is dropped, no rated row
// is lost or doubled, and nothing the database stores carries the password or names the dictionary any more. The new process sends no
// statement that holds the password, whatever it connects with.
func TestUpgrade_RetiresThePriceDictionary(t *testing.T) {
	for _, snap := range snapshots {
		t.Run(snap, func(t *testing.T) {
			ctx := context.Background()
			st, n, user := oldEstate(t, "up"+strings.NewReplacer("release-", "", ".", "").Replace(snap), snap)
			// Positive control: before the upgrade the old definition does name the dictionary, and the old DDL rendered with the
			// password carries it (ClickHouse masks it when it prints a definition back, but the statement that stored it did not).
			if got := dictionaryCount(t, st); got == "0" {
				t.Fatalf("the old estate has no dictionary (%s)", got)
			}
			if !strings.Contains(everyDefinition(t, st), "price_dict") {
				t.Fatal("the old rating view does not name the dictionary: the control is void")
			}
			raw, err := os.ReadFile(filepath.Join("testdata", snap, "004_price_dict.sql"))
			if err != nil || !strings.Contains(string(raw), "{{source_auth}}") {
				t.Fatalf("the old dictionary DDL has no credential slot: %v", err)
			}

			rec := &recorder{Conn: st.conn}
			st.conn = rec
			// The first start swaps the view and is killed right after, before the dictionary is dropped.
			st.swapHooks.after = func() { panic(killed{}) }
			func() {
				defer func() {
					if r := recover(); r != (killed{}) {
						t.Fatalf("the first start did not reach the swap: %v", r)
					}
				}()
				_ = st.Migrate(ctx)
			}()
			st.swapHooks.after = nil
			if strings.Contains(scalar(t, st, "SELECT create_table_query FROM system.tables WHERE database = '"+st.db+"' AND name = 'mv_usage_to_showback'"), "price_dict") {
				t.Fatal("the swap did not replace the view's query")
			}
			if dictionaryCount(t, st) == "0" {
				t.Fatal("the swap alone dropped the dictionary")
			}
			// Between the two steps rows are rated by the new view, with the dictionary still there.
			n += insertUsageRows(t, st, "mid", 20)

			// The next start (another process) runs the whole migration: it finds the view current and drops the dictionary.
			st2, err := Open(Config{Addr: os.Getenv("SHOWBACK_TEST_CLICKHOUSE"), Database: st.db, Username: user, Password: planted, RawMonths: 13}, st.log)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st2.Close() })
			rec2 := &recorder{Conn: st2.conn}
			st2.conn = rec2
			stop := make(chan struct{})
			var wg sync.WaitGroup
			var during, errs atomic.Int64
			wg.Add(1)
			go func() { // a feed keeps writing the whole time the migration runs
				defer wg.Done()
				for i := 0; ; i++ {
					select {
					case <-stop:
						return
					default:
					}
					ws := day(1, 10).Add(time.Duration(i%40*24) * time.Hour)
					r := UsageRecord{RecordID: fmt.Sprintf("during-%04d", i), Org: "default", Tenant: "acme", Blueprint: "web", ResourceID: "r", Metric: "cpu", Quantity: 2, Unit: "core-hour",
						WindowStart: ws, WindowEnd: ws.Add(time.Hour), Source: "adapter"}
					if err := st.InsertUsage(ctx, []UsageRecord{r}); err != nil {
						errs.Add(1)
						t.Errorf("insert during the migration: %v", err)
						continue
					}
					during.Add(1)
					time.Sleep(3 * time.Millisecond)
				}
			}()
			if err := st2.Migrate(ctx); err != nil {
				close(stop)
				wg.Wait()
				t.Fatal(err)
			}
			close(stop)
			wg.Wait()
			n += int(during.Load())
			if during.Load() == 0 {
				t.Error("the feed wrote nothing during the migration")
			}
			n += insertUsageRows(t, st2, "after", 20)

			if got := dictionaryCount(t, st2); got != "0" {
				t.Errorf("the dictionary is still there after the migration (%s)", got)
			}
			defs := everyDefinition(t, st2)
			for _, bad := range []string{"price_dict", "dictGet", planted, "PASSWORD", "SOURCE("} {
				if strings.Contains(defs, bad) {
					t.Errorf("a stored definition still contains %q", bad)
				}
			}
			for _, q := range rec2.sent {
				if strings.Contains(q, planted) {
					t.Errorf("a statement sent by the new process contains the password: %.80s", q)
				}
			}
			exactlyOnce(t, st2, n)
			// A third start changes nothing.
			ids := uuids(t, st2)
			if err := st2.Migrate(ctx); err != nil {
				t.Fatal(err)
			}
			if got := uuids(t, st2); got != ids {
				t.Error("a repeated migration recreated a table")
			}
			exactlyOnce(t, st2, n)
		})
	}
}

// The dictionary is never dropped while the rating view still reads it: that would fail every later insert.
func TestUpgrade_RefusesToDropADictionaryTheViewReads(t *testing.T) {
	st, _, _ := oldEstate(t, "refuse", "release-0.14.0")
	if err := st.dropPriceDictionary(context.Background()); err == nil || !strings.Contains(err.Error(), "still reads price_dict") {
		t.Fatalf("dropped (or failed otherwise) while the view reads it: %v", err)
	}
	if dictionaryCount(t, st) == "0" {
		t.Fatal("the dictionary is gone")
	}
}

// An estate restored from a backup that does not hold the dictionary (BACKUP ... EXCEPT TABLES, or a platform that leaves it out) has a
// rating view that names a dictionary which does not exist. The migration swaps the view and has nothing to drop.
func TestUpgrade_EstateRestoredWithoutTheDictionary(t *testing.T) {
	ctx := context.Background()
	st, n, _ := oldEstate(t, "norestore", "release-0.14.0")
	exec(t, st, "DROP DICTIONARY "+st.db+".price_dict SYNC")
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("migrate an estate whose dictionary is missing: %v", err)
	}
	if dictionaryCount(t, st) != "0" || strings.Contains(everyDefinition(t, st), "price_dict") {
		t.Error("something still names the dictionary")
	}
	n += insertUsageRows(t, st, "after", 20)
	exactlyOnce(t, st, n)
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
}

// Going back. The previous release (up to 0.14.0) swaps its own query into the rating view before it creates anything, and that query looks
// prices up in a dictionary that no longer exists: ClickHouse refuses the swap ("Dictionary ... not found"), the previous release's start
// fails, and the database is left exactly as the new release made it (the view is the new one, usage is rated, no dictionary and no
// password appear). This was seen with the real 0.14.0 binary; this test runs the statement it sends (migrate_016's MODIFY QUERY, from its
// own ddl/006). To run the previous release anyway the operator must create its dictionary first, with the statement of its ddl/004 and
// the credentials in its source (which puts the password back in the definition); the swap then succeeds, and starting the new release
// again retires the dictionary again.
func TestUpgrade_PreviousReleaseOnAMigratedDatabase(t *testing.T) {
	ctx := context.Background()
	st, n, user := oldEstate(t, "back", "release-0.14.0")
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if dictionaryCount(t, st) != "0" {
		t.Fatal("not migrated")
	}
	oldView := func() string {
		raw, err := os.ReadFile("testdata/release-0.14.0/006_mv_usage_to_showback.sql")
		if err != nil {
			t.Fatal(err)
		}
		sql := strings.NewReplacer("{{database}}", st.db, "{{zero_price_tenants}}", "[]").Replace(string(raw))
		return fmt.Sprintf("ALTER TABLE %s.mv_usage_to_showback MODIFY QUERY %s", st.db, sql[strings.Index(sql, "\nAS\n")+4:])
	}()
	viewQuery := func() string {
		return scalar(t, st, "SELECT create_table_query FROM system.tables WHERE database = '"+st.db+"' AND name = 'mv_usage_to_showback'")
	}
	// The previous release's swap is refused, and nothing changes.
	err := st.conn.Exec(ctx, oldView)
	if err == nil || !strings.Contains(err.Error(), "price_dict") {
		t.Fatalf("the previous release's swap was not refused for the missing dictionary: %v", err)
	}
	if strings.Contains(viewQuery(), "price_dict") || dictionaryCount(t, st) != "0" {
		t.Fatal("the refused swap changed the database")
	}
	n += insertUsageRows(t, st, "refused", 20)
	exactlyOnce(t, st, n)

	// With the dictionary created by hand first (the statement of release 0.14.0's ddl/004, with credentials) the previous release runs.
	raw, err := os.ReadFile("testdata/release-0.14.0/004_price_dict.sql")
	if err != nil {
		t.Fatal(err)
	}
	exec(t, st, strings.NewReplacer("{{database}}", st.db, "{{source_auth}}", " USER '"+user+"' PASSWORD '"+planted+"'").Replace(string(raw)))
	exec(t, st, oldView)
	exec(t, st, "SYSTEM RELOAD DICTIONARY "+st.db+".price_dict")
	if !strings.Contains(viewQuery(), "price_dict") {
		t.Fatal("the previous release's swap did not take")
	}
	n += insertUsageRows(t, st, "back", 20)
	exactlyOnce(t, st, n)
	// Forward again.
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if dictionaryCount(t, st) != "0" || strings.Contains(viewQuery(), "price_dict") {
		t.Error("the new release did not retire the dictionary again")
	}
	n += insertUsageRows(t, st, "forward", 20)
	exactlyOnce(t, st, n)
}

// Nothing the new code sends to a fresh database carries the password, whatever it is configured with: the first start records every
// statement, with a password that looks like the things the old code had to escape.
func TestFreshStart_SendsNoCredential(t *testing.T) {
	st := testStore(t, "fresh")
	user := passwordUser(t, st) // its password is the planted one
	st2, err := Open(Config{Addr: os.Getenv("SHOWBACK_TEST_CLICKHOUSE"), Database: st.db, Username: user, Password: planted, RawMonths: 13}, st.log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st2.Close() })
	rec2 := &recorder{Conn: st2.conn}
	st2.conn = rec2
	if err := st2.Migrate(context.Background()); err != nil {
		t.Fatalf("a server that ignores the password (no-password default user) must still start: %v", err)
	}
	if len(rec2.sent) < 20 {
		t.Fatalf("recorded only %d statements", len(rec2.sent))
	}
	for _, q := range rec2.sent {
		if strings.Contains(q, planted) || strings.Contains(q, "PASSWORD") {
			t.Errorf("a statement carries the password or a PASSWORD clause: %.100s", q)
		}
	}
	if dictionaryCount(t, st2) != "0" {
		t.Error("a fresh database has a dictionary")
	}
	if strings.Contains(everyDefinition(t, st2), "price_dict") {
		t.Error("a fresh database names the dictionary")
	}
}
