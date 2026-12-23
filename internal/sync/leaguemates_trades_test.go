package sync

import "testing"

// TestScanWeeksForWholeSeason pins the window the `backfill-trades` command
// relies on: a span equal to the current week reaches back to week 1.
func TestScanWeeksForWholeSeason(t *testing.T) {
	for _, current := range []int{1, 2, 16, 18} {
		weeks := scanWeeksFor(current, current)
		if len(weeks) != current || weeks[0] != current || weeks[len(weeks)-1] != 1 {
			t.Errorf("current week %d: got %v, want %d down to 1", current, weeks, current)
		}
	}
}
