// The exportJwt rule (fifth validation) of the showback-endpoint-guard ValidatingPolicy, evaluated as CEL over the RENDERED policy.
// Outside the showback namespace the requester's own token may go only to a literal endpointRef listed in tenantView.exportJwtEndpoints;
// an unlisted ref, a templated ref and the showback endpoint are refused. A planted copy of the previous rule (every RESTAction outside
// the showback namespace refused) must refuse the portal's event feed, or the test proves nothing. Needs helm on PATH.
package guardtest

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"cel.dev/cel-go/cel"
	"cel.dev/cel-go/common/types"
	"cel.dev/cel-go/common/types/ref"
	"gopkg.in/yaml.v3"
)

type policy struct {
	Kind     string `yaml:"kind"`
	Metadata struct {
		Name string `yaml:"name"`
	} `yaml:"metadata"`
	Spec struct {
		Variables   []struct{ Name, Expression string }    `yaml:"variables"`
		Validations []struct{ Expression, Message string } `yaml:"validations"`
	} `yaml:"spec"`
}

func render(t *testing.T, extra ...string) policy {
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
	args := append([]string{"template", "t", chart, "-f", filepath.Join(chart, "ci", "render-values.yaml"), "-n", "krateo-system", "--api-versions", "policies.kyverno.io/v1/GeneratingPolicy",
		"--api-versions", "policies.kyverno.io/v1/ValidatingPolicy", "--set", "tenantView.enabled=true", "-s", "templates/tenant-view-guard-policy.yaml"}, extra...)
	out, err := exec.Command("helm", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	var p policy
	if err := yaml.Unmarshal(out, &p); err != nil || p.Metadata.Name != "showback-endpoint-guard" {
		t.Fatalf("not the guard: %v\n%s", err, out)
	}
	return p
}

var env = func() *cel.Env {
	e, err := cel.NewEnv(cel.OptionalTypes(), cel.Variable("object", cel.DynType), cel.Variable("namespaceObject", cel.DynType), cel.Variable("variables", cel.DynType))
	if err != nil {
		panic(err)
	}
	return e
}()

func eval(t *testing.T, expr string, act map[string]any) ref.Val {
	t.Helper()
	ast, iss := env.Compile(expr)
	if iss.Err() != nil {
		t.Fatalf("%v: %s", iss.Err(), expr)
	}
	prg, err := env.Program(ast)
	if err != nil {
		t.Fatal(err)
	}
	v, _, err := prg.Eval(act)
	if err != nil {
		t.Fatalf("%v: %s", err, expr)
	}
	return v
}

// refusals returns the messages of the validations that refuse the RESTAction.
func refusals(t *testing.T, p policy, name, ns string, tenant bool, stages ...map[string]any) []string {
	t.Helper()
	labels := map[string]any{}
	if tenant {
		labels = map[string]any{"krateo.io/tenant": "true", "krateo.io/tenant-user": "acme"}
	}
	st := []any{}
	for _, s := range stages {
		st = append(st, s)
	}
	act := map[string]any{
		"object":          map[string]any{"metadata": map[string]any{"name": name, "namespace": ns}, "spec": map[string]any{"api": st}},
		"namespaceObject": map[string]any{"metadata": map[string]any{"labels": labels}},
	}
	vars := map[string]any{}
	act["variables"] = vars
	for _, v := range p.Spec.Variables {
		vars[v.Name] = eval(t, v.Expression, act).Value()
	}
	var out []string
	for _, v := range p.Spec.Validations {
		if eval(t, v.Expression, act) != types.True {
			out = append(out, v.Message)
		}
	}
	return out
}

func jwtRefused(t *testing.T, p policy, name, ns string, tenant bool, stages ...map[string]any) bool {
	for _, m := range refusals(t, p, name, ns, tenant, stages...) {
		if strings.Contains(m, "exportJwt") {
			return true
		}
	}
	return false
}

func stage(ns, name string, jwt bool) map[string]any {
	s := map[string]any{"name": "getEvents", "path": "/events", "verb": "GET", "endpointRef": map[string]any{"name": name, "namespace": ns}}
	if jwt {
		s["exportJwt"] = true
	}
	return s
}

func TestExportJwtRule(t *testing.T) {
	p := render(t)
	events := stage("krateo-system", "sse-proxy-internal-endpoint", true)
	showback := stage("krateo-showback", "showback-endpoint", true)

	if r := refusals(t, p, "composition-events", "krateo-compositions", false, events); len(r) != 0 {
		t.Errorf("composition-events shape must be admitted, refused by %v", r)
	}
	if !jwtRefused(t, p, "composition-events", "krateo-compositions", false, stage("krateo-system", "other-endpoint", true)) {
		t.Error("a literal endpoint that is not listed must be refused")
	}
	if !jwtRefused(t, p, "composition-events", "krateo-compositions", false, stage("krateo-system", "${ .name }", true)) {
		t.Error("a templated endpointRef name must be refused")
	}
	if !jwtRefused(t, p, "composition-events", "krateo-compositions", false, stage("${ .ns }", "sse-proxy-internal-endpoint", true)) {
		t.Error("a templated endpointRef namespace must be refused")
	}
	if !jwtRefused(t, p, "x", "krateo-compositions", false, map[string]any{"name": "x", "path": "/x", "exportJwt": true}) {
		t.Error("exportJwt with no endpointRef must be refused")
	}
	if !jwtRefused(t, p, "showback-tenant", "tenant-acme", true, showback) {
		t.Error("original threat: a tenant namespace exporting the JWT to the showback endpoint must be refused")
	}
	if !jwtRefused(t, p, "x", "krateo-compositions", false, showback) {
		t.Error("the showback endpoint from any other namespace must be refused")
	}
	if !jwtRefused(t, p, "x", "krateo-compositions", false, events, showback) {
		t.Error("one listed stage must not excuse a second, unlisted one")
	}
	if r := refusals(t, p, "showback-platform", "krateo-showback", false, showback); len(r) != 0 {
		t.Errorf("krateo-showback itself must be admitted, refused by %v", r)
	}
	if jwtRefused(t, p, "plain", "krateo-compositions", false, stage("krateo-system", "any-endpoint", false)) {
		t.Error("a stage without exportJwt is not this rule's business")
	}

	// Planted control: the previous rule.
	old := p
	old.Spec.Validations = append([]struct{ Expression, Message string }(nil), p.Spec.Validations...)
	for i, v := range old.Spec.Validations {
		if strings.Contains(v.Message, "exportJwt") {
			old.Spec.Validations[i].Expression = `object.metadata.namespace == "krateo-showback" || object.spec.?api.orValue([]).all(s, s.?exportJwt.orValue(false) == false)`
		}
	}
	if !jwtRefused(t, old, "composition-events", "krateo-compositions", false, events) {
		t.Error("PLANTED CONTROL: the previous rule must refuse composition-events")
	}
	if !jwtRefused(t, old, "showback-tenant", "tenant-acme", true, showback) {
		t.Error("PLANTED CONTROL: the previous rule must refuse the original threat too")
	}

	// The list is configuration.
	p2 := render(t, "--set-json", `tenantView.exportJwtEndpoints=["a/b"]`)
	if jwtRefused(t, p2, "x", "ns1", false, stage("a", "b", true)) || !jwtRefused(t, p2, "x", "ns1", false, events) {
		t.Error("tenantView.exportJwtEndpoints must replace the default list")
	}
	p3 := render(t, "--set-json", `tenantView.exportJwtEndpoints=[]`)
	if !jwtRefused(t, p3, "x", "ns1", false, events) {
		t.Error("an empty list must refuse every exportJwt outside the showback namespace")
	}
}
