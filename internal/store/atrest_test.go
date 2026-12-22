package store

import (
	"context"
	"os"
	"strings"
	"testing"
)

// TestAtRest is driven by hack/clickhouse/prove-no-credential.sh, which looks at the files of the ClickHouse server (its metadata
// directory and a real BACKUP) between the phases: SHOWBACK_AT_REST names the one to run.
//
//	old      the estate release 0.14.0 leaves, as the application user created it: its dictionary's source carries that user's password
//	upgrade  the application user starts the current release on whatever is in the database (the old estate, or a restore of it)
//	fresh    the application user starts on an empty database
//
// Environment as TestGrants_Lifecycle: SHOWBACK_TEST_CLICKHOUSE, SHOWBACK_TEST_APP_USER / _PASSWORD, SHOWBACK_TEST_ADMIN_USER / _PASSWORD.
func TestAtRest(t *testing.T) {
	phase := os.Getenv("SHOWBACK_AT_REST")
	appU := os.Getenv("SHOWBACK_TEST_APP_USER")
	if phase == "" || appU == "" || os.Getenv("SHOWBACK_TEST_CLICKHOUSE") == "" {
		t.Skip("SHOWBACK_AT_REST / SHOWBACK_TEST_APP_USER / SHOWBACK_TEST_CLICKHOUSE not set")
	}
	appP := os.Getenv("SHOWBACK_TEST_APP_PASSWORD")
	adminU, adminP := os.Getenv("SHOWBACK_TEST_ADMIN_USER"), os.Getenv("SHOWBACK_TEST_ADMIN_PASSWORD")
	const db = "showback"
	ctx := context.Background()
	admin := openAs(t, db, adminU, adminP)
	switch phase {
	case "old":
		if err := admin.conn.Exec(ctx, "DROP DATABASE IF EXISTS "+db+" SYNC"); err != nil {
			t.Fatal(err)
		}
		applyReleaseSnapshotAs(t, admin, "release-0.14.0", appU, appP, 13)
		exec(t, admin, "INSERT INTO "+db+`.price_list (price_list_id, blueprint, metric, unit, unit_price, currency, valid_from, valid_to) VALUES
		('p1','web','cpu','core-hour',0.5,'EUR','2026-01-01 00:00:00','2026-02-01 00:00:00'),
		('p2','web','cpu','core-hour',0.75,'EUR','2026-02-01 00:00:00', toDateTime('2106-02-07 06:28:15','UTC'))`)
		exec(t, admin, "SYSTEM RELOAD DICTIONARY "+db+".price_dict") // the dictionary connects as the application user, with its password
		var vals []string
		for i := 0; i < 20; i++ {
			vals = append(vals, "('old-"+twoDigits(i)+"','default','acme','web','r','cpu',2,'core-hour','2026-01-"+twoDigits(10+i)+" 10:00:00','2026-01-"+twoDigits(10+i)+" 11:00:00',{},'adapter')")
		}
		exec(t, admin, "INSERT INTO "+db+".usage_records (record_id, org, tenant, blueprint, resource_id, metric, quantity, unit, window_start, window_end, tags, source) VALUES "+strings.Join(vals, ","))
		if got := scalar(t, admin, "SELECT countIf(rated = 1) FROM "+db+".showback_records"); got != "20" {
			t.Fatalf("the old estate rated %s of 20 rows through its dictionary", got)
		}
	case "upgrade":
		n0 := scalar(t, admin, "SELECT count() FROM "+db+".usage_records")
		app := openAs(t, db, appU, appP)
		rec := &recorder{Conn: app.conn}
		app.conn = rec
		if err := app.Migrate(ctx); err != nil {
			t.Fatalf("the application user cannot start the current release on this estate: %v", err)
		}
		for _, q := range rec.sent {
			if strings.Contains(q, appP) {
				t.Errorf("a statement sent by the current release contains the password: %.60s", q)
			}
		}
		if dictionaryCount(t, admin) != "0" {
			t.Error("the dictionary is still there")
		}
		insertUsageRows(t, app, "after", 20)
		if got := scalar(t, admin, "SELECT count() FROM "+db+".showback_records"); got != scalar(t, admin, "SELECT count() FROM "+db+".usage_records") {
			t.Errorf("%s rated rows for %s usage rows (before the start: %s)", got, scalar(t, admin, "SELECT count() FROM "+db+".usage_records"), n0)
		}
		if got := scalar(t, admin, "SELECT countIf(rated = 1) FROM "+db+".showback_records WHERE record_id LIKE 'after-%'"); got != "20" {
			t.Errorf("%s of 20 new rows are priced", got)
		}
	case "fresh":
		if err := admin.conn.Exec(ctx, "DROP DATABASE IF EXISTS "+db+" SYNC"); err != nil {
			t.Fatal(err)
		}
		app := openAs(t, db, appU, appP)
		if err := app.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		if err := app.UpsertPrices(ctx, []PriceEntry{{PriceListID: "p1", Blueprint: "web", Metric: "cpu", Unit: "core-hour", UnitPrice: 0.5, Currency: "EUR", ValidFrom: day(1, 1)}}); err != nil {
			t.Fatal(err)
		}
		insertUsageRows(t, app, "fresh", 5)
		if got := scalar(t, admin, "SELECT countIf(rated = 1) FROM "+db+".showback_records"); got != "5" {
			t.Errorf("%s of 5 rows are priced", got)
		}
	default:
		t.Fatalf("unknown phase %q", phase)
	}
}

func twoDigits(n int) string {
	if n < 10 {
		return "0" + string(rune('0'+n))
	}
	return string(rune('0'+n/10)) + string(rune('0'+n%10))
}
