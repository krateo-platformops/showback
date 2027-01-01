package handlers

import (
	"bytes"
	"context"
	"encoding/base64"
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

type coverageAsk struct {
	tenant   string
	from, to time.Time
}

type fakeBackend struct {
	inserted, upserted, rerated, remetered int
	sums                                   []store.SumParams
	observedSums                           []store.ObservedSumParams
	rawMonths                              int
	sumErr                                 error
	revisions                              []store.ResourceRevision
	revisionSource                         string
	observed                               []store.Observed
	heartbeats                             []store.Heartbeat
	rosters                                []store.Roster
	open                                   []store.ResourceRevision
	openTenant                             string
	// page reads: what was asked, and what to answer
	asked         []string
	resources     []store.ResourceRevision
	items         []store.CompositionItem
	rows          []store.ShowbackRow
	ledgerReads   int
	ledgerErr     error
	feedStates    []store.FeedState
	unattrib      []store.UnattributedRow
	util          []store.UtilItem
	utilAsked     []store.UtilParams
	coverage      []store.CoverageCount
	coverageErr   error
	coverageAsked []coverageAsk
	// one-minute samples
	samplesDays int
	samples     []store.Sample
	hasSamples  bool
	rollupAsked []store.UtilParams
	// showback reads over tags
	catalogQuery *store.QueryParams
	tagQuery     *store.QueryParams
	plainQuery   *store.QueryParams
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
func (f *fakeBackend) TagCatalog(_ context.Context, q store.QueryParams) ([]store.TagCatalogEntry, error) {
	f.catalogQuery = &q
	return nil, nil
}
func (f *fakeBackend) QueryShowbackTags(_ context.Context, q store.QueryParams) ([]store.ShowbackRow, error) {
	f.tagQuery = &q
	return f.rows, nil
}

func (f *fakeBackend) QueryShowback(_ context.Context, q store.QueryParams) ([]store.ShowbackRow, error) {
	f.plainQuery = &q
	return f.rows, nil
}
func (f *fakeBackend) RawMonths() int                                     { return f.rawMonths }
func (f *fakeBackend) Rerate(context.Context, time.Time, time.Time) error { f.rerated++; return nil }
func (f *fakeBackend) UsageSum(_ context.Context, p store.SumParams) (store.SumResult, error) {
	f.sums = append(f.sums, p)
	return store.SumResult{Tenant: p.Tenant, Metric: p.Metric, Source: p.Source, From: p.From, To: p.To, Quantity: 1.5, Unit: "usd", Records: 3}, f.sumErr
}

func (f *fakeBackend) ObservedSum(_ context.Context, p store.ObservedSumParams) (store.ObservedSumResult, error) {
	f.observedSums = append(f.observedSums, p)
	return store.ObservedSumResult{Tenant: p.Tenant, Metric: p.Metric, Feed: p.Feed, From: p.From, To: p.To, Quantity: 2, Unit: "requests", Rows: 4}, f.sumErr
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
func (f *fakeBackend) LedgerMetrics(context.Context) (map[string]bool, error) {
	f.ledgerReads++
	return map[string]bool{"storage.gib": true}, f.ledgerErr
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
func (f *fakeBackend) Utilization(_ context.Context, p store.UtilParams) ([]store.UtilItem, error) {
	f.utilAsked = append(f.utilAsked, p)
	return f.util, nil
}
func (f *fakeBackend) UseNotMeasured(context.Context, string, time.Time, time.Time) (map[string]int64, error) {
	return nil, nil
}
func (f *fakeBackend) CoverageWindows(_ context.Context, tenant string, from, to time.Time) ([]store.CoverageCount, error) {
	f.coverageAsked = append(f.coverageAsked, coverageAsk{tenant, from, to})
	return f.coverage, f.coverageErr
}
func (f *fakeBackend) InsertObserved(_ context.Context, r []store.Observed, _ string) error {
	f.observed = append(f.observed, r...)
	return nil
}
func (f *fakeBackend) RecordHeartbeat(_ context.Context, h store.Heartbeat) error {
	f.heartbeats = append(f.heartbeats, h)
	return nil
}

func (f *fakeBackend) RecordRoster(_ context.Context, r store.Roster) error {
	f.rosters = append(f.rosters, r)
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
	a.SetAdminJWT(newVerifier(t), []string{"platform-admins"})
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

// A read that names no tenant reads every tenant (the price list belongs to none): it needs the signed-in user's JWT, verified against the
// issuer's key, with an admin group. A read that names exactly one tenant needs no token (the tenant RESTAction guard pins it).
func TestCrossTenantReadsNeedAnAdminJWT(t *testing.T) {
	const rng = "from=2026-12-14T00:00:00Z&to=2026-12-15T00:00:00Z"
	cross := []string{"/v1/showback", "/v1/showback?granularity=monthly", "/v1/showback?tenant=", "/v1/tags", "/v1/showback?tag=a:b", "/v1/showback?tagKey=a&tagKey=b", "/v1/pricelists", "/v1/feeds", "/v1/unattributed?" + rng, "/v1/unattributed?tenant=&" + rng}
	pinned := []string{"/v1/showback?tenant=acme", "/v1/showback?tenant=acme&tagKey=composition_id", "/v1/tags?tenant=acme", "/v1/showback?tenant=acme&tag=a:b&tagKey=c&tagKey=d", "/v1/feeds?tenant=acme", "/v1/unattributed?tenant=acme&" + rng}
	mux, fb := server(t, auth.ModeEnforce, tokens)
	admin := jwt(t, "alice", []string{"staff", "platform-admins"}, nil)
	user := jwt(t, "bob", []string{"staff"}, nil)
	snowplow := jwt(t, "system:serviceaccount:krateo-system:snowplow", []string{"system:serviceaccounts"}, nil) // valid, but not an end user
	service := jwt(t, "authn", []string{"platform-admins"}, map[string]any{"principal": "service"})             // authn's own token to snowplow, even with admin groups
	noPrincipal := jwt(t, "alice", []string{"platform-admins"}, map[string]any{"principal": nil})               // a token from an authn that issues none
	delegated := jwt(t, "alice", []string{"platform-admins"}, map[string]any{"act": map[string]any{"sub": "agent-1"}})
	invalid := map[string]string{
		"garbage":        "nope",
		"wrong issuer":   jwt(t, "alice", []string{"platform-admins"}, map[string]any{"iss": "https://elsewhere.test"}),
		"wrong audience": jwt(t, "alice", []string{"platform-admins"}, map[string]any{"aud": []string{"other"}}),
		"expired":        jwt(t, "alice", []string{"platform-admins"}, map[string]any{"exp": time.Now().Add(-time.Hour).Unix()}),
		"alg none":       "eyJhbGciOiJub25lIiwidHlwIjoiSldUIn0." + b64(`{"iss":"https://issuer.test","aud":"showback","exp":9999999999,"groups":["platform-admins"]}`) + ".",
		"a service-account token (TokenReview audience, not a JWT of the issuer)": "tc",
	}
	for _, p := range cross {
		if w := do(mux, "GET", p, "", ""); w.Code != 401 || !strings.Contains(w.Body.String(), "name exactly one tenant") || w.Header().Get("WWW-Authenticate") == "" {
			t.Errorf("%s without a token: %d %s", p, w.Code, w.Body)
		}
		for name, tok := range invalid {
			if w := do(mux, "GET", p, tok, ""); w.Code != 401 {
				t.Errorf("%s with %s: %d", p, name, w.Code)
			}
		}
		for name, tok := range map[string]string{"a non-admin user": user, "snowplow's own service identity": snowplow, "principal service with admin groups": service,
			"principal absent": noPrincipal, "a delegated token (act)": delegated} {
			if w := do(mux, "GET", p, tok, ""); w.Code != 403 {
				t.Errorf("%s as %s: %d", p, name, w.Code)
			}
		}
		if w := do(mux, "GET", p, admin, ""); w.Code != 200 {
			t.Errorf("%s as an admin: %d %s", p, w.Code, w.Body)
		}
	}
	n := len(fb.asked)
	for _, p := range pinned {
		if w := do(mux, "GET", p, "", ""); w.Code != 200 {
			t.Errorf("%s without a token, one tenant: %d %s", p, w.Code, w.Body)
		}
		// a token is neither needed nor looked at when one tenant is named
		if w := do(mux, "GET", p, "nope", ""); w.Code != 200 {
			t.Errorf("%s with a junk token, one tenant: %d", p, w.Code)
		}
	}
	if len(fb.asked) == n {
		t.Error("the pinned reads did not reach the store")
	}
	// Two tenants are never one: refused before any store call, with or without a token.
	n = len(fb.asked)
	for _, p := range []string{"/v1/showback?tenant=acme&tenant=globex", "/v1/feeds?tenant=acme&tenant=globex", "/v1/unattributed?tenant=acme&tenant=globex&" + rng} {
		for _, tok := range []string{"", admin} {
			if w := do(mux, "GET", p, tok, ""); w.Code != 400 {
				t.Errorf("%s: %d", p, w.Code)
			}
		}
	}
	if len(fb.asked) != n {
		t.Errorf("a refused read reached the store: %v", fb.asked[n:])
	}
	for _, p := range []string{"/healthz", "/readyz"} {
		if w := do(mux, "GET", p, "", ""); w.Code != 200 {
			t.Errorf("GET %s without a token: %d", p, w.Code)
		}
	}
	// A JWT is not a writer's token: the TokenReview paths do not accept it.
	if w := do(mux, "POST", "/v1/usage", admin, usage("cmp-usage-collector")); w.Code != 401 {
		t.Errorf("an admin JWT on a write: %d", w.Code)
	}
	// PLANTED CONTROLS. Mode off (tests only) checks nothing; and with no JWT verification configured nobody reads across tenants, admin token or not.
	off, _ := server(t, auth.ModeOff, nil)
	for _, p := range cross {
		if w := do(off, "GET", p, "", ""); w.Code != 200 {
			t.Errorf("mode off %s: %d", p, w.Code)
		}
	}
	a2, _ := auth.New(auth.ModeEnforce, "showback", tokens, nil, 0)
	mux2 := http.NewServeMux()
	Routes(mux2, &fakeBackend{}, slog.New(slog.NewTextHandler(io.Discard, nil)), a2)
	if w := do(mux2, "GET", "/v1/showback", admin, ""); w.Code != 401 {
		t.Errorf("no verification configured: %d", w.Code)
	}
	if w := do(mux2, "GET", "/v1/showback?tenant=acme", "", ""); w.Code != 200 {
		t.Errorf("one tenant still reads: %d", w.Code)
	}
	if w := do(mux, "GET", "/v1/resources?type=composition", admin, ""); w.Code != 400 {
		t.Errorf("composition list names a tenant: %d", w.Code)
	}
}

func b64(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }

// The user's JWT is valid at snowplow until it expires: no log line and no response of a refused request carries it, nor any part of it.
func TestRefusedReadsNeverLogOrEchoTheToken(t *testing.T) {
	a, err := auth.New(auth.ModeEnforce, "showback", tokens, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	a.SetAdminJWT(newVerifier(t), []string{"platform-admins"})
	var logs bytes.Buffer
	mux := http.NewServeMux()
	Routes(mux, &fakeBackend{}, slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})), a)
	toks := []string{
		jwt(t, "bob", []string{"staff"}, nil), // 403
		jwt(t, "alice", []string{"platform-admins"}, map[string]any{"exp": time.Now().Add(-time.Hour).Unix()}), // 401, expired
		jwt(t, "alice", []string{"platform-admins"}, map[string]any{"iss": "https://elsewhere.test"}),          // 401
		jwt(t, "alice", []string{"platform-admins"}, nil) + "x",                                                // 401, bad signature
	}
	for _, tok := range toks {
		for _, p := range []string{"/v1/showback", "/v1/feeds", "/v1/pricelists"} {
			w := do(mux, "GET", p, tok, "")
			if w.Code != 401 && w.Code != 403 {
				t.Fatalf("%s: %d", p, w.Code)
			}
			for _, seg := range strings.Split(tok, ".") {
				if len(seg) > 8 && (strings.Contains(w.Body.String(), seg) || strings.Contains(w.Header().Get("WWW-Authenticate"), seg)) {
					t.Errorf("the response carries token material: %s", w.Body)
				}
			}
		}
		for _, seg := range strings.Split(tok, ".") {
			if len(seg) > 8 && strings.Contains(logs.String(), seg) {
				t.Errorf("a log line carries token material (%.12s...)", seg)
			}
		}
	}
	if !strings.Contains(logs.String(), "cross-tenant read") {
		t.Error("the refusals are not logged at all (this test would prove nothing)")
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

func (f *fakeBackend) SamplesEnabled() bool { return f.samplesDays > 0 }
func (f *fakeBackend) SamplesDays() int     { return f.samplesDays }
func (f *fakeBackend) InsertSamples(_ context.Context, r []store.Sample) error {
	f.samples = append(f.samples, r...)
	return nil
}
func (f *fakeBackend) HasSamples(context.Context, string, time.Time, time.Time) (bool, error) {
	return f.hasSamples, nil
}
func (f *fakeBackend) UtilizationRollup(_ context.Context, p store.UtilParams) ([]store.UtilItem, error) {
	f.rollupAsked = append(f.rollupAsked, p)
	return f.util, nil
}
