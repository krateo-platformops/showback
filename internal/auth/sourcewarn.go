package auth

import (
	"fmt"
	"strings"

	"github.com/krateo-platformops/showback/internal/store"
)

// SourceWarnings returns one warning per writer source that is not a built-in source name but looks like a typo of one (the same name
// once case and the separators - _ . and space are dropped, or one edit away from it). The set of sources is open by design, so an
// unrelated custom name gives no warning, and nothing is refused: a typo only shows at runtime as a 403, and this names it at start.
func SourceWarnings(writers []Writer) []string {
	builtins := store.BuiltinSources()
	var out []string
	for _, w := range writers {
		for _, s := range w.Sources {
			if isBuiltin(builtins, s) {
				continue
			}
			if want, ok := likelyBuiltin(builtins, s); ok {
				out = append(out, fmt.Sprintf("writer %q: source %q is not a known source; did you mean %q? (records with source %q will be refused for this writer)",
					w.User, s, want, want))
			}
		}
	}
	return out
}

func isBuiltin(builtins []string, s string) bool {
	for _, b := range builtins {
		if s == b {
			return true
		}
	}
	return false
}

func normaliseSource(s string) string {
	return strings.NewReplacer("-", "", "_", "", ".", "", " ", "").Replace(strings.ToLower(s))
}

// likelyBuiltin returns the built-in a source is a typo of: one whose normalised form is equal first, else one within edit distance 1.
func likelyBuiltin(builtins []string, s string) (string, bool) {
	n := normaliseSource(s)
	for _, b := range builtins {
		if n == normaliseSource(b) {
			return b, true
		}
	}
	for _, b := range builtins {
		if withinOneEdit(n, normaliseSource(b)) {
			return b, true
		}
	}
	return "", false
}

// withinOneEdit reports whether a and b differ by at most one insertion, deletion or substitution.
func withinOneEdit(a, b string) bool {
	ra, rb := []rune(a), []rune(b)
	if len(ra) < len(rb) {
		ra, rb = rb, ra
	}
	if len(ra)-len(rb) > 1 {
		return false
	}
	i := 0
	for i < len(rb) && ra[i] == rb[i] {
		i++
	}
	if i == len(rb) {
		return true
	}
	if len(ra) == len(rb) { // substitution
		return string(ra[i+1:]) == string(rb[i+1:])
	}
	return string(ra[i+1:]) == string(rb[i:]) // one rune inserted in the longer
}
