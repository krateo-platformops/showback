package handlers

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/krateo-platformops/showback/internal/store"
)

const uQ = "/v1/utilization?tenant=acme"

func TestUtilizationValidation(t *testing.T) {
	mux, fb := readServer(t)
	fb.rawMonths = 1 // retention: readNow is 2026-12-14T12:00Z, so raw usage before 2026-11-14T12:00Z is gone
	ok := []string{
		uQ + "&range=1h", uQ + "&range=1d", uQ + "&range=7d", uQ + "&range=30d",
		uQ + "&from=2026-12-14T00:00:00Z&to=2026-12-14T06:00:00Z",
		uQ + "&range=1d&bucket=1h", uQ + "&range=1d&series=false",
		"/v1/utilization?range=1d", // across tenants (get() carries the admin token)
		uQ + "&by=composition&range=1d", uQ + "&composition_id=c1&range=1d",
		uQ + "&from=2026-12-10T00:00:00Z&to=2026-12-14T00:00:00Z&bucket=1h",
	}
	for _, p := range ok {
		if w := get(t, mux, p); w.Code != 200 {
			t.Errorf("%s: %d %s", p, w.Code, w.Body)
		}
	}
	bad := map[string]string{
		"no range":              uQ,
		"unknown preset":        uQ + "&range=2d",
		"range and from only":   uQ + "&range=1d&from=2026-12-14T00:00:00Z",
		"range and to only":     uQ + "&range=1d&to=2026-12-14T06:00:00Z",
		"range with bad from":   uQ + "&range=1d&from=yesterday&to=2026-12-14T06:00:00Z",
		"empty from, to set":    uQ + "&range=1d&from=&to=2026-12-14T06:00:00Z",
		"from only":             uQ + "&from=2026-12-14T00:00:00Z",
		"to only":               uQ + "&to=2026-12-14T00:00:00Z",
		"bad from":              uQ + "&from=yesterday&to=2026-12-14T00:00:00Z",
		"date only":             uQ + "&from=2026-12-13&to=2026-12-14",
		"from after to":         uQ + "&from=2026-12-14T06:00:00Z&to=2026-12-14T00:00:00Z",
		"from equals to":        uQ + "&from=2026-12-14T06:00:00Z&to=2026-12-14T06:00:00Z",
		"older than retention":  uQ + "&from=2026-11-01T00:00:00Z&to=2026-11-02T00:00:00Z",
		"just before retention": uQ + "&from=2026-11-14T11:59:59Z&to=2026-11-15T00:00:00Z",
		"over 400 days":         uQ + "&from=2025-01-01T00:00:00Z&to=2026-12-14T00:00:00Z",
		"unknown bucket":        uQ + "&range=1d&bucket=10m",
		"too many points":       uQ + "&from=2026-11-20T00:00:00Z&to=2026-11-24T00:00:00Z&bucket=5m", // 4 days of 5 minutes = 1152 > 1000
		"too many points 7d":    uQ + "&range=7d&bucket=5m",
		"unknown parameter":     uQ + "&range=1d&org=x",
		"two tenants":           uQ + "&tenant=globex&range=1d",
		"empty tenant":          "/v1/utilization?tenant=&range=1d",
		"two ranges":            uQ + "&range=1d&range=7d",
		"bad by":                uQ + "&range=1d&by=tenant",
		"by without tenant":     "/v1/utilization?by=composition&range=1d",
		"composition no tenant": "/v1/utilization?composition_id=c1&range=1d",
		"by and composition":    uQ + "&by=composition&composition_id=c1&range=1d",
		"series no tenant":      "/v1/utilization?range=1d&series=true",
		"bad series":            uQ + "&range=1d&series=yes",
		"long tenant":           "/v1/utilization?tenant=" + strings.Repeat("a", 300) + "&range=1d",
	}
	n := len(fb.utilAsked)
	for name, p := range bad {
		if w := get(t, mux, p); w.Code != 400 {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	if len(fb.utilAsked) != n {
		t.Errorf("a refused read reached the store: %v", fb.utilAsked[n:])
	}
}

// from and to together win over range: the window is theirs, a preset next to them (even one that is not a preset) is ignored, the tenant stays
// the one named, and the answer's window is the custom one.
func TestUtilizationFromToWinOverRange(t *testing.T) {
	mux, fb := readServer(t)
	const win = "&from=2026-12-14T00:00:00%2B01:00&to=2026-12-14T06:00:00%2B01:00" // an RFC 3339 offset, URL-encoded as a RESTAction sends it
	for _, rng := range []string{"1h", "1d", "7d", "30d", "2d", "garbage"} {
		w := get(t, mux, uQ+"&range="+rng+win)
		if w.Code != 200 {
			t.Fatalf("range=%s with from/to: %d %s", rng, w.Code, w.Body)
		}
		p := fb.utilAsked[len(fb.utilAsked)-1]
		if !p.From.Equal(time.Date(2026, 12, 13, 23, 0, 0, 0, time.UTC)) || !p.To.Equal(time.Date(2026, 12, 14, 5, 0, 0, 0, time.UTC)) || p.Tenant != "acme" {
			t.Errorf("range=%s: from/to must win, with the tenant kept: %+v", rng, p)
		}
	}
	if w := get(t, mux, uQ+"&range=7d"+win); w.Code != 200 || !strings.Contains(w.Body.String(), `"from":"2026-12-13T23:00:00Z"`) {
		t.Errorf("the answer carries the custom window: %d %s", w.Code, w.Body)
	}
	// A second tenant cannot ride in with a window.
	if w := get(t, mux, uQ+"&tenant=globex&range=1d"+win); w.Code != 400 {
		t.Errorf("two tenants with a window: %d", w.Code)
	}
}

// Retention is respected exactly at its edge, and not at all when the raw tables are kept forever.
func TestUtilizationRetentionEdge(t *testing.T) {
	mux, fb := readServer(t)
	fb.rawMonths = 1
	if w := get(t, mux, uQ+"&from=2026-11-14T12:00:00Z&to=2026-11-15T00:00:00Z"); w.Code != 200 {
		t.Errorf("exactly at the retention: %d %s", w.Code, w.Body)
	}
	fb.rawMonths = 0
	if w := get(t, mux, uQ+"&from=2026-01-01T00:00:00Z&to=2026-01-02T00:00:00Z"); w.Code != 200 {
		t.Errorf("retention off: %d %s", w.Code, w.Body)
	}
}

// The point cap holds at its edge: 1000 buckets are served, 1001 are not.
func TestUtilizationPointCap(t *testing.T) {
	mux, _ := readServer(t)
	edge := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	at := func(n int) string {
		return uQ + "&from=" + edge.Format(time.RFC3339) + "&to=" + edge.Add(time.Duration(n)*time.Hour).Format(time.RFC3339) + "&bucket=1h"
	}
	if w := get(t, mux, at(1000)); w.Code != 200 {
		t.Errorf("1000 buckets: %d %s", w.Code, w.Body)
	}
	if w := get(t, mux, at(1001)); w.Code != 400 || !strings.Contains(w.Body.String(), "at most 1000") {
		t.Errorf("1001 buckets: %d %s", w.Code, w.Body)
	}
}

// The preset and the bucket the page gets without asking: 5 minutes up to a day, an hour for a week, a day for a month.
func TestUtilizationPresetsAndDefaultBuckets(t *testing.T) {
	mux, fb := readServer(t)
	for _, c := range []struct {
		q      string
		span   time.Duration
		bucket time.Duration
	}{
		{"range=1h", time.Hour, 5 * time.Minute},
		{"range=1d", 24 * time.Hour, 5 * time.Minute},
		{"range=7d", 7 * 24 * time.Hour, time.Hour},
		{"range=30d", 30 * 24 * time.Hour, 24 * time.Hour},
		{"from=2026-12-14T00:00:00Z&to=2026-12-14T00:30:00Z", 30 * time.Minute, 5 * time.Minute},
		{"from=2026-12-01T00:00:00Z&to=2026-12-04T00:00:00Z", 3 * 24 * time.Hour, time.Hour},
		{"from=2026-11-01T00:00:00Z&to=2026-12-14T00:00:00Z", 43 * 24 * time.Hour, 24 * time.Hour},
	} {
		w := get(t, mux, uQ+"&"+c.q)
		if w.Code != 200 {
			t.Fatalf("%s: %d %s", c.q, w.Code, w.Body)
		}
		p := fb.utilAsked[len(fb.utilAsked)-1]
		if p.To.Sub(p.From) != c.span || p.Bucket != c.bucket || p.Tenant != "acme" || !p.Series {
			t.Errorf("%s: %+v", c.q, p)
		}
		if strings.HasPrefix(c.q, "range=") && !p.To.Equal(readNow) {
			t.Errorf("%s: a preset ends now: %v", c.q, p.To)
		}
	}
	if w := get(t, mux, uQ+"&range=1d&bucket=1h"); w.Code != 200 || fb.utilAsked[len(fb.utilAsked)-1].Bucket != time.Hour {
		t.Errorf("explicit bucket: %d", w.Code)
	}
}

func TestUtilizationAnswerShape(t *testing.T) {
	mux, fb := readServer(t)
	fb.util = []store.UtilItem{{Tenant: "acme", Feed: "compute", Metric: "compute.cpu", Unit: "core", Windows: 2, Avg: 1.5, Peak: 2, Latest: 2, LatestAt: readNow,
		Series: []store.UtilPoint{{Start: readNow, Windows: 2, Avg: 1.5, Peak: 2, Latest: 2}}}}
	w := get(t, mux, uQ+"&range=1d")
	var body struct {
		BucketSeconds int64
		Items         []map[string]any
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body.BucketSeconds != 300 || len(body.Items) != 1 {
		t.Fatalf("%v %s", err, w.Body)
	}
	for _, k := range []string{"tenant", "feed", "metric", "unit", "windows", "avg", "peak", "latest", "latestAt", "series"} {
		if _, ok := body.Items[0][k]; !ok {
			t.Errorf("no %s in %s", k, w.Body)
		}
	}
	// an empty answer is an empty list, never null
	fb.util = nil
	if w := get(t, mux, uQ+"&range=1d"); !strings.Contains(w.Body.String(), `"items":[]`) {
		t.Errorf("%s", w.Body)
	}
}

// A read that names one tenant needs no token (the tenant RESTAction guard pins the name) and reaches the store with exactly that tenant;
// a read across tenants is the admin's: 401 without a token or with one that does not verify, 403 for a user who is not an admin.
func TestUtilizationAuthorization(t *testing.T) {
	mux, fb := readServer(t)
	across := "/v1/utilization?range=1d"
	if w := do(mux, "GET", uQ+"&range=1d", "", ""); w.Code != 200 || fb.utilAsked[0].Tenant != "acme" {
		t.Errorf("one tenant, no token: %d %v", w.Code, fb.utilAsked)
	}
	n := len(fb.utilAsked)
	if w := do(mux, "GET", across, "", ""); w.Code != 401 {
		t.Errorf("across tenants, no token: %d", w.Code)
	}
	if w := do(mux, "GET", across, "garbage", ""); w.Code != 401 {
		t.Errorf("across tenants, bad token: %d", w.Code)
	}
	if w := do(mux, "GET", across, jwt(t, "bob", []string{"acme-admins"}, nil), ""); w.Code != 403 {
		t.Errorf("across tenants, a tenant user: %d", w.Code)
	}
	if w := do(mux, "GET", across, jwt(t, "system:serviceaccount:krateo-system:snowplow", nil, nil), ""); w.Code != 403 {
		t.Errorf("across tenants, a service identity: %d", w.Code)
	}
	if len(fb.utilAsked) != n {
		t.Errorf("a refused read reached the store: %v", fb.utilAsked[n:])
	}
	if w := do(mux, "GET", across, jwt(t, "alice", []string{"platform-admins"}, nil), ""); w.Code != 200 || fb.utilAsked[n].Tenant != "" || fb.utilAsked[n].Series {
		t.Errorf("across tenants, an admin: %d %+v", w.Code, fb.utilAsked[n:])
	}
	// The tenant a request names is the tenant the store reads, whatever else it carries (a bound value, never SQL).
	do(mux, "GET", "/v1/utilization?tenant=a%27%3B+DROP+TABLE+x&range=1d", "", "")
	if got := fb.utilAsked[len(fb.utilAsked)-1].Tenant; got != "a'; DROP TABLE x" {
		t.Errorf("tenant %q", got)
	}
}
