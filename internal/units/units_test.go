package units

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/util/yaml"
)

func p(v float64) *float64 { return &v }

func TestOf(t *testing.T) {
	m := Default()
	ledger := func(n string) bool { return n == "storage.gib" }
	for _, c := range []struct {
		name, metric string
		units        []string
		q            float64
		h            *float64
		want         Figure
	}{
		{"a level sampled every five minutes is hours", "compute.cpu", []string{"core"}, 24, p(2), Figure{p(2), "core-hours", OK}},
		{"GiB", "compute.memory", []string{"GiB"}, 24, p(2), Figure{p(2), "GiB-hours", OK}},
		{"cores and core are one unit", "vcpu.used", []string{"cores", "core"}, 24, p(2), Figure{p(2), "core-hours", OK}},
		{"a count that is a level", "instances.count", []string{"count"}, 24, p(2), Figure{p(2), "instance-hours", OK}},
		{"a counted thing keeps its sum", "composition.created", []string{"composition"}, 3, p(3), Figure{p(3), "compositions", OK}},
		{"an amount keeps its sum and its currency", "llm_cost_usd", []string{"usd"}, 2.25, p(0.01), Figure{p(2.25), "USD", OK}},
		{"a charge", "charge", []string{"EUR"}, 12, p(8928), Figure{p(12), "EUR", OK}},
		{"a metric of a MeterDefinition is a level without an entry", "storage.gib", []string{"gib"}, 40, p(40), Figure{p(40), "gib-hours", OK}},
		{"zero is a figure", "compute.cpu", []string{"core"}, 0, p(0), Figure{p(0), "core-hours", OK}},
		{"an unknown metric has none", "queue.depth", []string{"message"}, 24, p(2), Figure{nil, "", UnitNotSet}},
		{"a record without a unit has none", "compute.cpu", []string{"core", ""}, 24, p(2), Figure{nil, "", UnitNotSet}},
		{"no unit at all", "compute.cpu", nil, 24, p(2), Figure{nil, "", UnitNotSet}},
		{"several units are not summed", "compute.memory", []string{"GiB", "MiB"}, 24, p(2), Figure{nil, "", MixedUnits}},
		{"a range with a day whose hours are not known", "compute.cpu", []string{"core"}, 24, nil, Figure{nil, "", Unavailable}},
		{"the same for a day with no unit either", "compute.cpu", nil, 24, nil, Figure{nil, "", Unavailable}},
		{"an unknown metric stays unknown on such a day", "queue.depth", nil, 24, nil, Figure{nil, "", UnitNotSet}},
	} {
		if got := m.Of(c.metric, c.units, c.q, c.h, ledger); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %+v, want %+v", c.name, got, c.want)
		}
	}
}

func TestOf_AsksTheLedgerOnlyForAnUnknownMetric(t *testing.T) {
	Default().Of("compute.cpu", []string{"core"}, 1, p(1), func(string) bool { t.Error("asked for a metric the table has"); return false })
}

func TestParse(t *testing.T) {
	m, err := Parse(`{"a.b":{"kind":"level","countOf":"floating IP"},"c":{"kind":"count"}}`)
	if err != nil || len(m) != 2 || m["a.b"].CountOf != "floating IP" {
		t.Fatalf("%v %v", m, err)
	}
	for name, bad := range map[string]string{
		"kind": `{"a":{"kind":"gauge"}}`, "no kind": `{"a":{}}`, "field": `{"a":{"kind":"level","unit":"x"}}`, "metric name": `{"a b":{"kind":"level"}}`,
		"countOf": `{"a":{"kind":"level","countOf":"<b>"}}`, "trailing": `{} {}`, "no object": `[]`,
	} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("%s: accepted %s", name, bad)
		}
	}
}

func TestDefaultIsTheChartsDefault(t *testing.T) {
	raw, err := os.ReadFile("../../helm/showback/values.yaml")
	if err != nil {
		t.Fatal(err)
	}
	js, err := yaml.ToJSON([]byte(strings.ReplaceAll(string(raw), "CHART_VERSION", "0.0.0")))
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		UsageMetrics json.RawMessage `json:"usageMetrics"`
	}
	if err := json.Unmarshal(js, &v); err != nil {
		t.Fatal(err)
	}
	got, err := Parse(string(v.UsageMetrics)) // the chart passes exactly this text
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, Default()) {
		t.Errorf("values.yaml usageMetrics %v\nis not Default() %v", got, Default())
	}
}
