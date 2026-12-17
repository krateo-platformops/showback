package handlers

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/krateo-platformops/showback/internal/auth"
	"github.com/krateo-platformops/showback/internal/checker"
	"github.com/krateo-platformops/showback/internal/store"
)

var readNow = time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

func readServer(t *testing.T) (*http.ServeMux, *fakeBackend) {
	t.Helper()
	a, err := auth.New(auth.ModeEnforce, "showback", tokens, []auth.Writer{{User: "reader", Sources: []string{"ledger-reader"}}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	a.SetAdminJWT(newVerifier(t), []string{"platform-admins"})
	fb := &fakeBackend{}
	mux := http.NewServeMux()
	Routes(mux, fb, slog.New(slog.NewTextHandler(io.Discard, nil)), a, WithFreshness(checker.Config{}), func(h *handler) { h.now = func() time.Time { return readNow } })
	return mux, fb
}

// get reads as a caller with no token, unless the read is across tenants, which only the all-metrics reader may do.
func get(t *testing.T, mux *http.ServeMux, path string) *httptest.ResponseRecorder {
	t.Helper()
	tok := ""
	if !strings.Contains(path, "tenant=") || strings.Contains(path, "tenant=&") {
		tok = jwt(t, "alice", []string{"platform-admins"}, nil)
	}
	return do(mux, "GET", path, tok, "")
}

// The page reads carry no credential (like GET /v1/showback): the tenant parameter, not a token, scopes them, so it must be strict.
func TestPageReadsNeedNoTokenButAreStrict(t *testing.T) {
	mux, fb := readServer(t)
	ok := []string{
		"/v1/feeds", "/v1/feeds?tenant=acme",
		"/v1/unattributed?tenant=acme&from=2026-12-14T00:00:00Z&to=2026-12-15T00:00:00Z",
		"/v1/composition-items?tenant=acme&composition_id=c1&from=2026-12-01&to=2027-01-01",
		"/v1/resources?tenant=acme&composition_id=c1",
		"/v1/resources?tenant=acme&type=composition",
	}
	for _, p := range ok {
		if w := get(t, mux, p); w.Code != 200 {
			t.Errorf("%s: %d %s", p, w.Code, w.Body)
		}
	}
	bad := map[string]string{
		"feeds two tenants":           "/v1/feeds?tenant=acme&tenant=globex",
		"feeds unknown":               "/v1/feeds?tenant=acme&org=x",
		"unattributed no range":       "/v1/unattributed?tenant=acme",
		"unattributed two tenants":    "/v1/unattributed?tenant=acme&tenant=globex&from=2026-12-14T00:00:00Z&to=2026-12-15T00:00:00Z",
		"unattributed reversed":       "/v1/unattributed?from=2026-12-15T00:00:00Z&to=2026-12-14T00:00:00Z",
		"unattributed too wide":       "/v1/unattributed?from=2026-12-01T00:00:00Z&to=2026-12-14T00:00:00Z",
		"unattributed bad time":       "/v1/unattributed?from=yesterday&to=2026-12-14T00:00:00Z",
		"items no tenant":             "/v1/composition-items?composition_id=c1&from=2026-12-01&to=2027-01-01",
		"items no composition":        "/v1/composition-items?tenant=acme&from=2026-12-01&to=2027-01-01",
		"items two tenants":           "/v1/composition-items?tenant=acme&tenant=globex&composition_id=c1&from=2026-12-01&to=2027-01-01",
		"items two compositions":      "/v1/composition-items?tenant=acme&composition_id=c1&composition_id=c2&from=2026-12-01&to=2027-01-01",
		"items reversed":              "/v1/composition-items?tenant=acme&composition_id=c1&from=2027-01-01&to=2026-12-01",
		"items unknown":               "/v1/composition-items?tenant=acme&composition_id=c1&from=2026-12-01&to=2027-01-01&org=x",
		"resources no tenant":         "/v1/resources?composition_id=c1",
		"resources two tenants":       "/v1/resources?tenant=acme&tenant=globex&composition_id=c1",
		"resources no selector":       "/v1/resources?tenant=acme",
		"resources both selectors":    "/v1/resources?tenant=acme&composition_id=c1&type=composition",
		"resources other type":        "/v1/resources?tenant=acme&type=managed-resource",
		"resources unknown":           "/v1/resources?tenant=acme&composition_id=c1&x=1",
		"resources open and comp":     "/v1/resources?tenant=acme&open=true&composition_id=c1",
		"resources long tenant":       "/v1/resources?tenant=" + strings.Repeat("a", 300) + "&composition_id=c1",
		"resources empty tenant":      "/v1/resources?tenant=&composition_id=c1",
		"resources empty composition": "/v1/resources?tenant=acme&composition_id=",
	}
	n := len(fb.asked)
	for name, p := range bad {
		if w := get(t, mux, p); w.Code != 400 && w.Code != 401 {
			t.Errorf("%s: %d", name, w.Code)
		}
	}
	if len(fb.asked) != n {
		t.Errorf("a refused read reached the store: %v", fb.asked[n:])
	}
}

// open=true is still the ledger reader's alone (the existing contract); the composition read does not widen it.
func TestOpenResourcesStillNeedTheLedgerReader(t *testing.T) {
	mux, fb := readServer(t)
	if w := get(t, mux, "/v1/resources?tenant=acme&open=true"); w.Code != 401 {
		t.Errorf("open without a token: %d", w.Code)
	}
	if w := do(mux, "GET", "/v1/resources?tenant=acme&open=true", "tu", ""); w.Code != 403 {
		t.Errorf("open as a stranger: %d", w.Code)
	}
	if w := do(mux, "GET", "/v1/resources?tenant=acme&open=true", "tlr", ""); w.Code != 200 || fb.openTenant != "acme" {
		t.Errorf("open as the ledger reader: %d", w.Code)
	}
	// the tenant read is the pinned tenant, whatever the composition id says
	get(t, mux, "/v1/resources?tenant=acme&composition_id=c1")
	get(t, mux, "/v1/resources?tenant=acme&type=composition")
	if got := strings.Join(fb.asked, " "); got != "resources:acme:c1 compositions:acme" {
		t.Errorf("asked %q", got)
	}
}

func TestFeedsReportFreshnessWithTheCheckersLimits(t *testing.T) {
	mux, fb := readServer(t)
	fb.feedStates = []store.FeedState{
		{Feed: "compute", Tenant: "acme", LastObservedAt: readNow.Add(-2 * time.Minute), Status: "ok", FirstSeenAt: readNow.Add(-48 * time.Hour)},
		{Feed: "external", Tenant: "acme", LastObservedAt: readNow.Add(-3 * time.Hour), Status: "unauthorized", Detail: "401", FirstSeenAt: readNow.Add(-48 * time.Hour)},
		{Feed: "llm", Tenant: "acme", LastObservedAt: readNow.Add(-3 * time.Hour), Status: "ok", FirstSeenAt: readNow.Add(-48 * time.Hour)},
		{Feed: "external", Tenant: "new", LastObservedAt: time.Unix(0, 0), Status: "never_observed", FirstSeenAt: readNow.Add(-time.Hour)},
		{Feed: "compute", Tenant: "new", LastObservedAt: time.Unix(0, 0), Status: "never_observed", FirstSeenAt: readNow.Add(-time.Minute)},
	}
	w := get(t, mux, "/v1/feeds?tenant=acme")
	var body struct{ Items []feedItem }
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || len(body.Items) != 5 {
		t.Fatalf("%v %s", err, w.Body)
	}
	if fb.asked[0] != "feeds:acme" {
		t.Errorf("asked %v", fb.asked)
	}
	type v struct {
		stale bool
		class string
		never bool
	}
	want := []v{{false, "", false}, {true, "unauthorized", false}, {true, "silent", false}, {true, "never_observed", true}, {false, "", true}}
	for i, it := range body.Items {
		if it.Stale != want[i].stale || it.Class != want[i].class || (it.LastObservedAt == nil) != want[i].never {
			t.Errorf("item %d: %+v, want %+v", i, it, want[i])
		}
	}
	if body.Items[1].Detail != "401" || body.Items[0].LimitSeconds != 900 || body.Items[0].AgeSeconds != 120 {
		t.Errorf("detail and limits: %+v", body.Items[:2])
	}
	// no tenant: every tenant
	if get(t, mux, "/v1/feeds"); fb.asked[len(fb.asked)-1] != "feeds:" {
		t.Errorf("asked %v", fb.asked)
	}
}

// A feed of a retired tenant (absent from the latest roster) is reported not stale, and flagged retired, however old it is.
func TestFeedsReportRetiredTenantsNotStale(t *testing.T) {
	mux, fb := readServer(t)
	fb.feedStates = []store.FeedState{
		{Feed: "compute", Tenant: "gone", LastObservedAt: readNow.Add(-72 * time.Hour), Status: "ok", FirstSeenAt: readNow.Add(-96 * time.Hour), Retired: true},
		{Feed: "compute", Tenant: "alive", LastObservedAt: readNow.Add(-72 * time.Hour), Status: "ok", FirstSeenAt: readNow.Add(-96 * time.Hour)},
	}
	w := get(t, mux, "/v1/feeds")
	var body struct{ Items []feedItem }
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || len(body.Items) != 2 {
		t.Fatalf("%v %s", err, w.Body)
	}
	if g, a := body.Items[0], body.Items[1]; g.Stale || !g.Retired || g.Class != "" || !a.Stale || a.Retired {
		t.Errorf("gone %+v, alive %+v", g, a)
	}
}

func TestReadsShapeTheStoreAnswer(t *testing.T) {
	mux, fb := readServer(t)
	cost, price := 20.0, 0.5
	fb.items = []store.CompositionItem{{Blueprint: "web-app", Metric: "storage.gib", Class: "ssd", Unit: "gib", Currency: "USD", Status: "priced", Quantity: 40, Cost: &cost, UnitPrice: &price},
		{Blueprint: "web-app", Metric: "bucket.count", Status: "unpriced", Quantity: 1}}
	w := get(t, mux, "/v1/composition-items?tenant=acme&composition_id=c1&from=2026-12-01&to=2027-01-01")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"unitPrice":0.5`) || !strings.Contains(w.Body.String(), `"cost":null`) {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	if fb.asked[0] != "items:acme:c1:2026-12-01:2027-01-01" {
		t.Errorf("asked %v", fb.asked)
	}
	fb.unattrib = []store.UnattributedRow{{Feed: "compute", Tenant: "acme", Metric: "compute.cpu", Observed: 5, Attributed: 2, Unattributed: 3}}
	w = get(t, mux, "/v1/unattributed?from=2026-12-14T00:00:00Z&to=2026-12-15T00:00:00Z")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"unattributed":3`) || fb.asked[1] != "unattributed::2026-12-14T00:00:00Z:2026-12-15T00:00:00Z" {
		t.Errorf("%d %s %v", w.Code, w.Body, fb.asked)
	}
	// an empty answer is an empty list, never null
	fb.resources = nil
	if w := get(t, mux, "/v1/resources?tenant=acme&composition_id=c1"); !strings.Contains(w.Body.String(), `"items":[]`) {
		t.Errorf("%s", w.Body)
	}
}
