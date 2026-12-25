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

// mk is the counts of one tenant at one length: n windows, the first starting at first, the last ending at last.
func mk(secs, n int64, first, last time.Time) store.CoverageCount {
	return store.CoverageCount{Tenant: "acme", Seconds: secs, Windows: n, FirstStart: first, LastEnd: last}
}

// run of n consecutive windows of secs seconds from first.
func run(secs, n int64, first time.Time) store.CoverageCount {
	return mk(secs, n, first, first.Add(time.Duration(secs*n)*time.Second))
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
	return coverageIn{From: cvFrom, To: cvTo, Now: readNow, FirstSeen: cvFrom.Add(-48 * time.Hour)}
}

func covCases() []covCase {
	with := func(f func(*coverageIn)) coverageIn { in := cvBase(); f(&in); return in }
	at := func(h, m int) time.Time { return time.Date(2026, 12, 14, h, m, 0, 0, time.UTC) }
	return []covCase{
		{name: "every window measured", in: with(func(in *coverageIn) { in.Counts = []store.CoverageCount{run(300, 21, cvFrom)} }), wantExp: 21, wantMeas: 21, wantMissing: 0},
		{name: "windows deleted from the middle are counted", in: with(func(in *coverageIn) { in.Counts = []store.CoverageCount{mk(300, 18, cvFrom, at(11, 45))} }), wantExp: 21, wantMeas: 18, wantMissing: 900},
		{name: "a tenant first seen in the middle misses nothing before", in: with(func(in *coverageIn) {
			in.FirstSeen = at(10, 30) // 15 slots from 10:30 to 11:40
			in.Counts = []store.CoverageCount{run(300, 15, at(10, 30))}
		}), wantExp: 15, wantMeas: 15, wantMissing: 0},
		{name: "first seen inside a window starts at that window", in: with(func(in *coverageIn) {
			in.FirstSeen = at(10, 32) // rounded down to 10:30
			in.Counts = []store.CoverageCount{run(300, 15, at(10, 30))}
		}), wantExp: 15, wantMeas: 15, wantMissing: 0},
		{name: "the first heartbeat after the first window: the window starts the tenant", in: with(func(in *coverageIn) {
			in.FirstSeen = at(12, 0) // the heartbeat came late (or its first post failed)
			in.Counts = []store.CoverageCount{run(300, 21, cvFrom)}
		}), wantExp: 21, wantMeas: 21, wantMissing: 0},
		{name: "a retired tenant misses nothing after its newest window", in: with(func(in *coverageIn) {
			in.Retired = true
			in.Counts = []store.CoverageCount{run(300, 13, cvFrom)} // newest window 11:00-11:05
		}), wantExp: 13, wantMeas: 13, wantMissing: 0},
		{name: "a retired tenant with no window in the period misses nothing", in: with(func(in *coverageIn) { in.Retired = true }), wantExp: 0, wantMeas: 0, wantMissing: 0},
		{name: "a paused collector: the tail up to now minus 15 minutes is missing", in: with(func(in *coverageIn) {
			in.Counts = []store.CoverageCount{run(300, 12, cvFrom)} // measured until 11:00, nothing since
		}), wantExp: 21, wantMeas: 12, wantMissing: 2700},
		{name: "a window that is merely late is not missing", in: with(func(in *coverageIn) {
			in.Counts = []store.CoverageCount{run(300, 21, cvFrom)} // 11:45 to 11:55 are inside the grace and not expected
		}), wantExp: 21, wantMeas: 21, wantMissing: 0},
		{name: "a changed window length is counted in seconds on the smallest grid, not as a gap", in: with(func(in *coverageIn) {
			// seven windows of 5 minutes from 10:00, then seven of 10 minutes from 10:35 (off the 10-minute grid): 2100 + 4200 s of 6300
			in.Counts = []store.CoverageCount{run(300, 7, cvFrom), run(600, 7, at(10, 35))}
		}), wantExp: 21, wantMeas: 21, wantMissing: 0},
		{name: "nothing measured at all", in: with(func(in *coverageIn) {}), wantExp: 21, wantMeas: 0, wantMissing: 6300},
		{name: "no feed state and no row: nothing is expected", in: with(func(in *coverageIn) { in.FirstSeen = time.Time{} }), wantExp: 0, wantMeas: 0, wantMissing: 0},
		{name: "rows without a feed state start the tenant at its first window", in: with(func(in *coverageIn) {
			in.FirstSeen = time.Time{}
			in.Counts = []store.CoverageCount{mk(300, 3, cvFrom, at(10, 15))}
		}), wantExp: 21, wantMeas: 3, wantMissing: 5400},
		{name: "more measured than expected is an error, never clipped", in: with(func(in *coverageIn) { in.Counts = []store.CoverageCount{run(300, 22, cvFrom)} }), wantErr: true},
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
	// Two lengths: both are listed and the grid is the smaller one.
	for _, c := range covCases() {
		if strings.HasPrefix(c.name, "a changed window length") {
			got, _ := coverageOf(c.in)
			if got.WindowSeconds != 300 || len(got.Lengths) != 2 {
				t.Errorf("a changed length: %+v, want windowSeconds 300 and both lengths listed", got)
			}
		}
	}
}

// naive is the arithmetic of the OLD behaviour (and of other plausible faults) on the same inputs, one fault at a time: it returns the answer
// and whether it ended in an error. Every case that is meant to catch a fault must show another answer here, otherwise the case would not
// notice that fault. (The planted controls of the arithmetic.)
func naive(in coverageIn, fault string) (expected, missing int64, errored bool) {
	var measuredSeconds, majority, best int64
	var last time.Time
	for _, c := range in.Counts {
		measuredSeconds += c.Seconds * c.Windows
		if cover := c.Seconds * c.Windows; cover >= best {
			best, majority = cover, c.Seconds
		}
		if c.LastEnd.After(last) {
			last = c.LastEnd
		}
	}
	ws := int64(300)
	if majority > 0 {
		ws = majority // the old grid: the length that covers most seconds
	}
	if fault != "majority grid" {
		for _, c := range in.Counts {
			if c.Seconds > 0 && c.Seconds < ws {
				ws = c.Seconds
			}
		}
	}
	start, end := in.From.Unix(), in.To.Unix()
	if fault != "no grace" {
		if g := in.Now.Add(-coverageGrace).Unix(); g < end {
			end = g
		}
	}
	if in.Retired {
		if fault == "last_window_end" {
			end = 0 // the old behaviour: the feed state's last_window_end is the epoch, it is never written
		} else if !last.IsZero() && last.Unix() < end {
			end = last.Unix()
		}
	}
	if fault == "first heartbeat only" {
		if fs := in.FirstSeen.Unix() / ws * ws; fs > start {
			start = fs
		}
	} else if fault == "ignore first seen" {
		// start stays at from
	} else {
		begin := in.FirstSeen.Unix() / ws * ws
		for _, c := range in.Counts {
			if !c.FirstStart.IsZero() && (in.FirstSeen.IsZero() || c.FirstStart.Unix() < begin) {
				begin = c.FirstStart.Unix()
			}
		}
		if begin > start {
			start = begin
		}
	}
	expected = slots(start, end, ws)
	missing = expected*ws - measuredSeconds
	if fault == "count windows not seconds" {
		var n int64
		for _, c := range in.Counts {
			n += c.Windows
		}
		missing = (expected - n) * ws
	}
	if missing < 0 {
		if fault == "clip" {
			return expected, 0, false
		}
		return expected, missing, true
	}
	return expected, missing, false
}

func TestCoverageOf_PlantedFaultsAreCaught(t *testing.T) {
	cases := map[string]string{
		"a tenant first seen in the middle misses nothing before":                          "ignore first seen",
		"a retired tenant misses nothing after its newest window":                          "last_window_end",
		"the first heartbeat after the first window: the window starts the tenant":         "first heartbeat only",
		"a window that is merely late is not missing":                                      "no grace",
		"a changed window length is counted in seconds on the smallest grid, not as a gap": "majority grid",
		"more measured than expected is an error, never clipped":                           "clip",
	}
	byName := map[string]covCase{}
	for _, c := range covCases() {
		byName[c.name] = c
	}
	for name, fault := range cases {
		c := byName[name]
		e, miss, errored := naive(c.in, "")
		// The unfaulted copy agrees with the case (so a difference below is the fault's, not the copy's).
		if errored != c.wantErr || (!c.wantErr && (e != c.wantExp || miss != c.wantMissing)) {
			t.Errorf("%s: the reference copy disagrees with the case: %d %d %v", name, e, miss, errored)
			continue
		}
		fe, fmiss, ferr := naive(c.in, fault)
		if fe == e && fmiss == miss && ferr == errored {
			t.Errorf("%s: the planted fault %q gives the same answer, the case would not notice it", name, fault)
		}
	}
	// And the one case that needs a second fault: counting windows, not seconds, on the changed length.
	c := byName["a changed window length is counted in seconds on the smallest grid, not as a gap"]
	if _, miss, _ := naive(c.in, "count windows not seconds"); miss == 0 {
		t.Errorf("counting windows instead of seconds is not noticed by the changed-length case")
	}
}

// The request: parameters, access, the oldest day kept, the answer's shape, and the two ways it can fail.
func TestCoverageRequest(t *testing.T) {
	mux, fb := readServer(t)
	fb.rawMonths = 1 // the oldest day kept is 2026-11-15 (readNow minus a month is 2026-11-14T12:00)
	fb.feedStates = []store.FeedState{
		{Feed: "compute", Tenant: "acme", FirstSeenAt: cvFrom.Add(-72 * time.Hour)},
		{Feed: "llm", Tenant: "acme", FirstSeenAt: cvFrom},
		{Feed: "compute", Tenant: "globex", FirstSeenAt: cvFrom.Add(-72 * time.Hour), Retired: true},
	}
	good := func(tenant string, secs, n int64, last time.Time) store.CoverageCount {
		return store.CoverageCount{Tenant: tenant, Seconds: secs, Windows: n, FirstStart: cvFrom, LastEnd: last}
	}
	fb.coverage = []store.CoverageCount{good("acme", 300, 18, cvFrom.Add(105*time.Minute)), good("globex", 300, 12, cvFrom.Add(time.Hour))}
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
	fb.coverage = []store.CoverageCount{good("acme", 300, 22, cvFrom.Add(110*time.Minute))}
	if w := get(t, mux, "/v1/coverage?tenant=acme"+win); w.Code != 500 || !strings.Contains(w.Body.String(), "inconsistent") {
		t.Errorf("measured above expected: %d %s, want 500 inconsistent", w.Code, w.Body)
	}
	// Across tenants one inconsistent tenant does not take the others' answers away: it is marked, without figures, and counted at the top.
	fb.coverage = []store.CoverageCount{good("acme", 300, 22, cvFrom.Add(110*time.Minute)), good("globex", 300, 12, cvFrom.Add(time.Hour))}
	w = get(t, mux, "/v1/coverage?"+strings.TrimPrefix(win, "&"))
	var mixed struct {
		MissingSeconds, Inconsistent int64
		Tenants                      []tenantCoverage
	}
	_ = json.Unmarshal(w.Body.Bytes(), &mixed)
	if w.Code != 200 || mixed.Inconsistent != 1 || len(mixed.Tenants) != 2 || !mixed.Tenants[0].Inconsistent || mixed.Tenants[0].Expected != 0 || mixed.Tenants[1].Inconsistent || mixed.Tenants[1].Expected != 12 || mixed.MissingSeconds != 0 {
		t.Errorf("one inconsistent tenant across tenants: %d %s", w.Code, w.Body)
	}
	fb.coverage, fb.coverageErr = nil, errors.New("clickhouse down")
	if w := get(t, mux, "/v1/coverage?tenant=acme"+win); w.Code != 500 {
		t.Errorf("a failing store: %d, want 500", w.Code)
	}
}
