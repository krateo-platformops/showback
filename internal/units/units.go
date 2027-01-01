// Package usage says what a measured quantity means to a person.
//
// A metric is either a LEVEL (cores, GiB: a record states how much was held during its window, so what was used is the level times the
// window's length: core-hours) or a COUNT (requests, an amount: what was used is the sum itself). Neither the record nor its unit says which,
// so it comes from a table: the chart's usageMetrics for what collectors send, and the resource ledger for what a MeterDefinition measures
// (always a level). A metric in neither has no figure: a guess would be worse than none.
package units

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
)

const (
	Level = "level"
	Count = "count"
)

// The states of a Figure. Only OK has a value.
const (
	OK          = "ok"
	UnitNotSet  = "unit-not-set"  // no kind is known for the metric, or its records carry no unit
	MixedUnits  = "mixed-units"   // the records carry several units: their sum means nothing
	Unavailable = "not-available" // part of the range was rolled up before the hours were kept
)

// Metric is one entry of the table. CountOf names the things behind a unit that only says "count" (instances.count: instance).
type Metric struct {
	Kind    string `json:"kind"`
	CountOf string `json:"countOf,omitempty"`
}

// Metrics is the table, by metric name.
type Metrics map[string]Metric

// Figure is the quantity of a row as a person reads it.
type Figure struct {
	Usage      *float64 `json:"usage"`
	UsageUnit  string   `json:"usageUnit"`
	UsageState string   `json:"usageState"`
}

// Default is the table without configuration: every metric cmp-usage-collector sends, the two lifecycle metrics and the charge showback writes
// itself, and the LLM gateway's spend. The chart's usageMetrics has the same entries (TestDefaultIsTheChartsDefault).
func Default() Metrics {
	return Metrics{
		"compute.cpu":         {Kind: Level},
		"compute.memory":      {Kind: Level},
		"storage.pvc":         {Kind: Level},
		"instances.count":     {Kind: Level, CountOf: "instance"},
		"vcpu.used":           {Kind: Level},
		"ram.used":            {Kind: Level},
		"storage.used":        {Kind: Level},
		"floating_ips.count":  {Kind: Level, CountOf: "floating-IP"},
		"vcpu.capacity":       {Kind: Level},
		"ram.capacity":        {Kind: Level},
		"storage.capacity":    {Kind: Level},
		"composition.active":  {Kind: Level},
		"composition.created": {Kind: Count},
		"charge":              {Kind: Count},
		"llm_cost_usd":        {Kind: Count},
	}
}

var (
	nameRe    = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.-]*$`)
	countOfRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9 -]*$`)
)

// Parse reads the table from JSON, strictly: a misspelled kind or field is an error, not a metric without a figure.
func Parse(text string) (Metrics, error) {
	d := json.NewDecoder(strings.NewReader(text))
	d.DisallowUnknownFields()
	var m Metrics
	if err := d.Decode(&m); err != nil {
		return nil, err
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("text after the JSON object")
	}
	for n, e := range m {
		switch {
		case !nameRe.MatchString(n):
			return nil, fmt.Errorf("metric %q is not a metric name", n)
		case e.Kind != Level && e.Kind != Count:
			return nil, fmt.Errorf("metric %q: kind must be %q or %q, not %q", n, Level, Count, e.Kind)
		case e.CountOf != "" && !countOfRe.MatchString(e.CountOf):
			return nil, fmt.Errorf("metric %q: countOf %q must be letters, digits, blanks and '-'", n, e.CountOf)
		}
	}
	return m, nil
}

// Of is the figure of one row: metric, the units of its records, their summed quantity and the sum of quantity x window length in hours (nil:
// not known for a part of the range). inLedger says whether a metric is one of the resource ledger; it is asked only when the table does not
// have the metric.
func (m Metrics) Of(metric string, units []string, quantity float64, levelHours *float64, inLedger func(string) bool) Figure {
	e, ok := m[metric]
	if !ok {
		if !inLedger(metric) {
			return Figure{UsageState: UnitNotSet}
		}
		e = Metric{Kind: Level}
	}
	if levelHours == nil {
		return Figure{UsageState: Unavailable}
	}
	if len(units) == 0 {
		return Figure{UsageState: UnitNotSet}
	}
	name, mixed := e.label(units[0]), false
	for _, u := range units {
		switch e.label(u) {
		case "":
			return Figure{UsageState: UnitNotSet}
		case name:
		default:
			mixed = true
		}
	}
	if mixed {
		return Figure{UsageState: MixedUnits}
	}
	v := quantity
	if e.Kind == Level {
		v = *levelHours
	}
	return Figure{Usage: &v, UsageUnit: name, UsageState: OK}
}

var currencyRe = regexp.MustCompile(`^[A-Za-z]{3}$`)

// label is the unit a person reads: "core" and "cores" held for a time are core-hours, a currency code is written in capitals.
func (e Metric) label(unit string) string {
	unit = strings.TrimSpace(unit)
	if unit == "" {
		return ""
	}
	if unit == "count" && e.CountOf != "" {
		unit = e.CountOf
	}
	if e.Kind == Level {
		if len(unit) > 3 {
			unit = strings.TrimSuffix(unit, "s")
		}
		return unit + "-hours"
	}
	if currencyRe.MatchString(unit) {
		return strings.ToUpper(unit)
	}
	if strings.HasSuffix(unit, "s") {
		return unit
	}
	return unit + "s"
}
