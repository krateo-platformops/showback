package crd

import (
	"fmt"
	"math/big"
	"regexp"
	"sort"
	"time"

	"k8s.io/apimachinery/pkg/runtime/schema"
)

// Budgets is the GroupVersionResource of a Budget.
var Budgets = schema.GroupVersionResource{Group: Group, Version: Version, Resource: "budgets"}

// The kinds of scope a budget can have.
const (
	ScopeOrg       = "org"
	ScopeTenant    = "tenant"
	ScopeBlueprint = "blueprint"
	ScopeTag       = "tag"
)

// Budget limits, the same as the schema's.
const (
	MaxThresholds   = 5
	MaxThresholdPct = 1000
	periodMonth     = "month"
)

var budgetName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,252}$`)

// BudgetScope says what a budget counts: a whole organization, one tenant, one blueprint, or one tag (key and value).
type BudgetScope struct {
	Kind     string `json:"kind"`
	Name     string `json:"name,omitempty"`
	TagKey   string `json:"tagKey,omitempty"`
	TagValue string `json:"tagValue,omitempty"`
}

// Budget is the spec of a Budget: an advisory limit on the cost showback rates in a period, with percent thresholds that are noticed
// once each per period. A budget blocks nothing.
type Budget struct {
	Scope       BudgetScope `json:"scope"`
	Period      string      `json:"period,omitempty"`
	Limit       string      `json:"limit"`
	Currency    string      `json:"currency"`
	Thresholds  []int64     `json:"thresholds"`
	Description string      `json:"description,omitempty"`
}

// ParsedBudget is a validated Budget. Messages of an error never carry a value the author typed.
type ParsedBudget struct {
	Scope      BudgetScope
	Limit      *big.Rat
	Currency   string
	Thresholds []int64
}

// Parse validates the spec beyond what the schema's rules already refuse (the controller trusts nothing it reads).
func (b *Budget) Parse() (ParsedBudget, error) {
	var out ParsedBudget
	switch b.Scope.Kind {
	case ScopeOrg, ScopeTenant, ScopeBlueprint:
		if b.Scope.Name == "" || b.Scope.TagKey != "" || b.Scope.TagValue != "" {
			return out, fmt.Errorf("scope: an org, tenant or blueprint scope needs a name and no tag")
		}
		if !budgetName.MatchString(b.Scope.Name) {
			return out, fmt.Errorf("scope.name is not a valid name")
		}
	case ScopeTag:
		if b.Scope.TagKey == "" || b.Scope.TagValue == "" || b.Scope.Name != "" {
			return out, fmt.Errorf("scope: a tag scope needs a tag key and a tag value and no name")
		}
		if len(b.Scope.TagKey) > 63 || len(b.Scope.TagValue) > 256 {
			return out, fmt.Errorf("scope: the tag key or value is too long")
		}
	default:
		return out, fmt.Errorf("scope.kind must be org, tenant, blueprint or tag")
	}
	if b.Period != "" && b.Period != periodMonth {
		return out, fmt.Errorf("period must be month")
	}
	if !decimal.MatchString(b.Limit) {
		return out, fmt.Errorf("limit must be a decimal number")
	}
	limit, ok := new(big.Rat).SetString(b.Limit)
	if !ok || limit.Sign() <= 0 {
		return out, fmt.Errorf("limit must be greater than zero")
	}
	if !currency.MatchString(b.Currency) {
		return out, fmt.Errorf("currency must be a three-letter code")
	}
	n := len(b.Thresholds)
	if n < 1 || n > MaxThresholds {
		return out, fmt.Errorf("thresholds: between 1 and %d percentages", MaxThresholds)
	}
	for i, t := range b.Thresholds {
		if t < 1 || t > MaxThresholdPct {
			return out, fmt.Errorf("thresholds: each percentage is between 1 and %d", MaxThresholdPct)
		}
		if i > 0 && t <= b.Thresholds[i-1] {
			return out, fmt.Errorf("thresholds: ascending and without repeats")
		}
	}
	th := append([]int64(nil), b.Thresholds...)
	sort.Slice(th, func(i, j int) bool { return th[i] < th[j] })
	return ParsedBudget{Scope: b.Scope, Limit: limit, Currency: b.Currency, Thresholds: th}, nil
}

// BudgetPeriod is a half-open UTC span.
type BudgetPeriod struct{ Start, End time.Time }

// MonthOf is the calendar month (UTC) that holds t.
func MonthOf(t time.Time) BudgetPeriod {
	t = t.UTC()
	s := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
	return BudgetPeriod{Start: s, End: s.AddDate(0, 1, 0)}
}

// Key names the period in a status ("2026-12").
func (p BudgetPeriod) Key() string { return p.Start.Format("2006-01") }
