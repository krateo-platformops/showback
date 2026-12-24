// Package handlers exposes the ingest/query HTTP API of the showback engine.
package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/krateo-platformops/showback/internal/auth"
	"github.com/krateo-platformops/showback/internal/checker"
	"github.com/krateo-platformops/showback/internal/credit"
	"github.com/krateo-platformops/showback/internal/store"
)

// Routes registers all endpoints on a mux.
//
// Write endpoints (POST /v1/usage, POST /v1/pricelists, POST /v1/admin/rerate) are protected by
// az when its mode is enforce; mode off lifts that (tests only). A nil az refuses every write. Read endpoints are not: see the README.
func Routes(mux *http.ServeMux, st Backend, log *slog.Logger, az *auth.Authenticator, opts ...Option) {
	h := &handler{st: st, log: log, auth: az, fresh: checker.Config{}.WithDefaults(), now: func() time.Time { return time.Now().UTC() }}
	for _, o := range opts {
		o(h)
	}

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /readyz", h.readyz)
	// What this showback accepts that an older one refuses, for a writer that would otherwise find out by having a batch refused.
	// Public like /healthz: it says nothing about any tenant. A showback that predates it answers 404, which is the answer "no".
	mux.HandleFunc("GET /v1/capabilities", func(w http.ResponseWriter, _ *http.Request) {
		// resourceTags: POST /v1/resources takes `tags` on a revision, GET /v1/resources?open=true returns them, and the usage rows derived from the ledger carry them.
		writeJSON(w, http.StatusOK, map[string]any{"usagePieces": true, "usagePieceEpoch": true, "usageSamples": h.st.SamplesEnabled(), "resourceTags": true})
	})

	mux.HandleFunc("POST /v1/usage", h.ingestUsage)
	mux.HandleFunc("POST /v1/pricelists", h.upsertPrices)
	mux.HandleFunc("GET /v1/pricelists", h.listPrices)
	mux.HandleFunc("GET /v1/showback", h.queryShowback)
	mux.HandleFunc("GET /v1/tags", h.listTags)
	mux.HandleFunc("POST /v1/admin/rerate", h.rerate)
	mux.HandleFunc("POST /v1/admin/remeter", h.remeter)
	mux.HandleFunc("GET /v1/usage/sum", h.usageSum)
	mux.HandleFunc("GET /v1/observed/sum", h.observedSum)

	// Composition-level showback: the resource ledger, the observed denominators and the feed heartbeats.
	mux.HandleFunc("POST /v1/resources", h.ingestResources)
	mux.HandleFunc("GET /v1/resources", h.openResources)
	mux.HandleFunc("POST /v1/observed", h.ingestObserved)
	mux.HandleFunc("POST /v1/samples", h.ingestSamples)
	mux.HandleFunc("POST /v1/heartbeat", h.heartbeat)
	mux.HandleFunc("POST /v1/roster", h.roster)

	// Reads for the portal pages. Like GET /v1/showback they carry no credential: a tenant page reads them through a RESTAction the
	// guard policy pins to its tenant, and only the platform's own RESTActions may leave the tenant out (see the README).
	mux.HandleFunc("GET /v1/feeds", h.listFeeds)
	mux.HandleFunc("GET /v1/unattributed", h.listUnattributed)
	mux.HandleFunc("GET /v1/composition-items", h.compositionItems)
	// Utilization over a range (average, peak and latest of the stored windows, bucketed): see utilization.go. Like the reads above.
	mux.HandleFunc("GET /v1/utilization", h.utilization)
	// The tenant's AI credit, from the credit state ConfigMap (see credit.go): per tenant only, no token, like the reads above.
	mux.HandleFunc("GET /v1/credit", h.creditRead)
	// The tenant's own budgets (see budgets.go): per tenant only, no token, like the credit.
	mux.HandleFunc("GET /v1/budgets", h.budgetsRead)
}

// Option configures Routes.
type Option func(*handler)

// WithReady keeps GET /readyz at 503 while check returns an error (the start-up wait for ClickHouse and the migration).
func WithReady(check func() error) Option { return func(h *handler) { h.ready = check } }

// WithFreshness sets the limits GET /v1/feeds judges a feed's freshness by: the checker's, so the page and the alert agree.
func WithFreshness(c checker.Config) Option {
	return func(h *handler) { h.fresh = c.WithDefaults() }
}

// WithCredit sets where GET /v1/credit reads the credit state from. Without it that endpoint answers 503.
func WithCredit(src credit.Source) Option {
	return func(h *handler) { h.credit = src }
}

// WithBudgets sets where GET /v1/budgets reads the budgets from. Without it that endpoint answers 503.
func WithBudgets(src BudgetSource) Option {
	return func(h *handler) { h.budgets = src }
}

// Backend is the part of the store the handlers use.
type Backend interface {
	Ping(ctx context.Context) error
	InsertUsage(ctx context.Context, records []store.UsageRecord) error
	UpsertPrices(ctx context.Context, entries []store.PriceEntry) error
	ListPrices(ctx context.Context) ([]store.PriceEntry, error)
	QueryShowback(ctx context.Context, q store.QueryParams) ([]store.ShowbackRow, error)
	QueryShowbackTags(ctx context.Context, q store.QueryParams) ([]store.ShowbackRow, error)
	TagCatalog(ctx context.Context, q store.QueryParams) ([]store.TagCatalogEntry, error)
	Rerate(ctx context.Context, from, to time.Time) error
	// RawMonths is the raw retention in months (0 = raw rows are kept forever).
	RawMonths() int
	UsageSum(ctx context.Context, p store.SumParams) (store.SumResult, error)
	ObservedSum(ctx context.Context, p store.ObservedSumParams) (store.ObservedSumResult, error)
	InsertRevisions(ctx context.Context, revs []store.ResourceRevision, source string) error
	OpenRevisions(ctx context.Context, tenant string) ([]store.ResourceRevision, error)
	CompositionResources(ctx context.Context, tenant, compositionID string) ([]store.ResourceRevision, error)
	Compositions(ctx context.Context, tenant string) ([]store.ResourceRevision, error)
	CompositionItems(ctx context.Context, tenant, compositionID string, from, to time.Time) ([]store.CompositionItem, error)
	FeedStatesOf(ctx context.Context, tenant string) ([]store.FeedState, error)
	UnattributedOf(ctx context.Context, tenant string, from, to time.Time) ([]store.UnattributedRow, error)
	Utilization(ctx context.Context, p store.UtilParams) ([]store.UtilItem, error)
	InsertObserved(ctx context.Context, rows []store.Observed, source string) error
	// One-minute samples (see samples.go): off when SamplesDays is 0.
	SamplesEnabled() bool
	SamplesDays() int
	InsertSamples(ctx context.Context, rows []store.Sample) error
	HasSamples(ctx context.Context, tenant string, from, to time.Time) (bool, error)
	UtilizationRollup(ctx context.Context, p store.UtilParams) ([]store.UtilItem, error)
	RecordHeartbeat(ctx context.Context, h store.Heartbeat) error
	RecordRoster(ctx context.Context, r store.Roster) error
	Remeter(ctx context.Context, from, to time.Time) (store.DeriveResult, error)
}

type handler struct {
	st      Backend
	log     *slog.Logger
	auth    *auth.Authenticator
	fresh   checker.Config
	now     func() time.Time
	ready   func() error  // nil: always ready; set, a non-nil error keeps /readyz at 503 (the daemon is still waiting for ClickHouse)
	budgets BudgetSource  // nil: budgets are not configured (GET /v1/budgets answers 503)
	credit  credit.Source // nil: the credit state is not configured (GET /v1/credit answers 503)
}

func (h *handler) readyz(w http.ResponseWriter, r *http.Request) {
	if h.ready != nil {
		if err := h.ready(); err != nil {
			writeErr(w, http.StatusServiceUnavailable, err)
			return
		}
	}
	if err := h.st.Ping(r.Context()); err != nil {
		writeErr(w, http.StatusServiceUnavailable, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (h *handler) ingestUsage(w http.ResponseWriter, r *http.Request) {
	user, ok := h.authenticate(w, r)
	if !ok {
		return
	}
	var records []store.UsageRecord
	if err := decodeOneOrMany(r, &records); err != nil {
		writeErr(w, http.StatusBadRequest, withFieldHints(err, usageFieldHints))
		return
	}
	if len(records) == 0 {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("empty payload"))
		return
	}
	// Authorize the whole batch before anything is validated or stored. The default source of
	// a record that names none is checked like any other: nobody gets it for free.
	if h.auth.Enforcing() {
		for i := range records {
			src := records[i].EffectiveSource()
			if !h.auth.SourceAllowed(user, src) {
				h.log.Warn("usage write denied", slog.String("user", user), slog.String("source", src), slog.Int("record", i), reasonAttr(auth.ReasonSourceNotPermitted))
				msg := fmt.Sprintf("source %q is not permitted for %s", src, user)
				if records[i].Source == "" {
					msg = fmt.Sprintf("source %q (the default of a record without source) is not permitted for %s", src, user)
				}
				writeErr(w, http.StatusForbidden, errors.New(msg))
				return
			}
		}
	}
	for i := range records {
		if err := records[i].Validate(); err != nil {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("record %d: %w", i, err))
			return
		}
	}
	if err := h.st.InsertUsage(r.Context(), records); err != nil {
		h.log.Error("usage ingest failed", slog.Any("err", err))
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"ingested": len(records)})
}

func (h *handler) upsertPrices(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdmin(w, r) {
		return
	}
	var entries []store.PriceEntry
	if err := decodeOneOrMany(r, &entries); err != nil {
		writeErr(w, http.StatusBadRequest, withFieldHints(err, priceFieldHints))
		return
	}
	if len(entries) == 0 {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("empty payload"))
		return
	}
	for i := range entries {
		if err := entries[i].Validate(); err != nil {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("entry %d: %w", i, err))
			return
		}
	}
	if err := h.st.UpsertPrices(r.Context(), entries); err != nil {
		h.log.Error("price upsert failed", slog.Any("err", err))
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"upserted": len(entries)})
}

func (h *handler) listPrices(w http.ResponseWriter, r *http.Request) {
	// The price list is platform-wide: it belongs to no tenant, so reading it is a cross-tenant read.
	if !h.crossTenantRead(w, r) {
		return
	}
	out, err := h.st.ListPrices(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": out})
}

func (h *handler) queryShowback(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Has("service") {
		writeErr(w, http.StatusBadRequest, errors.New(`query parameter "service" was renamed to "blueprint": use ?blueprint=<name>`))
		return
	}
	if len(r.URL.Query()["tenant"]) > 1 {
		writeErr(w, http.StatusBadRequest, errors.New("tenant: given more than once"))
		return
	}
	if r.URL.Query().Get("tenant") == "" && !h.crossTenantRead(w, r) {
		return
	}
	q := store.QueryParams{
		Org:         r.URL.Query().Get("org"),
		Tenant:      r.URL.Query().Get("tenant"),
		Blueprint:   r.URL.Query().Get("blueprint"),
		Metric:      r.URL.Query().Get("metric"),
		Granularity: r.URL.Query().Get("granularity"),
		TagKey:      r.URL.Query().Get("tagKey"),
		TagValue:    r.URL.Query().Get("tagValue"),
	}
	if q.Granularity == "" {
		q.Granularity = "daily"
	}
	if q.Granularity != "daily" && q.Granularity != "monthly" {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("granularity must be daily or monthly"))
		return
	}
	var err error
	if q.From, err = parseTime(r.URL.Query().Get("from")); err != nil {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("from: %w", err))
		return
	}
	if q.To, err = parseTime(r.URL.Query().Get("to")); err != nil {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("to: %w", err))
		return
	}
	query := h.st.QueryShowback
	// Several tags (a tag filter, or more than one tagKey) read the per-tag-set rollup: tag=key:value (repeated, ANDed) selects, tagKey
	// (repeated) groups. One tagKey alone keeps the per-key rollup and its remainder.
	if tags, keys := r.URL.Query()["tag"], r.URL.Query()["tagKey"]; len(tags) > 0 || len(keys) > 1 {
		if q.TagValue != "" {
			writeErr(w, http.StatusBadRequest, errors.New("tagValue belongs to a single tagKey: with several tags use tag=key:value"))
			return
		}
		for _, f := range tags {
			k, v, ok := strings.Cut(f, ":")
			if !ok {
				writeErr(w, http.StatusBadRequest, fmt.Errorf("tag %q: use tag=key:value", f))
				return
			}
			q.TagFilters = append(q.TagFilters, store.TagFilter{Key: k, Value: v})
		}
		q.TagKeys, q.TagKey = keys, ""
		query = h.st.QueryShowbackTags
	}
	rows, err := query(r.Context(), q)
	if errors.Is(err, store.ErrTooManyRows) {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if err != nil {
		h.log.Error("showback query failed", slog.Any("err", err))
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": rows})
}

// GET /v1/tags: the tag keys and values found in [from, to) (default: this month so far is up to the caller; no range = everything), with the
// spend they carry. Read like GET /v1/showback: name one tenant, or send a reader token.
func (h *handler) listTags(w http.ResponseWriter, r *http.Request) {
	if len(r.URL.Query()["tenant"]) > 1 {
		writeErr(w, http.StatusBadRequest, errors.New("tenant: given more than once"))
		return
	}
	if r.URL.Query().Get("tenant") == "" && !h.crossTenantRead(w, r) {
		return
	}
	q := store.QueryParams{Org: r.URL.Query().Get("org"), Tenant: r.URL.Query().Get("tenant"), Blueprint: r.URL.Query().Get("blueprint"), Metric: r.URL.Query().Get("metric")}
	var err error
	if q.From, err = parseTime(r.URL.Query().Get("from")); err != nil {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("from: %w", err))
		return
	}
	if q.To, err = parseTime(r.URL.Query().Get("to")); err != nil {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("to: %w", err))
		return
	}
	items, err := h.st.TagCatalog(r.Context(), q)
	if err != nil {
		h.log.Error("tag catalogue failed", slog.Any("err", err))
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *handler) rerate(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdmin(w, r) {
		return
	}
	from, err := parseTime(r.URL.Query().Get("from"))
	if err != nil || from.IsZero() {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("from is required (RFC3339 or YYYY-MM-DD)"))
		return
	}
	to, err := parseTime(r.URL.Query().Get("to"))
	if err != nil || to.IsZero() {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("to is required (RFC3339 or YYYY-MM-DD)"))
		return
	}
	// Raw rows older than the retention are gone, so re-rating them would silently do nothing (and the
	// rollups of those days are history that is kept as it is). Refuse instead of answering 202.
	if m := h.st.RawMonths(); m > 0 {
		if oldest := time.Now().UTC().AddDate(0, -m, 0); from.Before(oldest) {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("from %s is older than the raw retention of %d months: raw usage before %s has been deleted and cannot be re-rated",
				from.UTC().Format(time.RFC3339), m, oldest.Format(time.RFC3339)))
			return
		}
	}
	if err := h.st.Rerate(r.Context(), from, to); err != nil {
		h.log.Error("rerate failed", slog.Any("err", err))
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"rerated": map[string]string{
		"from": from.UTC().Format(time.RFC3339),
		"to":   to.UTC().Format(time.RFC3339),
	}})
}

// decodeOneOrMany accepts both a single JSON object and a JSON array.
//
// Unknown fields are rejected. A misspelt field would otherwise be dropped and its value
// silently zeroed: {"price": 0.05} would upsert a price of 0, {"qty": 4} a usage of 0.
// The check has to run on the typed decode itself: a decoder that disallows unknown fields
// sees none while decoding into a json.RawMessage.
func decodeOneOrMany[T any](r *http.Request, out *[]T) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 32<<20))

	var raw json.RawMessage
	if err := dec.Decode(&raw); err != nil {
		return err
	}
	if len(raw) > 0 && raw[0] == '[' {
		return decodeStrict(raw, out)
	}
	var one T
	if err := decodeStrict(raw, &one); err != nil {
		return err
	}
	*out = []T{one}
	return nil
}

// usageFieldHints and priceFieldHints name the replacement of a field that no longer exists.
// There is no alias: a payload that still carries the old field is refused, not translated.
var (
	usageFieldHints = map[string]string{
		"service": `field "service" was renamed to "blueprint": send {"blueprint": "<name>"} instead`,
	}
	priceFieldHints = map[string]string{
		"service": `field "service" was renamed to "blueprint": send {"blueprint": "<name>"} instead`,
	}
)

// withFieldHints turns encoding/json's `unknown field "x"` into a message that names what to
// send instead, for the fields in hints.
func withFieldHints(err error, hints map[string]string) error {
	for field, hint := range hints {
		if strings.Contains(err.Error(), fmt.Sprintf("unknown field %q", field)) {
			return errors.New(hint)
		}
	}
	return err
}

// decodeStrict decodes raw into v, rejecting fields v does not declare.
func decodeStrict(raw json.RawMessage, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

func parseTime(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	return time.Parse("2006-01-02", s)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// refused logs one refusal (a 401 or a 403) with its reason: the path, the status and one value of the fixed set auth.Reasons. Nothing taken from
// the request but the path is in it: no token, no user, no claim, no group.
func (h *handler) refused(r *http.Request, status int, reason auth.Reason) {
	h.log.Warn("request refused", slog.String("path", r.URL.Path), slog.Int("status", status), reasonAttr(reason))
}

func reasonAttr(reason auth.Reason) slog.Attr { return slog.String("reason", string(reason)) }

func writeErr(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, map[string]string{"error": err.Error()})
}

// authenticate returns the caller of a write request. When it returns false the response is
// already written: 401 for a missing or invalid token, 503 when the token could not be checked
// (a 5xx so that a client retries instead of treating it as a refusal). The token is never logged.
func (h *handler) authenticate(w http.ResponseWriter, r *http.Request) (string, bool) {
	if h.auth == nil {
		// No Authenticator at all is a wiring bug, not "off": fail closed.
		writeErr(w, http.StatusServiceUnavailable, errors.New("authentication is not configured"))
		return "", false
	}
	if !h.auth.Enforcing() {
		return "", true
	}
	token, ok := bearerToken(r)
	if !ok {
		w.Header().Set("WWW-Authenticate", "Bearer")
		h.refused(r, http.StatusUnauthorized, auth.ReasonNoToken)
		writeErr(w, http.StatusUnauthorized, errors.New("authorization: Bearer <token> is required"))
		return "", false
	}
	user, err := h.auth.Authenticate(r.Context(), token)
	switch {
	case err == nil:
		return user, true
	case errors.Is(err, auth.ErrUnavailable):
		h.log.Error("token review failed", slog.Any("err", err))
		writeErr(w, http.StatusServiceUnavailable, errors.New("token review unavailable"))
	default:
		w.Header().Set("WWW-Authenticate", "Bearer")
		h.refused(r, http.StatusUnauthorized, auth.ReasonTokenRejected)
		writeErr(w, http.StatusUnauthorized, errors.New("invalid token"))
	}
	return "", false
}

// requireAdmin authenticates the caller and requires an admin writer entry.
func (h *handler) requireAdmin(w http.ResponseWriter, r *http.Request) bool {
	user, ok := h.authenticate(w, r)
	if !ok {
		return false
	}
	if h.auth.Enforcing() && !h.auth.IsAdmin(user) {
		h.log.Warn("admin write denied", slog.String("user", user), slog.String("path", r.URL.Path), reasonAttr(auth.ReasonNotAdminWriter))
		writeErr(w, http.StatusForbidden, fmt.Errorf("%s is not an admin writer", user))
		return false
	}
	return true
}

func bearerToken(r *http.Request) (string, bool) {
	const prefix = "bearer "
	v := r.Header.Get("Authorization")
	if len(v) <= len(prefix) || !strings.EqualFold(v[:len(prefix)], prefix) {
		return "", false
	}
	t := strings.TrimSpace(v[len(prefix):])
	return t, t != ""
}

// maxSumRange bounds one usage sum.
const maxSumRange = 400 * 24 * time.Hour

// maxSumField bounds the length of the tenant, metric and source parameters.
const maxSumField = 256

// parseSum reads and strictly validates the query of GET /v1/usage/sum: tenant, metric, from and
// to are required, source is optional, nothing else is accepted, from and to are RFC3339 with
// from < to, and the range is at most 400 days.
func parseSum(r *http.Request) (store.SumParams, error) {
	return parseSumQuery(r, "source")
}

// parseSumQuery is parseSum with the name of the one optional filter: "source" for GET /v1/usage/sum, "feed" for GET /v1/observed/sum
// (its value comes back in the Source field of the result and is validated by the caller).
func parseSumQuery(r *http.Request, optional string) (store.SumParams, error) {
	q := r.URL.Query()
	for k := range q {
		switch k {
		case "tenant", "metric", "from", "to", optional:
		default:
			return store.SumParams{}, fmt.Errorf("unknown parameter %q", k)
		}
	}
	one := func(k string, required bool) (string, error) {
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
		if len(v) > maxSumField {
			return "", fmt.Errorf("%s: longer than %d characters", k, maxSumField)
		}
		return v, nil
	}
	var p store.SumParams
	var err error
	if p.Tenant, err = one("tenant", true); err != nil {
		return p, err
	}
	if p.Metric, err = one("metric", true); err != nil {
		return p, err
	}
	if p.Source, err = one(optional, false); err != nil {
		return p, err
	}
	for _, f := range []struct {
		name string
		dst  *time.Time
	}{{"from", &p.From}, {"to", &p.To}} {
		v, err := one(f.name, true)
		if err != nil {
			return p, err
		}
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			return p, fmt.Errorf("%s must be RFC3339 (e.g. 2026-01-01T00:00:00Z)", f.name)
		}
		*f.dst = t.UTC()
	}
	if !p.From.Before(p.To) {
		return p, errors.New("from must be before to")
	}
	if p.To.Sub(p.From) > maxSumRange {
		return p, errors.New("the range must not exceed 400 days")
	}
	return p, nil
}

// usageSum answers GET /v1/usage/sum: the exact total of raw usage, independent of pricing.
// It is authenticated like the writes; a caller must be a listed reader of the metric.
func (h *handler) usageSum(w http.ResponseWriter, r *http.Request) {
	user, ok := h.authenticate(w, r)
	if !ok {
		return
	}
	if h.auth.Enforcing() && !h.auth.IsReader(user) {
		h.log.Warn("usage read denied", slog.String("user", user), reasonAttr(auth.ReasonNotReader))
		writeErr(w, http.StatusForbidden, fmt.Errorf("%s is not a reader", user))
		return
	}
	p, err := parseSum(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if h.auth.Enforcing() && !h.auth.MetricReadable(user, p.Metric) {
		h.log.Warn("usage read denied", slog.String("user", user), slog.String("metric", p.Metric), reasonAttr(auth.ReasonMetricNotReadable))
		writeErr(w, http.StatusForbidden, fmt.Errorf("%s may not read metric %q", user, p.Metric))
		return
	}
	res, err := h.st.UsageSum(r.Context(), p)
	switch {
	case errors.Is(err, store.ErrMixedUnits):
		writeErr(w, http.StatusConflict, err)
		return
	case err != nil:
		h.log.Error("usage sum failed", slog.Any("err", err))
		writeErr(w, http.StatusInternalServerError, errors.New("usage sum failed"))
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// observedSum answers GET /v1/observed/sum: the exact total of what a feed saw (the observed rows of POST /v1/observed, the pieces of
// a window summed), for a tenant and a metric over [from, to) on the window start. Same caller rule as usageSum: authenticated, a listed
// reader, and allowed the metric by name. `feed` (compute, external or llm) is optional.
func (h *handler) observedSum(w http.ResponseWriter, r *http.Request) {
	user, ok := h.authenticate(w, r)
	if !ok {
		return
	}
	if h.auth.Enforcing() && !h.auth.IsReader(user) {
		h.log.Warn("observed read denied", slog.String("user", user), reasonAttr(auth.ReasonNotReader))
		writeErr(w, http.StatusForbidden, fmt.Errorf("%s is not a reader", user))
		return
	}
	sp, err := parseSumQuery(r, "feed")
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if sp.Source != "" && !store.ValidFeed(sp.Source) {
		writeErr(w, http.StatusBadRequest, errors.New("feed must be compute, external or llm"))
		return
	}
	if h.auth.Enforcing() && !h.auth.MetricReadable(user, sp.Metric) {
		h.log.Warn("observed read denied", slog.String("user", user), slog.String("metric", sp.Metric), reasonAttr(auth.ReasonMetricNotReadable))
		writeErr(w, http.StatusForbidden, fmt.Errorf("%s may not read metric %q", user, sp.Metric))
		return
	}
	res, err := h.st.ObservedSum(r.Context(), store.ObservedSumParams{Tenant: sp.Tenant, Metric: sp.Metric, Feed: sp.Source, From: sp.From, To: sp.To})
	switch {
	case errors.Is(err, store.ErrMixedUnits):
		writeErr(w, http.StatusConflict, err)
		return
	case err != nil:
		h.log.Error("observed sum failed", slog.Any("err", err))
		writeErr(w, http.StatusInternalServerError, errors.New("observed sum failed"))
		return
	}
	writeJSON(w, http.StatusOK, res)
}
