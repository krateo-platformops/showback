// Package controllers reconciles the showback.krateo.io resources into ClickHouse: PriceLists into the price table, Charges into usage
// rows, and MeterDefinitions into a validity condition (the collector consumes them). Each controller is an informer on the resource
// and a rate-limited work queue; reconciling is idempotent, so a restart, a resync or a second replica does no harm.
package controllers

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"reflect"
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"

	"github.com/krateo-platformops/showback/internal/crd"
	"github.com/krateo-platformops/showback/internal/store"
)

// Backend is the part of the store the controllers use.
type Backend interface {
	ListPrices(ctx context.Context) ([]store.PriceEntry, error)
	UpsertPrices(ctx context.Context, entries []store.PriceEntry) error
	ClosePeriods(ctx context.Context, periods []store.PriceEntry, at time.Time) error
	InsertUsage(ctx context.Context, records []store.UsageRecord) error
	CompositionByName(ctx context.Context, tenant, name string) (store.Composition, bool, error)
}

// Config configures the manager.
type Config struct {
	// Org is the organization stamped on charge rows.
	Org string
	// Resync is how often every object is reconciled again (default 10m). Charges are billed hour by hour, so this is also how late
	// a closed hour reaches the usage table.
	Resync time.Duration
	Log    *slog.Logger
	// Now is the clock (tests).
	Now func() time.Time
}

// Manager runs the controllers.
type Manager struct {
	dyn dynamic.Interface
	be  Backend
	cfg Config
	log *slog.Logger
	now func() time.Time

	mu     sync.Mutex
	billed map[string]billedAt
}

func (m *Manager) cached(key string) *billedAt {
	m.mu.Lock()
	defer m.mu.Unlock()
	if b, ok := m.billed[key]; ok {
		return &b
	}
	return nil
}

func (m *Manager) remember(key string, b billedAt) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.billed[key] = b
}

func (m *Manager) forget(key string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.billed, key)
}

// New builds a Manager.
func New(dyn dynamic.Interface, be Backend, cfg Config) *Manager {
	if cfg.Org == "" {
		cfg.Org = store.DefaultOrg
	}
	if cfg.Resync <= 0 {
		cfg.Resync = 10 * time.Minute
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	now := cfg.Now
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	return &Manager{dyn: dyn, be: be, cfg: cfg, log: cfg.Log, now: now, billed: map[string]billedAt{}}
}

// Run starts the three controllers and blocks until ctx is done.
func (m *Manager) Run(ctx context.Context) error {
	factory := dynamicinformer.NewDynamicSharedInformerFactory(m.dyn, m.cfg.Resync)
	var wg sync.WaitGroup
	var synced []cache.InformerSynced

	start := func(gvr schema.GroupVersionResource, reconcile func(ctx context.Context, key string) error, keyOf func(obj any) (string, bool)) {
		inf := factory.ForResource(gvr).Informer()
		q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]())
		enqueue := func(obj any) {
			if k, ok := keyOf(obj); ok {
				q.Add(k)
			}
		}
		_, _ = inf.AddEventHandler(cache.ResourceEventHandlerFuncs{
			AddFunc: enqueue,
			UpdateFunc: func(oldObj, newObj any) {
				o, n := asObject(oldObj), asObject(newObj)
				// A status write changes the resourceVersion but not the generation: not a reason to reconcile. A resync
				// delivers the same resourceVersion: it is.
				if o != nil && n != nil && o.GetResourceVersion() != n.GetResourceVersion() && o.GetGeneration() == n.GetGeneration() {
					return
				}
				enqueue(newObj)
			},
			DeleteFunc: func(obj any) {
				if d, ok := obj.(cache.DeletedFinalStateUnknown); ok {
					obj = d.Obj
				}
				enqueue(obj)
			},
		})
		synced = append(synced, inf.HasSynced)
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-ctx.Done()
			q.ShutDown()
		}()
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				k, shutdown := q.Get()
				if shutdown {
					return
				}
				err := reconcile(ctx, k)
				if err != nil {
					m.log.Warn("reconcile failed", slog.String("resource", gvr.Resource), slog.String("key", k), slog.Any("err", err))
					q.AddRateLimited(k)
				} else {
					q.Forget(k)
				}
				q.Done(k)
			}
		}()
	}

	start(crd.PriceLists, m.syncPriceLists, func(any) (string, bool) { return priceListsKey, true })
	start(crd.MeterDefinitions, m.reconcileMeter, func(o any) (string, bool) { return keyOf(o) })
	start(crd.Charges, m.reconcileCharge, func(o any) (string, bool) { return keyOf(o) })

	factory.Start(ctx.Done())
	if !cache.WaitForCacheSync(ctx.Done(), synced...) {
		wg.Wait()
		return fmt.Errorf("the caches did not sync")
	}
	m.log.Info("showback controllers running", slog.Duration("resync", m.cfg.Resync))
	<-ctx.Done()
	wg.Wait()
	return nil
}

func asObject(o any) metav1.Object {
	if m, ok := o.(metav1.Object); ok {
		return m
	}
	return nil
}

func keyOf(o any) (string, bool) {
	k, err := cache.DeletionHandlingMetaNamespaceKeyFunc(o)
	return k, err == nil
}

// ---- status helpers ----

const conditionReady = "Ready"

// readyCondition builds the Ready condition, keeping lastTransitionTime while the status does not change.
func readyCondition(existing []any, ok bool, reason, message string, generation int64, now time.Time) map[string]any {
	status := "False"
	if ok {
		status = "True"
	}
	last := now.UTC().Format(time.RFC3339)
	for _, c := range existing {
		cm, _ := c.(map[string]any)
		if cm["type"] == conditionReady && cm["status"] == status {
			if t, ok := cm["lastTransitionTime"].(string); ok && t != "" {
				last = t
			}
		}
	}
	return map[string]any{
		"type": conditionReady, "status": status, "reason": reason, "message": message,
		"observedGeneration": generation, "lastTransitionTime": last,
	}
}

// writeStatus merge-patches the given status fields into the object's status subresource, only when they differ from what it holds.
// Fields it does not name (for example the counts the collector writes on a MeterDefinition) are left alone.
func (m *Manager) writeStatus(ctx context.Context, gvr schema.GroupVersionResource, obj *unstructured.Unstructured, fields map[string]any) error {
	cur, _, _ := unstructured.NestedMap(obj.Object, "status")
	changed := false
	for k, v := range fields {
		if !reflect.DeepEqual(normalize(cur[k]), normalize(v)) {
			changed = true
		}
	}
	if !changed {
		return nil
	}
	patch, err := json.Marshal(map[string]any{"status": fields})
	if err != nil {
		return err
	}
	var rc dynamic.ResourceInterface = m.dyn.Resource(gvr)
	if ns := obj.GetNamespace(); ns != "" {
		rc = m.dyn.Resource(gvr).Namespace(ns)
	}
	_, err = rc.Patch(ctx, obj.GetName(), types.MergePatchType, patch, metav1.PatchOptions{}, "status")
	return err
}

// normalize round-trips a value through JSON so that an int64 read from the API and an int built here compare equal.
func normalize(v any) any {
	b, err := json.Marshal(v)
	if err != nil {
		return v
	}
	var out any
	_ = json.Unmarshal(b, &out)
	return out
}

func existingConditions(obj *unstructured.Unstructured) []any {
	c, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	return c
}
