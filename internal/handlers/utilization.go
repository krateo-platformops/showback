package handlers

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/krateo-platformops/showback/internal/store"
)

// GET /v1/utilization: how much of each metric was used over a range, from the stored windows and nothing else. Per metric: the average
// and the peak of the windows that start in [from, to), and the newest window's value; with a tenant named, also the series of the same
// three per bucket. Guarded like the other per-tenant reads: a read that names a tenant needs no token (the tenant RESTAction guard pins
// it), a read across tenants needs the signed-in admin's token (crossTenantRead).

// The window is range (a preset, ending now) or from and to (RFC 3339); when from and to are both given they win over range.

// Presets of the range parameter, and the buckets of the series.
var utilPresets = map[string]time.Duration{"1h": time.Hour, "1d": 24 * time.Hour, "7d": 7 * 24 * time.Hour, "30d": 30 * 24 * time.Hour}
var utilBuckets = map[string]time.Duration{"1m": time.Minute, "5m": 5 * time.Minute, "1h": time.Hour, "1d": 24 * time.Hour}

// sampleSpan is the longest range that is drawn by default at one point per minute (360 points) when one-minute samples exist for it.
const sampleSpan = 6 * time.Hour

// maxUtilPoints caps the buckets of one range (range / bucket), whether or not the series is asked for.
const maxUtilPoints = 1000

// defaultBucket is the bucket of a range that names none: 5 minutes up to a day, an hour up to a week, a day beyond.
func defaultBucket(span time.Duration) time.Duration {
	switch {
	case span <= 24*time.Hour:
		return 5 * time.Minute
	case span <= 7*24*time.Hour:
		return time.Hour
	}
	return 24 * time.Hour
}

// parseUtilization validates the query of GET /v1/utilization; every refusal is a 400.
func (h *handler) parseUtilization(q map[string][]string) (store.UtilParams, error) {
	var p store.UtilParams
	if err := only(q, "tenant", "composition_id", "by", "range", "from", "to", "bucket", "series", "source"); err != nil {
		return p, err
	}
	get := func(k string) (string, error) { return one(q, k, false) }
	var err error
	if p.Tenant, err = get("tenant"); err != nil {
		return p, err
	}
	if p.CompositionID, err = get("composition_id"); err != nil {
		return p, err
	}
	by, err := get("by")
	if err != nil {
		return p, err
	}
	switch by {
	case "":
	case "composition":
		p.ByComposition = true
	default:
		return p, errors.New("by must be composition")
	}
	if (p.CompositionID != "" || p.ByComposition) && p.Tenant == "" {
		return p, errors.New("a composition read needs tenant")
	}
	if p.CompositionID != "" && p.ByComposition {
		return p, errors.New("composition_id and by=composition are exclusive")
	}
	if _, set := q["tenant"]; set && p.Tenant == "" {
		return p, errors.New("tenant is empty")
	}

	rng, err := get("range")
	if err != nil {
		return p, err
	}
	fromS, err := get("from")
	if err != nil {
		return p, err
	}
	toS, err := get("to")
	if err != nil {
		return p, err
	}
	now := h.now().UTC()
	// from and to together win over range, which is then ignored (not validated): a page that keeps a preset Select next to a date picker
	// sends both. One of the two alone is refused, with or without range.
	switch {
	case (fromS != "") != (toS != ""):
		return p, errors.New("give both from and to, or range")
	case fromS != "":
		for _, f := range []struct {
			name, v string
			dst     *time.Time
		}{{"from", fromS, &p.From}, {"to", toS, &p.To}} {
			t, err := time.Parse(time.RFC3339, f.v)
			if err != nil {
				return p, fmt.Errorf("%s must be RFC3339 (e.g. 2026-01-01T00:00:00Z)", f.name)
			}
			*f.dst = t.UTC()
		}
	case rng != "":
		d, ok := utilPresets[rng]
		if !ok {
			return p, errors.New("range must be 1h, 1d, 7d or 30d")
		}
		p.From, p.To = now.Add(-d), now
	default:
		return p, errors.New("give range (1h, 1d, 7d, 30d) or both from and to")
	}
	if !p.From.Before(p.To) {
		return p, errors.New("from must be before to")
	}
	span := p.To.Sub(p.From)
	if span > maxSumRange {
		return p, errors.New("the range must not exceed 400 days")
	}

	b, err := get("bucket")
	if err != nil {
		return p, err
	}
	src, err := get("source")
	if err != nil {
		return p, err
	}
	switch src {
	case "", "windows":
	case "samples":
		p.Samples = true
	default:
		return p, errors.New("source must be windows or samples")
	}
	p.Bucket = defaultBucket(span)
	if p.Samples && span <= sampleSpan {
		p.Bucket = time.Minute
	}
	p.BucketAuto = b == ""
	if b != "" {
		d, ok := utilBuckets[b]
		if !ok {
			return p, errors.New("bucket must be 1m, 5m, 1h or 1d")
		}
		p.Bucket = d
		// A one-minute bucket exists only in the samples.
		if d == time.Minute {
			p.Samples = true
		}
	}
	if points := (span + p.Bucket - 1) / p.Bucket; points > maxUtilPoints {
		return p, fmt.Errorf("the range holds %d buckets of %s, at most %d are served: use a larger bucket or a shorter range", points, p.Bucket, maxUtilPoints)
	}

	s, err := get("series")
	if err != nil {
		return p, err
	}
	switch s {
	case "":
		p.Series = p.Tenant != "" && !p.ByComposition
	case "true":
		p.Series = true
	case "false":
	default:
		return p, errors.New("series must be true or false")
	}
	if p.Series && p.Tenant == "" {
		return p, errors.New("series needs tenant (a read across tenants returns the summary only)")
	}
	return p, nil
}

func (h *handler) utilization(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	p, err := h.parseUtilization(q)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if p.Tenant == "" && !h.crossTenantRead(w, r) {
		return
	}
	// Raw rows older than the retention are gone: a range that starts before it would be silently partial.
	if m := h.st.RawMonths(); m > 0 {
		if oldest := h.now().UTC().AddDate(0, -m, 0); p.From.Before(oldest) {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("from %s is older than the raw retention of %d months: usage before %s has been deleted", p.From.Format(time.RFC3339), m, oldest.Format(time.RFC3339)))
			return
		}
	}
	// A request that names no source and no bucket is drawn at one point per minute when the tenant has samples for a short range: the
	// finest data there is. Without samples in the range (the feed is off, or the range is older) it is the stored windows, as before.
	if !p.Samples && p.BucketAuto && p.Tenant != "" && p.To.Sub(p.From) <= sampleSpan && h.st.SamplesEnabled() &&
		!p.From.Before(h.now().UTC().AddDate(0, 0, -h.st.SamplesDays())) {
		if has, err := h.st.HasSamples(r.Context(), p.Tenant, p.From, p.To); err != nil {
			h.log.Error("sample probe failed", slog.Any("err", err))
		} else if has {
			p.Samples, p.Bucket = true, time.Minute
		}
	}
	if p.Samples {
		if !h.st.SamplesEnabled() {
			writeErr(w, http.StatusBadRequest, errors.New("one-minute samples are off on this showback (samples retention is 0)"))
			return
		}
		// The raw minutes are kept samplesDays; a bucket of an hour or more reads the hourly rollup, which outlives them.
		if d := h.st.SamplesDays(); p.Bucket < time.Hour {
			if oldest := h.now().UTC().AddDate(0, 0, -d); p.From.Before(oldest) {
				writeErr(w, http.StatusBadRequest, fmt.Errorf("from %s is older than the %d days one-minute samples are kept (since %s): use bucket=1h or 1d for an older range", p.From.Format(time.RFC3339), d, oldest.Format(time.RFC3339)))
				return
			}
		}
	}
	read := h.st.Utilization
	if p.Samples && p.Bucket >= time.Hour {
		read = h.st.UtilizationRollup
	}
	items, err := read(r.Context(), p)
	if err != nil {
		h.log.Error("utilization read failed", slog.Any("err", err))
		writeErr(w, http.StatusInternalServerError, errors.New("utilization read failed"))
		return
	}
	if items == nil {
		items = []store.UtilItem{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"from": p.From, "to": p.To, "bucketSeconds": int64(p.Bucket / time.Second), "source": utilSourceName(p), "items": items})
}

// utilSourceName says what the answer was read from, so a page can tell a one-minute series from the stored windows.
func utilSourceName(p store.UtilParams) string {
	if p.Samples {
		return "samples"
	}
	return "windows"
}
