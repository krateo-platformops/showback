package store

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"github.com/krateo-platformops/showback/internal/units"
)

// UsageRecord is the normalized, contract-emitted usage shape ingested by the
// engine. Adapters emit it; the rating pipeline never sees vendor-specific data.
type UsageRecord struct {
	RecordID    string            `json:"recordId,omitempty"`
	Org         string            `json:"org"`
	Tenant      string            `json:"tenant"`
	Blueprint   string            `json:"blueprint"`
	ResourceID  string            `json:"resourceId"`
	Metric      string            `json:"metric"`
	Quantity    float64           `json:"quantity"`
	Unit        string            `json:"unit"`
	WindowStart time.Time         `json:"windowStart"`
	WindowEnd   time.Time         `json:"windowEnd"`
	Tags        map[string]string `json:"tags,omitempty"`
	Source      string            `json:"source,omitempty"`

	// CompositionID is the composition the usage belongs to ("" = none), BlueprintVersion the version of its blueprint and Class
	// the class a price is chosen by (for example a size). All three are optional; a record without them is exactly what it was.
	CompositionID    string `json:"composition_id,omitempty"`
	BlueprintVersion string `json:"blueprint_version,omitempty"`
	Class            string `json:"class,omitempty"`

	// PieceStart and PieceEnd are the span of the window this record covers when one process sampled only part of it (a rollout hands
	// the sampling over): quantity is the integral over the span divided by the whole window, and the pieces of a window are summed
	// by every reader. Absent: the record covers the window from its start (PieceStart) or to its end (PieceEnd). A piece has its
	// own record_id, so two pieces are two rows; a re-post of a piece replaces it.
	PieceStart *time.Time `json:"piece_start,omitempty"`
	PieceEnd   *time.Time `json:"piece_end,omitempty"`

	// PieceEpoch is the lease epoch (the Lease's leaseTransitions at acquisition) of the process that sampled the record. Optional: a
	// record without it is rated as it always was. Of two overlapping pieces of one window, the one with the lower epoch is trimmed
	// by the overlap when the window is rated. It is not part of the record id.
	PieceEpoch *uint32 `json:"piece_epoch,omitempty"`
	// PieceLease and PieceLeaseAt say which Lease the epoch belongs to ("<namespace>/<name>") and when that Lease was created (Unix
	// seconds). An epoch is comparable only within one Lease (a child reader and a sandbox meter hold different ones), and a Lease deleted
	// and created again restarts its count at 0, so pieces are ordered by (piece_lease_at, piece_epoch) and only against pieces of the same
	// Lease. All three are sent together or none is.
	PieceLease   string `json:"piece_lease,omitempty"`
	PieceLeaseAt uint32 `json:"piece_lease_at,omitempty"`
}

// UnmarshalJSON reads a usage record strictly (an unknown field is an error, as for every payload of the API). The three
// composition fields are named composition_id, blueprint_version and class; the camelCase spelling the other fields of this
// record use (compositionId, blueprintVersion) is accepted too, and naming a field both ways is refused.
func (u *UsageRecord) UnmarshalJSON(b []byte) error {
	type plain UsageRecord
	aux := struct {
		*plain
		CompositionIDCamel    *string `json:"compositionId"`
		BlueprintVersionCamel *string `json:"blueprintVersion"`
	}{plain: (*plain)(u)}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&aux); err != nil {
		return err
	}
	if aux.CompositionIDCamel != nil {
		if u.CompositionID != "" {
			return fmt.Errorf("composition_id and compositionId both given")
		}
		u.CompositionID = *aux.CompositionIDCamel
	}
	if aux.BlueprintVersionCamel != nil {
		if u.BlueprintVersion != "" {
			return fmt.Errorf("blueprint_version and blueprintVersion both given")
		}
		u.BlueprintVersion = *aux.BlueprintVersionCamel
	}
	return nil
}

// DefaultSource is the source stamped on a record that names none.
const DefaultSource = "adapter"

// EffectiveSource is the source a record is stored with: its own, or DefaultSource.
func (u *UsageRecord) EffectiveSource() string {
	if u.Source == "" {
		return DefaultSource
	}
	return u.Source
}

// Validate checks required fields and defaults RecordID to a deterministic
// hash so re-delivery of the same usage window is idempotent.
func (u *UsageRecord) Validate() error {
	switch {
	case u.Org == "":
		return fmt.Errorf("org is required")
	case u.Tenant == "":
		return fmt.Errorf("tenant is required")
	case u.Blueprint == "":
		return fmt.Errorf("blueprint is required")
	case u.Metric == "":
		return fmt.Errorf("metric is required")
	case u.WindowStart.IsZero() || u.WindowEnd.IsZero():
		return fmt.Errorf("windowStart and windowEnd are required")
	case !u.WindowEnd.After(u.WindowStart):
		return fmt.Errorf("windowEnd must be after windowStart")
	case u.Quantity < 0:
		return fmt.Errorf("quantity must be >= 0")
	case u.PieceStart != nil && (u.PieceStart.Before(u.WindowStart) || !u.PieceStart.Before(u.WindowEnd)):
		return fmt.Errorf("piece_start must be inside the window")
	case u.PieceEnd != nil && (!u.PieceEnd.After(u.WindowStart) || u.PieceEnd.After(u.WindowEnd)):
		return fmt.Errorf("piece_end must be inside the window")
	case u.PieceStart != nil && u.PieceEnd != nil && !u.PieceEnd.After(*u.PieceStart):
		return fmt.Errorf("piece_end must be after piece_start")
	case u.PieceEpoch != nil && (u.PieceLease == "" || u.PieceLeaseAt == 0):
		return fmt.Errorf("piece_epoch needs piece_lease and piece_lease_at: an epoch means something only within one Lease")
	case u.PieceEpoch == nil && (u.PieceLease != "" || u.PieceLeaseAt != 0):
		return fmt.Errorf("piece_lease and piece_lease_at need piece_epoch")
	case len(u.PieceLease) > 320:
		return fmt.Errorf("piece_lease is longer than a namespace/name")
	}
	if u.Source == "" {
		u.Source = DefaultSource
	}
	if u.RecordID == "" {
		u.RecordID = u.deterministicRecordID()
	}
	// The per-tag rollups serve "cost by composition" from these tags, so they are stamped from the fields (never over a tag the
	// writer set itself). A record without the fields keeps its tags exactly.
	for k, v := range map[string]string{"composition_id": u.CompositionID, "blueprint_version": u.BlueprintVersion, "class": u.Class} {
		if v == "" {
			continue
		}
		if _, ok := u.Tags[k]; ok {
			continue
		}
		if u.Tags == nil {
			u.Tags = map[string]string{}
		}
		u.Tags[k] = v
	}
	return nil
}

// deterministicRecordID is the id of a record that names none. It is the hash of the usage window and its source; composition_id
// and class are appended (both, in that order) only when at least one of them is non-empty, so the id of every record that names
// neither is the id it has always had. blueprint_version is not part of the id.
func (u *UsageRecord) deterministicRecordID() string {
	parts := []string{u.Source, u.Org, u.Tenant, u.Blueprint, u.ResourceID, u.Metric, u.WindowStart.UTC().Format(time.RFC3339Nano)}
	later := u.PieceStart != nil && u.PieceStart.After(u.WindowStart)
	if u.CompositionID != "" || u.Class != "" || later {
		parts = append(parts, u.CompositionID, u.Class)
	}
	if later {
		// A piece that starts after its window does is its own record; the one that starts with it keeps the id it always had.
		parts = append(parts, "piece", u.PieceStart.UTC().Format(time.RFC3339Nano))
	}
	return deterministicID(parts...)
}

func deterministicID(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:32]
}

// PriceEntry is one validity period of a price list. Content (actual tariffs)
// is external input: the engine only stores and applies it.
type PriceEntry struct {
	PriceListID string `json:"priceListId"`
	Blueprint   string `json:"blueprint"`
	Metric      string `json:"metric"`
	// Class is the class this price applies to; "" is the metric's default price. Blueprint "*" prices a metric for every blueprint.
	Class     string     `json:"class,omitempty"`
	Unit      string     `json:"unit"`
	UnitPrice float64    `json:"unitPrice"`
	Currency  string     `json:"currency,omitempty"`
	ValidFrom time.Time  `json:"validFrom"`
	ValidTo   *time.Time `json:"validTo,omitempty"`
}

// Validate checks required fields on a price entry.
func (p *PriceEntry) Validate() error {
	switch {
	case p.PriceListID == "":
		return fmt.Errorf("priceListId is required")
	case p.Blueprint == "":
		return fmt.Errorf("blueprint is required")
	case p.Metric == "":
		return fmt.Errorf("metric is required")
	case p.UnitPrice < 0:
		return fmt.Errorf("unitPrice must be >= 0")
	case p.ValidFrom.IsZero():
		return fmt.Errorf("validFrom is required")
	case p.ValidTo != nil && !p.ValidTo.After(p.ValidFrom):
		return fmt.Errorf("validTo must be after validFrom")
	}
	if p.Currency == "" {
		p.Currency = "EUR"
	}
	return nil
}

// ShowbackRow is one aggregated showback line returned by queries.
type ShowbackRow struct {
	Period    time.Time `json:"period"`
	Org       string    `json:"org"`
	Tenant    string    `json:"tenant"`
	Blueprint string    `json:"blueprint"`
	Metric    string    `json:"metric"`
	Currency  string    `json:"currency"`
	TagKey    *string   `json:"tagKey,omitempty"`
	TagValue  *string   `json:"tagValue,omitempty"`
	// Untagged marks the remainder row of a single-key query: the part of the total that has no value for TagKey (TagValue is "" then; a real
	// tag value is never empty).
	Untagged bool `json:"untagged,omitempty"`
	// Tags and UntaggedKeys are set by a query over several tags: the value of each requested key ("" when the row has none) and the keys
	// that have none.
	Tags         map[string]string `json:"tags,omitempty"`
	UntaggedKeys []string          `json:"untaggedKeys,omitempty"`
	Quantity     float64           `json:"quantity"`
	Cost         float64           `json:"cost"`
	// Usage is what a person reads (internal/units): the hours of a level, the number of a counted thing.
	units.Figure
	// Units and LevelHours are what Usage is made from: the units of the summed records and the sum of quantity x window length in hours
	// (nil: a day in the range was rolled up without it).
	Units      []string `json:"-"`
	LevelHours *float64 `json:"-"`
}
