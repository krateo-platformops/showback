package controllers

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/krateo-platformops/showback/internal/crd"
	"github.com/krateo-platformops/showback/internal/store"
)

const priceListsKey = "sync"

type periodKey struct {
	blueprint, metric, class string
	from                     int64
}

func keyOfEntry(e store.PriceEntry) periodKey {
	return periodKey{e.Blueprint, e.Metric, e.Class, e.ValidFrom.UTC().Unix()}
}

type loadedList struct {
	obj    *unstructured.Unstructured
	parsed crd.Parsed
	err    error
}

// syncPriceLists makes the price table agree with every PriceList resource. It is one reconcile over all of them, because a list's
// periods end where a later list takes over, so no list can be loaded on its own.
//
//   - a list that is invalid is reported on its own status and loads nothing; the periods it loaded before stay (an edit that breaks a
//     list must not unprice the platform);
//   - for every (blueprint, metric, class), the periods of the valid lists are ordered by validFrom and each ends where the next
//     begins; the last is open-ended. Two lists with the same validFrom and key are a conflict: the first by name loads, the other is invalid;
//   - periods this controller loaded (price_list_id prefix pricelist/) whose list is gone, or whose row was removed from its list,
//     are closed now (history is kept). A period that has not started yet cannot be recalled: it is logged and left.
func (m *Manager) syncPriceLists(ctx context.Context, _ string) error {
	list, err := m.dyn.Resource(crd.PriceLists).List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	now := m.now()
	var lists []*loadedList
	for i := range list.Items {
		obj := &list.Items[i]
		l := &loadedList{obj: obj}
		var spec crd.PriceList
		if l.err = crd.Decode(obj, &spec); l.err == nil {
			l.parsed, l.err = spec.Parse(obj.GetName())
		}
		lists = append(lists, l)
	}
	sort.Slice(lists, func(i, j int) bool {
		a, b := lists[i], lists[j]
		if !a.parsed.ValidFrom.Equal(b.parsed.ValidFrom) {
			return a.parsed.ValidFrom.Before(b.parsed.ValidFrom)
		}
		return a.obj.GetName() < b.obj.GetName()
	})

	// Desired periods: per key, ascending validFrom, each closed by the next.
	type slot struct {
		l *loadedList
		e store.PriceEntry
	}
	byKey := map[[3]string][]slot{}
	owner := map[periodKey]*loadedList{}
	for _, l := range lists {
		if l.err != nil {
			continue
		}
		for _, e := range l.parsed.Entries {
			k := [3]string{e.Blueprint, e.Metric, e.Class}
			if prev, ok := owner[keyOfEntry(e)]; ok && prev != l {
				l.err = fmt.Errorf("(%s, %s, %q) at %s is already priced by PriceList %s with the same validFrom",
					e.Blueprint, e.Metric, e.Class, e.ValidFrom.Format(time.RFC3339), prev.obj.GetName())
				break
			}
			owner[keyOfEntry(e)] = l
			byKey[k] = append(byKey[k], slot{l, e})
		}
	}
	// A list made invalid by a conflict loads nothing: drop its slots.
	desired := map[periodKey]store.PriceEntry{}
	for _, slots := range byKey {
		var live []slot
		for _, s := range slots {
			if s.l.err == nil {
				live = append(live, s)
			}
		}
		for i, s := range live {
			e := s.e
			if i+1 < len(live) {
				to := live[i+1].e.ValidFrom
				e.ValidTo = &to
			}
			desired[keyOfEntry(e)] = e
		}
	}

	existing, err := m.be.ListPrices(ctx)
	if err != nil {
		return err
	}
	have := map[periodKey]store.PriceEntry{}
	for _, e := range existing {
		have[keyOfEntry(e)] = e
	}

	// Upsert what is new or differs, oldest first (the store closes what a new period overlaps).
	var upsert []store.PriceEntry
	for k, d := range desired {
		h, ok := have[k]
		if ok && h.PriceListID == d.PriceListID && h.Unit == d.Unit && h.UnitPrice == d.UnitPrice && h.Currency == d.Currency && sameEnd(h.ValidTo, d.ValidTo) {
			continue
		}
		upsert = append(upsert, d)
	}
	sort.Slice(upsert, func(i, j int) bool {
		if !upsert[i].ValidFrom.Equal(upsert[j].ValidFrom) {
			return upsert[i].ValidFrom.Before(upsert[j].ValidFrom)
		}
		return upsert[i].PriceListID < upsert[j].PriceListID
	})
	if len(upsert) > 0 {
		if err := m.be.UpsertPrices(ctx, upsert); err != nil {
			return fmt.Errorf("loading prices: %w", err)
		}
		m.log.Info("price table updated from PriceLists", "periods", len(upsert))
	}

	// Close what a resource loaded and no longer wants: the list is gone, or the row was removed from it.
	live := map[string]bool{}
	for _, l := range lists {
		live[crd.PriceListPrefix+l.obj.GetName()] = true
	}
	var close_ []store.PriceEntry
	for k, h := range have {
		if !strings.HasPrefix(h.PriceListID, crd.PriceListPrefix) || (h.ValidTo != nil && !h.ValidTo.After(now)) {
			continue
		}
		if _, wanted := desired[k]; wanted {
			continue
		}
		if l := listByID(lists, h.PriceListID); live[h.PriceListID] && l != nil && l.err != nil {
			continue // an invalid list keeps what it loaded
		}
		if !h.ValidFrom.Before(now) {
			m.log.Warn("a price period that has not started was removed from its PriceList and stays: edit its price instead", "id", h.PriceListID, "blueprint", h.Blueprint, "metric", h.Metric)
			continue
		}
		close_ = append(close_, h)
	}
	if len(close_) > 0 {
		if err := m.be.ClosePeriods(ctx, close_, now); err != nil {
			return fmt.Errorf("closing prices: %w", err)
		}
		m.log.Info("price periods closed: their PriceList or row is gone", "periods", len(close_))
	}

	// Status of every list.
	var firstErr error
	for _, l := range lists {
		fields := map[string]any{}
		if l.err != nil {
			fields["loaded"] = false
			fields["conditions"] = []any{readyCondition(existingConditions(l.obj), false, "Invalid", l.err.Error(), l.obj.GetGeneration(), now)}
			m.log.Warn("price list is invalid", "name", l.obj.GetName(), "err", l.err)
		} else {
			fields["loaded"] = true
			fields["rows"] = int64(len(l.parsed.Entries))
			fields["conditions"] = []any{readyCondition(existingConditions(l.obj), true, "Loaded", fmt.Sprintf("%d price rows are in the price table", len(l.parsed.Entries)), l.obj.GetGeneration(), now)}
		}
		if err := m.writeStatus(ctx, crd.PriceLists, l.obj, fields); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("status of %s: %w", l.obj.GetName(), err)
		}
	}
	return firstErr
}

func listByID(lists []*loadedList, id string) *loadedList {
	for _, l := range lists {
		if crd.PriceListPrefix+l.obj.GetName() == id {
			return l
		}
	}
	return nil
}

func sameEnd(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(*b)
}
