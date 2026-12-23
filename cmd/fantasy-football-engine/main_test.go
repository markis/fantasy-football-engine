package main

import "testing"

func TestBackfillWeeks(t *testing.T) {
	cases := []struct {
		current int
		want    int
	}{
		{16, 16},                   // mid-season: every week so far
		{1, 1},                     // the first week
		{0, backfillWeeksFallback}, // no current week (off-season)
	}
	for _, tc := range cases {
		if got := backfillWeeks(tc.current); got != tc.want {
			t.Errorf("backfillWeeks(%d): got %d, want %d", tc.current, got, tc.want)
		}
	}
}
