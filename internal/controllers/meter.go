package controllers

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/krateo-platformops/showback/internal/crd"
)

// reconcileMeter validates a MeterDefinition and records the verdict as its Ready condition. showback only installs and validates
// the resource: the collector consumes it and owns status.childrenWatched and status.objectsObserved, which this controller never
// writes (it patches the conditions only).
func (m *Manager) reconcileMeter(ctx context.Context, key string) error {
	obj, err := m.dyn.Resource(crd.MeterDefinitions).Get(ctx, key, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var spec crd.MeterDefinition
	verr := crd.Decode(obj, &spec)
	if verr == nil {
		verr = spec.Validate()
	}
	ok, reason, msg := true, "Valid", "the definition is valid"
	if verr != nil {
		ok, reason, msg = false, "Invalid", verr.Error()
		m.log.Warn("meter definition is invalid", "name", key, "err", verr)
	}
	cond := readyCondition(existingConditions(obj), ok, reason, msg, obj.GetGeneration(), m.now())
	if err := m.writeStatus(ctx, crd.MeterDefinitions, obj, map[string]any{"conditions": []any{cond}}); err != nil {
		return fmt.Errorf("status of %s: %w", key, err)
	}
	return nil
}
