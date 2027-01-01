package handlers

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"github.com/krateo-platformops/showback/internal/auth"
	"github.com/krateo-platformops/showback/internal/checker"
)

// Page reads: GET /v1/feeds, GET /v1/unattributed, GET /v1/composition-items and the page modes of GET /v1/resources.
//
// Read-auth model: the same as GET /v1/showback and GET /v1/pricelists (no token; network policy and the RESTAction guard decide who
// can reach them). A tenant page reaches them only through a RESTAction in its own namespace whose path the guard policy pins to its
// tenant; the tenant parameter is strict (given once, nothing unknown accepted) so a second value can never be smuggled in behind the
// pinned one. Only a RESTAction in the showback namespace (platform admins) leaves the tenant out of /v1/feeds and /v1/unattributed.

// maxField bounds the length of a tenant or composition id parameter.
const maxField = 256

// maxUnattributedRange bounds one GET /v1/unattributed.
const maxUnattributedRange = 7 * 24 * time.Hour

// one returns the single value of a query parameter; more than one is refused.
func one(q url.Values, k string, required bool) (string, error) {
	vs := q[k]
	if len(vs) > 1 {
		return "", fmt.Errorf("%s: given more than once", k)
	}
	v := ""
	if len(vs) == 1 {
		v = vs[0]
	}
	if required && v == "" {
		return "", fmt.Errorf("%s is required", k)
	}
	if len(v) > maxField {
		return "", fmt.Errorf("%s: longer than %d characters", k, maxField)
	}
	return v, nil
}

// crossTenantRead gates a read that names no tenant (every tenant, or no tenant at all, as the price list): it needs the signed-in user's
// JWT (issued by the platform's authn, forwarded by snowplow on an exportJwt stage), verified against authn's key, whose groups include a
// configured admin group (auth.adminGroups). A read that names exactly one tenant needs no token: the tenant RESTAction guard pins it.
// When it returns false the response is already written: 401 without a token or with one that does not verify, 403 for a valid token of a
// user that is not an admin (snowplow's own service identity among them). The token is never logged, stored or echoed.
func (h *handler) crossTenantRead(w http.ResponseWriter, r *http.Request) bool {
	if h.auth == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("authentication is not configured"))
		return false
	}
	if !h.auth.Enforcing() {
		return true
	}
	token, ok := bearerToken(r)
	if !ok {
		w.Header().Set("WWW-Authenticate", "Bearer")
		h.refused(r, http.StatusUnauthorized, auth.ReasonNoToken)
		writeErr(w, http.StatusUnauthorized, errors.New("a read across tenants needs the signed-in admin's token (an Authorization Bearer header); to read without one, name exactly one tenant with tenant=NAME"))
		return false
	}
	_, err := h.auth.VerifyAdmin(r.Context(), token)
	switch {
	case err == nil:
		return true
	case errors.Is(err, auth.ErrForbidden):
		// Nothing derived from the token is logged (not even the subject): the path and the reason are enough to audit.
		h.log.Warn("cross-tenant read denied: not an admin", slog.String("path", r.URL.Path), reasonAttr(auth.ReasonOf(err)))
		writeErr(w, http.StatusForbidden, errors.New("a read across tenants is for platform admins"))
	default:
		h.log.Warn("cross-tenant read: token refused", slog.String("path", r.URL.Path), reasonAttr(auth.ReasonOf(err)))
		w.Header().Set("WWW-Authenticate", "Bearer")
		writeErr(w, http.StatusUnauthorized, errors.New("invalid token"))
	}
	return false
}

// only refuses any query parameter outside the allowed ones.
func only(q url.Values, allowed ...string) error {
	for k := range q {
		ok := false
		for _, a := range allowed {
			ok = ok || k == a
		}
		if !ok {
			return fmt.Errorf("unknown parameter %q", k)
		}
	}
	return nil
}

type feedItem struct {
	Feed           string     `json:"feed"`
	Tenant         string     `json:"tenant"`
	Status         string     `json:"status"`
	Stale          bool       `json:"stale"`
	Retired        bool       `json:"retired"` // the tenant is gone (absent from the latest roster): the feed is not expected, never stale
	Class          string     `json:"class"`   // why a stale feed is not advancing; "" when it is fresh
	Detail         string     `json:"detail"`
	LastObservedAt *time.Time `json:"lastObservedAt"` // null when the feed never completed a snapshot
	FirstSeenAt    time.Time  `json:"firstSeenAt"`
	AgeSeconds     int64      `json:"ageSeconds"`
	LimitSeconds   int64      `json:"limitSeconds"`
}

// GET /v1/feeds[?tenant=<t>]: the freshness of every feed of the tenant (every tenant when none is named), judged by the limits of the
// checker: stale when no heartbeat ok within the feed's limit, with the failure class the reader last reported.
func (h *handler) listFeeds(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if err := only(q, "tenant"); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	tenant, err := one(q, "tenant", false)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if tenant == "" && !h.crossTenantRead(w, r) {
		return
	}
	states, err := h.st.FeedStatesOf(r.Context(), tenant)
	if err != nil {
		h.log.Error("feeds read failed", slog.Any("err", err))
		writeErr(w, http.StatusInternalServerError, errors.New("feeds read failed"))
		return
	}
	now := h.now()
	out := make([]feedItem, 0, len(states))
	for _, f := range states {
		v := checker.Evaluate(f, now, h.fresh)
		it := feedItem{Feed: f.Feed, Tenant: f.Tenant, Status: f.Status, Stale: v.Stale, Retired: v.Retired, Class: v.Class, Detail: f.Detail,
			FirstSeenAt: f.FirstSeenAt.UTC(), AgeSeconds: int64(v.Age.Seconds()), LimitSeconds: int64(v.Limit.Seconds())}
		if !f.Never() {
			t := f.LastObservedAt.UTC()
			it.LastObservedAt = &t
		}
		out = append(out, it)
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": out})
}

type unattributedItem struct {
	Feed         string    `json:"feed"`
	Tenant       string    `json:"tenant"`
	Metric       string    `json:"metric"`
	WindowStart  time.Time `json:"windowStart"`
	WindowEnd    time.Time `json:"windowEnd"`
	Unit         string    `json:"unit"`
	Observed     float64   `json:"observed"`
	Attributed   float64   `json:"attributed"`
	Unattributed float64   `json:"unattributed"`
}

// GET /v1/unattributed?from&to[&tenant=<t>]: the lines of the unattributed view over the closed windows of [from, to) where what a feed
// observed and what was attributed differ by more than float noise. from and to are RFC3339, to - from at most 7 days.
func (h *handler) listUnattributed(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if err := only(q, "tenant", "from", "to"); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	tenant, err := one(q, "tenant", false)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if tenant == "" && !h.crossTenantRead(w, r) {
		return
	}
	var from, to time.Time
	for _, f := range []struct {
		name string
		dst  *time.Time
	}{{"from", &from}, {"to", &to}} {
		v, err := one(q, f.name, true)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("%s must be RFC3339 (e.g. 2026-01-01T00:00:00Z)", f.name))
			return
		}
		*f.dst = t.UTC()
	}
	if !from.Before(to) {
		writeErr(w, http.StatusBadRequest, errors.New("from must be before to"))
		return
	}
	if to.Sub(from) > maxUnattributedRange {
		writeErr(w, http.StatusBadRequest, errors.New("the range must not exceed 7 days"))
		return
	}
	rows, err := h.st.UnattributedOf(r.Context(), tenant, from, to)
	if err != nil {
		h.log.Error("unattributed read failed", slog.Any("err", err))
		writeErr(w, http.StatusInternalServerError, errors.New("unattributed read failed"))
		return
	}
	out := make([]unattributedItem, 0, len(rows))
	for _, u := range rows {
		out = append(out, unattributedItem{Feed: u.Feed, Tenant: u.Tenant, Metric: u.Metric, WindowStart: u.WindowStart.UTC(), WindowEnd: u.WindowEnd.UTC(),
			Unit: u.Unit, Observed: u.Observed, Attributed: u.Attributed, Unattributed: u.Unattributed})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": out})
}

// GET /v1/composition-items?tenant=<t>&composition_id=<id>&from&to: what one composition amounted to over [from, to): per (metric, class)
// the quantity, the unit price and the cost, read from the deduplicated rated records. from and to are RFC3339 or YYYY-MM-DD, to - from at
// most 400 days. An unpriced line has cost null (a tariff gap, never a zero).
func (h *handler) compositionItems(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if err := only(q, "tenant", "composition_id", "from", "to"); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	tenant, err := one(q, "tenant", true)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	comp, err := one(q, "composition_id", true)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	var from, to time.Time
	for _, f := range []struct {
		name string
		dst  *time.Time
	}{{"from", &from}, {"to", &to}} {
		v, err := one(q, f.name, true)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		t, err := parseTime(v)
		if err != nil {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("%s: %w", f.name, err))
			return
		}
		*f.dst = t
	}
	if !from.Before(to) {
		writeErr(w, http.StatusBadRequest, errors.New("from must be before to"))
		return
	}
	if to.Sub(from) > maxSumRange {
		writeErr(w, http.StatusBadRequest, errors.New("the range must not exceed 400 days"))
		return
	}
	items, err := h.st.CompositionItems(r.Context(), tenant, comp, from, to)
	if err != nil {
		h.log.Error("composition items failed", slog.Any("err", err))
		writeErr(w, http.StatusInternalServerError, errors.New("composition items failed"))
		return
	}
	inLedger := h.inLedger(r.Context())
	for i := range items {
		it := &items[i]
		it.Figure = h.metrics.Of(it.Metric, []string{it.Unit}, it.Quantity, &it.LevelHours, inLedger)
		if it.Cost != nil && it.Usage != nil && *it.Usage != 0 {
			p := *it.Cost / *it.Usage
			it.UsagePrice = &p
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}
