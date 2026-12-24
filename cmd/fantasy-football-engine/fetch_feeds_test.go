package main

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
)

var errFeedDown = errors.New("feed down")

func TestFetchFeeds(t *testing.T) {
	urls := []string{"a", "b", "c"}
	down := func(broken string) func(context.Context, string) error {
		return func(_ context.Context, url string) error {
			if strings.Contains(broken, url) {
				return errFeedDown
			}
			return nil
		}
	}
	if err := fetchFeeds(t.Context(), urls, down("ab")); err != nil {
		t.Errorf("two of three feeds down: %v, want no error", err)
	}
	if err := fetchFeeds(t.Context(), urls, down("abc")); !errors.Is(err, errFeedDown) {
		t.Errorf("every feed down: %v, want errFeedDown", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var fetched atomic.Int32
	err := fetchFeeds(ctx, urls, func(context.Context, string) error {
		fetched.Add(1)
		return nil
	})
	if !errors.Is(err, context.Canceled) || fetched.Load() != 0 {
		t.Errorf("canceled: %v after %d feeds, want context.Canceled and none", err, fetched.Load())
	}
}
