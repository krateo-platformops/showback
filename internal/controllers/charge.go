package controllers

import (
	"context"
	"fmt"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/krateo-platformops/showback/internal/crd"
)

// insertChunk bounds the rows of one insert (a Recurring charge back-dated by years is thousands of hours).
const insertChunk = 5000

// billed remembers, per charge and generation, the end of the newest window already inserted, so a resync does not insert the same
// rows again. It is a cache only: after a restart the rows of the last day are sent again, and the ids make that harmless.
type billedAt struct {
	uid        string
	generation int64
	end        time.Time
}

// reconcileCharge bills a Charge: it turns the hourly windows that are closed into usage rows (source charge) and records how far it
// got in status.billedThrough. A Recurring charge is billed hour by hour as hours close, back-dated from validFrom; a OneOff charge
// once. Rows already inserted are never withdrawn: editing a charge re-bills its windows under the same ids (the newest wins),
// and a shortened or deleted charge keeps what it has billed (history is not rewritten).
func (m *Manager) reconcileCharge(ctx context.Context, key string) error {
	ns, name, _ := strings.Cut(key, "/")
	obj, err := m.dyn.Resource(crd.Charges).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		m.forget(key)
		return nil
	}
	if err != nil {
		return err
	}
	now := m.now()
	fail := func(reason string, cause error) error {
		m.log.Warn("charge is not billed", "charge", key, "reason", reason, "err", cause)
		cond := readyCondition(existingConditions(obj), false, reason, cause.Error(), obj.GetGeneration(), now)
		return m.writeStatus(ctx, crd.Charges, obj, map[string]any{"conditions": []any{cond}})
	}

	var spec crd.Charge
	if err := crd.Decode(obj, &spec); err != nil {
		return fail("Invalid", err)
	}
	parsed, err := spec.Parse()
	if err != nil {
		return fail("Invalid", err)
	}
	tenant, err := m.tenantOf(ctx, ns)
	if err != nil {
		return fail("NoTenant", err)
	}
	target := crd.ChargeTarget{Org: m.cfg.Org, Tenant: tenant, Namespace: ns, Name: name}
	if spec.Composition != "" {
		c, found, err := m.be.CompositionByName(ctx, tenant, spec.Composition)
		if err != nil {
			return err
		}
		if !found {
			return fail("CompositionNotFound", fmt.Errorf("the tenant has no composition named %q in the ledger (yet)", spec.Composition))
		}
		target.CompositionID, target.Blueprint, target.BlueprintVersion = c.ID, c.Blueprint, c.BlueprintVersion
	}

	// Where to start: the whole charge when its spec changed since the last billing (or there is none), else the day last billed.
	var notBefore time.Time
	prevThrough, _, _ := unstructured.NestedString(obj.Object, "status", "billedThrough")
	billedBefore := false
	if prevThrough != "" && readyAt(obj) == obj.GetGeneration() && readyTrue(obj) {
		if d, err := time.Parse("2006-01-02", prevThrough); err == nil {
			notBefore, billedBefore = d.UTC(), true
		}
	}
	if c := m.cached(key); c != nil && c.uid == string(obj.GetUID()) && c.generation == obj.GetGeneration() && c.end.After(notBefore) {
		notBefore = c.end
	}
	if parsed.Type == crd.OneOff && billedBefore {
		notBefore = parsed.ValidFrom.Add(time.Hour) // billed once: nothing more
	}
	ws := parsed.Windows(now, notBefore)
	recs, err := target.Records(parsed, ws)
	if err != nil {
		return fail("Invalid", err)
	}
	for i := 0; i < len(recs); i += insertChunk {
		j := min(i+insertChunk, len(recs))
		if err := m.be.InsertUsage(ctx, recs[i:j]); err != nil {
			return fmt.Errorf("billing %s: %w", key, err)
		}
	}
	if n := len(ws); n > 0 {
		m.remember(key, billedAt{uid: string(obj.GetUID()), generation: obj.GetGeneration(), end: ws[n-1].End})
	}

	fields := map[string]any{}
	through := prevThrough
	if n := len(ws); n > 0 {
		through = ws[n-1].Start.Format("2006-01-02")
	}
	if through != "" {
		fields["billedThrough"] = through
	}
	msg := fmt.Sprintf("billed through %s", through)
	if through == "" {
		msg = "nothing to bill yet: no hour of the charge has closed"
	}
	fields["conditions"] = []any{readyCondition(existingConditions(obj), true, "Billed", msg, obj.GetGeneration(), now)}
	if err := m.writeStatus(ctx, crd.Charges, obj, fields); err != nil {
		return fmt.Errorf("status of %s: %w", key, err)
	}
	if len(recs) > 0 {
		m.log.Info("charge billed", "charge", key, "windows", len(recs), "through", through)
	}
	return nil
}

func (m *Manager) tenantOf(ctx context.Context, ns string) (string, error) {
	n, err := m.dyn.Resource(crd.Namespaces).Get(ctx, ns, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("namespace %s: %w", ns, err)
	}
	t := n.GetLabels()[crd.TenantLabel]
	if t == "" {
		return "", fmt.Errorf("namespace %s has no %s label: a charge is billed to a tenant namespace", ns, crd.TenantLabel)
	}
	return t, nil
}

func readyTrue(obj *unstructured.Unstructured) bool {
	for _, c := range existingConditions(obj) {
		if cm, ok := c.(map[string]any); ok && cm["type"] == conditionReady {
			return cm["status"] == "True"
		}
	}
	return false
}

func readyAt(obj *unstructured.Unstructured) int64 {
	for _, c := range existingConditions(obj) {
		if cm, ok := c.(map[string]any); ok && cm["type"] == conditionReady {
			switch g := cm["observedGeneration"].(type) {
			case int64:
				return g
			case float64:
				return int64(g)
			}
		}
	}
	return -1
}
