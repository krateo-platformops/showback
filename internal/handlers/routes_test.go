package handlers

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// docOp is one operation of openapi.json.
type docOp struct{ Method, Path, Access string }

func documentOperations(t *testing.T, doc []byte) []docOp {
	t.Helper()
	var d struct {
		OpenAPI string                                `json:"openapi"`
		Paths   map[string]map[string]json.RawMessage `json:"paths"`
	}
	if err := json.Unmarshal(doc, &d); err != nil {
		t.Fatalf("openapi.json is not valid JSON: %v", err)
	}
	if !strings.HasPrefix(d.OpenAPI, "3.") {
		t.Fatalf("openapi.json declares openapi %q, want 3.x", d.OpenAPI)
	}
	var ops []docOp
	for p, item := range d.Paths {
		for m, raw := range item {
			var o struct {
				Access string `json:"x-access"`
			}
			if err := json.Unmarshal(raw, &o); err != nil {
				t.Fatalf("%s %s: %v", m, p, err)
			}
			ops = append(ops, docOp{strings.ToUpper(m), p, o.Access})
		}
	}
	return ops
}

// compareRoutes lists every difference between the code's routes and the document's operations, in both directions. It is the check the
// tests below run on the real table and on tables with a planted fault.
func compareRoutes(code []route, doc []docOp) []string {
	var out []string
	inDoc := map[string]docOp{}
	for _, o := range doc {
		inDoc[o.Method+" "+o.Path] = o
	}
	inCode := map[string]route{}
	for _, r := range code {
		k := r.Method + " " + r.Path
		if _, dup := inCode[k]; dup {
			out = append(out, "registered twice: "+k)
		}
		inCode[k] = r
		o, ok := inDoc[k]
		switch {
		case !ok:
			out = append(out, "in the code, not in the document: "+k)
		case o.Access != r.Access:
			out = append(out, fmt.Sprintf("access differs for %s: code %q, document %q", k, r.Access, o.Access))
		}
	}
	for k := range inDoc {
		if _, ok := inCode[k]; !ok {
			out = append(out, "in the document, not in the code: "+k)
		}
	}
	sort.Strings(out)
	return out
}

func TestOpenAPI_MatchesTheRoutesBothWays(t *testing.T) {
	h := &handler{}
	if diffs := compareRoutes(h.routes(), documentOperations(t, OpenAPIDocument())); len(diffs) > 0 {
		t.Fatalf("openapi.json and the route table differ:\n  %s", strings.Join(diffs, "\n  "))
	}
}

// The planted controls: the comparison must catch an extra route in the code, an extra operation in the document, a missing one on each
// side and a different access word. Without these a comparison that always answered "equal" would pass the test above.
func TestOpenAPI_PlantedFaultsAreCaught(t *testing.T) {
	h := &handler{}
	code := h.routes()
	doc := documentOperations(t, OpenAPIDocument())
	noop := func(http.ResponseWriter, *http.Request) {}

	cases := map[string]struct {
		code []route
		doc  []docOp
		want string
	}{
		"extra route in the code":         {append(append([]route{}, code...), route{"GET", "/v1/planted", AccessPublic, noop}), doc, "in the code, not in the document: GET /v1/planted"},
		"extra operation in the document": {code, append(append([]docOp{}, doc...), docOp{"DELETE", "/v1/planted", AccessPublic}), "in the document, not in the code: DELETE /v1/planted"},
		"route removed from the code":     {code[1:], doc, "in the document, not in the code: " + code[0].Method + " " + code[0].Path},
		"operation removed from the doc":  {code, doc[1:], "in the code, not in the document: "},
		"same path, other method":         {append(append([]route{}, code...), route{"DELETE", "/v1/usage", AccessWriter, noop}), doc, "in the code, not in the document: DELETE /v1/usage"},
		"registered twice":                {append(append([]route{}, code...), code[0]), doc, "registered twice: " + code[0].Method + " " + code[0].Path},
	}
	for name, c := range cases {
		diffs := compareRoutes(c.code, c.doc)
		found := false
		for _, d := range diffs {
			if strings.Contains(d, c.want) {
				found = true
			}
		}
		if !found {
			t.Errorf("%s: not caught (want %q), got %v", name, c.want, diffs)
		}
	}
	changed := append([]route{}, code...)
	changed[4].Access = "somebody-else"
	if diffs := compareRoutes(changed, doc); len(diffs) == 0 || !strings.Contains(diffs[0], "access differs") {
		t.Errorf("a changed access word was not caught: %v", diffs)
	}
}

func TestOpenAPI_EveryOperationNamesAKnownAccess(t *testing.T) {
	known := map[string]bool{AccessPublic: true, AccessTenantOrAdmin: true, AccessTenant: true, AccessAdminToken: true, AccessReader: true, AccessWriter: true,
		AccessAdminWriter: true, AccessLedgerReader: true, AccessTenantOrLedgerReader: true}
	for _, o := range documentOperations(t, OpenAPIDocument()) {
		if !known[o.Access] {
			t.Errorf("%s %s: x-access %q is not one of the words in routes.go", o.Method, o.Path, o.Access)
		}
	}
}

// registrations counts the calls of HandleFunc and Handle in one Go source and says in which function each one is.
func registrations(src string) ([]string, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "x.go", src, 0)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok && (sel.Sel.Name == "HandleFunc" || sel.Sel.Name == "Handle") {
					out = append(out, fn.Name.Name)
				}
			}
			return true
		})
	}
	return out, nil
}

// A route added with mux.HandleFunc beside the table would be served and be in no document. The only registration in the package is the
// loop in Routes.
func TestRoutes_OnlyTheTableRegistersRoutes(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("no sources: %v", err)
	}
	var all []string
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		regs, err := registrations(string(b))
		if err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		for _, fn := range regs {
			all = append(all, f+":"+fn)
		}
	}
	if len(all) != 1 || all[0] != "handlers.go:Routes" {
		t.Fatalf("routes must be registered only by Routes in handlers.go, from the table in routes.go; found registrations in %v", all)
	}

	// Planted: a second registration, beside the table, must be seen.
	planted := "package handlers\nfunc Extra(mux *http.ServeMux) { mux.HandleFunc(\"GET /v1/planted\", nil) }\nfunc Other(mux *http.ServeMux) { mux.Handle(\"/x\", nil) }\n"
	regs, err := registrations(planted)
	if err != nil || len(regs) != 2 {
		t.Fatalf("the planted registrations were not seen: %v %v", regs, err)
	}
}

func TestOpenAPI_IsServedWithNoCredential(t *testing.T) {
	mux := http.NewServeMux()
	Routes(mux, nil, slog.Default(), nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/openapi.json", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /openapi.json = %d, want 200 with no credential", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("content type %q", ct)
	}
	if rec.Body.String() != string(OpenAPIDocument()) {
		t.Fatal("the served bytes are not the embedded document")
	}
	// Everything else is still refused or answered as before: with no authenticator a write is refused, not opened by the new route.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("POST", "/openapi.json", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /openapi.json = %d, want 405", rec.Code)
	}
}
