package store

import (
	"context"
	"fmt"
	"math"
	"math/rand"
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
	return pieceIn(t, st, "ns/meter", 1780000000, res, id, level, start, end, epoch)
}

// pieceIn posts a piece of Lease `lease` (created at leaseAt) for the series of resource `res`.
func pieceIn(t *testing.T, st *Store, lease string, leaseAt uint32, res, id string, level float64, start, end time.Duration, epoch *uint32) UsageRecord {
	t.Helper()
	ws, we := w0, w0.Add(5*time.Minute)
	r := UsageRecord{RecordID: id, Org: "o", Tenant: "acme", Blueprint: "web-app", ResourceID: res, Metric: "compute.cpu", Unit: "core", CompositionID: "c1",
		Quantity: level * (end - start).Seconds() / (5 * time.Minute).Seconds(), WindowStart: ws, WindowEnd: we, Source: "host-meter", PieceEpoch: epoch}
	if epoch != nil {
		r.PieceLease, r.PieceLeaseAt = lease, leaseAt
	}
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

// ratedRows is "id:quantity:cost ..." of the rated rows as a reader sees them (through showback_rated), sorted.
func ratedRows(t *testing.T, st *Store) string {
	t.Helper()
	return scalar(t, st, fmt.Sprintf(`SELECT arrayStringConcat(arraySort(groupArray(concat(record_id, ':', toString(round(quantity, 6)), ':', toString(round(cost, 6))))), ' ') FROM %s.showback_rated`, st.db))
}

func mustFence(t *testing.T, st *Store) FenceResult {
	t.Helper()
	r, err := st.FenceReport(context.Background(), w0.Add(-time.Hour), w0.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// stored is the rated rows as the rating view wrote them (before any fence).
func stored(t *testing.T, st *Store) string {
	t.Helper()
	return scalar(t, st, fmt.Sprintf(`SELECT arrayStringConcat(arraySort(groupArray(concat(record_id, ':', toString(round(quantity, 6)), ':', toString(round(cost, 6))))), ' ') FROM %s.showback_records FINAL`, st.db))
}

// A frozen holder (epoch 4) posts [0, 3m) after its successor (epoch 5) posted [2m, 5m): the older piece is rated for the span nobody newer
// covers, [0, 2m); the newer one whole; and the window is rated for exactly one core-window, not more. The stored rows stay as the rating
// view wrote them: the fence is in the read path.
func TestFenceTrimsAFrozenHoldersPieceInTheReadPath(t *testing.T) {
	st, _, _ := fenceStore(t, "fence1")
	piece(t, st, "old", 1, 0, 3*time.Minute, ep(4))
	piece(t, st, "new", 1, 2*time.Minute, 5*time.Minute, ep(5))
	// old keeps [0, 2m): 0.6 x 2/3 = 0.4; new whole 0.6; total 1.0 = one core over the window. At once, with no pass in between.
	if got := ratedRows(t, st); got != "new:0.6:6 old:0.4:4" {
		t.Errorf("rated as a reader sees it: %s", got)
	}
	if got := stored(t, st); got != "new:0.6:6 old:0.6:6" {
		t.Errorf("the stored rows were rewritten: %s", got)
	}
	r := mustFence(t, st)
	if r.Windows != 1 || r.Trimmed != 1 || r.SameEpochOverlap != 0 {
		t.Errorf("fence report: %+v", r)
	}
	// The evidence is untouched.
	if got := scalar(t, st, fmt.Sprintf(`SELECT toString(round(sum(quantity), 6)) FROM %s.usage_records FINAL`, st.db)); got != "1.2" {
		t.Errorf("usage_records changed: %s", got)
	}
	// The rollups (and so the cost pages, budgets and exports that read them) see the fenced rows at their next refresh.
	if err := st.RefreshRollups(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := scalar(t, st, fmt.Sprintf(`SELECT toString(round(sum(quantity), 6)) || '/' || toString(round(sum(cost), 6)) FROM %s.showback_daily`, st.db)); got != "1/10" {
		t.Errorf("daily rollup: %s, want 1/10", got)
	}
	if got := scalar(t, st, fmt.Sprintf(`SELECT toString(round(sum(quantity), 6)) || '/' || toString(round(sum(cost), 6)) FROM %s.showback_daily_by_tag`, st.db)); got != "1/10" && got != "2/20" {
		t.Errorf("by-tag rollup: %s", got)
	}
	// The composition page.
	items, err := st.CompositionItems(context.Background(), "acme", "c1", w0.Add(-time.Hour), w0.Add(time.Hour))
	if err != nil || len(items) != 1 || items[0].Cost == nil || math.Abs(*items[0].Cost-10) > 1e-9 || math.Abs(items[0].Quantity-1) > 1e-9 {
		t.Errorf("composition items: %+v %v", items, err)
	}
}

// An overlap that arrives long after the window was rolled up (no horizon): the rollup of a day already refreshed unfenced is corrected at the
// next refresh by the view, with nothing to run in between.
func TestFenceAppliesToALateOverlapOfAnAlreadyRolledUpDay(t *testing.T) {
	st, _, _ := fenceStore(t, "fence1b")
	ctx := context.Background()
	piece(t, st, "old", 1, 0, 3*time.Minute, ep(4))
	if err := st.RefreshRollups(ctx); err != nil {
		t.Fatal(err)
	}
	day := func() string {
		return scalar(t, st, fmt.Sprintf(`SELECT toString(round(sum(quantity), 6)) || '/' || toString(round(sum(cost), 6)) FROM %s.showback_daily`, st.db))
	}
	if got := day(); got != "0.6/6" {
		t.Fatalf("rollup before the overlap: %s", got)
	}
	piece(t, st, "new", 1, 2*time.Minute, 5*time.Minute, ep(5)) // arrives later
	if err := st.RefreshRollups(ctx); err != nil {
		t.Fatal(err)
	}
	if got := day(); got != "1/10" {
		t.Errorf("rollup after the late overlap: %s, want 1/10 (0.4 + 0.6)", got)
	}
}

// Disjoint pieces of different epochs are what a clean handover produces: nothing is trimmed.
func TestFenceLeavesDisjointPiecesAlone(t *testing.T) {
	st, _, _ := fenceStore(t, "fence2")
	piece(t, st, "a", 1, 0, 2*time.Minute, ep(4))
	piece(t, st, "b", 1, 2*time.Minute, 5*time.Minute, ep(5))
	if got := ratedRows(t, st); got != stored(t, st) || got != "a:0.4:4 b:0.6:6" {
		t.Errorf("rated: %s (stored %s)", got, stored(t, st))
	}
	if r := mustFence(t, st); r.Windows != 1 || r.Trimmed != 0 {
		t.Errorf("fence report: %+v", r)
	}
}

// A piece wholly inside a newer epoch's span is rated 0 (still a rated row, never an unpriced one); a newer piece is never trimmed by an older one.
func TestFenceRatesAFullyCoveredPieceZero(t *testing.T) {
	st, _, _ := fenceStore(t, "fence3")
	piece(t, st, "old", 1, time.Minute, 2*time.Minute, ep(4))
	piece(t, st, "new", 1, 0, 5*time.Minute, ep(5))
	if got := ratedRows(t, st); got != "new:1:10 old:0:0" {
		t.Errorf("rated: %s", got)
	}
	if got := scalar(t, st, fmt.Sprintf(`SELECT toString(count()) FROM %s.showback_rated WHERE rated = 1 AND rating_status = 'rated'`, st.db)); got != "2" {
		t.Errorf("the covered piece must stay a rated row, not become a tariff gap: %s", got)
	}
}

// Rows with no epoch (a writer that sends none) neither trim nor are trimmed: they are rated as they always were, overlap or not.
func TestFenceIgnoresLegacyPieces(t *testing.T) {
	st, _, _ := fenceStore(t, "fence4")
	piece(t, st, "a", 1, 0, 3*time.Minute, nil)
	piece(t, st, "b", 1, 2*time.Minute, 5*time.Minute, nil)
	piece(t, st, "c", 1, 0, 3*time.Minute, ep(1)) // one epoch alone, beside legacy rows: nothing to fence
	if got := ratedRows(t, st); got != stored(t, st) {
		t.Errorf("rated differs from stored: %s vs %s", got, stored(t, st))
	}
	if r := mustFence(t, st); r.Windows != 0 {
		t.Errorf("fence report: %+v", r)
	}
}

// Two pieces of one series and one epoch that overlap must not happen. It is neither trimmed nor summed in silence: the rows are rated as
// stored, the report counts it (and logs it), and a third piece of a newer epoch still fences both.
func TestFenceFlagsASameEpochOverlap(t *testing.T) {
	st, _, _ := fenceStore(t, "fence5")
	piece(t, st, "x1", 1, 0, 3*time.Minute, ep(7))
	piece(t, st, "x2", 1, 2*time.Minute, 5*time.Minute, ep(7))
	r := mustFence(t, st)
	if r.SameEpochOverlap != 1 || r.Trimmed != 0 {
		t.Errorf("fence report: %+v (flagged, nothing trimmed)", r)
	}
	if got := ratedRows(t, st); got != "x1:0.6:6 x2:0.6:6" {
		t.Errorf("rated: %s (as stored)", got)
	}
	piece(t, st, "y", 1, 2*time.Minute, 5*time.Minute, ep(8)) // a newer epoch trims both older rows as usual
	r = mustFence(t, st)
	if r.SameEpochOverlap != 1 || r.Trimmed != 2 {
		t.Errorf("fence report with a newer epoch: %+v", r)
	}
	if got := ratedRows(t, st); got != "x1:0.4:4 x2:0:0 y:0.6:6" {
		t.Errorf("rated with a newer epoch: %s", got)
	}
}

// The fence is a function of the stored rows: a re-post of the trimmed piece (the view rates it whole again) and re-rating the window (the
// admin path, twice) end in the same value as a reader sees it, with no pass to run.
func TestFenceSurvivesRepostAndRerating(t *testing.T) {
	st, from, to := fenceStore(t, "fence6")
	ctx := context.Background()
	old := piece(t, st, "old", 1, 0, 3*time.Minute, ep(4))
	piece(t, st, "new", 1, 2*time.Minute, 5*time.Minute, ep(5))
	want := "new:0.6:6 old:0.4:4"
	if got := ratedRows(t, st); got != want {
		t.Fatalf("rated: %s", got)
	}
	if err := st.InsertUsage(ctx, []UsageRecord{old}); err != nil {
		t.Fatal(err)
	}
	if got := ratedRows(t, st); got != want {
		t.Errorf("after the re-post: %s", got)
	}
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

// The billing-unchanged control: windows covered by one epoch (the steady state) read exactly as the same rows without an epoch, and the
// factor view has no row for them.
func TestFenceLeavesSingleEpochWindowsAsTheyAre(t *testing.T) {
	run := func(epoch *uint32) (string, string, string) {
		st, _, _ := fenceStore(t, "fence7")
		piece(t, st, "whole", 1, 0, 5*time.Minute, epoch)
		pieceOf(t, st, "c2", "other", 2, 0, 5*time.Minute, epoch)
		if err := st.RefreshRollups(context.Background()); err != nil {
			t.Fatal(err)
		}
		return ratedRows(t, st), stored(t, st), scalar(t, st, fmt.Sprintf(`SELECT toString(count()) FROM %s.showback_fence`, st.db))
	}
	without, _, _ := run(nil)
	with, st2, factors := run(ep(9))
	if without != with || with != st2 {
		t.Errorf("rated rows differ with an epoch: %q vs %q (stored %q)", without, with, st2)
	}
	if factors != "0" {
		t.Errorf("%s factor rows for single-epoch windows", factors)
	}
	if !strings.Contains(with, "whole:1:10") {
		t.Errorf("rated: %s", with)
	}
}

// refFactor is a reference written apart from the SQL and from factorOf: it works at millisecond resolution, marking for each piece the
// milliseconds covered by a piece of a higher order of the SAME Lease and the SAME series of the same window.
type refPiece struct {
	id, lease, series string
	win               int
	order             uint64
	a, b              int // ms offsets inside the 5-minute window
}

func refFactor(p refPiece, all []refPiece) float64 {
	covered := make([]bool, p.b-p.a)
	for _, o := range all {
		if o.win != p.win || o.lease != p.lease || o.series != p.series || o.order <= p.order {
			continue
		}
		for ms := o.a; ms < o.b; ms++ {
			if ms >= p.a && ms < p.b {
				covered[ms-p.a] = true
			}
		}
	}
	n := 0
	for _, c := range covered {
		if !c {
			n++
		}
	}
	return float64(n) / float64(len(covered))
}

// The SQL factor equals the reference for random overlapping pieces of several epochs, series and Leases (two Leases, one of them recreated
// later with a count back at 0): a piece is trimmed only by a higher order of its own series and Lease.
func TestFenceSQLMatchesTheReference(t *testing.T) {
	st, _, _ := fenceStore(t, "fence9")
	rnd := rand.New(rand.NewSource(7))
	const windowMs = 5 * 60 * 1000
	type lease struct {
		name string
		at   uint32
	}
	leases := []lease{{"ns/child-reader", 1780000000}, {"ns/host-meter", 1780000100}, {"ns/child-reader", 1780900000}} // the third: the first recreated
	var all []refPiece
	ctx := context.Background()
	for w := 0; w < 10; w++ {
		ws := w0.Add(time.Duration(w) * 5 * time.Minute)
		for p := 0; p < 3+rnd.Intn(4); p++ {
			a := rnd.Intn(windowMs - 1000)
			b := a + 1000 + rnd.Intn(windowMs-a-999)
			l := leases[rnd.Intn(len(leases))]
			epoch := uint32(rnd.Intn(4))
			for _, res := range []string{"c1", "c2", "c3"} {
				id := fmt.Sprintf("w%d-p%d-%s", w, p, res)
				ps, pe := ws.Add(time.Duration(a)*time.Millisecond), ws.Add(time.Duration(b)*time.Millisecond)
				r := UsageRecord{RecordID: id, Org: "o", Tenant: "acme", Blueprint: "web-app", ResourceID: res, Metric: "compute.cpu", Unit: "core",
					Quantity: float64(b-a) / windowMs, WindowStart: ws, WindowEnd: ws.Add(5 * time.Minute), Source: "host-meter", PieceEpoch: ep(epoch),
					PieceLease: l.name, PieceLeaseAt: l.at, PieceStart: &ps, PieceEnd: &pe}
				if a == 0 {
					r.PieceStart = nil
				}
				if b == windowMs {
					r.PieceEnd = nil
				}
				if err := r.Validate(); err != nil {
					t.Fatal(err)
				}
				if err := st.InsertUsage(ctx, []UsageRecord{r}); err != nil {
					t.Fatal(err)
				}
				all = append(all, refPiece{id, l.name, res, w, uint64(l.at)<<32 | uint64(epoch), a, b})
			}
		}
	}
	rs, err := st.conn.Query(ctx, fmt.Sprintf(`SELECT record_id, factor FROM %s.showback_fence`, st.db))
	if err != nil {
		t.Fatal(err)
	}
	sql := map[string]float64{}
	for rs.Next() {
		var id string
		var f float64
		if err := rs.Scan(&id, &f); err != nil {
			t.Fatal(err)
		}
		sql[id] = f
	}
	rs.Close()
	trimmed, crossLease, crossSeries := 0, 0, 0
	for _, p := range all {
		want := refFactor(p, all)
		got, in := sql[p.id]
		if !in {
			got = 1 // no factor row: not in a multi-order group
		}
		if math.Abs(got-want) > 1e-3 { // the reference is exact to the millisecond, the view to the millisecond too; rounding only
			t.Errorf("%s: SQL factor %v (row %v), reference %v", p.id, got, in, want)
		}
		if want < 1 {
			trimmed++
		}
		// A piece that would be trimmed if leases or series were mixed, and is not: the test proves isolation, not only agreement.
		for _, o := range all {
			if o.win == p.win && o.order > p.order && o.b > p.a && o.a < p.b {
				if o.lease != p.lease && o.series == p.series {
					crossLease++
				}
				if o.series != p.series && o.lease == p.lease {
					crossSeries++
				}
			}
		}
	}
	if trimmed < 15 || crossLease < 15 || crossSeries < 15 {
		t.Errorf("the random set exercised too little: %d trimmed, %d cross-lease and %d cross-series overlaps", trimmed, crossLease, crossSeries)
	}
}

// The child reader and the sandbox meter post the same source and tenant in the same windows with the epochs of two different Leases: an
// epoch of one is never compared with an epoch of the other, so neither is trimmed.
func TestFenceNeverComparesTwoLeases(t *testing.T) {
	st, _, _ := fenceStore(t, "fence11")
	pieceIn(t, st, "ns/child-reader", 1780000000, "c1", "cr", 1, 0, 5*time.Minute, ep(9))
	pieceIn(t, st, "ns/host-meter", 1780000000, "c1", "sb", 1, 0, 5*time.Minute, ep(1))
	if got := ratedRows(t, st); got != "cr:1:10 sb:1:10" {
		t.Errorf("rated: %s: the sandbox piece must not be trimmed by the child reader's epoch", got)
	}
	if got := scalar(t, st, fmt.Sprintf(`SELECT toString(count()) FROM %s.showback_fence`, st.db)); got != "0" {
		t.Errorf("%s factor rows for pieces of two Leases", got)
	}
}

// A piece of one series is never trimmed by a higher epoch of another series of the same Lease and window: the old holder (epoch 4) posted
// compositions A and B, the successor (5) only A; B keeps its whole piece, A is trimmed.
func TestFenceTrimsOnlyTheSameSeries(t *testing.T) {
	st, _, _ := fenceStore(t, "fence12")
	pieceOf(t, st, "A", "a-old", 1, 0, 3*time.Minute, ep(4))
	pieceOf(t, st, "B", "b-old", 1, 0, 3*time.Minute, ep(4))
	pieceOf(t, st, "A", "a-new", 1, 2*time.Minute, 5*time.Minute, ep(5))
	if got := ratedRows(t, st); got != "a-new:0.6:6 a-old:0.4:4 b-old:0.6:6" {
		t.Errorf("rated: %s: B has no newer piece and must be rated whole", got)
	}
}

// A Lease deleted and created again restarts its count at 0 but is newer: a frozen holder from before (epoch 7 of the old Lease) does not
// outrank the new holder (epoch 0 of the recreated one); the new piece is whole and the old one is trimmed by it.
func TestFenceOrdersARecreatedLeaseAfterTheOldOne(t *testing.T) {
	st, _, _ := fenceStore(t, "fence13")
	pieceIn(t, st, "ns/meter", 1780000000, "c1", "old", 1, 0, 3*time.Minute, ep(7))
	pieceIn(t, st, "ns/meter", 1780900000, "c1", "new", 1, 2*time.Minute, 5*time.Minute, ep(0))
	if got := ratedRows(t, st); got != "new:0.6:6 old:0.4:4" {
		t.Errorf("rated: %s: the recreated Lease's piece must win", got)
	}
}

// An epoch without its Lease (or a Lease without an epoch) is refused: it would be compared with something it cannot be compared with.
func TestEpochNeedsItsLease(t *testing.T) {
	base := func() UsageRecord {
		return UsageRecord{Org: "o", Tenant: "t", Blueprint: "b", ResourceID: "r", Metric: "m", Quantity: 1, Unit: "u", WindowStart: w0, WindowEnd: w0.Add(5 * time.Minute)}
	}
	for name, mod := range map[string]func(*UsageRecord){
		"epoch only":     func(r *UsageRecord) { r.PieceEpoch = ep(1) },
		"epoch no stamp": func(r *UsageRecord) { r.PieceEpoch, r.PieceLease = ep(1), "ns/n" },
		"lease only":     func(r *UsageRecord) { r.PieceLease, r.PieceLeaseAt = "ns/n", 5 },
	} {
		r := base()
		mod(&r)
		if err := r.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	r := base()
	r.PieceEpoch, r.PieceLease, r.PieceLeaseAt = ep(0), "ns/n", 5
	if err := r.Validate(); err != nil {
		t.Errorf("a complete tenure: %v", err)
	}
	if err := (&UsageRecord{}).UnmarshalJSON([]byte(`{"piece_lease":"ns/n","piece_lease_at":5,"piece_epoch":2}`)); err != nil {
		t.Errorf("the tenure on the wire: %v", err)
	}
}

// The candidates index names the (source, Lease, window) keys with more than one order (the handover windows) and nothing else, so the fence
// reads usage_records only for those; the fence still gives a factor only to a series that has two orders itself.
func TestFenceCandidatesNameOnlyMultiOrderWindows(t *testing.T) {
	st, _, _ := fenceStore(t, "fence14")
	count := func() string {
		return scalar(t, st, fmt.Sprintf(`SELECT toString(count()) FROM (SELECT source, piece_lease, window_start FROM %s.fence_candidates GROUP BY 1, 2, 3 HAVING min(lo) < max(hi))`, st.db))
	}
	pieceOf(t, st, "A", "a1", 1, 0, 5*time.Minute, ep(1)) // one order in the window: not a candidate
	pieceOf(t, st, "B", "b0", 1, 0, 5*time.Minute, ep(1))
	if got := count(); got != "0" {
		t.Errorf("candidate keys in a one-tenure window: %s", got)
	}
	pieceOf(t, st, "B", "b1", 1, 3*time.Minute, 5*time.Minute, ep(2)) // a second tenure in the window: the window is a candidate
	if got := count(); got != "1" {
		t.Errorf("candidate keys with more than one order: %s, want 1", got)
	}
	if got := scalar(t, st, fmt.Sprintf(`SELECT arrayStringConcat(arraySort(groupArray(record_id)), ' ') FROM %s.showback_fence`, st.db)); got != "b0 b1" {
		t.Errorf("factor rows: %s, want the two pieces of B only (A has one tenure of its own)", got)
	}
}

// An estate whose rollup views still read showback_records (before this change) has them recreated to read showback_rated, keeps the days
// they had accumulated, and the stored rows are untouched.
func TestMigrateRecreatesRollupsToReadTheFencedRows(t *testing.T) {
	st, _, _ := fenceStore(t, "fence10")
	ctx := context.Background()
	piece(t, st, "p", 1, 0, 5*time.Minute, ep(1))
	if err := st.RefreshRollups(ctx); err != nil {
		t.Fatal(err)
	}
	// An older day, carried only by the rollup table.
	exec(t, st, fmt.Sprintf(`INSERT INTO %s.showback_daily (day, org, tenant, blueprint, metric, currency, quantity, cost) VALUES ('2025-01-01', 'o', 'old', 'web-app', 'compute.cpu', 'USD', 3, 30)`, st.db))
	// The rollup as it was: its query reads the raw rated table.
	q, ok, err := st.createQuery(ctx, "mv_showback_daily")
	if err != nil || !ok {
		t.Fatal(err)
	}
	if !strings.Contains(q, "showback_rated") {
		t.Fatalf("the rollup does not read showback_rated: %s", q)
	}
	exec(t, st, "DROP VIEW "+st.db+".mv_showback_daily")
	oldQ := strings.ReplaceAll(strings.Replace(q, "CREATE MATERIALIZED VIEW "+st.db+".mv_showback_daily", "CREATE MATERIALIZED VIEW "+st.db+".mv_showback_daily", 1), st.db+".showback_rated AS r", st.db+".showback_records AS r FINAL")
	exec(t, st, oldQ)
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	q2, _, err := st.createQuery(ctx, "mv_showback_daily")
	if err != nil || !strings.Contains(q2, "showback_rated") {
		t.Fatalf("the rollup was not recreated to read the fenced rows: %v", err)
	}
	if got := scalar(t, st, fmt.Sprintf(`SELECT toString(sum(quantity)) FROM %s.showback_daily WHERE tenant = 'old'`, st.db)); got != "3" {
		t.Errorf("the accumulated days were lost: %s", got)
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
	oldSel := strings.Replace(sel, ",\n    piece_epoch,\n    piece_lease,\n    piece_lease_at\nFROM", "\nFROM", 1)
	if oldSel == sel {
		t.Fatal("the rating view does not end with the lease columns")
	}
	exec(t, st, "DROP VIEW "+st.db+".mv_usage_to_showback")
	exec(t, st, "DROP VIEW "+st.db+".mv_usage_fence_candidates")
	exec(t, st, "DROP VIEW "+st.db+".showback_fence")
	exec(t, st, "DROP VIEW "+st.db+".showback_rated")
	for _, tbl := range []string{"usage_records", "showback_records"} {
		for _, c := range []string{"piece_epoch", "piece_lease", "piece_lease_at"} {
			exec(t, st, "ALTER TABLE "+st.db+"."+tbl+" DROP COLUMN "+c)
		}
	}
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

// A usage_records restored from a backup (or rows written before the insert-time feed existed) never passed through mv_usage_fence_candidates:
// the fence would silently do nothing for them. The migration puts them in fence_candidates; running it again changes nothing.
func TestMigrateBackfillsFenceCandidatesOfRestoredRows(t *testing.T) {
	st, _, _ := fenceStore(t, "fence15")
	ctx := context.Background()
	exec(t, st, "DROP VIEW "+st.db+".mv_usage_fence_candidates") // the rows come in with no feed, as an ATTACH does
	piece(t, st, "old", 1, 0, 3*time.Minute, ep(4))
	piece(t, st, "new", 1, 2*time.Minute, 5*time.Minute, ep(5))
	if got := scalar(t, st, fmt.Sprintf(`SELECT toString(count()) FROM %s.fence_candidates`, st.db)); got != "0" {
		t.Fatalf("test setup: %s candidate rows without the feed", got)
	}
	if got := ratedRows(t, st); got != "new:0.6:6 old:0.6:6" {
		t.Fatalf("test setup: the fence is already on without candidates: %s", got)
	}
	for i := 0; i < 2; i++ { // the second run proves it idempotent
		if err := st.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		if got := ratedRows(t, st); got != "new:0.6:6 old:0.4:4" {
			t.Errorf("after migrate %d the restored window is not fenced: %s", i+1, got)
		}
	}
	if got := scalar(t, st, fmt.Sprintf(`SELECT toString(count()) FROM (SELECT 1 FROM %s.fence_candidates GROUP BY source, piece_lease, window_start HAVING min(lo) < max(hi))`, st.db)); got != "1" {
		t.Errorf("candidate keys with two orders: %s, want 1", got)
	}
}

// Two Leases in ONE window, each with two tenures (the real double handover): each Lease's pieces are fenced among themselves and never by the
// other Lease's. Fails when the Lease is dropped from the grouping of the fence (a single-order-per-Lease test cannot: the candidate filter alone
// excludes those windows).
func TestFenceTwoLeasesWithTwoOrdersEachInOneWindow(t *testing.T) {
	st, _, _ := fenceStore(t, "fence16")
	pieceIn(t, st, "ns/child-reader", 1780000000, "c1", "cr-old", 1, 0, 3*time.Minute, ep(4))
	pieceIn(t, st, "ns/child-reader", 1780000000, "c1", "cr-new", 1, 2*time.Minute, 5*time.Minute, ep(5))
	pieceIn(t, st, "ns/host-meter", 1780000000, "c1", "hm-old", 2, 0, 4*time.Minute, ep(1))
	pieceIn(t, st, "ns/host-meter", 1780000000, "c1", "hm-new", 2, 3*time.Minute, 5*time.Minute, ep(2))
	// child-reader: old keeps [0, 2m) = 1 x 2/5 = 0.4, new whole 0.6. host-meter: old keeps [0, 3m) = 2 x 3/5 = 1.2, new whole 2 x 2/5 = 0.8.
	if got := ratedRows(t, st); got != "cr-new:0.6:6 cr-old:0.4:4 hm-new:0.8:8 hm-old:1.2:12" {
		t.Errorf("rated: %s", got)
	}
}

// A piece whose bounds are equal after the millisecond rounding of the stored columns has no length: it is never trimmed (and never divides by
// zero), whatever is posted beside it. Fails without the guard on the span's length.
func TestFenceNeverTrimsAZeroLengthSpan(t *testing.T) {
	st, _, _ := fenceStore(t, "fence17")
	ps, pe := w0.Add(time.Second), w0.Add(time.Second+400*time.Microsecond) // the same millisecond
	z := UsageRecord{RecordID: "zero", Org: "o", Tenant: "acme", Blueprint: "web-app", ResourceID: "c1", Metric: "compute.cpu", Unit: "core", CompositionID: "c1",
		Quantity: 0.01, WindowStart: w0, WindowEnd: w0.Add(5 * time.Minute), Source: "host-meter", PieceEpoch: ep(4), PieceLease: "ns/meter", PieceLeaseAt: 1780000000, PieceStart: &ps, PieceEnd: &pe}
	if err := z.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertUsage(context.Background(), []UsageRecord{z}); err != nil {
		t.Fatal(err)
	}
	piece(t, st, "wide", 1, 0, 5*time.Minute, ep(5)) // a higher tenure covering it
	if got := ratedRows(t, st); got != "wide:1:10 zero:0.01:0.1" {
		t.Errorf("rated: %s: the empty span must keep its stored quantity", got)
	}
}

// The insert-time view and the backfill select the same rows by the same keys with the same min/max order: the backfill IS the view's SELECT
// (one definition), and the view as ClickHouse stored it carries each part of it. A change to either that the other does not follow fails here.
func TestFenceCandidatesBackfillAndFeedShareOneDefinition(t *testing.T) {
	st, _, _ := fenceStore(t, "fence18")
	stmt, err := backfillFenceCandidatesStatement(st.db)
	if err != nil {
		t.Fatal(err)
	}
	view, ok, err := st.createQuery(context.Background(), "mv_usage_fence_candidates")
	if err != nil || !ok {
		t.Fatalf("the feed view: %v %v", ok, err)
	}
	// ClickHouse stores its own formatting (parenthesised operands): compare without parentheses and blanks.
	norm := strings.NewReplacer("(", "", ")", "", " ", "", "\n", "", "\t", "").Replace
	stmt, view = norm(stmt), norm(view)
	for _, part := range []string{
		"piece_epoch IS NOT NULL", "piece_lease != ''", "GROUP BY source, piece_lease, window_start",
		"min(toUInt64(piece_lease_at) * 4294967296 + assumeNotNull(piece_epoch))", "max(toUInt64(piece_lease_at) * 4294967296 + assumeNotNull(piece_epoch))",
	} {
		part = norm(part)
		if !strings.Contains(stmt, part) {
			t.Errorf("the backfill lacks %q:\n%s", part, stmt)
		}
		if !strings.Contains(view, part) {
			t.Errorf("the feed view lacks %q:\n%s", part, view)
		}
	}
	if !strings.HasPrefix(stmt, norm("INSERT INTO "+st.db+".fence_candidates (source, piece_lease, window_start, lo, hi)")) {
		t.Errorf("the backfill's column list: %s", stmt)
	}
}
