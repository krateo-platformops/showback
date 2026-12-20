package handlers

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/krateo-platformops/showback/internal/auth"
	"github.com/krateo-platformops/showback/internal/checker"
	"github.com/krateo-platformops/showback/internal/store"
)

// sampleServer is readServer with a writer that may post under host-meter and cmp-usage-collector, and samples on for `days` days.
func sampleServer(t *testing.T, days int) (*http.ServeMux, *fakeBackend) {
	t.Helper()
	a, err := auth.New(auth.ModeEnforce, "showback", tokens, []auth.Writer{{User: "collector", Sources: []string{"host-meter", "cmp-usage-collector"}}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	a.SetAdminJWT(newVerifier(t), []string{"platform-admins"})
	fb := &fakeBackend{samplesDays: days}
	mux := http.NewServeMux()
	Routes(mux, fb, slog.New(slog.NewTextHandler(io.Discard, nil)), a, WithFreshness(checker.Config{}), func(h *handler) { h.now = func() time.Time { return readNow } })
	return mux, fb
}

const sampleBody = `{"rows":[{"feed":"compute","tenant":"acme","composition_id":"c1","metric":"compute.cpu","unit":"core","minute":"2026-12-14T11:58:00Z","quantity":1.5,"source":"host-meter"}]}`

func TestSamplesIngest(t *testing.T) {
	mux, fb := sampleServer(t, 30)
	if w := do(mux, "POST", "/v1/samples", "", sampleBody); w.Code != 401 {
		t.Errorf("no token: %d", w.Code)
	}
	if w := do(mux, "POST", "/v1/samples", "tu", sampleBody); w.Code != 403 {
		t.Errorf("a token that may post under no source: %d", w.Code)
	}
	other := strings.Replace(sampleBody, `"host-meter"`, `"gateway"`, 1)
	if w := do(mux, "POST", "/v1/samples", "tc", other); w.Code != 403 || len(fb.samples) != 0 {
		t.Errorf("a source the writer may not use: %d, stored %d", w.Code, len(fb.samples))
	}
	if w := do(mux, "POST", "/v1/samples", "tc", sampleBody); w.Code != 202 || len(fb.samples) != 1 || fb.samples[0].Tenant != "acme" || fb.samples[0].CompositionID != "c1" {
		t.Fatalf("a valid batch: %d %s %+v", w.Code, "", fb.samples)
	}
	// one bad row refuses the whole batch, and nothing is stored
	bad := `{"rows":[` + strings.TrimSuffix(strings.TrimPrefix(sampleBody, `{"rows":[`), `]}`) + `,{"feed":"compute","tenant":"acme","metric":"m","minute":"2026-12-14T11:58:30Z","quantity":1,"source":"host-meter"}]}`
	before := len(fb.samples)
	if w := do(mux, "POST", "/v1/samples", "tc", bad); w.Code != 400 || len(fb.samples) != before {
		t.Errorf("a misaligned minute: %d, stored %d more", w.Code, len(fb.samples)-before)
	}
	for name, body := range map[string]string{"empty": `{"rows":[]}`, "garbage": `nope`, "unknown field": `{"rows":[],"x":1}`} {
		if w := do(mux, "POST", "/v1/samples", "tc", body); w.Code != 400 {
			t.Errorf("%s: %d", name, w.Code)
		}
	}
}

func TestSamplesOffRefusesAndSaysSo(t *testing.T) {
	mux, fb := sampleServer(t, 0)
	if w := do(mux, "POST", "/v1/samples", "tc", sampleBody); w.Code != 503 || len(fb.samples) != 0 {
		t.Errorf("samples off: %d", w.Code)
	}
	w := get(t, mux, "/v1/capabilities")
	var caps map[string]bool
	if json.Unmarshal(w.Body.Bytes(), &caps) != nil || caps["usageSamples"] || !caps["usagePieces"] {
		t.Errorf("capabilities with samples off: %s", w.Body)
	}
	for _, q := range []string{"&bucket=1m", "&source=samples"} {
		if w := get(t, mux, uQ+"&range=1h"+q); w.Code != 400 || !strings.Contains(w.Body.String(), "samples are off") {
			t.Errorf("%s with samples off: %d %s", q, w.Code, w.Body)
		}
	}
	// without samples a short range is still the stored windows at 5 minutes
	if w := get(t, mux, uQ+"&range=1h"); w.Code != 200 || fb.utilAsked[len(fb.utilAsked)-1].Bucket != 5*time.Minute || fb.utilAsked[len(fb.utilAsked)-1].Samples {
		t.Errorf("default with samples off: %d %+v", w.Code, fb.utilAsked)
	}
	mux2, _ := sampleServer(t, 30)
	w = get(t, mux2, "/v1/capabilities")
	if json.Unmarshal(w.Body.Bytes(), &caps) != nil || !caps["usageSamples"] {
		t.Errorf("capabilities with samples on: %s", w.Body)
	}
}

func TestUtilizationOneMinute(t *testing.T) {
	mux, fb := sampleServer(t, 30)
	last := func() store.UtilParams { return fb.utilAsked[len(fb.utilAsked)-1] }

	// A short range with samples present is drawn at one point per minute, from the samples.
	fb.hasSamples = true
	w := get(t, mux, uQ+"&range=1h")
	var body struct {
		BucketSeconds int64
		Source        string
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &body) != nil || body.BucketSeconds != 60 || body.Source != "samples" || !last().Samples || last().Bucket != time.Minute {
		t.Fatalf("auto, samples present: %d %s %+v", w.Code, w.Body, last())
	}
	// Without samples in the range it is the stored windows, never an empty one-minute page.
	fb.hasSamples = false
	n := len(fb.utilAsked)
	if w := get(t, mux, uQ+"&range=1h"); w.Code != 200 || len(fb.utilAsked) != n+1 || last().Samples || last().Bucket != 5*time.Minute || !strings.Contains(w.Body.String(), `"source":"windows"`) {
		t.Fatalf("auto, no samples: %d %s %+v", w.Code, w.Body, last())
	}
	// Longer than six hours stays on the windows even with samples.
	fb.hasSamples = true
	if w := get(t, mux, uQ+"&range=1d"); w.Code != 200 || last().Samples || last().Bucket != 5*time.Minute {
		t.Fatalf("1d: %d %+v", w.Code, last())
	}
	// A bucket the caller names wins over the probe: 5m stays on the windows, 1m is the samples.
	if w := get(t, mux, uQ+"&range=1h&bucket=5m"); w.Code != 200 || last().Samples {
		t.Fatalf("explicit 5m: %d %+v", w.Code, last())
	}
	if w := get(t, mux, uQ+"&range=1h&bucket=1m"); w.Code != 200 || !last().Samples || last().Bucket != time.Minute {
		t.Fatalf("explicit 1m: %d %+v", w.Code, last())
	}
	if w := get(t, mux, uQ+"&range=1d&bucket=1m"); w.Code != 400 {
		t.Fatalf("a day of minutes is 1440 points, over the cap: %d", w.Code)
	}
}

func TestUtilizationOneMinuteLimits(t *testing.T) {
	mux, fb := sampleServer(t, 30)
	// 1m points are capped like every bucket: 1000 minutes is 16h40.
	if w := get(t, mux, uQ+"&from=2026-12-13T00:00:00Z&to=2026-12-14T00:00:00Z&bucket=1m"); w.Code != 400 || !strings.Contains(w.Body.String(), "at most 1000") {
		t.Errorf("24h of minutes: %d %s", w.Code, w.Body)
	}
	if w := get(t, mux, uQ+"&from=2026-12-13T12:00:00Z&to=2026-12-14T04:00:00Z&bucket=1m"); w.Code != 200 {
		t.Errorf("16h of minutes: %d %s", w.Code, w.Body)
	}
	// Raw minutes older than the retention are refused by name, with the way out; an hourly bucket is served from the rollup.
	old := "&from=2026-10-01T00:00:00Z&to=2026-10-01T06:00:00Z"
	if w := get(t, mux, uQ+old+"&bucket=1m"); w.Code != 400 || !strings.Contains(w.Body.String(), "30 days") || !strings.Contains(w.Body.String(), "bucket=1h") {
		t.Errorf("old range at 1m: %d %s", w.Code, w.Body)
	}
	n := len(fb.rollupAsked)
	if w := get(t, mux, uQ+old+"&source=samples&bucket=1h"); w.Code != 200 || len(fb.rollupAsked) != n+1 || !fb.rollupAsked[n].Samples {
		t.Errorf("old range from the rollup: %d %s", w.Code, w.Body)
	}
	// source=samples with no bucket is one point per minute up to six hours, the usual buckets beyond
	if w := get(t, mux, uQ+"&range=1h&source=samples"); w.Code != 200 || fb.utilAsked[len(fb.utilAsked)-1].Bucket != time.Minute {
		t.Errorf("source=samples 1h: %d", w.Code)
	}
	if w := get(t, mux, uQ+"&range=7d&source=samples"); w.Code != 200 || fb.rollupAsked[len(fb.rollupAsked)-1].Bucket != time.Hour {
		t.Errorf("source=samples 7d: %d", w.Code)
	}
	for _, q := range []string{"&source=other", "&bucket=2m"} {
		if w := get(t, mux, uQ+"&range=1h"+q); w.Code != 400 {
			t.Errorf("%s: %d", q, w.Code)
		}
	}
}
