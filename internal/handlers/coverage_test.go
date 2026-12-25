package handlers

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/krateo-platformops/showback/internal/store"
)

// All at 2026-12-14 (readNow = 12:00Z). The period is 10:00 to 12:00, so with the 15 minutes' grace the slots are 10:00 ... 11:40:
// twenty-one windows of five minutes.
var (
	cvFrom = time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	cvTo   = time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
)

func cnt(secs, n int64) []store.CoverageCount {
	return []store.CoverageCount{{Tenant: "acme", Seconds: secs, Windows: n}}
}

type covCase struct {
	name        string
	in          coverageIn
	wantExp     int64
	wantMeas    int64
	wantMissing int64
	wantErr     bool
}

func cvBase() coverageIn {
	return coverageIn{From: cvFrom, To: cvTo, Now: readNow, FirstSeen: cvFrom.Add(-48 * time.Hour), LastWindow: readNow}
}

func covCases() []covCase {
	with := func(f func(*coverageIn)) coverageIn { in := cvBase(); f(&in); return in }
	return []covCase{
		{name: "every window measured", in: with(func(in *coverageIn) { in.Counts = cnt(300, 21) }), wantExp: 21, wantMeas: 21, wantMissing: 0},
		{name: "windows deleted from the middle are counted", in: with(func(in *coverageIn) { in.Counts = cnt(300, 18) }), wantExp: 21, wantMeas: 18, wantMissing: 900},
		{name: "a tenant first seen in the middle misses nothing before", in: with(func(in *coverageIn) {
			in.FirstSeen = cvFrom.Add(30 * time.Minute) // 10:30: 15 slots from 10:30 to 11:40
			in.Counts = cnt(300, 15)
		}), wantExp: 15, wantMeas: 15, wantMissing: 0},
		{name: "first seen inside a window starts at that window", in: with(func(in *coverageIn) {
			in.FirstSeen = cvFrom.Add(32 * time.Minute) // rounded down to 10:30
			in.Counts = cnt(300, 15)
		}), wantExp: 15, wantMeas: 15, wantMissing: 0},
		{name: "a retired tenant misses nothing after its last window", in: with(func(in *coverageIn) {
			in.Retired, in.LastWindow = true, cvFrom.Add(time.Hour) // 11:00: 12 slots
			in.Counts = cnt(300, 12)
		}), wantExp: 12, wantMeas: 12, wantMissing: 0},
		{name: "a paused collector: the tail up to now minus 15 minutes is missing", in: with(func(in *coverageIn) {
			in.Counts = cnt(300, 12) // measured until 11:00, nothing since
		}), wantExp: 21, wantMeas: 12, wantMissing: 2700},
		{name: "a window that is merely late is not missing", in: with(func(in *coverageIn) {
			in.Counts = cnt(300, 21) // the slots 11:45 and 11:50, 11:55 are inside the grace and not expected
		}), wantExp: 21, wantMeas: 21, wantMissing: 0},
		{name: "a changed window length is counted in seconds, not as a gap", in: with(func(in *coverageIn) {
			// 12 windows of 5 minutes (3600 s) and 3 of 10 minutes (1800 s): 5400 s of 6300 expected
			in.Counts = []store.CoverageCount{{Tenant: "acme", Seconds: 300, Windows: 12}, {Tenant: "acme", Seconds: 600, Windows: 3}}
		}), wantExp: 21, wantMeas: 18, wantMissing: 900},
		{name: "nothing measured at all", in: with(func(in *coverageIn) {}), wantExp: 21, wantMeas: 0, wantMissing: 6300},
		{name: "no feed state: nothing is expected", in: with(func(in *coverageIn) { in.FirstSeen = time.Time{} }), wantExp: 0, wantMeas: 0, wantMissing: 0},
		{name: "more measured than expected is an error, never clipped", in: with(func(in *coverageIn) { in.Counts = cnt(300, 22) }), wantErr: true},
		{name: "rows without a feed state are an error too", in: with(func(in *coverageIn) { in.FirstSeen = time.Time{}; in.Counts = cnt(300, 3) }), wantErr: true},
	}
}

func TestCoverageOf_Cases(t *testing.T) {
	for _, c := range covCases() {
		got, err := coverageOf(c.in)
		if c.wantErr {
			if err == nil {
				t.Errorf("%s: no error, got %+v", c.name, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if got.Expected != c.wantExp || got.Measured != c.wantMeas || got.MissingSeconds != c.wantMissing {
			t.Errorf("%s: expected %d measured %d missing %d s, want %d %d %d s", c.name, got.Expected, got.Measured, got.MissingSeconds, c.wantExp, c.wantMeas, c.wantMissing)
		}
	}
	// One window of five minutes and one of ten minutes: both lengths are listed, the current one is the one that covers most seconds.
	got, _ := coverageOf(covCases()[7].in)
	if got.WindowSeconds != 300 || len(got.Lengths) != 2 {
		t.Errorf("a changed length: %+v, want windowSeconds 300 and both lengths listed", got)
	}
}

// naive is the arithmetic of the same cases with ONE fault planted each. Every variant must give another answer than the right one on the case
// that is meant to catch it, otherwise the case would not notice that fault. (The planted controls of the arithmetic.)
func naive(in coverageIn, fault string) (expected, measured, missing int64) {
	ws := int64(300)
	var measuredSeconds int64
	for _, c := range in.Counts {
		measuredSeconds += c.Seconds * c.Windows
	}
	start, end := in.From.Unix(), in.To.Unix()
	if fault != "no grace" {
		if g := in.Now.Add(-coverageGrace).Unix(); g < end {
			end = g
		}
	}
	if fault != "ignore retirement" && in.Retired && in.LastWindow.Unix() < end {
		end = in.LastWindow.Unix()
	}
	if fault != "ignore first seen" {
		if fs := in.FirstSeen.Unix() / ws * ws; fs > start {
			start = fs
		}
	}
	expected = slots(start, end, ws)
	missing = expected*ws - measuredSeconds
	if fault == "clip" && missing < 0 {
		missing = 0
	}
	if fault == "count windows not seconds" {
		var n int64
		for _, c := range in.Counts {
			n += c.Windows
		}
		missing = (expected - n) * ws
	}
	return expected, measuredSeconds / ws, missing
}

func TestCoverageOf_PlantedFaultsAreCaught(t *testing.T) {
	cases := map[string]string{
		"a tenant first seen in the middle misses nothing before":            "ignore first seen",
		"a retired tenant misses nothing after its last window":              "ignore retirement",
		"a window that is merely late is not missing":                        "no grace",
		"a paused collector: the tail up to now minus 15 minutes is missing": "no grace",
		"a changed window length is counted in seconds, not as a gap":        "count windows not seconds",
		"more measured than expected is an error, never clipped":             "clip",
	}
	byName := map[string]covCase{}
	for _, c := range covCases() {
		byName[c.name] = c
	}
	for name, fault := range cases {
		c := byName[name]
		e, m, miss := naive(c.in, "")
		// The unfaulted copy agrees with the real arithmetic (so a difference below is the fault's, not the copy's).
		if !c.wantErr && (e != c.wantExp || m != c.wantMeas || miss != c.wantMissing) {
			t.Errorf("%s: the reference copy disagrees with the case: %d %d %d", name, e, m, miss)
			continue
		}
		fe, fm, fmiss := naive(c.in, fault)
		if !c.wantErr && fe == e && fm == m && fmiss == miss {
			t.Errorf("%s: the planted fault %q gives the same answer, the case would not notice it", name, fault)
		}
		if c.wantErr && !(miss < 0 && fmiss == 0) {
			t.Errorf("%s: a negative missing (%d) clipped to 0 must differ (%d)", name, miss, fmiss)
		}
	}
}

// The request: parameters, access, the oldest day kept, the answer's shape, and the two ways it can fail.
func TestCoverageRequest(t *testing.T) {
	mux, fb := readServer(t)
	fb.rawMonths = 1 // the oldest day kept is 2026-11-15 (readNow minus a month is 2026-11-14T12:00)
	fb.feedStates = []store.FeedState{
		{Feed: "compute", Tenant: "acme", FirstSeenAt: cvFrom.Add(-72 * time.Hour), LastWindowEnd: readNow},
		{Feed: "llm", Tenant: "acme", FirstSeenAt: cvFrom},
		{Feed: "compute", Tenant: "globex", FirstSeenAt: cvFrom.Add(-72 * time.Hour), LastWindowEnd: cvFrom.Add(time.Hour), Retired: true},
	}
	fb.coverage = []store.CoverageCount{{Tenant: "acme", Seconds: 300, Windows: 18}, {Tenant: "globex", Seconds: 300, Windows: 12}}
	const win = "&from=2026-12-14T10:00:00Z&to=2026-12-14T12:00:00Z"

	w := get(t, mux, "/v1/coverage?tenant=acme"+win)
	if w.Code != 200 {
		t.Fatalf("one tenant: %d %s", w.Code, w.Body)
	}
	var one struct {
		MissingSeconds, WindowSeconds, Expected, Measured int64
		UnknownBefore                                     string
		Tenants                                           []tenantCoverage
	}
	if err := json.Unmarshal(w.Body.Bytes(), &one); err != nil {
		t.Fatal(err)
	}
	if one.MissingSeconds != 900 || one.WindowSeconds != 300 || one.Expected != 21 || one.Measured != 18 || len(one.Tenants) != 1 || one.Tenants[0].Tenant != "acme" || one.UnknownBefore != "" {
		t.Errorf("one tenant: %+v", one)
	}
	if last := fb.coverageAsked[len(fb.coverageAsked)-1]; last.tenant != "acme" || !last.from.Equal(cvFrom) || !last.to.Equal(readNow.Add(-15*time.Minute)) {
		t.Errorf("the windows are read for [from, now - 15 min): %+v", last)
	}

	w = get(t, mux, "/v1/coverage?"+strings.TrimPrefix(win, "&"))
	if w.Code != 200 {
		t.Fatalf("all tenants: %d %s", w.Code, w.Body)
	}
	var all struct {
		MissingSeconds int64
		Tenants        []tenantCoverage
		WindowSeconds  *int64
	}
	_ = json.Unmarshal(w.Body.Bytes(), &all)
	if all.MissingSeconds != 900 || len(all.Tenants) != 2 || all.Tenants[1].Tenant != "globex" || all.Tenants[1].MissingSeconds != 0 || all.Tenants[1].Expected != 12 || all.WindowSeconds != nil {
		t.Errorf("all tenants: %+v (the retired tenant misses nothing after its last window; no tenant-level figures at the top)", all)
	}

	// (From here the fake holds no windows: the tenants were first seen after these older periods, so nothing is expected and nothing was measured.)
	fb.coverage = nil
	// Before the oldest day kept: nothing is counted there, the answer names the day, the windows are read from it.
	w = get(t, mux, "/v1/coverage?tenant=acme&from=2026-11-01T00:00:00Z&to=2026-11-20T00:00:00Z")
	if w.Code != 200 {
		t.Fatalf("older than the retention: %d %s", w.Code, w.Body)
	}
	_ = json.Unmarshal(w.Body.Bytes(), &one)
	if one.UnknownBefore != "2026-11-15" {
		t.Errorf("unknownBefore %q, want 2026-11-15", one.UnknownBefore)
	}
	if last := fb.coverageAsked[len(fb.coverageAsked)-1]; !last.from.Equal(time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("the read starts at the oldest day kept: %v", last.from)
	}
	// A period that lies wholly before it: nothing to count, no read of the windows.
	before := len(fb.coverageAsked)
	w = get(t, mux, "/v1/coverage?tenant=acme&from=2026-11-01T00:00:00Z&to=2026-11-10T00:00:00Z")
	if w.Code != 200 || len(fb.coverageAsked) != before || !strings.Contains(w.Body.String(), `"unknownBefore":"2026-11-15"`) {
		t.Errorf("a period wholly before the oldest day: %d %s (asked %d more times)", w.Code, w.Body, len(fb.coverageAsked)-before)
	}

	bad := map[string]string{
		"no from":             "/v1/coverage?tenant=acme&to=2026-12-14T12:00:00Z",
		"no to":               "/v1/coverage?tenant=acme&from=2026-12-14T10:00:00Z",
		"date only":           "/v1/coverage?tenant=acme&from=2026-12-13&to=2026-12-14",
		"from after to":       "/v1/coverage?tenant=acme&from=2026-12-14T12:00:00Z&to=2026-12-14T10:00:00Z",
		"over 400 days":       "/v1/coverage?tenant=acme&from=2025-01-01T00:00:00Z&to=2026-12-14T00:00:00Z",
		"all tenants 32 days": "/v1/coverage?from=2026-11-14T00:00:00Z&to=2026-12-16T00:00:00Z",
		"two tenants":         "/v1/coverage?tenant=acme&tenant=globex" + win,
		"unknown parameter":   "/v1/coverage?tenant=acme&org=x" + win,
	}
	for name, p := range bad {
		if w := get(t, mux, p); w.Code == 200 {
			t.Errorf("%s: accepted (%s)", name, p)
		}
	}
	// Across tenants it is the admin's read: no token is 401.
	if w := do(mux, "GET", "/v1/coverage?"+strings.TrimPrefix(win, "&"), "", ""); w.Code != 401 {
		t.Errorf("across tenants without a token: %d, want 401", w.Code)
	}

	// More measured than expected is a 500 and says so; a failing store is a 500 too (the page tells a failed read from an empty one).
	fb.coverage = []store.CoverageCount{{Tenant: "acme", Seconds: 300, Windows: 22}}
	if w := get(t, mux, "/v1/coverage?tenant=acme"+win); w.Code != 500 || !strings.Contains(w.Body.String(), "inconsistent") {
		t.Errorf("measured above expected: %d %s, want 500 inconsistent", w.Code, w.Body)
	}
	fb.coverage, fb.coverageErr = nil, errors.New("clickhouse down")
	if w := get(t, mux, "/v1/coverage?tenant=acme"+win); w.Code != 500 {
		t.Errorf("a failing store: %d, want 500", w.Code)
	}
}
