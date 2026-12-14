package auth

import (
	"strings"
	"testing"

	"github.com/krateo-platformops/showback/internal/store"
)

func warnFor(sources ...string) []string {
	return SourceWarnings([]Writer{{User: "system:serviceaccount:ns:w", Sources: sources}})
}

func TestSourceWarnings_BuiltinsAndCustomNamesAreQuiet(t *testing.T) {
	for _, s := range store.BuiltinSources() {
		if got := warnFor(s); len(got) != 0 {
			t.Errorf("built-in %q warned: %v", s, got)
		}
	}
	for _, s := range []string{"my-adapter", "cmp-usage-collector", "otel", "forged"} {
		if got := warnFor(s); len(got) != 0 {
			t.Errorf("custom %q warned: %v", s, got)
		}
	}
}

func TestSourceWarnings_Typos(t *testing.T) {
	for in, want := range map[string]string{
		"ledger_reader": "ledger-reader",
		"ledgerReader":  "ledger-reader",
		"Ledger-Reader": "ledger-reader",
		"host_meter":    "host-meter",
		"gatewy":        "gateway",
		"gateways":      "gateway",
		"gatewxy":       "gateway",
	} {
		got := warnFor(in)
		if len(got) != 1 {
			t.Fatalf("%q: want one warning, got %v", in, got)
		}
		for _, frag := range []string{`"system:serviceaccount:ns:w"`, `"` + in + `"`, `did you mean "` + want + `"?`} {
			if !strings.Contains(got[0], frag) {
				t.Errorf("%q: warning %q lacks %s", in, got[0], frag)
			}
		}
	}
}

func TestSourceWarnings_OnePerOffendingSource(t *testing.T) {
	got := SourceWarnings([]Writer{
		{User: "a", Sources: []string{"ledger_reader", "my-adapter", "host-meter"}},
		{User: "b", Sources: []string{"host_meter", "gatewy"}},
		{User: "c", Sources: []string{"cmp-usage-collector"}},
	})
	if len(got) != 3 {
		t.Fatalf("want 3 warnings, got %v", got)
	}
}

func TestWithinOneEdit(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{{"abc", "abc", true}, {"abc", "abd", true}, {"abc", "ab", true}, {"ab", "abc", true}, {"abc", "xbc", true}, {"abc", "axc", true},
		{"abc", "bc", true}, {"abc", "axbc", true}, {"abc", "xyc", false}, {"abc", "a", false}, {"abc", "abxyz", false}} {
		if got := withinOneEdit(c.a, c.b); got != c.want {
			t.Errorf("withinOneEdit(%q,%q)=%v want %v", c.a, c.b, got, c.want)
		}
	}
}
