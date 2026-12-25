package store

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Tag limits: what the collector bounds and what showback re-checks on receipt (a tag is a label of a composition: key and value).
const (
	MaxTags       = 16
	MaxTagKeyLen  = 63
	MaxTagValueLn = 63
)

var tagKeyRe = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)

// ReservedTagNames are the keys the platform itself writes into a usage row's tags; a caller's tags must never use them, or a tag could
// pose as the composition, the class or the basis of a row.
var ReservedTagNames = map[string]bool{
	"basis": true, "composition_id": true, "blueprint_version": true, "registry": true, "storage_class": true, "class": true,
	"sandbox_run_id": true, "charge": true, "charge_type": true, "krateo.io/request-defaults": true,
}

// ValidateTags refuses tags beyond the bounds: at most MaxTags entries; a key of 1..63 bytes of letters, digits and . _ / -; a value of
// 1..63 bytes, valid UTF-8, no control character; and no reserved name as a key.
func ValidateTags(tags map[string]string) error {
	if len(tags) > MaxTags {
		return fmt.Errorf("tags: %d entries, at most %d", len(tags), MaxTags)
	}
	for k, v := range tags {
		switch {
		case k == "" || len(k) > MaxTagKeyLen || !tagKeyRe.MatchString(k):
			return fmt.Errorf("tags: key %q must be 1..%d bytes of letters, digits, '.', '_', '/' and '-'", clip(k), MaxTagKeyLen)
		case ReservedTagNames[k]:
			return fmt.Errorf("tags: %q is a reserved name", k)
		case v == "" || len(v) > MaxTagValueLn:
			return fmt.Errorf("tags: the value of %q must be 1..%d bytes", k, MaxTagValueLn)
		case !utf8.ValidString(v):
			return fmt.Errorf("tags: the value of %q is not valid UTF-8", k)
		}
		for _, c := range v {
			if unicode.IsControl(c) {
				return fmt.Errorf("tags: the value of %q has a control character", k)
			}
		}
	}
	return nil
}

func clip(s string) string {
	if len(s) > 24 {
		return s[:24] + "..."
	}
	return s
}

// canonicalTags is the sorted key=value list of tags, NUL-separated: the material a derived row's id takes from its tags ("" for none).
func canonicalTags(tags map[string]string) string {
	if len(tags) == 0 {
		return ""
	}
	kv := make([]string, 0, len(tags))
	for k, v := range tags {
		kv = append(kv, k+"="+v)
	}
	sort.Strings(kv)
	return strings.Join(kv, "\x00")
}
