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
