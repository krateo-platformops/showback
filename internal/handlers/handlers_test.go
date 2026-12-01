package handlers

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/krateo-platformops/showback/internal/store"
)

func decode[T any](t *testing.T, body string) ([]T, error) {
	t.Helper()
	var out []T
	err := decodeOneOrMany(httptest.NewRequest("POST", "/", strings.NewReader(body)), &out)
	return out, err
}

func TestDecodeOneOrMany_AcceptsObjectAndArray(t *testing.T) {
	const entry = `{"priceListId":"p","service":"s","metric":"m","unit":"u","unitPrice":0.05,"validFrom":"2026-01-01T00:00:00Z"}`
	for name, body := range map[string]string{"object": entry, "array": "[" + entry + "," + entry + "]"} {
		got, err := decode[store.PriceEntry](t, body)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(got) == 0 || got[0].UnitPrice != 0.05 {
			t.Fatalf("%s: got %+v", name, got)
		}
	}
}

// A misspelt field used to be dropped and its value zeroed: the price list stored a price
// of 0 and the usage a quantity of 0, and both requests answered 202.
func TestDecodeOneOrMany_RejectsUnknownFields(t *testing.T) {
	cases := map[string]func() error{
		"price object": func() error {
			_, err := decode[store.PriceEntry](t, `{"priceListId":"p","service":"s","metric":"m","unit":"u","price":0.05,"validFrom":"2026-01-01T00:00:00Z"}`)
			return err
		},
		"price array": func() error {
			_, err := decode[store.PriceEntry](t, `[{"priceListId":"p","service":"s","metric":"m","unit":"u","price":0.05,"validFrom":"2026-01-01T00:00:00Z"}]`)
			return err
		},
		"usage object": func() error {
			_, err := decode[store.UsageRecord](t, `{"org":"o","tenant":"t","service":"s","metric":"m","qty":4,"windowStart":"2026-01-01T00:00:00Z","windowEnd":"2026-01-01T01:00:00Z"}`)
			return err
		},
	}
	for name, run := range cases {
		err := run()
		if err == nil || !strings.Contains(err.Error(), "unknown field") {
			t.Errorf("%s: want an unknown field error, got %v", name, err)
		}
	}
}
