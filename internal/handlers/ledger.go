package handlers

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/krateo-platformops/showback/internal/auth"
	"github.com/krateo-platformops/showback/internal/store"
)

// maxBatch bounds the rows of one POST /v1/resources or /v1/observed.
const maxBatch = 20000

// decodeBody reads one JSON document into v, refusing unknown fields and trailing content.
func decodeBody(r *http.Request, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 32<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("unexpected content after the JSON document")
	}
	return nil
}

// requireLedgerReader authenticates the caller and requires the ledger-reader writer source. When it returns false the response is
// already written.
func (h *handler) requireLedgerReader(w http.ResponseWriter, r *http.Request) bool {
	user, ok := h.authenticate(w, r)
	if !ok {
		return false
	}
	if h.auth.Enforcing() && !h.auth.SourceAllowed(user, store.SourceLedgerReader) {
		h.log.Warn("ledger write denied", slog.String("user", user), slog.String("path", r.URL.Path), reasonAttr(auth.ReasonSourceNotPermitted))
		writeErr(w, http.StatusForbidden, fmt.Errorf("source %q is not permitted for %s", store.SourceLedgerReader, user))
		return false
	}
	return true
}

// POST /v1/resources: {"revisions": [ResourceRevision]}. Source ledger-reader.
func (h *handler) ingestResources(w http.ResponseWriter, r *http.Request) {
	if !h.requireLedgerReader(w, r) {
		return
	}
	var body struct {
		Revisions []store.ResourceRevision `json:"revisions"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if len(body.Revisions) == 0 {
		writeErr(w, http.StatusBadRequest, errors.New("empty payload"))
		return
	}
	if len(body.Revisions) > maxBatch {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("more than %d revisions in one request", maxBatch))
		return
	}
	for i := range body.Revisions {
		if err := body.Revisions[i].Validate(); err != nil {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("revision %d: %w", i, err))
			return
		}
	}
	if err := h.st.InsertRevisions(r.Context(), body.Revisions, store.SourceLedgerReader); err != nil {
		h.log.Error("resource ingest failed", slog.Any("err", err))
		writeErr(w, http.StatusInternalServerError, errors.New("resource ingest failed"))
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"ingested": len(body.Revisions)})
}

// GET /v1/resources has two modes, told apart by their parameters:
//
//	?tenant=<t>&open=true                       the open rows of the tenant; the ledger-reader writer only (what a reader diffs against).
//	?tenant=<t>&composition_id=<id>             one composition's own resource and the resources it owns, current and ended.
//	?tenant=<t>&type=composition                every composition of the tenant, current and ended (the names the Costs page shows).
//
// The second and third are page reads: like GET /v1/showback they carry no credential, the tenant is required (exactly once) and a
// tenant page's RESTAction is pinned to its own tenant by the guard policy.
func (h *handler) openResources(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Has("open") {
		h.openRows(w, r)
		return
	}
	for k := range q {
		switch k {
		case "tenant", "composition_id", "type":
		default:
			writeErr(w, http.StatusBadRequest, fmt.Errorf("unknown parameter %q", k))
			return
		}
	}
	tenant, err := one(q, "tenant", true)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	comp, err := one(q, "composition_id", false)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	typ, err := one(q, "type", false)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	var rows []store.ResourceRevision
	switch {
	case comp != "" && typ == "":
		rows, err = h.st.CompositionResources(r.Context(), tenant, comp)
	case comp == "" && typ == store.TypeComposition:
		rows, err = h.st.Compositions(r.Context(), tenant)
	default:
		writeErr(w, http.StatusBadRequest, errors.New("give open=true (ledger reader), composition_id=<id>, or type=composition"))
		return
	}
	if err != nil {
		h.log.Error("resources read failed", slog.Any("err", err))
		writeErr(w, http.StatusInternalServerError, errors.New("resources read failed"))
		return
	}
	if rows == nil {
		rows = []store.ResourceRevision{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": rows})
}

// openRows is GET /v1/resources?tenant=<t>&open=true: the newest revision of every resource of the tenant that has not ended.
func (h *handler) openRows(w http.ResponseWriter, r *http.Request) {
	if !h.requireLedgerReader(w, r) {
		return
	}
	q := r.URL.Query()
	for k := range q {
		switch k {
		case "tenant", "open":
		default:
			writeErr(w, http.StatusBadRequest, fmt.Errorf("unknown parameter %q", k))
			return
		}
	}
	tenant := q.Get("tenant")
	if tenant == "" || len(q["tenant"]) > 1 {
		writeErr(w, http.StatusBadRequest, errors.New("tenant is required, once"))
		return
	}
	if q.Get("open") != "true" || len(q["open"]) > 1 {
		writeErr(w, http.StatusBadRequest, errors.New("open=true is required: the open rows are the only ledger read"))
		return
	}
	rows, err := h.st.OpenRevisions(r.Context(), tenant)
	if err != nil {
		h.log.Error("open resources failed", slog.Any("err", err))
		writeErr(w, http.StatusInternalServerError, errors.New("open resources failed"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": rows})
}

// POST /v1/observed: {"rows": [Observed]}. Source ledger-reader.
func (h *handler) ingestObserved(w http.ResponseWriter, r *http.Request) {
	if !h.requireLedgerReader(w, r) {
		return
	}
	var body struct {
		Rows []store.Observed `json:"rows"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if len(body.Rows) == 0 {
		writeErr(w, http.StatusBadRequest, errors.New("empty payload"))
		return
	}
	if len(body.Rows) > maxBatch {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("more than %d rows in one request", maxBatch))
		return
	}
	for i := range body.Rows {
		if err := body.Rows[i].Validate(); err != nil {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("row %d: %w", i, err))
			return
		}
	}
	if err := h.st.InsertObserved(r.Context(), body.Rows, store.SourceLedgerReader); err != nil {
		h.log.Error("observed ingest failed", slog.Any("err", err))
		writeErr(w, http.StatusInternalServerError, errors.New("observed ingest failed"))
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"ingested": len(body.Rows)})
}

// POST /v1/heartbeat: one Heartbeat. Only status ok advances the watermark of the feed.
func (h *handler) heartbeat(w http.ResponseWriter, r *http.Request) {
	if !h.requireLedgerReader(w, r) {
		return
	}
	var hb store.Heartbeat
	if err := decodeBody(r, &hb); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if err := hb.Validate(); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if err := h.st.RecordHeartbeat(r.Context(), hb); err != nil {
		h.log.Error("heartbeat failed", slog.Any("err", err))
		writeErr(w, http.StatusInternalServerError, errors.New("heartbeat failed"))
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"feed": hb.Feed, "tenant": hb.Tenant, "status": hb.Status})
}

// POST /v1/roster: the tenants the reader found alive in one complete listing. A tenant absent from the latest roster is retired: its
// feeds are no longer expected to report, so they are never stale. A reader posts it only from a successful, complete listing.
func (h *handler) roster(w http.ResponseWriter, r *http.Request) {
	if !h.requireLedgerReader(w, r) {
		return
	}
	var ro store.Roster
	if err := decodeBody(r, &ro); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if err := ro.Validate(); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if err := h.st.RecordRoster(r.Context(), ro); err != nil {
		h.log.Error("roster failed", slog.Any("err", err))
		writeErr(w, http.StatusInternalServerError, errors.New("roster failed"))
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"tenants": len(ro.Tenants)})
}

// POST /v1/admin/remeter?from&to: re-derive the ledger windows of the range (after a ledger correction, or an outage longer than the
// derivation lookback), then re-rate it. Admin writers only. The range is refused beyond the raw retention, as for rerate.
func (h *handler) remeter(w http.ResponseWriter, r *http.Request) {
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
	if !to.After(from) {
		writeErr(w, http.StatusBadRequest, errors.New("to must be after from"))
		return
	}
	if m := h.st.RawMonths(); m > 0 {
		if oldest := time.Now().UTC().AddDate(0, -m, 0); from.Before(oldest) {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("from %s is older than the raw retention of %d months: raw usage before %s has been deleted and cannot be re-metered",
				from.UTC().Format(time.RFC3339), m, oldest.Format(time.RFC3339)))
			return
		}
	}
	res, err := h.st.Remeter(r.Context(), from, to)
	if err != nil {
		h.log.Error("remeter failed", slog.Any("err", err))
		writeErr(w, http.StatusInternalServerError, errors.New("remeter failed"))
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"remetered": map[string]any{
		"from":    from.UTC().Format(time.RFC3339),
		"to":      to.UTC().Format(time.RFC3339),
		"derived": res.Written,
	}})
}

// POST /v1/samples: {"rows": [Sample]}. One-minute utilization samples, a monitoring series that is never rated. Each row names the source
// it is posted under, authorized like a usage record's (auth.writers[].sources). Refused with 503 while samples are off.
func (h *handler) ingestSamples(w http.ResponseWriter, r *http.Request) {
	user, ok := h.authenticate(w, r)
	if !ok {
		return
	}
	if !h.st.SamplesEnabled() {
		writeErr(w, http.StatusServiceUnavailable, errors.New("one-minute samples are off on this showback (samples retention is 0)"))
		return
	}
	var body struct {
		Rows []store.Sample `json:"rows"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if len(body.Rows) == 0 {
		writeErr(w, http.StatusBadRequest, errors.New("empty payload"))
		return
	}
	if len(body.Rows) > maxBatch {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("more than %d rows in one request", maxBatch))
		return
	}
	// Authorize the whole batch before anything is stored.
	if h.auth.Enforcing() {
		for i := range body.Rows {
			if src := body.Rows[i].Source; !h.auth.SourceAllowed(user, src) {
				h.log.Warn("sample write denied", slog.String("user", user), slog.String("source", src), slog.Int("row", i), reasonAttr(auth.ReasonSourceNotPermitted))
				writeErr(w, http.StatusForbidden, fmt.Errorf("source %q is not permitted for %s", src, user))
				return
			}
		}
	}
	for i := range body.Rows {
		if err := body.Rows[i].Validate(); err != nil {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("row %d: %w", i, err))
			return
		}
	}
	if err := h.st.InsertSamples(r.Context(), body.Rows); err != nil {
		h.log.Error("samples ingest failed", slog.Any("err", err))
		writeErr(w, http.StatusInternalServerError, errors.New("samples ingest failed"))
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"ingested": len(body.Rows)})
}
