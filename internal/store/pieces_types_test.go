package store

import (
	"encoding/json"
	"testing"
	"time"
)

func TestUsagePieceValidationAndID(t *testing.T) {
	ws, we := w0, w0.Add(5*time.Minute)
	mid, late := ws.Add(2*time.Minute), ws.Add(4*time.Minute)
	base := func() UsageRecord {
		return UsageRecord{Org: "o", Tenant: "t", Blueprint: "b", ResourceID: "r", Metric: "m", Quantity: 1, Unit: "u", WindowStart: ws, WindowEnd: we, Source: "host-meter", CompositionID: "c"}
	}
	whole, first, second := base(), base(), base()
	first.PieceEnd = &mid
	second.PieceStart = &mid
	for _, r := range []*UsageRecord{&whole, &first, &second} {
		if err := r.Validate(); err != nil {
			t.Fatal(err)
		}
	}
	if whole.RecordID != first.RecordID {
		t.Errorf("a piece that starts with its window keeps the id the window always had: %s != %s", whole.RecordID, first.RecordID)
	}
	if second.RecordID == whole.RecordID {
		t.Error("a later piece must not collide with the first")
	}
	again := base()
	again.PieceStart = &mid
	_ = again.Validate()
	if again.RecordID != second.RecordID {
		t.Error("a piece does not have a stable id")
	}
	for name, mod := range map[string]func(*UsageRecord){
		"start before the window": func(r *UsageRecord) { x := ws.Add(-time.Second); r.PieceStart = &x },
		"start at the end":        func(r *UsageRecord) { r.PieceStart = &we },
		"end at the start":        func(r *UsageRecord) { r.PieceEnd = &ws },
		"end after the window":    func(r *UsageRecord) { x := we.Add(time.Second); r.PieceEnd = &x },
		"end before start":        func(r *UsageRecord) { r.PieceStart = &late; r.PieceEnd = &mid },
	} {
		r := base()
		mod(&r)
		if r.Validate() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	var u UsageRecord
	if err := json.Unmarshal([]byte(`{"org":"o","tenant":"t","blueprint":"b","metric":"m","quantity":1,"unit":"u","windowStart":"2026-12-01T10:00:00Z","windowEnd":"2026-12-01T10:05:00Z","piece_start":"2026-12-01T10:02:00Z"}`), &u); err != nil || u.PieceStart == nil || !u.PieceStart.Equal(mid) {
		t.Errorf("piece_start not read: %+v %v", u.PieceStart, err)
	}
}

// piece_epoch is an optional unsigned field; epoch 0 (the first holder of a new Lease) is a value, not an absent one, and it is not part of
// the record id.
func TestPieceEpochJSON(t *testing.T) {
	base := `{"org":"o","tenant":"t","blueprint":"b","metric":"m","quantity":1,"unit":"u","windowStart":"2026-12-01T10:00:00Z","windowEnd":"2026-12-01T10:05:00Z"`
	var none, zero, five UsageRecord
	for _, c := range []struct {
		u    *UsageRecord
		json string
	}{{&none, base + `}`}, {&zero, base + `,"piece_epoch":0,"piece_lease":"ns/n","piece_lease_at":1780000000}`}, {&five, base + `,"piece_epoch":5,"piece_lease":"ns/n","piece_lease_at":1780000000}`}} {
		if err := json.Unmarshal([]byte(c.json), c.u); err != nil {
			t.Fatal(err)
		}
		if err := c.u.Validate(); err != nil {
			t.Fatal(err)
		}
	}
	if none.PieceEpoch != nil || zero.PieceEpoch == nil || *zero.PieceEpoch != 0 || five.PieceEpoch == nil || *five.PieceEpoch != 5 {
		t.Errorf("epochs: %v %v %v", none.PieceEpoch, zero.PieceEpoch, five.PieceEpoch)
	}
	if none.RecordID != zero.RecordID || zero.RecordID != five.RecordID {
		t.Errorf("the epoch changed the record id: %s %s %s", none.RecordID, zero.RecordID, five.RecordID)
	}
	var bad UsageRecord
	if err := json.Unmarshal([]byte(base+`,"piece_epoch":-1,"piece_lease":"ns/n","piece_lease_at":5}`), &bad); err == nil {
		t.Error("a negative epoch was accepted")
	}
}
