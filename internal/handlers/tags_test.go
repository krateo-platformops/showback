package handlers

import (
	"testing"

	"github.com/krateo-platformops/showback/internal/auth"
	"github.com/krateo-platformops/showback/internal/store"
)

// One tagKey keeps the per-key query (with its remainder); a tag filter or several tagKeys read the per-tag-set query, with the filters and
// the keys as given; a malformed filter, and tagValue next to several tags, are refused.
func TestShowback_SeveralTagsRouting(t *testing.T) {
	mux, fb := server(t, auth.ModeOff, nil)
	get := func(q string) int { return do(mux, "GET", "/v1/showback?tenant=acme&"+q, "", "").Code }

	if c := get("tagKey=environment"); c != 200 || fb.plainQuery == nil || fb.plainQuery.TagKey != "environment" || fb.tagQuery != nil {
		t.Errorf("one tagKey: %d %+v %+v", c, fb.plainQuery, fb.tagQuery)
	}
	fb.plainQuery = nil
	if c := get("tag=environment:prod&tag=owner:x&tagKey=owner&tagKey=team"); c != 200 || fb.tagQuery == nil || fb.plainQuery != nil {
		t.Fatalf("several tags: %d %+v", c, fb.tagQuery)
	}
	q := fb.tagQuery
	if len(q.TagFilters) != 2 || q.TagFilters[0] != (store.TagFilter{Key: "environment", Value: "prod"}) || q.TagFilters[1] != (store.TagFilter{Key: "owner", Value: "x"}) ||
		len(q.TagKeys) != 2 || q.TagKeys[0] != "owner" || q.TagKeys[1] != "team" || q.TagKey != "" || q.Tenant != "acme" {
		t.Errorf("query: %+v", q)
	}
	// a filter alone, with a value that holds a colon
	if c := get("tag=url:a:b"); c != 200 || fb.tagQuery.TagFilters[0].Value != "a:b" {
		t.Errorf("a value with a colon: %d %+v", c, fb.tagQuery)
	}
	for _, bad := range []string{"tag=nocolon", "tag=a:b&tagValue=x", "tagKey=a&tagKey=b&tagValue=x"} {
		if c := get(bad); c != 400 {
			t.Errorf("%s: %d, want 400", bad, c)
		}
	}
}
