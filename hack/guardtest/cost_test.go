// The CEL cost the per-tenant GeneratingPolicies charge Kyverno's background controller, per namespace, as cel-go counts it
// (CostTracking) over the RENDERED policies.
//
// Why it matters: the background controller charges every CEL evaluation of one UpdateRequest to ONE budget of 3,000,000 units
// (kyverno pkg/cel/requestbudget backgroundBudget, used by pkg/background/gpol ProcessUR), and one UpdateRequest carries up to 100
// trigger namespaces (pkg/policy/updaterequest.go generateBatchSize; more namespaces are split over several UpdateRequests). A
// policy that parsed the page as a JSON string in CEL (json.unmarshal + replace over 20 KB) cost ~277,000 units per namespace,
// observed in a live cluster, so the eleventh namespace of a request was refused. The page is now a generate template: Kyverno
// copies its static tree and evaluates only the placeholders, so the cost per namespace is the cost of those few expressions.
//
// This test re-computes that cost from the chart as rendered, with the namespace labels of a real tenant, and requires that
// 100 namespaces (a full UpdateRequest, whatever the number of tenants) use at most a tenth of the budget. It is an estimate in
// one respect: Kyverno evaluates `variables.tenant` once per namespace and caches it, here it is charged per use. Needs helm on PATH.
package guardtest

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"cel.dev/cel-go/cel"
	"cel.dev/cel-go/common/types"
	"cel.dev/cel-go/common/types/ref"
	"gopkg.in/yaml.v3"
)

const (
	backgroundBudget = 3_000_000 // kyverno pkg/cel/requestbudget backgroundBudget
	batch            = 100       // kyverno pkg/policy generateBatchSize: triggers per UpdateRequest
)

type genPolicy struct {
	Kind     string `yaml:"kind"`
	Metadata struct {
		Name string `yaml:"name"`
	} `yaml:"metadata"`
	Spec struct {
		MatchConditions []struct{ Name, Expression string } `yaml:"matchConditions"`
		Variables       []struct{ Name, Expression string } `yaml:"variables"`
		Generate        []struct {
			Expression string `yaml:"expression"`
			Template   *struct {
				Interpolate string `yaml:"interpolate"`
				Value       string `yaml:"value"`
			} `yaml:"template"`
		} `yaml:"generate"`
	} `yaml:"spec"`
}

func renderGenerating(t *testing.T) []genPolicy {
	t.Helper()
	tmp := t.TempDir()
	chart := filepath.Join(tmp, "chart")
	if out, err := exec.Command("cp", "-R", "../../helm/showback", chart).CombinedOutput(); err != nil {
		t.Fatal(string(out))
	}
	for _, f := range []string{"Chart.yaml", "values.yaml"} {
		b, _ := os.ReadFile(filepath.Join(chart, f))
		os.WriteFile(filepath.Join(chart, f), []byte(strings.ReplaceAll(string(b), "CHART_VERSION", "0.0.0")), 0o644)
	}
	out, err := exec.Command("helm", "template", "t", chart, "-f", filepath.Join(chart, "ci", "render-values.yaml"), "-n", "krateo-system",
		"--api-versions", "policies.kyverno.io/v1/GeneratingPolicy", "--api-versions", "policies.kyverno.io/v1/ValidatingPolicy",
		"--api-versions", "policies.kyverno.io/v1/MutatingPolicy",
		"--set", "tenantView.enabled=true", "--set", "portal.enabled=true", "--set", "compositionShowback.enabled=true",
		"--set", "compositionShowback.charges.policies.enabled=true", "--set", "portal.composition.enabled=true").CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	var ps []genPolicy
	dec := yaml.NewDecoder(strings.NewReader(string(out)))
	for {
		var p genPolicy
		if err := dec.Decode(&p); err != nil {
			break
		}
		if p.Kind == "GeneratingPolicy" {
			ps = append(ps, p)
		}
	}
	return ps
}

var namespace = map[string]any{"metadata": map[string]any{
	"name":   "tenant-0123456789",
	"uid":    "0f8fad5b-d9cb-469f-a165-70867728950e",
	"labels": map[string]any{"krateo.io/tenant": "true", "krateo.io/tenant-user": "user-0123456789"},
}}

var costEnv = func() *cel.Env {
	// resource.Get(apiVersion, resource, namespace, name) of Kyverno: here it answers the namespace the test evaluates for.
	get := cel.Function("Get", cel.MemberOverload("resource_get", []*cel.Type{cel.MapType(cel.StringType, cel.BoolType), cel.StringType, cel.StringType, cel.StringType, cel.StringType}, cel.DynType,
		cel.FunctionBinding(func(...ref.Val) ref.Val { return types.DefaultTypeAdapter.NativeToValue(namespace) })))
	e, err := cel.NewEnv(cel.OptionalTypes(), cel.Variable("object", cel.DynType), cel.Variable("variables", cel.DynType), cel.Variable("resource", cel.MapType(cel.StringType, cel.BoolType)), get)
	if err != nil {
		panic(err)
	}
	return e
}()

func cost(t *testing.T, expr string, act map[string]any) uint64 {
	t.Helper()
	ast, iss := costEnv.Compile(expr)
	if iss.Err() != nil {
		t.Fatalf("%v: %s", iss.Err(), expr)
	}
	prg, err := costEnv.Program(ast, cel.CostTracking(nil))
	if err != nil {
		t.Fatal(err)
	}
	_, det, err := prg.Eval(act)
	if err != nil {
		t.Fatalf("%v: %s", err, expr)
	}
	return *det.ActualCost()
}

// The placeholders of a template, as Kyverno scans them: `((expr))`, with `\((` a literal.
var placeholder = regexp.MustCompile(`\(\(([^()]*(?:\([^()]*\))?[^()]*)\)\)`)

func TestTenantPoliciesCostPerNamespace(t *testing.T) {
	act := map[string]any{"object": namespace, "resource": map[string]bool{}}
	vars := map[string]any{}
	act["variables"] = vars

	ps := renderGenerating(t)
	if len(ps) < 4 {
		t.Fatalf("expected the tenant GeneratingPolicies (restaction, page, charges, two costs), got %d", len(ps))
	}
	for _, p := range ps {
		var total uint64
		for _, c := range p.Spec.MatchConditions {
			total += cost(t, c.Expression, act)
		}
		for _, v := range p.Spec.Variables {
			if strings.Contains(v.Expression, "json.unmarshal") {
				t.Errorf("%s: variable %s parses JSON in CEL (~277,000 units per namespace for the page): carry the objects as generate[].template", p.Metadata.Name, v.Name)
				continue
			}
			total += cost(t, v.Expression, act)
			vars[v.Name] = func() any {
				ast, _ := costEnv.Compile(v.Expression)
				prg, _ := costEnv.Program(ast)
				val, _, _ := prg.Eval(act)
				return val.Value()
			}()
		}
		n := 0
		for _, g := range p.Spec.Generate {
			if g.Template == nil {
				// showback-tenant-restaction: one RESTAction as a CEL literal; the whole expression is charged.
				continue
			}
			if g.Template.Interpolate != "cel" {
				t.Errorf("%s: the template is not interpolated", p.Metadata.Name)
			}
			value := strings.ReplaceAll(g.Template.Value, `\((`, "")
			for _, m := range placeholder.FindAllStringSubmatch(value, -1) {
				if m[1] != "object.metadata.name" && m[1] != "variables.tenant" {
					t.Errorf("%s: unexpected placeholder %q (the test knows the two the chart uses)", p.Metadata.Name, m[1])
					continue
				}
				total += cost(t, m[1], act)
				n++
			}
		}
		perUR := total * batch
		t.Logf("%-28s %4d placeholders, %6d units per namespace, %9d for a full UpdateRequest of %d (budget %d, %.1f%%)",
			p.Metadata.Name, n, total, perUR, batch, backgroundBudget, 100*float64(perUR)/backgroundBudget)
		if perUR > backgroundBudget/10 {
			t.Errorf("%s: %d namespaces cost %d units, more than a tenth of Kyverno's per-request budget of %d", p.Metadata.Name, batch, perUR, backgroundBudget)
		}
	}
}
