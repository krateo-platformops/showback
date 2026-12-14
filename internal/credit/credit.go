// Package credit reads the per-tenant AI credit state the platform's credit enforcer publishes in one ConfigMap, and turns one tenant's
// entry into the answer of GET /v1/credit.
//
// The ConfigMap is the single source: nothing here has an allowance, a plan or a price of its own. Its data has one key per tenant namespace
// and, as the value, a JSON object (a string). The value is untrusted: every field the answer carries is type-checked, unknown fields are
// ignored (fields are only ever added), and an entry that does not validate is an error, never a partial answer.
package credit

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"time"
)

// States of an answer. Unmetered is this package's own: no credit applies to the tenant.
const (
	StateActive    = "active"
	StateSuspended = "suspended"
	StateUnmetered = "unmetered"
)

// ErrMalformed is returned when the entry of the tenant is not what the contract promises. Its message never carries the data.
var ErrMalformed = errors.New("credit state entry is malformed")

// Answer is the body of GET /v1/credit. An unmetered tenant has only State.
type Answer struct {
	Plan         string   `json:"plan,omitempty"`
	State        string   `json:"state"`
	Reason       string   `json:"reason,omitempty"`
	AllowanceUsd *float64 `json:"allowanceUsd,omitempty"`
	SpentUsd     *float64 `json:"spentUsd,omitempty"`
	WindowStart  *string  `json:"windowStart,omitempty"`
	WindowEnd    *string  `json:"windowEnd,omitempty"` // null for a window with no end
	CheckedAt    *string  `json:"checkedAt,omitempty"`

	hasWindowEnd bool
}

// MarshalJSON writes windowEnd as null (not absent) when the entry says the window has no end.
func (a Answer) MarshalJSON() ([]byte, error) {
	type plain Answer
	b, err := json.Marshal(plain(a))
	if err != nil || !a.hasWindowEnd || a.WindowEnd != nil {
		return b, err
	}
	b = bytes.TrimSuffix(b, []byte("}"))
	return append(b, []byte(`,"windowEnd":null}`)...), nil
}

// Unmetered is the answer when no credit applies: an absent entry, or an absent ConfigMap.
func Unmetered() Answer { return Answer{State: StateUnmetered} }

var reasonRE = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

func decodeObject(v string) (map[string]json.RawMessage, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(v), &m); err != nil || m == nil {
		return nil, ErrMalformed
	}
	return m, nil
}

func str(m map[string]json.RawMessage, k string) (string, bool) {
	raw, ok := m[k]
	if !ok {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	return s, true
}

func num(m map[string]json.RawMessage, k string) (*float64, error) {
	raw, ok := m[k]
	if !ok {
		return nil, ErrMalformed
	}
	var f float64
	if err := json.Unmarshal(raw, &f); err != nil || f < 0 {
		return nil, ErrMalformed
	}
	return &f, nil
}

// ts reads an RFC 3339 timestamp. null is "no value" (ok false, no error); a missing key too.
func ts(m map[string]json.RawMessage, k string) (val *string, present bool, err error) {
	raw, ok := m[k]
	if !ok {
		return nil, false, nil
	}
	if string(bytes.TrimSpace(raw)) == "null" {
		return nil, true, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, true, ErrMalformed
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return nil, true, ErrMalformed
	}
	out := t.UTC().Format(time.RFC3339)
	return &out, true, nil
}

// parse validates one entry. A state that is not "active" is suspended (the contract's consumer rule: an unknown, empty or missing state
// is never read as active).
func parse(v string) (Answer, error) {
	m, err := decodeObject(v)
	if err != nil {
		return Answer{}, err
	}
	a := Answer{State: StateSuspended}
	if s, _ := str(m, "state"); s == StateActive {
		a.State = StateActive
	}
	if p, ok := str(m, "plan"); ok {
		a.Plan = p
	} else if _, has := m["plan"]; has {
		return Answer{}, ErrMalformed
	}
	if a.AllowanceUsd, err = num(m, "allowanceUsd"); err != nil {
		return Answer{}, err
	}
	if a.SpentUsd, err = num(m, "spentUsd"); err != nil {
		return Answer{}, err
	}
	if a.WindowStart, _, err = ts(m, "windowStart"); err != nil {
		return Answer{}, err
	}
	if a.WindowEnd, a.hasWindowEnd, err = ts(m, "windowEnd"); err != nil {
		return Answer{}, err
	}
	if a.CheckedAt, _, err = ts(m, "checkedAt"); err != nil {
		return Answer{}, err
	}
	if r, ok := str(m, "reason"); ok && a.State == StateSuspended && reasonRE.MatchString(r) {
		a.Reason = r
	}
	return a, nil
}

// Lookup returns the answer for a tenant. data is the ConfigMap's data, found says whether the ConfigMap exists.
//
// tenant is matched the way the rest of the service takes it: the value of the tenant label of the namespace (the entry's owner), or the
// namespace name itself (the entry's key). A key equal to tenant wins. Otherwise the entries whose owner is tenant are the candidates (one owner
// can have several namespaces, each with its own entry): a suspended one first, then the first by key. Only the entry that is answered is parsed
// strictly; another tenant's entry that does not parse is skipped, never reported.
func Lookup(data map[string]string, found bool, tenant string) (Answer, error) {
	if !found || tenant == "" {
		return Unmetered(), nil
	}
	if v, ok := data[tenant]; ok {
		return parse(v)
	}
	keys := make([]string, 0, len(data))
	for k := range data {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var best *Answer
	malformed := false
	for _, k := range keys {
		m, err := decodeObject(data[k])
		if err != nil {
			continue
		}
		if o, ok := str(m, "owner"); !ok || o != tenant {
			continue
		}
		a, err := parse(data[k])
		if err != nil {
			malformed = true
			continue
		}
		if best == nil || (a.State != StateActive && best.State == StateActive) {
			a := a
			best = &a
		}
	}
	switch {
	case best != nil:
		return *best, nil
	case malformed:
		return Answer{}, fmt.Errorf("%w", ErrMalformed)
	}
	return Unmetered(), nil
}
