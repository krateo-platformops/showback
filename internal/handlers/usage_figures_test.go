package handlers

import (
	"encoding/json"
	"errors"
	"math"
	"testing"

	"github.com/krateo-platformops/showback/internal/store"
)

func f64(v float64) *float64 { return &v }

type figureRow struct {
	Metric     string   `json:"metric"`
	Quantity   float64  `json:"quantity"`
	Cost       *float64 `json:"cost"`
	Usage      *float64 `json:"usage"`
	UsageUnit  string   `json:"usageUnit"`
	UsageState string   `json:"usageState"`
	UnitPrice  *float64 `json:"unitPrice"`
	UsagePrice *float64 `json:"usagePrice"`
}

func figures(t *testing.T, body []byte) []figureRow {
	t.Helper()
	var b struct {
		Items []figureRow `json:"items"`
	}
	if err := json.Unmarshal(body, &b); err != nil {
		t.Fatalf("%v %s", err, body)
	}
	return b.Items
}

// Every row of /v1/showback carries what a person reads, next to the quantity and the cost, which are passed on as they are; the ledger is read
// once, and only when a metric is not in the table.
func TestShowback_Figures(t *testing.T) {
	const q = "/v1/showback?tenant=acme&from=2026-12-01&to=2027-01-01"
	mux, fb := readServer(t)
	fb.rows = []store.ShowbackRow{{Metric: "compute.cpu", Quantity: 24, Cost: 0.123456, Units: []string{"core"}, LevelHours: f64(2)}}
	for _, path := range []string{q, q + "&tag=team:red"} {
		r := figures(t, get(t, mux, path).Body.Bytes())
		if len(r) != 1 || r[0].Quantity != 24 || *r[0].Cost != 0.123456 || r[0].Usage == nil || *r[0].Usage != 2 || r[0].UsageUnit != "core-hours" || r[0].UsageState != "ok" {
			t.Errorf("%s: %+v", path, r)
		}
	}
	if fb.ledgerReads != 0 {
		t.Errorf("the ledger was read %d times for a metric the table has", fb.ledgerReads)
	}
	fb.rows = []store.ShowbackRow{{Metric: "storage.gib", Quantity: 40, Units: []string{"GiB"}, LevelHours: f64(40)}, {Metric: "queue.depth", Quantity: 7, Cost: 3, Units: []string{"message"}, LevelHours: f64(1)},
		{Metric: "compute.cpu", Quantity: 24, Cost: 5}}
	r := figures(t, get(t, mux, q).Body.Bytes())
	if *r[0].Usage != 40 || r[0].UsageUnit != "GiB-hours" {
		t.Errorf("a metric of the ledger: %+v", r[0])
	}
	if r[1].Usage != nil || r[1].UsageState != "unit-not-set" || *r[1].Cost != 3 {
		t.Errorf("an unknown metric keeps its cost and has no figure: %+v", r[1])
	}
	if r[2].Usage != nil || r[2].UsageState != "not-available" || *r[2].Cost != 5 {
		t.Errorf("a day without hours keeps its cost and has no figure: %+v", r[2])
	}
	if fb.ledgerReads != 1 {
		t.Errorf("the ledger was read %d times, want once", fb.ledgerReads)
	}
	fb.ledgerErr = errors.New("down")
	if w := get(t, mux, q); w.Code != 200 {
		t.Errorf("a failed ledger read took the answer away: %d %s", w.Code, w.Body)
	}
}

// The average price of one core-hour is the cost over the hours; the unit price of a record stays next to it. No price or no usage: no average.
func TestCompositionItems_Figures(t *testing.T) {
	mux, fb := readServer(t)
	fb.items = []store.CompositionItem{
		{Metric: "compute.cpu", Unit: "core", Currency: "USD", Status: "priced", Quantity: 24, LevelHours: 2, Cost: f64(0.5), UnitPrice: f64(0.5 / 24)},
		{Metric: "compute.memory", Unit: "GiB", Status: "unpriced", Quantity: 24, LevelHours: 2},
		{Metric: "storage.pvc", Unit: "GiB", Currency: "USD", Status: "priced", Cost: f64(0)},
		{Metric: "charge", Unit: "EUR", Currency: "EUR", Status: "priced", Quantity: 12, LevelHours: 8928, Cost: f64(12), UnitPrice: f64(1)},
	}
	r := figures(t, get(t, mux, "/v1/composition-items?tenant=acme&composition_id=c1&from=2026-12-01&to=2027-01-01").Body.Bytes())
	if *r[0].Usage != 2 || r[0].UsagePrice == nil || *r[0].UsagePrice != 0.25 || math.Abs(*r[0].UnitPrice-0.5/24) > 1e-15 || r[0].Quantity != 24 {
		t.Errorf("priced: %+v", r[0])
	}
	if *r[1].Usage != 2 || r[1].UsagePrice != nil || r[1].Cost != nil {
		t.Errorf("unpriced: %+v", r[1])
	}
	if *r[2].Usage != 0 || r[2].UsagePrice != nil {
		t.Errorf("no usage: %+v", r[2])
	}
	if *r[3].Usage != 12 || r[3].UsageUnit != "EUR" || *r[3].UsagePrice != 1 {
		t.Errorf("a charge: %+v", r[3])
	}
}
