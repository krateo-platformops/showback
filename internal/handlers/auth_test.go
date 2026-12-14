package handlers

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/krateo-platformops/showback/internal/auth"
	"github.com/krateo-platformops/showback/internal/store"
)

type fakeBackend struct {
	inserted, upserted, rerated, remetered int
	sums                                   []store.SumParams
	rawMonths                              int
	sumErr                                 error
	revisions                              []store.ResourceRevision
	revisionSource                         string
	observed                               []store.Observed
	heartbeats                             []store.Heartbeat
	open                                   []store.ResourceRevision
	openTenant                             string
	// page reads: what was asked, and what to answer
	asked      []string
	resources  []store.ResourceRevision
	items      []store.CompositionItem
	feedStates []store.FeedState
	unattrib   []store.UnattributedRow
}

func (f *fakeBackend) Ping(context.Context) error { return nil }
func (f *fakeBackend) InsertUsage(_ context.Context, r []store.UsageRecord) error {
	f.inserted += len(r)
	return nil
}
func (f *fakeBackend) UpsertPrices(_ context.Context, e []store.PriceEntry) error {
	f.upserted += len(e)
	return nil
}
func (f *fakeBackend) ListPrices(context.Context) ([]store.PriceEntry, error) { return nil, nil }
func (f *fakeBackend) QueryShowback(context.Context, store.QueryParams) ([]store.ShowbackRow, error) {
	return nil, nil
}
func (f *fakeBackend) RawMonths() int                                     { return f.rawMonths }
func (f *fakeBackend) Rerate(context.Context, time.Time, time.Time) error { f.rerated++; return nil }
func (f *fakeBackend) UsageSum(_ context.Context, p store.SumParams) (store.SumResult, error) {
	f.sums = append(f.sums, p)
	return store.SumResult{Tenant: p.Tenant, Metric: p.Metric, Source: p.Source, From: p.From, To: p.To, Quantity: 1.5, Unit: "usd", Records: 3}, f.sumErr
}

func (f *fakeBackend) Remeter(context.Context, time.Time, time.Time) (store.DeriveResult, error) {
	f.remetered++
	return store.DeriveResult{Written: 7}, nil
}
func (f *fakeBackend) InsertRevisions(_ context.Context, r []store.ResourceRevision, source string) error {
	f.revisions, f.revisionSource = append(f.revisions, r...), source
	return nil
}
func (f *fakeBackend) OpenRevisions(_ context.Context, tenant string) ([]store.ResourceRevision, error) {
	f.openTenant = tenant
	return f.open, nil
}
func (f *fakeBackend) CompositionResources(_ context.Context, tenant, id string) ([]store.ResourceRevision, error) {
	f.asked = append(f.asked, "resources:"+tenant+":"+id)
	return f.resources, nil
}
func (f *fakeBackend) Compositions(_ context.Context, tenant string) ([]store.ResourceRevision, error) {
	f.asked = append(f.asked, "compositions:"+tenant)
	return f.resources, nil
}
func (f *fakeBackend) CompositionItems(_ context.Context, tenant, id string, from, to time.Time) ([]store.CompositionItem, error) {
	f.asked = append(f.asked, "items:"+tenant+":"+id+":"+from.Format("2006-01-02")+":"+to.Format("2006-01-02"))
	return f.items, nil
}
func (f *fakeBackend) FeedStatesOf(_ context.Context, tenant string) ([]store.FeedState, error) {
	f.asked = append(f.asked, "feeds:"+tenant)
	return f.feedStates, nil
}
func (f *fakeBackend) UnattributedOf(_ context.Context, tenant string, from, to time.Time) ([]store.UnattributedRow, error) {
	f.asked = append(f.asked, "unattributed:"+tenant+":"+from.Format(time.RFC3339)+":"+to.Format(time.RFC3339))
	return f.unattrib, nil
}
func (f *fakeBackend) InsertObserved(_ context.Context, r []store.Observed, _ string) error {
	f.observed = append(f.observed, r...)
	return nil
}
func (f *fakeBackend) RecordHeartbeat(_ context.Context, h store.Heartbeat) error {
	f.heartbeats = append(f.heartbeats, h)
	return nil
}

type reviewer map[string]string

func (r reviewer) Review(_ context.Context, token, _ string) (string, error) {
	if u, ok := r[token]; ok {
		return u, nil
	}
	return "", auth.ErrUnauthenticated
}

type downReviewer struct{}

func (downReviewer) Review(context.Context, string, string) (string, error) {
	return "", auth.ErrUnavailable
}

const rec = `{"org":"o","tenant":"t","blueprint":"b","metric":"m","quantity":1,"unit":"u","windowStart":"2026-01-01T00:00:00Z","windowEnd":"2026-01-01T01:00:00Z"`

func usage(sources ...string) string {
	var parts []string
	for _, s := range sources {
		if s == "" {
			parts = append(parts, rec+"}")
		} else {
			parts = append(parts, rec+`,"source":"`+s+`"}`)
		}
	}
	return "[" + strings.Join(parts, ",") + "]"
}

const price = `{"priceListId":"p","blueprint":"b","metric":"m","unit":"u","unitPrice":0.05,"validFrom":"2026-01-01T00:00:00Z"}`

func server(t *testing.T, mode auth.Mode, rv auth.Reviewer) (*http.ServeMux, *fakeBackend) {
	t.Helper()
	a, err := auth.New(mode, "showback", rv, []auth.Writer{
		{User: "collector", Sources: []string{"cmp-usage-collector"}},
		{User: "meter", Sources: []string{"host-meter", "other"}},
		{User: "legacy", Sources: []string{"adapter"}},
		{User: "reader", Sources: []string{"ledger-reader"}},
		{User: "root", Admin: true},
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.SetReaders([]auth.Reader{
		{User: "reaper", Metrics: []string{"llm_cost_usd"}},
		{User: "analyst", Metrics: []string{"*"}},
	}); err != nil {
		t.Fatal(err)
	}
	fb := &fakeBackend{}
	mux := http.NewServeMux()
	Routes(mux, fb, slog.New(slog.NewTextHandler(io.Discard, nil)), a)
	return mux, fb
}

func do(mux *http.ServeMux, method, path, token, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, bytes.NewBufferString(body))
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	return w
}

var tokens = reviewer{"treaper": "reaper", "tanalyst": "analyst", "tc": "collector", "tm": "meter", "tl": "legacy", "tr": "root", "tu": "stranger", "tlr": "reader"}

func TestNoTokenOrBadTokenIs401OnEveryWriteEndpoint(t *testing.T) {
	mux, fb := server(t, auth.ModeEnforce, tokens)
	writes := []struct{ method, path, body string }{
		{"POST", "/v1/usage", usage("cmp-usage-collector")},
		{"POST", "/v1/pricelists", price},
		{"POST", "/v1/admin/rerate?from=2026-01-01&to=2026-01-02", ""},
	}
	for _, e := range writes {
		for name, tok := range map[string]string{"none": "", "invalid": "nope"} {
			if w := do(mux, e.method, e.path, tok, e.body); w.Code != 401 {
				t.Errorf("%s %s (%s token): %d", e.method, e.path, name, w.Code)
			}
		}
	}
	// A non-Bearer scheme is no token.
	r := httptest.NewRequest("POST", "/v1/usage", strings.NewReader(usage("cmp-usage-collector")))
	r.Header.Set("Authorization", "Basic dGVzdDp0ZXN0")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	if w.Code != 401 {
		t.Errorf("basic: %d", w.Code)
	}
	if fb.inserted+fb.upserted+fb.rerated != 0 {
		t.Error("nothing may be written without a token")
	}
}

func TestUsageSourceAuthorization(t *testing.T) {
	mux, fb := server(t, auth.ModeEnforce, tokens)

	if w := do(mux, "POST", "/v1/usage", "tc", usage("cmp-usage-collector", "cmp-usage-collector")); w.Code != 202 {
		t.Fatalf("own source: %d %s", w.Code, w.Body)
	}
	if fb.inserted != 2 {
		t.Fatalf("inserted %d", fb.inserted)
	}

	w := do(mux, "POST", "/v1/usage", "tc", usage("host-meter"))
	if w.Code != 403 || !strings.Contains(w.Body.String(), "host-meter") {
		t.Errorf("wrong source: %d %s", w.Code, w.Body)
	}

	// Mixed batch: one bad record refuses the whole batch, and nothing is stored. The message
	// names the FIRST offending source.
	fb.inserted = 0
	w = do(mux, "POST", "/v1/usage", "tm", usage("host-meter", "other", "otel", "forged"))
	if w.Code != 403 || !strings.Contains(w.Body.String(), "otel") || strings.Contains(w.Body.String(), "forged") {
		t.Errorf("mixed batch: %d %s", w.Code, w.Body)
	}
	if fb.inserted != 0 {
		t.Errorf("a refused batch stored %d records", fb.inserted)
	}
	if w := do(mux, "POST", "/v1/usage", "tm", usage("host-meter", "other")); w.Code != 202 {
		t.Errorf("all allowed: %d %s", w.Code, w.Body)
	}

	// Authenticated but not in the map, and admin-only entries have no source.
	for _, tok := range []string{"tu", "tr"} {
		if w := do(mux, "POST", "/v1/usage", tok, usage("cmp-usage-collector")); w.Code != 403 {
			t.Errorf("token %s: %d", tok, w.Code)
		}
	}
}

func TestDefaultSourceIsChecked(t *testing.T) {
	mux, fb := server(t, auth.ModeEnforce, tokens)
	// A record without a source is stored as "adapter": a caller not allowed "adapter" cannot use it.
	w := do(mux, "POST", "/v1/usage", "tc", usage(""))
	if w.Code != 403 || !strings.Contains(w.Body.String(), "adapter") {
		t.Errorf("default source for a collector: %d %s", w.Code, w.Body)
	}
	// ... also inside a batch of otherwise allowed records.
	if w := do(mux, "POST", "/v1/usage", "tc", usage("cmp-usage-collector", "")); w.Code != 403 {
		t.Errorf("default inside a batch: %d", w.Code)
	}
	if fb.inserted != 0 {
		t.Error("stored despite refusal")
	}
	// A caller explicitly allowed "adapter" may omit it.
	if w := do(mux, "POST", "/v1/usage", "tl", usage("")); w.Code != 202 {
		t.Errorf("allowed default: %d %s", w.Code, w.Body)
	}
}

func TestAdminEndpoints(t *testing.T) {
	mux, fb := server(t, auth.ModeEnforce, tokens)
	rerate := "/v1/admin/rerate?from=2026-01-01&to=2026-01-02"
	for _, tok := range []string{"tc", "tm", "tu"} {
		if w := do(mux, "POST", rerate, tok, ""); w.Code != 403 {
			t.Errorf("rerate by non-admin %s: %d", tok, w.Code)
		}
		if w := do(mux, "POST", "/v1/pricelists", tok, price); w.Code != 403 {
			t.Errorf("pricelists by non-admin %s: %d", tok, w.Code)
		}
	}
	if fb.rerated+fb.upserted != 0 {
		t.Error("a non-admin changed state")
	}
	if w := do(mux, "POST", rerate, "tr", ""); w.Code != 202 {
		t.Errorf("rerate by admin: %d %s", w.Code, w.Body)
	}
	if w := do(mux, "POST", "/v1/pricelists", "tr", price); w.Code != 202 {
		t.Errorf("pricelists by admin: %d %s", w.Code, w.Body)
	}
}

func TestReadEndpointsAreUnchanged(t *testing.T) {
	mux, _ := server(t, auth.ModeEnforce, tokens)
	for _, p := range []string{"/v1/pricelists", "/v1/showback", "/healthz", "/readyz"} {
		if w := do(mux, "GET", p, "", ""); w.Code != 200 {
			t.Errorf("GET %s without a token: %d", p, w.Code)
		}
	}
}

func TestTokenReviewOutageIs503NotAVerdict(t *testing.T) {
	mux, _ := server(t, auth.ModeEnforce, downReviewer{})
	if w := do(mux, "POST", "/v1/usage", "x", usage("a")); w.Code != 503 {
		t.Errorf("%d", w.Code)
	}
}

func TestModeOffIsTheLegacyPath(t *testing.T) {
	mux, fb := server(t, auth.ModeOff, nil)
	if w := do(mux, "POST", "/v1/usage", "", usage("", "anything")); w.Code != 202 {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	if w := do(mux, "POST", "/v1/admin/rerate?from=2026-01-01&to=2026-01-02", "", ""); w.Code != 202 {
		t.Errorf("%d", w.Code)
	}
	if fb.inserted != 2 || fb.rerated != 1 {
		t.Errorf("%+v", fb)
	}
}

func TestNilAuthenticatorFailsClosed(t *testing.T) {
	mux := http.NewServeMux()
	Routes(mux, &fakeBackend{}, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	if w := do(mux, "POST", "/v1/usage", "", usage("a")); w.Code != 503 {
		t.Errorf("%d", w.Code)
	}
}

func TestTokenIsNeverInTheResponseOrLog(t *testing.T) {
	var logs bytes.Buffer
	a, _ := auth.New(auth.ModeEnforce, "showback", tokens, []auth.Writer{{User: "collector", Sources: []string{"x"}}}, 0)
	mux := http.NewServeMux()
	Routes(mux, &fakeBackend{}, slog.New(slog.NewTextHandler(&logs, nil)), a)
	reviewerSecret := "SECRET-TOKEN-VALUE"
	tokens[reviewerSecret] = "collector"
	defer delete(tokens, reviewerSecret)
	for _, tok := range []string{reviewerSecret, reviewerSecret + "-bad"} {
		w := do(mux, "POST", "/v1/usage", tok, usage("y"))
		if strings.Contains(w.Body.String(), "SECRET-TOKEN") {
			t.Error("token echoed in the response")
		}
	}
	if strings.Contains(logs.String(), "SECRET-TOKEN") {
		t.Error("token written to the log")
	}
}

func TestRerateRefusesWindowsOlderThanRawRetention(t *testing.T) {
	mux, fb := server(t, auth.ModeEnforce, tokens)
	fb.rawMonths = 13
	day := func(months int) string { return time.Now().UTC().AddDate(0, -months, 0).Format("2006-01-02") }
	to := time.Now().UTC().Format("2006-01-02")

	w := do(mux, "POST", "/v1/admin/rerate?from="+day(14)+"&to="+to, "tr", "")
	if w.Code != 400 || !strings.Contains(w.Body.String(), "raw retention of 13 months") {
		t.Errorf("a window starting before the retention: %d %s", w.Code, w.Body)
	}
	if fb.rerated != 0 {
		t.Error("nothing may be re-rated for a refused window")
	}
	if w := do(mux, "POST", "/v1/admin/rerate?from="+day(12)+"&to="+to, "tr", ""); w.Code != 202 {
		t.Errorf("a window inside the retention: %d %s", w.Code, w.Body)
	}
	// 0 keeps raw forever: nothing is too old.
	fb.rawMonths = 0
	if w := do(mux, "POST", "/v1/admin/rerate?from=2001-01-01&to="+to, "tr", ""); w.Code != 202 {
		t.Errorf("retention 0: %d %s", w.Code, w.Body)
	}
}
