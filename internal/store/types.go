package store

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"time"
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
	}
	if u.Source == "" {
		u.Source = DefaultSource
	}
	if u.RecordID == "" {
		u.RecordID = deterministicID(u.Source, u.Org, u.Tenant, u.Blueprint, u.ResourceID, u.Metric, u.WindowStart.UTC().Format(time.RFC3339Nano))
	}
	return nil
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
	PriceListID string     `json:"priceListId"`
	Blueprint   string     `json:"blueprint"`
	Metric      string     `json:"metric"`
	Unit        string     `json:"unit"`
	UnitPrice   float64    `json:"unitPrice"`
	Currency    string     `json:"currency,omitempty"`
	ValidFrom   time.Time  `json:"validFrom"`
	ValidTo     *time.Time `json:"validTo,omitempty"`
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
	Quantity  float64   `json:"quantity"`
	Cost      float64   `json:"cost"`
}
