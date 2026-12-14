package credit

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

const entry = `{"plan":"p1","planSince":null,"owner":"acme","state":"active","since":"2026-01-01T00:00:00Z","windowStart":"2026-01-01T00:00:00Z","windowEnd":"2026-02-01T00:00:00Z","spentUsd":1.5,"allowanceUsd":4,"allowanceSource":"plan","checkedAt":"2026-01-10T10:00:00Z"}`

func body(t *testing.T, a Answer) map[string]any {
	t.Helper()
	b, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestEntryPresent(t *testing.T) {
	a, err := Lookup(map[string]string{"tenant-acme": entry, "tenant-other": strings.Replace(entry, "acme", "other", 1)}, true, "tenant-acme")
	if err != nil {
		t.Fatal(err)
	}
	m := body(t, a)
	if m["state"] != "active" || m["plan"] != "p1" || m["allowanceUsd"] != 4.0 || m["spentUsd"] != 1.5 ||
		m["windowStart"] != "2026-01-01T00:00:00Z" || m["windowEnd"] != "2026-02-01T00:00:00Z" || m["checkedAt"] != "2026-01-10T10:00:00Z" {
		t.Fatalf("answer: %v", m)
	}
	if _, ok := m["reason"]; ok {
		t.Fatalf("an active entry carries no reason: %v", m)
	}
	if _, ok := m["owner"]; ok {
		t.Fatalf("the owner is not part of the answer: %v", m)
	}
}

func TestMatchedByOwnerAndByKey(t *testing.T) {
	data := map[string]string{"ns-b": strings.Replace(entry, `"allowanceUsd":4`, `"allowanceUsd":9`, 1), "ns-a": entry}
	a, err := Lookup(data, true, "acme") // the owner: two namespaces, both active: the first by key
	if err != nil || *a.AllowanceUsd != 9 && *a.AllowanceUsd != 4 {
		t.Fatal(a, err)
	}
	if *a.AllowanceUsd != 4 {
		t.Fatalf("ties break by key: ns-a first, got %v", *a.AllowanceUsd)
	}
	// a suspended namespace of the owner wins over an active one
	data["ns-b"] = strings.Replace(entry, `"state":"active"`, `"state":"suspended","reason":"monthly_limit"`, 1)
	a, _ = Lookup(data, true, "acme")
	if a.State != "suspended" || a.Reason != "monthly_limit" {
		t.Fatalf("%+v", a)
	}
	// the key wins over the owner
	a, _ = Lookup(data, true, "ns-a")
	if a.State != "active" {
		t.Fatalf("%+v", a)
	}
}

func TestAbsentEntryAndAbsentConfigMapAreUnmetered(t *testing.T) {
	for name, c := range map[string]struct {
		data  map[string]string
		found bool
	}{
		"no entry":          {map[string]string{"tenant-other": strings.Replace(entry, "acme", "other", 1)}, true},
		"empty map":         {nil, true},
		"no ConfigMap":      {map[string]string{"acme": entry}, false},
		"another's garbage": {map[string]string{"tenant-x": "{not json"}, true},
	} {
		a, err := Lookup(c.data, c.found, "acme")
		if err != nil || a.State != StateUnmetered {
			t.Errorf("%s: %+v %v", name, a, err)
		}
		m := body(t, a)
		if len(m) != 1 {
			t.Errorf("%s: unmetered carries only the state, never an allowance: %v", name, m)
		}
	}
}

func TestMalformedIsAnErrorThatLeaksNothing(t *testing.T) {
	secret := "SENTINEL-VALUE"
	for name, v := range map[string]string{
		"not json":         "{" + secret,
		"a string":         `"` + secret + `"`,
		"null":             `null`,
		"an array":         `["` + secret + `"]`,
		"allowance string": `{"owner":"acme","state":"active","allowanceUsd":"` + secret + `","spentUsd":1}`,
		"spent missing":    `{"owner":"acme","state":"active","allowanceUsd":1}`,
		"negative":         `{"owner":"acme","state":"active","allowanceUsd":-1,"spentUsd":1}`,
		"bad time":         `{"owner":"acme","state":"active","allowanceUsd":1,"spentUsd":1,"checkedAt":"` + secret + `"}`,
		"plan not string":  `{"owner":"acme","state":"active","allowanceUsd":1,"spentUsd":1,"plan":5}`,
	} {
		for _, key := range []string{"acme", "ns"} { // by key and by owner
			if key == "ns" && !strings.Contains(v, `"owner":"acme"`) {
				continue
			}
			_, err := Lookup(map[string]string{key: v}, true, "acme")
			if !errors.Is(err, ErrMalformed) {
				t.Errorf("%s/%s: want ErrMalformed, got %v", name, key, err)
			} else if strings.Contains(err.Error(), secret) {
				t.Errorf("%s/%s: the error leaks the value: %v", name, key, err)
			}
		}
	}
}

func TestUnknownFieldsIgnoredAndUnknownStateIsNotActive(t *testing.T) {
	a, err := Lookup(map[string]string{"acme": strings.Replace(entry, `"plan":"p1"`, `"plan":"p1","future":{"x":[1,2]},"another":7`, 1)}, true, "acme")
	if err != nil || a.State != "active" || a.Plan != "p1" {
		t.Fatalf("%+v %v", a, err)
	}
	for _, st := range []string{`"state":"paused"`, `"state":""`, `"state":3`} {
		a, err := Lookup(map[string]string{"acme": strings.Replace(entry, `"state":"active"`, st, 1)}, true, "acme")
		if err != nil || a.State != "suspended" {
			t.Errorf("%s: %+v %v", st, a, err)
		}
	}
	// a state that is absent altogether
	a, _ = Lookup(map[string]string{"acme": `{"owner":"acme","allowanceUsd":1,"spentUsd":2}`}, true, "acme")
	if a.State != "suspended" {
		t.Errorf("%+v", a)
	}
}

func TestReasonOnlyWhenSuspendedAndWellFormed(t *testing.T) {
	susp := strings.Replace(entry, `"state":"active"`, `"state":"suspended","reason":"trial_exhausted","suspendedUntil":"2026-02-01T00:00:00Z"`, 1)
	a, _ := Lookup(map[string]string{"acme": susp}, true, "acme")
	if a.Reason != "trial_exhausted" {
		t.Fatalf("%+v", a)
	}
	a, _ = Lookup(map[string]string{"acme": strings.Replace(susp, "trial_exhausted", "<script>alert(1)</script>", 1)}, true, "acme")
	if a.Reason != "" {
		t.Fatalf("a reason outside the safe charset is dropped: %q", a.Reason)
	}
	a, _ = Lookup(map[string]string{"acme": strings.Replace(entry, `"state":"active"`, `"state":"active","reason":"x"`, 1)}, true, "acme")
	if a.Reason != "" {
		t.Fatalf("an active entry has no reason: %q", a.Reason)
	}
}

func TestNullWindowEndIsNull(t *testing.T) {
	a, _ := Lookup(map[string]string{"acme": strings.Replace(entry, `"windowEnd":"2026-02-01T00:00:00Z"`, `"windowEnd":null`, 1)}, true, "acme")
	b, _ := json.Marshal(a)
	if !strings.Contains(string(b), `"windowEnd":null`) {
		t.Fatalf("%s", b)
	}
}
