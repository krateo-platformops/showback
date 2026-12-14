package handlers

import (
	"errors"
	"log/slog"
	"net/http"

	"github.com/krateo-platformops/showback/internal/credit"
)

// GET /v1/credit?tenant=<t>: the AI credit of one tenant, from the credit state ConfigMap the platform's enforcer writes (the single source: this
// service keeps no allowance, plan or price of its own). The tenant is the tenant label's value or the namespace name, see credit.Lookup.
//
//	{"plan","state","reason"?,"allowanceUsd","spentUsd","windowStart","windowEnd","checkedAt"}
//
// An absent entry and an absent ConfigMap are both {"state":"unmetered"} with 200: no credit applies, never an invented allowance. An entry
// that does not validate is 502 and says nothing of what it holds.
//
// Read-auth model: the same as the other tenant reads. A tenant-pinned read needs no token (the tenant RESTAction guard pins the path); a read
// that names no tenant is refused (400), because this endpoint exists per tenant only: there is no read of every tenant's credit.
func (h *handler) creditRead(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if err := only(q, "tenant"); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	tenant, err := one(q, "tenant", true)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if h.credit == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("the credit state is not configured"))
		return
	}
	data, found, err := h.credit.Data(r.Context())
	if err != nil {
		h.log.Error("credit state read failed", slog.Any("err", err))
		writeErr(w, http.StatusBadGateway, errors.New("the credit state cannot be read"))
		return
	}
	ans, err := credit.Lookup(data, found, tenant)
	if err != nil {
		// Neither the tenant's value nor any part of it is logged or answered.
		h.log.Error("credit state entry malformed")
		writeErr(w, http.StatusBadGateway, errors.New("the credit state entry is not valid"))
		return
	}
	writeJSON(w, http.StatusOK, ans)
}
