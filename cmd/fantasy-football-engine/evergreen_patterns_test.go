package main

import (
	"slices"
	"testing"

	"ff-engine/internal/config"
)

// Patterns match as substrings, so an empty one would mark every article as
// evergreen and hide all news.
func TestEvergreenPatternsSkipsEmpty(t *testing.T) {
	got := evergreenPatterns([]config.EvergreenPattern{
		{Pattern: "/tracker/"}, {Reason: "pattern forgotten"}, {Pattern: "/rankings/", Reason: "stale body"},
	})
	if want := []string{"/tracker/", "/rankings/"}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}
