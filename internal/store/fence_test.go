package store

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

func fenceStore(t *testing.T, name string) (*Store, time.Time, time.Time) {
	st := testStore(t, name)
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertPrices(ctx, []PriceEntry{{PriceListID: "pl", Blueprint: "web-app", Metric: "compute.cpu", Unit: "core", UnitPrice: 10, Currency: "USD", ValidFrom: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}}); err != nil {
		t.Fatal(err)
	}
	return st, w0, w0.Add(5 * time.Minute)
}

// piece posts one piece of the cpu window [w0, w0+5m): the level over [start, end) is `level` cores, so the quantity is the integral over
// the span divided by the window, as the sampler writes it.
func piece(t *testing.T, st *Store, id string, level float64, start, end time.Duration, epoch *uint32) UsageRecord {
	t.Helper()
	return pieceOf(t, st, "c1", id, level, start, end, epoch)
}

func pieceOf(t *testing.T, st *Store, res, id string, level float64, start, end time.Duration, epoch *uint32) UsageRecord {
	t.Helper()
	ws, we := w0, w0.Add(5*time.Minute)
	r := UsageRecord{RecordID: id, Org: "o", Tenant: "acme", Blueprint: "web-app", ResourceID: res, Metric: "compute.cpu", Unit: "core", CompositionID: "c1",
		Quantity: level * (end - start).Seconds() / (5 * time.Minute).Seconds(), WindowStart: ws, WindowEnd: we, Source: "host-meter", PieceEpoch: epoch}
	if start > 0 {
		ps := ws.Add(start)
		r.PieceStart = &ps
	}
	if end < 5*time.Minute {
		pe := ws.Add(end)
		r.PieceEnd = &pe
	}
	if err := r.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertUsage(context.Background(), []UsageRecord{r}); err != nil {
		t.Fatal(err)
	}
	return r
}

func ep(n uint32) *uint32 { return &n }

// ratedRows is "id:quantity:cost ..." of the rated rows, sorted.
func ratedRows(t *testing.T, st *Store) string {
	t.Helper()
	return scalar(t, st, fmt.Sprintf(`SELECT arrayStringConcat(arraySort(groupArray(concat(record_id, ':', toString(round(quantity, 6)), ':', toString(round(cost, 6))))), ' ') FROM %s.showback_records FINAL`, st.db))
}

func mustFence(t *testing.T, st *Store) FenceResult {
	t.Helper()
	r, err := st.Fence(context.Background(), w0.Add(-time.Hour), w0.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// A frozen holder (epoch 4) posts [0, 3m) after its successor (epoch 5) posted [2m, 5m): the older piece is trimmed to the span nobody newer
// covers, [0, 2m); the newer one is rated whole; and the window is rated for exactly one core-window, not more.
func TestFenceTrimsAFrozenHoldersPiece(t *testing.T) {
	st, _, _ := fenceStore(t, "fence1")
	piece(t, st, "old", 1, 0, 3*time.Minute, ep(4))
	piece(t, st, "new", 1, 2*time.Minute, 5*time.Minute, ep(5))
	// Before the fence: the view rated both whole, 0.6 + 0.6 = 1.2 core-windows (the overbilling).
	if got := ratedRows(t, st); got != "new:0.6:6 old:0.6:6" {
		t.Fatalf("rated before the fence: %s", got)
	}
	r := mustFence(t, st)
	if r.Windows != 1 || r.Trimmed != 1 || r.Rewritten != 1 || r.SameEpochOverlap != 0 {
		t.Errorf("fence result: %+v", r)
	}
	// old keeps [0, 2m): 0.6 x 2/3 = 0.4; new whole 0.6; total 1.0 = one core over the window.
	if got := ratedRows(t, st); got != "new:0.6:6 old:0.4:4" {
		t.Errorf("rated after the fence: %s", got)
	}
	// The evidence is untouched.
	if got := scalar(t, st, fmt.Sprintf(`SELECT toString(round(sum(quantity), 6)) FROM %s.usage_records FINAL`, st.db)); got != "1.2" {
		t.Errorf("usage_records changed: %s", got)
	}
	// The rollups see the fenced rows.
	if err := st.RefreshRollups(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := scalar(t, st, fmt.Sprintf(`SELECT toString(round(sum(quantity), 6)) || '/' || toString(round(sum(cost), 6)) FROM %s.showback_daily`, st.db)); got != "1/10" {
		t.Errorf("daily rollup: %s, want 1/10", got)
	}
}

// Disjoint pieces of different epochs are what a clean handover produces: nothing is trimmed and nothing is written.
func TestFenceLeavesDisjointPiecesAlone(t *testing.T) {
	st, _, _ := fenceStore(t, "fence2")
	piece(t, st, "a", 1, 0, 2*time.Minute, ep(4))
	piece(t, st, "b", 1, 2*time.Minute, 5*time.Minute, ep(5))
	before := ratedRows(t, st)
	r := mustFence(t, st)
	if r.Windows != 1 || r.Trimmed != 0 || r.Rewritten != 0 {
		t.Errorf("fence result: %+v", r)
	}
	if got := ratedRows(t, st); got != before || got != "a:0.4:4 b:0.6:6" {
		t.Errorf("rated: %s (before %s)", got, before)
	}
}

// A piece wholly inside a newer epoch's span is rated 0 (still a rated row, never an unpriced one); a newer piece is never trimmed by an older one.
func TestFenceRatesAFullyCoveredPieceZero(t *testing.T) {
	st, _, _ := fenceStore(t, "fence3")
	piece(t, st, "old", 1, time.Minute, 2*time.Minute, ep(4))
	piece(t, st, "new", 1, 0, 5*time.Minute, ep(5))
	mustFence(t, st)
	if got := ratedRows(t, st); got != "new:1:10 old:0:0" {
		t.Errorf("rated: %s", got)
	}
	if got := scalar(t, st, fmt.Sprintf(`SELECT toString(count()) FROM %s.showback_records FINAL WHERE rated = 1 AND rating_status = 'rated'`, st.db)); got != "2" {
		t.Errorf("the covered piece must stay a rated row, not become a tariff gap: %s", got)
	}
}

// Rows with no epoch (a writer that sends none) neither trim nor are trimmed: they are rated as they always were, overlap or not.
func TestFenceIgnoresLegacyPieces(t *testing.T) {
	st, _, _ := fenceStore(t, "fence4")
	piece(t, st, "a", 1, 0, 3*time.Minute, nil)
	piece(t, st, "b", 1, 2*time.Minute, 5*time.Minute, nil)
	piece(t, st, "c", 1, 0, 3*time.Minute, ep(1)) // one epoch alone, beside legacy rows: nothing to fence
	before := ratedRows(t, st)
	if r := mustFence(t, st); r.Windows != 0 || r.Rewritten != 0 {
		t.Errorf("fence result: %+v", r)
	}
	if got := ratedRows(t, st); got != before {
		t.Errorf("rated changed: %s -> %s", before, got)
	}
}

// Two pieces of one series and one epoch that overlap must not happen. It is neither trimmed nor summed in silence: it is counted (and
// logged), the rows stay as the view rated them, and a third piece of another epoch is still fenced.
func TestFenceFlagsASameEpochOverlap(t *testing.T) {
	st, _, _ := fenceStore(t, "fence5")
	piece(t, st, "x1", 1, 0, 3*time.Minute, ep(7))
	piece(t, st, "x2", 1, 2*time.Minute, 5*time.Minute, ep(7))
	r := mustFence(t, st)
	if r.SameEpochOverlap != 1 || r.Trimmed != 0 || r.Rewritten != 0 {
		t.Errorf("fence result: %+v (the overlap is flagged, nothing trimmed)", r)
	}
	if got := ratedRows(t, st); got != "x1:0.6:6 x2:0.6:6" {
		t.Errorf("rated: %s (as the view rated them)", got)
	}
	piece(t, st, "y", 1, 2*time.Minute, 5*time.Minute, ep(8)) // a newer epoch trims both older rows as usual
	r = mustFence(t, st)
	if r.SameEpochOverlap != 1 || r.Trimmed != 2 {
		t.Errorf("fence result with a newer epoch: %+v", r)
	}
}

// The fence is idempotent, and it is a function of the stored rows: a re-post of the trimmed piece (the view rates it whole again), and a
// re-rate of the window, both end in the same rated rows.
func TestFenceIsIdempotentAndSurvivesReratingAndRepost(t *testing.T) {
	st, from, to := fenceStore(t, "fence6")
	ctx := context.Background()
	old := piece(t, st, "old", 1, 0, 3*time.Minute, ep(4))
	piece(t, st, "new", 1, 2*time.Minute, 5*time.Minute, ep(5))
	mustFence(t, st)
	want := "new:0.6:6 old:0.4:4"
	if r := mustFence(t, st); r.Rewritten != 0 {
		t.Errorf("a second pass wrote %d rows", r.Rewritten)
	}
	// A re-post of the old piece: the rating view writes it whole, with a newer rated_at.
	if err := st.InsertUsage(ctx, []UsageRecord{old}); err != nil {
		t.Fatal(err)
	}
	if got := ratedRows(t, st); got != "new:0.6:6 old:0.6:6" {
		t.Fatalf("after the re-post, before the fence: %s", got)
	}
	if r := mustFence(t, st); r.Rewritten != 1 {
		t.Errorf("repair pass: %+v", r)
	}
	if got := ratedRows(t, st); got != want {
		t.Errorf("after the repair: %s", got)
	}
	// Re-rating the window (the admin path) re-inserts every usage row through the view, and ends fenced.
	for i := 0; i < 2; i++ {
		if err := st.Rerate(ctx, from.Add(-time.Hour), to.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		if got := ratedRows(t, st); got != want {
			t.Errorf("after rerate %d: %s", i+1, got)
		}
	}
	if got := scalar(t, st, fmt.Sprintf(`SELECT toString(round(sum(quantity), 6)) FROM %s.showback_daily`, st.db)); got != "1" {
		t.Errorf("daily rollup after rerate: %s", got)
	}
}

// The billing-unchanged control: windows covered by one epoch (the steady state) are not read, not rewritten, and rated exactly as the same
// rows without an epoch.
func TestFenceLeavesSingleEpochWindowsAsTheyAre(t *testing.T) {
	run := func(epoch *uint32) (string, FenceResult) {
		st, _, _ := fenceStore(t, "fence7")
		piece(t, st, "whole", 1, 0, 5*time.Minute, epoch)
		pieceOf(t, st, "c2", "other", 2, 0, 5*time.Minute, epoch)
		return ratedRows(t, st), mustFence(t, st)
	}
	without, _ := run(nil)
	with, r := run(ep(9))
	if without != with {
		t.Errorf("rated rows differ with an epoch: %q vs %q", without, with)
	}
	if r.Windows != 0 || r.Rewritten != 0 {
		t.Errorf("fence result: %+v", r)
	}
	if !strings.Contains(with, "whole:1:10") {
		t.Errorf("rated: %s", with)
	}
}

// The migration adds piece_epoch (nullable) to both tables, and the rating view copies it.
func TestPieceEpochIsStoredAndCopiedByTheRatingView(t *testing.T) {
	st, _, _ := fenceStore(t, "fence8")
	piece(t, st, "e", 1, 0, 5*time.Minute, ep(3))
	piece(t, st, "n", 1, 0, 5*time.Minute, nil)
	for _, tbl := range []string{"usage_records", "showback_records"} {
		got := scalar(t, st, fmt.Sprintf(`SELECT arrayStringConcat(arraySort(groupArray(concat(record_id, ':', ifNull(toString(piece_epoch), 'NULL')))), ' ') FROM %s.%s FINAL`, st.db, tbl))
		if got != "e:3 n:NULL" {
			t.Errorf("%s: %s", tbl, got)
		}
	}
}

// An estate from before migration 023 (no piece_epoch on either table, the rating view without it) gets the column and the view's new
// query in place, keeps its rows (read as no epoch), and rates a row that carries one.
func TestMigrate023_AddsPieceEpochAndSwapsTheView(t *testing.T) {
	st, _, _ := fenceStore(t, "mig023")
	ctx := context.Background()
	piece(t, st, "old-row", 1, 0, 5*time.Minute, nil)
	sel, err := st.ratingSelect()
	if err != nil {
		t.Fatal(err)
	}
	oldSel := strings.Replace(sel, ",\n    piece_epoch\nFROM", "\nFROM", 1)
	if oldSel == sel {
		t.Fatal("the rating view does not end with piece_epoch")
	}
	exec(t, st, "DROP VIEW "+st.db+".mv_usage_to_showback")
	exec(t, st, "ALTER TABLE "+st.db+".usage_records DROP COLUMN piece_epoch")
	exec(t, st, "ALTER TABLE "+st.db+".showback_records DROP COLUMN piece_epoch")
	exec(t, st, "CREATE MATERIALIZED VIEW "+st.db+".mv_usage_to_showback TO "+st.db+".showback_records AS "+oldSel)
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(ctx); err != nil { // re-running is a no-op
		t.Fatal(err)
	}
	for _, tbl := range []string{"usage_records", "showback_records"} {
		if got := scalar(t, st, fmt.Sprintf(`SELECT type FROM system.columns WHERE database = '%s' AND table = '%s' AND name = 'piece_epoch'`, st.db, tbl)); got != "Nullable(UInt32)" {
			t.Errorf("%s.piece_epoch: %q", tbl, got)
		}
	}
	if q, _, err := st.createQuery(ctx, "mv_usage_to_showback"); err != nil || !strings.Contains(q, "piece_epoch") {
		t.Errorf("the rating view was not swapped to the new query: %v", err)
	}
	piece(t, st, "new-row", 1, 0, 5*time.Minute, ep(2))
	if got := scalar(t, st, fmt.Sprintf(`SELECT arrayStringConcat(arraySort(groupArray(concat(record_id, ':', ifNull(toString(piece_epoch), 'NULL')))), ' ') FROM %s.showback_records FINAL`, st.db)); got != "new-row:2 old-row:NULL" {
		t.Errorf("rated rows: %s (the old row is kept, read as no epoch; the new one carries its epoch)", got)
	}
}
