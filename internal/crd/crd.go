// Package crd holds the typed specs of the showback.krateo.io/v1alpha1 resources (MeterDefinition, PriceList, Charge), their semantic
// validation (beyond the OpenAPI schema the chart ships) and the pure functions that turn them into price rows and charge rows.
package crd

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/krateo-platformops/showback/internal/store"
)

// Group and Version of every showback resource.
const (
	Group   = "showback.krateo.io"
	Version = "v1alpha1"
)

// The resources, by their GroupVersionResource.
var (
	MeterDefinitions = schema.GroupVersionResource{Group: Group, Version: Version, Resource: "meterdefinitions"}
	PriceLists       = schema.GroupVersionResource{Group: Group, Version: Version, Resource: "pricelists"}
	Charges          = schema.GroupVersionResource{Group: Group, Version: Version, Resource: "charges"}
	Namespaces       = schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
)

// CreatedByAnnotation is stamped on a Charge by the mutating policy from the user who created it. It is never typed.
const CreatedByAnnotation = "showback.krateo.io/created-by"

// TenantLabel is the label of a tenant namespace that names the tenant.
const TenantLabel = "krateo.io/tenant-user"

// PriceListPrefix prefixes the price_list_id of every period a PriceList resource loads, so the periods a resource owns are told from
// periods loaded through POST /v1/pricelists.
const PriceListPrefix = "pricelist/"

// Decode reads an unstructured object's spec into out (a pointer to one of the spec types).
func Decode(u *unstructured.Unstructured, out any) error {
	spec, found, err := unstructured.NestedMap(u.Object, "spec")
	if err != nil {
		return fmt.Errorf("spec: %w", err)
	}
	if !found {
		spec = map[string]any{}
	}
	return runtime.DefaultUnstructuredConverter.FromUnstructured(spec, out)
}

var (
	metricName = regexp.MustCompile(`^[a-z][a-z0-9_.-]*$`)
	// A dotted field path: no JSONPath, no CEL. Each segment is a field name or an array index.
	dottedPath = regexp.MustCompile(`^[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+)*$`)
	decimal    = regexp.MustCompile(`^(0|[1-9][0-9]*)(\.[0-9]+)?$`)
	currency   = regexp.MustCompile(`^[A-Z]{3}$`)
)

// ---- MeterDefinition ----

// MeterDefinition is the spec of a MeterDefinition: which objects of a child are metered, and how.
type MeterDefinition struct {
	Metric     string               `json:"metric"`
	Unit       string               `json:"unit"`
	Match      MeterMatch           `json:"match"`
	Class      *MeterClass          `json:"class,omitempty"`
	Quantity   MeterQuantity        `json:"quantity"`
	Attributes map[string]MeterPath `json:"attributes,omitempty"`
}

// MeterMatch selects the objects: their group and kind, optionally the blueprints they belong to, optionally equality conditions.
type MeterMatch struct {
	Resource   MeterResource `json:"resource"`
	Blueprints []string      `json:"blueprints,omitempty"`
	Where      []MeterWhere  `json:"where,omitempty"`
}

// MeterResource is a (group, kind); group "" is the core group.
type MeterResource struct {
	Group string `json:"group"`
	Kind  string `json:"kind"`
}

// MeterWhere is an equality condition on a dotted path.
type MeterWhere struct {
	Path   string `json:"path"`
	Equals string `json:"equals"`
}

// MeterClass derives the class of an object from ordered paths (the first that yields a value, through its optional map), else Default.
type MeterClass struct {
	From    []MeterClassFrom `json:"from,omitempty"`
	Default string           `json:"default"`
}

// MeterClassFrom is one source of a class: a path and an optional value map.
type MeterClassFrom struct {
	Path string            `json:"path"`
	Map  map[string]string `json:"map,omitempty"`
}

// MeterQuantity is either a constant Value or a Path with optional Factor, Offset and Mutate.
type MeterQuantity struct {
	Value  *float64 `json:"value,omitempty"`
	Path   string   `json:"path,omitempty"`
	Factor *float64 `json:"factor,omitempty"`
	Offset *float64 `json:"offset,omitempty"`
	Mutate string   `json:"mutate,omitempty"`
}

// MeterPath is a carried (not priced) attribute taken from a path.
type MeterPath struct {
	Path string `json:"path"`
}

// Validate checks what the OpenAPI schema cannot: the shape of every path, that exactly one quantity source is given, that mutate is
// one of the allowed modes and applies to a path, and that a class has a default.
func (m *MeterDefinition) Validate() error {
	var errs []string
	add := func(f string, a ...any) { errs = append(errs, fmt.Sprintf(f, a...)) }
	if !metricName.MatchString(m.Metric) {
		add("metric %q must match %s", m.Metric, metricName)
	}
	if m.Unit == "" {
		add("unit is required")
	}
	if m.Match.Resource.Kind == "" {
		add("match.resource.kind is required")
	}
	for i, w := range m.Match.Where {
		if !dottedPath.MatchString(w.Path) {
			add("match.where[%d].path %q is not a dotted field path", i, w.Path)
		}
	}
	for i, b := range m.Match.Blueprints {
		if b == "" {
			add("match.blueprints[%d] is empty", i)
		}
	}
	if m.Class != nil {
		if m.Class.Default == "" {
			add("class.default is required when class is present")
		}
		for i, f := range m.Class.From {
			if !dottedPath.MatchString(f.Path) {
				add("class.from[%d].path %q is not a dotted field path", i, f.Path)
			}
		}
	}
	q := m.Quantity
	switch {
	case q.Value != nil && q.Path != "":
		add("quantity takes value or path, not both")
	case q.Value == nil && q.Path == "":
		add("quantity needs value or path")
	case q.Value != nil && (q.Factor != nil || q.Offset != nil || q.Mutate != ""):
		add("quantity.factor, offset and mutate apply to a path, not to a value")
	case q.Value != nil && (math.IsNaN(*q.Value) || math.IsInf(*q.Value, 0) || *q.Value < 0):
		add("quantity.value must be a non-negative number")
	case q.Path != "" && !dottedPath.MatchString(q.Path):
		add("quantity.path %q is not a dotted field path", q.Path)
	}
	switch q.Mutate {
	case "", "none", "ceil", "floor", "numbool":
	default:
		add("quantity.mutate %q must be none, ceil, floor or numbool", q.Mutate)
	}
	for _, f := range []*float64{q.Factor, q.Offset} {
		if f != nil && (math.IsNaN(*f) || math.IsInf(*f, 0)) {
			add("quantity.factor and offset must be finite numbers")
		}
	}
	for name, a := range m.Attributes {
		if name == "" {
			add("attributes has an empty name")
		}
		if !dottedPath.MatchString(a.Path) {
			add("attributes[%s].path %q is not a dotted field path", name, a.Path)
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return nil
}

// ---- PriceList ----

// PriceList is the spec of a PriceList.
type PriceList struct {
	Currency  string     `json:"currency"`
	ValidFrom string     `json:"validFrom"`
	Prices    []PriceRow `json:"prices"`
}

// PriceRow is one price of a list. Blueprint "*" is any blueprint; Class "" is the metric's default.
type PriceRow struct {
	Blueprint string `json:"blueprint"`
	Metric    string `json:"metric"`
	Class     string `json:"class,omitempty"`
	UnitPrice string `json:"unitPrice"`
	Per       string `json:"per"`
}

// ParseDecimal parses a non-negative decimal string (no sign, no exponent).
func ParseDecimal(s string) (float64, error) {
	if !decimal.MatchString(s) {
		return 0, fmt.Errorf("%q is not a non-negative decimal", s)
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsInf(f, 0) {
		return 0, fmt.Errorf("%q is out of range", s)
	}
	return f, nil
}

// Parsed is a validated price list: the instant it takes effect and its rows as price periods named after the list. The periods are
// open-ended; the controller closes them where a later list takes over.
type Parsed struct {
	Name      string
	ValidFrom time.Time
	Entries   []store.PriceEntry
}

// Parse validates the list and converts its rows. name is the resource's name.
func (p *PriceList) Parse(name string) (Parsed, error) {
	from, err := time.Parse(time.RFC3339, p.ValidFrom)
	if err != nil {
		return Parsed{}, fmt.Errorf("validFrom %q is not RFC3339", p.ValidFrom)
	}
	cur := p.Currency
	if cur == "" {
		cur = "USD"
	}
	if !currency.MatchString(cur) {
		return Parsed{}, fmt.Errorf("currency %q must be a three-letter code", cur)
	}
	if len(p.Prices) == 0 {
		return Parsed{}, fmt.Errorf("prices is empty")
	}
	out := Parsed{Name: name, ValidFrom: from.UTC()}
	seen := map[string]bool{}
	for i, r := range p.Prices {
		switch {
		case r.Blueprint == "":
			return Parsed{}, fmt.Errorf("prices[%d]: blueprint is required (\"*\" is any)", i)
		case !metricName.MatchString(r.Metric):
			return Parsed{}, fmt.Errorf("prices[%d]: metric %q must match %s", i, r.Metric, metricName)
		case r.Per == "":
			return Parsed{}, fmt.Errorf("prices[%d]: per is required", i)
		}
		price, err := ParseDecimal(r.UnitPrice)
		if err != nil {
			return Parsed{}, fmt.Errorf("prices[%d].unitPrice: %w", i, err)
		}
		k := r.Blueprint + "\x00" + r.Metric + "\x00" + r.Class
		if seen[k] {
			return Parsed{}, fmt.Errorf("prices[%d]: (%s, %s, %q) is listed twice", i, r.Blueprint, r.Metric, r.Class)
		}
		seen[k] = true
		out.Entries = append(out.Entries, store.PriceEntry{
			PriceListID: PriceListPrefix + name, Blueprint: r.Blueprint, Metric: r.Metric, Class: r.Class,
			Unit: r.Per, UnitPrice: price, Currency: cur, ValidFrom: from.UTC(),
		})
	}
	return out, nil
}

// ---- Charge ----

// Charge is the spec of a Charge.
type Charge struct {
	Composition string `json:"composition,omitempty"`
	Description string `json:"description"`
	Type        string `json:"type"`
	Amount      string `json:"amount"`
	Currency    string `json:"currency"`
	Per         string `json:"per,omitempty"`
	ValidFrom   string `json:"validFrom"`
	ValidTo     string `json:"validTo,omitempty"`
	Reason      string `json:"reason"`
}

// Charge types.
const (
	Recurring = "Recurring"
	OneOff    = "OneOff"
)

const dateLayout = "2006-01-02"

// ParsedCharge is a validated Charge.
type ParsedCharge struct {
	Type      string
	Amount    float64
	Currency  string
	ValidFrom time.Time  // 00:00 UTC of the date
	ValidTo   *time.Time // 00:00 UTC of the date, exclusive; nil = open-ended
}

// Parse validates the spec.
func (c *Charge) Parse() (ParsedCharge, error) {
	var out ParsedCharge
	switch c.Type {
	case Recurring:
		if c.Per != "month" {
			return out, fmt.Errorf("a Recurring charge needs per: month")
		}
	case OneOff:
		// validFrom is the charge date; per and validTo do not apply and are ignored.
	default:
		return out, fmt.Errorf("type must be %s or %s", Recurring, OneOff)
	}
	amount, err := ParseDecimal(c.Amount)
	if err != nil {
		return out, fmt.Errorf("amount: %w", err)
	}
	if !currency.MatchString(c.Currency) {
		return out, fmt.Errorf("currency %q must be a three-letter code", c.Currency)
	}
	from, err := time.Parse(dateLayout, c.ValidFrom)
	if err != nil {
		return out, fmt.Errorf("validFrom %q is not a date (YYYY-MM-DD)", c.ValidFrom)
	}
	out = ParsedCharge{Type: c.Type, Amount: amount, Currency: c.Currency, ValidFrom: from.UTC()}
	if c.ValidTo != "" && c.Type == Recurring {
		to, err := time.Parse(dateLayout, c.ValidTo)
		if err != nil {
			return ParsedCharge{}, fmt.Errorf("validTo %q is not a date (YYYY-MM-DD)", c.ValidTo)
		}
		if !to.After(from) {
			return ParsedCharge{}, fmt.Errorf("validTo must be after validFrom")
		}
		t := to.UTC()
		out.ValidTo = &t
	}
	return out, nil
}

// hoursInMonth is the number of hours of the UTC calendar month t falls in.
func hoursInMonth(t time.Time) float64 {
	t = t.UTC()
	first := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
	return first.AddDate(0, 1, 0).Sub(first).Hours()
}

// ChargeWindow is one billed hour of a charge.
type ChargeWindow struct {
	Start, End time.Time
	Amount     float64
}

// Windows returns the hourly windows of the charge that are closed at now and start at or after notBefore (zero = from the start).
// A Recurring charge is its amount per calendar month, prorated by the hour: amount x 1 / hours in the window's month, so a whole
// month sums to the amount. It runs from validFrom (00:00 UTC) to validTo (exclusive, 00:00 UTC) or, open-ended, up to now.
// A OneOff charge is one window, the first hour of validFrom, carrying the whole amount, once it has started.
func (p ParsedCharge) Windows(now, notBefore time.Time) []ChargeWindow {
	now = now.UTC()
	if p.Type == OneOff {
		w := ChargeWindow{Start: p.ValidFrom, End: p.ValidFrom.Add(time.Hour), Amount: p.Amount}
		if w.End.After(now) || w.Start.Before(notBefore) {
			return nil
		}
		return []ChargeWindow{w}
	}
	end := now.Truncate(time.Hour)
	if p.ValidTo != nil && p.ValidTo.Before(end) {
		end = *p.ValidTo
	}
	start := p.ValidFrom
	if nb := notBefore.UTC().Truncate(time.Hour); nb.After(start) {
		start = nb
	}
	var out []ChargeWindow
	for w := start; w.Before(end); w = w.Add(time.Hour) {
		out = append(out, ChargeWindow{Start: w, End: w.Add(time.Hour), Amount: p.Amount / hoursInMonth(w)})
	}
	return out
}

// ChargeTarget is where a charge is billed: the tenant, and the composition when it names one.
type ChargeTarget struct {
	Org, Tenant, Namespace, Name string
	CompositionID                string
	Blueprint, BlueprintVersion  string
}

// Records converts windows into usage rows (source charge, metric charge, resource <namespace>/<name>, blueprint the composition's or
// _tenant, unit the currency, so the rating view prices them at 1). The record ids are deterministic: a re-sent window replaces itself.
func (t ChargeTarget) Records(p ParsedCharge, ws []ChargeWindow) ([]store.UsageRecord, error) {
	bp := t.Blueprint
	if bp == "" {
		bp = "_tenant"
	}
	recs := make([]store.UsageRecord, 0, len(ws))
	for _, w := range ws {
		r := store.UsageRecord{
			Org: t.Org, Tenant: t.Tenant, Blueprint: bp, ResourceID: t.Namespace + "/" + t.Name, Metric: "charge",
			Quantity: w.Amount, Unit: p.Currency, WindowStart: w.Start, WindowEnd: w.End, Source: store.SourceCharge,
			CompositionID: t.CompositionID, BlueprintVersion: t.BlueprintVersion,
			Tags: map[string]string{"charge": t.Name, "charge_type": p.Type},
		}
		if err := r.Validate(); err != nil {
			return nil, err
		}
		recs = append(recs, r)
	}
	return recs, nil
}
