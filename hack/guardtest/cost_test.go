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
	"cel.dev/cel-go/common/types/traits"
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
		"--set", "compositionShowback.charges.policies.enabled=true", "--set", "portal.composition.enabled=true", "--set", "compositionShowback.budgets.enabled=true").CombinedOutput()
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

// What resource.Get finds: "resource/namespace/name" -> object.
var inCluster = map[string]any{"namespaces//tenant-0123456789": namespace}

var costEnv = func() *cel.Env {
	// resource.Get(apiVersion, resource, namespace, name) of Kyverno: here it answers what the test says is in the cluster, null when there is nothing.
	get := cel.Function("Get", cel.MemberOverload("resource_get", []*cel.Type{cel.MapType(cel.StringType, cel.BoolType), cel.StringType, cel.StringType, cel.StringType, cel.StringType}, cel.DynType,
		cel.FunctionBinding(func(a ...ref.Val) ref.Val {
			key := string(a[2].(types.String)) + "/" + string(a[3].(types.String)) + "/" + string(a[4].(types.String))
			if o, there := inCluster[key]; there {
				return types.DefaultTypeAdapter.NativeToValue(o)
			}
			return types.NullValue
		})))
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

// What a policy that gives a tenant access writes in a namespace, decided from what is there NOW: evaluated by cel-go over the rendered policies.
func TestWhoGetsAccessIsDecidedByTheNamespaceAsItIs(t *testing.T) {
	old := inCluster
	defer func() { inCluster = old }()
	const name, uid = "tenant-0123456789", "0f8fad5b-d9cb-469f-a165-70867728950e"
	ns := func(labels map[string]any, more ...string) map[string]any {
		m := map[string]any{"name": name, "uid": uid, "labels": labels}
		for i := 0; i+1 < len(more); i += 2 {
			m[more[i]] = more[i+1]
		}
		return map[string]any{"metadata": m}
	}
	tenant := map[string]any{"krateo.io/tenant": "true", "krateo.io/tenant-user": "user-0123456789"}
	none := map[string]any{"krateo.io/tenant": "true", "krateo.io/tenant-user": "user-0123456789", "identity.krateo.io/access": "none"}
	n := 0
	for _, p := range renderGenerating(t) {
		vars := map[string]string{}
		for _, v := range p.Spec.Variables {
			vars[v.Name] = v.Expression
		}
		if vars["leftover"] == "" {
			continue
		}
		n++
		role := regexp.MustCompile(`object\.metadata\.name, "([a-z-]+)"`).FindStringSubmatch(vars["role"])
		if role == nil {
			t.Fatalf("%s: no Role name in %q", p.Metadata.Name, vars["role"])
		}
		made := func(policy, trigger string) map[string]any {
			return map[string]any{"metadata": map[string]any{"name": role[1], "labels": map[string]any{"app.kubernetes.io/managed-by": "kyverno",
				"generate.kyverno.io/policy-name": policy, "generate.kyverno.io/trigger-uid": trigger}}}
		}
		ours := made(p.Metadata.Name, uid)
		for _, c := range []struct {
			what      string
			now, role any
			want      string
		}{
			{"a tenant's namespace", ns(tenant), nil, "Role with rules, RoleBinding"},
			{"a tenant's namespace with its Role", ns(tenant), ours, "Role with rules, RoleBinding"},
			{"access is none", ns(none), ours, "Role without rules"},
			{"access is none, no Role yet", ns(none), nil, "Role without rules"},
			{"an ordinary namespace", ns(map[string]any{}), nil, ""},
			{"an ordinary namespace without any label", map[string]any{"metadata": map[string]any{"name": name, "uid": uid}}, nil, ""},
			{"the label lost, our Role left", ns(map[string]any{"krateo.io/tenant-user": "user-0123456789"}), ours, "Role without rules"},
			{"both labels lost, our Role left", ns(map[string]any{}), ours, "Role without rules"},
			{"only the user's label lost, our Role left", ns(map[string]any{"krateo.io/tenant": "true"}), ours, "Role without rules"},
			{"no tenant, somebody else's Role", ns(map[string]any{}), map[string]any{"metadata": map[string]any{"name": role[1]}}, ""},
			{"no tenant, another policy's Role", ns(map[string]any{}), made("another", uid), ""},
			{"no tenant, a Role of a namespace before", ns(map[string]any{}), made(p.Metadata.Name, "another-uid"), ""},
			{"being deleted", ns(tenant, "deletionTimestamp", "2027-01-02T00:00:00Z"), ours, ""},
			{"made again under the same name", ns(tenant, "uid", "another-uid"), ours, ""},
			{"gone", nil, nil, ""},
		} {
			inCluster = map[string]any{}
			if c.now != nil {
				inCluster["namespaces//"+name] = c.now
			}
			if c.role != nil {
				inCluster["roles/"+name+"/"+role[1]] = c.role
			}
			vals := map[string]any{}
			act := map[string]any{"object": namespace, "resource": map[string]bool{}, "variables": vals}
			var out ref.Val
			for _, v := range p.Spec.Variables {
				ast, iss := costEnv.Compile(v.Expression)
				if iss.Err() != nil {
					t.Fatal(iss.Err())
				}
				prg, err := costEnv.Program(ast)
				if err != nil {
					t.Fatal(err)
				}
				val, _, err := prg.Eval(act)
				if err != nil {
					t.Fatalf("%s, %s, %s: %v", p.Metadata.Name, c.what, v.Name, err)
				}
				vals[v.Name], out = val, val
			}
			var got []string
			for it := out.(traits.Lister).Iterator(); it.HasNext() == types.True; {
				o := it.Next().(traits.Mapper)
				kind := string(o.Get(types.String("kind")).(types.String))
				if kind == "Role" {
					if o.Get(types.String("rules")).(traits.Lister).Size() == types.Int(0) {
						kind += " without rules"
					} else {
						kind += " with rules"
					}
				}
				got = append(got, kind)
			}
			if g := strings.Join(got, ", "); g != c.want {
				t.Errorf("%s, %s: wrote %q, expected %q", p.Metadata.Name, c.what, g, c.want)
			}
		}
	}
	if n != 4 {
		t.Fatalf("expected the four policies that give access, got %d", n)
	}
}
