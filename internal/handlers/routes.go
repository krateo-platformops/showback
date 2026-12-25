package handlers

import (
	_ "embed"
	"net/http"
)

// Who may call a route, as the code decides it today. The words are the ones openapi.json carries in "x-access" for the same
// operation, and routes_test.go requires the two to agree. Changing a word here does not change what a handler checks: it is the
// description of what the handler already does.
const (
	// AccessPublic: no credential, and nothing about any tenant is answered.
	AccessPublic = "public"
	// AccessTenantOrAdmin: a request that names exactly one tenant needs no token (the guard policy pins a tenant page's RESTAction to its
	// tenant); a request that names none reads every tenant and needs the signed-in person's JWT with an admin group.
	AccessTenantOrAdmin = "tenant-or-admin-token"
	// AccessTenant: the tenant is required and no token is read (a tenant page's RESTAction pinned to its tenant).
	AccessTenant = "tenant"
	// AccessAdminToken: always a read across tenants: the signed-in admin's JWT.
	AccessAdminToken = "admin-token"
	// AccessReader: a ServiceAccount token of an auth.readers entry (and the metric named in it).
	AccessReader = "reader"
	// AccessWriter: a ServiceAccount token of an auth.writers entry whose sources include the source of every record.
	AccessWriter = "writer"
	// AccessAdminWriter: a ServiceAccount token of an auth.writers entry with admin: true.
	AccessAdminWriter = "admin-writer"
	// AccessLedgerReader: a ServiceAccount token of a writer whose sources include "ledger-reader".
	AccessLedgerReader = "ledger-reader"
	// AccessTenantOrLedgerReader: GET /v1/resources: open=true is the ledger reader's, the composition modes are tenant reads.
	AccessTenantOrLedgerReader = "tenant-or-ledger-reader"
)

// route is one endpoint. The table below is the only place a route is registered (routes_test.go refuses any other call of
// HandleFunc or Handle in this package), the only list the OpenAPI document is compared with, and the list Routes registers.
type route struct {
	Method  string
	Path    string
	Access  string
	handler http.HandlerFunc
}

//go:embed openapi.json
var openAPIDocument []byte

// OpenAPIDocument is the embedded OpenAPI description of the whole HTTP API, the bytes GET /openapi.json answers.
func OpenAPIDocument() []byte { return append([]byte(nil), openAPIDocument...) }

func (h *handler) routes() []route {
	return []route{
		{"GET", "/healthz", AccessPublic, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }},
		{"GET", "/readyz", AccessPublic, h.readyz},
		// What this showback accepts that an older one refuses, for a writer that would otherwise find out by having a batch refused.
		// Public like /healthz: it says nothing about any tenant. A showback that predates it answers 404, which is the answer "no".
		{"GET", "/v1/capabilities", AccessPublic, func(w http.ResponseWriter, _ *http.Request) {
			// resourceTags: POST /v1/resources takes `tags` on a revision, GET /v1/resources?open=true returns them, and the usage rows derived from the ledger carry them.
			writeJSON(w, http.StatusOK, map[string]any{"usagePieces": true, "usagePieceEpoch": true, "usageSamples": h.st.SamplesEnabled(), "resourceTags": true})
		}},
		// The description of this API. Public like the two above: it lists routes and parameters and holds no data of any tenant.
		{"GET", "/openapi.json", AccessPublic, h.openAPI},

		{"POST", "/v1/usage", AccessWriter, h.ingestUsage},
		{"POST", "/v1/pricelists", AccessAdminWriter, h.upsertPrices},
		{"GET", "/v1/pricelists", AccessAdminToken, h.listPrices},
		{"GET", "/v1/showback", AccessTenantOrAdmin, h.queryShowback},
		{"GET", "/v1/tags", AccessTenantOrAdmin, h.listTags},
		{"POST", "/v1/admin/rerate", AccessAdminWriter, h.rerate},
		{"POST", "/v1/admin/remeter", AccessAdminWriter, h.remeter},
		{"GET", "/v1/usage/sum", AccessReader, h.usageSum},
		{"GET", "/v1/observed/sum", AccessReader, h.observedSum},

		// Composition-level showback: the resource ledger, the observed denominators and the feed heartbeats.
		{"POST", "/v1/resources", AccessLedgerReader, h.ingestResources},
		{"GET", "/v1/resources", AccessTenantOrLedgerReader, h.openResources},
		{"POST", "/v1/observed", AccessLedgerReader, h.ingestObserved},
		{"POST", "/v1/samples", AccessWriter, h.ingestSamples},
		{"POST", "/v1/heartbeat", AccessLedgerReader, h.heartbeat},
		{"POST", "/v1/roster", AccessLedgerReader, h.roster},

		// Reads for the portal pages. Like GET /v1/showback they carry no credential for one named tenant: a tenant page reads them through
		// a RESTAction the guard policy pins to its tenant, and only the platform's own RESTActions may leave the tenant out (see the README).
		{"GET", "/v1/feeds", AccessTenantOrAdmin, h.listFeeds},
		{"GET", "/v1/unattributed", AccessTenantOrAdmin, h.listUnattributed},
		{"GET", "/v1/composition-items", AccessTenant, h.compositionItems},
		// Utilization over a range (average, peak and latest of the stored windows, bucketed): see utilization.go. Like the reads above.
		{"GET", "/v1/utilization", AccessTenantOrAdmin, h.utilization},
		// How much of the compute feed's measured windows a period holds (see coverage.go): the line "usage was not measured for N minutes".
		{"GET", "/v1/coverage", AccessTenantOrAdmin, h.coverage},
		// The tenant's AI credit, from the credit state ConfigMap (see credit.go): per tenant only, no token, like the reads above.
		{"GET", "/v1/credit", AccessTenant, h.creditRead},
		// The tenant's own budgets (see budgets.go): per tenant only, no token, like the credit.
		{"GET", "/v1/budgets", AccessTenant, h.budgetsRead},
	}
}

// openAPI answers the embedded document. It reads nothing from the store and needs no credential.
func (h *handler) openAPI(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(openAPIDocument)
}
