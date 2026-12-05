// Package handlers exposes the ingest/query HTTP API of the showback engine.
package handlers

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/krateo-platformops/showback/internal/store"
)

// Routes registers all endpoints on a mux.
func Routes(mux *http.ServeMux, st *store.Store, log *slog.Logger) {
	h := &handler{st: st, log: log}

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /readyz", h.readyz)

	mux.HandleFunc("POST /v1/usage", h.ingestUsage)
	mux.HandleFunc("POST /v1/pricelists", h.upsertPrices)
	mux.HandleFunc("GET /v1/pricelists", h.listPrices)
	mux.HandleFunc("GET /v1/showback", h.queryShowback)
	mux.HandleFunc("POST /v1/admin/rerate", h.rerate)
}

type handler struct {
	st  *store.Store
	log *slog.Logger
}

func (h *handler) readyz(w http.ResponseWriter, r *http.Request) {
	if err := h.st.Ping(r.Context()); err != nil {
		writeErr(w, http.StatusServiceUnavailable, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (h *handler) ingestUsage(w http.ResponseWriter, r *http.Request) {
	var records []store.UsageRecord
	if err := decodeOneOrMany(r, &records); err != nil {
		writeErr(w, http.StatusBadRequest, withFieldHints(err, usageFieldHints))
		return
	}
	if len(records) == 0 {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("empty payload"))
		return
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
	rows, err := h.st.QueryShowback(r.Context(), q)
	if err != nil {
		h.log.Error("showback query failed", slog.Any("err", err))
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": rows})
}

func (h *handler) rerate(w http.ResponseWriter, r *http.Request) {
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

func writeErr(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, map[string]string{"error": err.Error()})
}
