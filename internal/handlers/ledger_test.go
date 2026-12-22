package handlers

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/krateo-platformops/showback/internal/auth"
	"github.com/krateo-platformops/showback/internal/store"
)

const revision = `{"tenant":"acme","composition_id":"c1","resource_id":"r1","type":"managed-resource","blueprint":"web-app","blueprint_version":"0.1.0",` +
	`"metric":"repo.count","attributes":{"name":"x"},"quantity":1,"unit":"repo","started_at":"2026-12-01T10:20:00Z","revision_start":"2026-12-01T10:20:00Z",` +
	`"ended_at":null,"ended_estimated":false}`

func TestLedgerWritesNeedTheLedgerReaderSource(t *testing.T) {
	mux, fb := server(t, auth.ModeEnforce, tokens)
	posts := []struct{ path, body string }{
		{"/v1/resources", `{"revisions":[` + revision + `]}`},
		{"/v1/observed", `{"rows":[{"feed":"compute","tenant":"acme","metric":"compute.cpu","window_start":"2026-12-01T10:00:00Z","window_end":"2026-12-01T10:05:00Z","quantity":2,"unit":"core"}]}`},
		{"/v1/heartbeat", `{"feed":"compute","tenant":"acme","observed_at":"2026-12-01T10:05:00Z","status":"ok"}`},
		{"/v1/roster", `{"observed_at":"2026-12-01T10:05:00Z","tenants":["acme"]}`},
	}
	for _, p := range posts {
		if w := do(mux, "POST", p.path, "", p.body); w.Code != 401 {
			t.Errorf("%s without a token: %d", p.path, w.Code)
		}
		// A writer of another source, an admin without the source, and a stranger are refused.
		for _, tok := range []string{"tc", "tm", "tr", "tu"} {
			if w := do(mux, "POST", p.path, tok, p.body); w.Code != 403 {
				t.Errorf("%s as %s: %d", p.path, tok, w.Code)
			}
		}
		if w := do(mux, "POST", p.path, "tlr", p.body); w.Code != 202 {
			t.Errorf("%s as the ledger reader: %d %s", p.path, w.Code, w.Body)
		}
	}
	if len(fb.revisions) != 1 || fb.revisionSource != "ledger-reader" || len(fb.observed) != 1 || len(fb.heartbeats) != 1 || len(fb.rosters) != 1 {
		t.Errorf("stored %d revisions (%s), %d observed, %d heartbeats", len(fb.revisions), fb.revisionSource, len(fb.observed), len(fb.heartbeats))
	}
	if r := fb.revisions[0]; r.Org != "default" || r.CompositionID != "c1" || r.EndedAt != nil || r.Attributes["name"] != "x" {
		t.Errorf("revision %+v", r)
	}
}

func TestLedgerPayloadsAreStrict(t *testing.T) {
	mux, fb := server(t, auth.ModeEnforce, tokens)
	bad := map[string]struct{ path, body string }{
		"unknown field":        {"/v1/resources", `{"revisions":[` + strings.Replace(revision, `"unit":"repo"`, `"unit":"repo","extra":1`, 1) + `]}`},
		"unknown wrapper key":  {"/v1/resources", `{"revisions":[` + revision + `],"x":1}`},
		"empty":                {"/v1/resources", `{"revisions":[]}`},
		"bad type":             {"/v1/resources", `{"revisions":[` + strings.Replace(revision, `"managed-resource"`, `"vm"`, 1) + `]}`},
		"composition metric":   {"/v1/resources", `{"revisions":[` + strings.Replace(revision, `"type":"managed-resource"`, `"type":"composition"`, 1) + `]}`},
		"no start":             {"/v1/resources", `{"revisions":[` + strings.Replace(revision, `"started_at":"2026-12-01T10:20:00Z",`, ``, 1) + `]}`},
		"end before start":     {"/v1/resources", `{"revisions":[` + strings.Replace(revision, `"ended_at":null`, `"ended_at":"2026-12-01T10:00:00Z"`, 1) + `]}`},
		"negative quantity":    {"/v1/resources", `{"revisions":[` + strings.Replace(revision, `"quantity":1`, `"quantity":-1`, 1) + `]}`},
		"observed bad feed":    {"/v1/observed", `{"rows":[{"feed":"x","tenant":"a","metric":"m","window_start":"2026-12-01T10:00:00Z","window_end":"2026-12-01T10:05:00Z","quantity":1,"unit":"u"}]}`},
		"observed empty win":   {"/v1/observed", `{"rows":[{"feed":"llm","tenant":"a","metric":"m","window_start":"2026-12-01T10:00:00Z","window_end":"2026-12-01T10:00:00Z","quantity":1,"unit":"u"}]}`},
		"heartbeat bad status": {"/v1/heartbeat", `{"feed":"compute","tenant":"a","observed_at":"2026-12-01T10:05:00Z","status":"fine"}`},
		"heartbeat no time":    {"/v1/heartbeat", `{"feed":"compute","tenant":"a","status":"ok"}`},
		"heartbeat unknown":    {"/v1/heartbeat", `{"feed":"compute","tenant":"a","observed_at":"2026-12-01T10:05:00Z","status":"ok","x":1}`},
		"roster no time":       {"/v1/roster", `{"tenants":["a"]}`},
		"roster no tenants":    {"/v1/roster", `{"observed_at":"2026-12-01T10:05:00Z"}`},
		"roster empty name":    {"/v1/roster", `{"observed_at":"2026-12-01T10:05:00Z","tenants":[""]}`},
		"roster duplicate":     {"/v1/roster", `{"observed_at":"2026-12-01T10:05:00Z","tenants":["a","a"]}`},
		"roster unknown":       {"/v1/roster", `{"observed_at":"2026-12-01T10:05:00Z","tenants":["a"],"x":1}`},
		"trailing content":     {"/v1/heartbeat", `{"feed":"compute","tenant":"a","observed_at":"2026-12-01T10:05:00Z","status":"ok"} {}`},
	}
	for name, c := range bad {
		if w := do(mux, "POST", c.path, "tlr", c.body); w.Code != 400 {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	if len(fb.revisions)+len(fb.observed)+len(fb.heartbeats)+len(fb.rosters) != 0 {
		t.Error("a refused payload reached the store")
	}
}

func TestHeartbeatStatuses(t *testing.T) {
	mux, fb := server(t, auth.ModeEnforce, tokens)
	for _, st := range []string{"ok", "unreachable", "unauthorized", "forbidden_kind", "no_credential", "never_observed"} {
		body := `{"feed":"external","tenant":"acme","observed_at":"2026-12-01T10:05:00Z","status":"` + st + `","detail":"d"}`
		if w := do(mux, "POST", "/v1/heartbeat", "tlr", body); w.Code != 202 {
			t.Errorf("%s: %d %s", st, w.Code, w.Body)
		}
	}
	if len(fb.heartbeats) != 6 || fb.heartbeats[1].Detail != "d" {
		t.Errorf("%+v", fb.heartbeats)
	}
}

func TestOpenResources(t *testing.T) {
	mux, fb := server(t, auth.ModeEnforce, tokens)
	fb.open = []store.ResourceRevision{{Tenant: "acme", ResourceID: "r1", Type: "managed-resource", Metric: "repo.count"}}
	q := "/v1/resources?tenant=acme&open=true"
	if w := do(mux, "GET", q, "", ""); w.Code != 401 {
		t.Errorf("no token: %d", w.Code)
	}
	if w := do(mux, "GET", q, "tc", ""); w.Code != 403 {
		t.Errorf("another writer: %d", w.Code)
	}
	w := do(mux, "GET", q, "tlr", "")
	if w.Code != 200 || fb.openTenant != "acme" {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	var got struct{ Items []store.ResourceRevision }
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || len(got.Items) != 1 || got.Items[0].ResourceID != "r1" {
		t.Errorf("%s (%v)", w.Body, err)
	}
	for _, bad := range []string{"/v1/resources?open=true", "/v1/resources?tenant=acme", "/v1/resources?tenant=acme&open=false", "/v1/resources?tenant=acme&open=true&x=1"} {
		if w := do(mux, "GET", bad, "tlr", ""); w.Code != 400 {
			t.Errorf("%s: %d", bad, w.Code)
		}
	}
}

// The usage endpoint accepts the three new optional fields (both spellings) and still refuses anything else.
func TestUsageAcceptsCompositionFields(t *testing.T) {
	mux, fb := server(t, auth.ModeEnforce, tokens)
	ok := strings.TrimSuffix(rec, "}") + `,"source":"host-meter","composition_id":"c1","blueprint_version":"0.1.0","class":"large"}`
	if w := do(mux, "POST", "/v1/usage", "tm", ok); w.Code != 202 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	camel := strings.TrimSuffix(rec, "}") + `,"source":"host-meter","compositionId":"c1","blueprintVersion":"0.1.0"}`
	if w := do(mux, "POST", "/v1/usage", "tm", camel); w.Code != 202 {
		t.Fatalf("camel: %d %s", w.Code, w.Body)
	}
	both := strings.TrimSuffix(rec, "}") + `,"source":"host-meter","compositionId":"c1","composition_id":"c1"}`
	if w := do(mux, "POST", "/v1/usage", "tm", both); w.Code != 400 {
		t.Errorf("both spellings: %d", w.Code)
	}
	typo := strings.TrimSuffix(rec, "}") + `,"source":"host-meter","composition":"c1"}`
	if w := do(mux, "POST", "/v1/usage", "tm", typo); w.Code != 400 {
		t.Errorf("misspelt field: %d", w.Code)
	}
	if fb.inserted != 2 {
		t.Errorf("inserted %d", fb.inserted)
	}
}

func TestRemeterIsAdminOnlyAndValidatesTheRange(t *testing.T) {
	mux, fb := server(t, auth.ModeEnforce, tokens)
	q := "/v1/admin/remeter?from=2026-12-01&to=2026-12-02"
	if w := do(mux, "POST", q, "", ""); w.Code != 401 {
		t.Errorf("no token: %d", w.Code)
	}
	for _, tok := range []string{"tc", "tm", "tlr", "tu"} {
		if w := do(mux, "POST", q, tok, ""); w.Code != 403 {
			t.Errorf("%s: %d", tok, w.Code)
		}
	}
	if fb.remetered != 0 {
		t.Fatal("a refused call remetered")
	}
	w := do(mux, "POST", q, "tr", "")
	if w.Code != 202 || fb.remetered != 1 {
		t.Fatalf("admin: %d %s", w.Code, w.Body)
	}
	var got struct {
		Remetered struct {
			From, To string
			Derived  uint64
		}
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got.Remetered.Derived != 7 || !strings.HasPrefix(got.Remetered.From, "2026-12-01") {
		t.Errorf("%s (%v)", w.Body, err)
	}
	for _, bad := range []string{"/v1/admin/remeter", "/v1/admin/remeter?from=2026-12-01", "/v1/admin/remeter?from=x&to=2026-12-02", "/v1/admin/remeter?from=2026-12-02&to=2026-12-01"} {
		if w := do(mux, "POST", bad, "tr", ""); w.Code != 400 {
			t.Errorf("%s: %d", bad, w.Code)
		}
	}
	// Beyond the raw retention it is refused, as rerate is.
	fb.rawMonths = 1
	if w := do(mux, "POST", "/v1/admin/remeter?from=2020-01-01&to=2020-01-02", "tr", ""); w.Code != 400 {
		t.Errorf("older than the retention: %d", w.Code)
	}
}

// An empty list is a valid roster (a complete listing that found no tenant); a roster is stored as posted.
func TestRosterIsStoredAsPosted(t *testing.T) {
	mux, fb := server(t, auth.ModeEnforce, tokens)
	for _, body := range []string{
		`{"observed_at":"2026-12-01T10:05:00Z","tenants":["acme","globex"]}`,
		`{"observed_at":"2026-12-01T10:06:00Z","tenants":[]}`,
	} {
		if w := do(mux, "POST", "/v1/roster", "tlr", body); w.Code != 202 {
			t.Fatalf("%s: %d %s", body, w.Code, w.Body)
		}
	}
	if len(fb.rosters) != 2 || len(fb.rosters[0].Tenants) != 2 || fb.rosters[0].Tenants[1] != "globex" || fb.rosters[1].Tenants == nil || len(fb.rosters[1].Tenants) != 0 {
		t.Errorf("%+v", fb.rosters)
	}
}

// A revision may carry the tags of its composition; beyond the bounds, or under a reserved name, it is refused with a 400 and reaches no store.
func TestLedgerRevisionTags(t *testing.T) {
	mux, fb := server(t, auth.ModeEnforce, tokens)
	with := func(tags string) string {
		return `{"revisions":[` + strings.Replace(revision, `"ended_estimated":false`, `"ended_estimated":false,"tags":`+tags, 1) + `]}`
	}
	var many []string
	for i := 0; i < 17; i++ {
		many = append(many, `"k`+strings.Repeat("x", i)+`":"v"`)
	}
	for name, tags := range map[string]string{
		"reserved":      `{"class":"ssd"}`,
		"too many":      `{` + strings.Join(many, ",") + `}`,
		"empty value":   `{"environment":""}`,
		"long value":    `{"environment":"` + strings.Repeat("a", 64) + `"}`,
		"control":       `{"environment":"a\nb"}`,
		"bad key":       `{"a b":"v"}`,
		"not a string":  `{"environment":1}`,
		"not an object": `["a"]`,
	} {
		if w := do(mux, "POST", "/v1/resources", "tlr", with(tags)); w.Code != 400 {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	if len(fb.revisions) != 0 {
		t.Error("a refused revision reached the store")
	}
	if w := do(mux, "POST", "/v1/resources", "tlr", with(`{"environment":"prod","owner":"città"}`)); w.Code != 202 {
		t.Fatalf("tags accepted: %d %s", w.Code, w.Body)
	}
	if len(fb.revisions) != 1 || fb.revisions[0].Tags["environment"] != "prod" || fb.revisions[0].Tags["owner"] != "città" {
		t.Errorf("stored: %+v", fb.revisions)
	}
	// without tags the revision is what it was
	if w := do(mux, "POST", "/v1/resources", "tlr", `{"revisions":[`+revision+`]}`); w.Code != 202 || fb.revisions[len(fb.revisions)-1].Tags != nil {
		t.Errorf("no tags: %d %+v", w.Code, fb.revisions)
	}
}
