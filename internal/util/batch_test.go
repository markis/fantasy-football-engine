package util

import (
	"context"
	"errors"
	"testing"
)

var (
	errFirst  = errors.New("first")
	errSecond = errors.New("second")
)

func TestBatchErrors(t *testing.T) {
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	for _, tc := range []struct {
		name     string
		ctx      context.Context //nolint:containedctx // one context per case
		outcomes []error
		want     error
		wantText string
	}{
		{"nothing to do", t.Context(), nil, nil, ""},
		{"all worked", t.Context(), []error{nil, nil}, nil, ""},
		{"some failed", t.Context(), []error{errFirst, nil, errSecond}, nil, ""},
		{"all failed", t.Context(), []error{errFirst, errSecond}, errFirst, "fetch feeds: all 2 failed, the first with: first"},
		{"canceled", canceled, []error{nil, errFirst}, context.Canceled, "fetch feeds: stopped after 2: context canceled"},
		{"canceled at once", canceled, nil, context.Canceled, "fetch feeds: stopped after 0: context canceled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var batch BatchErrors
			for _, err := range tc.outcomes {
				batch.Record(err)
			}
			err := batch.Err(tc.ctx, "fetch feeds")
			if !errors.Is(err, tc.want) || (tc.want == nil) != (err == nil) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
			if err != nil && err.Error() != tc.wantText {
				t.Errorf("text = %q, want %q", err, tc.wantText)
			}
		})
	}
}
