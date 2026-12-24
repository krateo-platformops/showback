package handlers

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/krateo-platformops/showback/internal/budget"
)

// BudgetSource reads the budgets that count one tenant's own cost.
type BudgetSource interface {
	TenantBudgets(ctx context.Context, tenant string) ([]budget.View, error)
}

// GET /v1/budgets?tenant=<t>: the budgets whose scope is that tenant (limit, how far it is, the thresholds reached), and nothing else:
//
//	{"items":[{"name","limit","currency","period","periodStart","periodEnd","spent","percentUsed","thresholds":[..],"crossed":[{"threshold","at"}],
//	           "priceGap","dataStale","otherCurrency","evaluated","evaluatedAt"}]}
//
// A tenant with no budget gets {"items":[]} with 200: the same answer whether other tenants have budgets or not, with no count and no hint of
// any other budget. Budgets of another scope (an organization, a blueprint, a tag) are never listed here: they are for the admins.
//
// Read-auth model: the same as GET /v1/credit. A tenant-pinned read needs no token (the tenant RESTAction guard pins the path to the tenant of
// the namespace); a read that names no tenant is refused (400), because there is no read of every tenant's budgets on this endpoint (an admin
// reads the Budget objects themselves, as the signed-in person).
func (h *handler) budgetsRead(w http.ResponseWriter, r *http.Request) {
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
	if h.budgets == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("budgets are not configured"))
		return
	}
	items, err := h.budgets.TenantBudgets(r.Context(), tenant)
	if err != nil {
		h.log.Error("budgets read failed", slog.Any("err", err))
		writeErr(w, http.StatusBadGateway, errors.New("the budgets cannot be read"))
		return
	}
	if items == nil {
		items = []budget.View{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}
